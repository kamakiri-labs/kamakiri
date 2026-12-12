// Package emailaddress holds the grammar of an email address the account's
// forms can mail: the address email register takes and the to= of a _forms
// line, judged as the server judges them.
package emailaddress

import "regexp"

// maxAddressBytes is the longest address the server registers, in bytes.
const maxAddressBytes = 254

// addressPattern is the grammar of an address the account's forms can mail,
// the server's own, so an address refused here would be refused there and the
// other way round. A local part is one or more runs of ASCII letters, digits
// and !#$%&'*+/=?^_`{|}~- joined by single dots, so it neither starts nor ends
// with a dot and holds no doubled one. A domain is two or more labels joined by
// dots, each one to 63 ASCII letters, digits and hyphens, neither starting nor
// ending with a hyphen; an internationalized domain matches only in its ASCII
// form. \A and \z anchor the whole value, so a trailing newline is refused. The
// classes are ASCII, so invalid UTF-8 never matches.
var addressPattern = regexp.MustCompile(
	"\\A[A-Za-z0-9!#$%&'*+/=?^_`{|}~-]+(?:\\.[A-Za-z0-9!#$%&'*+/=?^_`{|}~-]+)*" +
		"@[A-Za-z0-9](?:[A-Za-z0-9-]{0,61}[A-Za-z0-9])?(?:\\.[A-Za-z0-9](?:[A-Za-z0-9-]{0,61}[A-Za-z0-9])?)+\\z")

// Normalize checks address against the grammar of an address the account's
// forms can mail, at most 254 bytes and nothing trimmed, and returns it with
// the bytes A to Z lowered. The address is judged as given and lowered only
// once accepted, and only in those bytes: Unicode case mapping turns U+212A,
// the Kelvin sign, into k, which would accept an address the server refuses.
func Normalize(address string) (string, bool) {
	if len(address) > maxAddressBytes || !addressPattern.MatchString(address) {
		return "", false
	}
	lowered := []byte(address)
	for i, c := range lowered {
		if 'A' <= c && c <= 'Z' {
			lowered[i] = c + 'a' - 'A'
		}
	}
	return string(lowered), true
}
