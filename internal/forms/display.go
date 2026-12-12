package forms

import (
	"strings"
	"unicode"
	"unicode/utf8"
)

// The display rule for text that came from a `_forms` file or a visitor's post,
// the same rule the server's mails apply, held to the same cases by
// testdata/display_cases.json.
//
// A line break is CR LF, a lone CR, a lone LF, VT, FF, U+0085, U+2028 or
// U+2029, so CR LF is one break and LF CR two. Each C0 control other than tab
// and the breaks, DEL, each C1 control other than U+0085, and each character
// of general category Cf is written as `\xHH`, one escape per byte of its UTF-8
// encoding with two uppercase hex digits, and so is each byte that is not part
// of valid UTF-8. Tab and every other character, private-use and unassigned
// code points included, are written as themselves. The format characters are
// Go's unicode.Cf; the shared cases hold the first and last character of each
// of its ranges, so a Unicode version on either side that drops one of them
// fails a test. A character a newer version adds to the category is escaped
// only by the side that has that version.

const hexDigits = "0123456789ABCDEF"

// Lines returns s split at its line breaks, with controls, format characters
// and invalid bytes escaped, so no line holds anything a terminal acts on. An
// empty s is one empty line, and an s ending in a break ends with an empty
// line. The cost is linear in the size of s, and any string is accepted.
func Lines(s string) []string { return render(s, true) }

// OneLine returns s as Lines writes it, with every line break written as
// escapes too, so the result holds no line break at all: CR LF becomes
// `\x0D\x0A`.
func OneLine(s string) string { return render(s, false)[0] }

func render(s string, split bool) []string {
	var lines []string
	var line strings.Builder
	escape := func(raw string) {
		for i := 0; i < len(raw); i++ {
			line.WriteString(`\x`)
			line.WriteByte(hexDigits[raw[i]>>4])
			line.WriteByte(hexDigits[raw[i]&0x0F])
		}
	}
	lineBreak := func(raw string) {
		if !split {
			escape(raw)
			return
		}
		lines = append(lines, line.String())
		line.Reset()
	}

	for i := 0; i < len(s); {
		c := s[i]
		switch {
		case c == '\r' && i+1 < len(s) && s[i+1] == '\n':
			lineBreak(s[i : i+2])
			i += 2
		case c == '\t' || 0x20 <= c && c <= 0x7E:
			line.WriteByte(c)
			i++
		case c == '\n' || c == '\v' || c == '\f' || c == '\r':
			lineBreak(s[i : i+1])
			i++
		default:
			// A command-line argument can hold any bytes, so a byte that does
			// not start a valid sequence is escaped alone. U+FFFD itself
			// decodes with a width of 3 and is kept like any other character.
			r, size := utf8.DecodeRuneInString(s[i:])
			switch {
			case r == utf8.RuneError && size == 1:
				escape(s[i : i+1])
			case r == 0x85 || r == 0x2028 || r == 0x2029:
				lineBreak(s[i : i+size])
			case r < 0x20 || 0x7F <= r && r <= 0x9F || unicode.Is(unicode.Cf, r):
				escape(s[i : i+size])
			default:
				line.WriteString(s[i : i+size])
			}
			i += size
		}
	}
	return append(lines, line.String())
}
