// Package physpath owns the one kernel-mirroring pathname resolver shared by
// the plugin placement gate and the atomic writers. A path is walked component
// by component the way the kernel resolves it, never lexically cleaned first,
// so the location a policy validates and the location a writer commits to are
// the same fact by construction.
package physpath

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"
)

// MaxSymlinkHops is the one symlink budget every resolution shares. It mirrors
// the kernel's ELOOP limit, so a chain the platform accepts is accepted here
// and a loop fails closed instead of spinning or hanging a caller.
const MaxSymlinkHops = 40

// Resolution is the kernel-style resolution of one raw spelling. Literal is
// the leaf entry's own location (its symlink is not followed), Resolved is the
// fully resolved target (a dangling leaf's destination included), and
// Traversed are the physical locations the resolution reads: every prefix of
// both walks (real directories, links, ".." parents and literally-appended
// absent components), including the leaf's link chain.
type Resolution struct {
	Literal   string
	Resolved  string
	Traversed []string
}

// Resolve walks the RAW spelling component by component the way the kernel
// resolves a pathname, never lexically cleaning it first: filepath.Abs and
// filepath.Clean would collapse a ".." that the kernel resolves only after
// following the symlink before it. It follows every symlink it meets,
// including a dangling leaf, whose destination Lstat still reveals, applies
// ".." against the resolved physical prefix, and appends non-existent
// components literally so a target before its first commit still resolves.
// Every traversed physical location is recorded in both walks, because an
// entry inside an attacker-writable directory is plantable whether it is a
// link, a real directory or an absent name the attacker can create, so the
// spelling being operator-configured does not make the entry operator-trusted.
// A resolution error other than absence is returned so callers fail closed.
//
// A raw spelling ending in a separator is refused with ENOTDIR exactly when the
// kernel refuses it: the leaf's final resolved component exists and is not a
// directory. A directory keeps its trailing separator, and a missing leaf with
// one stays accepted as absence, so a first commit can still create it.
//
// An absent non-final component followed by ".." is deliberate: the kernel
// answers ENOENT at the absent component, while this walk applies ".." to the
// literally appended prefix and resolves the spelling to the collapsed
// physical location, where a writer then commits.
//
// A ".." applied to an existing non-directory is refused with ENOTDIR, as the
// kernel refuses it; only the absent prefix keeps the literal-append rule.
func Resolve(path string) (Resolution, error) {
	if path == "" {
		return Resolution{}, errors.New("empty path")
	}
	comps, err := rawComponents(path)
	if err != nil {
		return Resolution{}, err
	}
	root := string(filepath.Separator)
	if len(comps) == 0 {
		return Resolution{Literal: root, Resolved: root}, nil
	}
	w := symlinkWalker{remaining: MaxSymlinkHops}
	// Walk the parent components physically; the literal entry location is the
	// resolved parent plus the base name, without following the leaf link.
	parent, err := w.walk(comps[:len(comps)-1], root)
	if err != nil {
		return Resolution{}, err
	}
	base := comps[len(comps)-1]
	literal := filepath.Join(parent, base)
	// Walk the leaf, following its link chain; both walks record every
	// traversed location.
	resolved, err := w.walk(comps[len(comps)-1:], parent)
	if err != nil {
		return Resolution{}, err
	}
	if strings.HasSuffix(path, string(filepath.Separator)) {
		if fi, err := os.Stat(resolved); err == nil && !fi.IsDir() {
			return Resolution{}, &os.PathError{Op: "stat", Path: path, Err: syscall.ENOTDIR}
		}
	}
	return Resolution{Literal: literal, Resolved: resolved, Traversed: w.traversed}, nil
}

// ResolveTarget returns only the fully resolved target of path. It is the
// entry point for callers that write or open the file and do not need the
// containment bookkeeping.
func ResolveTarget(path string) (string, error) {
	res, err := Resolve(path)
	if err != nil {
		return "", err
	}
	return res.Resolved, nil
}

// symlinkWalker carries the shared hop budget and the recorded traversed
// locations across the recursive resolution of a path and its symlink
// destinations. Recording is resolution bookkeeping, not containment: callers
// that need containment check the locations themselves, so a directory that is
// itself a symlink resolves normally.
type symlinkWalker struct {
	traversed []string
	remaining int
}

// walk resolves comps from prefix physically, recording every location the
// kernel reads: each candidate component (a real directory, a symlink's own
// entry, or an absent name appended literally) and each ".." parent. ".." steps
// to the physical parent of the resolved prefix; an existing symlink is
// followed and its destination resolved (even when dangling) by the same
// recording walk. Any resolution error other than absence fails closed.
func (w *symlinkWalker) walk(comps []string, prefix string) (string, error) {
	for _, comp := range comps {
		if comp == ".." {
			// prefix is fully resolved, so Dir is its physical parent. The
			// kernel refuses ".." on an existing non-directory with ENOTDIR,
			// so the walk refuses the same spellings; an absent prefix keeps
			// the documented literal-append behaviour.
			if fi, err := os.Lstat(prefix); err == nil && !fi.IsDir() {
				return "", &os.PathError{Op: "stat", Path: prefix, Err: syscall.ENOTDIR}
			}
			prefix = filepath.Dir(prefix)
			w.traversed = append(w.traversed, prefix)
			continue
		}
		candidate := filepath.Join(prefix, comp)
		// Every candidate is a location the kernel reads: a real entry, the
		// link's own entry before following it, or an absent name appended
		// literally (which an attacker can create inside a writable directory).
		w.traversed = append(w.traversed, candidate)
		fi, err := os.Lstat(candidate)
		if err != nil {
			if errors.Is(err, fs.ErrNotExist) {
				prefix = candidate // absent: append literally, cannot be a link
				continue
			}
			return "", err
		}
		if fi.Mode()&os.ModeSymlink == 0 {
			prefix = candidate
			continue
		}
		// Lstat detects a symlink even when its target does not exist.
		if w.remaining <= 0 {
			return "", fmt.Errorf("too many levels of symbolic links resolving %q", candidate)
		}
		w.remaining--
		target, err := os.Readlink(candidate)
		if err != nil {
			return "", err
		}
		targetPrefix := string(filepath.Separator)
		if !filepath.IsAbs(target) {
			targetPrefix = prefix // a relative target resolves against the link's parent
		}
		resolvedTarget, err := w.walk(splitComponents(target), targetPrefix)
		if err != nil {
			return "", err
		}
		prefix = resolvedTarget
	}
	return prefix, nil
}

// rawComponents absolutizes a raw pathname against cwd WITHOUT lexically
// cleaning it, then splits it into significant components, dropping empty and
// "." elements but keeping ".." for the walker to apply against the resolved
// physical prefix.
func rawComponents(path string) ([]string, error) {
	comps := splitComponents(path)
	if !filepath.IsAbs(path) {
		cwd, err := os.Getwd()
		if err != nil {
			return nil, err
		}
		comps = append(splitComponents(cwd), comps...)
	}
	return comps, nil
}

// splitComponents splits a pathname on the separator, dropping empty and "."
// elements and keeping "..".
func splitComponents(path string) []string {
	var comps []string
	for _, c := range strings.Split(path, string(filepath.Separator)) {
		if c != "" && c != "." {
			comps = append(comps, c)
		}
	}
	return comps
}
