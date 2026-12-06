//go:build linux || darwin || dragonfly || freebsd || netbsd || openbsd || illumos

package plugins

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"syscall"
)

var errPluginDirClaimed = errors.New("another enabled process already owns the directory")

// claimedDirs is the process-lifetime single-writer registry. mutationMu is
// already the in-process mutation fence, so the claim registry needs no second
// lock. Keys are absolute paths without symlink resolution: parent aliases can
// therefore self-conflict in one process, an accepted conservative residual.
var claimedDirs = map[string]*os.File{}

// ClaimDir takes the process-lifetime exclusive claim for one plugin_dir.
// Repeated claims for the same absolute path are idempotent; a fresh open file
// description in another process conflicts. The directory fd is close-on-exec
// and is never placed in ExtraFiles, so a handoff child must claim at its boot.
func ClaimDir(dir string) error {
	if dir == "" {
		return nil
	}
	abs, err := filepath.Abs(dir)
	if err != nil {
		return fmt.Errorf("plugin_dir single-writer claim: %w", err)
	}
	mutationMu.Lock()
	defer mutationMu.Unlock()
	if _, ok := claimedDirs[abs]; ok {
		return nil
	}
	file, err := os.OpenFile(abs, os.O_RDONLY|syscall.O_CLOEXEC, 0)
	if err != nil {
		return fmt.Errorf("plugin_dir single-writer claim for %q: %w", abs, err)
	}
	// The kernel would lock a regular file and report success; only a
	// directory is a claimable plugin_dir (R7-C8).
	if fi, err := file.Stat(); err != nil || !fi.IsDir() {
		_ = file.Close()
		return fmt.Errorf("plugin_dir single-writer claim for %q: %w", abs, syscall.ENOTDIR)
	}
	if err := syscall.Flock(int(file.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		_ = file.Close()
		if errors.Is(err, syscall.EWOULDBLOCK) || errors.Is(err, syscall.EAGAIN) {
			return fmt.Errorf("plugin_dir single-writer claim for %q: %w", abs, errPluginDirClaimed)
		}
		return fmt.Errorf("plugin_dir single-writer claim for %q: %w", abs, err)
	}
	claimedDirs[abs] = file
	return nil
}

// ReleaseDir releases this process's claim before a handoff spawn. A missing
// claim is a no-op so pre-commit aborts can use the same re-acquire path. The
// registry entry is removed even if unlock or close reports an error; resume
// then re-claims through ClaimDir or fails loudly.
func ReleaseDir(dir string) error {
	if dir == "" {
		return nil
	}
	abs, err := filepath.Abs(dir)
	if err != nil {
		return fmt.Errorf("plugin_dir single-writer release: %w", err)
	}
	mutationMu.Lock()
	defer mutationMu.Unlock()
	file, ok := claimedDirs[abs]
	if !ok {
		return nil
	}
	delete(claimedDirs, abs)
	unlockErr := syscall.Flock(int(file.Fd()), syscall.LOCK_UN)
	closeErr := file.Close()
	return errors.Join(unlockErr, closeErr)
}
