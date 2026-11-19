// Package logtest owns the one synchronized standard-logger capture shared
// by every test package. The standard logger is global: fixture goroutines
// (server connection handlers, dispatchers, store writers) write through it
// concurrently with the test goroutine's reads, so a raw bytes.Buffer or
// strings.Builder sink races those readers under -race. Capture installs a
// mutex-guarded sink and returns the restore closure, so no test keeps a
// parallel capture pattern and no restore invents a sink the process did not
// have before.
package logtest

import (
	"bytes"
	"log"
	"sync"
)

// Buffer is a mutex-guarded log sink: Write, String and Reset are safe to
// call from the fixture goroutines and the test goroutine at once.
type Buffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *Buffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *Buffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func (b *Buffer) Reset() {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.buf.Reset()
}

// Capture points the standard logger at a fresh synchronized buffer and
// clears the timestamp flags so captured lines are readable. It returns the
// buffer and a restore closure that reinstates the exact previous writer and
// flags; the caller registers it with t.Cleanup or defer. Restoring the true
// previous state keeps nested captures safe, unlike a hardcoded os.Stderr.
func Capture() (*Buffer, func()) {
	buf := &Buffer{}
	oldOut, oldFlags := log.Writer(), log.Flags()
	log.SetOutput(buf)
	log.SetFlags(0)
	return buf, func() {
		log.SetOutput(oldOut)
		log.SetFlags(oldFlags)
	}
}
