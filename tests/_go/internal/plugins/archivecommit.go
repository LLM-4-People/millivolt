package plugins

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"os"
	"path/filepath"
	"testing"
)

type archiveCommitInterrupt struct {
	boundary string
}

func interruptArchiveCommit(t *testing.T, boundary string, operation func()) {
	t.Helper()
	previous := archiveCommitCheckpoint
	archiveCommitCheckpoint = func(got string) {
		if got == boundary {
			panic(archiveCommitInterrupt{boundary: boundary})
		}
	}
	defer func() { archiveCommitCheckpoint = previous }()
	defer func() {
		if recovered := recover(); recovered != nil {
			interrupt, ok := recovered.(archiveCommitInterrupt)
			if !ok || interrupt.boundary != boundary {
				t.Fatalf("unexpected interruption: %v", recovered)
			}
			return
		}
		t.Fatalf("archive commit did not reach interruption boundary %q", boundary)
	}()
	operation()
}

func assertBootArchiveVersion(t *testing.T, dir, lockPath string, trust *Trust, want string) *Runtime {
	t.Helper()
	locks, err := LoadLocks(lockPath)
	if err != nil {
		t.Fatal(err)
	}
	r := newTestRuntime(t)
	r.SetLockPath(lockPath)
	// Pending-state reconciliation restores the committed state; it is not the
	// optional invalid-active healing controlled by plugin_boot_recovery.
	r.SetBootRecovery(false)
	if err := r.LoadDirWithPolicy(context.Background(), dir, trust, locks); err != nil {
		t.Fatalf("boot after archive commit interruption: %v", err)
	}
	status := r.Status()
	if len(status.Modules) != 1 || status.Modules[0].Version != want {
		t.Fatalf("booted modules = %+v, want version %s", status.Modules, want)
	}
	return r
}

func TestArchiveCommitCrashBoundaries(t *testing.T) {
	boundaries := []struct {
		name      string
		committed bool
	}{
		{name: "before_first_write"},
		{name: "after_first_write"},
		{name: "after_second_write"},
		{name: "after_lock_commit", committed: true},
	}
	for _, operation := range []string{"update", "rollback"} {
		for _, boundary := range boundaries {
			t.Run(operation+"/"+boundary.name, func(t *testing.T) {
				_, key, err := ed25519.GenerateKey(rand.Reader)
				if err != nil {
					t.Fatal(err)
				}
				dir := t.TempDir()
				lockPath := filepath.Join(t.TempDir(), "plugins.lock.json")
				installFixture(t, dir, lockPath, key, "fixture", "0.1.0")
				trust := trustedTestTrust(t, key)
				v2 := fetchedArchive(t, "fixture", "0.2.0", key)
				if _, err := Update(context.Background(), UpdateRequest{ID: "fixture"}, dir, lockPath, trust, fakeSource{fetched: v2}); err != nil {
					t.Fatal(err)
				}
				v3 := fetchedArchive(t, "fixture", "0.3.0", key)
				committedBefore, err := os.ReadFile(lockPath)
				if err != nil {
					t.Fatal(err)
				}

				interruptArchiveCommit(t, boundary.name, func() {
					switch operation {
					case "update":
						_, err = Update(context.Background(), UpdateRequest{ID: "fixture"}, dir, lockPath, trust, fakeSource{fetched: v3})
					case "rollback":
						_, err = Rollback(dir, lockPath, "fixture", trust)
					}
				})
				if !boundary.committed {
					after, readErr := os.ReadFile(lockPath)
					if readErr != nil || string(after) != string(committedBefore) {
						t.Fatalf("pre-commit boundary changed the lock: %v", readErr)
					}
				}

				want, opposite := "0.2.0", "0.1.0"
				if boundary.committed {
					if operation == "update" {
						want = "0.3.0"
					} else {
						want = "0.1.0"
					}
					opposite = "0.2.0"
				}
				first := assertBootArchiveVersion(t, dir, lockPath, trust, want)
				if err := first.Close(context.Background()); err != nil {
					t.Fatal(err)
				}
				// A second boot has no pending record left and must load the same
				// committed pair, proving recovery is idempotent.
				assertBootArchiveVersion(t, dir, lockPath, trust, want)

				// The recovered state must retain a verified, usable opposite
				// direction, not merely an archive whose filename exists.
				rollback, err := Rollback(dir, lockPath, "fixture", trust)
				if err != nil || rollback.Version != opposite {
					t.Fatalf("opposite recovery source after %s/%s: report=%+v err=%v, want version %s",
						operation, boundary.name, rollback, err, opposite)
				}
				entries, err := os.ReadDir(dir)
				if err != nil {
					t.Fatal(err)
				}
				if len(entries) != 2 {
					t.Fatalf("committed directory entries = %v, want only active and previous archives", entryNames(entries))
				}
			})
		}
	}
}

func TestArchiveCommitRecoveryFailsClosedOnCorruptOrStaleState(t *testing.T) {
	for _, corruption := range []string{"pending record", "staged role", "committed lock"} {
		t.Run(corruption, func(t *testing.T) {
			_, key, err := ed25519.GenerateKey(rand.Reader)
			if err != nil {
				t.Fatal(err)
			}
			dir := t.TempDir()
			lockPath := filepath.Join(t.TempDir(), "plugins.lock.json")
			installFixture(t, dir, lockPath, key, "fixture", "0.1.0")
			trust := trustedTestTrust(t, key)
			if _, err := Update(context.Background(), UpdateRequest{ID: "fixture"}, dir, lockPath, trust,
				fakeSource{fetched: fetchedArchive(t, "fixture", "0.2.0", key)}); err != nil {
				t.Fatal(err)
			}
			interruptArchiveCommit(t, "after_second_write", func() {
				_, err = Update(context.Background(), UpdateRequest{ID: "fixture"}, dir, lockPath, trust,
					fakeSource{fetched: fetchedArchive(t, "fixture", "0.3.0", key)})
			})
			activePath := filepath.Join(dir, "fixture.mvplugin")
			activeBefore, err := os.ReadFile(activePath)
			if err != nil {
				t.Fatal(err)
			}
			pendingPath := filepath.Join(dir, archiveCommitPendingName("fixture"))
			switch corruption {
			case "pending record":
				if err := os.WriteFile(pendingPath, []byte(`{"version":1,"id":"fixture","old":{},"new":{},"unknown":true}`), 0o600); err != nil {
					t.Fatal(err)
				}
			case "staged role":
				if err := os.WriteFile(filepath.Join(dir, archiveCommitStageName("fixture", archiveCommitNewActive)), []byte("tampered"), 0o600); err != nil {
					t.Fatal(err)
				}
			case "committed lock":
				if err := (&Locks{}).Save(lockPath); err != nil {
					t.Fatal(err)
				}
			}

			locks, err := LoadLocks(lockPath)
			if err != nil {
				t.Fatal(err)
			}
			r := newTestRuntime(t)
			r.SetLockPath(lockPath)
			r.SetBootRecovery(true)
			if err := r.LoadDirWithPolicy(context.Background(), dir, trust, locks); err == nil {
				t.Fatal("boot accepted corrupt or stale pending archive commit state")
			}
			activeAfter, readErr := os.ReadFile(activePath)
			if readErr != nil || string(activeAfter) != string(activeBefore) {
				t.Fatalf("failed recovery mutated the canonical active archive: %v", readErr)
			}
			if _, err := os.Stat(pendingPath); err != nil {
				t.Fatalf("failed recovery removed the pending evidence: %v", err)
			}
			if r.Enabled() {
				t.Fatal("failed pending-state recovery executed or loaded a guest")
			}
		})
	}
}

func entryNames(entries []os.DirEntry) []string {
	names := make([]string, len(entries))
	for i, entry := range entries {
		names[i] = entry.Name()
	}
	return names
}

func TestArchiveCommitCheckpointCoversEveryBoundary(t *testing.T) {
	seen := map[string]int{}
	previous := archiveCommitCheckpoint
	archiveCommitCheckpoint = func(boundary string) {
		seen[boundary]++
	}
	t.Cleanup(func() { archiveCommitCheckpoint = previous })
	_, key, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	lockPath := filepath.Join(t.TempDir(), "plugins.lock.json")
	installFixture(t, dir, lockPath, key, "fixture", "0.1.0")
	trust := trustedTestTrust(t, key)
	if _, err := Update(context.Background(), UpdateRequest{ID: "fixture"}, dir, lockPath, trust,
		fakeSource{fetched: fetchedArchive(t, "fixture", "0.2.0", key)}); err != nil {
		t.Fatal(err)
	}
	if _, err := Rollback(dir, lockPath, "fixture", trust); err != nil {
		t.Fatal(err)
	}
	for _, boundary := range []string{"before_first_write", "after_first_write", "after_second_write", "after_lock_commit"} {
		if got := seen[boundary]; got != 2 {
			t.Fatalf("archive commit checkpoint %q ran %d times, want once per update and rollback; saw %v", boundary, got, seen)
		}
	}
}
