package forms

import (
	"time"

	"github.com/kamakiri-labs/kamakiri/internal/api"
	"github.com/kamakiri-labs/kamakiri/internal/i18n"
)

// formStateWord is a form's state in the words every forms command shows it
// in. A state this CLI does not know is shown as the server sent it.
func formStateWord(state string) string {
	switch state {
	case "ready":
		return i18n.T("forms.form_state_ready")
	case "waiting":
		return i18n.T("forms.form_state_waiting")
	case "declined":
		return i18n.T("forms.form_state_declined")
	case "bouncing":
		return i18n.T("forms.form_state_bouncing")
	case "not_declared":
		return i18n.T("forms.form_state_not_declared")
	}
	return OneLine(state)
}

// stateLine is the line that describes a form that is not ready: what is
// happening and the way out. It reports false for a ready form, for a state
// this CLI does not know, and for a waiting or declined form whose destination
// is the login address, which the server never sends, since those lines name
// an address.
func stateLine(form api.Form) (string, bool) {
	address := ""
	if !form.To.LoginAddress {
		address = OneLine(form.To.Address)
	}
	switch form.State {
	case "waiting":
		if address != "" {
			return i18n.Tf("forms.state_line_waiting", address), true
		}
	case "declined":
		if address != "" {
			return i18n.Tf("forms.state_line_declined", address), true
		}
	case "bouncing":
		if form.To.LoginAddress {
			return i18n.T("forms.state_line_bouncing_login"), true
		}
		if address != "" {
			return i18n.Tf("forms.state_line_bouncing", address), true
		}
	case "not_declared":
		return i18n.Tf("forms.state_line_not_declared", OneLine(form.Site.Label)), true
	}
	return "", false
}

// QueuedReason words why a confirmation mail to address is queued, from the
// reason and the not_before time the server gives a queued mail. The
// account's day is worded without its time, which is always the next 00:00
// JST; the address's unanswered mails give theirs in JST to the minute. A
// reason this CLI does not know, and an address_unanswered whose time is
// missing or does not parse, read as the reason's code, so a newer server's
// reason is shown rather than hidden. The address and the code go through
// OneLine.
func QueuedReason(reason, notBefore, address string) string {
	switch reason {
	case "account_daily":
		return i18n.T("forms.queue_reason_account_daily")
	case "address_unanswered":
		if at, ok := TimeInJST(&notBefore); ok {
			return i18n.Tf("forms.queue_reason_address_unanswered", OneLine(address), at)
		}
	}
	return OneLine(reason)
}

// TimeInJST renders an RFC 3339 server time in JST to the minute, the seconds
// dropped, and reports false for a time that is null or does not parse.
func TimeInJST(iso *string) (string, bool) {
	if iso == nil {
		return "", false
	}
	t, err := time.Parse(time.RFC3339, *iso)
	if err != nil {
		return "", false
	}
	t = t.In(jst)
	return i18n.Tf("email.time_jst", t.Format("2006-01-02"), t.Format("15:04")), true
}

// QueuedLine is the line that says a confirmation mail to address is queued,
// with its reason already worded by QueuedReason. The Forms block and `email
// register` print the same line.
func QueuedLine(address, reason string) string {
	return i18n.Tf("forms.confirm_queued", OneLine(address), reason)
}

// OneADayLine is the line on the limit of one confirmation link a day per
// address. It follows every line that says a confirmation link to address is
// being sent, other than a wait's frame: a mail held back only by that limit,
// which counts every account's mails, is shown as being sent, so that nothing
// shown says whether another account mailed the address today, and this line
// is true either way.
func OneADayLine(address string) string {
	return i18n.Tf("forms.confirm_one_a_day", OneLine(address))
}

// inlineStateLine is stateLine's line in the form that reads on after a
// colon, for `forms test`'s refusals: the same words with a lower-case first
// letter where the line starts with a word of ours. It is a line of its own
// rather than stateLine's with its first letter lowered, since a line that
// starts with an address must show the address as it is. It reports false
// where stateLine does.
func inlineStateLine(form api.Form) (string, bool) {
	address := ""
	if !form.To.LoginAddress {
		address = OneLine(form.To.Address)
	}
	switch form.State {
	case "waiting":
		if address != "" {
			return i18n.Tf("forms.state_inline_waiting", address), true
		}
	case "declined":
		if address != "" {
			return i18n.Tf("forms.state_inline_declined", address), true
		}
	case "bouncing":
		if form.To.LoginAddress {
			return i18n.T("forms.state_inline_bouncing_login"), true
		}
		if address != "" {
			return i18n.Tf("forms.state_inline_bouncing", address), true
		}
	case "not_declared":
		return i18n.Tf("forms.state_inline_not_declared", OneLine(form.Site.Label)), true
	}
	return "", false
}

// mailStateWord is a submission's mail state as the commands show it, a
// waiting submission that waits for a deploy's account notice told apart from
// the other waiting ones. A state this CLI does not know is shown as the server
// sent it.
func mailStateWord(state string, waitingFor *string) string {
	switch state {
	case "mailed":
		return i18n.T("forms.mail_state_mailed")
	case "waiting":
		if waitingFor != nil && *waitingFor == "deploy_notice" {
			return i18n.T("forms.mail_state_waiting_deploy_notice")
		}
		return i18n.T("forms.mail_state_waiting")
	case "retrying":
		return i18n.T("forms.mail_state_retrying")
	case "failed":
		return i18n.T("forms.mail_state_failed")
	case "held":
		return i18n.T("forms.mail_state_held")
	case "not_mailed_honeypot":
		return i18n.T("forms.mail_state_not_mailed_honeypot")
	}
	return OneLine(state)
}

// refusalRules are the keys of the rules a post can be refused by, in the
// order the refused rows break a tie in: the order a post meets them.
var refusalRules = []string{
	"body_too_large",
	"rate_limited_all_sites",
	"rate_limited_site",
	"unsupported_content_type",
	"malformed",
	"field_limit",
	"not_declared",
	"foreign_origin",
	"storage_cap_form",
	"storage_cap_site",
	"honeypot_cap",
}

// refusalWord is a refusal rule in the words `forms show` uses, and false for
// a key this CLI does not know.
func refusalWord(key string) (string, bool) {
	switch key {
	case "body_too_large":
		return i18n.T("forms.refusal_body_too_large"), true
	case "rate_limited_all_sites":
		return i18n.T("forms.refusal_rate_limited_all_sites"), true
	case "rate_limited_site":
		return i18n.T("forms.refusal_rate_limited_site"), true
	case "unsupported_content_type":
		return i18n.T("forms.refusal_unsupported_content_type"), true
	case "malformed":
		return i18n.T("forms.refusal_malformed"), true
	case "field_limit":
		return i18n.T("forms.refusal_field_limit"), true
	case "not_declared":
		return i18n.T("forms.refusal_not_declared"), true
	case "foreign_origin":
		return i18n.T("forms.refusal_foreign_origin"), true
	case "storage_cap_form":
		return i18n.T("forms.refusal_storage_cap_form"), true
	case "storage_cap_site":
		return i18n.T("forms.refusal_storage_cap_site"), true
	case "honeypot_cap":
		return i18n.T("forms.refusal_honeypot_cap"), true
	}
	return "", false
}
