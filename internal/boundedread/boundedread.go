// Package boundedread owns the one bounded regular-file read contract shared
// by the config document reader and the plugin read owners. The leaf imports
// no config or plugins code: plugins already imports config for the rule-pack
// adapter, so a shared read owner must sit below both.
package boundedread

import (
	"io"
	"os"
)

// Read reads one regular file under limit bytes. The pre-open stat rejects a
// FIFO, device or directory before os.Open, which would block indefinitely
// on a FIFO with no writer; the post-open stat repeats the regular-file and
// size checks for the stat-to-open race, and the LimitReader keeps the cap
// even if the file grows after the check. The residual race stays: a FIFO
// planted between the pre-open stat and os.Open can still block the open
// itself, which no post-open check can reach.
//
// notRegular and tooLarge format the caller's refusal wording, so each public
// reader keeps its own error contract; tooLarge receives the observed size.
// Stat, open and read errors are returned raw, preserving the *os.PathError
// chain callers match with os.IsNotExist.
//
// Trust context: this owner uses Stat, which follows symlinks, because its
// callers read operator-configured paths where a deployment symlink is
// legitimate. Untrusted directory entries are validated with Lstat through
// the caller's own regular-file predicate before anything reads them.
func Read(path string, limit int, notRegular func() error, tooLarge func(size int64) error) ([]byte, error) {
	pre, err := os.Stat(path)
	if err != nil {
		return nil, err
	}
	if !pre.Mode().IsRegular() {
		return nil, notRegular()
	}
	if pre.Size() > int64(limit) {
		return nil, tooLarge(pre.Size())
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, notRegular()
	}
	if info.Size() > int64(limit) {
		return nil, tooLarge(info.Size())
	}
	b, err := io.ReadAll(io.LimitReader(f, int64(limit)+1))
	if err != nil {
		return nil, err
	}
	if len(b) > limit {
		return nil, tooLarge(int64(len(b)))
	}
	return b, nil
}
