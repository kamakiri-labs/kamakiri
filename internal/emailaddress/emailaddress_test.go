package emailaddress

import (
	"slices"
	"strings"
	"testing"
)

const label63 = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"

// longDomain is three labels of 63 characters and two dots: 191 bytes.
var longDomain = label63 + "." + label63 + "." + label63

func checkAccepted(t *testing.T, address, want string) {
	t.Helper()
	got, ok := Normalize(address)
	if !ok || got != want {
		t.Errorf("Normalize(%q) = %q, %v; want %q, true", address, got, ok, want)
	}
}

func checkRefused(t *testing.T, address string) {
	t.Helper()
	if got, ok := Normalize(address); ok {
		t.Errorf("Normalize(%q) = %q, true; want it refused", address, got)
	}
}

func TestNormalizeTheLength(t *testing.T) {
	at254 := strings.Repeat("x", 62) + "@" + longDomain
	at255 := strings.Repeat("x", 63) + "@" + longDomain
	if len(label63) != 63 || len(at254) != 254 || len(at255) != 255 {
		t.Fatalf("fixture lengths %d, %d, %d; want 63, 254, 255", len(label63), len(at254), len(at255))
	}
	checkAccepted(t, at254, at254)
	checkRefused(t, at255)
}

// The bound is judged on the address as given, before it is lowered.
func TestNormalizeLowersAtTheLengthBound(t *testing.T) {
	upper := strings.Repeat("X", 62) + "@" + longDomain
	checkAccepted(t, upper, strings.ToLower(upper))
	checkRefused(t, strings.Repeat("X", 63)+"@"+longDomain)
}

func TestNormalizeTheLocalPart(t *testing.T) {
	checkRefused(t, "@example.com")

	checkAccepted(t, "a.b@example.com", "a.b@example.com")
	checkAccepted(t, "a.b.c@example.com", "a.b.c@example.com")
	for _, address := range []string{".a@example.com", "a.@example.com", "a..b@example.com", ".@example.com"} {
		checkRefused(t, address)
	}

	for _, symbol := range "!#$%&'*+/=?^_`{|}~.-" {
		address := "a" + string(symbol) + "b@example.com"
		checkAccepted(t, address, address)
	}
	for _, symbol := range "!#$%&'*+/=?^_`{|}~-" {
		address := string(symbol) + "@example.com"
		checkAccepted(t, address, address)
	}

	checkAccepted(t, "abc123@example.com", "abc123@example.com")

	for _, address := range []string{
		"a b@example.com",
		" a@example.com",
		"a@example.com ",
		"a@example.com\n",
		"\"a\"@example.com",
		"a,b@example.com",
		"a(b)@example.com",
		"a\\b@example.com",
		"a\x00b@example.com",
	} {
		checkRefused(t, address)
	}

	for _, address := range []string{"é@example.com", "a@例え.jp", "a@exämple.com", "ａ@example.com"} {
		checkRefused(t, address)
	}

	checkRefused(t, "a@b@example.com")
	checkRefused(t, "a@@example.com")
	checkRefused(t, "example.com")
	checkRefused(t, "")
}

// The expected sets are written out from the grammar, not derived from the
// pattern, so an edit to the pattern's classes shows up here. A dot in the
// domain is a label separator, so it makes a three-label domain that is
// accepted rather than a byte inside a label. A lone byte from 0x80 up is
// invalid UTF-8, which never matches.
func TestNormalizeEveryByteInEachPosition(t *testing.T) {
	symbols := []byte("!#$%&'*+/=?^_`{|}~-")
	alnum := func(b byte) bool {
		return 'a' <= b && b <= 'z' || 'A' <= b && b <= 'Z' || '0' <= b && b <= '9'
	}
	for i := range 256 {
		b := byte(i)
		middle := "a" + string([]byte{b}) + "b@example.com"
		alone := string([]byte{b}) + "@example.com"
		inLabel := "a@a" + string([]byte{b}) + "b.com"

		if _, ok := Normalize(middle); ok != (alnum(b) || slices.Contains(symbols, b) || b == '.') {
			t.Errorf("Normalize(%q) accepted = %v", middle, ok)
		}
		if _, ok := Normalize(alone); ok != (alnum(b) || slices.Contains(symbols, b)) {
			t.Errorf("Normalize(%q) accepted = %v", alone, ok)
		}
		if _, ok := Normalize(inLabel); ok != (alnum(b) || b == '-' || b == '.') {
			t.Errorf("Normalize(%q) accepted = %v", inLabel, ok)
		}
	}
}

func TestNormalizeTheDomain(t *testing.T) {
	checkRefused(t, "a@localhost")

	checkAccepted(t, "a@"+label63+".com", "a@"+label63+".com")
	checkRefused(t, "a@"+label63+"a.com")
	checkAccepted(t, "a@b.c", "a@b.c")
	for _, address := range []string{"a@example..com", "a@.example.com", "a@example.com.", "a@example."} {
		checkRefused(t, address)
	}

	checkAccepted(t, "a@b."+label63+".com", "a@b."+label63+".com")
	checkRefused(t, "a@b."+label63+"a.com")
	checkRefused(t, "a@b.com."+label63+"a")

	checkAccepted(t, "a@my-site.example.com", "a@my-site.example.com")
	for _, address := range []string{"a@-example.com", "a@example-.com", "a@example.-com", "a@example.com-"} {
		checkRefused(t, address)
	}
	checkAccepted(t, "a@one.t-w-o.com", "a@one.t-w-o.com")
	for _, address := range []string{"a@one.-two.com", "a@one.two-.com"} {
		checkRefused(t, address)
	}

	checkAccepted(t, "a@123.example", "a@123.example")
	for _, address := range []string{"a@exa_mple.com", "a@exa+mple.com", "a@example.c!m", "a@[127.0.0.1]"} {
		checkRefused(t, address)
	}

	checkAccepted(t, "a@xn--bcher-kva.example", "a@xn--bcher-kva.example")
	checkAccepted(t, "a@XN--BCHER-KVA.example", "a@xn--bcher-kva.example")
}

func TestNormalizeLowersASCIILettersOnly(t *testing.T) {
	checkAccepted(t, "Alice.Smith@Example.COM", "alice.smith@example.com")
	checkAccepted(t, "A+Tag@SUB.Example.Org", "a+tag@sub.example.org")
	checkAccepted(t, "Alice@Example.COM", "alice@example.com")
}

// U+212A, the Kelvin sign, lowers to k under Unicode case mapping. The address
// is judged as given, before anything is lowered, so it is refused, as the
// server refuses it, in the local part and in the domain alike.
func TestNormalizeRefusesTheKelvinSign(t *testing.T) {
	checkRefused(t, "Kelvin@example.com")
	checkRefused(t, "kelvin@Kexample.com")
}

func TestNormalizeRefusesInvalidUTF8(t *testing.T) {
	checkRefused(t, "\xff@example.com")
	checkRefused(t, "a@example.com\xc3")
}
