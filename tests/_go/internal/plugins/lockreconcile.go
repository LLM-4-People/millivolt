package plugins

// Round 5 reconciliation regressions. The placement gate resolved a lock path
// physically (kernel-style component walk) while atomicfile.WriteFile resolved
// the same path lexically (Join of the raw dirname and the leaf destination).
// A spelling the gate accepts as physically outside could therefore commit
// inside the attacker-writable plugin_dir, and a planted entry at that lexical
// landing was followed onto an outside victim. These tests drive the real
// production owners (config.Validate, Locks.Save and LoadLocks), not a mimic.

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
)

// TestPlacementGateAndWriterLandOnTheSamePhysicalTarget reproduces the round-5
// geometry: plugin_dir=<root>/plugins, the raw lock spelling
// <root>/op/cfg/dirlink/locklink with dirlink -> <root>/srv/deep/a/b and
// locklink -> ../../../plugins/lock.json. The kernel resolves the raw spelling
// to <root>/srv/plugins/lock.json (outside), so the gate accepts the entirely
// outside placement; the old lexical writer landed at
// <root>/plugins/lock.json (inside). The read side already resolved physically,
// so it never saw the written document (reader/writer divergence). The test
// requires the writer to land where the gate validated, the read side to see
// the commit, and an outside victim planted at the lexical landing to stay
// byte-identical.
func TestPlacementGateAndWriterLandOnTheSamePhysicalTarget(t *testing.T) {
	root := t.TempDir()
	pluginDir := filepath.Join(root, "plugins")
	trusted := filepath.Join(root, "op", "cfg")
	deep := filepath.Join(root, "srv", "deep", "a", "b")
	physicalDir := filepath.Join(root, "srv", "plugins")
	for _, dir := range []string{pluginDir, trusted, deep, physicalDir} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink(deep, filepath.Join(trusted, "dirlink")); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	raw := filepath.Join(trusted, "dirlink", "locklink")
	if err := os.Symlink("../../../plugins/lock.json", raw); err != nil {
		t.Fatal(err)
	}
	physical := filepath.Join(physicalDir, "lock.json")
	lexical := filepath.Join(pluginDir, "lock.json")

	// The gate validates the physical resolution: every prefix is outside.
	if err := lockPlacementConfig(pluginDir, raw).Validate(); err != nil {
		t.Fatalf("gate refused the entirely-outside physical resolution: %v", err)
	}

	locks := &Locks{Pins: map[string]string{}, Installs: map[string]InstallState{}}
	if err := locks.SetPin("probe.mvplugin", strings.Repeat("a", 64)); err != nil {
		t.Fatal(err)
	}
	if err := locks.Save(raw); err != nil {
		t.Fatalf("Save: %v", err)
	}

	// The writer committed at the gate's physical target, never at the
	// lexical landing inside plugin_dir.
	if info, err := os.Lstat(physical); err != nil || !info.Mode().IsRegular() {
		t.Fatalf("physical target %s: info=%v err=%v, want the committed lock", physical, info, err)
	}
	if _, err := os.Lstat(lexical); !os.IsNotExist(err) {
		t.Fatalf("lexical landing %s exists (err=%v): the writer diverged from the gate into plugin_dir", lexical, err)
	}
	if _, err := LoadLocks(raw); err != nil {
		t.Fatalf("read side cannot see the committed lock at the physical target: %v", err)
	}

	// Attacker plants the lexical landing, an entry only inside plugin_dir,
	// flipped to an outside victim. A fresh Validate still accepts (the
	// physical resolution never reads the planted entry).
	victim := filepath.Join(root, "victim.txt")
	if err := os.WriteFile(victim, []byte(lockPlacementSentinel), 0o600); err != nil {
		t.Fatal(err)
	}
	// At the parent commit (before the physical resolver) the first Save
	// created the lexical landing as a regular file; replace it with the
	// attack entry. The remove is the attacker action and succeeds on the
	// fixed tree where the landing is absent.
	if err := os.Remove(lexical); err != nil && !errors.Is(err, os.ErrNotExist) {
		t.Fatal(err)
	}
	if err := os.Symlink(victim, lexical); err != nil {
		t.Fatal(err)
	}
	if err := lockPlacementConfig(pluginDir, raw).Validate(); err != nil {
		t.Fatalf("gate-after-flip refused the outside physical resolution: %v", err)
	}
	if err := locks.Save(raw); err != nil {
		t.Fatalf("second Save: %v", err)
	}
	requireVictimUntouched(t, victim)
	loaded, err := LoadLocks(raw)
	if err != nil {
		t.Fatalf("read side after the planted flip: %v", err)
	}
	if _, ok := loaded.Pins["probe.mvplugin"]; !ok {
		t.Fatalf("committed pin missing after the second save: %+v", loaded.Pins)
	}
}

// TestPlacementGateAndWriterAgreeOnSymlinkHopBoundary pins the shared hop
// budget: the kernel accepts a chain of 40 symlinks and reports ELOOP at 41,
// so the gate and the writer must both accept 40 and both refuse 41. Before
// the reconciliation the writer counted loop iterations instead of followed
// links and refused a legal 40-link chain the gate accepted.
func TestPlacementGateAndWriterAgreeOnSymlinkHopBoundary(t *testing.T) {
	buildChain := func(t *testing.T, dir string, links int) string {
		t.Helper()
		target := filepath.Join(dir, "target")
		if err := os.WriteFile(target, []byte("end\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		for i := range links {
			dest := "l" + itoa(i+1)
			if i == links-1 {
				dest = "target"
			}
			if err := os.Symlink(dest, filepath.Join(dir, "l"+itoa(i))); err != nil {
				t.Skipf("symlinks unavailable: %v", err)
			}
		}
		return filepath.Join(dir, "l0")
	}
	for _, links := range []int{40, 41} {
		t.Run(itoa(links)+" links", func(t *testing.T) {
			root := t.TempDir()
			pluginDir := filepath.Join(root, "plugins")
			cfgDir := filepath.Join(root, "config")
			for _, dir := range []string{pluginDir, cfgDir} {
				if err := os.MkdirAll(dir, 0o700); err != nil {
					t.Fatal(err)
				}
			}
			entry := buildChain(t, cfgDir, links)

			_, kernelErr := os.Stat(entry)
			gateErr := lockPlacementConfig(pluginDir, entry).Validate()
			writerErr := (&Locks{Pins: map[string]string{}, Installs: map[string]InstallState{}}).Save(entry)
			t.Logf("links=%d kernel=%v gate=%v writer=%v", links, kernelErr, gateErr, writerErr)

			if links == 40 {
				if kernelErr != nil {
					t.Fatalf("kernel refused the legal 40-link chain: %v", kernelErr)
				}
				if gateErr != nil || writerErr != nil {
					t.Fatalf("40-link chain must be legal for both owners: gate=%v writer=%v", gateErr, writerErr)
				}
				return
			}
			if !errors.Is(kernelErr, syscall.ELOOP) {
				t.Fatalf("kernel 41-link verdict = %v, want ELOOP", kernelErr)
			}
			if gateErr == nil {
				t.Fatal("gate accepted a 41-link chain the kernel refuses")
			}
			if writerErr == nil {
				t.Fatal("writer accepted a 41-link chain the kernel refuses")
			}
		})
	}
}

// itoa is a local decimal formatter shared by the chain fixture, so the test
// names stay allocation- and fmt-independent like the probe it ports.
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
