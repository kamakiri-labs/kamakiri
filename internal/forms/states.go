package forms

import (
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
