package formsfile

import (
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/kamakiri-labs/kamakiri/internal/i18n"
)

// The catalog is pinned to English so the shared cases, which hold the
// server's English text, match whatever locale the suite runs under.
func TestMain(m *testing.M) {
	i18n.Load("en")
	os.Exit(m.Run())
}

const (
	casesPath  = "testdata/forms_file_cases.json"
	notUTF8    = "_forms: the file must be UTF-8"
	tooLarge   = "_forms: the file is over 16 KB"
	unreadable = "_forms: the file could not be read"
	nameRule   = "is not a form name; use 1 to 32 characters from a-z, 0-9 and -"
)

// parseCase is one case of the parse list in testdata/forms_file_cases.json.
// Exactly one of Input and InputHex is set, the latter one lowercase hex string
// of the whole file for bytes a JSON string cannot hold. Error is kept raw so
// that a case without the key is told apart from one whose error is null, which
// means the file is accepted.
type parseCase struct {
	Name     string          `json:"name"`
	Input    *string         `json:"input"`
	InputHex *string         `json:"input_hex"`
	Error    json.RawMessage `json:"error"`
}

// loadParseCases reads the parse cases from path and holds the file to their
// shape: some cases, each with exactly one input and an error. Any other key of
// the file is left alone. The server judges the same cases with its own parser,
// so the two cannot drift apart without one of the two tests failing.
func loadParseCases(path string) ([]parseCase, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("reading the forms file cases: %w", err)
	}
	var file struct {
		Parse []parseCase `json:"parse"`
	}
	if err := json.Unmarshal(raw, &file); err != nil {
		return nil, fmt.Errorf("decoding the forms file cases: %w", err)
	}
	if len(file.Parse) == 0 {
		return nil, errors.New("the forms file cases file holds no parse case")
	}
	for _, c := range file.Parse {
		if (c.Input == nil) == (c.InputHex == nil) {
			return nil, fmt.Errorf("case %q must have exactly one of input and input_hex", c.Name)
		}
		if c.Error == nil {
			return nil, fmt.Errorf("case %q must have error", c.Name)
		}
	}
	return file.Parse, nil
}

func (c parseCase) content(t *testing.T) []byte {
	t.Helper()
	if c.Input != nil {
		return []byte(*c.Input)
	}
	b, err := hex.DecodeString(*c.InputHex)
	if err != nil {
		t.Fatalf("case %q: input_hex: %v", c.Name, err)
	}
	return b
}

// want is the case's message, or nil for an accepted file.
func (c parseCase) want(t *testing.T) *string {
	t.Helper()
	var want *string
	if err := json.Unmarshal(c.Error, &want); err != nil {
		t.Fatalf("case %q: error: %v", c.Name, err)
	}
	return want
}

func assertResult(t *testing.T, call string, err error, want *string) {
	t.Helper()
	switch {
	case want == nil && err != nil:
		t.Errorf("%s = %q, want nil", call, err)
	case want != nil && err == nil:
		t.Errorf("%s = nil, want %q", call, *want)
	case want != nil && err.Error() != *want:
		t.Errorf("%s =\n%q\nwant:\n%q", call, err, *want)
	}
}

func writeForms(t *testing.T, dir string, content []byte) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, "_forms"), content, 0o600); err != nil {
		t.Fatal(err)
	}
}

// countWholeReads counts Lint's reads of the whole file from here to the end
// of the test. A refusal the encoding scan or the size check gives comes
// before any such read, so the count tells a refusal of the scan from the same
// message given by Parse afterwards.
func countWholeReads(t *testing.T) *int {
	t.Helper()
	previous := readFile
	reads := 0
	readFile = func(path string) ([]byte, error) {
		reads++
		return previous(path)
	}
	t.Cleanup(func() { readFile = previous })
	return &reads
}

func withChunkBytes(t *testing.T, n int) {
	t.Helper()
	previous := chunkBytes
	chunkBytes = n
	t.Cleanup(func() { chunkBytes = previous })
}

// Each case is judged in memory, and from a file at the default chunk size and
// at 3 bytes, where most multibyte characters are cut by a boundary.
func TestTheSharedFormsFileCases(t *testing.T) {
	cases, err := loadParseCases(casesPath)
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range cases {
		t.Run(c.Name, func(t *testing.T) {
			content := c.content(t)
			want := c.want(t)
			assertResult(t, "Parse()", Parse(content), want)

			dir := t.TempDir()
			writeForms(t, dir, content)
			for _, n := range []int{chunkBytes, 3} {
				withChunkBytes(t, n)
				assertResult(t, fmt.Sprintf("Lint() with %d-byte chunks", n), Lint(dir), want)
			}
		})
	}
}

func TestTheFormsFileCasesLoaderRefusesAMalformedFile(t *testing.T) {
	const good = `{"name": "fine", "input": "contact", "error": null}`
	for _, tt := range []struct {
		name    string
		content string
	}{
		{"no parse list", `{"other": [` + good + `]}`},
		{"a null parse list", `{"parse": null}`},
		{"an empty parse list", `{"parse": []}`},
		{"a case with both inputs", `{"parse": [{"name": "both", "input": "a", "input_hex": "61", "error": null}]}`},
		{"a case with neither input", `{"parse": [{"name": "neither", "error": null}]}`},
		{"a case with no error", `{"parse": [{"name": "no error", "input": "a"}]}`},
		{"a bad case after a good one", `{"parse": [` + good + `, {"name": "neither", "error": null}]}`},
		{"not JSON", `{"parse": [`},
	} {
		t.Run(tt.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "cases.json")
			if err := os.WriteFile(path, []byte(tt.content), 0o600); err != nil {
				t.Fatal(err)
			}
			if cases, err := loadParseCases(path); err == nil {
				t.Errorf("loadParseCases() = %d cases, nil; want an error", len(cases))
			}
		})
	}

	t.Run("a missing file", func(t *testing.T) {
		if _, err := loadParseCases(filepath.Join(t.TempDir(), "absent.json")); err == nil {
			t.Error("loadParseCases() = nil error, want one for a missing file")
		}
	})

	t.Run("a well-formed file, with another key beside parse", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "cases.json")
		content := `{"other": 1, "parse": [` + good + `, {"name": "hex", "input_hex": "ff", "error": "x"}]}`
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		cases, err := loadParseCases(path)
		if err != nil || len(cases) != 2 || cases[0].Name != "fine" || cases[1].Name != "hex" {
			t.Errorf("loadParseCases() = %+v, %v; want the two cases", cases, err)
		}
	})
}

func TestLintAnAbsentFileIsAccepted(t *testing.T) {
	if err := Lint(t.TempDir()); err != nil {
		t.Errorf("Lint() = %q, want nil", err)
	}
}

// A directory named _forms is not configuration; it is served as content.
func TestLintADirectoryNamedFormsIsAccepted(t *testing.T) {
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "_forms", "inner"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := Lint(dir); err != nil {
		t.Errorf("Lint() = %q, want nil", err)
	}
}

func TestLintALinkIsJudgedAsTheFileItLeadsTo(t *testing.T) {
	elsewhere := t.TempDir()
	target := filepath.Join(elsewhere, "forms.txt")

	dir := t.TempDir()
	if err := os.Symlink(target, filepath.Join(dir, "_forms")); err != nil {
		t.Skipf("cannot create a symbolic link here: %v", err)
	}

	if err := os.WriteFile(target, []byte("# forms\ncontact\nBad\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := Lint(dir); err == nil || err.Error() != "_forms line 3: Bad "+nameRule {
		t.Errorf("Lint() = %v, want the linked file's line 3 refused", err)
	}

	if err := os.WriteFile(target, []byte("contact to=a@b.co\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := Lint(dir); err != nil {
		t.Errorf("Lint() = %q, want nil for a good linked file", err)
	}
}

func TestLintAFileThatCannotBeOpenedIsRefused(t *testing.T) {
	if runtime.GOOS == "windows" || os.Geteuid() == 0 {
		t.Skip("file modes do not lock the file for this user")
	}
	dir := t.TempDir()
	writeForms(t, dir, []byte("contact\n"))
	path := filepath.Join(dir, "_forms")
	if err := os.Chmod(path, 0o000); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(path, 0o600) })

	reads := countWholeReads(t)
	if err := Lint(dir); err == nil || err.Error() != unreadable {
		t.Errorf("Lint() = %v, want %q", err, unreadable)
	}
	if *reads != 0 {
		t.Errorf("the file was read whole %d times, want the scan's open to refuse it first", *reads)
	}
}

// Unlike the _redirects and _headers lints, a status that cannot be read is a
// refusal, as it is on the server.
func TestLintAFileWhoseStatusCannotBeReadIsRefused(t *testing.T) {
	if runtime.GOOS == "windows" || os.Geteuid() == 0 {
		t.Skip("folder modes do not lock the folder for this user")
	}
	locked := filepath.Join(t.TempDir(), "locked")
	if err := os.Mkdir(locked, 0o700); err != nil {
		t.Fatal(err)
	}
	writeForms(t, locked, []byte("contact\n"))
	if err := os.Chmod(locked, 0o600); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(locked, 0o700) })

	if err := Lint(locked); err == nil || err.Error() != unreadable {
		t.Errorf("Lint() = %v, want %q", err, unreadable)
	}
}

// /proc/self/mem opens for its own process, and reading its first page fails,
// so a link to it fails in the middle of the encoding scan.
func TestLintAReadThatFailsDuringTheScanIsRefused(t *testing.T) {
	const mem = "/proc/self/mem"
	f, err := os.Open(mem)
	if err != nil {
		t.Skipf("%s cannot be opened here: %v", mem, err)
	}
	_, readErr := f.Read(make([]byte, 1))
	f.Close()
	if readErr == nil || readErr == io.EOF {
		t.Skipf("reading %s does not fail here", mem)
	}

	dir := t.TempDir()
	if err := os.Symlink(mem, filepath.Join(dir, "_forms")); err != nil {
		t.Skipf("cannot create a symbolic link here: %v", err)
	}
	reads := countWholeReads(t)
	if err := Lint(dir); err == nil || err.Error() != unreadable {
		t.Errorf("Lint() = %v, want %q", err, unreadable)
	}
	if *reads != 0 {
		t.Errorf("the file was read whole %d times, want the scan to refuse it first", *reads)
	}
}

// The whole file is read only after the scan and the size check, so a failure
// there is its own branch.
func TestLintAReadThatFailsAfterTheScanIsRefused(t *testing.T) {
	dir := t.TempDir()
	writeForms(t, dir, []byte("contact\n"))

	previous := readFile
	readFile = func(string) ([]byte, error) { return nil, errors.New("gone") }
	t.Cleanup(func() { readFile = previous })

	if err := Lint(dir); err == nil || err.Error() != unreadable {
		t.Errorf("Lint() = %v, want %q", err, unreadable)
	}
}

// The file is not read whole when the scan or the size check refuses it.
func TestLintReadsTheFileOnlyOnceTheFileLevelChecksPass(t *testing.T) {
	reads := countWholeReads(t)

	for _, tt := range []struct {
		name    string
		content []byte
		want    string
	}{
		{"over the size cap and not UTF-8", append(comments(20_000), 0xFF), notUTF8},
		{"over the size cap and UTF-8", comments(16_385), tooLarge},
		{"under the size cap and ending in a cut character", []byte("contact\n# " + "\u3042"[:2]), notUTF8},
		{"over the size cap and ending in a cut character", append(comments(16_484), 0xE3, 0x81), notUTF8},
	} {
		t.Run(tt.name, func(t *testing.T) {
			dir := t.TempDir()
			writeForms(t, dir, tt.content)
			for _, n := range []int{chunkBytes, 3} {
				withChunkBytes(t, n)
				*reads = 0
				if err := Lint(dir); err == nil || err.Error() != tt.want {
					t.Errorf("Lint() with %d-byte chunks = %v, want %q", n, err, tt.want)
				}
				if *reads != 0 {
					t.Errorf("the file was read whole %d times with %d-byte chunks, want none", *reads, n)
				}
			}
		})
	}

	dir := t.TempDir()
	writeForms(t, dir, []byte("contact\n"))
	*reads = 0
	if err := Lint(dir); err != nil || *reads != 1 {
		t.Errorf("Lint() = %v after %d whole reads, want nil after 1", err, *reads)
	}
}

// comments is comment lines of 2,047 bytes and their \n, padded with # to
// exactly n bytes.
func comments(n int) []byte {
	full := strings.Repeat("#"+strings.Repeat("x", 2046)+"\n", n/2048)
	return []byte(full + strings.Repeat("#", n%2048))
}

func TestLintAFileOverTheSizeCapAndNotUTF8IsRefusedAsNotUTF8(t *testing.T) {
	content := append(comments(20_000), 0xFF)
	content = append(content, comments(100)...)
	dir := t.TempDir()
	writeForms(t, dir, content)
	for _, n := range []int{chunkBytes, 3} {
		withChunkBytes(t, n)
		if err := Lint(dir); err == nil || err.Error() != notUTF8 {
			t.Errorf("Lint() with %d-byte chunks = %v, want %q", n, err, notUTF8)
		}
	}
}

func TestLintAnInvalidSequenceAcrossAChunkBoundaryIsCaught(t *testing.T) {
	for _, tt := range []struct {
		name    string
		content string
	}{
		// 0xE2 opens a three-byte sequence at the end of the first 3-byte
		// chunk, and the next byte, (, is not a continuation byte.
		{"a lead byte cut off from a byte that does not continue it", "ab\xe2(\xa1\ncontact"},
		// An overlong encoding of /, cut by the boundary.
		{"an overlong encoding", "#a\xc0\xaf\ncontact"},
		// A surrogate's three bytes, cut after the first.
		{"a surrogate", "##\xed\xa0\x80\ncontact"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			dir := t.TempDir()
			writeForms(t, dir, []byte(tt.content))
			for _, n := range []int{1, 2, 3, 4, chunkBytes} {
				withChunkBytes(t, n)
				if err := Lint(dir); err == nil || err.Error() != notUTF8 {
					t.Errorf("Lint() with %d-byte chunks = %v, want %q", n, err, notUTF8)
				}
			}
		})
	}
}

func TestLintCharactersCutByChunkBoundariesAreAccepted(t *testing.T) {
	// ￠ is EF BF A0, so a boundary after its second byte leaves a cut
	// character whose last byte present is the highest continuation byte.
	// U+07FF, U+0800 and U+10FFFF lead with DF, E0 and F4: the last two-byte
	// lead, the first three-byte lead, and the last lead a valid four-byte
	// character can have. Cutting each one pins that bound.
	content := "# é あ😀い😀う￠ ߿ ࠀ \U0010ffff a߿ abࠀ\ncontact success=/お礼/😀/é￠\n# 😀😀😀😀éé￠￠\n"
	dir := t.TempDir()
	writeForms(t, dir, []byte(content))
	for _, n := range []int{1, 2, 3, 4, 5, 7, chunkBytes} {
		withChunkBytes(t, n)
		if err := Lint(dir); err != nil {
			t.Errorf("Lint() with %d-byte chunks = %q, want nil", n, err)
		}
	}
	if err := Parse([]byte(content)); err != nil {
		t.Errorf("Parse() = %q, want nil", err)
	}
}

func TestLintAFileEndingInACutCharacterIsNotUTF8(t *testing.T) {
	cutTwo := "é"[:1]
	cutThree := "あ"[:2]
	cutFour := "😀"[:3]
	for _, content := range []string{
		"contact\n# a comment " + cutThree,
		"contact success=/thanks/" + cutThree,
		"contact\n# " + cutFour,
		"contact success=/" + cutFour,
		"contact\n# caf" + cutTwo,
		"contact success=/caf" + cutTwo,
	} {
		dir := t.TempDir()
		writeForms(t, dir, []byte(content))
		for _, n := range []int{chunkBytes, 3} {
			withChunkBytes(t, n)
			if err := Lint(dir); err == nil || err.Error() != notUTF8 {
				t.Errorf("Lint(%q) with %d-byte chunks = %v, want %q", content, n, err, notUTF8)
			}
		}
		if err := Parse([]byte(content)); err == nil || err.Error() != notUTF8 {
			t.Errorf("Parse(%q) = %v, want %q", content, err, notUTF8)
		}
	}
}

// The Japanese entries are formatted with their arguments and read whole, so a
// verb out of place or a stray character shows; a value repeated from the file
// is the same in both languages.
func TestMessagesInJapanese(t *testing.T) {
	i18n.Load("ja")
	t.Cleanup(func() { i18n.Load("en") })

	for _, tt := range []struct {
		content string
		want    string
	}{
		{"contact\n\xff", "_forms: ファイルはUTF-8である必要があります"},
		{string(comments(16_385)), "_forms: ファイルが 16 KB を超えています"},
		{"#\n#\ncontact success=/" + strings.Repeat("a", 2_100), "_forms 3行目: 行が2,048バイトを超えています"},
		{"contact\u3000to=a@b.co", "_forms 1行目: フィールドの区切りに全角スペースまたはノーブレークスペースが使われています。半角スペースを使用してください"},
		{"# a\nCon\u202etact", "_forms 2行目: Con\\xE2\\x80\\xAEtact はフォーム名ではありません。a-z、0-9、- を使い、1〜32文字にしてください"},
		{"contact\nnews\ncontact", "_forms 3行目: フォーム名 contact が重複しています"},
		{"contact # note", "_forms 1行目: コメントは独立した行に書いてください"},
		{"contact colour=blue", "_forms 1行目: 不明なオプション colour=blue です。指定できるオプションは to= と success= です"},
		{"contact to=a@b.co to=c@d.co", "_forms 1行目: to= が2回指定されています"},
		{"contact success=", "_forms 1行目: success= の値が空です"},
		{"contact to=info@toto", "_forms 1行目: to=info@toto はメールアドレスではありません"},
		{"contact success=thanks/", "_forms 1行目: success= には /thanks/ のような、このサイト内のパスを指定してください。URLや /_kamakiri/ 以下のパスは指定できません"},
	} {
		if err := Parse([]byte(tt.content)); err == nil || err.Error() != tt.want {
			t.Errorf("Parse(%q) = %v, want %q", tt.content, err, tt.want)
		}
	}

	dir := t.TempDir()
	writeForms(t, dir, []byte("contact\n"))
	previous := readFile
	readFile = func(string) ([]byte, error) { return nil, errors.New("gone") }
	t.Cleanup(func() { readFile = previous })
	if err := Lint(dir); err == nil || err.Error() != "_forms: ファイルを読み込めませんでした" {
		t.Errorf("Lint() = %v, want the Japanese could-not-be-read message", err)
	}
}
