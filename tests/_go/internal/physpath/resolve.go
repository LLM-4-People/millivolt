package physpath

// Regressions for the one shared kernel-mirroring resolver. The placement gate
// and the atomic writers now consume this owner, so these tests pin the walk
// itself: agreement with the kernel (filepath.EvalSymlinks and ELOOP on real
// paths), the shared hop budget, the raw spelling that made the old lexical
// writer create its temporary file in the wrong directory (E8), and a relative
// destination that traverses a symlink (E9).

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
)

func writeSentinel(t *testing.T, path string) {
	t.Helper()
	if err := os.WriteFile(path, []byte("end\n"), 0o600); err != nil {
		t.Fatal(err)
	}
}

// TestResolveMatchesEvalSymlinks cross-checks the resolver against the
// platform's kernel-mirroring owner on real, fully present paths. Each shape is
// a spelling the gate and the writers can receive from configuration.
func TestResolveMatchesEvalSymlinks(t *testing.T) {
	root := t.TempDir()
	mustMkdir := func(path string) {
		t.Helper()
		if err := os.MkdirAll(path, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	mustSymlink := func(target, link string) {
		t.Helper()
		if err := os.Symlink(target, link); err != nil {
			t.Skipf("symlinks unavailable: %v", err)
		}
	}
	mustMkdir(filepath.Join(root, "plugin_dir", "sub"))
	mustMkdir(filepath.Join(root, "elsewhere"))
	mustMkdir(filepath.Join(root, "a"))
	writeSentinel(t, filepath.Join(root, "plugin_dir", "lock.json"))
	writeSentinel(t, filepath.Join(root, "plugin_dir", "sub", "target.json"))
	mustSymlink(filepath.Join(root, "plugin_dir", "sub"), filepath.Join(root, "dirlink"))
	mustSymlink("lock.json", filepath.Join(root, "plugin_dir", "leaf-link.json"))
	mustSymlink("leaf-link.json", filepath.Join(root, "plugin_dir", "leaf-link-2.json"))
	mustSymlink(filepath.Join(root, "plugin_dir"), filepath.Join(root, "dirlink-full"))

	for _, tc := range []struct {
		name string
		raw  string
	}{
		{"regular file", filepath.Join(root, "plugin_dir", "lock.json")},
		{"dot components", root + "/./plugin_dir/./lock.json"},
		{"repeated separators", root + "//plugin_dir//lock.json"},
		{"relative leaf link", filepath.Join(root, "plugin_dir", "leaf-link.json")},
		{"relative leaf chain", filepath.Join(root, "plugin_dir", "leaf-link-2.json")},
		{"absolute directory link then leaf", filepath.Join(root, "dirlink-full", "lock.json")},
		{"raw directory link then dot-dot", root + "/dirlink/../lock.json"},
		{"raw directory link then dot-dot then leaf", root + "/dirlink/../../plugin_dir/lock.json"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			want, err := filepath.EvalSymlinks(tc.raw)
			if err != nil {
				t.Fatalf("EvalSymlinks(%q): %v", tc.raw, err)
			}
			got, err := ResolveTarget(tc.raw)
			if err != nil {
				t.Fatalf("ResolveTarget(%q): %v", tc.raw, err)
			}
			if got != want {
				t.Fatalf("ResolveTarget(%q) = %q, kernel = %q", tc.raw, got, want)
			}
			// A fully resolved target needs no further symlink evaluation: a
			// caller that writes it cannot be redirected by the spelling.
			if again, err := filepath.EvalSymlinks(got); err != nil || again != got {
				t.Fatalf("resolved target %q is not physically stable (EvalSymlinks=%q, %v)", got, again, err)
			}
		})
	}
}

// TestResolveHopBudgetMatchesKernel pins the shared limiter: the kernel follows
// 40 symlinks and reports ELOOP at 41, so the resolver must accept exactly the
// same set. Before the reconciliation atomicfile counted loop iterations, not
// followed links, and refused a legal 40-link chain.
func TestResolveHopBudgetMatchesKernel(t *testing.T) {
	buildChain := func(t *testing.T, links int) (string, string) {
		t.Helper()
		dir := t.TempDir()
		writeSentinel(t, filepath.Join(dir, "target"))
		for i := range links {
			dest := "l" + itoa(i+1)
			if i == links-1 {
				dest = "target"
			}
			if err := os.Symlink(dest, filepath.Join(dir, "l"+itoa(i))); err != nil {
				t.Skipf("symlinks unavailable: %v", err)
			}
		}
		return filepath.Join(dir, "l0"), filepath.Join(dir, "target")
	}
	for _, links := range []int{39, 40, 41} {
		t.Run(itoa(links)+" links", func(t *testing.T) {
			entry, target := buildChain(t, links)
			_, kernelErr := os.Stat(entry)
			got, err := ResolveTarget(entry)
			if links <= 40 {
				if kernelErr != nil {
					t.Fatalf("kernel refused a legal %d-link chain: %v", links, kernelErr)
				}
				if err != nil {
					t.Fatalf("%d-link chain refused: %v", links, err)
				}
				if want, evalErr := filepath.EvalSymlinks(entry); evalErr != nil || got != want {
					t.Fatalf("resolved %q = %q, kernel = %q (%v)", entry, got, want, evalErr)
				}
				if got != target {
					t.Fatalf("resolved chain = %q, want %q", got, target)
				}
				return
			}
			if !errors.Is(kernelErr, syscall.ELOOP) {
				t.Fatalf("kernel 41-link verdict = %v, want ELOOP", kernelErr)
			}
			if err == nil {
				t.Fatalf("41-link chain accepted at %q", got)
			}
			if !strings.Contains(err.Error(), "too many levels of symbolic links") {
				t.Fatalf("41-link error = %v, want the ELOOP-mirroring diagnostic", err)
			}
		})
	}
}

// TestResolveKernelStyleRawSpelling is the E8 geometry: with
// dirlink -> root/plugin_dir/sub, the raw spelling root/dirlink/../lock.json
// resolves through the link to root/plugin_dir/lock.json. A lexical Clean
// would land at root/lock.json, and filepath.Dir of the raw spelling (which
// cleans) is root, so a writer that created its temporary file there would
// rename across directories, and across a mount when the plugin directory is a
// separate filesystem.
func TestResolveKernelStyleRawSpelling(t *testing.T) {
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "plugin_dir", "sub"), 0o700); err != nil {
		t.Fatal(err)
	}
	writeSentinel(t, filepath.Join(root, "plugin_dir", "lock.json"))
	writeSentinel(t, filepath.Join(root, "lock.json"))
	if err := os.Symlink(filepath.Join(root, "plugin_dir", "sub"), filepath.Join(root, "dirlink")); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	raw := root + "/dirlink/../lock.json" // string concat: filepath.Join would Clean the ".."
	kernel, err := filepath.EvalSymlinks(raw)
	if err != nil {
		t.Fatal(err)
	}
	res, err := Resolve(raw)
	if err != nil {
		t.Fatal(err)
	}
	if res.Resolved != kernel {
		t.Fatalf("Resolved = %q, kernel = %q", res.Resolved, kernel)
	}
	if want := filepath.Join(root, "plugin_dir", "lock.json"); res.Resolved != want {
		t.Fatalf("Resolved = %q, want the physical %q", res.Resolved, want)
	}
	// The temporary file must be created beside the physical target, never in
	// the lexically cleaned dirname.
	if tempDir, physicalDir := filepath.Dir(res.Resolved), filepath.Dir(kernel); tempDir != physicalDir {
		t.Fatalf("resolved target dir %q != physical parent %q", tempDir, physicalDir)
	}
	if filepath.Dir(raw) == filepath.Dir(res.Resolved) {
		t.Fatal("fixture no longer exercises the lexical/physical dirname difference")
	}
}

// TestResolveRelativeDestinationThroughSymlink is the E9 geometry: a relative
// destination that itself traverses a symlink before a later relative hop. The
// kernel lands at root/final.json; joining each hop against a lexical dirname
// lands at root/a/final.json. That residual shape survived a partial fix that
// resolved only the first dirname.
func TestResolveRelativeDestinationThroughSymlink(t *testing.T) {
	root := t.TempDir()
	for _, dir := range []string{"a", "elsewhere"} {
		if err := os.MkdirAll(filepath.Join(root, dir), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	writeSentinel(t, filepath.Join(root, "final.json"))
	if err := os.Symlink(filepath.Join(root, "elsewhere"), filepath.Join(root, "a", "sub")); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	if err := os.Symlink("sub/link2", filepath.Join(root, "a", "link1")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("../final.json", filepath.Join(root, "elsewhere", "link2")); err != nil {
		t.Fatal(err)
	}
	raw := filepath.Join(root, "a", "link1")
	kernel, err := filepath.EvalSymlinks(raw)
	if err != nil {
		t.Fatal(err)
	}
	res, err := Resolve(raw)
	if err != nil {
		t.Fatal(err)
	}
	if kernel != filepath.Join(root, "final.json") {
		t.Fatalf("fixture kernel landing = %q", kernel)
	}
	if res.Resolved != kernel {
		t.Fatalf("Resolved = %q, kernel = %q", res.Resolved, kernel)
	}
	if partial := filepath.Join(root, "a", "final.json"); res.Resolved == partial {
		t.Fatalf("resolver kept the lexical per-hop landing %q", partial)
	}
}

// TestResolveMissingComponentsAndDanglingLeaf pins the absence policy both
// owners need: a target before its first commit resolves, a dangling leaf's
// destination is still resolved, and an absent component under a symlinked
// parent is appended to the physical parent rather than to the link spelling.
func TestResolveMissingComponentsAndDanglingLeaf(t *testing.T) {
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "data"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(root, "data"), filepath.Join(root, "live")); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	for _, tc := range []struct {
		name string
		raw  string
		want string
	}{
		{"missing leaf", filepath.Join(root, "data", "new.json"), filepath.Join(root, "data", "new.json")},
		{"missing leaf under a symlinked parent", filepath.Join(root, "live", "new.json"), filepath.Join(root, "data", "new.json")},
		{"missing deep components", filepath.Join(root, "live", "a", "b", "new.json"), filepath.Join(root, "data", "a", "b", "new.json")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := ResolveTarget(tc.raw)
			if err != nil {
				t.Fatal(err)
			}
			if got != tc.want {
				t.Fatalf("ResolveTarget(%q) = %q, want %q", tc.raw, got, tc.want)
			}
		})
	}
	t.Run("dangling leaf link", func(t *testing.T) {
		link := filepath.Join(root, "config", "lock.json")
		if err := os.MkdirAll(filepath.Dir(link), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink("../data/future.json", link); err != nil {
			t.Fatal(err)
		}
		got, err := ResolveTarget(link)
		if err != nil {
			t.Fatal(err)
		}
		if want := filepath.Join(root, "data", "future.json"); got != want {
			t.Fatalf("dangling leaf resolved to %q, want its destination %q", got, want)
		}
	})
	// R6-C14: an absent component followed by ".." is the literal-append
	// policy applied to a non-final component. The kernel fails ENOENT at
	// the absent component; the resolver instead applies ".." to the literal
	// prefix, so the spelling collapses to the physical parent. This is
	// deliberate: the writer commits at the collapsed location.
	t.Run("missing component followed by dot-dot", func(t *testing.T) {
		sep := string(filepath.Separator)
		data := filepath.Join(root, "data")
		present := filepath.Join(data, "lock.json")
		writeSentinel(t, present)
		raw := data + sep + "missing" + sep + ".." + sep + "lock.json"
		got, err := ResolveTarget(raw)
		if err != nil {
			t.Fatal(err)
		}
		if got != present {
			t.Fatalf("ResolveTarget(%q) = %q, want the collapsed target %q", raw, got, present)
		}
		if _, err := os.Stat(raw); !errors.Is(err, syscall.ENOENT) {
			t.Fatalf("os.Stat(%q) error = %v, want ENOENT like the kernel", raw, err)
		}
	})
}

// TestResolveTrailingSeparatorMatchesKernel pins the trailing-separator rule
// shared with the kernel: a separator after an existing non-directory is
// ENOTDIR, after an existing directory it is accepted, and after a missing
// leaf it is accepted as absence (ENOENT for the kernel). Before R6-C5 the
// resolver dropped the empty final component, so a lock path ending in a
// separator passed the placement gate, could not be opened by the reader, and
// the next boot failed late. Each row asserts Resolve and os.Stat agree on
// success or on the ENOTDIR versus ENOENT class.
func TestResolveTrailingSeparatorMatchesKernel(t *testing.T) {
	root := t.TempDir()
	file := filepath.Join(root, "lock.json")
	writeSentinel(t, file)
	dir := filepath.Join(root, "state")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(root, "link.json")
	if err := os.Symlink(file, link); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	sep := string(filepath.Separator)
	for _, tc := range []struct {
		name    string
		raw     string
		wantErr error // nil: accepted
	}{
		{"regular file", file + sep, syscall.ENOTDIR},
		{"symlink to a regular file", link + sep, syscall.ENOTDIR},
		{"directory", dir + sep, nil},
		{"missing leaf", filepath.Join(root, "missing.json") + sep, nil},
		{"doubled separator on a regular file", file + sep + sep, syscall.ENOTDIR},
	} {
		t.Run(tc.name, func(t *testing.T) {
			res, err := Resolve(tc.raw)
			_, statErr := os.Stat(tc.raw)
			if tc.wantErr == nil {
				if err != nil {
					t.Fatalf("Resolve(%q) refused: %v", tc.raw, err)
				}
				want := strings.TrimRight(tc.raw, sep)
				if res.Resolved != want {
					t.Fatalf("Resolve(%q) = %q, want the separator-free spelling %q", tc.raw, res.Resolved, want)
				}
				return
			}
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("Resolve(%q) error = %v, want %v", tc.raw, err, tc.wantErr)
			}
			if !errors.Is(statErr, tc.wantErr) {
				t.Fatalf("kernel disagrees: os.Stat(%q) error = %v, want %v", tc.raw, statErr, tc.wantErr)
			}
			var pathErr *os.PathError
			if !errors.As(err, &pathErr) || pathErr.Path != tc.raw {
				t.Fatalf("Resolve(%q) error = %v, want an *os.PathError naming the raw spelling", tc.raw, err)
			}
		})
	}
	// Improper usage: a spelling that is only separators names the root and
	// stays accepted, like the kernel.
	t.Run("only separators", func(t *testing.T) {
		res, err := Resolve(sep + sep)
		if err != nil {
			t.Fatalf("Resolve(%q) refused: %v", sep+sep, err)
		}
		if res.Resolved != sep {
			t.Fatalf("Resolve(%q) = %q, want the root", sep+sep, res.Resolved)
		}
	})
}

// TestResolveDotDotOnNonDirectoryMatchesKernel pins the ".." rule (R7-C7):
// the kernel answers ENOTDIR for ".." applied to an existing non-directory,
// so the resolver refuses the same spellings instead of collapsing them to
// the file's parent. An absent prefix followed by ".." keeps the documented
// literal-append behaviour and still resolves.
func TestResolveDotDotOnNonDirectoryMatchesKernel(t *testing.T) {
	root := t.TempDir()
	file := filepath.Join(root, "lock.json")
	writeSentinel(t, file)
	link := filepath.Join(root, "link.json")
	if err := os.Symlink(file, link); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	sep := string(filepath.Separator)
	for _, tc := range []struct {
		name string
		raw  string
	}{
		{"regular file", file + sep + ".."},
		{"regular file with trailing separator", file + sep + ".." + sep},
		{"doubled separator", file + sep + sep + ".."},
		{"symlink to a regular file", link + sep + ".."},
		{"device node", os.DevNull + sep + ".."},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, statErr := os.Stat(tc.raw)
			if !errors.Is(statErr, syscall.ENOTDIR) {
				t.Fatalf("kernel disagrees: os.Stat(%q) error = %v, want ENOTDIR", tc.raw, statErr)
			}
			_, err := Resolve(tc.raw)
			if !errors.Is(err, syscall.ENOTDIR) {
				t.Fatalf("Resolve(%q) error = %v, want ENOTDIR", tc.raw, err)
			}
		})
	}
	t.Run("absent prefix then dot dot resolves", func(t *testing.T) {
		raw := filepath.Join(root, "missing", "..", "leaf.json")
		res, err := Resolve(raw)
		if err != nil {
			t.Fatalf("Resolve(%q) refused: %v", raw, err)
		}
		if want := filepath.Join(root, "leaf.json"); res.Resolved != want {
			t.Fatalf("Resolve(%q) = %q, want %q", raw, res.Resolved, want)
		}
	})
}

// TestResolveRejectsEmptyAndLoops pins the fail-closed edges: an empty path is
// never silently resolved to the working directory, and a self-referential
// link reports instead of spinning.
func TestResolveRejectsEmptyAndLoops(t *testing.T) {
	if _, err := Resolve(""); err == nil {
		t.Fatal("empty path resolved, want a refusal")
	}
	if _, err := ResolveTarget(""); err == nil {
		t.Fatal("empty path resolved, want a refusal")
	}
	dir := t.TempDir()
	loop := filepath.Join(dir, "loop.json")
	if err := os.Symlink(loop, loop); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	if _, err := ResolveTarget(loop); err == nil {
		t.Fatal("self-referential link resolved, want a refusal")
	}
}

// TestResolveRecordsLiteralResolvedAndTraversed pins the three locations the
// placement gate contains: the literal leaf entry (never followed), the fully
// resolved target, and every traversed prefix including the leaf's link chain.
func TestResolveRecordsLiteralResolvedAndTraversed(t *testing.T) {
	root := t.TempDir()
	cfgDir := filepath.Join(root, "config")
	pluginDir := filepath.Join(root, "plugins")
	for _, dir := range []string{cfgDir, pluginDir} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	hop := filepath.Join(pluginDir, "lock.json")
	writeSentinel(t, hop)
	lock := filepath.Join(cfgDir, "plugins.lock.json")
	if err := os.Symlink(hop, lock); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	res, err := Resolve(lock)
	if err != nil {
		t.Fatal(err)
	}
	if res.Literal != lock {
		t.Fatalf("Literal = %q, want the leaf entry %q", res.Literal, lock)
	}
	if res.Resolved != hop {
		t.Fatalf("Resolved = %q, want %q", res.Resolved, hop)
	}
	for _, want := range []string{cfgDir, lock, hop} {
		found := false
		for _, loc := range res.Traversed {
			if loc == want {
				found = true
				break
			}
		}
		if !found {
			t.Fatalf("Traversed omits %q: %v", want, res.Traversed)
		}
	}
}

func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	var b []byte
	for n > 0 {
		b = append([]byte{byte('0' + n%10)}, b...)
		n /= 10
	}
	return string(b)
}
