package email

import (
	"bytes"
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/kamakiri-labs/kamakiri/internal/api"
)

// watched is the address every watch here follows, unless a test names its own.
const watched = "info@example.org"

// watchBegan is the fake clock's reading when a watch starts.
var watchBegan = time.Date(2026, 11, 26, 3, 0, 0, 0, time.UTC)

// The times a confirmation carries in these tests: two mails handed over, the
// second after the watch began, and links that work well past every clock
// reading here.
const (
	sentBefore = "2026-11-26T02:59:00Z"
	sentDuring = "2026-11-26T03:01:00Z"
	linksLive  = "2026-12-03T03:00:00Z"
	linksGone  = "2026-11-19T02:59:00Z"
)

// answer is one scripted reply to ListEmails. after moves the fake clock forward
// as the call is made, and cancel cancels the watch's context during it.
type answer struct {
	emails []api.Email
	err    error
	after  time.Duration
	cancel bool
}

// script is the watch's fake client and clock. It hands out its answers in
// order and fails the test, on the test's own goroutine where the watch runs,
// when the watch asks for one more than it holds, so a watch that does not end
// cannot hang the suite.
type script struct {
	t       *testing.T
	answers []answer
	asked   []string
	clock   time.Time
	cancel  context.CancelFunc
}

func (s *script) ListEmails(address string) ([]api.Email, error) {
	s.asked = append(s.asked, address)
	if len(s.asked) > len(s.answers) {
		s.t.Fatalf("ListEmails called %d times; the script holds %d answers", len(s.asked), len(s.answers))
	}
	a := s.answers[len(s.asked)-1]
	s.clock = s.clock.Add(a.after)
	if a.cancel {
		s.cancel()
	}
	return a.emails, a.err
}

func (s *script) RegisterEmail(string, bool) (*api.EmailRegistration, error) {
	s.t.Fatal("the watch called RegisterEmail; it only reads")
	return nil, nil
}

func (s *script) now() time.Time { return s.clock }

// watchRun is how a test runs the watch: off a terminal, at once between polls
// and with a context nothing cancels, unless it says otherwise.
type watchRun struct {
	tty    bool
	hourly bool
	// elapsed, when set, collects the time since entry the schedule is asked
	// about, once per poll.
	elapsed *[]time.Duration
}

// run runs the watch from start through the answers and returns what it wrote
// and returned. Every poll must ask for start's address exactly as given, and
// the script must be used up: an answer left over means the watch ended early.
func (w watchRun) run(t *testing.T, start api.Email, answers ...answer) (string, error) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	s := &script{t: t, answers: answers, clock: watchBegan, cancel: cancel}
	schedule := func(time.Duration) time.Duration { return 0 }
	if w.hourly {
		schedule = func(time.Duration) time.Duration { return time.Hour }
	}
	if w.elapsed != nil {
		inner := schedule
		schedule = func(since time.Duration) time.Duration {
			*w.elapsed = append(*w.elapsed, since)
			return inner(since)
		}
	}

	var out bytes.Buffer
	err := watch(s, start, &out, watchOpts{pollSchedule: schedule, now: s.now, isTTY: w.tty, ctx: ctx})

	if len(s.asked) != len(answers) {
		t.Errorf("ListEmails called %d times, want %d", len(s.asked), len(answers))
	}
	for i, address := range s.asked {
		if address != start.Address {
			t.Errorf("poll %d asked for %q, want %q", i+1, address, start.Address)
		}
	}
	return out.String(), err
}

func watchRunning(t *testing.T, start api.Email, answers ...answer) (string, error) {
	t.Helper()
	return watchRun{}.run(t, start, answers...)
}

// conf builds a confirmation, an empty string standing for null.
func conf(lastSent, linkExpires, pending string) *api.EmailConfirmation {
	opt := func(s string) *string {
		if s == "" {
			return nil
		}
		return ptr(s)
	}
	return &api.EmailConfirmation{LastSentAt: opt(lastSent), LinkExpiresAt: opt(linkExpires), Pending: opt(pending)}
}

func entry(state string, c *api.EmailConfirmation) api.Email {
	return api.Email{Address: watched, State: state, Confirmation: c}
}

// poll answers with the watched address alone.
func poll(state string, c *api.EmailConfirmation) answer {
	return answer{emails: []api.Email{entry(state, c)}}
}

func confirmedPoll() answer { return poll("confirmed", conf(sentBefore, "", "")) }

func failed(err error) answer { return answer{err: err} }

// The lines the watch prints for the watched address.
const (
	confirmedLines = "✓ confirmed: info@example.org\n" +
		"Forms whose to= names info@example.org now mail it.\n"
	declinedLine = "✗ info@example.org declined. Name another address in to=.\n"
	bouncedLine  = "✗ the confirmation mail to info@example.org bounced. Check the address, and name another in to= if it is wrong; if it is right, run this again with --resend later.\n"
	notSentLine  = "✗ the confirmation link to info@example.org could not be sent. Run `kamakiri email register info@example.org --resend` to send a new one.\n"
	expiredLine  = "✗ the confirmation link to info@example.org expired without a click. Run `kamakiri email register info@example.org` again to send a new one.\n"
	stoppedLine  = "Stopped watching. The registration stands; run `kamakiri email register info@example.org` again to resume.\n"
	failedLine   = "  (status fetch failed: connection refused)\n"
)

func sendingFrame(elapsed string) string {
	return "  ⧗ sending the confirmation link to info@example.org… still monitoring (" + elapsed + " elapsed).\n"
}

func noticeFrame(elapsed string) string {
	return "  ⧗ the confirmation link to info@example.org waits for a deploy notice to go out first… still monitoring (" + elapsed + " elapsed).\n"
}

func queuedFrame(reason, elapsed string) string {
	return "  ⧗ the confirmation link to info@example.org is queued (" + reason + ")… still monitoring (" + elapsed + " elapsed).\n"
}

func waitingFrame(elapsed string) string {
	return "  ⧗ waiting for info@example.org to confirm… still monitoring (" + elapsed + " elapsed).\n"
}

const soon = "under a minute"

var errRefused = errors.New("connection refused")

func checkOutput(t *testing.T, got, want string) {
	t.Helper()
	if got != want {
		t.Errorf("output:\n%s\nwant:\n%s", got, want)
	}
}

func checkErr(t *testing.T, got, want error) {
	t.Helper()
	if !errors.Is(got, want) {
		t.Errorf("watch() error = %v, want %v", got, want)
	}
}

func checkErrText(t *testing.T, got error, want string) {
	t.Helper()
	if got == nil || got.Error() != want {
		t.Errorf("watch() error = %v, want %q", got, want)
	}
}

func TestWatchEndsWhenTheAddressConfirms(t *testing.T) {
	start := entry("waiting", conf(sentBefore, linksLive, ""))
	out, err := watchRunning(t, start, poll("waiting", conf(sentBefore, linksLive, "")), confirmedPoll())
	if err != nil {
		t.Errorf("watch() error = %v, want nil", err)
	}
	checkOutput(t, out, waitingFrame(soon)+confirmedLines)
}

func TestWatchEndsWhenTheAddressDeclines(t *testing.T) {
	start := entry("waiting", conf(sentBefore, linksLive, ""))
	out, err := watchRunning(t, start, poll("waiting", conf(sentBefore, linksLive, "")), poll("declined", conf(sentBefore, "", "")))
	checkErr(t, err, ErrReported)
	checkOutput(t, out, waitingFrame(soon)+declinedLine)
}

func TestWatchFromAWaitingAddressEndsWhenItBounces(t *testing.T) {
	start := entry("waiting", conf(sentBefore, linksLive, ""))
	out, err := watchRunning(t, start, poll("bouncing", conf(sentBefore, linksLive, "")))
	checkErr(t, err, ErrReported)
	checkOutput(t, out, bouncedLine)
}

// A wait that began on a bouncing address waits through a bounce older than
// the last mail, or none: the owner's click on a link already sent clears it.
func TestWatchFromABouncingAddressWaitsThroughTheBounce(t *testing.T) {
	for name, bouncedAt := range map[string]string{"no bounce": "", "a bounce before the last mail": "2026-11-26T02:00:00Z", "a bounce time that does not parse": "lately"} {
		t.Run(name, func(t *testing.T) {
			c := func() *api.EmailConfirmation {
				c := conf(sentBefore, linksLive, "")
				if bouncedAt != "" {
					c.LastBouncedAt = ptr(bouncedAt)
				}
				return c
			}
			start := entry("bouncing", c())
			out, err := watchRunning(t, start, poll("bouncing", c()), poll("bouncing", c()), confirmedPoll())
			if err != nil {
				t.Errorf("watch() error = %v, want nil", err)
			}
			checkOutput(t, out, waitingFrame(soon)+waitingFrame(soon)+confirmedLines)
		})
	}
}

// bouncedConf is c with its last bounce at bouncedAt.
func bouncedConf(c *api.EmailConfirmation, bouncedAt string) *api.EmailConfirmation {
	c.LastBouncedAt = ptr(bouncedAt)
	return c
}

// A wait that began on a bouncing address ends on a bounce once its followed
// mail is known handed over and the last bounce is later than the last mail:
// the mail it follows, or the one it found already sent, bounced.
func TestWatchFromABouncingAddressEndsOnABounceAfterTheLastMail(t *testing.T) {
	const bouncedLater = "2026-11-26T03:02:00Z"
	t.Run("a followed mail handed over, then bounced", func(t *testing.T) {
		start := entry("bouncing", bouncedConf(conf(sentBefore, "", "sending"), "2026-11-26T02:00:00Z"))
		out, err := watchRunning(t, start,
			poll("bouncing", bouncedConf(conf(sentBefore, "", "sending"), "2026-11-26T02:00:00Z")),
			poll("bouncing", bouncedConf(conf(sentDuring, linksLive, ""), "2026-11-26T02:00:00Z")),
			poll("bouncing", bouncedConf(conf(sentDuring, linksLive, ""), bouncedLater)))
		checkErr(t, err, ErrReported)
		checkOutput(t, out, sendingFrame(soon)+waitingFrame(soon)+bouncedLine)
	})
	t.Run("a mail already sent, then bounced", func(t *testing.T) {
		start := entry("bouncing", conf(sentBefore, linksLive, ""))
		out, err := watchRunning(t, start, poll("bouncing", bouncedConf(conf(sentBefore, linksLive, ""), bouncedLater)))
		checkErr(t, err, ErrReported)
		checkOutput(t, out, bouncedLine)
	})
	t.Run("a bounce after the last mail ends on the bounce before the links' end", func(t *testing.T) {
		start := entry("bouncing", conf(sentBefore, linksGone, ""))
		out, err := watchRunning(t, start, poll("bouncing", bouncedConf(conf(sentBefore, linksGone, ""), bouncedLater)))
		checkErr(t, err, ErrReported)
		checkOutput(t, out, bouncedLine)
	})
	t.Run("a bounce and no mail ever sent reads as a bounce after the last mail", func(t *testing.T) {
		start := entry("bouncing", conf("", linksLive, ""))
		out, err := watchRunning(t, start, poll("bouncing", bouncedConf(conf("", linksLive, ""), bouncedLater)))
		checkErr(t, err, ErrReported)
		checkOutput(t, out, bouncedLine)
	})
	t.Run("a bounce at the very time of the last mail is not after it", func(t *testing.T) {
		start := entry("bouncing", conf(sentBefore, linksLive, ""))
		out, err := watchRunning(t, start, poll("bouncing", bouncedConf(conf(sentBefore, linksLive, ""), sentBefore)), confirmedPoll())
		if err != nil {
			t.Errorf("watch() error = %v, want nil", err)
		}
		checkOutput(t, out, waitingFrame(soon)+confirmedLines)
	})
}

// No bounce end is judged while a mail is on its way, or while the two polls
// that tell whether a followed mail was handed over are still out: a later
// bounce then belongs to an earlier mail.
func TestWatchFromABouncingAddressJudgesNoBounceWhileAMailIsOnItsWay(t *testing.T) {
	const bouncedLater = "2026-11-26T03:02:00Z"
	t.Run("a mail pending", func(t *testing.T) {
		start := entry("bouncing", conf(sentBefore, "", "sending"))
		out, err := watchRunning(t, start,
			poll("bouncing", bouncedConf(conf(sentBefore, "", "sending"), bouncedLater)),
			poll("bouncing", bouncedConf(queuedConf(sentBefore, dailyQueue), bouncedLater)),
			confirmedPoll())
		if err != nil {
			t.Errorf("watch() error = %v, want nil", err)
		}
		checkOutput(t, out, sendingFrame(soon)+queuedFrame(dailyReason, soon)+confirmedLines)
	})
	t.Run("a followed mail not yet seen handed over", func(t *testing.T) {
		start := entry("bouncing", conf(sentBefore, "", "sending"))
		out, err := watchRunning(t, start,
			poll("bouncing", bouncedConf(conf(sentBefore, linksLive, ""), bouncedLater)),
			poll("bouncing", bouncedConf(conf(sentBefore, linksLive, ""), bouncedLater)))
		checkErr(t, err, ErrReported)
		checkOutput(t, out, sendingFrame(soon)+notSentLine)
	})
}

// A queued mail gets its own frame, with its reason read on every poll, and is
// followed as a mail being sent is: no links' end is judged while it waits.
func TestWatchShowsAQueuedMail(t *testing.T) {
	start := entry("waiting", queuedConf(sentBefore, dailyQueue))
	out, err := watchRunning(t, start,
		poll("waiting", queuedConf(sentBefore, dailyQueue)),
		poll("waiting", queuedConf(sentBefore, unansweredQueue)),
		poll("waiting", conf(sentBefore, "", "sending")),
		poll("waiting", conf(sentDuring, linksLive, "")),
		confirmedPoll())
	if err != nil {
		t.Errorf("watch() error = %v, want nil", err)
	}
	checkOutput(t, out, queuedFrame(dailyReason, soon)+queuedFrame(unansweredReason, soon)+sendingFrame(soon)+waitingFrame(soon)+confirmedLines)
}

// The links' end is read only when nothing is pending: a mail being sent or
// queued is followed even when the confirmation carries a link time already
// past, a fixture the server never sends.
func TestWatchReadsNoLinkTimeWhileAMailIsPending(t *testing.T) {
	queuedPast := queuedConf(sentBefore, dailyQueue)
	queuedPast.LinkExpiresAt = ptr(linksGone)
	start := entry("waiting", conf(sentBefore, linksGone, "sending"))
	out, err := watchRunning(t, start,
		poll("waiting", conf(sentBefore, linksGone, "sending")),
		poll("waiting", queuedPast),
		poll("waiting", conf(sentDuring, linksLive, "")),
		confirmedPoll())
	if err != nil {
		t.Errorf("watch() error = %v, want nil", err)
	}
	checkOutput(t, out, sendingFrame(soon)+queuedFrame(dailyReason, soon)+waitingFrame(soon)+confirmedLines)
}

// A queued mail that goes with no mail handed over was dropped unsent, and
// ends as a mail that could not be sent does, the first such poll keeping the
// queued frame.
func TestWatchEndsWhenAQueuedMailIsDropped(t *testing.T) {
	start := entry("waiting", queuedConf(sentBefore, dailyQueue))
	out, err := watchRunning(t, start,
		poll("waiting", conf(sentBefore, linksLive, "")),
		poll("waiting", conf(sentBefore, linksLive, "")))
	checkErr(t, err, ErrReported)
	checkOutput(t, out, queuedFrame(dailyReason, soon)+notSentLine)
}

// A queued mail whose answer leaves out why reads as a mail being sent.
func TestWatchReadsAQueuedMailWithoutItsReasonAsSending(t *testing.T) {
	start := entry("waiting", conf(sentBefore, "", "queued"))
	out, err := watchRunning(t, start, poll("waiting", conf(sentBefore, "", "queued")), confirmedPoll())
	if err != nil {
		t.Errorf("watch() error = %v, want nil", err)
	}
	checkOutput(t, out, sendingFrame(soon)+confirmedLines)
}

func TestWatchFromABouncingAddressFollowsItsMail(t *testing.T) {
	start := entry("bouncing", conf(sentBefore, linksGone, "sending"))
	out, err := watchRunning(t, start,
		poll("bouncing", conf(sentBefore, linksGone, "")),
		poll("bouncing", conf(sentBefore, linksGone, "")))
	checkErr(t, err, ErrReported)
	checkOutput(t, out, sendingFrame(soon)+notSentLine)
}

func TestWatchEndsWhenTheAddressIsNoLongerListed(t *testing.T) {
	other := api.Email{Address: "other@example.org", State: "waiting", Confirmation: conf(sentBefore, linksLive, "")}
	for name, emails := range map[string][]api.Email{
		"an empty list":         {},
		"another address alone": {other},
	} {
		t.Run(name, func(t *testing.T) {
			start := entry("waiting", conf(sentBefore, linksLive, ""))
			out, err := watchRunning(t, start, answer{emails: emails})
			checkErrText(t, err, "info@example.org is no longer registered on this account.")
			checkOutput(t, out, "")
		})
	}
}

// The entry is the one for the watched address wherever it sits in the list.
func TestWatchFindsTheAddressAmongOthers(t *testing.T) {
	other := api.Email{Address: "other@example.org", State: "confirmed"}
	start := entry("waiting", conf(sentBefore, linksLive, ""))
	out, err := watchRunning(t, start,
		answer{emails: []api.Email{other, entry("waiting", conf(sentBefore, linksLive, ""))}},
		answer{emails: []api.Email{other, entry("declined", nil)}})
	checkErr(t, err, ErrReported)
	checkOutput(t, out, waitingFrame(soon)+declinedLine)
}

func TestWatchEndsOnAStateItDoesNotKnow(t *testing.T) {
	cases := map[string]string{
		"paused":        "info@example.org is in a state this version of kamakiri does not know (paused). Run `kamakiri email list` to see it.",
		"login_address": "info@example.org is in a state this version of kamakiri does not know (login_address). Run `kamakiri email list` to see it.",
		"odd\x1b[0m":    "info@example.org is in a state this version of kamakiri does not know (odd\\x1B[0m). Run `kamakiri email list` to see it.",
	}
	for state, want := range cases {
		t.Run(state, func(t *testing.T) {
			start := entry("waiting", conf(sentBefore, linksLive, ""))
			out, err := watchRunning(t, start, poll("waiting", conf(sentBefore, linksLive, "")), poll(state, nil))
			checkErrText(t, err, want)
			checkOutput(t, out, waitingFrame(soon))
		})
	}
}

func TestWatchGivesUpAfterTenFailedReadsRunning(t *testing.T) {
	start := entry("waiting", conf(sentBefore, linksLive, ""))
	answers := []answer{poll("waiting", conf(sentBefore, linksLive, ""))}
	for range 9 {
		answers = append(answers, failed(errRefused))
	}
	answers = append(answers, failed(&api.ErrorResponse{Code: "email_rate_limited", Message: "raw"}))

	out, err := watchRunning(t, start, answers...)
	checkErrText(t, err, "could not read the address's state 10 times running, so the wait stopped. "+
		"The registration stands; run `kamakiri email register info@example.org` again to resume. "+
		"Last error: you're registering addresses very frequently. Wait a moment and try again")
	checkOutput(t, out, waitingFrame(soon)+strings.Repeat(failedLine, 9)+
		"  (status fetch failed: you're registering addresses very frequently. Wait a moment and try again)\n")
	const last = "you're registering addresses very frequently. Wait a moment and try again"
	if cause := errors.Unwrap(err); cause == nil || cause.Error() != last {
		t.Errorf("errors.Unwrap(watch() error) = %v, want the mapped last error %q", cause, last)
	}
}

func TestWatchCountsOnlyFailedReadsRunning(t *testing.T) {
	start := entry("waiting", conf(sentBefore, linksLive, ""))
	var answers []answer
	for range 9 {
		answers = append(answers, failed(errRefused))
	}
	answers = append(answers, poll("waiting", conf(sentBefore, linksLive, "")))
	for range 9 {
		answers = append(answers, failed(errRefused))
	}
	answers = append(answers, confirmedPoll())

	out, err := watchRunning(t, start, answers...)
	if err != nil {
		t.Errorf("watch() error = %v, want nil", err)
	}
	checkOutput(t, out, strings.Repeat(failedLine, 9)+waitingFrame(soon)+strings.Repeat(failedLine, 9)+confirmedLines)
}

// A version refusal ends the watch on the poll that carries it, returned bare
// for the command to print, with no failure line.
func TestWatchEndsAtOnceOnAVersionRefusal(t *testing.T) {
	start := entry("waiting", conf(sentBefore, linksLive, ""))
	out, err := watchRunning(t, start, poll("waiting", conf(sentBefore, linksLive, "")), failed(api.ErrUpgradeRequired))
	if err != api.ErrUpgradeRequired {
		t.Errorf("watch() error = %v, want api.ErrUpgradeRequired bare", err)
	}
	checkOutput(t, out, waitingFrame(soon))
}

func TestWatchStopsOnInterrupt(t *testing.T) {
	start := entry("waiting", conf(sentBefore, linksLive, ""))
	out, err := watchRun{hourly: true}.run(t, start,
		answer{emails: []api.Email{entry("waiting", conf(sentBefore, linksLive, ""))}, cancel: true})
	checkErr(t, err, ErrWatchInterrupted)
	checkOutput(t, out, waitingFrame(soon)+stoppedLine)
}

// An interrupt between a failed read and the next is reported the same way.
func TestWatchStopsOnInterruptAfterAFailedRead(t *testing.T) {
	start := entry("waiting", conf(sentBefore, linksLive, ""))
	out, err := watchRun{hourly: true}.run(t, start, answer{err: errRefused, cancel: true})
	checkErr(t, err, ErrWatchInterrupted)
	checkOutput(t, out, failedLine+stoppedLine)
}

// A followed mail handed over to the mail service leaves the wait on the click,
// whether the registration's answer or a later poll began following it.
func TestWatchFollowsAMailUntilItIsHandedOver(t *testing.T) {
	t.Run("from the registration's answer", func(t *testing.T) {
		start := entry("waiting", conf("", "", "sending"))
		out, err := watchRunning(t, start,
			poll("waiting", conf("", "", "sending")),
			poll("waiting", conf(sentDuring, linksLive, "")),
			confirmedPoll())
		if err != nil {
			t.Errorf("watch() error = %v, want nil", err)
		}
		checkOutput(t, out, sendingFrame(soon)+waitingFrame(soon)+confirmedLines)
	})
	t.Run("from a poll", func(t *testing.T) {
		start := entry("waiting", conf(sentBefore, linksLive, ""))
		out, err := watchRunning(t, start,
			poll("waiting", conf(sentBefore, linksLive, "sending")),
			poll("waiting", conf(sentDuring, linksLive, "")),
			confirmedPoll())
		if err != nil {
			t.Errorf("watch() error = %v, want nil", err)
		}
		checkOutput(t, out, sendingFrame(soon)+waitingFrame(soon)+confirmedLines)
	})
	// Once handed over, the mail is no longer followed, so later polls showing
	// the same last_sent_at are the wait for the click, not a mail unsent.
	t.Run("and then no longer followed", func(t *testing.T) {
		start := entry("waiting", conf("", "", "sending"))
		out, err := watchRunning(t, start,
			poll("waiting", conf(sentDuring, linksLive, "")),
			poll("waiting", conf(sentDuring, linksLive, "")),
			poll("waiting", conf(sentDuring, linksLive, "")),
			confirmedPoll())
		if err != nil {
			t.Errorf("watch() error = %v, want nil", err)
		}
		checkOutput(t, out, waitingFrame(soon)+waitingFrame(soon)+waitingFrame(soon)+confirmedLines)
	})
}

// A followed mail whose last_sent_at never moves could not be sent, but only
// two polls running say so: the first keeps the frame it had.
func TestWatchEndsOnAFollowedMailNotSentOnTheSecondPoll(t *testing.T) {
	t.Run("from the registration's answer", func(t *testing.T) {
		start := entry("waiting", conf(sentBefore, linksLive, "sending"))
		out, err := watchRunning(t, start,
			poll("waiting", conf(sentBefore, linksLive, "")),
			poll("waiting", conf(sentBefore, linksLive, "")))
		checkErr(t, err, ErrReported)
		checkOutput(t, out, sendingFrame(soon)+notSentLine)
	})
	t.Run("from a poll", func(t *testing.T) {
		start := entry("waiting", conf(sentBefore, linksLive, ""))
		out, err := watchRunning(t, start,
			poll("waiting", conf(sentBefore, linksLive, "sending")),
			poll("waiting", conf(sentBefore, linksLive, "")),
			poll("waiting", conf(sentBefore, linksLive, "")))
		checkErr(t, err, ErrReported)
		checkOutput(t, out, sendingFrame(soon)+sendingFrame(soon)+notSentLine)
	})
}

// One poll can catch a hand-over half done; the next shows it whole.
func TestWatchOnePollUnchangedThenTheHandOver(t *testing.T) {
	t.Run("from the registration's answer", func(t *testing.T) {
		start := entry("waiting", conf(sentBefore, linksLive, "sending"))
		out, err := watchRunning(t, start,
			poll("waiting", conf(sentBefore, linksLive, "")),
			poll("waiting", conf(sentDuring, linksLive, "")),
			confirmedPoll())
		if err != nil {
			t.Errorf("watch() error = %v, want nil", err)
		}
		checkOutput(t, out, sendingFrame(soon)+waitingFrame(soon)+confirmedLines)
	})
	t.Run("from a poll", func(t *testing.T) {
		start := entry("waiting", conf(sentBefore, linksLive, ""))
		out, err := watchRunning(t, start,
			poll("waiting", conf(sentBefore, linksLive, "sending")),
			poll("waiting", conf(sentBefore, linksLive, "")),
			poll("waiting", conf(sentDuring, linksLive, "")),
			confirmedPoll())
		if err != nil {
			t.Errorf("watch() error = %v, want nil", err)
		}
		checkOutput(t, out, sendingFrame(soon)+sendingFrame(soon)+waitingFrame(soon)+confirmedLines)
	})
}

// A poll that shows the mail on its way again restarts the count.
func TestWatchRestartsTheCountWhenTheMailIsOnItsWayAgain(t *testing.T) {
	start := entry("waiting", conf(sentBefore, linksLive, "sending"))
	out, err := watchRunning(t, start,
		poll("waiting", conf(sentBefore, linksLive, "")),
		poll("waiting", conf(sentBefore, linksLive, "sending")),
		poll("waiting", conf(sentBefore, linksLive, "")),
		confirmedPoll())
	if err != nil {
		t.Errorf("watch() error = %v, want nil", err)
	}
	checkOutput(t, out, sendingFrame(soon)+sendingFrame(soon)+sendingFrame(soon)+confirmedLines)
}

// A mail held behind a deploy notice whose hold vanishes with no mail sent
// could not be sent, and the first such poll keeps the deploy-notice frame.
func TestWatchEndsWhenAHeldMailsHoldVanishes(t *testing.T) {
	t.Run("from the registration's answer", func(t *testing.T) {
		start := entry("waiting", conf("", "", "after_notice"))
		out, err := watchRunning(t, start,
			poll("waiting", conf("", "", "after_notice")),
			poll("waiting", conf("", "", "")),
			poll("waiting", conf("", "", "")))
		checkErr(t, err, ErrReported)
		checkOutput(t, out, noticeFrame(soon)+noticeFrame(soon)+notSentLine)
	})
	t.Run("from a poll", func(t *testing.T) {
		start := entry("waiting", conf(sentBefore, linksLive, ""))
		out, err := watchRunning(t, start,
			poll("waiting", conf(sentBefore, linksLive, "after_notice")),
			poll("waiting", conf(sentBefore, linksLive, "")),
			poll("waiting", conf(sentBefore, linksLive, "")))
		checkErr(t, err, ErrReported)
		checkOutput(t, out, noticeFrame(soon)+noticeFrame(soon)+notSentLine)
	})
}

// Not following a mail, the wait ends once the links stop working: at a
// link_expires_at that is not after the clock, so a time equal to it has ended.
func TestWatchEndsWhenTheLinksEnd(t *testing.T) {
	const expires = "2026-11-26T03:05:00Z"
	start := entry("waiting", conf(sentBefore, expires, ""))
	out, err := watchRunning(t, start,
		poll("waiting", conf(sentBefore, expires, "")),
		answer{emails: []api.Email{entry("waiting", conf(sentBefore, expires, ""))}, after: 5*time.Minute - time.Second},
		answer{emails: []api.Email{entry("waiting", conf(sentBefore, expires, ""))}, after: time.Second})
	checkErr(t, err, ErrReported)
	checkOutput(t, out, waitingFrame(soon)+waitingFrame("4m")+expiredLine)
}

// An address with no link_expires_at, or no confirmation at all, has no link
// that works, so a wait not following a mail ends on it.
func TestWatchEndsWhenNoLinkWorks(t *testing.T) {
	for name, c := range map[string]*api.EmailConfirmation{
		"no link_expires_at": conf(sentBefore, "", ""),
		"no confirmation":    nil,
	} {
		t.Run(name, func(t *testing.T) {
			start := entry("waiting", conf(sentBefore, linksLive, ""))
			out, err := watchRunning(t, start, poll("waiting", conf(sentBefore, linksLive, "")), poll("waiting", c))
			checkErr(t, err, ErrReported)
			checkOutput(t, out, waitingFrame(soon)+expiredLine)
		})
	}
}

// A time that does not parse reads as links still working.
func TestWatchKeepsWaitingOnALinkTimeItCannotRead(t *testing.T) {
	start := entry("waiting", conf(sentBefore, linksLive, ""))
	out, err := watchRunning(t, start, poll("waiting", conf(sentBefore, "soon", "")), confirmedPoll())
	if err != nil {
		t.Errorf("watch() error = %v, want nil", err)
	}
	checkOutput(t, out, waitingFrame(soon)+confirmedLines)
}

// A registration after the links ended takes a mail on while the address still
// shows the earlier mail's last_sent_at: that is the baseline, so the new mail
// is handed over only when last_sent_at moves past it.
func TestWatchBaselineFromTheRegistrationsAnswer(t *testing.T) {
	t.Run("handed over", func(t *testing.T) {
		start := entry("waiting", conf(sentBefore, linksGone, "sending"))
		out, err := watchRunning(t, start,
			poll("waiting", conf(sentBefore, linksGone, "sending")),
			poll("waiting", conf(sentDuring, linksLive, "")),
			confirmedPoll())
		if err != nil {
			t.Errorf("watch() error = %v, want nil", err)
		}
		checkOutput(t, out, sendingFrame(soon)+waitingFrame(soon)+confirmedLines)
	})
	t.Run("not sent", func(t *testing.T) {
		start := entry("waiting", conf(sentBefore, linksGone, "sending"))
		out, err := watchRunning(t, start,
			poll("waiting", conf(sentBefore, linksGone, "")),
			poll("waiting", conf(sentBefore, linksGone, "")))
		checkErr(t, err, ErrReported)
		checkOutput(t, out, sendingFrame(soon)+notSentLine)
	})
}

// A mail handed over while the wait follows none, one a deploy sent say, moves
// the baseline, so a later followed mail that is not sent is not mistaken for a
// hand-over by comparison with the older time.
func TestWatchBaselineMovesWhileNotFollowing(t *testing.T) {
	start := entry("waiting", conf(sentBefore, linksLive, ""))
	out, err := watchRunning(t, start,
		poll("waiting", conf(sentDuring, linksLive, "")),
		poll("waiting", conf(sentDuring, linksLive, "sending")),
		poll("waiting", conf(sentDuring, linksLive, "")),
		poll("waiting", conf(sentDuring, linksLive, "")))
	checkErr(t, err, ErrReported)
	checkOutput(t, out, waitingFrame(soon)+sendingFrame(soon)+sendingFrame(soon)+notSentLine)
}

func TestWatchFramesFollowTheMail(t *testing.T) {
	start := entry("waiting", conf("", "", "after_notice"))
	out, err := watchRunning(t, start,
		poll("waiting", conf("", "", "after_notice")),
		poll("waiting", conf("", "", "sending")),
		poll("waiting", conf(sentDuring, linksLive, "")),
		confirmedPoll())
	if err != nil {
		t.Errorf("watch() error = %v, want nil", err)
	}
	checkOutput(t, out, noticeFrame(soon)+sendingFrame(soon)+waitingFrame(soon)+confirmedLines)
}

// A pending value this version does not know reads as a mail being sent, and
// is followed like one.
func TestWatchTreatsAnUnknownPendingAsSending(t *testing.T) {
	start := entry("waiting", conf(sentBefore, linksLive, ""))
	out, err := watchRunning(t, start,
		poll("waiting", conf(sentBefore, linksLive, "relaying")),
		poll("waiting", conf(sentBefore, linksLive, "")),
		poll("waiting", conf(sentBefore, linksLive, "")))
	checkErr(t, err, ErrReported)
	checkOutput(t, out, sendingFrame(soon)+sendingFrame(soon)+notSentLine)
}

func TestWatchFramesShowTheElapsedTime(t *testing.T) {
	start := entry("waiting", conf(sentBefore, linksLive, ""))
	at := func(after time.Duration) answer {
		return answer{emails: []api.Email{entry("waiting", conf(sentBefore, linksLive, ""))}, after: after}
	}
	out, err := watchRunning(t, start, at(59*time.Second), at(time.Second), at(2*time.Minute), at(2*time.Hour+2*time.Minute), confirmedPoll())
	if err != nil {
		t.Errorf("watch() error = %v, want nil", err)
	}
	checkOutput(t, out, waitingFrame(soon)+waitingFrame("1m")+waitingFrame("3m")+waitingFrame("2h 05m")+confirmedLines)
}

// A failed read is not a poll: it neither ends a followed mail's count nor
// restarts it.
func TestWatchFailedReadLeavesTheCountAlone(t *testing.T) {
	start := entry("waiting", conf(sentBefore, linksLive, "sending"))
	out, err := watchRunning(t, start,
		poll("waiting", conf(sentBefore, linksLive, "")),
		failed(errRefused),
		poll("waiting", conf(sentBefore, linksLive, "")))
	checkErr(t, err, ErrReported)
	checkOutput(t, out, sendingFrame(soon)+failedLine+notSentLine)
}

// The cadence comes from the schedule, asked once per poll, a failed read
// included, with the time since the watch began.
func TestWatchAsksTheScheduleOncePerPollWithTheTimeSinceEntry(t *testing.T) {
	start := entry("waiting", conf(sentBefore, linksLive, ""))
	waiting := func(after time.Duration) answer {
		return answer{emails: []api.Email{entry("waiting", conf(sentBefore, linksLive, ""))}, after: after}
	}
	var asked []time.Duration
	_, err := watchRun{elapsed: &asked}.run(t, start,
		waiting(0),
		waiting(30*time.Second),
		answer{err: errRefused, after: 45 * time.Second},
		waiting(time.Hour),
		confirmedPoll())
	if err != nil {
		t.Errorf("watch() error = %v, want nil", err)
	}
	want := []time.Duration{0, 30 * time.Second, 75 * time.Second, time.Hour + 75*time.Second, time.Hour + 75*time.Second}
	if !slices.Equal(asked, want) {
		t.Errorf("schedule asked about %v, want %v", asked, want)
	}
}

func TestWatchOnATerminalRedrawsTheFrameInPlace(t *testing.T) {
	const rewind = "\033[1A\033[J"
	start := entry("waiting", conf(sentBefore, linksLive, "sending"))
	out, err := watchRun{tty: true}.run(t, start,
		poll("waiting", conf(sentBefore, linksLive, "sending")),
		poll("waiting", conf(sentDuring, linksLive, "")),
		failed(errRefused),
		poll("waiting", conf(sentDuring, linksLive, "")),
		confirmedPoll())
	if err != nil {
		t.Errorf("watch() error = %v, want nil", err)
	}
	checkOutput(t, out, sendingFrame(soon)+rewind+waitingFrame(soon)+rewind+failedLine+
		waitingFrame(soon)+rewind+confirmedLines)
}

func TestWatchOnATerminalClearsTheFrameBeforeEachEnd(t *testing.T) {
	const rewind = "\033[1A\033[J"
	waiting := poll("waiting", conf(sentBefore, linksLive, ""))
	cases := []struct {
		name string
		last answer
		want string
		err  string
	}{
		{"declined", poll("declined", nil), declinedLine, ErrReported.Error()},
		{"bounced", poll("bouncing", conf(sentBefore, linksLive, "")), bouncedLine, ErrReported.Error()},
		{"expired", poll("waiting", conf(sentBefore, "", "")), expiredLine, ErrReported.Error()},
		{"not listed", answer{emails: []api.Email{}}, "", "info@example.org is no longer registered on this account."},
		{"unknown state", poll("paused", nil), "", "info@example.org is in a state this version of kamakiri does not know (paused). Run `kamakiri email list` to see it."},
		{"version refusal", failed(api.ErrUpgradeRequired), "", api.ErrUpgradeRequired.Error()},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			start := entry("waiting", conf(sentBefore, linksLive, ""))
			out, err := watchRun{tty: true}.run(t, start, waiting, tc.last)
			checkErrText(t, err, tc.err)
			checkOutput(t, out, waitingFrame(soon)+rewind+tc.want)
		})
	}

	t.Run("could not be sent", func(t *testing.T) {
		start := entry("waiting", conf(sentBefore, linksLive, "sending"))
		out, err := watchRun{tty: true}.run(t, start,
			poll("waiting", conf(sentBefore, linksLive, "")),
			poll("waiting", conf(sentBefore, linksLive, "")))
		checkErr(t, err, ErrReported)
		checkOutput(t, out, sendingFrame(soon)+rewind+notSentLine)
	})

	t.Run("ten failed reads", func(t *testing.T) {
		start := entry("waiting", conf(sentBefore, linksLive, ""))
		answers := []answer{waiting}
		for range 10 {
			answers = append(answers, failed(errRefused))
		}
		out, err := watchRun{tty: true}.run(t, start, answers...)
		if err == nil {
			t.Fatal("watch() error = nil, want the give-up error")
		}
		checkOutput(t, out, waitingFrame(soon)+rewind+strings.Repeat(failedLine, 10))
	})

	t.Run("interrupt", func(t *testing.T) {
		start := entry("waiting", conf(sentBefore, linksLive, ""))
		out, err := watchRun{tty: true, hourly: true}.run(t, start,
			answer{emails: []api.Email{entry("waiting", conf(sentBefore, linksLive, ""))}, cancel: true})
		checkErr(t, err, ErrWatchInterrupted)
		checkOutput(t, out, waitingFrame(soon)+rewind+stoppedLine)
	})
}

// The address is shown escaped in every line, and asked for as given.
func TestWatchEscapesTheAddress(t *testing.T) {
	const raw = "info\x1b[2J@example.org"
	const shown = `info\x1B[2J@example.org`
	start := api.Email{Address: raw, State: "waiting", Confirmation: conf("", "", "sending")}
	at := func(c *api.EmailConfirmation) answer {
		return answer{emails: []api.Email{{Address: raw, State: "waiting", Confirmation: c}}}
	}
	out, err := watchRunning(t, start,
		at(conf("", "", "after_notice")),
		at(conf("", "", "sending")),
		at(conf(sentDuring, linksLive, "")),
		at(conf(sentDuring, "", "")))
	checkErr(t, err, ErrReported)
	want := strings.ReplaceAll(noticeFrame(soon)+sendingFrame(soon)+waitingFrame(soon)+expiredLine, watched, shown)
	checkOutput(t, out, want)

	t.Run("not listed", func(t *testing.T) {
		_, err := watchRunning(t, start, answer{emails: []api.Email{}})
		checkErrText(t, err, shown+" is no longer registered on this account.")
	})
	t.Run("ten failed reads", func(t *testing.T) {
		answers := make([]answer, 10)
		for i := range answers {
			answers[i] = failed(errRefused)
		}
		_, err := watchRunning(t, start, answers...)
		checkErrText(t, err, "could not read the address's state 10 times running, so the wait stopped. "+
			"The registration stands; run `kamakiri email register "+shown+"` again to resume. Last error: connection refused")
	})
	for name, tc := range map[string]struct {
		last answer
		want string
	}{
		"confirmed": {answer{emails: []api.Email{{Address: raw, State: "confirmed"}}}, confirmedLines},
		"declined":  {answer{emails: []api.Email{{Address: raw, State: "declined"}}}, declinedLine},
		"bounced":   {answer{emails: []api.Email{{Address: raw, State: "bouncing"}}}, bouncedLine},
	} {
		t.Run(name, func(t *testing.T) {
			out, _ := watchRunning(t, start, tc.last)
			checkOutput(t, out, strings.ReplaceAll(tc.want, watched, shown))
		})
	}
	t.Run("not sent", func(t *testing.T) {
		out, _ := watchRunning(t, start, at(conf("", "", "")), at(conf("", "", "")))
		checkOutput(t, out, strings.ReplaceAll(sendingFrame(soon)+notSentLine, watched, shown))
	})
	t.Run("unknown state", func(t *testing.T) {
		_, err := watchRunning(t, start, answer{emails: []api.Email{{Address: raw, State: "paused"}}})
		checkErrText(t, err, shown+" is in a state this version of kamakiri does not know (paused). Run `kamakiri email list` to see it.")
	})
	t.Run("interrupt", func(t *testing.T) {
		out, _ := watchRun{hourly: true}.run(t, start,
			answer{emails: []api.Email{{Address: raw, State: "waiting", Confirmation: conf("", "", "sending")}}, cancel: true})
		checkOutput(t, out, strings.ReplaceAll(sendingFrame(soon)+stoppedLine, watched, shown))
	})
}

// One pass in Japanese through every frame, end and returned error, each line
// compared whole.
func TestWatchInJapanese(t *testing.T) {
	useLanguage(t, "ja")
	const (
		notice  = "  ⧗ info@example.org への確認リンクは、デプロイ通知が先に送信されるのを待っています… 引き続き監視しています（経過1分未満）。\n"
		sending = "  ⧗ info@example.org へ確認リンクを送信しています… 引き続き監視しています（経過1分未満）。\n"
		waiting = "  ⧗ info@example.org の確認を待っています… 引き続き監視しています（経過1分未満）。\n"
		failure = "  （状態の取得に失敗しました: connection refused）\n"
	)

	t.Run("frames and the confirmation", func(t *testing.T) {
		start := entry("waiting", conf("", "", "after_notice"))
		out, err := watchRunning(t, start,
			poll("waiting", conf("", "", "after_notice")),
			poll("waiting", conf("", "", "sending")),
			failed(errRefused),
			poll("waiting", conf(sentDuring, linksLive, "")),
			confirmedPoll())
		if err != nil {
			t.Errorf("watch() error = %v, want nil", err)
		}
		checkOutput(t, out, notice+sending+failure+waiting+
			"✓ 確認済み: info@example.org\n"+
			"to= に info@example.org を指定しているフォームから、このアドレスにメールが送信されるようになりました。\n")
	})

	ends := []struct {
		name  string
		start api.Email
		polls []answer
		want  string
	}{
		{"declined", entry("waiting", conf(sentBefore, linksLive, "")), []answer{poll("declined", nil)},
			"✗ info@example.org が受信を拒否しました。to= に別のアドレスを指定してください。\n"},
		{"bounced", entry("waiting", conf(sentBefore, linksLive, "")), []answer{poll("bouncing", nil)},
			"✗ info@example.org への確認メールが不達になりました。アドレスを確認し、誤っている場合は to= に別のアドレスを指定してください。正しい場合は、時間をおいて --resend を付けて再実行してください。\n"},
		{"not sent", entry("waiting", conf("", "", "sending")), []answer{poll("waiting", nil), poll("waiting", nil)},
			sending + "✗ info@example.org への確認リンクを送信できませんでした。新しいリンクを送信するには `kamakiri email register info@example.org --resend` を実行してください。\n"},
		{"dropped", entry("waiting", queuedConf("", unansweredQueue)), []answer{poll("waiting", nil), poll("waiting", nil)},
			"  ⧗ info@example.org への確認リンクは送信待ちです（" + unansweredReasonJA + "）… 引き続き監視しています（経過1分未満）。\n" +
				"✗ info@example.org への確認リンクを送信できませんでした。新しいリンクを送信するには `kamakiri email register info@example.org --resend` を実行してください。\n"},
		{"expired", entry("waiting", conf(sentBefore, linksLive, "")), []answer{poll("waiting", conf(sentBefore, linksGone, ""))},
			"✗ info@example.org への確認リンクは、クリックされないまま期限切れになりました。新しいリンクを送信するには `kamakiri email register info@example.org` を再実行してください。\n"},
	}
	for _, tc := range ends {
		t.Run(tc.name, func(t *testing.T) {
			out, err := watchRunning(t, tc.start, tc.polls...)
			checkErr(t, err, ErrReported)
			checkOutput(t, out, tc.want)
		})
	}

	t.Run("interrupt", func(t *testing.T) {
		start := entry("waiting", conf(sentBefore, linksLive, ""))
		out, err := watchRun{hourly: true}.run(t, start,
			answer{emails: []api.Email{entry("waiting", conf(sentBefore, linksLive, ""))}, cancel: true})
		checkErr(t, err, ErrWatchInterrupted)
		checkOutput(t, out, waiting+"監視を終了しました。登録はそのままです。再開するには `kamakiri email register info@example.org` を再実行してください。\n")
	})

	errs := []struct {
		name  string
		polls []answer
		want  string
	}{
		{"not listed", []answer{{emails: []api.Email{}}},
			"info@example.org はこのアカウントにもう登録されていません。"},
		{"unknown state", []answer{poll("paused", nil)},
			"info@example.org は、このバージョンの kamakiri が認識できない状態（paused）です。`kamakiri email list` で確認してください。"},
		{"ten failed reads", []answer{failed(errRefused), failed(errRefused), failed(errRefused), failed(errRefused), failed(errRefused),
			failed(errRefused), failed(errRefused), failed(errRefused), failed(errRefused), failed(errRefused)},
			"アドレスの状態の取得に10回連続で失敗したため、待機を終了しました。登録はそのままです。再開するには `kamakiri email register info@example.org` を再実行してください。最後のエラー: connection refused"},
	}
	for _, tc := range errs {
		t.Run(tc.name, func(t *testing.T) {
			_, err := watchRunning(t, entry("waiting", conf(sentBefore, linksLive, "")), tc.polls...)
			checkErrText(t, err, tc.want)
		})
	}
}

func TestDefaultPollSchedule(t *testing.T) {
	cases := []struct {
		elapsed time.Duration
		want    time.Duration
	}{
		{0, 5 * time.Second},
		{10*time.Minute - time.Nanosecond, 5 * time.Second},
		{10 * time.Minute, time.Minute},
		{30*time.Minute - time.Nanosecond, time.Minute},
		{30 * time.Minute, 5 * time.Minute},
		{24 * time.Hour, 5 * time.Minute},
	}
	for _, tc := range cases {
		if got := defaultPollSchedule(tc.elapsed); got != tc.want {
			t.Errorf("defaultPollSchedule(%v) = %v, want %v", tc.elapsed, got, tc.want)
		}
	}
}
