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

// BlockingBuffer is a synchronized log sink whose Write blocks until Release
// is called, so a test can prove a code path never logs synchronously on the
// caller (for example a nonblocking enqueue whose drop arm must not wait on the
// log sink). After release it retains lines like Buffer. The caller must
// Release before any shutdown or restore that itself logs, so no write waits
// forever; Release is idempotent.
type BlockingBuffer struct {
	mu      sync.Mutex
	buf     bytes.Buffer
	release chan struct{}
	once    sync.Once
}

func (b *BlockingBuffer) Write(p []byte) (int, error) {
	<-b.release
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

// Release unblocks every current and future Write. Safe to call more than once.
func (b *BlockingBuffer) Release() { b.once.Do(func() { close(b.release) }) }

func (b *BlockingBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// CaptureBlocking points the standard logger at a fresh blocking sink and
// clears the timestamp flags, returning the sink and the same restore closure
// Capture uses. It is the one owner for a blocking test sink, so no test
// installs a raw log.SetOutput. Register Release ahead of any logging shutdown
// in cleanup order (LIFO) so a failure path never waits on a blocked write.
func CaptureBlocking() (*BlockingBuffer, func()) {
	buf := &BlockingBuffer{release: make(chan struct{})}
	oldOut, oldFlags := log.Writer(), log.Flags()
	log.SetOutput(buf)
	log.SetFlags(0)
	return buf, func() {
		log.SetOutput(oldOut)
		log.SetFlags(oldFlags)
	}
}
