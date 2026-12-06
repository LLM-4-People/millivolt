//go:build linux

package plugins

import (
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

// TestReadBoundedFileRefusesFIFO pins the plugin read owner's pre-open gate:
// a writer-less FIFO is refused before os.Open, which would block forever.
// The rule-pack reader shares this contract through the same bounded-read
// leaf (R2-C2).
func TestReadBoundedFileRefusesFIFO(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "module.wasm")
	if err := syscall.Mkfifo(path, 0o600); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() {
		_, err := ReadBoundedFile(path, maxModuleBytes)
		done <- err
	}()
	select {
	case err := <-done:
		if err == nil || !strings.Contains(err.Error(), "not a regular file") {
			t.Fatalf("ReadBoundedFile on a writer-less FIFO: err = %v, want a not-a-regular-file refusal", err)
		}
	case <-time.After(1500 * time.Millisecond):
		t.Fatal("ReadBoundedFile blocked >1.5s opening a writer-less FIFO; the pre-open stat is missing")
	}
	// A blocked goroutine stays in open(2); the test binary exits after the
	// run. No writer is ever opened, so no data flows.
	_ = os.Remove(path)
}
