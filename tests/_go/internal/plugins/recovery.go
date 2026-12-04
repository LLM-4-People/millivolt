package plugins

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/LLM-4-People/millivolt/internal/logging/logtest"
)

// recoveryFixture builds the full boot-recovery scene: a signed previous
// archive, a signed active archive corrupted on disk, a lock file recording
// the install with its Previous state, and a configured trust store.
func recoveryFixture(t *testing.T) (dir, lockPath string, trust *Trust, prevRaw, activeRaw []byte) {
	t.Helper()
	dir = t.TempDir()
	pub, key, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	const signer = "fixture-signer"
	trustPath := writeTrust(t, dir, signer, pub)
	trust, err = LoadTrust(trustPath)
	if err != nil {
		t.Fatal(err)
	}

	code := fixtureModule()
	prevRaw = writeRuntimeArchive(t, dir, "fixture", "0.1.0", code, []string{"log"}, signer, key)
	if err := os.Rename(filepath.Join(dir, "fixture.mvplugin"), filepath.Join(dir, "fixture.mvplugin.prev")); err != nil {
		t.Fatal(err)
	}
	activeRaw = writeRuntimeArchive(t, dir, "fixture", "0.2.0", code, []string{"log"}, signer, key)
	// Corrupt the active archive's zip end record so ReadPackage fails.
	if err := os.WriteFile(filepath.Join(dir, "fixture.mvplugin"), activeRaw[:len(activeRaw)-10], 0o600); err != nil {
		t.Fatal(err)
	}

	lockPath = filepath.Join(t.TempDir(), "plugins.lock.json")
	locks := &Locks{Pins: map[string]string{}, Installs: map[string]InstallState{}}
	if err := locks.SetPin("fixture.mvplugin", pluginHash(activeRaw)); err != nil {
		t.Fatal(err)
	}
	if err := locks.SetInstall("fixture", InstallState{
		Version:         "0.2.0",
		Archive:         "fixture.mvplugin",
		Source:          "local",
		ResolvedVersion: "0.2.0",
		ArchiveSHA256:   pluginHash(activeRaw),
		InstalledAt:     time.Now().UTC().Format(time.RFC3339),
		Previous: &PreviousInstallState{
			Version:       "0.1.0",
			Archive:       "fixture.mvplugin.prev",
			ArchiveSHA256: pluginHash(prevRaw),
			Source:        "local",
		},
	}); err != nil {
		t.Fatal(err)
	}
	if err := locks.Save(lockPath); err != nil {
		t.Fatal(err)
	}
	return dir, lockPath, trust, prevRaw, activeRaw
}

// TestNewRuntimeBootRecoveryDefaultsClosed is the A7 regression: NewRuntime
// hard-coded bootRecovery=true, a consumer fallback default beside the
// config owner. An unwired runtime must fail boot closed on an invalid
// archive; only the config default (plugin_boot_recovery, wired through
// SetBootRecovery) may open the healing path.
func TestNewRuntimeBootRecoveryDefaultsClosed(t *testing.T) {
	dir, lockPath, trust, prevRaw, activeRaw := recoveryFixture(t)
	locks, err := LoadLocks(lockPath)
	if err != nil {
		t.Fatal(err)
	}
	r := newTestRuntime(t)
	r.SetLockPath(lockPath)
	err = r.LoadDirWithPolicy(context.Background(), dir, trust, locks)
	if err == nil || !strings.Contains(err.Error(), "plugin_boot_recovery") {
		t.Fatalf("unwired runtime boot = %v, want the fail-closed default", err)
	}
	active, err := os.ReadFile(filepath.Join(dir, "fixture.mvplugin"))
	if err != nil || string(active) != string(activeRaw[:len(activeRaw)-10]) {
		t.Fatal("the closed default mutated the active archive")
	}
	prev, err := os.ReadFile(filepath.Join(dir, "fixture.mvplugin.prev"))
	if err != nil || string(prev) != string(prevRaw) {
		t.Fatal("the closed default mutated the previous archive")
	}
}

// TestBootRecoveryHealsFromVerifiedPrev is the enabled arm of
// plugin_boot_recovery: boot heals the invalid active archive from the fully
// verified previous archive, logs it prominently, surfaces it in status,
// commits the new pin and install state, and removes the previous file.
func TestBootRecoveryHealsFromVerifiedPrev(t *testing.T) {
	logs, restore := logtest.Capture()
	t.Cleanup(restore)
	dir, lockPath, trust, prevRaw, _ := recoveryFixture(t)
	locks, err := LoadLocks(lockPath)
	if err != nil {
		t.Fatal(err)
	}
	r := newTestRuntime(t)
	r.SetLockPath(lockPath)
	r.SetBootRecovery(true)
	if err := r.LoadDirWithPolicy(context.Background(), dir, trust, locks); err != nil {
		t.Fatalf("boot recovery failed: %v", err)
	}
	status := r.Status()
	if len(status.Modules) != 1 || status.Modules[0].Version != "0.1.0" {
		t.Fatalf("recovered module = %+v, want the previous version", status.Modules)
	}
	if len(status.Recoveries) != 1 || status.Recoveries[0].ID != "fixture" ||
		status.Recoveries[0].Archive != "fixture.mvplugin" || status.Recoveries[0].Version != "0.1.0" {
		t.Fatalf("status recoveries = %+v", status.Recoveries)
	}
	if !strings.Contains(logs.String(), "recovered fixture.mvplugin") {
		t.Fatalf("recovery was not logged prominently: %q", logs.String())
	}
	active, err := os.ReadFile(filepath.Join(dir, "fixture.mvplugin"))
	if err != nil || string(active) != string(prevRaw) {
		t.Fatalf("active archive was not replaced with the verified previous bytes: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, "fixture.mvplugin.prev")); !os.IsNotExist(err) {
		t.Fatalf("previous archive survived the committed recovery: %v", err)
	}
	committed, err := LoadLocks(lockPath)
	if err != nil {
		t.Fatal(err)
	}
	if err := committed.Check("fixture.mvplugin", pluginHash(prevRaw)); err != nil {
		t.Fatalf("recovery did not commit the new pin: %v", err)
	}
	state, ok := committed.Install("fixture")
	if !ok || state.Version != "0.1.0" || state.Previous != nil {
		t.Fatalf("recovery install state = %+v, want the healed version without Previous", state)
	}
	// A second boot loads the healed archive normally, with no new recovery.
	r2 := newTestRuntime(t)
	r2.SetLockPath(lockPath)
	r2.SetBootRecovery(true)
	if err := r2.LoadDirWithPolicy(context.Background(), dir, trust, committed); err != nil {
		t.Fatalf("second boot after recovery: %v", err)
	}
	if len(r2.Status().Recoveries) != 0 {
		t.Fatal("the healed archive triggered a second recovery")
	}
}

// TestBootRecoveryDisabledFailsClosed is the disabled arm: the operator
// inspecting a tampered archive gets a failed boot, and nothing on disk
// changes.
func TestBootRecoveryDisabledFailsClosed(t *testing.T) {
	dir, lockPath, trust, prevRaw, activeRaw := recoveryFixture(t)
	locks, err := LoadLocks(lockPath)
	if err != nil {
		t.Fatal(err)
	}
	r := newTestRuntime(t)
	r.SetLockPath(lockPath)
	r.SetBootRecovery(false)
	err = r.LoadDirWithPolicy(context.Background(), dir, trust, locks)
	if err == nil || !strings.Contains(err.Error(), "plugin_boot_recovery") {
		t.Fatalf("disabled recovery boot = %v, want the fail-closed refusal", err)
	}
	if r.Enabled() {
		t.Fatal("a failed boot loaded plugins")
	}
	active, err := os.ReadFile(filepath.Join(dir, "fixture.mvplugin"))
	if err != nil || string(active) != string(activeRaw[:len(activeRaw)-10]) {
		t.Fatal("disabled recovery mutated the active archive")
	}
	prev, err := os.ReadFile(filepath.Join(dir, "fixture.mvplugin.prev"))
	if err != nil || string(prev) != string(prevRaw) {
		t.Fatal("disabled recovery mutated the previous archive")
	}
	committed, err := LoadLocks(lockPath)
	if err != nil {
		t.Fatal(err)
	}
	if err := committed.Check("fixture.mvplugin", pluginHash(activeRaw)); err != nil {
		t.Fatal("disabled recovery mutated the lock file")
	}
}

// TestBootRecoveryRequiresVerifiedPrev proves the healing source must pass
// the full verification chain: an unsigned previous archive under a
// configured trust store fails boot instead of healing.
func TestBootRecoveryRequiresVerifiedPrev(t *testing.T) {
	dir, lockPath, trust, _, activeRaw := recoveryFixture(t)
	// Replace the signed previous archive with an unsigned one carrying the
	// same id and version, and restore the corrupted active archive so boot
	// still needs recovery.
	unsigned := writeRuntimeArchive(t, dir, "fixture", "0.1.0", fixtureModule(), []string{"log"}, "", nil)
	if err := os.Rename(filepath.Join(dir, "fixture.mvplugin"), filepath.Join(dir, "fixture.mvplugin.prev")); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "fixture.mvplugin"), activeRaw[:len(activeRaw)-10], 0o600); err != nil {
		t.Fatal(err)
	}
	locks, err := LoadLocks(lockPath)
	if err != nil {
		t.Fatal(err)
	}
	state, _ := locks.Install("fixture")
	state.Previous.ArchiveSHA256 = pluginHash(unsigned)
	if err := locks.SetInstall("fixture", state); err != nil {
		t.Fatal(err)
	}
	if err := locks.Save(lockPath); err != nil {
		t.Fatal(err)
	}
	r := newTestRuntime(t)
	r.SetLockPath(lockPath)
	r.SetBootRecovery(true)
	err = r.LoadDirWithPolicy(context.Background(), dir, trust, locks)
	if err == nil || !strings.Contains(err.Error(), "recovery failed") {
		t.Fatalf("unsigned previous archive boot = %v, want the verification refusal", err)
	}
}

// TestBootRecoveryRefusesFutureFloorPrev is the GAP3 floor row at the boot
// recovery boundary: a fully signed, digest-matched previous archive whose
// min_millivolt floor is above the running version never heals the invalid
// active archive. Deleting the floor check inside verifyStoredPackage ships
// green without this row.
func TestBootRecoveryRefusesFutureFloorPrev(t *testing.T) {
	dir, lockPath, trust, _, activeRaw := recoveryFixture(t)
	pub, key, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	// Trust the new signer too, so the refusal is the floor, not the signature.
	trustPath := writeTrust(t, dir, "fixture-signer", pub)
	trust, err = LoadTrust(trustPath)
	if err != nil {
		t.Fatal(err)
	}
	future := signedArchiveBytesWithFloor(t, "fixture", "0.1.0", fixtureFutureFloor, fixtureModule(), key, "fixture-signer")
	if err := os.WriteFile(filepath.Join(dir, "fixture.mvplugin.prev"), future, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "fixture.mvplugin"), activeRaw[:len(activeRaw)-10], 0o600); err != nil {
		t.Fatal(err)
	}
	locks, err := LoadLocks(lockPath)
	if err != nil {
		t.Fatal(err)
	}
	state, _ := locks.Install("fixture")
	state.Previous.ArchiveSHA256 = pluginHash(future)
	if err := locks.SetInstall("fixture", state); err != nil {
		t.Fatal(err)
	}
	if err := locks.Save(lockPath); err != nil {
		t.Fatal(err)
	}
	r := newTestRuntime(t)
	r.SetLockPath(lockPath)
	r.SetBootRecovery(true)
	err = r.LoadDirWithPolicy(context.Background(), dir, trust, locks)
	if err == nil || !strings.Contains(err.Error(), "requires millivolt") {
		t.Fatalf("future-floor previous archive healed the boot: %v", err)
	}
	active, err := os.ReadFile(filepath.Join(dir, "fixture.mvplugin"))
	if err != nil || string(active) != string(activeRaw[:len(activeRaw)-10]) {
		t.Fatal("the floor refusal mutated the active archive")
	}
}

// TestBootRecoveryCleanupFailureIsAWarning is the GAP9 failure-injection
// row for the post-commit cleanup policy (R1-35): once a mutation has
// committed, a failed removal of a leftover is a logged warning, never a
// mutation error. The injection is deterministic and non-root at the shared
// cleanupAfterCommit owner: a non-empty directory leftover makes os.Remove
// fail with ENOTEMPTY, and a missing leftover is already clean. The
// end-to-end recovery injection this test used (read-only plugin dir plus a
// symlinked active archive into a writable sibling) relied on the archive
// write FOLLOWING the planted link; R3-C1 closed that channel. Under the
// no-follow rename-over the archive write and the cleanup need the same
// plugin-dir write permission, so no deterministic non-root setup can let
// the recovery commit succeed while the cleanup fails (the GAP9
// shared-permission argument, R2-C11). The owner-level injection covers both
// call sites (Uninstall and recoverArchive) through the one policy owner;
// TestPostCommitCleanupHasOneOwner pins the routing.
func TestBootRecoveryCleanupFailureIsAWarning(t *testing.T) {
	logs, restore := logtest.Capture()
	t.Cleanup(restore)
	dir := t.TempDir()
	leftover := filepath.Join(dir, "fixture.mvplugin.prev")
	if err := os.Mkdir(leftover, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(leftover, "child"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	cleanupAfterCommit(leftover, "plugins: recovered fixture.mvplugin but removing the previous archive failed")
	out := logs.String()
	if !strings.Contains(out, "removing the previous archive failed") {
		t.Fatalf("cleanup failure was not logged as a warning: %q", out)
	}
	if _, err := os.Stat(leftover); err != nil {
		t.Fatalf("the warning path removed the leftover: %v", err)
	}
	// A missing leftover is already clean: no warning, no error channel.
	cleanupAfterCommit(filepath.Join(dir, "absent"), "plugins: uninstalled fixture but removing staged file absent failed")
	if strings.Contains(logs.String(), "removing staged file absent failed") {
		t.Fatalf("a missing leftover logged a warning: %q", logs.String())
	}
}

// TestBootRecoveryRequiresLockFile proves recovery never invents state: with
// no configured lock file the invalid archive fails boot.
func TestBootRecoveryRequiresLockFile(t *testing.T) {
	dir, lockPath, trust, _, _ := recoveryFixture(t)
	locks, err := LoadLocks(lockPath)
	if err != nil {
		t.Fatal(err)
	}
	r := newTestRuntime(t)
	r.SetBootRecovery(true)
	err = r.LoadDirWithPolicy(context.Background(), dir, trust, locks)
	if err == nil || !strings.Contains(err.Error(), "recovery requires a configured lock file") {
		t.Fatalf("recovery without a lock path = %v, want the refusal", err)
	}
}

// TestBootRecoveryCommitFailureRemovesCreatedFile is the R2-C9 regression,
// unreadable-active arm: recovery wrote the previous bytes over an active
// archive it could not read, so there are no current bytes to restore. A
// failed lock commit must remove the file it just created, exactly like
// restoreArchive's had=false contract, instead of leaving it behind.
func TestBootRecoveryCommitFailureRemovesCreatedFile(t *testing.T) {
	dir, lockPath, trust, prevRaw, _ := recoveryFixture(t)
	if err := os.Chmod(filepath.Join(dir, "fixture.mvplugin"), 0o000); err != nil {
		t.Fatal(err)
	}
	locks, err := LoadLocks(lockPath)
	if err != nil {
		t.Fatal(err)
	}
	// Relocate the lock document, then make its directory read-only: the
	// archive write lands in the writable plugin dir, the lock commit fails.
	lockDir := t.TempDir()
	movedLock := filepath.Join(lockDir, "plugins.lock.json")
	if err := locks.Save(movedLock); err != nil {
		t.Fatal(err)
	}
	refuseCommitByPermissions(t, lockDir)
	r := newTestRuntime(t)
	r.SetLockPath(movedLock)
	r.SetBootRecovery(true)
	if err := r.LoadDirWithPolicy(context.Background(), dir, trust, locks); err == nil {
		t.Fatal("expected the lock commit failure")
	}
	if _, err := os.Lstat(filepath.Join(dir, "fixture.mvplugin")); !os.IsNotExist(err) {
		t.Fatalf("created archive survived the failed commit: %v", err)
	}
	prev, err := os.ReadFile(filepath.Join(dir, "fixture.mvplugin.prev"))
	if err != nil || string(prev) != string(prevRaw) {
		t.Fatalf("previous archive touched by the failed commit: %v", err)
	}
}

// TestBootRecoveryCommitFailureNamesRestoreFailure is the R2-C9 double-fault
// naming pin: every restore failure after a failed commit is logged AND named
// in the returned error through the one commitFailure owner, and a clean
// restore surfaces the bare commit error. The end-to-end injection this test
// used (read-only plugin dir plus a symlinked active archive into a writable
// sibling with an unreadable target) relied on the archive write FOLLOWING
// the planted link; R3-C1 closed that channel. Under the no-follow rename-over
// the archive write and the restore need the same plugin-dir write permission,
// so no deterministic non-root setup can let the write land while the restore
// fails (GAP9 class, R2-C11). The naming contract is pinned at the shared
// surfacing owner every failed-commit restore routes through; the single-fault
// end-to-end arms stay in TestBootRecoveryCommitFailureRemovesCreatedFile and
// the update/rollback/uninstall restore rows, and the R2-C9 routing is pinned
// by the commit-failure call sites themselves.
func TestBootRecoveryCommitFailureNamesRestoreFailure(t *testing.T) {
	logs, restore := logtest.Capture()
	t.Cleanup(restore)
	commitErr := errors.New("lock commit failed")
	first := errors.New("restore of fixture.mvplugin failed")
	second := errors.New("restore of fixture.mvplugin.prev failed")
	err := commitFailure(commitErr, first, second)
	if err == nil || !strings.Contains(err.Error(), "restore failed") ||
		!strings.Contains(err.Error(), first.Error()) || !strings.Contains(err.Error(), second.Error()) {
		t.Fatalf("double fault = %v, want every restore failure named in the error", err)
	}
	if !errors.Is(err, commitErr) {
		t.Fatalf("double fault lost the primary commit error: %v", err)
	}
	out := logs.String()
	if !strings.Contains(out, first.Error()) || !strings.Contains(out, second.Error()) {
		t.Fatalf("double fault did not log every restore failure: %q", out)
	}
	if got := commitFailure(commitErr, nil); !errors.Is(got, commitErr) || strings.Contains(got.Error(), "restore failed") {
		t.Fatalf("clean restore = %v, want the bare commit error without the wrap", got)
	}
}
