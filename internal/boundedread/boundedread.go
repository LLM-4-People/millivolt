// Package boundedread owns the one bounded read contract shared by the config
// document reader and the plugin read owners: regular-file reads under a byte
// cap and directory listings under a matching-entry cap. The leaf imports no
// config or plugins code: plugins already imports config for the rule-pack
// adapter, so a shared read owner must sit below both.
package boundedread

import (
	"errors"
	"io"
	"os"
	"slices"
	"strings"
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

// listDirBatch bounds one readdir call's entry slice: the listing retains at
// most the matching cap plus one batch regardless of directory size. It is an
// internal guardrail, not an operator tunable.
const listDirBatch = 256

// errNotDirectory mirrors the kernel's ENOTDIR text for the pre-open refusal.
// The *os.PathError shape matches what ReadDir returns for a regular file, so
// callers wrap and format it like any other listing error.
var errNotDirectory = errors.New("not a directory")

func notDirectoryError(dir string) error {
	return &os.PathError{Op: "readdir", Path: dir, Err: errNotDirectory}
}

// ListDir enumerates one directory in bounded batches and returns the entries
// accept keeps, sorted by name. limit caps the MATCHING entries, not the total
// directory size: unrelated entries stream through the filter without being
// retained, so a directory holding many unrelated files plus a few matching
// ones lists cleanly. The (limit+1)th match refuses through tooMany before the
// rest of the directory is read, so an over-cap directory is never fully
// enumerated and retained memory stays at the match cap plus one batch.
//
// The pre-open stat rejects a non-directory before os.Open, which would block
// indefinitely on a FIFO with no writer; the post-open stat repeats the check
// for the stat-to-open race. tooMany formats the caller's refusal wording and
// its error is returned unwrapped, so each consumer keeps its own error
// contract; stat, open and read errors are returned raw, preserving the
// *os.PathError chain callers match with os.IsNotExist. The residual race
// stays: a FIFO planted between the pre-open stat and os.Open can still block
// the open itself, which no post-open check can reach.
//
// Trust context: like Read, this owner uses Stat on the operator-configured
// directory path, where a deployment symlink is legitimate. The returned
// entries are unvalidated directory facts: each consumer applies its own
// regular-file predicate before reading or staging an entry.
func ListDir(dir string, limit int, accept func(os.DirEntry) bool, tooMany func() error) ([]os.DirEntry, error) {
	info, err := os.Stat(dir)
	if err != nil {
		return nil, err
	}
	if !info.IsDir() {
		return nil, notDirectoryError(dir)
	}
	f, err := os.Open(dir)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	info, err = f.Stat()
	if err != nil {
		return nil, err
	}
	if !info.IsDir() {
		return nil, notDirectoryError(dir)
	}
	var out []os.DirEntry
	for {
		batch, readErr := f.ReadDir(listDirBatch)
		for _, entry := range batch {
			if !accept(entry) {
				continue
			}
			if len(out) >= limit {
				return nil, tooMany()
			}
			out = append(out, entry)
		}
		if readErr == io.EOF {
			break
		}
		if readErr != nil {
			return nil, readErr
		}
	}
	slices.SortFunc(out, func(a, b os.DirEntry) int { return strings.Compare(a.Name(), b.Name()) })
	return out, nil
}
