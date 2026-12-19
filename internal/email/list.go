package email

import (
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/kamakiri-labs/kamakiri/internal/api"
	"github.com/kamakiri-labs/kamakiri/internal/core"
	"github.com/kamakiri-labs/kamakiri/internal/forms"
	"github.com/kamakiri-labs/kamakiri/internal/i18n"
)

// columnGap separates two cells of a line. The table is laid out by hand
// rather than through text/tabwriter, which measures a cell in runes and would
// push the columns after a Japanese state word out of line.
const columnGap = "  "

// noForms is the USED BY cell of an address no form mails, the same in every
// language.
const noForms = "-"

// List implements `kamakiri email [list]`: the account's addresses in the
// server's order, the login address first, with the state of each and the
// forms that mail it. Whether an address's confirmation links have ended is
// judged against now, which the caller passes so a test can pin it.
//
// With a key from KAMAKIRI_API_KEY the login address is withheld, since that
// variable is how a key reaches CI, where the output may be logged.
func List(client APIClient, out io.Writer, now time.Time) error {
	if err := core.RequireCredentials(); err != nil {
		return err
	}
	emails, err := client.ListEmails("")
	if err != nil {
		return forms.MapError(err)
	}
	_, withhold := core.APIKeyFromEnvironment()

	rows := [][]string{{
		i18n.T("email.header_address"),
		i18n.T("email.header_state"),
		i18n.T("email.header_used_by"),
	}}
	for _, e := range emails {
		address := forms.OneLine(e.Address)
		if e.LoginAddress && withhold {
			address = i18n.T("email.address_login_withheld")
		}
		rows = append(rows, []string{address, stateWord(e, now), usedBy(e.Forms)})
	}

	// Each column is as wide as its widest cell, the header included. The last
	// column is never padded, so no line ends in whitespace.
	last := len(rows[0]) - 1
	widths := make([]int, last)
	for _, row := range rows {
		for i := range widths {
			widths[i] = max(widths[i], i18n.Width(row[i]))
		}
	}
	for _, row := range rows {
		cells := make([]string, len(row))
		for i := range widths {
			cells[i] = i18n.Pad(row[i], widths[i])
		}
		cells[last] = row[last]
		fmt.Fprintln(out, strings.Join(cells, columnGap))
	}
	return nil
}

// stateWord is an address's state in the words the email commands show it in.
// A login address that bounces, a waiting address whose links have ended and
// a waiting address whose mail is queued each read as a word of their own. A
// state this CLI does not know is shown as the server sent it.
func stateWord(e api.Email, now time.Time) string {
	switch e.State {
	case "login_address":
		return i18n.T("email.state_login_address")
	case "waiting":
		if linksEnded(e.Confirmation, now) {
			return i18n.T("email.state_waiting_link_expired")
		}
		if c := e.Confirmation; c != nil && c.Pending != nil && *c.Pending == "queued" {
			return i18n.T("email.state_waiting_mail_queued")
		}
		return i18n.T("email.state_waiting")
	case "confirmed":
		return i18n.T("email.state_confirmed")
	case "declined":
		return i18n.T("email.state_declined")
	case "bouncing":
		if e.LoginAddress {
			return i18n.T("email.state_bouncing_login_address")
		}
		return i18n.T("email.state_bouncing")
	}
	return forms.OneLine(e.State)
}

// linksEnded reports whether an address's confirm and decline links have
// stopped working with no new confirmation mail on its way: the time they work
// until is not after now. The time is read only when nothing is pending, since
// the server gives none while a mail is on its way. A time that does not parse
// reports false, so the address reads as plainly waiting rather than as
// something it may not be. The judgment uses this machine's clock, so a clock
// that is off moves the moment by as much, which is small against the links'
// lifetime of days.
func linksEnded(c *api.EmailConfirmation, now time.Time) bool {
	if c == nil || c.Pending != nil {
		return false
	}
	expires, ok := parseTime(c.LinkExpiresAt)
	return ok && !expires.After(now)
}

// usedBy is the USED BY cell: the labels of the forms that mail an address,
// joined by the language's list separator, or noForms when there are none.
func usedBy(list []api.EmailForm) string {
	if len(list) == 0 {
		return noForms
	}
	labels := make([]string, len(list))
	for i, form := range list {
		labels[i] = forms.OneLine(form.Label)
	}
	return strings.Join(labels, i18n.T("common.list_separator"))
}
