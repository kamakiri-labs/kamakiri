// Package streamui holds the terminal-rendering primitives every streaming wait
// shares. Such a wait prints two kinds of line: transient status lines, redrawn
// in place on a TTY, and permanent milestone lines that scrollback keeps.
package streamui

import (
	"fmt"
	"io"
	"os"
	"time"

	"golang.org/x/term"

	"github.com/kamakiri-labs/kamakiri/internal/i18n"
)

// Renderer streams a wait's output to out, keeping a single in-place transient
// block distinct from the permanent lines above it. On a terminal it keeps each
// line of the block with the rows it occupied when drawn, so that a rewind climbs
// back over all of them, wrapped tails included. Every write goes through the
// methods below, all of which clear first: a write that skipped the clear would
// put lines under the block that its rewind does not count, and corrupt the next
// rewind.
type Renderer struct {
	out   io.Writer
	tty   bool
	block []blockLine
	// width answers the columns of the terminal out draws on, or 0 when they are
	// unknown. It is a field so that tests can stand in for a window.
	width func() int
}

// blockLine is one line of the transient block and the rows it occupied at the
// width read when it was drawn.
type blockLine struct {
	text string
	rows int
}

// New returns a Renderer writing to out. tty gates the ANSI cursor rewind;
// IsTerminalWriter answers it for a real writer. When out is an *os.File the
// renderer reads the columns of its terminal window each time it draws a
// transient block and each time it rewinds one. Any other writer, a descriptor
// that is not a terminal, and a window whose size was never set all give an
// unknown width.
func New(out io.Writer, tty bool) *Renderer {
	return &Renderer{out: out, tty: tty, width: windowColumns(out)}
}

// windowColumns returns a reader of the columns of out's terminal window, which
// answers 0 whenever they cannot be known.
func windowColumns(out io.Writer) func() int {
	file, ok := out.(*os.File)
	if !ok {
		return func() int { return 0 }
	}
	return func() int {
		columns, _, err := term.GetSize(int(file.Fd()))
		if err != nil || columns <= 0 {
			return 0
		}
		return columns
	}
}

// Clear rewinds the current transient block so the next write starts over it,
// and erases from there down. It does nothing off a terminal, where every line
// written is a line kept.
//
// The rewind climbs terminal rows, not lines: a line wider than the window wraps
// onto as many rows as Rows counts for it. The width is read twice, when the
// block is drawn and again here, and each line counts the smaller of its rows at
// the two widths. Without a resize the two agree and the rewind is exact. After
// one, the terminal has either reflowed the line or kept it as drawn, so one of
// the two counts matches the screen and the smaller can only stop short. Short
// is the safe side: it leaves some of the old block standing, while climbing too
// far would erase a permanent line above the block. An unknown width counts one
// row per line.
//
// Three cases remain that no width read from the window can correct. A terminal
// that draws East Asian Ambiguous characters, such as the ellipsis, two columns
// wide wraps earlier than counted, which leaves residue. A Windows console whose
// buffer is wider than its window wraps at the buffer's width, later than the
// window's width read here, and a terminal with automatic wrap turned off keeps
// a long line on one row; both make the count too high, so the rewind climbs
// into the lines above the block.
func (r *Renderer) Clear() {
	if r.tty && len(r.block) > 0 {
		width := r.width()
		rows := 0
		for _, l := range r.block {
			rows += min(l.rows, Rows(l.text, width))
		}
		fmt.Fprintf(r.out, "\033[%dA\033[J", rows)
	}
	r.block = nil
}

// Commit clears the transient block and writes lines permanently: scrollback
// keeps them and no later rewind touches them.
func (r *Renderer) Commit(lines ...string) {
	r.Clear()
	for _, l := range lines {
		fmt.Fprintln(r.out, l)
	}
}

// Transient clears the previous transient block and draws lines as the new one,
// for the next write to rewind. On a terminal it keeps its own copy of the lines,
// each with its rows at the width read now, so a caller may reuse the slice it
// passed. Off a terminal nothing is rewound, so a caller redrawing on every poll
// has to throttle itself or flood the output.
func (r *Renderer) Transient(lines ...string) {
	r.Clear()
	if r.tty {
		width := r.width()
		r.block = make([]blockLine, len(lines))
		for i, l := range lines {
			r.block[i] = blockLine{text: l, rows: Rows(l, width)}
		}
	}
	for _, l := range lines {
		fmt.Fprintln(r.out, l)
	}
}

// Rows returns the number of rows line occupies on a terminal width columns
// wide, which is how far a rewind has to climb to reach its start. It follows
// the terminal's own wrap rather than dividing the line's columns by the width:
// a rune that does not fit in the columns left on a row moves whole to the next
// one, so a wide rune never straddles the last column. A line that ends exactly
// at the last column is one row, since the newline after it moves the cursor
// down once, as it does after a shorter line. An empty line is one row, and a
// rune wider than the whole terminal stays on the row where it starts rather
// than pushing an empty row ahead of it. A width of zero or less means the width
// is unknown, and the answer is one row.
//
// Rune widths are those of i18n.RuneWidth. line is one line of printable text:
// a control character in it, such as a newline or the escape that opens a
// cursor sequence, is measured as one column, which a terminal does not do.
func Rows(line string, width int) int {
	if width <= 0 {
		return 1
	}
	rows, column := 1, 0
	for _, r := range line {
		w := i18n.RuneWidth(r)
		if w == 0 {
			continue
		}
		if column > 0 && column+w > width {
			rows++
			column = 0
		}
		column += w
	}
	return rows
}

// RewriteRow redraws the current terminal row in place: it returns the cursor
// to column zero, erases to the end of the line and writes text, leaving the
// row open with no newline of its own. An empty text clears the row and writes
// nothing else.
//
// It sits beside Renderer rather than on it because the two models cannot share
// one screen. A Renderer owns a block of whole lines and rewinds it by counting
// the rows of the lines it wrote itself, while this rewrites a single
// unterminated row that somebody else opened and will terminate; routing it
// through a Renderer would leave that count claiming a line nobody wrote and
// corrupt the next rewind.
//
// The escapes go out unconditionally, so a caller that is not on a terminal
// must not call it.
func RewriteRow(out io.Writer, text string) {
	fmt.Fprint(out, "\r\033[K"+text)
}

// IsTerminalWriter reports whether out is a real terminal, the condition for
// cursor control and glyph rendering.
func IsTerminalWriter(out io.Writer) bool {
	if file, ok := out.(*os.File); ok {
		return term.IsTerminal(int(file.Fd()))
	}
	return false
}

// HumanizeElapsed renders elapsed time for a progress tick. Under a minute it
// says so rather than inventing a precise small number, then it counts whole
// minutes. Milestones use HumanizeSpan instead; the two are not interchangeable.
func HumanizeElapsed(d time.Duration) string {
	switch {
	case d < time.Minute:
		return i18n.T("streamui.elapsed_under_a_minute")
	case d < time.Hour:
		return i18n.Tf("streamui.elapsed_minutes", int(d.Minutes()))
	default:
		return i18n.Tf("streamui.elapsed_hours", int(d.Hours()), int(d.Minutes())%60)
	}
}

// HumanizeSpan renders a completed phase span for a `✓ … (~Ns)` milestone. It
// shows real sub-minute seconds and floors nothing, so a caller that must not
// report a small duration has to gate the annotation itself.
func HumanizeSpan(d time.Duration) string {
	switch {
	case d < time.Minute:
		return i18n.Tf("streamui.span_seconds", int(d.Seconds()))
	case d < time.Hour:
		return i18n.Tf("streamui.span_minutes", int(d.Minutes()))
	default:
		return i18n.Tf("streamui.span_hours", int(d.Hours()), int(d.Minutes())%60)
	}
}
