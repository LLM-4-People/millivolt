package plugins

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/LLM-4-People/millivolt/internal/logging/logtest"
)

// H2 boot reconciliation regressions. A crash between an install's archive
// write and its lock commit (or an operator placing a verified archive directly
// in plugin_dir) leaves an active archive with no install record: boot loaded
// it, but update/rollback/uninstall refused it as not installed. A crash inside
// an uninstall leaves private staging entries behind. Boot now adopts the
// verified record-less archive into the lock after the full static boot policy,
// and sweeps uninstall staging before the scan so restored archives load on
// the same boot. The W1-W7 crash windows are constructed as file states, never
// by killing a process.

// bootPlaceArchive writes one unsigned development archive directly into the
// plugin directory without any install record: the documented boot placement
// and the W1 install-crash state.
func bootPlaceArchive(t *testing.T, dir, id, version string) []byte {
	t.Helper()
	return writeRuntimeArchive(t, dir, id, version, fixtureModule(), []string{"log"}, "", nil)
}

// requireNoStagingEntries fails when any uninstall staging entry survived.
func requireNoStagingEntries(t *testing.T, dir string) {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		if strings.Contains(entry.Name(), "-uninstall-") {
			t.Fatalf("staging entry survived boot: %s", entry.Name())
		}
	}
}

// TestBootAdoptsVerifiedRecordlessArchive is W1: the archive is present, the
// lock has no record, and boot loads it. Adoption writes the pin and the
// install record (source "boot", adoption-time installed_at) after the same
// static policy boot already applied, and never rewrites the archive bytes.
func TestBootAdoptsVerifiedRecordlessArchive(t *testing.T) {
	logs, restore := logtest.Capture()
	t.Cleanup(restore)
	dir := t.TempDir()
	lockPath := filepath.Join(t.TempDir(), "plugins.lock.json")
	raw := bootPlaceArchive(t, dir, "fixture", "0.1.0")

	locks, err := LoadLocks(lockPath)
	if err != nil {
		t.Fatal(err)
	}
	r := newTestRuntime(t)
	r.SetLockPath(lockPath)
	if err := r.LoadDirWithPolicy(context.Background(), dir, devTrust(t), locks); err != nil {
		t.Fatalf("boot with a record-less verified archive: %v", err)
	}
	if !r.Enabled() {
		t.Fatal("the verified archive did not load")
	}
	active, err := os.ReadFile(filepath.Join(dir, "fixture.mvplugin"))
	if err != nil || string(active) != string(raw) {
		t.Fatalf("adoption rewrote the archive bytes: %v", err)
	}
	committed, err := LoadLocks(lockPath)
	if err != nil {
		t.Fatal(err)
	}
	if err := committed.Check("fixture.mvplugin", pluginHash(raw)); err != nil {
		t.Fatalf("adoption did not commit the archive pin: %v", err)
	}
	state, ok := committed.Install("fixture")
	if !ok {
		t.Fatal("adoption did not record the install: uninstall/update/rollback would refuse it")
	}
	if state.Version != "0.1.0" || state.Archive != "fixture.mvplugin" || state.Source != "boot" ||
		state.ResolvedVersion != "0.1.0" || state.ArchiveSHA256 != pluginHash(raw) || state.Previous != nil {
		t.Fatalf("adopted install state = %+v", state)
	}
	if _, err := time.Parse(time.RFC3339, state.InstalledAt); err != nil {
		t.Fatalf("adopted installed_at = %q: %v", state.InstalledAt, err)
	}
	if !strings.Contains(logs.String(), "adopted") || !strings.Contains(logs.String(), "fixture.mvplugin") {
		t.Fatalf("adoption was not logged prominently: %q", logs.String())
	}
}

// TestBootAdoptionIsIdempotentAndPreservesUnrelatedEntries: a second boot finds
// the committed record and never overwrites it (the lock document stays
// byte-identical), and unrelated pins and install records survive adoption.
func TestBootAdoptionIsIdempotentAndPreservesUnrelatedEntries(t *testing.T) {
	dir := t.TempDir()
	lockPath := filepath.Join(t.TempDir(), "plugins.lock.json")
	seed := &Locks{Pins: map[string]string{}, Installs: map[string]InstallState{}}
	if err := seed.SetPin("other.mvplugin", strings.Repeat("b", 64)); err != nil {
		t.Fatal(err)
	}
	if err := seed.SetPin("legacy.wasm", strings.Repeat("c", 64)); err != nil {
		t.Fatal(err)
	}
	if err := seed.SetInstall("other", stampInstallState(InstallState{
		Version: "0.9.0", Archive: "other.mvplugin", Source: "local",
		ResolvedVersion: "0.9.0", ArchiveSHA256: strings.Repeat("b", 64),
	})); err != nil {
		t.Fatal(err)
	}
	if err := seed.Save(lockPath); err != nil {
		t.Fatal(err)
	}
	bootPlaceArchive(t, dir, "fixture", "0.1.0")

	boot := func() *Locks {
		locks, err := LoadLocks(lockPath)
		if err != nil {
			t.Fatal(err)
		}
		r := newTestRuntime(t)
		r.SetLockPath(lockPath)
		if err := r.LoadDirWithPolicy(context.Background(), dir, devTrust(t), locks); err != nil {
			t.Fatalf("boot: %v", err)
		}
		if !r.Enabled() {
			t.Fatal("the verified archive did not load")
		}
		committed, err := LoadLocks(lockPath)
		if err != nil {
			t.Fatal(err)
		}
		return committed
	}
	first := boot()
	if _, ok := first.Install("fixture"); !ok {
		t.Fatal("first boot did not adopt the record-less archive")
	}
	afterFirst, err := os.ReadFile(lockPath)
	if err != nil {
		t.Fatal(err)
	}
	second := boot()
	afterSecond, err := os.ReadFile(lockPath)
	if err != nil {
		t.Fatal(err)
	}
	if string(afterFirst) != string(afterSecond) {
		t.Fatal("the second boot rewrote the committed lock document")
	}
	for _, committed := range []*Locks{first, second} {
		other, ok := committed.Install("other")
		if !ok || other.Version != "0.9.0" || other.Source != "local" {
			t.Fatalf("unrelated install record lost: %+v", other)
		}
		if committed.Pins["other.mvplugin"] != strings.Repeat("b", 64) ||
			committed.Pins["legacy.wasm"] != strings.Repeat("c", 64) {
			t.Fatalf("unrelated pins lost: %+v", committed.Pins)
		}
	}
}

// TestBootAdoptedArchiveUninstalls: after adoption the first uninstall sees a
// record, so Uninstall needs no record-less branch: it removes the archive,
// the install record and the pin.
func TestBootAdoptedArchiveUninstalls(t *testing.T) {
	dir := t.TempDir()
	lockPath := filepath.Join(t.TempDir(), "plugins.lock.json")
	bootPlaceArchive(t, dir, "fixture", "0.1.0")
	locks, err := LoadLocks(lockPath)
	if err != nil {
		t.Fatal(err)
	}
	r := newTestRuntime(t)
	r.SetLockPath(lockPath)
	if err := r.LoadDirWithPolicy(context.Background(), dir, devTrust(t), locks); err != nil {
		t.Fatal(err)
	}
	if err := Uninstall(dir, lockPath, "fixture"); err != nil {
		t.Fatalf("uninstall of the adopted archive: %v", err)
	}
	if _, err := os.Lstat(filepath.Join(dir, "fixture.mvplugin")); !os.IsNotExist(err) {
		t.Fatalf("archive survived uninstall: %v", err)
	}
	committed, err := LoadLocks(lockPath)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := committed.Install("fixture"); ok {
		t.Fatal("install record survived uninstall")
	}
	if _, ok := committed.Pins["fixture.mvplugin"]; ok {
		t.Fatal("pin survived uninstall")
	}
}

// TestBootAdoptedArchiveUpdatesAndRollsBack: update and rollback consult the
// managed install record, and adoption gives a boot-placed signed archive one.
func TestBootAdoptedArchiveUpdatesAndRollsBack(t *testing.T) {
	_, key, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	lockPath := filepath.Join(t.TempDir(), "plugins.lock.json")
	writeRuntimeArchive(t, dir, "fixture", "0.1.0", fixtureModule(), []string{"emit_metric"}, "release", key)
	trust := trustedTestTrust(t, key)
	locks, err := LoadLocks(lockPath)
	if err != nil {
		t.Fatal(err)
	}
	r := newTestRuntime(t)
	r.SetLockPath(lockPath)
	if err := r.LoadDirWithPolicy(context.Background(), dir, trust, locks); err != nil {
		t.Fatal(err)
	}
	report, err := Update(context.Background(),
		UpdateRequest{ID: "fixture", Source: "github:owner/repo@latest"},
		dir, lockPath, trust, fakeSource{fetched: fetchedArchive(t, "fixture", "0.2.0", key)})
	if err != nil {
		t.Fatalf("update of the adopted archive: %v", err)
	}
	if report.FromVersion != "0.1.0" || report.ToVersion != "0.2.0" {
		t.Fatalf("update report = %+v", report)
	}
	rollback, err := Rollback(dir, lockPath, "fixture", trust)
	if err != nil {
		t.Fatalf("rollback of the adopted archive: %v", err)
	}
	if rollback.Version != "0.1.0" {
		t.Fatalf("rollback report = %+v", rollback)
	}
}

// TestBootAdoptionFailsClosedOnLockWriteFailure is W2: the same record-less
// archive with an unwritable lock parent fails boot instead of loading an
// unrecorded archive. The archive bytes stay untouched and no record appears.
func TestBootAdoptionFailsClosedOnLockWriteFailure(t *testing.T) {
	dir := t.TempDir()
	lockDir := t.TempDir()
	lockPath := filepath.Join(lockDir, "plugins.lock.json")
	raw := bootPlaceArchive(t, dir, "fixture", "0.1.0")
	refuseCommitByPermissions(t, lockDir)
	locks, err := LoadLocks(lockPath)
	if err != nil {
		t.Fatal(err)
	}
	r := newTestRuntime(t)
	r.SetLockPath(lockPath)
	if err := r.LoadDirWithPolicy(context.Background(), dir, devTrust(t), locks); err == nil {
		t.Fatal("boot loaded an archive whose install record could not commit")
	}
	if r.Enabled() {
		t.Fatal("a failed adoption loaded plugins")
	}
	active, err := os.ReadFile(filepath.Join(dir, "fixture.mvplugin"))
	if err != nil || string(active) != string(raw) {
		t.Fatalf("the failed adoption touched the archive: %v", err)
	}
	if _, err := os.Lstat(lockPath); !os.IsNotExist(err) {
		t.Fatalf("a lock document appeared despite the failed commit: %v", err)
	}
}

// stagedUninstallFixture installs one signed archive, updates it so a verified
// previous archive and a recorded Previous state exist, and returns the active
// and previous bytes. The caller then constructs the crash window by renaming
// the live files into private staging names.
func stagedUninstallFixture(t *testing.T) (dir, lockPath string, trust *Trust, activeRaw, prevRaw []byte) {
	t.Helper()
	_, key, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	dir = t.TempDir()
	lockPath = filepath.Join(t.TempDir(), "plugins.lock.json")
	trust = trustedTestTrust(t, key)
	installFixture(t, dir, lockPath, key, "fixture", "0.1.0")
	prevRaw, err = os.ReadFile(filepath.Join(dir, "fixture.mvplugin"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := Update(context.Background(),
		UpdateRequest{ID: "fixture", Source: "github:owner/repo@latest"},
		dir, lockPath, trust, fakeSource{fetched: fetchedArchive(t, "fixture", "0.2.0", key)}); err != nil {
		t.Fatal(err)
	}
	activeRaw, err = os.ReadFile(filepath.Join(dir, "fixture.mvplugin"))
	if err != nil {
		t.Fatal(err)
	}
	return dir, lockPath, trust, activeRaw, prevRaw
}

func stageFile(t *testing.T, dir, name, staged string) {
	t.Helper()
	if err := os.Rename(filepath.Join(dir, name), filepath.Join(dir, staged)); err != nil {
		t.Fatal(err)
	}
}

// TestBootSweepRestoresPreCommitUninstallStaging is W3: the uninstall staged
// both archives but crashed before the lock commit, so the record still names
// them. Boot renames both back before the scan, loads the active archive, and
// leaves no staging entry.
func TestBootSweepRestoresPreCommitUninstallStaging(t *testing.T) {
	dir, lockPath, trust, activeRaw, prevRaw := stagedUninstallFixture(t)
	stageFile(t, dir, "fixture.mvplugin", ".fixture.mvplugin-uninstall-111")
	stageFile(t, dir, "fixture.mvplugin.prev", ".fixture.mvplugin.prev-uninstall-222")
	locks, err := LoadLocks(lockPath)
	if err != nil {
		t.Fatal(err)
	}
	r := newTestRuntime(t)
	r.SetLockPath(lockPath)
	if err := r.LoadDirWithPolicy(context.Background(), dir, trust, locks); err != nil {
		t.Fatalf("boot after a pre-commit uninstall crash: %v", err)
	}
	status := r.Status()
	if len(status.Modules) != 1 || status.Modules[0].Version != "0.2.0" {
		t.Fatalf("restored active archive did not load: %+v", status.Modules)
	}
	active, err := os.ReadFile(filepath.Join(dir, "fixture.mvplugin"))
	if err != nil || string(active) != string(activeRaw) {
		t.Fatalf("active archive not restored byte-identical: %v", err)
	}
	prev, err := os.ReadFile(filepath.Join(dir, "fixture.mvplugin.prev"))
	if err != nil || string(prev) != string(prevRaw) {
		t.Fatalf("previous archive not restored byte-identical: %v", err)
	}
	requireNoStagingEntries(t, dir)
}

// TestBootSweepDeletesPostCommitUninstallStaging is W4: the uninstall committed
// (record and pin removed) but crashed before the staging cleanup. Boot removes
// the staging entries, loads zero modules, and never writes the lock.
func TestBootSweepDeletesPostCommitUninstallStaging(t *testing.T) {
	dir := t.TempDir()
	lockPath := filepath.Join(t.TempDir(), "plugins.lock.json")
	src := writeSourceArchive(t, "fixture", signedArchiveBytes(t, "fixture", "0.1.0", nil, ""))
	if _, err := InstallFile(src, dir, lockPath, devTrust(t), true); err != nil {
		t.Fatal(err)
	}
	stageFile(t, dir, "fixture.mvplugin", ".fixture.mvplugin-uninstall-333")
	locks, err := LoadLocks(lockPath)
	if err != nil {
		t.Fatal(err)
	}
	locks.RemoveInstall("fixture")
	locks.RemovePin("fixture.mvplugin")
	if err := locks.Save(lockPath); err != nil {
		t.Fatal(err)
	}
	before, err := os.ReadFile(lockPath)
	if err != nil {
		t.Fatal(err)
	}
	loaded, err := LoadLocks(lockPath)
	if err != nil {
		t.Fatal(err)
	}
	r := newTestRuntime(t)
	r.SetLockPath(lockPath)
	if err := r.LoadDirWithPolicy(context.Background(), dir, devTrust(t), loaded); err != nil {
		t.Fatalf("boot after a post-commit uninstall crash: %v", err)
	}
	if r.Enabled() {
		t.Fatal("the uninstalled plugin loaded again")
	}
	requireNoStagingEntries(t, dir)
	after, err := os.ReadFile(lockPath)
	if err != nil || string(before) != string(after) {
		t.Fatalf("the sweep wrote the lock document: %v", err)
	}
}

// TestBootSweepRestoresMidStageActive is W5: only the active archive is staged
// (the previous one is still in place) and the record names both. Boot restores
// the active archive and leaves the previous one untouched.
func TestBootSweepRestoresMidStageActive(t *testing.T) {
	dir, lockPath, trust, activeRaw, prevRaw := stagedUninstallFixture(t)
	stageFile(t, dir, "fixture.mvplugin", ".fixture.mvplugin-uninstall-444")
	locks, err := LoadLocks(lockPath)
	if err != nil {
		t.Fatal(err)
	}
	r := newTestRuntime(t)
	r.SetLockPath(lockPath)
	if err := r.LoadDirWithPolicy(context.Background(), dir, trust, locks); err != nil {
		t.Fatalf("boot after a mid-stage uninstall crash: %v", err)
	}
	if len(r.Status().Modules) != 1 {
		t.Fatalf("restored active archive did not load: %+v", r.Status().Modules)
	}
	active, err := os.ReadFile(filepath.Join(dir, "fixture.mvplugin"))
	if err != nil || string(active) != string(activeRaw) {
		t.Fatalf("active archive not restored: %v", err)
	}
	prev, err := os.ReadFile(filepath.Join(dir, "fixture.mvplugin.prev"))
	if err != nil || string(prev) != string(prevRaw) {
		t.Fatalf("the in-place previous archive was touched: %v", err)
	}
	requireNoStagingEntries(t, dir)
}

// TestBootSweepDeletesEmptyStagingWithOriginalPresent is W6: a staging entry
// whose original is still in place is debris, never a restore source. Boot
// deletes the empty staged file, keeps the live archive byte-identical, and
// never writes the lock.
func TestBootSweepDeletesEmptyStagingWithOriginalPresent(t *testing.T) {
	dir := t.TempDir()
	lockPath := filepath.Join(t.TempDir(), "plugins.lock.json")
	raw := bootPlaceArchive(t, dir, "fixture", "0.1.0")
	locks, err := LoadLocks(lockPath)
	if err != nil {
		t.Fatal(err)
	}
	r := newTestRuntime(t)
	r.SetLockPath(lockPath)
	if err := r.LoadDirWithPolicy(context.Background(), dir, devTrust(t), locks); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, ".fixture.mvplugin-uninstall-555"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	before, err := os.ReadFile(lockPath)
	if err != nil {
		t.Fatal(err)
	}
	loaded, err := LoadLocks(lockPath)
	if err != nil {
		t.Fatal(err)
	}
	r2 := newTestRuntime(t)
	r2.SetLockPath(lockPath)
	if err := r2.LoadDirWithPolicy(context.Background(), dir, devTrust(t), loaded); err != nil {
		t.Fatalf("boot with an empty staging entry beside the live archive: %v", err)
	}
	if !r2.Enabled() {
		t.Fatal("the live archive did not load")
	}
	active, err := os.ReadFile(filepath.Join(dir, "fixture.mvplugin"))
	if err != nil || string(active) != string(raw) {
		t.Fatalf("the live archive was touched by the sweep: %v", err)
	}
	requireNoStagingEntries(t, dir)
	after, err := os.ReadFile(lockPath)
	if err != nil || string(before) != string(after) {
		t.Fatalf("the sweep wrote the lock document: %v", err)
	}
}

// TestBootRecordlessInvalidArchiveNeverAdopts is W7: adoption sits behind the
// full static boot policy, so a corrupt, unsigned-under-trust or pin-mismatched
// record-less archive fails boot exactly as before and no record is written.
func TestBootRecordlessInvalidArchiveNeverAdopts(t *testing.T) {
	t.Run("corrupt archive", func(t *testing.T) {
		dir := t.TempDir()
		lockPath := filepath.Join(t.TempDir(), "plugins.lock.json")
		raw := bootPlaceArchive(t, dir, "fixture", "0.1.0")
		if err := os.WriteFile(filepath.Join(dir, "fixture.mvplugin"), raw[:len(raw)-10], 0o600); err != nil {
			t.Fatal(err)
		}
		locks, err := LoadLocks(lockPath)
		if err != nil {
			t.Fatal(err)
		}
		r := newTestRuntime(t)
		r.SetLockPath(lockPath)
		if err := r.LoadDirWithPolicy(context.Background(), dir, devTrust(t), locks); err == nil {
			t.Fatal("a corrupt record-less archive booted")
		}
		if _, err := os.Lstat(lockPath); !os.IsNotExist(err) {
			t.Fatalf("the refused boot wrote a lock document: %v", err)
		}
	})
	t.Run("unsigned under configured trust", func(t *testing.T) {
		_, key, err := ed25519.GenerateKey(rand.Reader)
		if err != nil {
			t.Fatal(err)
		}
		dir := t.TempDir()
		lockPath := filepath.Join(t.TempDir(), "plugins.lock.json")
		bootPlaceArchive(t, dir, "fixture", "0.1.0")
		locks, err := LoadLocks(lockPath)
		if err != nil {
			t.Fatal(err)
		}
		r := newTestRuntime(t)
		r.SetLockPath(lockPath)
		if err := r.LoadDirWithPolicy(context.Background(), dir, trustedTestTrust(t, key), locks); err == nil {
			t.Fatal("an unsigned record-less archive booted under configured trust")
		}
		if _, err := os.Lstat(lockPath); !os.IsNotExist(err) {
			t.Fatalf("the refused boot wrote a lock document: %v", err)
		}
	})
	t.Run("pin mismatch without a record", func(t *testing.T) {
		dir := t.TempDir()
		lockPath := filepath.Join(t.TempDir(), "plugins.lock.json")
		bootPlaceArchive(t, dir, "fixture", "0.1.0")
		seed := &Locks{Pins: map[string]string{}, Installs: map[string]InstallState{}}
		if err := seed.SetPin("fixture.mvplugin", strings.Repeat("d", 64)); err != nil {
			t.Fatal(err)
		}
		if err := seed.Save(lockPath); err != nil {
			t.Fatal(err)
		}
		locks, err := LoadLocks(lockPath)
		if err != nil {
			t.Fatal(err)
		}
		r := newTestRuntime(t)
		r.SetLockPath(lockPath)
		if err := r.LoadDirWithPolicy(context.Background(), dir, devTrust(t), locks); err == nil {
			t.Fatal("a pin-mismatched record-less archive booted")
		}
		committed, err := LoadLocks(lockPath)
		if err != nil {
			t.Fatal(err)
		}
		if _, ok := committed.Install("fixture"); ok {
			t.Fatal("the refused boot adopted a pin-mismatched archive")
		}
		if committed.Pins["fixture.mvplugin"] != strings.Repeat("d", 64) {
			t.Fatal("the refused boot overwrote the committed pin")
		}
	})
}

// TestBootRecordlessWasmPairStillLoads pins the adoption skip: a legacy .wasm
// pair has no install record (InstallState.Validate requires the .mvplugin
// archive name), so boot loads it without writing any record, and Uninstall
// keeps refusing it honestly.
func TestBootRecordlessWasmPairStillLoads(t *testing.T) {
	dir := t.TempDir()
	lockPath := filepath.Join(t.TempDir(), "plugins.lock.json")
	writePlugin(t, dir, "legacy", fixtureModule(), []string{"log"})
	locks, err := LoadLocks(lockPath)
	if err != nil {
		t.Fatal(err)
	}
	r := newTestRuntime(t)
	r.SetLockPath(lockPath)
	if err := r.LoadDirWithPolicy(context.Background(), dir, devTrust(t), locks); err != nil {
		t.Fatalf("record-less .wasm pair boot: %v", err)
	}
	if !r.Enabled() {
		t.Fatal("the .wasm pair did not load")
	}
	if _, err := os.Lstat(lockPath); !os.IsNotExist(err) {
		t.Fatalf("boot wrote a lock document for a .wasm pair: %v", err)
	}
	if err := Uninstall(dir, lockPath, "legacy"); err == nil || !strings.Contains(err.Error(), "not installed") {
		t.Fatalf("uninstall of a record-less .wasm pair = %v, want the honest refusal", err)
	}
}

// TestBootSweepNeverFollowsStagingSymlinks: a staging-named symlink is left
// alone (never followed, never removed), and its target stays byte-identical.
func TestBootSweepNeverFollowsStagingSymlinks(t *testing.T) {
	dir := t.TempDir()
	lockPath := filepath.Join(t.TempDir(), "plugins.lock.json")
	victim := filepath.Join(t.TempDir(), "victim.mvplugin")
	if err := os.WriteFile(victim, []byte("victim bytes"), 0o600); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(dir, ".fixture.mvplugin-uninstall-777")
	if err := os.Symlink(victim, link); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	locks, err := LoadLocks(lockPath)
	if err != nil {
		t.Fatal(err)
	}
	r := newTestRuntime(t)
	r.SetLockPath(lockPath)
	if err := r.LoadDirWithPolicy(context.Background(), dir, devTrust(t), locks); err != nil {
		t.Fatalf("boot with a staging-named symlink: %v", err)
	}
	if info, err := os.Lstat(link); err != nil || info.Mode()&os.ModeSymlink == 0 {
		t.Fatalf("the staging-named symlink was removed or replaced: %v", err)
	}
	if raw, err := os.ReadFile(victim); err != nil || string(raw) != "victim bytes" {
		t.Fatalf("the symlink target was touched: %v", err)
	}
}

// TestBootSweepRestoreFailureFailsBoot: when the recorded original is absent
// but the rename back fails (read-only plugin directory), boot fails closed
// naming the staging entry, and nothing is deleted.
func TestBootSweepRestoreFailureFailsBoot(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("permission-based restore failure injection requires a non-root user")
	}
	dir := t.TempDir()
	lockPath := filepath.Join(t.TempDir(), "plugins.lock.json")
	src := writeSourceArchive(t, "fixture", signedArchiveBytes(t, "fixture", "0.1.0", nil, ""))
	if _, err := InstallFile(src, dir, lockPath, devTrust(t), true); err != nil {
		t.Fatal(err)
	}
	stageFile(t, dir, "fixture.mvplugin", ".fixture.mvplugin-uninstall-888")
	if err := os.Chmod(dir, 0o555); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(dir, 0o700) })
	locks, err := LoadLocks(lockPath)
	if err != nil {
		t.Fatal(err)
	}
	r := newTestRuntime(t)
	r.SetLockPath(lockPath)
	err = r.LoadDirWithPolicy(context.Background(), dir, devTrust(t), locks)
	if err == nil || !strings.Contains(err.Error(), ".fixture.mvplugin-uninstall-888") {
		t.Fatalf("restore failure boot = %v, want a failed boot naming the staging entry", err)
	}
	if _, err := os.Lstat(filepath.Join(dir, ".fixture.mvplugin-uninstall-888")); err != nil {
		t.Fatalf("the failed restore deleted the staging entry: %v", err)
	}
}

// TestBootSweepDeleteFailureIsAWarning: a post-commit staging entry that cannot
// be removed (read-only plugin directory) logs a warning and never fails boot,
// the shared post-commit cleanup policy.
func TestBootSweepDeleteFailureIsAWarning(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("permission-based delete failure injection requires a non-root user")
	}
	logs, restore := logtest.Capture()
	t.Cleanup(restore)
	dir := t.TempDir()
	lockPath := filepath.Join(t.TempDir(), "plugins.lock.json")
	if err := os.WriteFile(filepath.Join(dir, ".fixture.mvplugin-uninstall-999"), []byte("staged"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(dir, 0o555); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(dir, 0o700) })
	locks, err := LoadLocks(lockPath)
	if err != nil {
		t.Fatal(err)
	}
	r := newTestRuntime(t)
	r.SetLockPath(lockPath)
	if err := r.LoadDirWithPolicy(context.Background(), dir, devTrust(t), locks); err != nil {
		t.Fatalf("a failed staging cleanup failed boot: %v", err)
	}
	if !strings.Contains(logs.String(), "removing staged entry") {
		t.Fatalf("the failed cleanup was not logged as a warning: %q", logs.String())
	}
	if _, err := os.Lstat(filepath.Join(dir, ".fixture.mvplugin-uninstall-999")); err != nil {
		t.Fatalf("the warning path deleted the staging entry: %v", err)
	}
}

// TestBootSweepStagingCapRefusesAndDeletesNothing: cap+1 staging-named entries
// refuse the sweep with the named error before anything is deleted, and an
// unrelated entry plus a staging-named symlink stay untouched.
func TestBootSweepStagingCapRefusesAndDeletesNothing(t *testing.T) {
	dir := t.TempDir()
	lockPath := filepath.Join(t.TempDir(), "plugins.lock.json")
	var planted []string
	for i := 0; i <= maxUninstallStagingFiles; i++ {
		name := fmt.Sprintf(".fixture.mvplugin-uninstall-%d", i)
		if err := os.WriteFile(filepath.Join(dir, name), []byte("staged"), 0o600); err != nil {
			t.Fatal(err)
		}
		planted = append(planted, name)
	}
	keep := "unrelated.keep"
	if err := os.WriteFile(filepath.Join(dir, keep), []byte("keep"), 0o600); err != nil {
		t.Fatal(err)
	}
	planted = append(planted, keep)
	victim := filepath.Join(t.TempDir(), "victim.mvplugin")
	if err := os.WriteFile(victim, []byte("victim bytes"), 0o600); err != nil {
		t.Fatal(err)
	}
	link := ".fixture.mvplugin-uninstall-999999"
	if err := os.Symlink(victim, filepath.Join(dir, link)); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	planted = append(planted, link)
	locks, err := LoadLocks(lockPath)
	if err != nil {
		t.Fatal(err)
	}
	r := newTestRuntime(t)
	r.SetLockPath(lockPath)
	err = r.LoadDirWithPolicy(context.Background(), dir, devTrust(t), locks)
	if err == nil || !strings.Contains(err.Error(), fmt.Sprintf("more than %d uninstall staging entries", maxUninstallStagingFiles)) {
		t.Fatalf("cap+1 sweep = %v, want the named staging cap refusal", err)
	}
	for _, name := range planted {
		if _, err := os.Lstat(filepath.Join(dir, name)); err != nil {
			t.Fatalf("the refused sweep deleted %s: %v", name, err)
		}
	}
	if raw, err := os.ReadFile(victim); err != nil || string(raw) != "victim bytes" {
		t.Fatalf("the refused sweep touched the symlink target: %v", err)
	}
	if r.Enabled() {
		t.Fatal("the refused sweep loaded plugins")
	}
}

// TestUninstallStagingNameShape pins the staging matcher: only the exact
// .<id>.mvplugin(.prev)?-uninstall-<digits> shape composes from the format
// facts, an id containing the infix still parses, and look-alike names never
// match, so the sweep can never touch an entry it did not validate.
func TestUninstallStagingNameShape(t *testing.T) {
	for _, tc := range []struct {
		name string
		orig string
		ok   bool
	}{
		{".fixture.mvplugin-uninstall-123", "fixture.mvplugin", true},
		{".fixture.mvplugin.prev-uninstall-7", "fixture.mvplugin.prev", true},
		{".a-uninstall-b.mvplugin-uninstall-42", "a-uninstall-b.mvplugin", true},
		{".a.prev.mvplugin.prev-uninstall-1", "a.prev.mvplugin.prev", true},
		{"fixture.mvplugin-uninstall-123", "", false},
		{".fixture.mvplugin-uninstall-", "", false},
		{".fixture.mvplugin-uninstall-12x", "", false},
		{".fixture.mvplugin-uninstall-12.3", "", false},
		{".Fixture.mvplugin-uninstall-1", "", false},
		{".fixture.wasm-uninstall-1", "", false},
		{".fixture.mvplugin.prev-uninstall-1.extra", "", false},
		{".mvplugin-uninstall-1", "", false},
		{".fixture.mvplugin-uninstall", "", false},
		{"..fixture.mvplugin-uninstall-1", "", false},
	} {
		orig, ok := uninstallStagingOriginal(tc.name)
		if ok != tc.ok || orig != tc.orig {
			t.Errorf("uninstallStagingOriginal(%q) = %q, %v, want %q, %v", tc.name, orig, ok, tc.orig, tc.ok)
		}
	}
}
