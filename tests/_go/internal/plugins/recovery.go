package plugins

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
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

	lockPath = filepath.Join(dir, "plugins.lock.json")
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
	future := signedArchiveBytesWithFloor(t, "fixture", "0.1.0", fixtureFutureFloor, key, "fixture-signer")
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
// row for the post-commit cleanup policy (R1-35): once the recovery has
// committed, a failed removal of the previous archive is a logged warning,
// never a mutation error. The injection is deterministic and non-root: the
// plugin dir is read-only, the active archive is a symlink into a writable
// sibling (the atomic write resolves it), and the lock document lives in
// that sibling, so the commit succeeds while the cleanup's os.Remove of the
// regular previous file inside the read-only dir fails with EACCES.
func TestBootRecoveryCleanupFailureIsAWarning(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("permission-based cleanup failure injection requires a non-root user")
	}
	logs, restore := logtest.Capture()
	t.Cleanup(restore)
	dir, lockPath, trust, prevRaw, activeRaw := recoveryFixture(t)
	writable := t.TempDir()
	// Move the corrupted active bytes behind a symlink and relocate the lock
	// document, so every commit write lands in the writable sibling.
	if err := os.WriteFile(filepath.Join(writable, "fixture.mvplugin"), activeRaw[:len(activeRaw)-10], 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(dir, "fixture.mvplugin")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(writable, "fixture.mvplugin"), filepath.Join(dir, "fixture.mvplugin")); err != nil {
		t.Fatal(err)
	}
	locks, err := LoadLocks(lockPath)
	if err != nil {
		t.Fatal(err)
	}
	writableLock := filepath.Join(writable, "plugins.lock.json")
	if err := locks.Save(writableLock); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(dir, 0o555); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(dir, 0o700) })

	r := newTestRuntime(t)
	r.SetLockPath(writableLock)
	r.SetBootRecovery(true)
	if err := r.LoadDirWithPolicy(context.Background(), dir, trust, locks); err != nil {
		t.Fatalf("committed recovery turned the cleanup failure into an error: %v", err)
	}
	if !strings.Contains(logs.String(), "recovered fixture.mvplugin") {
		t.Fatalf("recovery was not logged: %q", logs.String())
	}
	if !strings.Contains(logs.String(), "removing the previous archive failed") {
		t.Fatalf("cleanup failure was not logged as a warning: %q", logs.String())
	}
	// The mutation committed: the healed bytes, the new pin and the recovery
	// event all landed, and the previous file survived the failed removal.
	healed, err := os.ReadFile(filepath.Join(writable, "fixture.mvplugin"))
	if err != nil || string(healed) != string(prevRaw) {
		t.Fatalf("active archive was not healed: %v", err)
	}
	survived, err := os.ReadFile(filepath.Join(dir, "fixture.mvplugin.prev"))
	if err != nil || string(survived) != string(prevRaw) {
		t.Fatalf("previous archive did not survive the failed cleanup: %v", err)
	}
	committed, err := LoadLocks(writableLock)
	if err != nil {
		t.Fatal(err)
	}
	if err := committed.Check("fixture.mvplugin", pluginHash(prevRaw)); err != nil {
		t.Fatalf("recovery did not commit the new pin: %v", err)
	}
	if recoveries := r.Status().Recoveries; len(recoveries) != 1 || recoveries[0].ID != "fixture" {
		t.Fatalf("status recoveries = %+v, want the committed recovery", recoveries)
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

// TestBootRecoveryCommitFailureNamesRestoreFailure is the R2-C9 regression,
// double-fault arm: the lock commit fails AND the restore fails. The returned
// error must name the restore failure (a half-restored directory is never a
// clean refusal), through the same restoreArchive/commitFailure owners every
// other mutation uses. The injection is deterministic and non-root: the
// plugin dir is read-only, the active archive is a symlink into a writable
// sibling with an unreadable target (the atomic write resolves the link and
// lands; the current read fails), and the lock document stays in the
// read-only dir, so both the commit and the created-file removal fail.
func TestBootRecoveryCommitFailureNamesRestoreFailure(t *testing.T) {
	dir, lockPath, trust, prevRaw, activeRaw := recoveryFixture(t)
	writable := t.TempDir()
	target := filepath.Join(writable, "fixture.mvplugin")
	if err := os.WriteFile(target, activeRaw[:len(activeRaw)-10], 0o000); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(dir, "fixture.mvplugin")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, filepath.Join(dir, "fixture.mvplugin")); err != nil {
		t.Fatal(err)
	}
	locks, err := LoadLocks(lockPath)
	if err != nil {
		t.Fatal(err)
	}
	refuseCommitByPermissions(t, dir)
	r := newTestRuntime(t)
	r.SetLockPath(lockPath)
	r.SetBootRecovery(true)
	err = r.LoadDirWithPolicy(context.Background(), dir, trust, locks)
	if err == nil || !strings.Contains(err.Error(), "restore failed") {
		t.Fatalf("double fault = %v, want the restore failure named in the error", err)
	}
	// The created bytes survived the failed removal: the half-restored state
	// is surfaced by the error, not hidden by a clean refusal. The atomic
	// write preserved the unreadable target's mode, so open it up to read.
	if err := os.Chmod(target, 0o600); err != nil {
		t.Fatal(err)
	}
	healed, readErr := os.ReadFile(target)
	if readErr != nil || string(healed) != string(prevRaw) {
		t.Fatalf("created archive bytes wrong after the double fault: %v", readErr)
	}
}
