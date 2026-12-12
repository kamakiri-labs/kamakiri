//go:build unix

package formsfile

import (
	"net"
	"path/filepath"
	"testing"
)

// A _forms that is neither a file nor a directory is not configuration, so it
// is left to the scan that refuses special files rather than judged here.
func TestLintASocketNamedFormsIsAccepted(t *testing.T) {
	dir := t.TempDir()
	l, err := net.Listen("unix", filepath.Join(dir, "_forms"))
	if err != nil {
		t.Skipf("cannot create a Unix socket here: %v", err)
	}
	defer l.Close()

	if err := Lint(dir); err != nil {
		t.Errorf("Lint() = %q, want nil", err)
	}
}
