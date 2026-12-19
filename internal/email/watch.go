package email

import (
	"context"
	"errors"
	"fmt"
	"io"
	"time"

	"github.com/kamakiri-labs/kamakiri/internal/api"
	"github.com/kamakiri-labs/kamakiri/internal/forms"
	"github.com/kamakiri-labs/kamakiri/internal/i18n"
	"github.com/kamakiri-labs/kamakiri/internal/streamui"
)

// ErrWatchInterrupted reports that the user stopped the watch. The stop line is
// already on stdout, so the caller exits with the interrupt code and echoes
// nothing.
var ErrWatchInterrupted = errors.New("email watch interrupted by signal")

// ErrReported marks a wait that ended on a ✗ line already printed on stdout, so
// the caller exits 1 without echoing it again.
var ErrReported = errors.New("email watch ended (already reported)")

// The poll cadence is the domain registration watch's in internal/domain, so
// the two waits on someone else's action back off alike. It loosens as the
// watch ages, purely as API-load hygiene for a wait that may stay open for
// days; the copy never mentions it.
const (
	pollFastUntil   = 10 * time.Minute
	pollMediumUntil = 30 * time.Minute
	pollFast        = 5 * time.Second
	pollMedium      = 60 * time.Second
	pollSlow        = 5 * time.Minute
)

// fetchBudget is how many failed reads running end the watch.
const fetchBudget = 10

func defaultPollSchedule(elapsed time.Duration) time.Duration {
	switch {
	case elapsed < pollFastUntil:
		return pollFast
	case elapsed < pollMediumUntil:
		return pollMedium
	default:
		return pollSlow
	}
}

// watchOpts is the watch's environment: clock, cadence, cancellation, and
// whether it may move the cursor.
type watchOpts struct {
	pollSchedule func(elapsed time.Duration) time.Duration
	now          func() time.Time
	isTTY        bool
	ctx          context.Context
}

type frameKind int

const (
	frameWaiting frameKind = iota
	frameSending
	frameDeployNotice
	frameQueued
)

// frame is the one row the watch keeps redrawn while it waits. reason is the
// worded reason of a queued mail, and empty for every other kind.
type frame struct {
	kind   frameKind
	reason string
}

func (f frame) line(address, elapsed string) string {
	switch f.kind {
	case frameSending:
		return i18n.Tf("email.watch_frame_sending", address, elapsed)
	case frameDeployNotice:
		return i18n.Tf("email.watch_frame_deploy_notice", address, elapsed)
	case frameQueued:
		return i18n.Tf("email.watch_frame_queued", address, f.reason, elapsed)
	default:
		return i18n.Tf("email.watch_frame_waiting", address, elapsed)
	}
}

// frameFor is the frame an address's confirmation calls for, its queued
// reason worded for address. A pending value this CLI does not know, and a
// queued one whose answer leaves out why, read as a mail being sent, so a
// newer server's step on the way to the mail service is shown and followed as
// sending is.
func frameFor(c api.EmailConfirmation, address string) frame {
	if c.Pending == nil {
		return frame{kind: frameWaiting}
	}
	if *c.Pending == "after_notice" {
		return frame{kind: frameDeployNotice}
	}
	if reason, ok := queuedReason(c, address); ok {
		return frame{kind: frameQueued, reason: reason}
	}
	return frame{kind: frameSending}
}

// watch polls the account's addresses until start's owner answers or the wait
// ends another way, and never gives up on a timer: a confirmation is a click by
// someone else, which can come while the address's links still work. start is
// the address as the registration's answer rendered it, and its state must be
// waiting or bouncing. The address is asked for as given and shown through
// forms.OneLine.
//
// It returns nil once the address confirms; ErrReported after printing the ✗
// line of a decline, a bounce, a followed mail that could not be sent or was
// dropped unsent, or links that have ended; and ErrWatchInterrupted after
// printing the stop line when ctx is done. It returns unprinted, for the caller
// to print, the error of an address no longer listed or in a state this CLI
// does not know, the error of ten failed reads running, and
// api.ErrUpgradeRequired bare. It prints no lead-in of its own: the first thing
// it writes is the first poll's frame, failure line or end.
//
// The rendering carries no mail state, so whether a followed mail was handed to
// the mail service is read from last_sent_at against a baseline: first the
// registration's answer's, then that of every poll that shows no mail on its
// way and does not end the wait. The wait follows a mail from the moment the
// answer or a poll shows one pending. A poll that then shows none pending and a
// last_sent_at other than the baseline means the mail was handed over; the
// same last_sent_at means it was not, but only when two polls running say so,
// since the server builds its answer from more than one read and one poll can
// catch a hand-over, or the release of a mail held behind a deploy notice,
// half done. A queued mail is followed as one being sent is. Not following a
// mail, the wait ends once the links stop working, judged against opts.now;
// link_expires_at is read only then, since the server gives none while a mail
// is pending.
//
// A wait that began on a waiting address ends on the first poll that shows it
// bouncing. One that began on a bouncing address cannot read a bounce from the
// state, which a bounce leaves as it is, nor from the bounce of an earlier
// mail, which a click on a link sent since still clears. It ends on a bounce
// only when nothing is pending, no followed mail is still to be told handed
// over or not, and last_bounced_at is later than last_sent_at: the last mail
// handed over is the one that bounced.
func watch(client APIClient, start api.Email, out io.Writer, opts watchOpts) error {
	began := opts.now()
	shown := forms.OneLine(start.Address)
	r := streamui.New(out, opts.isTTY)

	initial := confirmationOf(start)
	baseline := initial.LastSentAt
	following := initial.Pending != nil
	current := frameFor(initial, start.Address)
	unchanged := 0
	failures := 0

	for {
		emails, err := client.ListEmails(start.Address)
		now := opts.now()
		interval := opts.pollSchedule(now.Sub(began))

		if err != nil {
			if errors.Is(err, api.ErrUpgradeRequired) {
				r.Clear()
				return err
			}
			failures++
			mapped := forms.MapError(err)
			r.Commit(i18n.Tf("email.watch_fetch_failed", mapped))
			if failures >= fetchBudget {
				return fmt.Errorf("%s: %w", i18n.Tf("email.err_watch_give_up", failures, shown), mapped)
			}
		} else {
			failures = 0
			e := findEmail(emails, start.Address)
			if e == nil {
				// No supported action removes an address from an account, so
				// this is a guard rather than an end the wait expects.
				r.Clear()
				return errors.New(i18n.Tf("email.err_not_registered", shown))
			}

			switch e.State {
			case "confirmed":
				r.Commit(i18n.Tf("email.watch_confirmed", shown), i18n.Tf("email.watch_confirmed_forms", shown))
				return nil
			case "declined":
				r.Commit(i18n.Tf("email.watch_declined", shown))
				return ErrReported
			case "bouncing":
				if start.State != "bouncing" {
					r.Commit(i18n.Tf("email.watch_bounced", shown))
					return ErrReported
				}
			case "waiting":
			default:
				r.Clear()
				return errors.New(i18n.Tf("email.err_unknown_state", shown, forms.OneLine(e.State)))
			}

			c := confirmationOf(*e)
			switch {
			case c.Pending != nil:
				following = true
				unchanged = 0
				current = frameFor(c, start.Address)
			case following && sameTime(c.LastSentAt, baseline):
				unchanged++
				if unchanged >= 2 {
					r.Commit(i18n.Tf("email.watch_not_sent", shown))
					return ErrReported
				}
			default:
				following = false
				unchanged = 0
				baseline = c.LastSentAt
				// Only a wait that began on a bouncing address reaches here with
				// the address bouncing; one that began waiting has already ended.
				if e.State == "bouncing" && laterThan(c.LastBouncedAt, c.LastSentAt) {
					r.Commit(i18n.Tf("email.watch_bounced", shown))
					return ErrReported
				}
				if c.LinkExpiresAt == nil || linksEnded(&c, now) {
					r.Commit(i18n.Tf("email.watch_expired", shown))
					return ErrReported
				}
				current = frame{kind: frameWaiting}
			}
			r.Transient(current.line(shown, streamui.HumanizeElapsed(now.Sub(began))))
		}

		select {
		case <-opts.ctx.Done():
			r.Commit(i18n.Tf("email.watch_stopped", shown))
			return ErrWatchInterrupted
		case <-time.After(interval):
		}
	}
}

// confirmationOf is an address's confirmation, a missing one read as every
// field null.
func confirmationOf(e api.Email) api.EmailConfirmation {
	if e.Confirmation == nil {
		return api.EmailConfirmation{}
	}
	return *e.Confirmation
}

// sameTime compares two optional times as the server wrote them: equal when
// both are null, or both are present with the same text.
func sameTime(a, b *string) bool {
	if a == nil || b == nil {
		return a == b
	}
	return *a == *b
}

// queuedReason is the worded reason of a queued mail, reported false unless
// the confirmation says queued and carries why.
func queuedReason(c api.EmailConfirmation, address string) (string, bool) {
	if c.Pending == nil || *c.Pending != "queued" || c.Queued == nil {
		return "", false
	}
	return forms.QueuedReason(c.Queued.Reason, c.Queued.NotBefore, address), true
}

// parseTime reads a server time, reporting false for one that is null or does
// not parse.
func parseTime(iso *string) (time.Time, bool) {
	if iso == nil {
		return time.Time{}, false
	}
	t, err := time.Parse(time.RFC3339, *iso)
	return t, err == nil
}

// laterThan reports whether time a is strictly later than time b, a time that
// is null or does not parse read as never, earlier than any other.
func laterThan(a, b *string) bool {
	ta, ok := parseTime(a)
	if !ok {
		return false
	}
	tb, ok := parseTime(b)
	return !ok || ta.After(tb)
}

func findEmail(emails []api.Email, address string) *api.Email {
	for i := range emails {
		if emails[i].Address == address {
			return &emails[i]
		}
	}
	return nil
}
