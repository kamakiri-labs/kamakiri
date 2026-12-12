// Package reservedpath holds the rule for the path Kamakiri reserves on every
// Pages site: /_kamakiri and everything under /_kamakiri/ belong to Kamakiri,
// whatever the site's own content or configuration says. A deploy may not
// publish a file there, and neither a _redirects rule nor a _headers block may
// name it.
//
// The two judgements differ on purpose. A published file is judged on its
// name as it stands (PublishedUnder), since that name is the key it is stored
// and served under. A rule's path is judged on what the edge would treat it as
// (Names): percent-decoded once, a run of slashes read as one, and . and ..
// segments resolved, with a wildcard also judged as written. The edge answers
// the reserved path on the request path decoded once, with a run of slashes
// read as one, . segments skipped and case kept, so a rule such as
// /%5Fkamakiri/x or //_kamakiri/x names the reserved path. .. segments are
// resolved because a browser resolves them in a redirect target, so
// /x/../_kamakiri/y as a target lands under the reserved path.
//
// The package also builds the message a deploy is refused with when it
// publishes a file under the reserved path (Message), the server's own text
// for the same tree.
//
// The rule and the message are the server's own, and both implementations are
// held to the cases in testdata/reserved_path_cases.json. Everything here works
// on bytes and never panics: the judgements never decode UTF-8, and the
// message decodes it only to show a path, escaping any byte that is not part
// of a valid character.
package reservedpath

import (
	"fmt"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/kamakiri-labs/kamakiri/internal/i18n"
)

const reservedName = "_kamakiri"

// Names reports whether a _redirects or _headers path names the reserved
// path. path is a rule's site-absolute path, exact or with one trailing *
// wildcard.
//
// The trailing * is set aside, the rest is decoded once (DecodeOnce) and split
// on /, so a decoded %2F is a separator like any other. Empty and . segments
// are dropped, and each .. segment removes the segment before it, or nothing
// at the root. The path names the reserved path when the first segment left is
// exactly _kamakiri, compared case-sensitively.
//
// For a wildcard, the last segment of the prefix is kept as written, even when
// it is . or .., and dropped only when empty: it is the start of a segment,
// not a whole one, so /_kamakiri/..* also matches /_kamakiri/..x, which is
// under the reserved path. A wildcard is also judged a second time on its
// prefix as written, undecoded, by the same steps, and names the reserved path
// when either judgement says so. So /_kamakiri/%2e%2e/* names it although its
// decoded prefix climbs out: the edge's pattern for such a rule is built from
// the decoded prefix, and the judgement must not depend on how that pattern is
// built. An exact path keeps the decoded judgement alone.
func Names(path string) bool {
	prefix, wildcard := strings.CutSuffix(path, "*")
	return resolvesToReserved(DecodeOnce(prefix), wildcard) ||
		(wildcard && resolvesToReserved(prefix, true))
}

func resolvesToReserved(prefix string, wildcard bool) bool {
	segments := strings.Split(prefix, "/")
	var partial string
	if wildcard {
		partial = segments[len(segments)-1]
		segments = segments[:len(segments)-1]
	}

	var kept []string
	for _, segment := range segments {
		switch segment {
		case "", ".":
		case "..":
			if len(kept) > 0 {
				kept = kept[:len(kept)-1]
			}
		default:
			kept = append(kept, segment)
		}
	}
	if partial != "" {
		kept = append(kept, partial)
	}

	return len(kept) > 0 && kept[0] == reservedName
}

// PublishedUnder judges a deploy's published files against the reserved path.
// paths are the published files' paths relative to the deploy root, with no
// leading slash, in the order they are packed.
//
// It returns the first path in list order that is under the reserved path,
// and how many distinct such paths there are, or ("", 0) when none is. A path
// is under it when it is exactly _kamakiri or starts with _kamakiri/. The
// paths are compared as the files are named, byte for byte: never
// percent-decoded, since the name is the stored key and a visitor asks for a
// file named %5Fkamakiri/x as /%255Fkamakiri/x, and case-sensitive, since site
// paths are.
func PublishedUnder(paths []string) (first string, count int) {
	seen := make(map[string]bool)
	for _, path := range paths {
		if path != reservedName && !strings.HasPrefix(path, reservedName+"/") {
			continue
		}
		if seen[path] {
			continue
		}
		if len(seen) == 0 {
			first = path
		}
		seen[path] = true
	}
	return first, len(seen)
}

// Message is the refusal of a deploy that publishes count distinct files under
// the reserved path, first the first of them, as PublishedUnder returns them.
// count is at least 1. It has four shapes. A root file named exactly _kamakiri
// gets a sentence of its own, whatever count is, since such a file and a
// folder named _kamakiri cannot both exist in one tree. Any other file is
// named, rendered by renderPath, and the message ends in one of three ways:
// with nothing about other files, with "(1 other file is under it too)", or
// with the number of others, grouped in threes, in the same parentheses.
func Message(first string, count int) string {
	if first == reservedName {
		return i18n.T("reservedpath.err_root_file")
	}
	path := renderPath("/" + first)
	switch others := count - 1; others {
	case 0:
		return i18n.Tf("reservedpath.err_file_under", path)
	case 1:
		return i18n.Tf("reservedpath.err_file_under_one_other", path)
	default:
		return i18n.Tf("reservedpath.err_file_under_others", path, i18n.GroupThousands(others))
	}
}

// maxRenderedPathBytes is the longest a path is shown, before "...".
const maxRenderedPathBytes = 200

// renderPath shows path, a file name from the user's tree that can hold any
// bytes, so that printing it cannot break or drive the terminal: each byte
// that is not part of a valid UTF-8 character is written \xHH, and so is each
// byte of a control character (below U+0020, or U+007F to U+009F) or of a
// format character (Unicode category Cf, such as a bidi override or a
// zero-width space), with two uppercase hexadecimal digits. Every other
// character is itself. A path or a rendering longer than maxRenderedPathBytes
// bytes is cut: whole characters and escapes are taken in order while each
// fits in that many bytes, stopping at the first that does not, and "..." is
// appended, so a cut never leaves invalid UTF-8 or half an escape.
//
// Only a prefix of the path is decoded, so the cost does not grow with the
// path. Each character or escape renders to at least as many bytes as it
// occupies in the path, so a rendering of at most maxRenderedPathBytes bytes
// comes from that many bytes of the path, and a longer path always renders
// longer. The three extra bytes let a four-byte character that starts before
// the cap be read whole.
func renderPath(path string) string {
	head := path
	if len(head) > maxRenderedPathBytes+3 {
		head = head[:maxRenderedPathBytes+3]
	}
	units := pathUnits(head)

	rendered := strings.Join(units, "")
	if len(path) <= maxRenderedPathBytes && len(rendered) <= maxRenderedPathBytes {
		return rendered
	}

	var b strings.Builder
	room := maxRenderedPathBytes
	for _, unit := range units {
		if len(unit) > room {
			break
		}
		b.WriteString(unit)
		room -= len(unit)
	}
	b.WriteString("...")
	return b.String()
}

// pathUnits cuts s into the pieces renderPath shows: each valid UTF-8
// character, as itself or escaped when invisible, and each other byte,
// escaped. utf8.DecodeRuneInString answers RuneError both for a byte that does
// not start a valid character, with a width of 1, and for a real U+FFFD, with a
// width of 3, so the width tells them apart.
func pathUnits(s string) []string {
	var units []string
	for len(s) > 0 {
		r, width := utf8.DecodeRuneInString(s)
		unit := s[:width]
		if (r == utf8.RuneError && width == 1) || invisible(r) {
			unit = escape(unit)
		}
		units = append(units, unit)
		s = s[width:]
	}
	return units
}

func invisible(r rune) bool {
	return r < 0x20 || (r >= 0x7F && r <= 0x9F) || unicode.Is(unicode.Cf, r)
}

func escape(raw string) string {
	var b strings.Builder
	for i := 0; i < len(raw); i++ {
		fmt.Fprintf(&b, "\\x%02X", raw[i])
	}
	return b.String()
}

// DecodeOnce percent-decodes path once: every % followed by two hexadecimal
// digits, in either case, becomes the byte they spell, and any other % is kept
// as it is. The result may hold a NUL or bytes that are not valid UTF-8.
func DecodeOnce(path string) string {
	if !strings.Contains(path, "%") {
		return path
	}
	var b strings.Builder
	b.Grow(len(path))
	for i := 0; i < len(path); i++ {
		if path[i] == '%' && i+2 < len(path) {
			high, okHigh := hexValue(path[i+1])
			low, okLow := hexValue(path[i+2])
			if okHigh && okLow {
				b.WriteByte(high<<4 | low)
				i += 2
				continue
			}
		}
		b.WriteByte(path[i])
	}
	return b.String()
}

func hexValue(c byte) (byte, bool) {
	switch {
	case '0' <= c && c <= '9':
		return c - '0', true
	case 'a' <= c && c <= 'f':
		return c - 'a' + 10, true
	case 'A' <= c && c <= 'F':
		return c - 'A' + 10, true
	default:
		return 0, false
	}
}
