// Package formsfile lints a deploy-root _forms file before upload, with the
// server's rules in the server's order, so a directory deploy is stopped on
// the first fault with the message the server would give for it.
//
// The lint is UX only. The CLI is untrusted, so the server parses and judges
// the same file and stays the single authority; a lint that disagrees with the
// server is a UX bug, not a security hole. Both implementations are held to the
// cases in testdata/forms_file_cases.json. The checks that depend on the
// account, such as a destination that declined, are the server's alone.
//
// The order of judgement decides which message a file gets, so it is the
// server's:
//
//  1. the file is UTF-8;
//  2. it is at most maxBytes, counted as stored, a byte-order mark included;
//  3. no line is over maxLineBytes, judged on every line before any line is
//     parsed, and the first line over it named. A line is counted without its
//     line ending, and line 1 without the byte-order mark;
//  4. each form line, in line order, by the first of these rows that any part
//     of it breaks: a full-width or no-break space anywhere on the line, the
//     name, a name declared on an earlier line, a field after the name that
//     starts with #, a field that is not key=value or has a key other than to
//     and success, an option given twice or empty, to=, then success=. Within
//     a row, the first field at fault in field order is the one named, and a
//     repeated option is given twice even when its value is also empty.
package formsfile

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"unicode/utf8"

	"github.com/kamakiri-labs/kamakiri/internal/emailaddress"
	"github.com/kamakiri-labs/kamakiri/internal/forms"
	"github.com/kamakiri-labs/kamakiri/internal/i18n"
	"github.com/kamakiri-labs/kamakiri/internal/reservedpath"
)

// The caps are the server's defaults. The server reads its own from its
// configuration and stays the authority, so a server configured otherwise
// refuses a file this lint passed, or accepts one it refused.
const (
	maxBytes     = 16384
	maxLineBytes = 2048
	maxNameBytes = 32
)

// chunkBytes is the size of the chunks Lint checks the encoding in. It is a
// variable so the tests can cut characters at a few bytes.
var chunkBytes = 65536

// readFile reads the file whole once the encoding scan and the size check have
// passed. It is a variable so the tests can make that read fail.
var readFile = os.ReadFile

// Lint checks <dir>/_forms when it is present and a regular file, links
// followed, and returns the server's message for its first fault, or nil.
//
// Unlike the _redirects and _headers lints, a file whose status cannot be read,
// or that cannot be opened or read, is refused with the could-not-be-read
// message, since the server refuses it so. And unlike them, the encoding is
// judged before the size, as the server judges it: the file is scanned for
// UTF-8 in chunks of chunkBytes bytes, then its size on disk is compared with
// the cap, and only then is it read whole and given to Parse. So a file both
// over the cap and not UTF-8 is refused as not UTF-8, and neither it nor a
// UTF-8 file over the cap is loaded.
func Lint(dir string) error {
	path := filepath.Join(dir, "_forms")

	info, err := os.Stat(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return errUnreadable()
	}
	if !info.Mode().IsRegular() {
		return nil
	}

	if err := scanEncoding(path); err != nil {
		return err
	}
	if info.Size() > maxBytes {
		return errTooLarge()
	}

	content, err := readFile(path)
	if err != nil {
		return errUnreadable()
	}
	return Parse(content)
}

// scanEncoding judges the file at path as UTF-8 over a stream of chunks, so
// its memory is constant whatever the file's size. A character the previous
// chunk cut short is carried in front of the next chunk and judged with it,
// and a file that ends with one is not UTF-8.
func scanEncoding(path string) error {
	f, err := os.Open(path)
	if err != nil {
		return errUnreadable()
	}
	defer f.Close()

	buf := make([]byte, chunkBytes)
	var carry []byte
	for {
		n, err := f.Read(buf)
		if n > 0 {
			data := append(carry, buf[:n]...)
			whole := len(data) - cutSize(data)
			if !utf8.Valid(data[:whole]) {
				return errNotUTF8()
			}
			carry = append([]byte(nil), data[whole:]...)
		}
		if err == io.EOF {
			break
		}
		if err != nil {
			return errUnreadable()
		}
	}
	if len(carry) > 0 {
		return errNotUTF8()
	}
	return nil
}

// cutSize is how many bytes at the end of data belong to a character the
// chunk cut short: its last sequence, when that sequence's lead byte announces
// more bytes than are left, and 0 otherwise. The cut always falls before a
// byte that is not a continuation byte, which in valid UTF-8 starts a
// character, so the file is valid exactly when every part judged is valid and
// nothing is left cut at the end.
func cutSize(data []byte) int {
	for bytes := 1; bytes <= 3 && bytes <= len(data); bytes++ {
		b := data[len(data)-bytes]
		if 0x80 <= b && b <= 0xBF {
			continue
		}
		if sequenceSize(b) > bytes {
			return bytes
		}
		return 0
	}
	return 0
}

func sequenceSize(lead byte) int {
	switch {
	case 0xC0 <= lead && lead <= 0xDF:
		return 2
	case 0xE0 <= lead && lead <= 0xEF:
		return 3
	case 0xF0 <= lead && lead <= 0xF7:
		return 4
	default:
		return 1
	}
}

// Parse judges _forms content already in memory, in the order Lint does, and
// returns the server's message for its first fault, or nil when the file is
// accepted. A file with no form line is accepted.
func Parse(content []byte) error {
	if !utf8.Valid(content) {
		return errNotUTF8()
	}
	if len(content) > maxBytes {
		return errTooLarge()
	}

	lines := splitLines(strings.TrimPrefix(string(content), "\ufeff"))
	for i, line := range lines {
		if len(line) > maxLineBytes {
			return lineError(i+1, i18n.Tf("formsfile.err_line_too_long", i18n.GroupThousands(maxLineBytes)))
		}
	}

	declared := make(map[string]bool)
	for i, line := range lines {
		name, reason := judgeLine(line, declared)
		if reason != "" {
			return lineError(i+1, reason)
		}
		if name != "" {
			declared[name] = true
		}
	}
	return nil
}

// splitLines splits text at each line ending: \r\n is one ending, and a lone
// \r or \n is one, so \n\r is two.
func splitLines(text string) []string {
	var lines []string
	start := 0
	for i := 0; i < len(text); i++ {
		switch text[i] {
		case '\n':
			lines = append(lines, text[start:i])
			start = i + 1
		case '\r':
			lines = append(lines, text[start:i])
			if i+1 < len(text) && text[i+1] == '\n' {
				i++
			}
			start = i + 1
		}
	}
	return append(lines, text[start:])
}

// judgeLine returns the name a form line declares, or the reason it is
// refused. A comment or a blank line gives neither. Only U+0020 and U+0009
// make a line blank or indent a comment, so a line that starts with a
// full-width or no-break space is a form line, refused for it.
func judgeLine(line string, declared map[string]bool) (name, reason string) {
	rest := strings.TrimLeft(line, " \t")
	if rest == "" || strings.HasPrefix(rest, "#") {
		return "", ""
	}

	// A form line holds a character other than a space or a tab, so it has at
	// least one field.
	fields := strings.FieldsFunc(line, func(r rune) bool { return r == ' ' || r == '\t' })
	name, options := fields[0], fields[1:]

	if strings.ContainsRune(line, '\u00a0') || strings.ContainsRune(line, '\u3000') {
		return "", i18n.T("formsfile.err_lookalike_space")
	}
	if !validName(name) {
		return "", i18n.Tf("formsfile.err_bad_name", forms.OneLine(name))
	}
	if declared[name] {
		return "", i18n.Tf("formsfile.err_duplicate_name", name)
	}
	for _, field := range options {
		if strings.HasPrefix(field, "#") {
			return "", i18n.T("formsfile.err_comment_after_name")
		}
	}

	type option struct{ key, value string }
	pairs := make([]option, 0, len(options))
	for _, field := range options {
		key, value, found := strings.Cut(field, "=")
		if !found || (key != "to" && key != "success") {
			return "", i18n.Tf("formsfile.err_unknown_option", forms.OneLine(field))
		}
		pairs = append(pairs, option{key, value})
	}

	given := make(map[string]string, len(pairs))
	for _, pair := range pairs {
		if _, twice := given[pair.key]; twice {
			return "", i18n.Tf("formsfile.err_option_twice", pair.key)
		}
		if pair.value == "" {
			return "", i18n.Tf("formsfile.err_option_empty", pair.key)
		}
		given[pair.key] = pair.value
	}

	if to, ok := given["to"]; ok {
		if _, valid := emailaddress.Normalize(to); !valid {
			return "", i18n.Tf("formsfile.err_bad_to", forms.OneLine("to="+to))
		}
	}
	if success, ok := given["success"]; ok && !successPath(success) {
		return "", i18n.T("formsfile.err_bad_success")
	}
	return name, ""
}

// validName reports whether name is 1 to 32 bytes from a-z, 0-9 and -.
func validName(name string) bool {
	if name == "" || len(name) > maxNameBytes {
		return false
	}
	for i := 0; i < len(name); i++ {
		c := name[i]
		if !('a' <= c && c <= 'z' || '0' <= c && c <= '9' || c == '-') {
			return false
		}
	}
	return true
}

// successPath reports whether value is a path a success= may name. The
// character and escape rules judge the whole value, its query and fragment
// included. The dot-segment and reserved-path rules judge only the path, the
// value up to its first ? or #, since only the path is resolved and routed:
// /thanks/?next=/_kamakiri/x lands on /thanks/. A format character (Unicode
// category Cf) is not a control character and is accepted.
func successPath(value string) bool {
	path := value
	if i := strings.IndexAny(value, "?#"); i != -1 {
		path = value[:i]
	}
	return strings.HasPrefix(value, "/") && !strings.HasPrefix(value, "//") &&
		!strings.ContainsFunc(value, forbiddenInSuccess) &&
		!hasForbiddenEscape(value) &&
		!hasDotSegment(path) &&
		!reservedpath.Names(path)
}

// forbiddenInSuccess is a backslash, a brace, a star, or a character of
// Unicode category Cc: U+0000 to U+001F, U+007F and U+0080 to U+009F.
func forbiddenInSuccess(r rune) bool {
	switch r {
	case '\\', '{', '}', '*':
		return true
	}
	return r < 0x20 || 0x7F <= r && r <= 0x9F
}

// hasForbiddenEscape reports whether value holds %2f, %5c, %0d or %0a, in
// either case. A % not followed by two hexadecimal digits is ordinary text.
func hasForbiddenEscape(value string) bool {
	for i := 0; i+2 < len(value); i++ {
		if value[i] != '%' {
			continue
		}
		switch value[i+1 : i+3] {
		case "2f", "2F", "5c", "5C", "0d", "0D", "0a", "0A":
			return true
		}
	}
	return false
}

// hasDotSegment reports whether path, decoded once, has a segment that is
// exactly . or .. once split on /.
func hasDotSegment(path string) bool {
	for _, segment := range strings.Split(reservedpath.DecodeOnce(path), "/") {
		if segment == "." || segment == ".." {
			return true
		}
	}
	return false
}

func lineError(line int, reason string) error {
	return fmt.Errorf("%s: %s", i18n.Tf("formsfile.err_line", line), reason)
}

func errNotUTF8() error { return errors.New(i18n.T("formsfile.err_not_utf8")) }

func errTooLarge() error {
	return errors.New(i18n.Tf("formsfile.err_too_large", i18n.GroupThousands(maxBytes/1024)))
}

func errUnreadable() error { return errors.New(i18n.T("formsfile.err_unreadable")) }
