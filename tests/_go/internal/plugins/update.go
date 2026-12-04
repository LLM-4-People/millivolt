package plugins

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

type fakeSource struct {
	fetched FetchedPlugin
	err     error
}

type barrierSource struct {
	fetched   FetchedPlugin
	err       error
	entered   chan<- struct{}
	release   <-chan struct{}
	proceeded chan<- struct{}
}

func (s barrierSource) Fetch(context.Context, string) (FetchedPlugin, error) {
	s.entered <- struct{}{}
	<-s.release
	if s.proceeded != nil {
		s.proceeded <- struct{}{}
	}
	return s.fetched, s.err
}

func waitForBarrier(t *testing.T, entered <-chan struct{}, count int, label string) {
	t.Helper()
	for i := 0; i < count; i++ {
		select {
		case <-entered:
		case <-time.After(3 * time.Second):
			t.Fatalf("%s barrier reached only %d/%d contenders", label, i, count)
		}
	}
}

func (f fakeSource) Fetch(context.Context, string) (FetchedPlugin, error) {
	return f.fetched, f.err
}

func trustedTestTrust(t *testing.T, key ed25519.PrivateKey) *Trust {
	t.Helper()
	pub := key.Public().(ed25519.PublicKey)
	trust, err := LoadTrust(writeTrust(t, t.TempDir(), "release", pub))
	if err != nil {
		t.Fatal(err)
	}
	return trust
}

// fetchedArchive builds one signed in-memory release the fake source serves.
// Raw is the single source of truth; the update flow parses it inside the fence.
func fetchedArchive(t *testing.T, id, version string, key ed25519.PrivateKey, capabilities ...string) FetchedPlugin {
	t.Helper()
	raw := signedArchiveBytes(t, id, version, key, "release", capabilities...)
	return FetchedPlugin{
		Raw:             raw,
		Source:          "github:owner/repo@" + version,
		ResolvedVersion: version,
	}
}

// installFixture installs one signed archive through the source installer so
// the committed state carries a GitHub source line, and returns the locks.
func installFixture(t *testing.T, dir, lockPath string, key ed25519.PrivateKey, id, version string) *Locks {
	t.Helper()
	fetched := fetchedArchive(t, id, version, key)
	if _, err := InstallSource(context.Background(), "github:owner/repo@"+version, dir, lockPath, trustedTestTrust(t, key), fakeSource{fetched: fetched}); err != nil {
		t.Fatal(err)
	}
	locks, err := LoadLocks(lockPath)
	if err != nil {
		t.Fatal(err)
	}
	return locks
}

// seedNearCapLock pads the lock document with one oversized-version install
// so it loads under the read cap but the next mutation's added bytes push its
// Save over the cap: a deterministic commit-stage failure after the archive
// writes, independent of file permissions.
func seedNearCapLock(t *testing.T, lockPath string, seed *Locks) {
	t.Helper()
	const target = maxLockBytes - 100
	digits := 1
	for attempt := 0; attempt < 8; attempt++ {
		state := InstallState{
			Version:         "0.0." + strings.Repeat("9", digits),
			Archive:         "other.mvplugin",
			Source:          "local",
			ResolvedVersion: "0.0.1",
			ArchiveSHA256:   strings.Repeat("a", 64),
			InstalledAt:     "2026-01-01T00:00:00Z",
		}
		if err := seed.SetInstall("other", state); err != nil {
			t.Fatal(err)
		}
		err := seed.Save(lockPath)
		if err == nil {
			info, statErr := os.Stat(lockPath)
			if statErr != nil {
				t.Fatal(statErr)
			}
			if info.Size() >= target {
				return
			}
			digits += int(target - info.Size())
			continue
		}
		if !strings.Contains(err.Error(), "exceeds") {
			t.Fatal(err)
		}
		digits -= 512
		if digits < 1 {
			t.Fatal("cannot seed a near-cap lock document")
		}
	}
	t.Fatal("near-cap lock seeding did not converge")
}

// refuseCommitByPermissions makes the lock directory read-only so the lock
// commit fails after the archive writes while every read still succeeds.
// Root bypasses directory permissions, so the injection skips there.
func refuseCommitByPermissions(t *testing.T, lockDir string) {
	t.Helper()
	if os.Geteuid() == 0 {
		t.Skip("permission-based commit failure injection requires a non-root user")
	}
	if err := os.Chmod(lockDir, 0o555); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(lockDir, 0o700) })
}

func TestUpdateStagesNewVersionAndRollback(t *testing.T) {
	_, key, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	lockPath := filepath.Join(t.TempDir(), "plugins.lock.json")
	installFixture(t, dir, lockPath, key, "fixture", "0.1.0")
	trust := trustedTestTrust(t, key)
	next := fetchedArchive(t, "fixture", "0.2.0", key)
	updateReport, err := Update(context.Background(), UpdateRequest{ID: "fixture", Source: "github:owner/repo@latest"}, dir, lockPath, trust, fakeSource{fetched: next})
	if err != nil {
		t.Fatal(err)
	}
	if updateReport.FromVersion != "0.1.0" || updateReport.ToVersion != "0.2.0" || !updateReport.RestartRequired {
		t.Fatalf("update report = %+v", updateReport)
	}
	updatedLocks, err := LoadLocks(lockPath)
	if err != nil {
		t.Fatal(err)
	}
	state, ok := updatedLocks.Install("fixture")
	if !ok || state.Version != "0.2.0" || state.Previous == nil || state.Previous.Version != "0.1.0" {
		t.Fatalf("state = %+v, %v", state, ok)
	}
	prevRaw, err := os.ReadFile(filepath.Join(dir, "fixture.mvplugin.prev"))
	if err != nil {
		t.Fatalf("previous archive missing: %v", err)
	}
	activeRaw, err := os.ReadFile(filepath.Join(dir, "fixture.mvplugin"))
	if err != nil || string(activeRaw) != string(next.Raw) {
		t.Fatalf("active archive is not the updated bytes: %v", err)
	}

	rollback, err := Rollback(dir, lockPath, "fixture", trust)
	if err != nil {
		t.Fatal(err)
	}
	if rollback.Version != "0.1.0" || !rollback.RestartRequired {
		t.Fatalf("rollback report = %+v", rollback)
	}
	after, err := LoadLocks(lockPath)
	if err != nil {
		t.Fatal(err)
	}
	state, ok = after.Install("fixture")
	if !ok || state.Version != "0.1.0" {
		t.Fatalf("state after rollback = %+v, %v", state, ok)
	}
	// Roll-forward preserved: the rolled-from version is the new previous,
	// fully verified, and a second rollback returns to it (R1-35).
	if state.Previous == nil || state.Previous.Version != "0.2.0" {
		t.Fatalf("rollback discarded the roll-forward state: %+v", state.Previous)
	}
	newPrev, err := os.ReadFile(filepath.Join(dir, "fixture.mvplugin.prev"))
	if err != nil || string(newPrev) != string(next.Raw) {
		t.Fatalf("previous archive is not the rolled-from bytes: %v", err)
	}
	forward, err := Rollback(dir, lockPath, "fixture", trust)
	if err != nil {
		t.Fatal(err)
	}
	if forward.Version != "0.2.0" {
		t.Fatalf("roll-forward version = %s, want 0.2.0", forward.Version)
	}
	if got, err := os.ReadFile(filepath.Join(dir, "fixture.mvplugin")); err != nil || string(got) != string(next.Raw) {
		t.Fatalf("roll-forward did not restore the active bytes: %v", err)
	}
	if got, err := os.ReadFile(filepath.Join(dir, "fixture.mvplugin.prev")); err != nil || string(got) != string(prevRaw) {
		t.Fatalf("roll-forward previous bytes wrong: %v", err)
	}
}

func TestUpdateRequiresCapabilityConfirmation(t *testing.T) {
	_, key, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	lockPath := filepath.Join(t.TempDir(), "plugins.lock.json")
	installFixture(t, dir, lockPath, key, "fixture", "0.1.0")
	trust := trustedTestTrust(t, key)
	grown := fetchedArchive(t, "fixture", "0.2.0", key, "emit_metric", "read:records")
	req := UpdateRequest{ID: "fixture", Source: "github:owner/repo@latest"}
	if _, err := Update(context.Background(), req, dir, lockPath, trust, fakeSource{fetched: grown}); err == nil || !strings.Contains(err.Error(), "capabilities") {
		t.Fatalf("capability growth accepted: %v", err)
	}
	req.ConfirmCapabilityChange = true
	report, err := Update(context.Background(), req, dir, lockPath, trust, fakeSource{fetched: grown})
	if err != nil {
		t.Fatalf("confirmed capability growth refused: %v", err)
	}
	if len(report.CapabilityChanges.Added) != 1 || report.CapabilityChanges.Added[0] != "read:records" {
		t.Fatalf("capability changes = %+v", report.CapabilityChanges)
	}
}

// TestUpdateRefusesTamperedCurrentArchive is the F1 regression (ported from
// the security sandbox with neutral fixtures): Update staged the on-disk
// active archive as the rollback source after an id-only check, so a
// file-write attacker's tampered bytes polluted the recorded previous digest
// and the rollback slot. Update now verifies the recorded active archive
// through the shared stored-package owner before any diff or staging.
func TestUpdateRefusesTamperedCurrentArchive(t *testing.T) {
	_, key, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	lockPath := filepath.Join(t.TempDir(), "plugins.lock.json")
	trust := trustedTestTrust(t, key)
	src := writeSourceArchive(t, "victim", signedArchiveBytes(t, "victim", "0.1.0", key, "release", capLog))
	if _, err := InstallFile(src, dir, lockPath, trust, false); err != nil {
		t.Fatal(err)
	}
	originalRaw, err := os.ReadFile(filepath.Join(dir, "victim.mvplugin"))
	if err != nil {
		t.Fatal(err)
	}
	committedBefore, err := os.ReadFile(lockPath)
	if err != nil {
		t.Fatal(err)
	}

	// Tamper the active archive: self-consistent, unsigned, different bytes.
	tamperedCode := fixtureModuleWith([]string{"mv_write_output"},
		handleBody(callImport(0, 0, len(fixtureResponse))),
		[]dataChunk{{Offset: 0, Bytes: fixtureResponse}})
	writeRuntimeArchive(t, dir, "victim", "0.1.0", tamperedCode, []string{capLog}, "", nil)
	tamperedRaw, err := os.ReadFile(filepath.Join(dir, "victim.mvplugin"))
	if err != nil || pluginHash(tamperedRaw) == pluginHash(originalRaw) {
		t.Fatalf("tampered archive must differ: %v", err)
	}

	next := fetchedArchive(t, "victim", "0.2.0", key, capLog)
	_, err = Update(context.Background(), UpdateRequest{ID: "victim", Source: "github:owner/repo@0.2.0"}, dir, lockPath, trust, fakeSource{fetched: next})
	if err == nil || !strings.Contains(err.Error(), "does not match install state") {
		t.Fatalf("Update accepted a tampered current archive: %v", err)
	}
	// Nothing staged or committed: the tampered bytes stay put, no rollback
	// slot appears, and the lock document keeps the verified original digest.
	active, err := os.ReadFile(filepath.Join(dir, "victim.mvplugin"))
	if err != nil || string(active) != string(tamperedRaw) {
		t.Fatalf("refused update mutated the active archive: %v", err)
	}
	if _, err := os.Lstat(filepath.Join(dir, "victim.mvplugin.prev")); !os.IsNotExist(err) {
		t.Fatalf("refused update staged a rollback archive: %v", err)
	}
	committed, err := os.ReadFile(lockPath)
	if err != nil || string(committed) != string(committedBefore) {
		t.Fatalf("refused update mutated the lock document: %v", err)
	}
	locks, err := LoadLocks(lockPath)
	if err != nil {
		t.Fatal(err)
	}
	state, _ := locks.Install("victim")
	if state.Previous != nil || state.ArchiveSHA256 != pluginHash(originalRaw) {
		t.Fatalf("refused update polluted the install state: %+v", state)
	}
}

// TestUpdateCapabilityDiffUsesVerifiedCurrent is the F1 regression (ported
// from the security sandbox): the capability-change confirmation was computed
// against the unverified on-disk current archive, so a tampered manifest
// declaring the new capability set hid a real addition from the gate. The
// diff now reads the verified current only.
func TestUpdateCapabilityDiffUsesVerifiedCurrent(t *testing.T) {
	_, key, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	lockPath := filepath.Join(t.TempDir(), "plugins.lock.json")
	trust := trustedTestTrust(t, key)
	src := writeSourceArchive(t, "victim", signedArchiveBytes(t, "victim", "0.1.0", key, "release", capLog))
	if _, err := InstallFile(src, dir, lockPath, trust, false); err != nil {
		t.Fatal(err)
	}
	originalRaw, err := os.ReadFile(filepath.Join(dir, "victim.mvplugin"))
	if err != nil {
		t.Fatal(err)
	}

	// Tamper: self-consistent unsigned archive declaring the NEW capability
	// set, so a diff against it would show no addition.
	code := fixtureModule()
	writeRuntimeArchive(t, dir, "victim", "0.1.0", code, []string{capLog, capHTTPFetch}, "", nil)
	grown := fetchedArchive(t, "victim", "0.2.0", key, capLog, capHTTPFetch)
	req := UpdateRequest{ID: "victim", Source: "github:owner/repo@0.2.0"}
	if _, err := Update(context.Background(), req, dir, lockPath, trust, fakeSource{fetched: grown}); err == nil {
		t.Fatal("Update sailed past the capability gate using a tampered current archive")
	}

	// Against the TRUE verified current (log only) the same update adds
	// http:fetch: refused without confirmation, accepted with it.
	if err := os.WriteFile(filepath.Join(dir, "victim.mvplugin"), originalRaw, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := Update(context.Background(), req, dir, lockPath, trust, fakeSource{fetched: grown}); err == nil || !strings.Contains(err.Error(), "capabilities") {
		t.Fatalf("capability growth against the verified current accepted: %v", err)
	}
	req.ConfirmCapabilityChange = true
	report, err := Update(context.Background(), req, dir, lockPath, trust, fakeSource{fetched: grown})
	if err != nil {
		t.Fatalf("confirmed capability growth refused: %v", err)
	}
	if len(report.CapabilityChanges.Added) != 1 || report.CapabilityChanges.Added[0] != capHTTPFetch {
		t.Fatalf("capability changes = %+v, want the verified-current diff", report.CapabilityChanges)
	}
}

func TestUpdateDowngradeGuardAndFloor(t *testing.T) {
	_, key, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	lockPath := filepath.Join(t.TempDir(), "plugins.lock.json")
	installFixture(t, dir, lockPath, key, "fixture", "0.2.0")
	trust := trustedTestTrust(t, key)
	older := fetchedArchive(t, "fixture", "0.1.0", key)
	req := UpdateRequest{ID: "fixture", Source: "github:owner/repo@latest"}
	if _, err := Update(context.Background(), req, dir, lockPath, trust, fakeSource{fetched: older}); err == nil ||
		!strings.Contains(err.Error(), "not newer") {
		t.Fatalf("downgrade accepted without confirmation: %v", err)
	}
	req.AllowDowngrade = true
	if _, err := Update(context.Background(), req, dir, lockPath, trust, fakeSource{fetched: older}); err != nil {
		t.Fatalf("confirmed downgrade refused: %v", err)
	}

	// The version floor is enforced on the update path too (R1-20).
	module := fixtureModule()
	manifest := &PluginManifest{
		ID:           "fixture",
		Version:      "0.3.0",
		ABI:          "v1",
		MinMillivolt: "99.0.0",
		Capabilities: []string{"emit_metric"},
		Module:       PackageModuleName,
		ModuleSHA256: pluginHash(module),
		License:      "MIT",
	}
	signManifest(manifest, "release", key)
	raw := makePackageZip(t,
		packageZipEntry{name: PackageManifestName, data: []byte(mustManifestJSON(t, manifest))},
		packageZipEntry{name: PackageModuleName, data: module},
	)
	future := FetchedPlugin{Raw: raw, Source: "github:owner/repo@0.3.0", ResolvedVersion: "0.3.0"}
	if _, err := Update(context.Background(), UpdateRequest{ID: "fixture"}, dir, lockPath, trust, fakeSource{fetched: future}); err == nil ||
		!strings.Contains(err.Error(), "requires millivolt") {
		t.Fatalf("version floor not enforced at update: %v", err)
	}
}

// TestUpdateDerivesStateFromFetchedBytes is the L2 regression: the update flow
// derives the manifest and digest from the fetched Raw bytes inside the fence,
// so the committed pin always describes the committed archive. A FetchedPlugin
// carries only Raw - there is no separately parsed Package that could diverge
// from the bytes written.
func TestUpdateDerivesStateFromFetchedBytes(t *testing.T) {
	_, key, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	lockPath := filepath.Join(t.TempDir(), "plugins.lock.json")
	installFixture(t, dir, lockPath, key, "fixture", "0.1.0")
	trust := trustedTestTrust(t, key)
	raw := signedArchiveBytes(t, "fixture", "0.2.0", key, "release")
	pkg, err := ReadPackage(raw)
	if err != nil {
		t.Fatal(err)
	}
	report, err := Update(context.Background(), UpdateRequest{ID: "fixture"}, dir, lockPath, trust,
		fakeSource{fetched: FetchedPlugin{Raw: raw, Source: "github:owner/repo@0.2.0", ResolvedVersion: "0.2.0"}})
	if err != nil {
		t.Fatalf("update: %v", err)
	}
	if report.ArchiveSHA256 != pkg.ArchiveSHA256 || report.ToVersion != pkg.Manifest.Version {
		t.Fatalf("report = digest %s version %s, want the fetched bytes' digest %s version %s",
			report.ArchiveSHA256, report.ToVersion, pkg.ArchiveSHA256, pkg.Manifest.Version)
	}
	active, err := os.ReadFile(filepath.Join(dir, "fixture.mvplugin"))
	if err != nil || string(active) != string(raw) {
		t.Fatalf("active archive is not the fetched raw bytes: %v", err)
	}
	locks, err := LoadLocks(lockPath)
	if err != nil {
		t.Fatal(err)
	}
	if err := locks.Check("fixture.mvplugin", pkg.ArchiveSHA256); err != nil {
		t.Fatalf("committed pin does not describe the fetched bytes: %v", err)
	}
}

// TestRollbackRefusesSymlinkedPluginDir is the L4 regression: Rollback shares
// the one plain-dir precondition inside the mutation fence, so a symlinked
// plugin directory is refused before any archive is read or restored.
func TestRollbackRefusesSymlinkedPluginDir(t *testing.T) {
	_, key, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(t.TempDir(), "link")
	if err := os.Symlink(t.TempDir(), link); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	lockPath := filepath.Join(t.TempDir(), "plugins.lock.json")
	_, err = Rollback(link, lockPath, "fixture", trustedTestTrust(t, key))
	if err == nil || !strings.Contains(err.Error(), "not a plain directory") {
		t.Fatalf("Rollback error = %v, want a plain-dir refusal for a symlinked plugin dir", err)
	}
}

// TestUpdateRefusesSymlinkedPluginDir is the L4 regression: Update shares the
// one plain-dir precondition inside the mutation fence, so a symlinked plugin
// directory is refused before the fetched bytes are committed through it.
func TestUpdateRefusesSymlinkedPluginDir(t *testing.T) {
	_, key, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	lockPath := filepath.Join(t.TempDir(), "plugins.lock.json")
	installFixture(t, dir, lockPath, key, "fixture", "0.1.0")
	link := filepath.Join(t.TempDir(), "link")
	if err := os.Symlink(dir, link); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	future := fetchedArchive(t, "fixture", "0.2.0", key)
	_, err = Update(context.Background(), UpdateRequest{ID: "fixture"}, link, lockPath, trustedTestTrust(t, key), fakeSource{fetched: future})
	if err == nil || !strings.Contains(err.Error(), "not a plain directory") {
		t.Fatalf("Update error = %v, want a plain-dir refusal for a symlinked plugin dir", err)
	}
}

func TestUpdateRestoresOnLockCommitFailure(t *testing.T) {
	_, key, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	lockPath := filepath.Join(t.TempDir(), "plugins.lock.json")
	installFixture(t, dir, lockPath, key, "fixture", "0.1.0")
	currentRaw, err := os.ReadFile(filepath.Join(dir, "fixture.mvplugin"))
	if err != nil {
		t.Fatal(err)
	}
	// Seed the committed document near the byte cap: the update's added
	// previous-state bytes push the lock commit over it after both archive
	// writes landed.
	seed, err := LoadLocks(lockPath)
	if err != nil {
		t.Fatal(err)
	}
	seedNearCapLock(t, lockPath, seed)
	seedBytes, err := os.ReadFile(lockPath)
	if err != nil {
		t.Fatal(err)
	}
	next := fetchedArchive(t, "fixture", "0.2.0", key)
	_, err = Update(context.Background(), UpdateRequest{ID: "fixture"}, dir, lockPath, trustedTestTrust(t, key), fakeSource{fetched: next})
	if err == nil || !strings.Contains(err.Error(), "exceeds") {
		t.Fatalf("expected the lock commit cap failure, got %v", err)
	}
	active, err := os.ReadFile(filepath.Join(dir, "fixture.mvplugin"))
	if err != nil || string(active) != string(currentRaw) {
		t.Fatalf("active archive not restored after the failed commit: %v", err)
	}
	if _, err := os.Lstat(filepath.Join(dir, "fixture.mvplugin.prev")); !os.IsNotExist(err) {
		t.Fatalf("previous archive created by the failed commit survived: %v", err)
	}
	committed, err := os.ReadFile(lockPath)
	if err != nil || string(committed) != string(seedBytes) {
		t.Fatalf("failed commit mutated the lock document: %v", err)
	}
}

func TestRollbackRefusesTamperedOrUntrustedPrevious(t *testing.T) {
	_, key, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	lockPath := filepath.Join(t.TempDir(), "plugins.lock.json")
	installFixture(t, dir, lockPath, key, "fixture", "0.1.0")
	trust := trustedTestTrust(t, key)
	next := fetchedArchive(t, "fixture", "0.2.0", key)
	if _, err := Update(context.Background(), UpdateRequest{ID: "fixture"}, dir, lockPath, trust, fakeSource{fetched: next}); err != nil {
		t.Fatal(err)
	}
	prevPath := filepath.Join(dir, "fixture.mvplugin.prev")
	original, err := os.ReadFile(prevPath)
	if err != nil {
		t.Fatal(err)
	}

	// Tampered bytes: the digest no longer matches the recorded state.
	if err := os.WriteFile(prevPath, append([]byte(nil), original[:len(original)-1]...), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := Rollback(dir, lockPath, "fixture", trust); err == nil {
		t.Fatal("tampered previous archive accepted")
	}

	// Wrong key under the trusted signer id: the digest record is rewritten
	// to the forged archive (the file-write attacker's reach), so the
	// signature check is the refusal that must fire.
	_, wrongKey, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	forged := signedArchiveBytes(t, "fixture", "0.1.0", wrongKey, "release")
	if err := os.WriteFile(prevPath, forged, 0o600); err != nil {
		t.Fatal(err)
	}
	forgedLocks, err := LoadLocks(lockPath)
	if err != nil {
		t.Fatal(err)
	}
	forgedState, _ := forgedLocks.Install("fixture")
	forgedState.Previous.ArchiveSHA256 = pluginHash(forged)
	if err := forgedLocks.SetInstall("fixture", forgedState); err != nil {
		t.Fatal(err)
	}
	if err := forgedLocks.Save(lockPath); err != nil {
		t.Fatal(err)
	}
	if _, err := Rollback(dir, lockPath, "fixture", trust); err == nil || !strings.Contains(err.Error(), "signature") {
		t.Fatalf("wrong-key previous archive accepted: %v", err)
	}

	// No previous recorded: explicit refusal, never an invented rollback.
	if err := os.WriteFile(prevPath, original, 0o600); err != nil {
		t.Fatal(err)
	}
	freshDir := t.TempDir()
	freshLock := filepath.Join(t.TempDir(), "plugins.lock.json")
	installFixture(t, freshDir, freshLock, key, "fixture", "0.1.0")
	if _, err := Rollback(freshDir, freshLock, "fixture", trust); err == nil || !strings.Contains(err.Error(), "no previous version") {
		t.Fatalf("rollback without previous accepted: %v", err)
	}
}

func TestRollbackRefusesTamperedActive(t *testing.T) {
	_, key, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	lockPath := filepath.Join(t.TempDir(), "plugins.lock.json")
	installFixture(t, dir, lockPath, key, "fixture", "0.1.0")
	trust := trustedTestTrust(t, key)
	next := fetchedArchive(t, "fixture", "0.2.0", key)
	if _, err := Update(context.Background(), UpdateRequest{ID: "fixture"}, dir, lockPath, trust, fakeSource{fetched: next}); err != nil {
		t.Fatal(err)
	}
	// The rolled-from archive becomes the new previous, so it must pass the
	// full verification chain too; a tampered active archive refuses.
	activePath := filepath.Join(dir, "fixture.mvplugin")
	if err := os.WriteFile(activePath, []byte("tampered"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := Rollback(dir, lockPath, "fixture", trust); err == nil {
		t.Fatal("tampered active archive accepted for roll-forward")
	}
}

func TestRollbackRestoresOnLockCommitFailure(t *testing.T) {
	_, key, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	lockDir := t.TempDir()
	lockPath := filepath.Join(lockDir, "plugins.lock.json")
	installFixture(t, dir, lockPath, key, "fixture", "0.1.0")
	trust := trustedTestTrust(t, key)
	next := fetchedArchive(t, "fixture", "0.2.0", key)
	if _, err := Update(context.Background(), UpdateRequest{ID: "fixture"}, dir, lockPath, trust, fakeSource{fetched: next}); err != nil {
		t.Fatal(err)
	}
	currentRaw, err := os.ReadFile(filepath.Join(dir, "fixture.mvplugin"))
	if err != nil {
		t.Fatal(err)
	}
	prevRaw, err := os.ReadFile(filepath.Join(dir, "fixture.mvplugin.prev"))
	if err != nil {
		t.Fatal(err)
	}
	refuseCommitByPermissions(t, lockDir)
	if _, err := Rollback(dir, lockPath, "fixture", trust); err == nil {
		t.Fatal("expected the lock commit failure")
	}
	active, err := os.ReadFile(filepath.Join(dir, "fixture.mvplugin"))
	if err != nil || string(active) != string(currentRaw) {
		t.Fatalf("active archive not restored: %v", err)
	}
	prev, err := os.ReadFile(filepath.Join(dir, "fixture.mvplugin.prev"))
	if err != nil || string(prev) != string(prevRaw) {
		t.Fatalf("previous archive not restored: %v", err)
	}
}

func TestUninstallRestoresStagedFilesOnCommitFailure(t *testing.T) {
	_, key, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	lockDir := t.TempDir()
	lockPath := filepath.Join(lockDir, "plugins.lock.json")
	installFixture(t, dir, lockPath, key, "fixture", "0.1.0")
	raw, err := os.ReadFile(filepath.Join(dir, "fixture.mvplugin"))
	if err != nil {
		t.Fatal(err)
	}
	prevPath := filepath.Join(dir, "fixture.mvplugin.prev")
	prevRaw := []byte("previous bytes")
	if err := os.WriteFile(prevPath, prevRaw, 0o600); err != nil {
		t.Fatal(err)
	}
	refuseCommitByPermissions(t, lockDir)
	err = Uninstall(dir, lockPath, "fixture")
	if err == nil {
		t.Fatal("expected the lock commit failure")
	}
	// Single fault: both rename-backs succeed, so the shared commitFailure
	// owner surfaces the bare commit error without the restore wrap (R3-C7).
	if strings.Contains(err.Error(), "restore failed") {
		t.Fatalf("successful restore wrapped the commit error: %v", err)
	}
	active, err := os.ReadFile(filepath.Join(dir, "fixture.mvplugin"))
	if err != nil || string(active) != string(raw) {
		t.Fatalf("active archive not restored: %v", err)
	}
	prev, err := os.ReadFile(prevPath)
	if err != nil || string(prev) != string(prevRaw) {
		t.Fatalf("previous archive not restored: %v", err)
	}
	// The failed commit left the lock document untouched.
	locks, err := LoadLocks(lockPath)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := locks.Install("fixture"); !ok {
		t.Fatal("failed uninstall commit removed the install record")
	}
	if _, ok := locks.Pins["fixture.mvplugin"]; !ok {
		t.Fatal("failed uninstall commit removed the pin")
	}
}

func TestCheckUpdatesReportsNewerRelease(t *testing.T) {
	_, key, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	lockPath := filepath.Join(t.TempDir(), "plugins.lock.json")
	installFixture(t, dir, lockPath, key, "fixture", "0.1.0")
	next := fetchedArchive(t, "fixture", "0.2.0", key)
	candidates, err := CheckUpdates(context.Background(), "fixture", lockPath, trustedTestTrust(t, key), fakeSource{fetched: next})
	if err != nil || len(candidates) != 1 || candidates[0].Version != "0.2.0" || candidates[0].CurrentVersion != "0.1.0" {
		t.Fatalf("candidates = %+v, %v", candidates, err)
	}
	// Same version: no candidate, no mutation.
	same := fetchedArchive(t, "fixture", "0.1.0", key)
	candidates, err = CheckUpdates(context.Background(), "fixture", lockPath, trustedTestTrust(t, key), fakeSource{fetched: same})
	if err != nil || len(candidates) != 0 {
		t.Fatalf("same-version candidates = %+v, %v", candidates, err)
	}
}

func TestCheckUpdatesRefusesUnverifiedCandidate(t *testing.T) {
	_, key, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	lockPath := filepath.Join(t.TempDir(), "plugins.lock.json")
	installFixture(t, dir, lockPath, key, "fixture", "0.1.0")
	trust := trustedTestTrust(t, key)

	// Unsigned candidate under configured trust: never surfaced (R1-36).
	unsigned := signedArchiveBytes(t, "fixture", "0.2.0", nil, "")
	_, err = CheckUpdates(context.Background(), "fixture", lockPath, trust,
		fakeSource{fetched: FetchedPlugin{Raw: unsigned, Source: "github:owner/repo@0.2.0", ResolvedVersion: "0.2.0"}})
	if err == nil || !strings.Contains(err.Error(), "unsigned") {
		t.Fatalf("unverified candidate surfaced: %v", err)
	}

	// Wrong key under the trusted signer id: refused too.
	_, wrongKey, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	forged := fetchedArchive(t, "fixture", "0.2.0", wrongKey)
	if _, err := CheckUpdates(context.Background(), "fixture", lockPath, trust, fakeSource{fetched: forged}); err == nil ||
		!strings.Contains(err.Error(), "signature") {
		t.Fatalf("wrong-key candidate surfaced: %v", err)
	}

	// Local source: no remote resolution, empty candidates.
	localDir := t.TempDir()
	localLock := filepath.Join(t.TempDir(), "plugins.lock.json")
	src := writeSourceArchive(t, "fixture", signedArchiveBytes(t, "fixture", "0.1.0", key, "release"))
	if _, err := InstallFile(src, localDir, localLock, trust, true); err != nil {
		t.Fatal(err)
	}
	candidates, err := CheckUpdates(context.Background(), "fixture", localLock, trust, fakeSource{})
	if err != nil || len(candidates) != 0 {
		t.Fatalf("local-source candidates = %+v, %v", candidates, err)
	}
	if _, err := CheckUpdates(context.Background(), "absent", localLock, trust, fakeSource{}); err == nil ||
		!strings.Contains(err.Error(), "not installed") {
		t.Fatalf("unknown id accepted: %v", err)
	}
}

// TestCheckUpdatesRefusesFutureFloorCandidate is the GAP3 floor row at the
// update-check boundary: a signed, newer release whose min_millivolt floor
// is above the running version is never surfaced as an available update.
// Deleting the CheckMinMillivolt call in CheckUpdates ships green without
// this row.
func TestCheckUpdatesRefusesFutureFloorCandidate(t *testing.T) {
	_, key, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	lockPath := filepath.Join(t.TempDir(), "plugins.lock.json")
	installFixture(t, dir, lockPath, key, "fixture", "0.1.0")
	raw := signedArchiveBytesWithFloor(t, "fixture", "0.2.0", fixtureFutureFloor, fixtureModule(), key, "release")
	future := FetchedPlugin{Raw: raw, Source: "github:owner/repo@0.2.0", ResolvedVersion: "0.2.0"}
	_, err = CheckUpdates(context.Background(), "fixture", lockPath, trustedTestTrust(t, key), fakeSource{fetched: future})
	if err == nil || !strings.Contains(err.Error(), "requires millivolt") {
		t.Fatalf("future-floor candidate surfaced: %v", err)
	}
}

// rollbackFloorFixture builds one committed rollback scene with the future
// floor on the named side: both archives are signed and their digests are
// recorded, so verification reaches the floor check instead of refusing
// earlier on a digest or signature mismatch.
func rollbackFloorFixture(t *testing.T, floorSide string) (dir, lockPath string, trust *Trust) {
	t.Helper()
	_, key, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	dir = t.TempDir()
	prevFloor, activeFloor := fixtureMinMillivolt, fixtureMinMillivolt
	if floorSide == "previous" {
		prevFloor = fixtureFutureFloor
	} else {
		activeFloor = fixtureFutureFloor
	}
	prevRaw := signedArchiveBytesWithFloor(t, "fixture", "0.1.0", prevFloor, fixtureModule(), key, "release")
	activeRaw := signedArchiveBytesWithFloor(t, "fixture", "0.2.0", activeFloor, fixtureModule(), key, "release")
	if err := os.WriteFile(filepath.Join(dir, "fixture.mvplugin.prev"), prevRaw, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "fixture.mvplugin"), activeRaw, 0o600); err != nil {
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
		Source:          "github:owner/repo@0.2.0",
		ResolvedVersion: "0.2.0",
		ArchiveSHA256:   pluginHash(activeRaw),
		InstalledAt:     "2026-01-01T00:00:00Z",
		Previous: &PreviousInstallState{
			Version:       "0.1.0",
			Archive:       "fixture.mvplugin.prev",
			ArchiveSHA256: pluginHash(prevRaw),
			Source:        "github:owner/repo@0.1.0",
		},
	}); err != nil {
		t.Fatal(err)
	}
	if err := locks.Save(lockPath); err != nil {
		t.Fatal(err)
	}
	return dir, lockPath, trustedTestTrust(t, key)
}

// TestRollbackRefusesFutureFloorArchives is the GAP3 floor row at both
// rollback verification sides: a future-floor previous archive is never
// staged as the roll-back target, and a future-floor active archive is never
// verified as the roll-forward source. Both refusals land before any commit,
// so the archives and the lock document stay untouched.
func TestRollbackRefusesFutureFloorArchives(t *testing.T) {
	for _, side := range []string{"previous", "active"} {
		t.Run(side, func(t *testing.T) {
			dir, lockPath, trust := rollbackFloorFixture(t, side)
			before, err := os.ReadFile(filepath.Join(dir, "fixture.mvplugin"))
			if err != nil {
				t.Fatal(err)
			}
			beforePrev, err := os.ReadFile(filepath.Join(dir, "fixture.mvplugin.prev"))
			if err != nil {
				t.Fatal(err)
			}
			beforeLock, err := os.ReadFile(lockPath)
			if err != nil {
				t.Fatal(err)
			}
			_, err = Rollback(dir, lockPath, "fixture", trust)
			if err == nil || !strings.Contains(err.Error(), "requires millivolt") {
				t.Fatalf("future-floor %s archive rolled back: %v", side, err)
			}
			after, _ := os.ReadFile(filepath.Join(dir, "fixture.mvplugin"))
			afterPrev, _ := os.ReadFile(filepath.Join(dir, "fixture.mvplugin.prev"))
			afterLock, _ := os.ReadFile(lockPath)
			if string(after) != string(before) || string(afterPrev) != string(beforePrev) || string(afterLock) != string(beforeLock) {
				t.Fatalf("the %s-side floor refusal mutated committed state", side)
			}
		})
	}
}

// TestConcurrentSameIDUpdates proves the fence serializes the version check
// with the commit: two concurrent updates to one version yield exactly one
// success and one not-newer refusal, never a double commit.
func TestConcurrentSameIDUpdates(t *testing.T) {
	_, key, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	lockPath := filepath.Join(t.TempDir(), "plugins.lock.json")
	installFixture(t, dir, lockPath, key, "fixture", "0.1.0")
	trust := trustedTestTrust(t, key)
	next := fetchedArchive(t, "fixture", "0.2.0", key)

	var wg sync.WaitGroup
	results := make(chan error, 2)
	entered := make(chan struct{}, 2)
	release := make(chan struct{})
	start := make(chan struct{})
	source := barrierSource{fetched: next, entered: entered, release: release}
	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			_, err := Update(context.Background(), UpdateRequest{ID: "fixture"}, dir, lockPath, trust, source)
			results <- err
		}()
	}
	close(start)
	// Both updates must finish the pre-fence fetch before either can commit.
	waitForBarrier(t, entered, 2, "same-id update fetch")
	close(release)
	wg.Wait()
	close(results)
	successes := 0
	for err := range results {
		if err == nil {
			successes++
			continue
		}
		if !strings.Contains(err.Error(), "not newer") {
			t.Fatalf("concurrent update refusal = %v, want not-newer", err)
		}
	}
	if successes != 1 {
		t.Fatalf("%d concurrent updates succeeded, want exactly 1", successes)
	}
	locks, err := LoadLocks(lockPath)
	if err != nil {
		t.Fatal(err)
	}
	state, _ := locks.Install("fixture")
	if state.Version != "0.2.0" || state.Previous == nil || state.Previous.Version != "0.1.0" {
		t.Fatalf("state after the race = %+v", state)
	}
}

// TestConcurrentUpdateAndPinSerialize proves a pin committing beside an
// update loses neither mutation: the fence re-reads the committed document,
// so the final lock carries the update's install state and the pin.
func TestConcurrentUpdateAndPinSerialize(t *testing.T) {
	_, key, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	lockPath := filepath.Join(t.TempDir(), "plugins.lock.json")
	installFixture(t, dir, lockPath, key, "fixture", "0.1.0")
	trust := trustedTestTrust(t, key)
	next := fetchedArchive(t, "fixture", "0.2.0", key)
	r := newTestRuntime(t)
	r.trust = trust

	var wg sync.WaitGroup
	errs := make(chan error, 2)
	started := make(chan struct{}, 2)
	entered := make(chan struct{}, 1)
	proceeded := make(chan struct{}, 1)
	release := make(chan struct{})
	var releaseOnce, unlockOnce sync.Once
	unlockFence := func() { unlockOnce.Do(mutationMu.Unlock) }
	releaseFetch := func() { releaseOnce.Do(func() { close(release) }) }
	mutationMu.Lock()
	t.Cleanup(func() {
		releaseFetch()
		unlockFence()
	})
	source := barrierSource{fetched: next, entered: entered, release: release, proceeded: proceeded}
	wg.Add(2)
	go func() {
		defer wg.Done()
		started <- struct{}{}
		_, err := Update(context.Background(), UpdateRequest{ID: "fixture"}, dir, lockPath, trust, source)
		errs <- err
	}()
	go func() {
		defer wg.Done()
		started <- struct{}{}
		_, err := r.Pin(dir, lockPath)
		errs <- err
	}()
	waitForBarrier(t, started, 2, "update/pin start")
	waitForBarrier(t, entered, 1, "update pre-fence fetch")
	// Keep the fence held while the pin is started and the update is released
	// from its fetch. Both contenders are arranged before the fence opens; the
	// assertion is serialization and state coherence, not parallel execution
	// inside the critical section.
	releaseFetch()
	waitForBarrier(t, proceeded, 1, "update fence approach")
	unlockFence()
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatalf("concurrent mutation failed: %v", err)
		}
	}
	locks, err := LoadLocks(lockPath)
	if err != nil {
		t.Fatal(err)
	}
	state, ok := locks.Install("fixture")
	if !ok || state.Version != "0.2.0" || state.Previous == nil {
		t.Fatalf("update state lost by the concurrent pin: %+v", state)
	}
	nextPkg, err := ReadPackage(next.Raw)
	if err != nil {
		t.Fatal(err)
	}
	if err := locks.Check("fixture.mvplugin", nextPkg.ArchiveSHA256); err != nil {
		t.Fatalf("pin lost by the concurrent update: %v", err)
	}
	active, err := os.ReadFile(filepath.Join(dir, "fixture.mvplugin"))
	if err != nil || string(active) != string(next.Raw) {
		t.Fatalf("active archive inconsistent after the race: %v", err)
	}
}

// TestConcurrentRollbackAndUpdateSerialize runs rollback beside a second
// update: whichever commits first, the other re-reads the committed state and
// the final document stays coherent (no lost previous, no stale pin).
func TestConcurrentRollbackAndUpdateSerialize(t *testing.T) {
	_, key, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	lockPath := filepath.Join(t.TempDir(), "plugins.lock.json")
	installFixture(t, dir, lockPath, key, "fixture", "0.1.0")
	trust := trustedTestTrust(t, key)
	next := fetchedArchive(t, "fixture", "0.2.0", key)
	if _, err := Update(context.Background(), UpdateRequest{ID: "fixture"}, dir, lockPath, trust, fakeSource{fetched: next}); err != nil {
		t.Fatal(err)
	}
	newer := fetchedArchive(t, "fixture", "0.3.0", key)
	var wg sync.WaitGroup
	errs := make(chan error, 2)
	started := make(chan struct{}, 2)
	entered := make(chan struct{}, 1)
	proceeded := make(chan struct{}, 1)
	release := make(chan struct{})
	var releaseOnce, unlockOnce sync.Once
	unlockFence := func() { unlockOnce.Do(mutationMu.Unlock) }
	releaseFetch := func() { releaseOnce.Do(func() { close(release) }) }
	mutationMu.Lock()
	t.Cleanup(func() {
		releaseFetch()
		unlockFence()
	})
	source := barrierSource{fetched: newer, entered: entered, release: release, proceeded: proceeded}
	wg.Add(2)
	go func() {
		defer wg.Done()
		started <- struct{}{}
		_, err := Rollback(dir, lockPath, "fixture", trust)
		errs <- err
	}()
	go func() {
		defer wg.Done()
		started <- struct{}{}
		// The update may legitimately refuse when rollback committed first
		// and the fetched version is no longer newer than the rolled-from
		// state; both outcomes keep the document coherent.
		_, err := Update(context.Background(), UpdateRequest{ID: "fixture", AllowDowngrade: true}, dir, lockPath, trust, source)
		errs <- err
	}()
	waitForBarrier(t, started, 2, "rollback/update start")
	waitForBarrier(t, entered, 1, "update pre-fence fetch")
	// Rollback has no pre-fence seam. Hold the mutation fence while starting it
	// and releasing the update's fetch so both operations are arranged before
	// contention. This proves the serialized result, not simultaneous execution
	// inside the critical section.
	releaseFetch()
	waitForBarrier(t, proceeded, 1, "update fence approach")
	unlockFence()
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatalf("concurrent rollback/update failed: %v", err)
		}
	}
	locks, err := LoadLocks(lockPath)
	if err != nil {
		t.Fatal(err)
	}
	state, ok := locks.Install("fixture")
	if !ok {
		t.Fatal("install record lost by the race")
	}
	if err := locks.Check(state.Archive, state.ArchiveSHA256); err != nil {
		t.Fatalf("pin and install state disagree after the race: %v", err)
	}
	active, err := os.ReadFile(filepath.Join(dir, state.Archive))
	if err != nil {
		t.Fatal(err)
	}
	pkg, err := ReadPackage(active)
	if err != nil || pkg.ArchiveSHA256 != state.ArchiveSHA256 || pkg.Manifest.Version != state.Version {
		t.Fatalf("active archive disagrees with the committed state: %v", err)
	}
	if state.Previous != nil {
		prev, err := os.ReadFile(filepath.Join(dir, state.Previous.Archive))
		if err != nil {
			t.Fatalf("previous archive missing after the race: %v", err)
		}
		prevPkg, err := ReadPackage(prev)
		if err != nil || prevPkg.ArchiveSHA256 != state.Previous.ArchiveSHA256 {
			t.Fatalf("previous archive disagrees with the committed state: %v", err)
		}
	}
}

// TestConcurrentUpdateActiveArchivePresence pins the atomic-write invariant: the
// active archive is replaced by rename-over, so a concurrent reader never
// observes a missing-file window (the PR removed the live archive before
// renaming its replacement, R1-13).
func TestConcurrentUpdateActiveArchivePresence(t *testing.T) {
	_, key, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	lockPath := filepath.Join(t.TempDir(), "plugins.lock.json")
	installFixture(t, dir, lockPath, key, "fixture", "0.1.0")
	trust := trustedTestTrust(t, key)
	activePath := filepath.Join(dir, "fixture.mvplugin")

	stop := make(chan struct{})
	missing := make(chan struct{}, 1)
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			select {
			case <-stop:
				return
			default:
			}
			if _, err := os.Lstat(activePath); os.IsNotExist(err) {
				select {
				case missing <- struct{}{}:
				default:
				}
				return
			}
		}
	}()
	for i := 0; i < 40; i++ {
		version := fmt.Sprintf("0.2.%d", i)
		next := fetchedArchive(t, "fixture", version, key)
		if _, err := Update(context.Background(), UpdateRequest{ID: "fixture"}, dir, lockPath, trust, fakeSource{fetched: next}); err != nil {
			close(stop)
			wg.Wait()
			t.Fatalf("update %d failed: %v", i, err)
		}
	}
	close(stop)
	wg.Wait()
	select {
	case <-missing:
		t.Fatal("the active archive vanished during an update (remove-before-rename window)")
	default:
	}
}
