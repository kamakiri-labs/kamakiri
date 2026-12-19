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
	"github.com/kamakiri-labs/kamakiri/internal/core"
)

// registrar is the fake client of the register tests. It answers
// RegisterEmail with a fixed reply or error and records each address it is
// called with, and the resend of each call. Its polls, when the test expects a
// wait, are a watch script; a poll with no script fails the test, since the
// command was not to wait.
type registrar struct {
	t          *testing.T
	reply      *api.EmailRegistration
	err        error
	registered []string
	resends    []bool
	polls      *script
}

func (f *registrar) RegisterEmail(address string, resend bool) (*api.EmailRegistration, error) {
	f.registered = append(f.registered, address)
	f.resends = append(f.resends, resend)
	return f.reply, f.err
}

func (f *registrar) ListEmails(address string) ([]api.Email, error) {
	if f.polls == nil {
		f.t.Fatalf("ListEmails(%q) called; the command was not to wait", address)
	}
	return f.polls.ListEmails(address)
}

func replying(reply *api.EmailRegistration) *registrar { return &registrar{reply: reply} }

func refusing(err error) *registrar { return &registrar{err: err} }

// registerRun is how a test runs the command: on a terminal or off one, with
// --resend or without, with --no-wait or without, and with the polls a wait
// gets. The schedule is immediate unless hourly is set, which an interrupt
// test needs so that the cancelled context is the only case ready.
type registerRun struct {
	resend bool
	noWait bool
	tty    bool
	hourly bool
	polls  []answer
}

// registerResult is what one run of the command left behind.
type registerResult struct {
	out string
	err error
	// minted counts the contexts asked for, and released those released.
	minted, released int
}

func (r registerRun) run(t *testing.T, f *registrar, address string) registerResult {
	t.Helper()
	f.t = t
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	s := &script{t: t, answers: r.polls, clock: watchBegan, cancel: cancel}
	if r.polls != nil {
		f.polls = s
	}
	interval := time.Duration(0)
	if r.hourly {
		interval = time.Hour
	}

	var res registerResult
	var out bytes.Buffer
	res.err = register(f, address, &out, registerOpts{
		resend:       r.resend,
		noWait:       r.noWait,
		isTTY:        r.tty,
		now:          s.now,
		pollSchedule: func(time.Duration) time.Duration { return interval },
		signalCtx: func() (context.Context, context.CancelFunc) {
			res.minted++
			return ctx, func() { res.released++ }
		},
	})
	res.out = out.String()
	if len(s.asked) != len(r.polls) {
		t.Errorf("ListEmails called %d times, want %d", len(s.asked), len(r.polls))
	}
	return res
}

// registerOn runs the command with --no-wait, where it prints its lead-in and
// the closing line and returns.
func registerOn(t *testing.T, f *registrar, address string) registerResult {
	t.Helper()
	return registerRun{noWait: true}.run(t, f, address)
}

// The times of the replies here and how they read in JST.
const (
	sentAt     = "2026-11-25T01:15:10Z"
	worksUntil = "2026-12-02T01:15:09Z"
)

// The reasons a queued mail waits, as the server sends them.
var (
	dailyQueue      = &api.EmailQueued{Reason: "account_daily", NotBefore: "2026-11-25T15:00:00Z", Asked: true}
	unansweredQueue = &api.EmailQueued{Reason: "address_unanswered", NotBefore: "2026-12-30T05:00:00Z", Asked: true}
)

// queuedConf is a confirmation whose mail is queued for why, after a last
// mail handed over at lastSent, an empty string standing for null.
func queuedConf(lastSent string, why *api.EmailQueued) *api.EmailConfirmation {
	c := conf(lastSent, "", "queued")
	c.Queued = why
	return c
}

// withBounce is c with its last bounce at bouncedAt.
func withBounce(c *api.EmailConfirmation, bouncedAt string) *api.EmailConfirmation {
	c.LastBouncedAt = &bouncedAt
	return c
}

func reply(registered bool, confirmation string, e api.Email) *api.EmailRegistration {
	return &api.EmailRegistration{Email: e, Registered: registered, Confirmation: confirmation}
}

// The lines the command prints for the watched address.
const (
	oneADay   = "An address receives at most one confirmation link a day, so if info@example.org has already had one today, the link goes out after 00:00 JST.\n"
	mailLines = "We are sending a confirmation link to info@example.org, from Kamakiri, with the subject\n" +
		"\"Confirm mail from Kamakiri forms / Kamakiri のフォームからのメール受信の確認\".\n" +
		oneADay +
		"If it does not arrive, ask the owner of info@example.org to look in spam.\n"
	dailyReason      = "this account has sent its 3 for today"
	unansweredReason = "info@example.org has 3 unanswered confirmation mails from this account; the next can go out on 2026-12-30 at 14:00 JST, or as soon as it answers one"
	queuedLine       = "We will send a confirmation link to info@example.org as soon as the limits on confirmation mails allow (" + dailyReason + ").\n"
	hint             = " If it was lost, run with --resend to send a new one."
	shortBounceLine  = "Mail to info@example.org bounced.\n"
	closingLine      = "Run `kamakiri email register info@example.org` again, or `kamakiri email list`, to see when it confirms.\n"
	safeLine         = "  Safe to close any time (Ctrl-C). Re-run `kamakiri email register info@example.org` to resume.\n"
	bounceLine       = "Mail to info@example.org bounced. A click on the confirm link in a confirmation mail we sent it clears the bounce while the link still works.\n"
	waitingOpen      = "info@example.org is waiting for confirmation."

	oneADayJA   = "確認リンクは1つのアドレスにつき1日1通までのため、info@example.org が本日すでに受け取っている場合、リンクは 00:00 JST 以降に送信されます。\n"
	mailLinesJA = "Kamakiri から info@example.org へ確認リンクを送信しています。件名:\n" +
		"「Confirm mail from Kamakiri forms / Kamakiri のフォームからのメール受信の確認」\n" +
		oneADayJA +
		"届かない場合は、info@example.org の持ち主に迷惑メールフォルダを確認してもらってください。\n"
	dailyReasonJA      = "このアカウントは本日分の3通を送信済みです"
	unansweredReasonJA = "info@example.org にはこのアカウントからの未応答の確認メールが3通あるため、次の送信は 2026-12-30 14:00（JST）以降、またはいずれかに応答した時点になります"
	queuedLineJA       = "確認メールの送信制限の範囲内で送信できるようになり次第、info@example.org へ確認リンクを送信します（" + dailyReasonJA + "）。\n"
	hintJA             = "リンクが見つからない場合は、--resend を付けて実行すると新しいリンクを送信できます。"
	closingLineJA      = "確認されたかどうかは、`kamakiri email register info@example.org` を再実行するか、`kamakiri email list` で確認できます。\n"
	bounceLineJA       = "info@example.org へのメールが不達になりました。送信した確認メールの確認リンクが有効なうちにクリックされると、不達は解除されます。\n"
)

// leadIn is one answer to the registration and the lines it gets before the
// closing line, in both languages.
type leadIn struct {
	name  string
	reply *api.EmailRegistration
	en    string
	ja    string
}

// waitingLeadIns are the lines of an address already waiting, one per row of
// what the answer can say, plus the readings of what does not parse.
func waitingLeadIns() []leadIn {
	waiting := func(c *api.EmailConfirmation) api.Email { return entry("waiting", c) }
	return []leadIn{
		{"a new mail after an earlier one", reply(false, "sending", waiting(conf(sentAt, worksUntil, "sending"))),
			waitingOpen + " The last confirmation link went out on 2026-11-25 at 10:15 JST; we are sending a new one.\n" + mailLines,
			"info@example.org は確認待ちです。最後の確認リンクは 2026-11-25 10:15（JST）に送信されました。新しいリンクを送信しています。\n" + mailLinesJA},
		{"a new mail and none before", reply(false, "sending", waiting(conf("", "", "sending"))),
			"info@example.org is waiting for confirmation, but no confirmation link to it has gone out yet.\n" + mailLines,
			"info@example.org は確認待ちですが、このアドレスへの確認リンクはまだ送信されていません。\n" + mailLinesJA},
		{"a new mail after one whose time does not parse", reply(false, "sending", waiting(conf("yesterday", "", "sending"))),
			"info@example.org is waiting for confirmation, but no confirmation link to it has gone out yet.\n" + mailLines,
			"info@example.org は確認待ちですが、このアドレスへの確認リンクはまだ送信されていません。\n" + mailLinesJA},
		{"a mail held for a deploy notice", reply(false, "none", waiting(conf("", "", "after_notice"))),
			waitingOpen + " We will send it a confirmation link once the notice about the deploy that named it has gone out to your login address.\n",
			"info@example.org は確認待ちです。このアドレスを指定したデプロイについての通知がログインアドレスに送信された後に、確認リンクを送信します。\n"},
		{"a mail held for a deploy notice after an earlier one", reply(false, "none", waiting(conf(sentAt, worksUntil, "after_notice"))),
			waitingOpen + " We will send it a confirmation link once the notice about the deploy that named it has gone out to your login address.\n",
			"info@example.org は確認待ちです。このアドレスを指定したデプロイについての通知がログインアドレスに送信された後に、確認リンクを送信します。\n"},
		{"a mail already on its way", reply(false, "none", waiting(conf(sentAt, worksUntil, "sending"))),
			waitingOpen + " We are sending it a confirmation link.\n" + oneADay,
			"info@example.org は確認待ちです。確認リンクを送信しています。\n" + oneADayJA},
		{"a queued mail without its reason", reply(false, "none", waiting(conf("", "", "queued"))),
			waitingOpen + " We are sending it a confirmation link.\n" + oneADay,
			"info@example.org は確認待ちです。確認リンクを送信しています。\n" + oneADayJA},
		{"a mail sent, with links that work until a time", reply(false, "none", waiting(conf(sentAt, worksUntil, ""))),
			waitingOpen + " We sent a confirmation link on 2026-11-25 at 10:15 JST. It works until 2026-12-02 at 10:15 JST." + hint + "\n",
			"info@example.org は確認待ちです。2026-11-25 10:15（JST）に確認リンクを送信しました。リンクは 2026-12-02 10:15（JST）まで有効です。" + hintJA + "\n"},
		{"a mail sent, with no time its links work until", reply(false, "none", waiting(conf(sentAt, "", ""))),
			waitingOpen + " We sent a confirmation link on 2026-11-25 at 10:15 JST." + hint + "\n",
			"info@example.org は確認待ちです。2026-11-25 10:15（JST）に確認リンクを送信しました。" + hintJA + "\n"},
		{"a mail sent, with a link time that does not parse", reply(false, "none", waiting(conf(sentAt, "next week", ""))),
			waitingOpen + " We sent a confirmation link on 2026-11-25 at 10:15 JST." + hint + "\n",
			"info@example.org は確認待ちです。2026-11-25 10:15（JST）に確認リンクを送信しました。" + hintJA + "\n"},
		{"no mail at all", reply(false, "none", waiting(conf("", worksUntil, ""))),
			waitingOpen + "\n",
			"info@example.org は確認待ちです。\n"},
		{"no confirmation in the answer", reply(false, "none", waiting(nil)),
			waitingOpen + "\n",
			"info@example.org は確認待ちです。\n"},
		{"a confirmation word this CLI does not know", reply(false, "deferred", waiting(conf(sentAt, "", ""))),
			waitingOpen + " We sent a confirmation link on 2026-11-25 at 10:15 JST." + hint + "\n",
			"info@example.org は確認待ちです。2026-11-25 10:15（JST）に確認リンクを送信しました。" + hintJA + "\n"},
		{"a new mail queued and none before", reply(false, "queued", waiting(queuedConf("", dailyQueue))),
			"info@example.org is waiting for confirmation, but no confirmation link to it has gone out yet.\n" + queuedLine,
			"info@example.org は確認待ちですが、このアドレスへの確認リンクはまだ送信されていません。\n" + queuedLineJA},
		{"a new mail queued after an earlier one", reply(false, "queued", waiting(queuedConf(sentAt, dailyQueue))),
			waitingOpen + " We sent a confirmation link on 2026-11-25 at 10:15 JST.\n" + queuedLine,
			"info@example.org は確認待ちです。2026-11-25 10:15（JST）に確認リンクを送信しました。\n" + queuedLineJA},
		{"a mail already queued", reply(false, "none", waiting(queuedConf(sentAt, unansweredQueue))),
			waitingOpen + " A confirmation link to it is queued (" + unansweredReason + ").\n",
			"info@example.org は確認待ちです。このアドレスへの確認リンクは送信待ちです（" + unansweredReasonJA + "）。\n"},
		{"a new mail said to be queued, without its reason", reply(false, "queued", waiting(conf(sentAt, "", "queued"))),
			waitingOpen + " The last confirmation link went out on 2026-11-25 at 10:15 JST; we are sending a new one.\n" + mailLines,
			"info@example.org は確認待ちです。最後の確認リンクは 2026-11-25 10:15（JST）に送信されました。新しいリンクを送信しています。\n" + mailLinesJA},
		{"a mail on its way in a step this CLI does not know", reply(false, "none", waiting(conf("", "", "relaying"))),
			waitingOpen + " We are sending it a confirmation link.\n" + oneADay,
			"info@example.org は確認待ちです。確認リンクを送信しています。\n" + oneADayJA},
	}
}

// bouncingLeadIns are the same rows for a bouncing address the command
// follows: the bounce line on its own, then the rest of the waiting line as a
// sentence of its own.
func bouncingLeadIns() []leadIn {
	bouncing := func(c *api.EmailConfirmation) api.Email { return entry("bouncing", c) }
	return []leadIn{
		{"a new mail after an earlier one", reply(false, "sending", bouncing(conf(sentAt, worksUntil, "sending"))),
			bounceLine + "The last confirmation link went out on 2026-11-25 at 10:15 JST; we are sending a new one.\n" + mailLines,
			bounceLineJA + "最後の確認リンクは 2026-11-25 10:15（JST）に送信されました。新しいリンクを送信しています。\n" + mailLinesJA},
		{"a new mail and none before", reply(false, "sending", bouncing(conf("", "", "sending"))),
			bounceLine + "No confirmation link to info@example.org has gone out yet.\n" + mailLines,
			bounceLineJA + "info@example.org への確認リンクはまだ送信されていません。\n" + mailLinesJA},
		{"a mail held for a deploy notice", reply(false, "none", bouncing(conf("", "", "after_notice"))),
			bounceLine + "We will send it a confirmation link once the notice about the deploy that named it has gone out to your login address.\n",
			bounceLineJA + "このアドレスを指定したデプロイについての通知がログインアドレスに送信された後に、確認リンクを送信します。\n"},
		{"a new mail after one whose time does not parse", reply(false, "sending", bouncing(conf("yesterday", "", "sending"))),
			bounceLine + "No confirmation link to info@example.org has gone out yet.\n" + mailLines,
			bounceLineJA + "info@example.org への確認リンクはまだ送信されていません。\n" + mailLinesJA},
		{"a mail held for a deploy notice after an earlier one", reply(false, "none", bouncing(conf(sentAt, worksUntil, "after_notice"))),
			bounceLine + "We will send it a confirmation link once the notice about the deploy that named it has gone out to your login address.\n",
			bounceLineJA + "このアドレスを指定したデプロイについての通知がログインアドレスに送信された後に、確認リンクを送信します。\n"},
		{"a mail already on its way", reply(false, "none", bouncing(conf(sentAt, worksUntil, "sending"))),
			bounceLine + "We are sending it a confirmation link.\n" + oneADay,
			bounceLineJA + "確認リンクを送信しています。\n" + oneADayJA},
		{"a queued mail without its reason", reply(false, "none", bouncing(conf("", "", "queued"))),
			bounceLine + "We are sending it a confirmation link.\n" + oneADay,
			bounceLineJA + "確認リンクを送信しています。\n" + oneADayJA},
		{"a new mail said to be queued, without its reason", reply(false, "queued", bouncing(conf(sentAt, "", "queued"))),
			bounceLine + "The last confirmation link went out on 2026-11-25 at 10:15 JST; we are sending a new one.\n" + mailLines,
			bounceLineJA + "最後の確認リンクは 2026-11-25 10:15（JST）に送信されました。新しいリンクを送信しています。\n" + mailLinesJA},
		{"a mail sent, with links that work until a time and no bounce", reply(false, "none", bouncing(conf(sentAt, worksUntil, ""))),
			bounceLine + "We sent a confirmation link on 2026-11-25 at 10:15 JST. It works until 2026-12-02 at 10:15 JST." + hint + "\n",
			bounceLineJA + "2026-11-25 10:15（JST）に確認リンクを送信しました。リンクは 2026-12-02 10:15（JST）まで有効です。" + hintJA + "\n"},
		{"a mail sent after the last bounce, with links that work", reply(false, "none", bouncing(withBounce(conf(sentAt, worksUntil, ""), "2026-11-25T01:00:00Z"))),
			bounceLine + "We sent a confirmation link on 2026-11-25 at 10:15 JST. It works until 2026-12-02 at 10:15 JST." + hint + "\n",
			bounceLineJA + "2026-11-25 10:15（JST）に確認リンクを送信しました。リンクは 2026-12-02 10:15（JST）まで有効です。" + hintJA + "\n"},
		{"a new mail queued after an earlier one", reply(false, "queued", bouncing(queuedConf(sentAt, dailyQueue))),
			bounceLine + "We sent a confirmation link on 2026-11-25 at 10:15 JST.\n" + queuedLine,
			bounceLineJA + "2026-11-25 10:15（JST）に確認リンクを送信しました。\n" + queuedLineJA},
		{"a new mail queued and none before", reply(false, "queued", bouncing(queuedConf("", dailyQueue))),
			bounceLine + "No confirmation link to info@example.org has gone out yet.\n" + queuedLine,
			bounceLineJA + "info@example.org への確認リンクはまだ送信されていません。\n" + queuedLineJA},
		{"a mail already queued", reply(false, "none", bouncing(queuedConf(sentAt, unansweredQueue))),
			bounceLine + "A confirmation link to it is queued (" + unansweredReason + ").\n",
			bounceLineJA + "このアドレスへの確認リンクは送信待ちです（" + unansweredReasonJA + "）。\n"},
	}
}

// newLeadIn is the answer to a new address and its lines.
func newLeadIn() leadIn {
	return leadIn{"a new address", reply(true, "sending", entry("waiting", conf("", "", "sending"))),
		"✓ registered: info@example.org\n" + mailLines,
		"✓ 登録しました: info@example.org\n" + mailLinesJA}
}

// newQueuedLeadIn is the answer to a new address whose mail is queued: the
// queued line alone stands for the mail, with no subject, no line on the limit
// of one a day and no line about spam.
func newQueuedLeadIn() leadIn {
	return leadIn{"a new address whose mail is queued", reply(true, "queued", entry("waiting", queuedConf("", dailyQueue))),
		"✓ registered: info@example.org\n" + queuedLine,
		"✓ 登録しました: info@example.org\n" + queuedLineJA}
}

func allLeadIns() []leadIn {
	leads := []leadIn{newLeadIn(), newQueuedLeadIn()}
	for _, l := range waitingLeadIns() {
		l.name = "waiting, " + l.name
		leads = append(leads, l)
	}
	for _, l := range bouncingLeadIns() {
		l.name = "bouncing, " + l.name
		leads = append(leads, l)
	}
	return leads
}

func checkRegisterErr(t *testing.T, got, want error) {
	t.Helper()
	if !errors.Is(got, want) {
		t.Errorf("register() error = %v, want %v", got, want)
	}
}

func checkRegisterErrText(t *testing.T, got error, want string) {
	t.Helper()
	if got == nil || got.Error() != want {
		t.Errorf("register() error = %v, want %q", got, want)
	}
}

func checkNothingFailed(t *testing.T, res registerResult) {
	t.Helper()
	if res.err != nil {
		t.Errorf("register() error = %v, want nil", res.err)
	}
}

// With --no-wait each answer gets its lines and the closing line, and the
// command returns without a poll and without minting a context.
func TestRegisterLeadInsWithNoWait(t *testing.T) {
	for _, tc := range allLeadIns() {
		t.Run(tc.name, func(t *testing.T) {
			loggedIn(t)
			f := replying(tc.reply)
			res := registerOn(t, f, watched)
			checkNothingFailed(t, res)
			checkOutput(t, res.out, tc.en+closingLine)
			if res.minted != 0 {
				t.Errorf("minted %d contexts, want none", res.minted)
			}
		})
	}
}

// One pass in Japanese through every answer, each line compared whole.
func TestRegisterLeadInsInJapanese(t *testing.T) {
	useLanguage(t, "ja")
	for _, tc := range allLeadIns() {
		t.Run(tc.name, func(t *testing.T) {
			loggedIn(t)
			res := registerOn(t, replying(tc.reply), watched)
			checkNothingFailed(t, res)
			checkOutput(t, res.out, tc.ja+closingLineJA)
		})
	}
}

// Off a terminal the command does not wait either, whether the address is new
// or already waiting, and it ends on the same closing line.
func TestRegisterOffATerminalReturnsAfterTheClosingLine(t *testing.T) {
	for _, tc := range []leadIn{newLeadIn(), waitingLeadIns()[7]} {
		t.Run(tc.name, func(t *testing.T) {
			loggedIn(t)
			res := registerRun{}.run(t, replying(tc.reply), watched)
			checkNothingFailed(t, res)
			checkOutput(t, res.out, tc.en+closingLine)
			if res.minted != 0 {
				t.Errorf("minted %d contexts, want none", res.minted)
			}
		})
	}
}

// On a terminal, --no-wait still returns after the closing line.
func TestRegisterNoWaitOnATerminal(t *testing.T) {
	for _, tc := range []leadIn{newLeadIn(), waitingLeadIns()[7]} {
		t.Run(tc.name, func(t *testing.T) {
			loggedIn(t)
			res := registerRun{noWait: true, tty: true}.run(t, replying(tc.reply), watched)
			checkNothingFailed(t, res)
			checkOutput(t, res.out, tc.en+closingLine)
		})
	}
}

// A whole registration on a terminal: a new address, the mail handed over by
// the time of the first poll three minutes in, then the click.
func TestRegisterTheContractTranscript(t *testing.T) {
	loggedIn(t)
	const rewind = "\033[1A\033[J"
	f := replying(reply(true, "sending", entry("waiting", conf("", "", "sending"))))
	res := registerRun{tty: true, polls: []answer{
		{emails: []api.Email{entry("waiting", conf(sentDuring, linksLive, ""))}, after: 3 * time.Minute},
		confirmedPoll(),
	}}.run(t, f, watched)
	checkNothingFailed(t, res)
	want := "" +
		"✓ registered: info@example.org\n" +
		"We are sending a confirmation link to info@example.org, from Kamakiri, with the subject\n" +
		"\"Confirm mail from Kamakiri forms / Kamakiri のフォームからのメール受信の確認\".\n" +
		"An address receives at most one confirmation link a day, so if info@example.org has already had one today, the link goes out after 00:00 JST.\n" +
		"If it does not arrive, ask the owner of info@example.org to look in spam.\n" +
		"  Safe to close any time (Ctrl-C). Re-run `kamakiri email register info@example.org` to resume.\n" +
		"\n" +
		"  ⧗ waiting for info@example.org to confirm… still monitoring (3m elapsed).\n" +
		rewind +
		"✓ confirmed: info@example.org\n" +
		"Forms whose to= names info@example.org now mail it.\n"
	checkOutput(t, res.out, want)
	if res.minted != 1 || res.released != 1 {
		t.Errorf("minted %d contexts and released %d, want one of each", res.minted, res.released)
	}
}

// On a terminal every waiting and bouncing answer is followed by the
// safe-to-close line, an empty line and the watch, which starts from the
// answer's rendering.
func TestRegisterWaitsOnATerminal(t *testing.T) {
	for _, tc := range allLeadIns() {
		t.Run(tc.name, func(t *testing.T) {
			loggedIn(t)
			res := registerRun{tty: true, polls: []answer{confirmedPoll()}}.run(t, replying(tc.reply), watched)
			checkNothingFailed(t, res)
			checkOutput(t, res.out, tc.en+safeLine+"\n"+confirmedLines)
		})
	}
}

// The watch's result is the command's, unchanged: an end it reported, and an
// interrupt.
func TestRegisterReturnsTheWatchsResult(t *testing.T) {
	start := reply(false, "none", entry("waiting", conf(sentAt, linksLive, "")))

	t.Run("declined", func(t *testing.T) {
		loggedIn(t)
		res := registerRun{tty: true, polls: []answer{poll("declined", nil)}}.run(t, replying(start), watched)
		checkRegisterErr(t, res.err, ErrReported)
		if !strings.HasSuffix(res.out, safeLine+"\n"+declinedLine) {
			t.Errorf("output:\n%s\nwant it to end with the safe-to-close line, an empty line and:\n%s", res.out, declinedLine)
		}
	})
	t.Run("interrupt", func(t *testing.T) {
		loggedIn(t)
		res := registerRun{tty: true, hourly: true, polls: []answer{
			{emails: []api.Email{entry("waiting", conf(sentAt, linksLive, ""))}, cancel: true},
		}}.run(t, replying(start), watched)
		checkRegisterErr(t, res.err, ErrWatchInterrupted)
		if res.minted != 1 || res.released != 1 {
			t.Errorf("minted %d contexts and released %d, want one of each", res.minted, res.released)
		}
	})
}

// The account's login address, and a confirmed address, end at once with
// their line and exit 0, on a terminal too: nothing to wait for.
func TestRegisterAnAddressWithNothingToWaitFor(t *testing.T) {
	for _, tc := range []struct {
		name  string
		reply *api.EmailRegistration
		want  string
	}{
		{"the login address", reply(false, "none", loginAddress("you@example.com", "login_address")),
			"✓ you@example.com is this account's login address, which forms mail without a confirmation.\n"},
		{"the login address in a state other than bouncing", reply(false, "none", loginAddress("you@example.com", "confirmed")),
			"✓ you@example.com is this account's login address, which forms mail without a confirmation.\n"},
		{"a confirmed address", reply(false, "none", used(watched, "confirmed")),
			"✓ info@example.org is already confirmed.\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			loggedIn(t)
			res := registerRun{tty: true}.run(t, replying(tc.reply), watched)
			checkNothingFailed(t, res)
			checkOutput(t, res.out, tc.want)
			if res.minted != 0 {
				t.Errorf("minted %d contexts, want none", res.minted)
			}
		})
	}
}

// With a key from KAMAKIRI_API_KEY the login address is printed nowhere.
func TestRegisterTheLoginAddressWithAKeyFromTheEnvironment(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv(core.EnvAPIKey, "kk_live_fromenv")
	res := registerRun{tty: true}.run(t, replying(reply(false, "none", loginAddress("you@example.com", "login_address"))), "You@Example.com")
	checkNothingFailed(t, res)
	checkOutput(t, res.out, "✓ this is the account's login address, which forms mail without a confirmation.\n")
	if strings.Contains(strings.ToLower(res.out), "you@example.com") {
		t.Errorf("printed the login address:\n%s", res.out)
	}
}

func TestRegisterLinesInJapaneseWithNothingToWaitFor(t *testing.T) {
	useLanguage(t, "ja")
	for _, tc := range []struct {
		name  string
		reply *api.EmailRegistration
		env   bool
		want  string
	}{
		{"the login address", reply(false, "none", loginAddress("you@example.com", "login_address")), false,
			"✓ you@example.com はこのアカウントのログインアドレスです。フォームから確認なしでメールが送信されます。\n"},
		{"the login address with a key from the environment", reply(false, "none", loginAddress("you@example.com", "login_address")), true,
			"✓ これはこのアカウントのログインアドレスです。フォームから確認なしでメールが送信されます。\n"},
		{"a confirmed address", reply(false, "none", used(watched, "confirmed")), false,
			"✓ info@example.org は確認済みです。\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			loggedIn(t)
			if tc.env {
				t.Setenv(core.EnvAPIKey, "kk_live_fromenv")
			}
			res := registerOn(t, replying(tc.reply), watched)
			checkNothingFailed(t, res)
			checkOutput(t, res.out, tc.want)
		})
	}
}

// RegisterEmail is called once, with the address the user gave, lowered.
func TestRegisterSendsTheNormalizedAddress(t *testing.T) {
	loggedIn(t)
	f := replying(newLeadIn().reply)
	registerOn(t, f, "Info@Example.ORG")
	if want := []string{watched}; !slices.Equal(f.registered, want) {
		t.Errorf("RegisterEmail calls = %q, want %q", f.registered, want)
	}
}

// An address the grammar refuses is refused before anything is sent and
// before the credentials are read: no credential is set here, so a command
// that read them first would refuse with the not-logged-in line instead. The
// address is shown as given, under the display rule.
func TestRegisterRefusesAnAddressBeforeSending(t *testing.T) {
	for _, tc := range []struct{ address, want string }{
		{"info@toto", "info@toto is not an email address"},
		{"Info@Toto", "Info@Toto is not an email address"},
		{"info@toto.com\n", `info@toto.com\x0A is not an email address`},
		{"in\x1b[31mfo@toto.com", `in\x1B[31mfo@toto.com is not an email address`},
		{"Kelvin@toto.com", "Kelvin@toto.com is not an email address"},
		{"", " is not an email address"},
	} {
		t.Run(tc.address, func(t *testing.T) {
			t.Setenv("XDG_CONFIG_HOME", t.TempDir())
			f := &registrar{}
			res := registerOn(t, f, tc.address)
			checkRegisterErrText(t, res.err, tc.want)
			if len(f.registered) != 0 || res.out != "" {
				t.Errorf("sent %q and printed %q, want nothing", f.registered, res.out)
			}
		})
	}
}

func TestRegisterNeedsACredential(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	f := &registrar{}
	res := registerOn(t, f, watched)
	checkRegisterErrText(t, res.err, `not logged in. Run "kamakiri login", or set KAMAKIRI_API_KEY to an API key`)
	if len(f.registered) != 0 || res.out != "" {
		t.Errorf("sent %q and printed %q, want nothing", f.registered, res.out)
	}
}

// Every refusal is returned for the caller to print on stderr, with nothing on
// stdout. The server's own message never words the grammar's or the decline's
// refusal: the first names the address as given, the second the address
// normalised.
func TestRegisterRefusals(t *testing.T) {
	for _, tc := range []struct {
		name    string
		f       *registrar
		address string
		want    string
	}{
		{"the server refuses the address", refusing(&api.ErrorResponse{Code: "invalid_request", Message: "info@toto.com. is not an email address."}),
			"Info@Toto.com", "Info@Toto.com is not an email address"},
		{"the address declined", refusing(&api.ErrorResponse{Code: "email_declined", Message: "SERVER WORDS"}),
			"Info@Toto.com", "info@toto.com declined the confirmation link in a mail we sent, so this account's forms will not mail it. Use another address."},
		{"an answer that says declined", replying(reply(false, "none", used("ol\x1bd@toto.com", "declined"))),
			"Old@Toto.com", "ol\\x1Bd@toto.com declined the confirmation link in a mail we sent, so this account's forms will not mail it. Use another address."},
		{"the login address bouncing", replying(reply(false, "none", loginAddress("you@example.com", "bouncing"))),
			"you@example.com", "Form mail to your login address bounced, so posts are stored but not mailed. It clears the next time you log in with `kamakiri login`."},
		{"a state this CLI does not know", replying(reply(false, "none", entry("paus\x1b[0med", nil))),
			watched, "info@example.org is in a state this version of kamakiri does not know (paus\\x1B[0med). Run `kamakiri email list` to see it."},
		{"a deploy key", refusing(&api.ErrorResponse{
			Code: "deploy_key_refused", Message: "This is a deploy key.",
			Key: &api.KeyInfo{ID: "c3e94b70-1a2d-4e5f-b6c7-8d9e0f1a2b3c", Name: "github-ci"}, Sites: []api.LabeledSite{{ID: "s1", Label: "toto.com"}},
		}), watched, `this is a deploy key ("github-ci"): it can deploy to toto.com and nothing else. Use a login key for this command`},
		{"the rate limit", refusing(&api.ErrorResponse{Code: "email_rate_limited", Message: "Too many address registrations."}),
			watched, "you're registering addresses very frequently. Wait a moment and try again"},
		{"a full confirmation queue", refusing(&api.ErrorResponse{Code: "confirmation_queue_full", Message: "SERVER WORDS"}),
			watched, "this account already has 10 confirmation mails waiting to go out. Wait until some have gone out, then try again"},
		{"a key the server refuses", refusing(&api.ErrorResponse{Code: "unauthorized", Message: "Invalid or missing API key."}),
			watched, `invalid API key. Run "kamakiri login" to re-authenticate`},
		{"a refusal with a message to escape", refusing(&api.ErrorResponse{Code: "something_new", Message: "bad\x1b[2J\nline"}),
			watched, `bad\x1B[2J\x0Aline`},
		{"the version refusal", refusing(api.ErrUpgradeRequired), watched, api.ErrUpgradeRequired.Error()},
		{"an error that is not a refusal", refusing(errors.New("parse response: \x1b[2J")), watched, `parse response: \x1B[2J`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			loggedIn(t)
			res := registerRun{tty: true}.run(t, tc.f, tc.address)
			checkRegisterErrText(t, res.err, tc.want)
			if res.out != "" {
				t.Errorf("printed %q, want nothing", res.out)
			}
		})
	}
}

func TestRegisterRefusalsInJapanese(t *testing.T) {
	useLanguage(t, "ja")
	t.Run("the grammar", func(t *testing.T) {
		t.Setenv("XDG_CONFIG_HOME", t.TempDir())
		res := registerOn(t, &registrar{}, "info@toto")
		checkRegisterErrText(t, res.err, "info@toto はメールアドレスではありません")
	})
	t.Run("the address declined", func(t *testing.T) {
		loggedIn(t)
		res := registerOn(t, refusing(&api.ErrorResponse{Code: "email_declined", Message: "x"}), "Info@Toto.com")
		checkRegisterErrText(t, res.err, "info@toto.com は送信した確認メールのリンクから受信を拒否したため、このアカウントのフォームからこのアドレスにはメールを送信しません。別のアドレスを使ってください。")
	})
	t.Run("a bouncing address it stops on", func(t *testing.T) {
		loggedIn(t)
		res := registerOn(t, replying(reply(false, "none", entry("bouncing", conf(sentAt, "", "")))), watched)
		checkRegisterErrText(t, res.err, "info@example.org へのメールが不達になりました。--resend を付けて実行すると新しい確認リンクを送信できます。そのリンクがクリックされると、不達は解除されます。")
	})
	t.Run("waiting on a terminal", func(t *testing.T) {
		loggedIn(t)
		tc := newLeadIn()
		res := registerRun{tty: true, polls: []answer{confirmedPoll()}}.run(t, replying(tc.reply), watched)
		checkNothingFailed(t, res)
		want := tc.ja + "  いつでも閉じて構いません (Ctrl-C)。`kamakiri email register info@example.org` を再実行すると再開できます。\n" +
			"\n" + "✓ 確認済み: info@example.org\n" +
			"to= に info@example.org を指定しているフォームから、このアドレスにメールが送信されるようになりました。\n"
		checkOutput(t, res.out, want)
	})
}

// resendLeadIn is one answer to a registration run with --resend and the
// lines it gets before the closing line.
type resendLeadIn struct {
	name  string
	reply *api.EmailRegistration
	en    string
}

// resendLeadIns are the answers a run with --resend can get on an address
// waiting or bouncing. The bouncing ones have bounced after their last mail;
// the last two, with nothing taken on and nothing pending, have no link that
// still works, so a run without --resend would stop on them.
func resendLeadIns() []resendLeadIn {
	waiting := func(c *api.EmailConfirmation) api.Email { return entry("waiting", c) }
	bouncing := func(c *api.EmailConfirmation) api.Email {
		return entry("bouncing", withBounce(c, "2026-11-25T01:20:00Z"))
	}
	const sentLine = waitingOpen + " We sent a confirmation link on 2026-11-25 at 10:15 JST.\n"
	const noneSentLine = "info@example.org is waiting for confirmation, but no confirmation link to it has gone out yet.\n"
	const alreadyQueued = "A confirmation link to info@example.org is already queued (" + dailyReason + "). Nothing more was queued.\n"
	const alreadyNotice = "A confirmation link to info@example.org waits for a deploy notice to go out first. Nothing more was sent.\n"
	const alreadySending = "We are already sending a confirmation link to info@example.org. Nothing more was sent.\n" + oneADay
	return []resendLeadIn{
		{"waiting, a new mail and none before", reply(false, "sending", waiting(conf("", "", "sending"))), noneSentLine + mailLines},
		{"waiting, a new mail after an earlier one", reply(false, "sending", waiting(conf(sentAt, "", "sending"))), sentLine + mailLines},
		{"waiting, a new mail queued and none before", reply(false, "queued", waiting(queuedConf("", dailyQueue))), noneSentLine + queuedLine},
		{"waiting, a new mail queued after an earlier one", reply(false, "queued", waiting(queuedConf(sentAt, dailyQueue))), sentLine + queuedLine},
		{"waiting, a mail already queued", reply(false, "none", waiting(queuedConf(sentAt, dailyQueue))), alreadyQueued},
		{"waiting, a mail waiting for a deploy notice", reply(false, "none", waiting(conf(sentAt, "", "after_notice"))), alreadyNotice},
		{"waiting, a mail already being sent", reply(false, "none", waiting(conf(sentAt, "", "sending"))), alreadySending},
		{"waiting, a queued mail without its reason", reply(false, "none", waiting(conf(sentAt, "", "queued"))), alreadySending},
		{"waiting, a mail on its way in a step this CLI does not know", reply(false, "none", waiting(conf(sentAt, "", "relaying"))), alreadySending},
		{"waiting, nothing taken on and nothing pending", reply(false, "none", waiting(conf(sentAt, worksUntil, ""))),
			waitingOpen + " We sent a confirmation link on 2026-11-25 at 10:15 JST. It works until 2026-12-02 at 10:15 JST.\n"},
		{"waiting, nothing taken on, pending or sent", reply(false, "none", waiting(conf(sentAt, "", ""))), sentLine},
		{"bouncing, a new mail and none before", reply(false, "sending", bouncing(conf("", "", "sending"))), shortBounceLine + mailLines},
		{"bouncing, a new mail after an earlier one", reply(false, "sending", bouncing(conf(sentAt, "", "sending"))), shortBounceLine + mailLines},
		{"bouncing, a new mail queued after an earlier one", reply(false, "queued", bouncing(queuedConf(sentAt, dailyQueue))), shortBounceLine + queuedLine},
		{"bouncing, a new mail queued and none before", reply(false, "queued", bouncing(queuedConf("", dailyQueue))), shortBounceLine + queuedLine},
		{"bouncing, a mail already queued", reply(false, "none", bouncing(queuedConf(sentAt, dailyQueue))), shortBounceLine + alreadyQueued},
		{"bouncing, a mail waiting for a deploy notice", reply(false, "none", bouncing(conf(sentAt, "", "after_notice"))), shortBounceLine + alreadyNotice},
		{"bouncing, a mail already being sent", reply(false, "none", bouncing(conf(sentAt, "", "sending"))), shortBounceLine + alreadySending},
		{"bouncing, nothing taken on and nothing pending", reply(false, "none", bouncing(conf(sentAt, linksGone, ""))),
			bounceLine + "We sent a confirmation link on 2026-11-25 at 10:15 JST. It works until 2026-11-19 at 11:59 JST.\n"},
		{"bouncing, nothing taken on, pending or sent", reply(false, "none", bouncing(conf("", "", ""))), bounceLine},
	}
}

// With --resend the request carries resend true, and each answer gets its
// lines: a mail taken on follows the state line without its hint, a mail
// already on its way gets one line saying nothing more was added, and a
// bouncing address is never stopped on.
func TestRegisterWithResend(t *testing.T) {
	for _, tc := range resendLeadIns() {
		t.Run(tc.name, func(t *testing.T) {
			loggedIn(t)
			f := replying(tc.reply)
			res := registerRun{resend: true, noWait: true}.run(t, f, watched)
			checkNothingFailed(t, res)
			checkOutput(t, res.out, tc.en+closingLine)
			if want := []bool{true}; !slices.Equal(f.resends, want) {
				t.Errorf("RegisterEmail resend = %v, want %v", f.resends, want)
			}
		})
	}
}

// On a terminal, a run with --resend waits after its lines as any run does.
func TestRegisterWithResendWaitsOnATerminal(t *testing.T) {
	loggedIn(t)
	tc := resendLeadIns()[1]
	res := registerRun{resend: true, tty: true, polls: []answer{confirmedPoll()}}.run(t, replying(tc.reply), watched)
	checkNothingFailed(t, res)
	checkOutput(t, res.out, tc.en+safeLine+"\n"+confirmedLines)
}

// On a new address --resend reads as no flag, and on a confirmed address or
// the login address it changes nothing the command prints.
func TestRegisterWithResendWhereItChangesNothing(t *testing.T) {
	for _, tc := range []struct {
		name  string
		reply *api.EmailRegistration
		want  string
	}{
		{"a new address", newLeadIn().reply, newLeadIn().en + closingLine},
		{"a new address whose mail is queued", newQueuedLeadIn().reply, newQueuedLeadIn().en + closingLine},
		{"a confirmed address", reply(false, "none", used(watched, "confirmed")), "✓ info@example.org is already confirmed.\n"},
		{"the login address", reply(false, "none", loginAddress("you@example.com", "login_address")),
			"✓ you@example.com is this account's login address, which forms mail without a confirmation.\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			loggedIn(t)
			res := registerRun{resend: true, noWait: true}.run(t, replying(tc.reply), watched)
			checkNothingFailed(t, res)
			checkOutput(t, res.out, tc.want)
		})
	}
}

// Without --resend the request carries resend false.
func TestRegisterWithoutResendSendsFalse(t *testing.T) {
	loggedIn(t)
	f := replying(newLeadIn().reply)
	registerOn(t, f, watched)
	if want := []bool{false}; !slices.Equal(f.resends, want) {
		t.Errorf("RegisterEmail resend = %v, want %v", f.resends, want)
	}
}

// Without --resend a bouncing address is followed only when a mail to it was
// taken on or is on its way, or when its links still work and its last mail
// went out after its last bounce or none has bounced. Otherwise the command
// stops before printing anything and without waiting, with the bouncing line
// for the caller to print on stderr. A time that does not parse reads as
// none. The clock reads 2026-11-26 at 12:00 JST.
func TestRegisterBouncingWithoutResend(t *testing.T) {
	const (
		bouncedBefore = "2026-11-25T01:00:00Z"
		bouncedAfter  = "2026-11-25T01:20:00Z"
		expiresNow    = "2026-11-26T03:00:00Z"
		stopLine      = "Mail to info@example.org bounced. Run with --resend to send a new confirmation link; a click on it clears the bounce."
	)
	bounced := func(c *api.EmailConfirmation, at string) *api.EmailConfirmation {
		if at == "" {
			return c
		}
		return withBounce(c, at)
	}
	for _, tc := range []struct {
		name         string
		confirmation string
		c            *api.EmailConfirmation
		follows      bool
		middle       string
	}{
		{"links work, no bounce", "none", bounced(conf(sentAt, worksUntil, ""), ""), true, "We sent a confirmation link on 2026-11-25 at 10:15 JST. It works until 2026-12-02 at 10:15 JST." + hint + "\n"},
		{"links work, bounced before the last mail", "none", bounced(conf(sentAt, worksUntil, ""), bouncedBefore), true, "We sent a confirmation link on 2026-11-25 at 10:15 JST. It works until 2026-12-02 at 10:15 JST." + hint + "\n"},
		{"links work, bounced as the last mail went out", "none", bounced(conf(sentAt, worksUntil, ""), sentAt), false, ""},
		{"links work, bounced after the last mail", "none", bounced(conf(sentAt, worksUntil, ""), bouncedAfter), false, ""},
		{"links work, a bounce time that does not parse", "none", bounced(conf(sentAt, worksUntil, ""), "lately"), true, "We sent a confirmation link on 2026-11-25 at 10:15 JST. It works until 2026-12-02 at 10:15 JST." + hint + "\n"},
		{"links work, no mail sent and a bounce", "none", bounced(conf("", worksUntil, ""), bouncedAfter), false, ""},
		{"links work, a last mail time that does not parse", "none", bounced(conf("yesterday", worksUntil, ""), bouncedBefore), false, ""},
		{"links work, no mail sent and no bounce", "none", bounced(conf("", worksUntil, ""), ""), true, ""},
		{"links ended, no bounce", "none", bounced(conf(sentAt, linksGone, ""), ""), false, ""},
		{"links ended, bounced before the last mail", "none", bounced(conf(sentAt, linksGone, ""), bouncedBefore), false, ""},
		{"links ended, bounced as the last mail went out", "none", bounced(conf(sentAt, linksGone, ""), sentAt), false, ""},
		{"links ended, bounced after the last mail", "none", bounced(conf(sentAt, linksGone, ""), bouncedAfter), false, ""},
		{"links end at the clock's reading", "none", bounced(conf(sentAt, expiresNow, ""), ""), false, ""},
		{"no link time", "none", bounced(conf(sentAt, "", ""), ""), false, ""},
		{"a link time that does not parse", "none", bounced(conf(sentAt, "next week", ""), ""), false, ""},
		{"no confirmation at all", "none", nil, false, ""},
		{"a mail being sent", "none", bounced(conf(sentAt, "", "sending"), bouncedAfter), true, "We are sending it a confirmation link.\n" + oneADay},
		{"a mail queued", "none", bounced(queuedConf(sentAt, dailyQueue), bouncedAfter), true, "A confirmation link to it is queued (" + dailyReason + ").\n"},
		{"a mail waiting for a deploy notice", "none", bounced(conf(sentAt, "", "after_notice"), bouncedAfter), true, "We will send it a confirmation link once the notice about the deploy that named it has gone out to your login address.\n"},
		{"a mail taken on and being sent", "sending", bounced(conf(sentAt, "", "sending"), bouncedAfter), true, "The last confirmation link went out on 2026-11-25 at 10:15 JST; we are sending a new one.\n" + mailLines},
		{"a mail taken on and queued", "queued", bounced(queuedConf(sentAt, dailyQueue), bouncedAfter), true, "We sent a confirmation link on 2026-11-25 at 10:15 JST.\n" + queuedLine},
	} {
		t.Run(tc.name, func(t *testing.T) {
			loggedIn(t)
			f := replying(reply(false, tc.confirmation, entry("bouncing", tc.c)))
			if !tc.follows {
				res := registerRun{tty: true}.run(t, f, watched)
				checkRegisterErrText(t, res.err, stopLine)
				if res.out != "" || res.minted != 0 {
					t.Errorf("printed %q and minted %d contexts, want nothing", res.out, res.minted)
				}
				return
			}
			res := registerOn(t, f, watched)
			checkNothingFailed(t, res)
			checkOutput(t, res.out, bounceLine+tc.middle+closingLine)
		})
	}
}

// Every line names the address under the display rule, the one in the answer.
func TestRegisterEscapesTheAnswersAddress(t *testing.T) {
	const raw = "info\x1b[2J@example.org"
	const shown = `info\x1B[2J@example.org`
	for _, tc := range allLeadIns() {
		t.Run(tc.name, func(t *testing.T) {
			loggedIn(t)
			r := *tc.reply
			r.Email.Address = raw
			res := registerOn(t, replying(&r), watched)
			checkNothingFailed(t, res)
			checkOutput(t, res.out, strings.ReplaceAll(tc.en+closingLine, watched, shown))
		})
	}
}
