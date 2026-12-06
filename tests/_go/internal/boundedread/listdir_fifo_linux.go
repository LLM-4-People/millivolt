//go:build linux

package boundedread

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

// TestListDirRefusesFIFO pins the listing owner's pre-open gate: a writer-less
// FIFO is refused before os.Open, which would block forever. The directory
// scans share this contract through the same bounded-read leaf as Read.
func TestListDirRefusesFIFO(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "fifo")
	if err := syscall.Mkfifo(path, 0o600); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() {
		_, err := ListDir(path, 4, func(os.DirEntry) bool { return true },
			func() error { return errors.New("too many") })
		done <- err
	}()
	select {
	case err := <-done:
		if err == nil || !strings.Contains(err.Error(), "not a directory") {
			t.Fatalf("ListDir on a writer-less FIFO: err = %v, want a not-a-directory refusal", err)
		}
	case <-time.After(1500 * time.Millisecond):
		t.Fatal("ListDir blocked >1.5s opening a writer-less FIFO; the pre-open stat is missing")
	}
	// A blocked goroutine stays in open(2); the test binary exits after the
	// run. No writer is ever opened, so no data flows.
	_ = os.Remove(path)
}
