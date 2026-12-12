package redirects

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/kamakiri-labs/kamakiri/internal/i18n"
)

// The catalog is pinned to English so the assertions below hold whatever
// locale the suite runs under: every lint message renders from the message
// catalog. Load rather than Setup: nothing here reports which language is
// in force, only renders in it.
func TestMain(m *testing.M) {
	i18n.Load("en")
	os.Exit(m.Run())
}

func TestParseAccepted(t *testing.T) {
	tests := []struct {
		name    string
		content string
	}{
		{"exact default 301", "/old /new"},
		{"explicit 302", "/a /b 302"},
		{"explicit 303", "/a /b 303"},
		{"explicit 307", "/a /b 307"},
		{"explicit 308", "/a /b 308"},
		{"wildcard splat", "/blog/* /articles/:splat"},
		{"splat to root", "/old/* /:splat"},
		{"multi-segment splat", "/a/b/* /x/y/:splat 308"},
		{"comments and blanks", "# comment\n/a /b\n\n# another\n/c /d 302"},
		{"comments-only", "# only a comment\n\n"},
		{"empty", ""},
		{"CRLF and lone CR", "/a /b\r\n/c /d\r"},
		{"leading BOM", "\ufeff/a /b"},
		{"multi space and tab separation", "/a \t  /b\t301"},
		{"non-scheme colon target", "/old /a:b"},
		{"root target", "/old /"},
		{"the reserved name in a deeper source", "/a/_kamakiri /b"},
		{"the reserved path in the target's query", "/a /thanks?next=/_kamakiri/sent"},
		{"the reserved path in the target's fragment", "/a /thanks#/_kamakiri"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if err := Parse([]byte(tt.content)); err != nil {
				t.Errorf("Parse(%q) = %v, want nil", tt.content, err)
			}
		})
	}
}

func TestParseRejected(t *testing.T) {
	tests := []struct {
		name    string
		content string
		want    string // substring expected in the error
	}{
		{"status 200", "/a /b 200", "_redirects line 1: invalid status 200"},
		{"non-redirect 3xx", "/a /b 304", "_redirects line 1: invalid status 304"},
		{"external http", "/a http://evil.com", "_redirects line 1: to must start with /"},
		{"protocol-relative", "/a //evil.com", "site-absolute"},
		{"backslash authority", "/a /\\evil.com", "_redirects line 1:"},
		{"encoded slash", "/a /%2f%2fevil.com", "encoded slash or backslash"},
		{"encoded backslash", "/a /%5cevil.com", "encoded slash or backslash"},
		{"named placeholder", "/movies/:id /media/:id", "named placeholders"},
		{"literal star in source", "/a*b /c", "_redirects line 1:"},
		{"literal star in destination", "/a/* /b/*", "use :splat (not *)"},
		{"splat not at suffix", "/a/* /b/:splat/c", "_redirects line 1:"},
		{"splat in source", "/a/:splat /b", "_redirects line 1: :splat is only allowed in the destination"},
		{"wildcard source without splat", "/a/* /b", "_redirects line 1: from ends with *"},
		{"forced rule", "/a /b 301!", "forced"},
		{"too many fields", "/a /b 302 Country=au", "_redirects line 1: too many fields"},
		{"missing destination", "/only-one-field", "_redirects line 1: missing destination"},
		{"control character", "/a\f /b", "control character"},
		{"brace in source", "/a{b /c", "_redirects line 1: from contains forbidden characters"},
		{"line number reported", "/a /b\n/c /d\n/e http://evil", "_redirects line 3:"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := Parse([]byte(tt.content))
			if err == nil {
				t.Fatalf("Parse(%q) = nil, want error", tt.content)
			}
			if !strings.Contains(err.Error(), tt.want) {
				t.Errorf("Parse(%q) error = %q, want to contain %q", tt.content, err.Error(), tt.want)
			}
		})
	}
}

// A rejection the user reads as one line is two catalog lookups in the source:
// the "_redirects line N" frame and the message it fronts. A substring check on
// the message alone still passes when the frame is looked up from the wrong key,
// so these cases compare the whole error string. Each rule sits on line 2,
// behind a comment, so the frame's number is pinned as well as its wording, one
// case per rejection shape covered here.
func TestParseRejectionsRenderTheWholeLine(t *testing.T) {
	tests := []struct {
		name string
		rule string
		want string
	}{
		{"line too long", "/old " + strings.Repeat("/b", maxLineBytes),
			fmt.Sprintf("_redirects line 2: line is too long (limit %d bytes)", maxLineBytes)},
		{"status is not a number", "/a /b 404x",
			"_redirects line 2: invalid status code; expected 301, 302, 303, 307, or 308"},
		{"forced redirect", "/a /b 301!",
			"_redirects line 2: forced redirects (a '!' suffix) are not supported"},
		{"control character in a path", "/a\x01 /b",
			"_redirects line 2: path contains a control character"},
		{"splat before the last segment of a splat destination", "/a/* /x/:splat/y/:splat",
			"_redirects line 2: :splat is only allowed as the destination's trailing path segment"},
		{"named placeholder before a trailing splat", "/a/* /x/:name/:splat",
			"_redirects line 2: named placeholders (:name) are not supported"},
		{"splat not trailing in the destination", "/a/* /x/:splat/y",
			"_redirects line 2: :splat is only allowed as the destination's trailing path segment"},
		{"named placeholder in the destination", "/a /b/:other",
			"_redirects line 2: named placeholders (:name) are not supported"},
		{"encoded CRLF in the source", "/a%0d /b",
			"_redirects line 2: from contains encoded CRLF characters"},
		{"wildcard away from the end", "/a*b /c",
			"_redirects line 2: from: wildcard * is only allowed as the last character"},
		{"destination wildcard without a source one", "/a /b/:splat",
			"_redirects line 2: to ends with * but from does not"},
		{"a reserved source", "/_kamakiri/x /b",
			"_redirects line 2: /_kamakiri/ is reserved"},
		{"a reserved target", "/a /_kamakiri/x",
			"_redirects line 2: /_kamakiri/ is reserved"},
		{"a reserved source with an encoded CR in the target", "/_kamakiri/x /b%0d",
			"_redirects line 2: to contains encoded CRLF characters"},
		{"a reserved target holding an encoded LF", "/a /_kamakiri/x%0a",
			"_redirects line 2: to contains encoded CRLF characters"},
		{"a reserved source whose wildcard is away from the end", "/_kamakiri/a*b /x",
			"_redirects line 2: /_kamakiri/ is reserved"},
		{"a source whose wildcard is away from the end, with a reserved target", "/a*b /_kamakiri/x",
			"_redirects line 2: /_kamakiri/ is reserved"},
		{"a reserved wildcard source with an exact target", "/_kamakiri/* /x",
			"_redirects line 2: /_kamakiri/ is reserved"},
		{"a reserved target with a query", "/a /_kamakiri?a=1",
			"_redirects line 2: /_kamakiri/ is reserved"},
		{"a reserved target with a fragment", "/a /_kamakiri#x",
			"_redirects line 2: /_kamakiri/ is reserved"},
		{"a reserved splat target", "/a/* /_kamakiri/:splat",
			"_redirects line 2: /_kamakiri/ is reserved"},
		{"a reserved target with an encoded underscore", "/a /%5Fkamakiri/x",
			"_redirects line 2: /_kamakiri/ is reserved"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			content := "# a comment\n" + tt.rule
			err := Parse([]byte(content))
			if err == nil {
				t.Fatalf("Parse(%q) = nil, want error", tt.rule)
			}
			if err.Error() != tt.want {
				t.Errorf("Parse(%q) error =\n  %q\nwant:\n  %q", tt.rule, err.Error(), tt.want)
			}
		})
	}
}

// The Japanese catalog carries its own copy of the frame, so it is pinned on
// its own. A deploy lints both _redirects and _headers, and a frame without the
// file name leaves the user guessing which file the line is in.
func TestParseRejectionFrameInJapanese(t *testing.T) {
	i18n.Load("ja")
	t.Cleanup(func() { i18n.Load("en") })

	err := Parse([]byte("# a comment\n/a /b 301!"))
	if err == nil {
		t.Fatal("Parse(forced rule) = nil, want error")
	}
	if want := "_redirects 2行目: 強制リダイレクト（末尾の '!'）には対応していません"; err.Error() != want {
		t.Errorf("Parse(forced rule) error =\n  %q\nwant:\n  %q", err.Error(), want)
	}
}

func TestParseReservedRuleInJapanese(t *testing.T) {
	i18n.Load("ja")
	t.Cleanup(func() { i18n.Load("en") })

	err := Parse([]byte("# a comment\n/a /_kamakiri/x"))
	if err == nil {
		t.Fatal("Parse(reserved target) = nil, want error")
	}
	if want := "_redirects 2行目: /_kamakiri/ は予約されています"; err.Error() != want {
		t.Errorf("Parse(reserved target) error =\n  %q\nwant:\n  %q", err.Error(), want)
	}
}

func TestParseDoubleEncodedSlashAccepted(t *testing.T) {
	// %252f decodes once, in the browser, to a literal %2f that stays in the
	// path, so it never breaks the origin and must be accepted.
	if err := Parse([]byte("/old /x%252fy")); err != nil {
		t.Errorf("Parse double-encoded = %v, want nil", err)
	}
}

func TestParseNonUTF8Rejected(t *testing.T) {
	err := Parse([]byte("/a /b\xff\xfe"))
	if err == nil {
		t.Fatal("Parse(non-utf8) = nil, want error")
	}
	if want := "_redirects must be valid UTF-8 text"; !strings.Contains(err.Error(), want) {
		t.Errorf("Parse(non-utf8) error = %q, want to contain %q", err.Error(), want)
	}
}

func TestParseOverByteCap(t *testing.T) {
	big := strings.Repeat("# padding comment line\n", 5000)
	if len(big) <= maxBytes {
		t.Fatalf("test fixture too small: %d bytes", len(big))
	}
	err := Parse([]byte(big))
	if err == nil {
		t.Fatal("Parse(oversized) = nil, want error")
	}
	if want := fmt.Sprintf("_redirects is too large (limit %d bytes)", maxBytes); !strings.Contains(err.Error(), want) {
		t.Errorf("Parse(oversized) error = %q, want to contain %q", err.Error(), want)
	}
}

func TestParseOverRuleCap(t *testing.T) {
	var b strings.Builder
	for i := 0; i < maxRules+1; i++ {
		b.WriteString("/a /b\n")
	}
	if b.Len() >= maxBytes {
		t.Fatalf("rule-cap fixture exceeds byte cap: %d bytes", b.Len())
	}
	err := Parse([]byte(b.String()))
	if err == nil {
		t.Fatal("Parse(over rule cap) = nil, want error")
	}
	if want := fmt.Sprintf("too many redirect rules (limit %d)", maxRules); !strings.Contains(err.Error(), want) {
		t.Errorf("Parse(over rule cap) error = %q, want to contain %q", err.Error(), want)
	}
}

func TestParseOverLineCap(t *testing.T) {
	long := "/a" + strings.Repeat("b", maxLineBytes+50) + " /c"
	err := Parse([]byte(long))
	if err == nil {
		t.Fatal("Parse(over line cap) = nil, want error")
	}
	if want := fmt.Sprintf("line is too long (limit %d bytes)", maxLineBytes); !strings.Contains(err.Error(), want) {
		t.Errorf("Parse(over line cap) error = %q, want to contain %q", err.Error(), want)
	}
}

func TestLint(t *testing.T) {
	t.Run("absent file is nil", func(t *testing.T) {
		dir := t.TempDir()
		if err := Lint(dir); err != nil {
			t.Errorf("Lint(empty dir) = %v, want nil", err)
		}
	})

	t.Run("valid file is nil", func(t *testing.T) {
		dir := t.TempDir()
		writeRedirects(t, dir, "/old /new 301\n")
		if err := Lint(dir); err != nil {
			t.Errorf("Lint(valid) = %v, want nil", err)
		}
	})

	t.Run("malformed file errors", func(t *testing.T) {
		dir := t.TempDir()
		writeRedirects(t, dir, "/old no-slash-destination\n")
		err := Lint(dir)
		if err == nil {
			t.Fatal("Lint(malformed) = nil, want error")
		}
		if want := "_redirects line 1: to must start with /"; err.Error() != want {
			t.Errorf("Lint(malformed) error = %q, want %q", err.Error(), want)
		}
	})

	t.Run("directory named _redirects is ignored", func(t *testing.T) {
		dir := t.TempDir()
		if err := os.Mkdir(filepath.Join(dir, "_redirects"), 0755); err != nil {
			t.Fatal(err)
		}
		if err := Lint(dir); err != nil {
			t.Errorf("Lint(dir _redirects) = %v, want nil", err)
		}
	})

	t.Run("oversize file errors", func(t *testing.T) {
		dir := t.TempDir()
		writeRedirects(t, dir, strings.Repeat("# pad\n", 20000))
		err := Lint(dir)
		if err == nil {
			t.Fatal("Lint(oversize) = nil, want error")
		}
		if want := fmt.Sprintf("_redirects is too large (limit %d bytes)", maxBytes); !strings.Contains(err.Error(), want) {
			t.Errorf("Lint(oversize) error = %q, want to contain %q", err.Error(), want)
		}
	})
}

func writeRedirects(t *testing.T, dir, content string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, "_redirects"), []byte(content), 0644); err != nil {
		t.Fatal(err)
	}
}
