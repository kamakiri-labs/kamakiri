// Package email implements the `kamakiri email` commands, which look after the
// addresses the account's forms can mail: the account's login address and the
// addresses registered on it. They are account-scoped: no linked site is
// needed, so they run from any directory.
//
// Every address and form label comes from the server and may hold text a
// `_forms` file or a registration put there, so none of it reaches the terminal
// raw: each goes through the forms display rule, forms.OneLine.
package email

import "github.com/kamakiri-labs/kamakiri/internal/api"

// APIClient is the API surface the email commands need.
type APIClient interface {
	ListEmails(address string) ([]api.Email, error)
	RegisterEmail(address string, resend bool) (*api.EmailRegistration, error)
}
