package logging

import (
	"testing"

	"github.com/LLM-4-People/millivolt/internal/logging/logtest"
)

func TestPrintfPrefixesARequestID(t *testing.T) {
	buf, restore := logtest.Capture()
	t.Cleanup(restore)
	Printf("req-1", "translated %d", 7)
	if got, want := buf.String(), "request req-1: translated 7\n"; got != want {
		t.Fatalf("line = %q, want %q", got, want)
	}
}

func TestPrintfLeavesProcessLinesUnprefixed(t *testing.T) {
	buf, restore := logtest.Capture()
	t.Cleanup(restore)
	Printf("", "process line")
	if got, want := buf.String(), "process line\n"; got != want {
		t.Fatalf("line = %q, want %q", got, want)
	}
}

func TestPrintfDoesNotAliasTheCallersArguments(t *testing.T) {
	buf, restore := logtest.Capture()
	t.Cleanup(restore)
	Printf("req-2", "%s", "value")
	if got := buf.String(); got != "request req-2: value\n" {
		t.Fatalf("line = %q", got)
	}
	// A second call must not inherit the first call's id through a shared
	// backing array in append.
	buf.Reset()
	Printf("", "clean")
	if got := buf.String(); got != "clean\n" {
		t.Fatalf("second line = %q, want the unprefixed line", got)
	}
}
