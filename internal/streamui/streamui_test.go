package streamui

import (
	"bytes"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/kamakiri-labs/kamakiri/internal/i18n"
)

// The catalog is pinned to English so the assertions below hold whatever
// locale the suite runs under: the humanized durations render from the
// message catalog. Load rather than Setup: nothing here reports which
// language is in force, only renders in it.
func TestMain(m *testing.M) {
	i18n.Load("en")
	os.Exit(m.Run())
}

// The rewind escape a Renderer emits to erase N transient lines on a TTY.
func rewind(n int) string {
	return "\033[" + itoa(n) + "A\033[J"
}

func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	var b [20]byte
	i := len(b)
	for n > 0 {
		i--
		b[i] = byte('0' + n%10)
		n /= 10
	}
	return string(b[i:])
}

// The rewind escape must appear exactly where a TTY would rewind, and nowhere
// at all off a TTY.
func TestRenderer(t *testing.T) {
	for _, tc := range []struct {
		name string
		tty  bool
		want string
	}{
		{
			name: "tty rewinds the transient block",
			tty:  true,
			want: "  a\n  b\n" + rewind(2) + "  c\n" + rewind(1) + "done\n" + "note: 1\n",
		},
		{
			name: "non-tty keeps every line, no rewind",
			tty:  false,
			want: "  a\n  b\n  c\ndone\nnote: 1\n",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var buf bytes.Buffer
			r := New(&buf, tc.tty)
			r.Transient("  a", "  b")
			r.Transient("  c")
			r.Commit("done")
			r.Commit("note: 1")
			if got := buf.String(); got != tc.want {
				t.Fatalf("output mismatch\n got: %q\nwant: %q", got, tc.want)
			}
		})
	}
}

// A first Transient must not rewind into whatever preceded it: Clear is a no-op
// at zero transient lines.
func TestRendererFirstTransientDoesNotRewind(t *testing.T) {
	var buf bytes.Buffer
	r := New(&buf, true)
	r.Transient("  first")
	if got := buf.String(); got != "  first\n" {
		t.Fatalf("first transient should not rewind: %q", got)
	}
}

// A line's rows follow the terminal's own wrap: a rune moves whole to the next
// row when it does not fit in the columns left, a line that ends exactly at the
// last column takes no extra row, and an unknown width counts one row.
func TestRows(t *testing.T) {
	for _, tc := range []struct {
		name  string
		line  string
		width int
		want  int
	}{
		{name: "empty line", line: "", width: 80, want: 1},
		{name: "short ascii line", line: "waiting for the cache", width: 80, want: 1},
		{name: "exactly the width", line: strings.Repeat("a", 80), width: 80, want: 1},
		{name: "one column past the width", line: strings.Repeat("a", 81), width: 80, want: 2},
		{name: "two and a half widths", line: strings.Repeat("a", 200), width: 80, want: 3},
		{name: "wide runes fill the width exactly", line: "確認待ちです", width: 12, want: 1},
		{name: "wide runes one past the width", line: "確認待ちです。", width: 12, want: 2},
		{name: "wide rune straddling the last column moves whole", line: "abcd日e", width: 5, want: 2},
		{name: "two wide runes on three columns", line: "日本", width: 3, want: 2},
		{name: "every wide rune wraps on three columns", line: "日本語", width: 3, want: 3},
		{name: "combining mark at the wrap point takes no column", line: "abcé", width: 4, want: 1},
		{name: "rune after a combining mark at the wrap point wraps", line: "abcéf", width: 4, want: 2},
		{name: "rune wider than the terminal on an empty row", line: "日", width: 1, want: 1},
		{name: "combining mark after a rune wider than the terminal stays on its row", line: "日́", width: 1, want: 1},
		{name: "width zero is unknown", line: strings.Repeat("a", 200), width: 0, want: 1},
		{name: "negative width is unknown", line: strings.Repeat("a", 200), width: -1, want: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := Rows(tc.line, tc.width); got != tc.want {
				t.Fatalf("Rows(%q, %d) = %d, want %d", tc.line, tc.width, got, tc.want)
			}
		})
	}
}

// fixedWidth answers w as the terminal's columns, standing in for the read of
// the writer's window.
func fixedWidth(w int) func() int {
	return func() int { return w }
}

// A rewind climbs the terminal rows the transient block occupies, not its
// lines, so a wrapped line leaves none of its tail behind.
func TestRendererRewindsByRows(t *testing.T) {
	short := strings.Repeat("s", 10)
	long := strings.Repeat("l", 150)
	for _, tc := range []struct {
		name  string
		width int
		lines []string
		want  string
	}{
		{
			name:  "a wrapped line rewinds both its rows",
			width: 80,
			lines: []string{long},
			want:  long + "\n" + rewind(2) + "next\n",
		},
		{
			name:  "a block sums the rows of its lines",
			width: 80,
			lines: []string{short, long},
			want:  short + "\n" + long + "\n" + rewind(3) + "next\n",
		},
		{
			name:  "an unknown width counts one row per line",
			width: 0,
			lines: []string{short, long},
			want:  short + "\n" + long + "\n" + rewind(2) + "next\n",
		},
		{
			name:  "a width of one gives each wide rune its own row",
			width: 1,
			lines: []string{"日本語"},
			want:  "日本語\n" + rewind(3) + "next\n",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var buf bytes.Buffer
			r := New(&buf, true)
			r.width = fixedWidth(tc.width)
			r.Transient(tc.lines...)
			r.Transient("next")
			if got := buf.String(); got != tc.want {
				t.Fatalf("output mismatch\n got: %q\nwant: %q", got, tc.want)
			}
		})
	}
}

// When the window changes between the draw and the rewind, each line rewinds
// by the smaller of its two counts: stopping short leaves residue, while going
// too far would erase a permanent line above the block.
func TestRendererRewindTakesTheSmallerCountAcrossAResize(t *testing.T) {
	long := strings.Repeat("l", 150)
	for _, tc := range []struct {
		name         string
		drawn, after int
	}{
		{name: "drawn narrow, rewound wide", drawn: 80, after: 200},
		{name: "drawn wide, rewound narrow", drawn: 200, after: 80},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var buf bytes.Buffer
			r := New(&buf, true)
			width := tc.drawn
			r.width = func() int { return width }
			r.Transient(long)
			width = tc.after
			r.Clear()
			if got, want := buf.String(), long+"\n"+rewind(1); got != want {
				t.Fatalf("output mismatch\n got: %q\nwant: %q", got, want)
			}
		})
	}
}

// Off a terminal every line is kept, so no width makes the renderer rewind.
func TestRendererOffATerminalNeverRewindsWhateverTheWidth(t *testing.T) {
	long := strings.Repeat("l", 150)
	for _, width := range []int{0, 1, 80, 200} {
		t.Run(itoa(width), func(t *testing.T) {
			var buf bytes.Buffer
			r := New(&buf, false)
			r.width = fixedWidth(width)
			r.Transient(long, "日本語")
			r.Transient("next")
			r.Commit("done")
			r.Clear()
			if got, want := buf.String(), long+"\n日本語\nnext\ndone\n"; got != want {
				t.Fatalf("output mismatch\n got: %q\nwant: %q", got, want)
			}
		})
	}
}

// A milestone replaces a wrapped frame as fully as a frame does, and is never
// rewound itself.
func TestRendererCommitAfterAWrappedBlockRewindsByRows(t *testing.T) {
	long := strings.Repeat("l", 150)
	var buf bytes.Buffer
	r := New(&buf, true)
	r.width = fixedWidth(80)
	r.Transient(long)
	r.Commit("done")
	r.Clear()
	if got, want := buf.String(), long+"\n"+rewind(2)+"done\n"; got != want {
		t.Fatalf("output mismatch\n got: %q\nwant: %q", got, want)
	}
}

// The block keeps its own copy of the lines: a caller reusing the slice it
// passed must not change what the next rewind counts.
func TestRendererTransientKeepsItsOwnCopyOfTheLines(t *testing.T) {
	var buf bytes.Buffer
	r := New(&buf, true)
	r.width = fixedWidth(80)
	lines := []string{strings.Repeat("l", 150)}
	r.Transient(lines...)
	lines[0] = "x"
	r.Clear()
	if got, want := buf.String(), strings.Repeat("l", 150)+"\n"+rewind(2); got != want {
		t.Fatalf("output mismatch\n got: %q\nwant: %q", got, want)
	}
}

// The row is redrawn from column zero with the old text erased, and no newline
// of its own: a caller opened that row and will terminate it. Without the erase
// a shorter text would leave the tail of the longer one it replaced standing.
func TestRewriteRow(t *testing.T) {
	for _, tc := range []struct {
		name string
		text string
		want string
	}{
		{
			name: "text replaces the row",
			text: "Creating site... (1m)",
			want: "\r\033[KCreating site... (1m)",
		},
		{
			name: "empty text clears the row",
			text: "",
			want: "\r\033[K",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var buf bytes.Buffer
			RewriteRow(&buf, tc.text)
			if got := buf.String(); got != tc.want {
				t.Fatalf("output mismatch\n got: %q\nwant: %q", got, tc.want)
			}
		})
	}
}

func TestHumanizeElapsed(t *testing.T) {
	for _, tc := range []struct {
		d    time.Duration
		want string
	}{
		{0, "under a minute"},
		{59 * time.Second, "under a minute"},
		{time.Minute, "1m"},
		{5 * time.Minute, "5m"},
		{59 * time.Minute, "59m"},
		{time.Hour, "1h 00m"},
		{90 * time.Minute, "1h 30m"},
		{2*time.Hour + 5*time.Minute, "2h 05m"},
	} {
		if got := HumanizeElapsed(tc.d); got != tc.want {
			t.Errorf("HumanizeElapsed(%s) = %q, want %q", tc.d, got, tc.want)
		}
	}
}

func TestHumanizeSpan(t *testing.T) {
	for _, tc := range []struct {
		d    time.Duration
		want string
	}{
		// Sub-minute spans keep their real seconds.
		{5 * time.Second, "5s"},
		{29 * time.Second, "29s"},
		{42 * time.Second, "42s"},
		{time.Minute, "1m"},
		{78 * time.Second, "1m"},
		{59 * time.Minute, "59m"},
		{time.Hour, "1h0m"},
		{90 * time.Minute, "1h30m"},
	} {
		if got := HumanizeSpan(tc.d); got != tc.want {
			t.Errorf("HumanizeSpan(%s) = %q, want %q", tc.d, got, tc.want)
		}
	}
}
