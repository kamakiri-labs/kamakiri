package forms

import (
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"slices"
	"strings"
	"testing"
	"unicode"
	"unicode/utf8"
)

// displayCase is one case of testdata/display_cases.json. Exactly one of Input
// and InputHex is set: InputHex carries bytes a JSON string cannot, such as a
// byte that is not valid UTF-8 or an encoded surrogate.
type displayCase struct {
	Name     string   `json:"name"`
	Input    *string  `json:"input"`
	InputHex *string  `json:"input_hex"`
	Lines    []string `json:"lines"`
	OneLine  *string  `json:"one_line"`
}

// loadDisplayCases reads the display cases and holds the file to its shape:
// some cases, each with exactly one input and both expectations. The same file
// is read by the server's own implementation of the rule, so the two cannot
// drift apart without one of the two tests failing.
func loadDisplayCases(t *testing.T) []displayCase {
	t.Helper()
	raw, err := os.ReadFile("testdata/display_cases.json")
	if err != nil {
		t.Fatalf("reading the display cases: %v", err)
	}
	var file struct {
		Cases []displayCase `json:"cases"`
	}
	if err := json.Unmarshal(raw, &file); err != nil {
		t.Fatalf("decoding the display cases: %v", err)
	}
	if len(file.Cases) == 0 {
		t.Fatal("the display cases file holds no case")
	}
	for _, c := range file.Cases {
		if (c.Input == nil) == (c.InputHex == nil) {
			t.Fatalf("case %q must have exactly one of input and input_hex", c.Name)
		}
		if c.Lines == nil || c.OneLine == nil {
			t.Fatalf("case %q must have lines and one_line", c.Name)
		}
	}
	return file.Cases
}

func (c displayCase) input(t *testing.T) string {
	t.Helper()
	if c.Input != nil {
		return *c.Input
	}
	b, err := hex.DecodeString(*c.InputHex)
	if err != nil {
		t.Fatalf("case %q: input_hex: %v", c.Name, err)
	}
	return string(b)
}

func TestTheSharedDisplayCases(t *testing.T) {
	for _, c := range loadDisplayCases(t) {
		t.Run(c.Name, func(t *testing.T) {
			input := c.input(t)
			if got := Lines(input); !slices.Equal(got, c.Lines) {
				t.Errorf("Lines(%q) = %q, want %q", input, got, c.Lines)
			}
			if got := OneLine(input); got != *c.OneLine {
				t.Errorf("OneLine(%q) = %q, want %q", input, got, *c.OneLine)
			}
		})
	}
}

// Every Unicode scalar value is written as itself or as its bytes, by the
// rule's classes. Format characters are read from unicode.Cf at run time, so a
// character a Unicode update adds to the category must be escaped too.
func TestEveryScalarValueIsWrittenByItsClass(t *testing.T) {
	for r := rune(0); r <= unicode.MaxRune; r++ {
		if 0xD800 <= r && r <= 0xDFFF {
			continue
		}
		char := string(r)
		var want string
		switch {
		case r == '\t':
			want = char
		case r < 0x20, 0x7F <= r && r <= 0x9F, r == 0x2028, r == 0x2029, unicode.Is(unicode.Cf, r):
			want = escapeBytes(char)
		default:
			want = char
		}
		if got := OneLine(char); got != want {
			t.Fatalf("OneLine(U+%04X) = %q, want %q", r, got, want)
		}
	}
}

func escapeBytes(s string) string {
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		fmt.Fprintf(&b, `\x%02X`, s[i])
	}
	return b.String()
}

// The cost is linear in the value's size: a 2 MB value of every kind of
// character renders whole, each line where it should be.
func TestALargeValueRendersWhole(t *testing.T) {
	const unit = "ab‮日本\x00\xff\r\n"
	count := 2 << 20 / len(unit)
	value := strings.Repeat(unit, count)

	lines := Lines(value)
	if len(lines) != count+1 || lines[count] != "" {
		t.Fatalf("Lines() gave %d lines, want %d ending with an empty one", len(lines), count+1)
	}
	for i, line := range lines[:count] {
		if line != `ab\xE2\x80\xAE日本\x00\xFF` {
			t.Fatalf("line %d = %q", i, line)
		}
	}
	if got, want := OneLine(value), strings.Repeat(`ab\xE2\x80\xAE日本\x00\xFF\x0D\x0A`, count); got != want {
		t.Error("OneLine() of the large value is not the unit's one-line form repeated")
	}
}

// Neither function holds anything a terminal would act on, whatever the bytes:
// every result is valid UTF-8, OneLine's holds no line break, and no line of
// Lines' does either.
func TestNoResultHoldsABreakOrAnInvalidByte(t *testing.T) {
	inputs := []string{"\x1b]0;title\x07", "\xc3", "a\r", "  \u0085", "\x00\xff\xfe", "\xed\xbf\xbf"}
	for _, input := range inputs {
		for _, line := range append(Lines(input), OneLine(input)) {
			if !utf8.ValidString(line) || strings.ContainsAny(line, "\r\n\v\f\u0085  \x1b\x07") {
				t.Errorf("%q rendered %q", input, line)
			}
		}
	}
}
