// Package atomicfile owns the one atomic whole-file replacement used by the
// process writers that must never expose a partial or truncated document.
package atomicfile

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"

	"github.com/LLM-4-People/millivolt/internal/physpath"
)

// WriteFile atomically replaces the file path names with data. A symlink is
// followed to its final target through the shared physpath resolver, so the
// link keeps pointing at the file that was actually updated instead of being
// replaced by a regular file and leaving a stale target behind. Resolution is
// the same kernel-mirroring walk the placement gates use, so a policy that
// validated a physical location and this commit can never disagree about where
// the bytes land. A trailing separator normalizes to the clean spelling (the
// resolver drops the empty final component), so WriteFile("f/") writes f; this
// matches the placement gate's trailing-separator normalization and is
// accepted, not kernel-exact ENOTDIR semantics. The temporary file is created
// beside the resolved target, so the publish rename stays within one directory
// and one mount; the target's existing permission bits are preserved and a new
// target gets perm.
//
// The diagnostic names both the requested path and the resolved target when a
// symlink led elsewhere, so a write that lands in an unexpected place is
// visible from the error alone.
//
// This follow contract is for operator-configured paths (config, pid, backup,
// lock and settings-doc writes), where a deployment symlink is legitimate.
// Untrusted directory entries use WriteFileNoFollow instead.
func WriteFile(path string, data []byte, perm fs.FileMode) error {
	if path == "" {
		return errors.New("write file: empty path")
	}
	target, err := physpath.ResolveTarget(path)
	if err != nil {
		return writeError(path, "", err)
	}
	return replace(path, target, data, perm)
}

// WriteFileNoFollow atomically replaces the literal directory entry path
// names with data, never following a symlink in the final component: the
// publish rename lands on the entry itself, so a planted link is replaced by
// a regular file and its target outside the directory stays untouched. This
// is the contract for untrusted directory entries (plugin archives): a
// followed link would let a directory writer destroy an arbitrary file the
// process can write, silently, under a normal healing log (R3-C1). A regular
// target's permission bits are preserved; a symlink entry or a missing target
// gets perm, never the link target's mode.
func WriteFileNoFollow(path string, data []byte, perm fs.FileMode) error {
	if path == "" {
		return errors.New("write file: empty path")
	}
	return replace(path, path, data, perm)
}

// replace is the one temp-beside-target write-and-rename pipeline both entry
// points share. The publish rename never follows the destination's final
// symlink; the two semantics differ only in which entry the rename targets:
// WriteFile resolves the link chain first and names the physical target, so the
// temporary file is created beside that target and the rename cannot cross a
// directory or mount; WriteFileNoFollow names the literal entry. A symlink at
// the target reads as a create, so the no-follow write never adopts the link
// target's restrictions; the follow write never sees one because physpath
// already resolved it.
func replace(path, target string, data []byte, perm fs.FileMode) error {
	tmp, err := os.CreateTemp(filepath.Dir(target), "."+filepath.Base(target)+"-*")
	if err != nil {
		return writeError(path, target, err)
	}
	defer os.Remove(tmp.Name())
	defer tmp.Close()
	info, err := os.Lstat(target)
	switch {
	case err == nil && info.Mode()&os.ModeSymlink == 0:
		// Preserve the destination's restrictions: a config may hold secrets,
		// and a pid file is world-readable by convention.
		if err := tmp.Chmod(info.Mode().Perm()); err != nil {
			return writeError(path, target, err)
		}
	case err != nil && !os.IsNotExist(err):
		return writeError(path, target, err)
	default:
		if err := tmp.Chmod(perm); err != nil {
			return writeError(path, target, err)
		}
	}
	if _, err := tmp.Write(data); err != nil {
		return writeError(path, target, err)
	}
	if err := tmp.Close(); err != nil {
		return writeError(path, target, err)
	}
	if err := os.Rename(tmp.Name(), target); err != nil {
		return writeError(path, target, err)
	}
	return nil
}

// writeError labels the failing operation with the requested and resolved
// paths. The target is omitted when resolution itself failed, and when the
// resolved target is just the requested path's own lexical spelling, so the
// message never claims a symlink that did not redirect the write.
func writeError(path, target string, err error) error {
	if target == "" || target == path {
		return fmt.Errorf("write %s: %w", path, err)
	}
	if lexical, absErr := filepath.Abs(path); absErr == nil && lexical == target {
		return fmt.Errorf("write %s: %w", path, err)
	}
	return fmt.Errorf("write %s (symlink target %s): %w", path, target, err)
}
