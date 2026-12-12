//go:build linux

package streamui

import (
	"errors"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

// openPty returns both ends of a fresh pseudoterminal, whose window size is
// unset until a test sets one.
func openPty(t *testing.T) (master, slave *os.File) {
	t.Helper()
	master, err := os.OpenFile("/dev/ptmx", os.O_RDWR|unix.O_NOCTTY, 0)
	if err != nil {
		t.Skipf("no pseudoterminal available: %v", err)
	}
	t.Cleanup(func() { master.Close() })

	if err := unix.IoctlSetPointerInt(int(master.Fd()), unix.TIOCSPTLCK, 0); err != nil {
		t.Skipf("unlocking the slave: %v", err)
	}
	n, err := unix.IoctlGetInt(int(master.Fd()), unix.TIOCGPTN)
	if err != nil {
		t.Skipf("reading the slave number: %v", err)
	}
	slave, err = os.OpenFile("/dev/pts/"+strconv.Itoa(n), os.O_RDWR|unix.O_NOCTTY, 0)
	if err != nil {
		t.Skipf("opening the slave: %v", err)
	}
	t.Cleanup(func() { slave.Close() })
	return master, slave
}

// readUntil reads from the master until what it has read contains marker or
// two seconds pass, and returns everything read. It polls before each read
// because Go switches a descriptor to blocking mode once its Fd is taken, so a
// bare read with nothing pending would never return.
func readUntil(t *testing.T, master *os.File, marker string) string {
	t.Helper()
	var got strings.Builder
	buf := make([]byte, 4096)
	deadline := time.Now().Add(2 * time.Second)
	for !strings.Contains(got.String(), marker) {
		left := time.Until(deadline)
		if left <= 0 {
			break
		}
		fds := []unix.PollFd{{Fd: int32(master.Fd()), Events: unix.POLLIN}}
		n, err := unix.Poll(fds, int(left.Milliseconds())+1)
		if errors.Is(err, unix.EINTR) {
			continue
		}
		if err != nil {
			t.Fatalf("polling the master: %v", err)
		}
		if n == 0 {
			break
		}
		read, err := master.Read(buf)
		if err != nil {
			t.Fatalf("reading the master: %v", err)
		}
		got.Write(buf[:read])
	}
	return got.String()
}

// The width comes from the terminal's window, and it is the columns of that
// window, not its rows: 80 and 24 differ, so an exchange of the two fails here.
// A rewind drawn and cleared at that width climbs both rows of a wrapped line.
func TestNewReadsTheColumnsOfATerminalsWindow(t *testing.T) {
	master, slave := openPty(t)
	if err := unix.IoctlSetWinsize(int(master.Fd()), unix.TIOCSWINSZ, &unix.Winsize{Row: 24, Col: 80}); err != nil {
		t.Skipf("setting the window size: %v", err)
	}

	r := New(slave, true)
	if got := r.width(); got != 80 {
		t.Fatalf("width() = %d, want 80", got)
	}

	r.Transient(strings.Repeat("l", 150))
	r.Clear()
	got := readUntil(t, master, "\033[J")
	if want := rewind(2); !strings.HasSuffix(got, want) {
		t.Fatalf("the master did not end with a rewind of two rows\n got: %q\nwant suffix: %q", got, want)
	}
}

// A terminal whose window was never set reports zero columns, which the
// renderer takes as an unknown width.
func TestNewReadsAnUnsetWindowAsUnknown(t *testing.T) {
	_, slave := openPty(t)

	r := New(slave, true)
	if got := r.width(); got != 0 {
		t.Fatalf("width() = %d, want 0", got)
	}
}
