package reservedpath

import (
	"encoding/hex"
	"encoding/json"
	"os"
	"testing"

	"github.com/kamakiri-labs/kamakiri/internal/i18n"
)

// The catalog is pinned to English so the shared cases, which hold the
// server's English text, match whatever locale the suite runs under.
func TestMain(m *testing.M) {
	i18n.Load("en")
	os.Exit(m.Run())
}

// namesCase is one case of the names list in testdata/reserved_path_cases.json.
// Exactly one of Path and PathHex is set: PathHex carries bytes a JSON string
// cannot, such as a byte that is not valid UTF-8.
type namesCase struct {
	Name    string  `json:"name"`
	Path    *string `json:"path"`
	PathHex *string `json:"path_hex"`
	Names   *bool   `json:"names"`
}

// loadNamesCases reads the names cases and holds the file to its shape: some
// cases, each with exactly one input and an expectation. Any other key of the
// file is left alone. The same file is read by the server's own implementation
// of the rule, so the two cannot drift apart without one of the two tests
// failing.
func loadNamesCases(t *testing.T) []namesCase {
	t.Helper()
	raw, err := os.ReadFile("testdata/reserved_path_cases.json")
	if err != nil {
		t.Fatalf("reading the reserved path cases: %v", err)
	}
	var file struct {
		Names []namesCase `json:"names"`
	}
	if err := json.Unmarshal(raw, &file); err != nil {
		t.Fatalf("decoding the reserved path cases: %v", err)
	}
	if len(file.Names) == 0 {
		t.Fatal("the reserved path cases file holds no names case")
	}
	for _, c := range file.Names {
		if (c.Path == nil) == (c.PathHex == nil) {
			t.Fatalf("case %q must have exactly one of path and path_hex", c.Name)
		}
		if c.Names == nil {
			t.Fatalf("case %q must have names", c.Name)
		}
	}
	return file.Names
}

func (c namesCase) path(t *testing.T) string {
	t.Helper()
	if c.Path != nil {
		return *c.Path
	}
	b, err := hex.DecodeString(*c.PathHex)
	if err != nil {
		t.Fatalf("case %q: path_hex: %v", c.Name, err)
	}
	return string(b)
}

func TestTheSharedReservedPathCases(t *testing.T) {
	for _, c := range loadNamesCases(t) {
		t.Run(c.Name, func(t *testing.T) {
			path := c.path(t)
			if got := Names(path); got != *c.Names {
				t.Errorf("Names(%q) = %v, want %v", path, got, *c.Names)
			}
		})
	}
}

// messageCase is one case of the messages list in
// testdata/reserved_path_cases.json: a deploy's published paths and the
// refusal they get. Exactly one of Published and PublishedHex is set, the
// latter one lowercase hex string per path for bytes a JSON string cannot hold.
// Message is kept raw so that a case without the key is told apart from one
// whose message is null, which means nothing is under the reserved path.
type messageCase struct {
	Name         string          `json:"name"`
	Published    *[]string       `json:"published"`
	PublishedHex *[]string       `json:"published_hex"`
	Message      json.RawMessage `json:"message"`
}

// loadMessageCases reads the messages cases and holds the file to their shape,
// as loadNamesCases does for the names cases. The server builds its refusal
// from the same cases, so the two messages cannot drift apart without one of
// the two tests failing.
func loadMessageCases(t *testing.T) []messageCase {
	t.Helper()
	raw, err := os.ReadFile("testdata/reserved_path_cases.json")
	if err != nil {
		t.Fatalf("reading the reserved path cases: %v", err)
	}
	var file struct {
		Messages []messageCase `json:"messages"`
	}
	if err := json.Unmarshal(raw, &file); err != nil {
		t.Fatalf("decoding the reserved path cases: %v", err)
	}
	if len(file.Messages) == 0 {
		t.Fatal("the reserved path cases file holds no messages case")
	}
	for _, c := range file.Messages {
		if (c.Published == nil) == (c.PublishedHex == nil) {
			t.Fatalf("case %q must have exactly one of published and published_hex", c.Name)
		}
		if c.Message == nil {
			t.Fatalf("case %q must have message", c.Name)
		}
	}
	return file.Messages
}

func (c messageCase) published(t *testing.T) []string {
	t.Helper()
	if c.Published != nil {
		return *c.Published
	}
	paths := make([]string, 0, len(*c.PublishedHex))
	for _, h := range *c.PublishedHex {
		b, err := hex.DecodeString(h)
		if err != nil {
			t.Fatalf("case %q: published_hex: %v", c.Name, err)
		}
		paths = append(paths, string(b))
	}
	return paths
}

func TestTheSharedReservedPathMessageCases(t *testing.T) {
	for _, c := range loadMessageCases(t) {
		t.Run(c.Name, func(t *testing.T) {
			var want *string
			if err := json.Unmarshal(c.Message, &want); err != nil {
				t.Fatalf("message: %v", err)
			}
			first, count := PublishedUnder(c.published(t))
			if want == nil {
				if count != 0 {
					t.Errorf("PublishedUnder() = (%q, %d), want nothing under the reserved path", first, count)
				}
				return
			}
			if count == 0 {
				t.Fatalf("PublishedUnder() found nothing under the reserved path, want %q", *want)
			}
			if got := Message(first, count); got != *want {
				t.Errorf("Message(%q, %d) =\n%q\nwant:\n%q", first, count, got, *want)
			}
		})
	}
}

// The Japanese entries are formatted with their arguments and read whole, so a
// verb out of place or a stray character shows; the rendered path is the same
// in both languages.
func TestMessageInJapanese(t *testing.T) {
	i18n.Load("ja")
	t.Cleanup(func() { i18n.Load("en") })

	for _, tt := range []struct {
		first string
		count int
		want  string
	}{
		{"_kamakiri", 3, "/_kamakiri は /_kamakiri/ 以下のすべてとともに、どのサイトでも予約されています。名前を変更してください。"},
		{"_kamakiri/logo.png", 1, "/_kamakiri/logo.png は /_kamakiri/ の下にあります。/_kamakiri/ はどのサイトでも予約されています。ファイル名またはフォルダ名を変更してください。"},
		{"_kamakiri/a\x1b.png", 2, "/_kamakiri/a\\x1B.png は /_kamakiri/ の下にあります。/_kamakiri/ はどのサイトでも予約されています。ファイル名またはフォルダ名を変更してください（ほかに1件のファイルもその下にあります）。"},
		{"_kamakiri/logo.png", 1235, "/_kamakiri/logo.png は /_kamakiri/ の下にあります。/_kamakiri/ はどのサイトでも予約されています。ファイル名またはフォルダ名を変更してください（ほかに1,234件のファイルもその下にあります）。"},
	} {
		if got := Message(tt.first, tt.count); got != tt.want {
			t.Errorf("Message(%q, %d) =\n%q\nwant:\n%q", tt.first, tt.count, got, tt.want)
		}
	}
}

func TestPublishedUnder(t *testing.T) {
	tests := []struct {
		name      string
		paths     []string
		wantFirst string
		wantCount int
	}{
		{"nil", nil, "", 0},
		{"an empty list", []string{}, "", 0},
		{"a file directly under the folder", []string{"index.html", "_kamakiri/logo.png"}, "_kamakiri/logo.png", 1},
		{"a file in a subfolder of the folder", []string{"_kamakiri/a/b.css"}, "_kamakiri/a/b.css", 1},
		{"a root file named exactly _kamakiri", []string{"index.html", "_kamakiri"}, "_kamakiri", 1},
		{"a path listed twice is counted once", []string{"_kamakiri/a.css", "index.html", "_kamakiri/a.css"}, "_kamakiri/a.css", 1},
		{"the first in list order, with the count of distinct paths",
			[]string{"index.html", "_kamakiri/z.css", "_kamakiri/a.css", "_kamakiri/z.css", "_kamakiri/m/n.js"},
			"_kamakiri/z.css", 3},
		{"a longer name", []string{"_kamakiri2/x"}, "", 0},
		{"a longer name with no slash", []string{"_kamakirix"}, "", 0},
		{"a name with a suffix", []string{"_kamakiri.txt"}, "", 0},
		{"the name in a deeper folder", []string{"a/_kamakiri/x"}, "", 0},
		{"an encoded underscore, never decoded", []string{"%5Fkamakiri/x"}, "", 0},
		{"another case", []string{"_Kamakiri/x"}, "", 0},
		{"a leading slash", []string{"/_kamakiri/x"}, "", 0},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			first, count := PublishedUnder(tt.paths)
			if first != tt.wantFirst || count != tt.wantCount {
				t.Errorf("PublishedUnder(%q) = (%q, %d), want (%q, %d)", tt.paths, first, count, tt.wantFirst, tt.wantCount)
			}
		})
	}
}

func TestDecodeOnce(t *testing.T) {
	tests := []struct {
		name string
		in   string
		want string
	}{
		{"upper-case hex digits", "/%5Fkamakiri", "/_kamakiri"},
		{"lower-case hex digits", "/%5fkamakiri", "/_kamakiri"},
		{"mixed-case hex digits", "%4a%4B", "JK"},
		{"an encoded slash", "/a%2Fb", "/a/b"},
		{"a lone percent sign", "/a%b", "/a%b"},
		{"a percent sign at the end", "/a%", "/a%"},
		{"a percent sign and one hex digit at the end", "/a%5", "/a%5"},
		{"a non-hexadecimal byte after the percent sign", "/%z1", "/%z1"},
		{"a non-hexadecimal second byte", "/%1z", "/%1z"},
		{"a stray percent sign ahead of an escape", "/%%5F", "/%_"},
		{"a doubly encoded escape, decoded once", "/%255F", "/%5F"},
		{"NUL", "/%00/x", "/\x00/x"},
		{"a byte that is not valid UTF-8", "/%ff", "/\xff"},
		{"a raw byte that is not valid UTF-8 is kept", "/\xff%41", "/\xffA"},
		{"the empty string", "", ""},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := DecodeOnce(tt.in); got != tt.want {
				t.Errorf("DecodeOnce(%q) = %q, want %q", tt.in, got, tt.want)
			}
		})
	}
}
