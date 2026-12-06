package plugins

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

// signedArchiveBytes builds one signed (or unsigned when key is nil) package
// archive in memory. The module is the neutral hand-assembled fixture; the
// manifest floor is the fixture minimum every install/update suite shares.
func signedArchiveBytes(t testing.TB, id, version string, key ed25519.PrivateKey, signer string, capabilities ...string) []byte {
	t.Helper()
	return signedArchiveBytesWithFloor(t, id, version, fixtureMinMillivolt, fixtureModule(), key, signer, capabilities...)
}

// signedArchiveBytesWithFloor is the one signed-archive fixture builder. The
// floor is a parameter so the boundary regressions can serve a future-floor
// release, and the module is a parameter so a caller with its own guest
// bytes shares this builder instead of a parallel one (GAP3, R8-C12).
func signedArchiveBytesWithFloor(t testing.TB, id, version, floor string, module []byte, key ed25519.PrivateKey, signer string, capabilities ...string) []byte {
	t.Helper()
	if len(capabilities) == 0 {
		capabilities = []string{"emit_metric"}
	}
	manifest := &PluginManifest{
		ID:           id,
		Version:      version,
		ABI:          "v1",
		MinMillivolt: floor,
		Capabilities: append([]string(nil), capabilities...),
		Module:       PackageModuleName,
		ModuleSHA256: pluginHash(module),
		License:      "MIT",
	}
	if key != nil {
		signManifest(manifest, signer, key)
	}
	return makePackageZip(t,
		packageZipEntry{name: PackageManifestName, data: []byte(mustManifestJSON(t, manifest))},
		packageZipEntry{name: PackageModuleName, data: module},
	)
}

// devTrust is the empty development trust store: unsigned packages loadable.
func devTrust(t *testing.T) *Trust {
	t.Helper()
	trust, err := LoadTrust("")
	if err != nil {
		t.Fatal(err)
	}
	return trust
}

func writeSourceArchive(t *testing.T, id string, raw []byte) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), id+".mvplugin")
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestInstallFileWritesArchivePinAndState(t *testing.T) {
	dir := t.TempDir()
	raw := signedArchiveBytes(t, "fixture", "0.1.0", nil, "")
	src := writeSourceArchive(t, "fixture", raw)
	lockPath := filepath.Join(t.TempDir(), "plugins.lock.json")

	report, err := InstallFile(src, dir, lockPath, devTrust(t), true)
	if err != nil {
		t.Fatal(err)
	}
	if report.ID != "fixture" || report.Version != "0.1.0" || report.Archive != "fixture.mvplugin" {
		t.Fatalf("report = %+v", report)
	}
	if report.Signature != "unsigned" || report.Pin != "updated" || !report.RestartRequired {
		t.Fatalf("report = %+v", report)
	}
	active, err := os.ReadFile(filepath.Join(dir, "fixture.mvplugin"))
	if err != nil {
		t.Fatal(err)
	}
	if string(active) != string(raw) {
		t.Fatal("active archive bytes changed")
	}
	locks, err := LoadLocks(lockPath)
	if err != nil {
		t.Fatal(err)
	}
	pkg, err := ReadPackage(raw)
	if err != nil {
		t.Fatal(err)
	}
	if err := locks.Check("fixture.mvplugin", pkg.ArchiveSHA256); err != nil {
		t.Fatalf("archive pin missing: %v", err)
	}
	state, ok := locks.Install("fixture")
	if !ok || state.Version != "0.1.0" || state.Archive != "fixture.mvplugin" || state.Source != "local" {
		t.Fatalf("install state = %+v, %v", state, ok)
	}
	if _, err := os.Stat(filepath.Join(dir, "fixture.mvplugin.prev")); !os.IsNotExist(err) {
		t.Fatalf("unexpected previous archive: %v", err)
	}
}

func TestInstallFileRejectsUnsignedWithoutAllow(t *testing.T) {
	dir := t.TempDir()
	src := writeSourceArchive(t, "fixture", signedArchiveBytes(t, "fixture", "0.1.0", nil, ""))
	_, err := InstallFile(src, dir, filepath.Join(t.TempDir(), "plugins.lock.json"), devTrust(t), false)
	if err == nil || !strings.Contains(err.Error(), "unsigned") {
		t.Fatalf("unsigned archive accepted: %v", err)
	}
}

func TestInstallFileRequiresTrustedSignature(t *testing.T) {
	pub, _, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	trust, err := LoadTrust(writeTrust(t, t.TempDir(), "release", pub))
	if err != nil {
		t.Fatal(err)
	}
	src := writeSourceArchive(t, "fixture", signedArchiveBytes(t, "fixture", "0.1.0", nil, ""))
	_, err = InstallFile(src, dir, filepath.Join(t.TempDir(), "plugins.lock.json"), trust, true)
	if err == nil || !strings.Contains(err.Error(), "unsigned") {
		t.Fatalf("unsigned archive accepted under trust: %v", err)
	}
}

func TestInstallFileRejectsDuplicateAndPinMismatch(t *testing.T) {
	dir := t.TempDir()
	raw := signedArchiveBytes(t, "fixture", "0.1.0", nil, "")
	src := writeSourceArchive(t, "fixture", raw)
	lockPath := filepath.Join(t.TempDir(), "plugins.lock.json")
	trust := devTrust(t)
	if _, err := InstallFile(src, dir, lockPath, trust, true); err != nil {
		t.Fatal(err)
	}
	if _, err := InstallFile(src, dir, lockPath, trust, true); err == nil || !strings.Contains(err.Error(), "already installed") {
		t.Fatalf("duplicate accepted: %v", err)
	}

	otherDir := t.TempDir()
	otherLock := filepath.Join(t.TempDir(), "plugins.lock.json")
	if err := os.WriteFile(otherLock, []byte(`{"pins":{"fixture.mvplugin":"`+strings.Repeat("1", 64)+`"}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := InstallFile(src, otherDir, otherLock, trust, true); err == nil || !strings.Contains(err.Error(), "pinned") {
		t.Fatalf("pin mismatch accepted: %v", err)
	}
}

func TestInstallFileRollsBackWhenLockCommitFails(t *testing.T) {
	dir := t.TempDir()
	lockPath := filepath.Join(dir, "lock-dir")
	if err := os.Mkdir(lockPath, 0o700); err != nil {
		t.Fatal(err)
	}
	src := writeSourceArchive(t, "fixture", signedArchiveBytes(t, "fixture", "0.1.0", nil, ""))
	if _, err := InstallFile(src, dir, lockPath, devTrust(t), true); err == nil {
		t.Fatal("expected lock commit failure")
	}
	if _, err := os.Lstat(filepath.Join(dir, "fixture.mvplugin")); !os.IsNotExist(err) {
		t.Fatalf("archive left behind after failed commit: %v", err)
	}
}

func TestInstallFileEnforcesMinMillivolt(t *testing.T) {
	dir := t.TempDir()
	module := fixtureModule()
	manifest := &PluginManifest{
		ID:           "fixture",
		Version:      "0.1.0",
		ABI:          "v1",
		MinMillivolt: "99.0.0",
		Capabilities: []string{"log"},
		Module:       PackageModuleName,
		ModuleSHA256: pluginHash(module),
		License:      "MIT",
	}
	raw := makePackageZip(t,
		packageZipEntry{name: PackageManifestName, data: []byte(mustManifestJSON(t, manifest))},
		packageZipEntry{name: PackageModuleName, data: module},
	)
	src := writeSourceArchive(t, "fixture", raw)
	lockPath := filepath.Join(t.TempDir(), "plugins.lock.json")
	_, err := InstallFile(src, dir, lockPath, devTrust(t), true)
	if err == nil || !strings.Contains(err.Error(), "requires millivolt") {
		t.Fatalf("version floor not enforced at install: %v", err)
	}
	if _, err := os.Lstat(filepath.Join(dir, "fixture.mvplugin")); !os.IsNotExist(err) {
		t.Fatalf("refused install wrote the archive: %v", err)
	}
}

func TestInstallFileRejectsSymlinkSourceAndStalePrevious(t *testing.T) {
	dir := t.TempDir()
	raw := signedArchiveBytes(t, "fixture", "0.1.0", nil, "")
	src := writeSourceArchive(t, "fixture", raw)
	lockPath := filepath.Join(t.TempDir(), "plugins.lock.json")
	link := filepath.Join(t.TempDir(), "link.mvplugin")
	if err := os.Symlink(src, link); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	if _, err := InstallFile(link, dir, lockPath, devTrust(t), true); err == nil {
		t.Fatal("symlink source accepted")
	}

	stale := filepath.Join(dir, "fixture.mvplugin.prev")
	if err := os.WriteFile(stale, []byte("stale"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := InstallFile(src, dir, lockPath, devTrust(t), true); err == nil ||
		!strings.Contains(err.Error(), "stale previous") {
		t.Fatalf("stale previous archive accepted: %v", err)
	}
}

// TestUninstallRemovesArchiveAndMetadata pins the happy-path removal.
//
// Cleanup-failure exemption (R2-C11, GAP9): the post-commit cleanup arm (a
// failed removal of a staged file is a warning, never a mutation error) has
// no deterministic non-root failure injection at this call site. Staging
// (os.CreateTemp plus os.Rename) and cleanup (os.Remove) both need write
// permission on the same pluginDir, so no permission setup can let staging
// succeed while cleanup fails, and no deterministic step between them flips
// that permission. installFilePresent Lstat-refuses symlinks, and the
// no-follow archive rename-over (R3-C1) closed the read-only-dir plus
// symlink trick the recovery injection used to rely on; ENOTEMPTY/EBUSY
// shapes at this call site need a mid-call race or root. The policy itself
// is regression-covered through the shared cleanupAfterCommit owner by
// TestBootRecoveryCleanupFailureIsAWarning (an ENOTEMPTY leftover injected
// at the owner), and TestPostCommitCleanupHasOneOwner pins both cleanup
// sites to that owner.
//
// Double-fault restore exemption (R3-C7, GAP9 class): the arm where the lock
// commit fails AND a rename-back fails has no deterministic non-root
// injection either. Staging and the rename-back both need write permission
// on the same pluginDir, while the Save failure is injected through a
// separate read-only lock directory; no deterministic step between staging
// and restore flips pluginDir's permission, and installFilePresent
// Lstat-refuses symlinks, so the archive entry cannot be swapped mid-call.
// The all-failures-named contract is pinned at the shared commitFailure
// owner by TestBootRecoveryCommitFailureNamesRestoreFailure and by the
// "restore failed" single-owner line in TestCoreRefusalVocabularyHasOneOwner;
// the feasible single-fault arm (Save fails, both rename-backs succeed) is
// TestUninstallRestoresStagedFilesOnCommitFailure.
func TestUninstallRemovesArchiveAndMetadata(t *testing.T) {
	dir := t.TempDir()
	src := writeSourceArchive(t, "fixture", signedArchiveBytes(t, "fixture", "0.1.0", nil, ""))
	lockPath := filepath.Join(t.TempDir(), "plugins.lock.json")
	if _, err := InstallFile(src, dir, lockPath, devTrust(t), true); err != nil {
		t.Fatal(err)
	}
	prev := filepath.Join(dir, "fixture.mvplugin.prev")
	if err := os.WriteFile(prev, []byte("previous"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := Uninstall(dir, lockPath, "fixture"); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{filepath.Join(dir, "fixture.mvplugin"), prev} {
		if _, err := os.Lstat(path); !os.IsNotExist(err) {
			t.Fatalf("file not removed %q: %v", path, err)
		}
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		if strings.Contains(entry.Name(), "-uninstall-") {
			t.Fatalf("staging file survived uninstall: %s", entry.Name())
		}
	}
	locks, err := LoadLocks(lockPath)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := locks.Install("fixture"); ok {
		t.Fatal("install metadata survived uninstall")
	}
	if _, ok := locks.Pins["fixture.mvplugin"]; ok {
		t.Fatal("pin survived uninstall")
	}
}

func TestUninstallRefusesUnreadableLockDocument(t *testing.T) {
	dir := t.TempDir()
	raw := signedArchiveBytes(t, "fixture", "0.1.0", nil, "")
	src := writeSourceArchive(t, "fixture", raw)
	lockPath := filepath.Join(t.TempDir(), "plugins.lock.json")
	if _, err := InstallFile(src, dir, lockPath, devTrust(t), true); err != nil {
		t.Fatal(err)
	}
	prev := filepath.Join(dir, "fixture.mvplugin.prev")
	if err := os.WriteFile(prev, []byte("previous bytes"), 0o600); err != nil {
		t.Fatal(err)
	}
	// A lock document that cannot be read fails the uninstall closed before
	// any file is staged; the archives stay exactly where they were.
	if err := os.Remove(lockPath); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(lockPath, 0o700); err != nil {
		t.Fatal(err)
	}
	err := Uninstall(dir, lockPath, "fixture")
	if err == nil || !strings.Contains(err.Error(), "not a regular file") {
		t.Fatalf("unreadable lock document accepted: %v", err)
	}
	active, readErr := os.ReadFile(filepath.Join(dir, "fixture.mvplugin"))
	if readErr != nil || string(active) != string(raw) {
		t.Fatalf("active archive touched by the refused uninstall: %v", readErr)
	}
	restoredPrev, readErr := os.ReadFile(prev)
	if readErr != nil || string(restoredPrev) != "previous bytes" {
		t.Fatalf("previous archive touched by the refused uninstall: %v", readErr)
	}
}

func TestUninstallRejectsInvalidAndUnknownID(t *testing.T) {
	dir := t.TempDir()
	lockPath := filepath.Join(t.TempDir(), "plugins.lock.json")
	if err := Uninstall(dir, lockPath, "../escape"); err == nil || !strings.Contains(err.Error(), "invalid plugin id") {
		t.Fatalf("invalid id accepted: %v", err)
	}
	if err := Uninstall(dir, lockPath, "absent"); err == nil || !strings.Contains(err.Error(), "not installed") {
		t.Fatalf("unknown id accepted: %v", err)
	}
	if err := Uninstall("", "", "absent"); !errors.Is(err, errPluginStorageUnconfigured) {
		t.Fatalf("unconfigured storage = %v, want the named owner", err)
	}
}

// TestUninstallStagingFailureRestoresStagedArchive pins the staging-failure
// early return through the shared surfacing owner (R3-C7): the active
// archive is already staged when the previous entry refuses (a planted
// symlink is not a regular file), so the staged active must rename back
// through the same aggregation, and the refusal names the staging cause
// without the restore wrap because the restore succeeded.
func TestUninstallStagingFailureRestoresStagedArchive(t *testing.T) {
	dir := t.TempDir()
	raw := signedArchiveBytes(t, "fixture", "0.1.0", nil, "")
	src := writeSourceArchive(t, "fixture", raw)
	lockPath := filepath.Join(t.TempDir(), "plugins.lock.json")
	if _, err := InstallFile(src, dir, lockPath, devTrust(t), true); err != nil {
		t.Fatal(err)
	}
	prevPath := filepath.Join(dir, "fixture.mvplugin.prev")
	if err := os.Symlink(filepath.Join(t.TempDir(), "target"), prevPath); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	err := Uninstall(dir, lockPath, "fixture")
	if err == nil || !strings.Contains(err.Error(), "not a regular file") {
		t.Fatalf("symlinked previous entry accepted: %v", err)
	}
	if strings.Contains(err.Error(), "restore failed") {
		t.Fatalf("successful restore wrapped the staging error: %v", err)
	}
	active, readErr := os.ReadFile(filepath.Join(dir, "fixture.mvplugin"))
	if readErr != nil || string(active) != string(raw) {
		t.Fatalf("staged active archive not restored: %v", readErr)
	}
	entries, readErr := os.ReadDir(dir)
	if readErr != nil {
		t.Fatal(readErr)
	}
	for _, entry := range entries {
		if strings.Contains(entry.Name(), "-uninstall-") {
			t.Fatalf("staging file survived the refused uninstall: %s", entry.Name())
		}
	}
}

// requireSingleOwnerLine scans the package's production sources and requires
// each phrase to appear exactly once, on a line naming its owner. The
// physical package directory holds only production sources (the tests live
// in tests/_go), so the scan sees exactly the code the gate compiles. Include
// the surrounding quotes in a phrase to pin an exact string literal rather
// than prose.
func requireSingleOwnerLine(t *testing.T, owners map[string]string) {
	t.Helper()
	entries, err := os.ReadDir(".")
	if err != nil {
		t.Fatal(err)
	}
	counts := map[string]int{}
	ownerLine := map[string]bool{}
	for _, entry := range entries {
		name := entry.Name()
		if entry.IsDir() || !strings.HasSuffix(name, ".go") {
			continue
		}
		raw, err := os.ReadFile(name)
		if err != nil {
			t.Fatal(err)
		}
		for _, line := range strings.Split(string(raw), "\n") {
			for phrase, owner := range owners {
				if strings.Contains(line, phrase) {
					counts[phrase]++
					if strings.Contains(line, owner) {
						ownerLine[phrase] = true
					}
				}
			}
		}
	}
	for phrase, owner := range owners {
		if counts[phrase] != 1 || !ownerLine[phrase] {
			t.Errorf("phrase %q appears %d times (owner line present: %v), want exactly once on %s",
				phrase, counts[phrase], ownerLine[phrase], owner)
		}
	}
}

// TestCoreRefusalVocabularyHasOneOwner is the B11 drift detector (R2-C17):
// each shared core refusal wording lives exactly once in the package's
// production sources, on its named owner's declaration, so a re-spelled
// literal at any call site reddens this pin.
func TestCoreRefusalVocabularyHasOneOwner(t *testing.T) {
	requireSingleOwnerLine(t, map[string]string{
		`"plugin dir and lock file are required"`:   "errPluginStorageUnconfigured",
		`"plugin source fetcher is not configured"`: "errPluginSourceUnconfigured",
		`"invalid plugin id %q"`:                    "errInvalidPluginID",
		`"plugin %q is not installed"`:              "errPluginNotInstalled",
		// The failed-commit restore wrap lives once, on commitFailure's
		// all-failures join line (strings.Join names every restore failure;
		// a re-spelled firstErr-only wrap beside it reddens the pin, R3-C7).
		"restore failed": "strings.Join",
		// The github: source scheme prefix is one fact with one spelling
		// (R7-C18); a sixth literal reddens this pin.
		`"github:"`: "sourceSchemeGitHub",
	})
}

// TestPostCommitCleanupHasOneOwner is the R2-C11 grep pin: every post-commit
// cleanup site (Uninstall, recoverArchive and the boot staging sweep) calls
// the one cleanup policy owner, so the recovery failure-injection regression
// covers the shared mechanism. A re-inlined cleanup loop reddens the pin.
func TestPostCommitCleanupHasOneOwner(t *testing.T) {
	requireSingleOwnerLine(t, map[string]string{
		"removing staged file":                 "cleanupAfterCommit",
		"removing the previous archive failed": "cleanupAfterCommit",
		"removing staged entry":                "cleanupAfterCommit",
	})
}

// TestConcurrentInstallSameID is the R1-13 regression: parallel installs of
// one id must serialize so exactly one succeeds and every other caller gets
// the already-installed refusal. The PR's unsynchronized check-then-rename let
// every caller pass the existence check and report success (failing-first
// evidence captured with the fence removed).
func TestConcurrentInstallSameID(t *testing.T) {
	dir := t.TempDir()
	raw := signedArchiveBytes(t, "fixture", "0.1.0", nil, "")
	src := writeSourceArchive(t, "fixture", raw)
	lockPath := filepath.Join(t.TempDir(), "plugins.lock.json")
	trust := devTrust(t)

	const callers = 8
	var wg sync.WaitGroup
	start := make(chan struct{})
	results := make(chan error, callers)
	for i := 0; i < callers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			_, err := InstallFile(src, dir, lockPath, trust, true)
			results <- err
		}()
	}
	close(start)
	wg.Wait()
	close(results)
	successes := 0
	for err := range results {
		if err == nil {
			successes++
			continue
		}
		if !strings.Contains(err.Error(), "already installed") {
			t.Fatalf("concurrent install refusal = %v, want already-installed", err)
		}
	}
	if successes != 1 {
		t.Fatalf("%d concurrent installs succeeded, want exactly 1", successes)
	}
	locks, err := LoadLocks(lockPath)
	if err != nil {
		t.Fatal(err)
	}
	if len(locks.Installs) != 1 {
		t.Fatalf("install count = %d, want 1", len(locks.Installs))
	}
	active, err := os.ReadFile(filepath.Join(dir, "fixture.mvplugin"))
	if err != nil || string(active) != string(raw) {
		t.Fatalf("active archive corrupted by the race: %v", err)
	}
}

// TestConcurrentInstallDistinctIDs proves the fence does not lose lock
// updates: every distinct install commits its own pin and install record.
func TestConcurrentInstallDistinctIDs(t *testing.T) {
	dir := t.TempDir()
	lockPath := filepath.Join(t.TempDir(), "plugins.lock.json")
	trust := devTrust(t)
	const callers = 8
	var wg sync.WaitGroup
	start := make(chan struct{})
	errs := make(chan error, callers)
	for i := 0; i < callers; i++ {
		id := fmt.Sprintf("fixture-%d", i)
		src := writeSourceArchive(t, id, signedArchiveBytes(t, id, "0.1.0", nil, ""))
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			_, err := InstallFile(src, dir, lockPath, trust, true)
			errs <- err
		}()
	}
	close(start)
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatalf("distinct concurrent install failed: %v", err)
		}
	}
	locks, err := LoadLocks(lockPath)
	if err != nil {
		t.Fatal(err)
	}
	if len(locks.Installs) != callers || len(locks.Pins) != callers {
		t.Fatalf("lost lock updates: %d installs, %d pins, want %d each", len(locks.Installs), len(locks.Pins), callers)
	}
}

func TestInstallSourceRequiresTrustAndFetcher(t *testing.T) {
	dir := t.TempDir()
	lockPath := filepath.Join(t.TempDir(), "plugins.lock.json")
	if _, err := InstallSource(context.Background(), "github:owner/repo@0.1.0", dir, lockPath, devTrust(t), fakeSource{}); err == nil ||
		!strings.Contains(err.Error(), "plugin_trust_file") {
		t.Fatalf("untrusted source install accepted: %v", err)
	}
	_, key, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	trust := trustedTestTrust(t, key)
	if _, err := InstallSource(context.Background(), "github:owner/repo@0.1.0", dir, lockPath, trust, nil); !errors.Is(err, errPluginSourceUnconfigured) {
		t.Fatalf("missing fetcher = %v, want the named owner", err)
	}
}

func TestInstallSourceInstallsVerifiedArchive(t *testing.T) {
	_, key, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	lockPath := filepath.Join(t.TempDir(), "plugins.lock.json")
	raw := signedArchiveBytes(t, "fixture", "0.1.0", key, "release")
	fetched := FetchedPlugin{Raw: raw, Source: "github:owner/repo@v0.1.0", ResolvedVersion: "0.1.0"}
	report, err := InstallSource(context.Background(), "github:owner/repo@latest", dir, lockPath, trustedTestTrust(t, key), fakeSource{fetched: fetched})
	if err != nil {
		t.Fatal(err)
	}
	if report.Signature != "verified" || report.ID != "fixture" {
		t.Fatalf("report = %+v", report)
	}
	locks, err := LoadLocks(lockPath)
	if err != nil {
		t.Fatal(err)
	}
	state, ok := locks.Install("fixture")
	if !ok || state.Source != "github:owner/repo@v0.1.0" || state.ResolvedVersion != "0.1.0" {
		t.Fatalf("install state = %+v, %v", state, ok)
	}
	// An unsigned candidate under configured trust never installs.
	unsigned := signedArchiveBytes(t, "other", "0.1.0", nil, "")
	_, err = InstallSource(context.Background(), "github:owner/repo@latest", dir, lockPath, trustedTestTrust(t, key),
		fakeSource{fetched: FetchedPlugin{Raw: unsigned, Source: "github:owner/repo@v0.1.0", ResolvedVersion: "0.1.0"}})
	if err == nil || !strings.Contains(err.Error(), "unsigned") {
		t.Fatalf("unsigned source install accepted: %v", err)
	}
}
