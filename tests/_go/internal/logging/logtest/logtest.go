package logtest

import (
	"fmt"
	"log"
	"runtime"
	"strings"
	"sync"
	"testing"
)

// TestCaptureConcurrentFixtureWrites is the GAP7 race regression: fixture
// goroutines write through the global logger while the test goroutine reads
// the sink, the exact shape a raw bytes.Buffer capture races under -race
// (reproduced red in the logging, storage and cmd/proxy raw patterns before
// this owner landed). The first-write handshake guarantees every writer is
// active before the reads start; the writes after it are unordered with the
// reads, so only a synchronized sink survives the detector. The work is
// bounded: every writer emits a fixed line count and the reader stops when
// they finish.
func TestCaptureConcurrentFixtureWrites(t *testing.T) {
	logs, restore := Capture()
	t.Cleanup(restore)
	const writers = 4
	const linesPerWriter = 200
	var wg sync.WaitGroup
	start := make(chan struct{})
	firstWrite := make(chan struct{}, writers)
	done := make(chan struct{})
	for w := range writers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			log.Printf("fixture writer %d line 0", w)
			firstWrite <- struct{}{}
			for i := 1; i < linesPerWriter; i++ {
				log.Printf("fixture writer %d line %d", w, i)
			}
		}()
	}
	go func() {
		wg.Wait()
		close(done)
	}()
	close(start)
	for range writers {
		<-firstWrite
	}
	for {
		_ = logs.String()
		runtime.Gosched()
		select {
		case <-done:
		default:
			continue
		}
		break
	}
	got := logs.String()
	for w := range writers {
		for i := range linesPerWriter {
			line := fmt.Sprintf("fixture writer %d line %d", w, i)
			if n := strings.Count(got, line+"\n"); n != 1 {
				t.Fatalf("line %q landed %d times, want exactly 1", line, n)
			}
		}
	}
}

// TestCaptureConcurrentFixtureReset pins the other read face: a test that
// clears the sink between assertions while fixture goroutines keep writing.
// Reset, Write and String share the one mutex, and after the writers finish
// the sink still behaves like a plain buffer.
func TestCaptureConcurrentFixtureReset(t *testing.T) {
	logs, restore := Capture()
	t.Cleanup(restore)
	const writers = 3
	const linesPerWriter = 100
	var wg sync.WaitGroup
	start := make(chan struct{})
	firstWrite := make(chan struct{}, writers)
	done := make(chan struct{})
	for w := range writers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			log.Printf("fixture writer %d line 0", w)
			firstWrite <- struct{}{}
			for i := 1; i < linesPerWriter; i++ {
				log.Printf("fixture writer %d line %d", w, i)
			}
		}()
	}
	go func() {
		wg.Wait()
		close(done)
	}()
	close(start)
	for range writers {
		<-firstWrite
	}
	for {
		logs.Reset()
		_ = logs.String()
		runtime.Gosched()
		select {
		case <-done:
		default:
			continue
		}
		break
	}
	logs.Reset()
	log.Printf("final line")
	if got := logs.String(); got != "final line\n" {
		t.Fatalf("sink after reset = %q, want the single final line", got)
	}
}

// TestCaptureRestoresThePreviousSinkAndFlags pins the restore contract: the
// closure reinstates the exact previous writer and flags, so nested captures
// unwind correctly and a capture never invents a sink the process did not
// have before (the raw sites restored a hardcoded os.Stderr).
func TestCaptureRestoresThePreviousSinkAndFlags(t *testing.T) {
	outer, restoreOuter := Capture()
	t.Cleanup(restoreOuter)
	log.SetFlags(log.Lshortfile)
	inner, restoreInner := Capture()
	if log.Flags() != 0 {
		t.Fatalf("capture left flags %d, want 0", log.Flags())
	}
	log.Printf("inner line")
	if got := inner.String(); got != "inner line\n" {
		t.Fatalf("inner capture = %q, want the unprefixed line", got)
	}
	restoreInner()
	if log.Writer() != outer {
		t.Fatal("inner restore did not reinstate the outer capture sink")
	}
	if log.Flags() != log.Lshortfile {
		t.Fatalf("inner restore left flags %d, want the previous Lshortfile", log.Flags())
	}
	log.Printf("outer line")
	if got := outer.String(); !strings.Contains(got, "outer line") {
		t.Fatalf("outer capture = %q, want the line after the inner restore", got)
	}
}
