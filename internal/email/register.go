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
	noWait       bool
	isTTY        bool
	now          func() time.Time
	pollSchedule func(elapsed time.Duration) time.Duration
	signalCtx    func() (context.Context, context.CancelFunc)
}

// Register implements `kamakiri email register <address> [--no-wait]`: it
// registers address for the account's forms to mail and, on a terminal and
// without noWait, waits until its owner answers.
//
// An address the grammar refuses is refused before the credentials are read
// and before anything is sent; an accepted one is sent with its ASCII letters
// lowered. Every refusal is returned for the caller to print on stderr, with
// nothing printed on out. The account's login address and a confirmed address
// get one line and nil. A waiting or bouncing address gets the lines that say
// where its confirmation mail stands, then either a closing line naming how to
// follow it, with nil, or the safe-to-close line, an empty line and the watch,
// whose result is returned as it is.
func Register(client APIClient, address string, noWait bool, out io.Writer) error {
	return register(client, address, out, registerOpts{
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
	answer, err := client.RegisterEmail(normalized)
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

	for _, line := range leadInLines(*answer, shown) {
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

// leadInLines are the lines a waiting or bouncing address gets before the wait:
// whether this request took a confirmation mail on, else where the address's
// mail stands. A bouncing address's lines open with the bounce on a line of
// its own and go on without the waiting line's opening, each a catalog entry
// of its own rather than a sentence cut out of another.
func leadInLines(answer api.EmailRegistration, shown string) []string {
	c := confirmationOf(answer.Email)
	last, lastOK := timeInJST(c.LastSentAt)
	until, untilOK := timeInJST(c.LinkExpiresAt)
	mail := []string{
		i18n.Tf("email.register_mail_sending", shown),
		i18n.T("email.register_mail_subject"),
		i18n.Tf("email.register_mail_spam", shown),
	}

	if answer.Registered {
		return append([]string{i18n.Tf("email.register_registered", shown)}, mail...)
	}

	sending := answer.Confirmation == "sending"
	if answer.Email.State == "bouncing" {
		lines := []string{i18n.Tf("email.register_bounced", shown)}
		switch {
		case sending && lastOK:
			lines = append(lines, i18n.Tf("email.register_bouncing_resending", last))
			return append(lines, mail...)
		case sending:
			lines = append(lines, i18n.Tf("email.register_bouncing_none_sent", shown))
			return append(lines, mail...)
		case c.Pending != nil && *c.Pending == "after_notice":
			return append(lines, i18n.T("email.register_bouncing_after_notice"))
		case c.Pending != nil:
			return append(lines, i18n.T("email.register_bouncing_sending"))
		case lastOK && untilOK:
			return append(lines, i18n.Tf("email.register_bouncing_sent_until", last, until))
		case lastOK:
			return append(lines, i18n.Tf("email.register_bouncing_sent", last))
		}
		return lines
	}

	switch {
	case sending && lastOK:
		return append([]string{i18n.Tf("email.register_waiting_resending", shown, last)}, mail...)
	case sending:
		return append([]string{i18n.Tf("email.register_waiting_none_sent", shown)}, mail...)
	case c.Pending != nil && *c.Pending == "after_notice":
		return []string{i18n.Tf("email.register_waiting_after_notice", shown)}
	case c.Pending != nil:
		return []string{i18n.Tf("email.register_waiting_sending", shown)}
	case lastOK && untilOK:
		return []string{i18n.Tf("email.register_waiting_sent_until", shown, last, until)}
	case lastOK:
		return []string{i18n.Tf("email.register_waiting_sent", shown, last)}
	}
	// The server never answers so, since a waiting address with no mail sent
	// is mailed or held; the watch decides what it means.
	return []string{i18n.Tf("email.register_waiting", shown)}
}

// timeInJST renders a server time in JST to the minute, the seconds dropped,
// and reports false for a time that is null or does not parse.
func timeInJST(iso *string) (string, bool) {
	if iso == nil {
		return "", false
	}
	t, err := time.Parse(time.RFC3339, *iso)
	if err != nil {
		return "", false
	}
	t = t.In(forms.JST())
	return i18n.Tf("email.time_jst", t.Format("2006-01-02"), t.Format("15:04")), true
}
