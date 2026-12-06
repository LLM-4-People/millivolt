//go:build linux

package config

import (
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

// requireFIFORefusal runs one bounded config read against a writer-less FIFO
// and requires a not-a-regular-file refusal inside a bounded window: the
// pre-open stat must refuse before os.Open, which would block forever on a
// FIFO with no writer (R2-C2). The goroutine bounds the failure mode; a
// blocked open never returns, so the timeout is the defect signal.
func requireFIFORefusal(t *testing.T, label string, read func(string) ([]byte, error)) {
	t.Helper()
	dir := t.TempDir()
	path := filepath.Join(dir, "pack.yaml")
	if err := syscall.Mkfifo(path, 0o600); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() {
		_, err := read(path)
		done <- err
	}()
	select {
	case err := <-done:
		if err == nil || !strings.Contains(err.Error(), "not a regular file") {
			t.Fatalf("%s on a writer-less FIFO: err = %v, want a not-a-regular-file refusal", label, err)
		}
	case <-time.After(1500 * time.Millisecond):
		t.Fatalf("%s blocked >1.5s opening a writer-less FIFO; boot would hang instead of failing closed", label)
	}
	// A blocked goroutine stays in open(2); the test binary exits after the
	// run. No writer is ever opened, so no data flows.
	_ = os.Remove(path)
}

// TestReadDocumentRefusesFIFO pins the canonical config read owner's
// pre-open gate: a writer-less FIFO is refused, never opened.
func TestReadDocumentRefusesFIFO(t *testing.T) {
	requireFIFORefusal(t, "ReadDocument", ReadDocument)
}

// TestReadRulePackRefusesFIFO is the R2-C2 regression: readRulePack opened
// with no pre-open stat, so a pack swapped for a writer-less FIFO between
// the directory gate and the open hung the config merge inside open(2)
// instead of failing closed. It must refuse exactly like ReadDocument.
func TestReadRulePackRefusesFIFO(t *testing.T) {
	requireFIFORefusal(t, "readRulePack", readRulePack)
}
