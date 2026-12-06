package plugins

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func staticDirectorySnapshot(t *testing.T, dir string) map[string][]byte {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	out := make(map[string][]byte, len(entries))
	for _, entry := range entries {
		raw, err := os.ReadFile(filepath.Join(dir, entry.Name()))
		if err != nil {
			t.Fatal(err)
		}
		out[entry.Name()] = raw
	}
	return out
}

func assertStaticDirectoryUnchanged(t *testing.T, dir string, before map[string][]byte) {
	t.Helper()
	after := staticDirectorySnapshot(t, dir)
	if len(after) != len(before) {
		t.Fatalf("static preflight changed directory entries: before=%v after=%v", before, after)
	}
	for name, want := range before {
		if got, ok := after[name]; !ok || !bytes.Equal(got, want) {
			t.Fatalf("static preflight changed %s: before=%q after=%q present=%v", name, want, got, ok)
		}
	}
}

// TestStaticPluginSetDoesNotExecuteGuests pins the restore contract: compilation
// and export shape are static, but mv_init remains a dynamic boot-only check.
func TestStaticPluginSetDoesNotExecuteGuests(t *testing.T) {
	dir := t.TempDir()
	lockPath := filepath.Join(t.TempDir(), "plugins.lock.json")
	code := fixtureModuleWithLifecycle(nil, lifecycle{Init: fixtureReturnBody(7)}, nil)
	writeRuntimeArchive(t, dir, "dynamic", "0.1.0", code, []string{capLog}, "", nil)
	before := staticDirectorySnapshot(t, dir)
	if err := CheckStaticPluginSet(context.Background(), dir, StaticPolicy{LockPath: lockPath}); err != nil {
		t.Fatalf("static preflight executed or refused a dynamically failing guest: %v", err)
	}
	assertStaticDirectoryUnchanged(t, dir, before)
	if _, err := os.Stat(lockPath); !os.IsNotExist(err) {
		t.Fatalf("static preflight created a missing lock: %v", err)
	}

	r := newTestRuntime(t)
	r.SetLockPath(lockPath)
	if err := r.LoadDirWithPolicy(context.Background(), dir, nil, nil); err == nil || !strings.Contains(err.Error(), "mv_init") {
		t.Fatalf("boot error = %v, want the dynamic mv_init refusal", err)
	}
}

// TestStaticPluginSetPendingCommitIsReadOnly proves restore can validate the
// committed result of an interrupted transaction without replaying its writes.
func TestStaticPluginSetPendingCommitIsReadOnly(t *testing.T) {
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
	locks, err := LoadLocks(lockPath)
	if err != nil {
		t.Fatal(err)
	}
	before := staticDirectorySnapshot(t, dir)
	if err := CheckStaticPluginSet(context.Background(), dir, StaticPolicy{
		Trust: trust, Locks: locks, LockPath: lockPath,
	}); err != nil {
		t.Fatalf("static preflight refused the committed pending result: %v", err)
	}
	assertStaticDirectoryUnchanged(t, dir, before)

	if err := os.WriteFile(filepath.Join(dir, archiveCommitStageName("fixture", archiveCommitNewActive)), []byte("tampered"), 0o600); err != nil {
		t.Fatal(err)
	}
	before = staticDirectorySnapshot(t, dir)
	if err := CheckStaticPluginSet(context.Background(), dir, StaticPolicy{
		Trust: trust, Locks: locks, LockPath: lockPath,
	}); err == nil || !strings.Contains(err.Error(), "does not match install state") {
		t.Fatalf("corrupt pending static preflight = %v, want fail-closed transaction evidence", err)
	}
	assertStaticDirectoryUnchanged(t, dir, before)
}

// TestStaticPluginSetUninstallStagingIsReadOnly proves the verifier shares the
// boot sweep's lock decision while leaving the staged evidence untouched.
func TestStaticPluginSetUninstallStagingIsReadOnly(t *testing.T) {
	dir, lockPath, trust, _, _ := stagedUninstallFixture(t)
	stageFile(t, dir, "fixture.mvplugin", ".fixture.mvplugin-uninstall-111")
	stageFile(t, dir, "fixture.mvplugin.prev", ".fixture.mvplugin.prev-uninstall-222")
	locks, err := LoadLocks(lockPath)
	if err != nil {
		t.Fatal(err)
	}
	before := staticDirectorySnapshot(t, dir)
	if err := CheckStaticPluginSet(context.Background(), dir, StaticPolicy{
		Trust: trust, Locks: locks, LockPath: lockPath,
	}); err != nil {
		t.Fatalf("static preflight refused recoverable uninstall staging: %v", err)
	}
	assertStaticDirectoryUnchanged(t, dir, before)
}
