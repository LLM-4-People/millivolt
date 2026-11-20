package storage

// Regressions for the database path resolver after it joined the shared
// kernel-mirroring physpath owner. The old local loop cleaned lexically and
// returned the link spelling for a missing leaf under a symlinked directory, so
// admission names could be derived beside the link instead of beside the file
// SQLite opens.

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
)

func TestResolveDatabasePathMatchesKernel(t *testing.T) {
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "data"), 0o700); err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(root, "data", "proxy.db")
	if err := os.WriteFile(target, []byte("db"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(root, "data"), filepath.Join(root, "live")); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	if err := os.Symlink("live/proxy.db", filepath.Join(root, "relative.db")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(root, "relative.db"), filepath.Join(root, "chain.db")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, filepath.Join(root, "absolute.db")); err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct {
		name string
		path string
		want string
	}{
		{"direct", target, target},
		{"relative leaf", filepath.Join(root, "relative.db"), target},
		{"chain", filepath.Join(root, "chain.db"), target},
		{"absolute leaf", filepath.Join(root, "absolute.db"), target},
		{"symlinked parent", filepath.Join(root, "live", "proxy.db"), target},
		// A missing leaf under a symlinked parent resolves to the physical
		// parent, never to the link spelling: the old loop returned the link
		// path unchanged for this shape.
		{"missing leaf under a symlinked parent", filepath.Join(root, "live", "new.db"), filepath.Join(root, "data", "new.db")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := ResolveDatabasePath(tc.path)
			if err != nil {
				t.Fatal(err)
			}
			if got != tc.want {
				t.Fatalf("ResolveDatabasePath(%q) = %q, want %q", tc.path, got, tc.want)
			}
		})
	}

	t.Run("dangling leaf creates the configured target", func(t *testing.T) {
		link := filepath.Join(root, "future.db")
		if err := os.Symlink(filepath.Join(root, "data", "future.db"), link); err != nil {
			t.Fatal(err)
		}
		got, err := ResolveDatabasePath(link)
		if err != nil {
			t.Fatal(err)
		}
		if want := filepath.Join(root, "data", "future.db"); got != want {
			t.Fatalf("dangling leaf resolved to %q, want %q", got, want)
		}
		if _, err := os.Lstat(filepath.Join(root, "data", "future.db")); !os.IsNotExist(err) {
			t.Fatalf("resolution created the destination: %v", err)
		}
	})

	t.Run("dot-dot after a symlink matches the kernel", func(t *testing.T) {
		if err := os.MkdirAll(filepath.Join(root, "live", "sub"), 0o700); err != nil {
			t.Fatal(err)
		}
		raw := root + "/live/sub/../../data/proxy.db" // raw spelling: no Clean
		kernel, err := filepath.EvalSymlinks(raw)
		if err != nil {
			t.Fatal(err)
		}
		got, err := ResolveDatabasePath(raw)
		if err != nil {
			t.Fatal(err)
		}
		if got != kernel {
			t.Fatalf("ResolveDatabasePath = %q, kernel = %q", got, kernel)
		}
	})

	t.Run("relative path returns the absolute identity", func(t *testing.T) {
		got, err := ResolveDatabasePath("proxy.db")
		if err != nil {
			t.Fatal(err)
		}
		if !filepath.IsAbs(got) || filepath.Base(got) != "proxy.db" {
			t.Fatalf("ResolveDatabasePath(proxy.db) = %q, want an absolute path", got)
		}
	})
}

func TestResolveDatabasePathFailsClosed(t *testing.T) {
	if _, err := ResolveDatabasePath(""); err == nil || !strings.Contains(err.Error(), "empty") {
		t.Fatalf("empty path = %v, want the empty-path refusal", err)
	}
	dir := t.TempDir()
	loop := filepath.Join(dir, "loop.db")
	if err := os.Symlink(loop, loop); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	if _, err := ResolveDatabasePath(loop); err == nil {
		t.Fatal("self-referential link resolved, want a refusal")
	}
	if _, err := os.Stat(loop); !errors.Is(err, syscall.ELOOP) {
		t.Fatalf("kernel loop verdict = %v, want ELOOP", err)
	}
}
