//go:build unix

package history

import (
	"path/filepath"
	"syscall"
	"testing"
)

// TestReadFileRefusesAFIFO: opening one would wait for a writer and hang the
// start of the appliance.
func TestReadFileRefusesAFIFO(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), testFile)
	if err := syscall.Mkfifo(path, 0o600); err != nil {
		t.Skipf("mkfifo: %v", err)
	}
	if _, err := readFile(path); err == nil {
		t.Error("readFile read a FIFO, want an error")
	}
}
