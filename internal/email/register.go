package email

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/kamakiri-labs/kamakiri/internal/api"
	"github.com/kamakiri-labs/kamakiri/internal/core"
	"github.com/kamakiri-labs/kamakiri/internal/emailaddress"
	"github.com/kamakiri-labs/kamakiri/internal/forms"
	"github.com/kamakiri-labs/kamakiri/internal/i18n"
	"github.com/kamakiri-labs/kamakiri/internal/streamui"
)

// signalCtx mints the context the register wait runs under, cancelled by
// Ctrl-C or SIGTERM, so either one ends the wait with its stop line rather than
// killing the process mid-frame.
var signalCtx = func() (context.Context, context.CancelFunc) {
	return signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
}

// registerOpts is the command's environment, which Register fills from the
// process and a test fills itself.
type registerOpts struct {
	resend       bool
	noWait       bool
	isTTY        bool
	now          func() time.Time
	pollSchedule func(elapsed time.Duration) time.Duration
	signalCtx    func() (context.Context, context.CancelFunc)
}

// Register implements `kamakiri email register <address> [--resend]
// [--no-wait]`: it registers address for the account's forms to mail, asking
// with resend for a new confirmation mail to an address already waiting or
// bouncing, and, on a terminal and without noWait, waits until its owner
// answers.
//
// An address the grammar refuses is refused before the credentials are read
// and before anything is sent; an accepted one is sent with its ASCII letters
// lowered. Every refusal is returned for the caller to print on stderr, with
// nothing printed on out. The account's login address and a confirmed address
// get one line and nil. A waiting or bouncing address gets the lines that say
// where its confirmation mail stands, then either a closing line naming how to
// follow it, with nil, or the safe-to-close line, an empty line and the watch,
// whose result is returned as it is. Without resend, a bouncing address that
// may hold no link it could click is refused instead (see leadInLines), since
// a wait on it might never end.
func Register(client APIClient, address string, resend, noWait bool, out io.Writer) error {
	return register(client, address, out, registerOpts{
		resend:       resend,
		noWait:       noWait,
		isTTY:        streamui.IsTerminalWriter(out),
		now:          time.Now,
		pollSchedule: defaultPollSchedule,
		signalCtx:    signalCtx,
	})
}

func register(client APIClient, address string, out io.Writer, opts registerOpts) error {
	normalized, ok := emailaddress.Normalize(address)
	if !ok {
		return errors.New(i18n.Tf("email.err_not_an_address", forms.OneLine(address)))
	}
	if err := core.RequireCredentials(); err != nil {
		return err
	}
	answer, err := client.RegisterEmail(normalized, opts.resend)
	if err != nil {
		return registerError(err, address, normalized)
	}

	e := answer.Email
	shown := forms.OneLine(e.Address)
	if e.LoginAddress {
		if e.State == "bouncing" {
			return errors.New(i18n.T("forms.state_line_bouncing_login"))
		}
		// KAMAKIRI_API_KEY is how a key reaches CI, where the output may be
		// logged, so the login address is not printed under it.
		if _, fromEnvironment := core.APIKeyFromEnvironment(); fromEnvironment {
			fmt.Fprintln(out, i18n.T("email.register_login_address_withheld"))
		} else {
			fmt.Fprintln(out, i18n.Tf("email.register_login_address", shown))
		}
		return nil
	}
	switch e.State {
	case "confirmed":
		fmt.Fprintln(out, i18n.Tf("email.register_confirmed", shown))
		return nil
	case "declined":
		return errors.New(i18n.Tf("email.err_declined", shown))
	case "waiting", "bouncing":
	default:
		return errors.New(i18n.Tf("email.err_unknown_state", shown, forms.OneLine(e.State)))
	}

	lines, err := leadInLines(*answer, opts.resend, opts.now())
	if err != nil {
		return err
	}
	for _, line := range lines {
		fmt.Fprintln(out, line)
	}
	if opts.noWait || !opts.isTTY {
		fmt.Fprintln(out, i18n.Tf("email.register_closing", shown))
		return nil
	}
	fmt.Fprintln(out, i18n.Tf("email.register_safe_to_close", shown))
	fmt.Fprintln(out)

	ctx, stop := opts.signalCtx()
	defer stop()
	return watch(client, e, out, watchOpts{pollSchedule: opts.pollSchedule, now: opts.now, isTTY: opts.isTTY, ctx: ctx})
}

// registerError words a failed registration. The grammar's refusal and the
// decline are worded by the CLI, never by the server's message: the first
// names the address as the user gave it, the second as it was registered.
func registerError(err error, given, normalized string) error {
	var apiErr *api.ErrorResponse
	if errors.As(err, &apiErr) {
		switch apiErr.Code {
		case "invalid_request":
			return errors.New(i18n.Tf("email.err_not_an_address", forms.OneLine(given)))
		case "email_declined":
			return errors.New(i18n.Tf("email.err_declined", forms.OneLine(normalized)))
		}
	}
	return forms.MapError(err)
}

// leadInLines are the lines a waiting or bouncing address gets before the
// wait: whether this request took a confirmation mail on, else where the
// address's mail stands. A bouncing address's lines open with the bounce on a
// line of its own and go on without the waiting line's opening, each a
// catalog entry of its own rather than a sentence cut out of another.
//
// The request took a mail on when the answer's confirmation is sending or
// queued; any other word reads as none. link_expires_at is read only when no
// mail was taken on and none is pending, since the server gives none while a
// mail is on its way. Every line that says a link is being sent is followed by
// the line on one link a day per address.
//
// Without resend, a bouncing address is followed only when a mail was taken on
// or is pending, or when its links still work, judged against now, and its
// last mail went out after its last bounce or none has bounced: otherwise it
// may hold no link it could click, its confirmation mail being perhaps the one
// that bounced. leadInLines then returns the refusal and no lines.
func leadInLines(answer api.EmailRegistration, resend bool, now time.Time) ([]string, error) {
	e := answer.Email
	shown := forms.OneLine(e.Address)
	c := confirmationOf(e)
	last, lastOK := forms.TimeInJST(c.LastSentAt)
	bouncing := e.State == "bouncing"

	// A mail the answer says is queued but whose reason it leaves out reads
	// as one being sent.
	reason, queued := queuedReason(c, e.Address)
	queued = queued && answer.Confirmation == "queued"
	var mail []string
	switch {
	case queued:
		mail = []string{forms.QueuedLine(e.Address, reason)}
	case answer.Confirmation == "sending" || answer.Confirmation == "queued":
		mail = []string{
			i18n.Tf("email.register_mail_sending", shown),
			i18n.T("email.register_mail_subject"),
			forms.OneADayLine(e.Address),
			i18n.Tf("email.register_mail_spam", shown),
		}
	}

	if answer.Registered {
		return append([]string{i18n.Tf("email.register_registered", shown)}, mail...), nil
	}
	if bouncing && !resend && mail == nil && c.Pending == nil && !linksStillReach(c, now) {
		return nil, errors.New(i18n.Tf("email.err_bouncing", shown))
	}

	var lines []string
	if bouncing {
		if resend && (mail != nil || c.Pending != nil) {
			lines = []string{i18n.Tf("email.register_bounced_short", shown)}
		} else {
			lines = []string{i18n.Tf("email.register_bounced", shown)}
		}
	}

	switch {
	case mail != nil:
		return append(append(lines, tookOnLine(bouncing, resend, queued, shown, last, lastOK)...), mail...), nil
	case c.Pending != nil:
		return append(lines, pendingLines(c, bouncing, resend, shown, e.Address)...), nil
	}

	until, untilOK := forms.TimeInJST(c.LinkExpiresAt)
	hint := !resend
	switch {
	case bouncing && lastOK && untilOK && hint:
		return append(lines, i18n.Tf("email.register_bouncing_sent_until_hint", last, until)), nil
	case bouncing && lastOK && untilOK:
		return append(lines, i18n.Tf("email.register_bouncing_sent_until", last, until)), nil
	case bouncing && lastOK:
		// Reached only with resend: without it, a bouncing address whose
		// links have no time they work until is refused above.
		return append(lines, i18n.Tf("email.register_bouncing_sent", last)), nil
	case bouncing:
		return lines, nil
	case lastOK && untilOK && hint:
		return []string{i18n.Tf("email.register_waiting_sent_until_hint", shown, last, until)}, nil
	case lastOK && untilOK:
		return []string{i18n.Tf("email.register_waiting_sent_until", shown, last, until)}, nil
	case lastOK && hint:
		return []string{i18n.Tf("email.register_waiting_sent_hint", shown, last)}, nil
	case lastOK:
		return []string{i18n.Tf("email.register_waiting_sent", shown, last)}, nil
	}
	// The server never answers so, since a waiting address with no mail sent
	// is mailed or held; the watch decides what it means.
	return []string{i18n.Tf("email.register_waiting", shown)}, nil
}

// tookOnLine is the state line before the lines of a mail this request took
// on. With resend it is the line for the address's state without its hint,
// the bounce alone for a bouncing address, which leadInLines has already
// printed. Without it, a new mail sent after an earlier one says so, and a
// queued one says only when the last went out, since it is not yet being sent.
func tookOnLine(bouncing, resend, queued bool, shown, last string, lastOK bool) []string {
	switch {
	case bouncing && resend:
		return nil
	case bouncing && !lastOK:
		return []string{i18n.Tf("email.register_bouncing_none_sent", shown)}
	case bouncing && queued:
		return []string{i18n.Tf("email.register_bouncing_sent", last)}
	case bouncing:
		return []string{i18n.Tf("email.register_bouncing_resending", last)}
	case !lastOK:
		return []string{i18n.Tf("email.register_waiting_none_sent", shown)}
	case resend || queued:
		return []string{i18n.Tf("email.register_waiting_sent", shown, last)}
	}
	return []string{i18n.Tf("email.register_waiting_resending", shown, last)}
}

// pendingLines are the lines for a mail already on its way that this request
// did not take on. With resend, one line says nothing more was added. A
// pending value this CLI does not know, and a queued one whose reason the
// answer leaves out, read as a mail being sent.
func pendingLines(c api.EmailConfirmation, bouncing, resend bool, shown, address string) []string {
	reason, queued := queuedReason(c, address)
	notice := *c.Pending == "after_notice"
	switch {
	case resend && notice:
		return []string{i18n.Tf("email.register_already_after_notice", shown)}
	case resend && queued:
		return []string{i18n.Tf("email.register_already_queued", shown, reason)}
	case resend:
		return []string{i18n.Tf("email.register_already_sending", shown), forms.OneADayLine(address)}
	case bouncing && notice:
		return []string{i18n.T("email.register_bouncing_after_notice")}
	case bouncing && queued:
		return []string{i18n.Tf("email.register_bouncing_queued", reason)}
	case bouncing:
		return []string{i18n.T("email.register_bouncing_sending"), forms.OneADayLine(address)}
	case notice:
		return []string{i18n.Tf("email.register_waiting_after_notice", shown)}
	case queued:
		return []string{i18n.Tf("email.register_waiting_queued", shown, reason)}
	}
	return []string{i18n.Tf("email.register_waiting_sending", shown), forms.OneADayLine(address)}
}

// linksStillReach reports whether a bouncing address with no mail on its way
// may still confirm from a link it holds: its links work after now, and its
// last confirmation mail went out after its last bounce, or none has bounced.
// A time that does not parse reads as null, so a bounce time that does not
// parse reads as none bounced, and a last mail time that does not parse as not
// later than the bounce.
func linksStillReach(c api.EmailConfirmation, now time.Time) bool {
	expires, ok := parseTime(c.LinkExpiresAt)
	if !ok || !expires.After(now) {
		return false
	}
	if _, bounced := parseTime(c.LastBouncedAt); !bounced {
		return true
	}
	return laterThan(c.LastSentAt, c.LastBouncedAt)
}
