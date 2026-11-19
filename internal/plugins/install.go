package plugins

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"github.com/LLM-4-People/millivolt/internal/atomicfile"
	"github.com/LLM-4-People/millivolt/internal/logging"
)

// mutationMu serializes every plugin mutation's check-and-commit across the
// process: InstallFile, InstallSource, Uninstall, Update, Rollback, Pin and
// boot recovery. The lock document is a read-modify-write of one file; without
// this fence two concurrent same-id installs both pass the existence check,
// the second rename silently replaces the first and both report success
// (R1-13). Every holder re-reads the committed lock document inside the fence
// and commits through atomicfile/Save rename-over, so a commit can never
// overwrite a newer mutation's state and no live file is ever removed before
// its replacement is renamed into place.
var mutationMu sync.Mutex

// Core refusal vocabulary: one named owner per refusal fact shared by the
// install, uninstall, update, rollback and source boundaries, so a wording
// cannot drift between call sites (B11, the domain layer of the transport
// guards in cmd/proxy/plugins.go). The package suite's drift detector pins
// each literal to its single owner.
var (
	errPluginStorageUnconfigured = errors.New("plugin dir and lock file are required")
	errPluginSourceUnconfigured  = errors.New("plugin source fetcher is not configured")
)

func errInvalidPluginID(id string) error { return fmt.Errorf("invalid plugin id %q", id) }

func errPluginNotInstalled(id string) error { return fmt.Errorf("plugin %q is not installed", id) }

// InstallReport is the non-secret result of one install operation.
type InstallReport struct {
	ID              string `json:"id"`
	Version         string `json:"version"`
	Archive         string `json:"archive"`
	ArchiveSHA256   string `json:"archive_sha256"`
	Signature       string `json:"signature"`
	Pin             string `json:"pin"`
	RestartRequired bool   `json:"restart_required"`
}

// InstallFile validates one local .mvplugin file and installs it as the single
// active archive for its declared plugin id.
func InstallFile(src, pluginDir, lockPath string, trust *Trust, allowUnsigned bool) (InstallReport, error) {
	if err := requireRegularFile(src); err != nil {
		return InstallReport{}, err
	}
	raw, err := ReadBoundedFile(src, MaxPackageArchiveBytes)
	if err != nil {
		return InstallReport{}, fmt.Errorf("plugin source: %w", err)
	}
	mutationMu.Lock()
	defer mutationMu.Unlock()
	return installRawLocked(raw, pluginDir, lockPath, "local", trust, allowUnsigned)
}

// installRawLocked is the one install check-and-commit, called with mutationMu
// held. The source bytes are already bounded by the caller (a local file read
// or a capped remote fetch), so no staging copy is needed: the archive commit
// is one atomic rename-over through the atomicfile owner.
func installRawLocked(raw []byte, pluginDir, lockPath, source string, trust *Trust, allowUnsigned bool) (InstallReport, error) {
	if pluginDir == "" || lockPath == "" {
		return InstallReport{}, errPluginStorageUnconfigured
	}
	if err := RequirePlainDir(pluginDir); err != nil {
		return InstallReport{}, err
	}
	if err := RequirePlainDir(filepath.Dir(lockPath)); err != nil {
		return InstallReport{}, err
	}
	pkg, err := ReadPackage(raw)
	if err != nil {
		return InstallReport{}, err
	}
	signature, err := installSignature(pkg.Manifest, trust, allowUnsigned)
	if err != nil {
		return InstallReport{}, err
	}
	if err := CheckMinMillivolt(pkg.Manifest.MinMillivolt); err != nil {
		return InstallReport{}, err
	}

	id := pkg.Manifest.ID
	archiveName := PackageArchiveName(id)
	if !packagePinPattern.MatchString(archiveName) {
		return InstallReport{}, fmt.Errorf("plugin id %q is not a valid archive name", id)
	}
	active := filepath.Join(pluginDir, archiveName)
	previous := filepath.Join(pluginDir, previousArchiveName(id))
	if _, err := os.Lstat(active); err == nil {
		return InstallReport{}, fmt.Errorf("plugin %q is already installed", id)
	} else if !errors.Is(err, os.ErrNotExist) {
		return InstallReport{}, err
	}
	if _, err := os.Lstat(previous); err == nil {
		return InstallReport{}, fmt.Errorf("plugin %q has a stale previous archive", id)
	} else if !errors.Is(err, os.ErrNotExist) {
		return InstallReport{}, err
	}

	locks, err := loadLocksForInstall(lockPath)
	if err != nil {
		return InstallReport{}, err
	}
	if _, exists := locks.Install(id); exists {
		return InstallReport{}, fmt.Errorf("plugin %q is already installed", id)
	}
	if err := locks.Check(archiveName, pkg.ArchiveSHA256); err != nil {
		return InstallReport{}, err
	}

	next := locks.Clone()
	if err := next.SetPin(archiveName, pkg.ArchiveSHA256); err != nil {
		return InstallReport{}, err
	}
	state := stampInstallState(InstallState{
		Version:         pkg.Manifest.Version,
		Archive:         archiveName,
		Source:          source,
		ResolvedVersion: pkg.Manifest.Version,
		ArchiveSHA256:   pkg.ArchiveSHA256,
	})
	if err := next.SetInstall(id, state); err != nil {
		return InstallReport{}, err
	}

	// Crash-consistent commit order: archive first, then the lock document
	// (the W3 recovery pattern). A crash between the two leaves a valid signed
	// archive the next boot loads; a failed lock commit removes the archive we
	// just created, and a failed removal is surfaced, never swallowed. The
	// no-follow rename-over also closes the Lstat-to-write window: a link
	// planted after the existence check is replaced, never written through.
	if err := atomicfile.WriteFileNoFollow(active, raw, 0o600); err != nil {
		return InstallReport{}, err
	}
	if err := next.Save(lockPath); err != nil {
		return InstallReport{}, commitFailure(err, restoreArchive(active, nil, false))
	}
	return InstallReport{
		ID:              id,
		Version:         pkg.Manifest.Version,
		Archive:         archiveName,
		ArchiveSHA256:   pkg.ArchiveSHA256,
		Signature:       signature,
		Pin:             pinUpdated,
		RestartRequired: true,
	}, nil
}

// Uninstall removes the active archive, the rollback archive and the install
// record for one plugin id. Present archives are staged aside by rename into
// private siblings instead of heap-buffering up to two archive caps (R1-35,
// the backup owner's file-backed staging pattern); a failed lock commit
// renames them back and surfaces every restore failure through the shared
// commitFailure owner, so a half-restored directory is never a clean refusal.
func Uninstall(pluginDir, lockPath, id string) error {
	mutationMu.Lock()
	defer mutationMu.Unlock()
	if !pluginIDPattern.MatchString(id) {
		return errInvalidPluginID(id)
	}
	if pluginDir == "" || lockPath == "" {
		return errPluginStorageUnconfigured
	}
	if err := RequirePlainDir(pluginDir); err != nil {
		return err
	}
	if err := RequirePlainDir(filepath.Dir(lockPath)); err != nil {
		return err
	}

	locks, err := loadLocksForInstall(lockPath)
	if err != nil {
		return err
	}
	state, ok := locks.Install(id)
	if !ok {
		return errPluginNotInstalled(id)
	}
	active := filepath.Join(pluginDir, state.Archive)
	previous := filepath.Join(pluginDir, previousArchiveName(id))

	type stagedFile struct{ orig, staged string }
	var staged []stagedFile
	// restore aggregates every rename-back failure with per-file context and
	// returns the aggregate without logging: commitFailure is the one owner
	// that logs and names restore failures after a failed commit (R3-C7).
	restore := func() error {
		var failures []error
		for _, file := range staged {
			if err := os.Rename(file.staged, file.orig); err != nil {
				failures = append(failures, fmt.Errorf("uninstall restore of %s: %w", filepath.Base(file.orig), err))
			}
		}
		return errors.Join(failures...)
	}
	for _, path := range []string{active, previous} {
		present, err := installFilePresent(path)
		if err != nil {
			return commitFailure(err, restore())
		}
		if !present {
			continue
		}
		tmp, err := os.CreateTemp(pluginDir, "."+filepath.Base(path)+"-uninstall-*")
		if err != nil {
			return commitFailure(err, restore())
		}
		tmp.Close()
		if err := os.Rename(path, tmp.Name()); err != nil {
			os.Remove(tmp.Name())
			return commitFailure(err, restore())
		}
		staged = append(staged, stagedFile{orig: path, staged: tmp.Name()})
	}

	next := locks.Clone()
	next.RemovePin(state.Archive)
	next.RemoveInstall(id)
	if err := next.Save(lockPath); err != nil {
		return commitFailure(err, restore())
	}
	// Post-commit cleanup: the uninstall already committed, so a failed
	// removal is a warning, never a mutation error (R1-35).
	for _, file := range staged {
		cleanupAfterCommit(file.staged, fmt.Sprintf("plugins: uninstalled %s but removing staged file %s failed", id, filepath.Base(file.staged)))
	}
	return nil
}

// Report label vocabulary. installSignature owns the signature
// classification, and every install/update/rollback report reads these
// constants, so the operator-facing labels have one owner (B1).
const (
	signatureVerified   = "verified"
	signatureUnverified = "unverified"
	signatureUnsigned   = "unsigned"
	pinUpdated          = "updated"
)

func installSignature(manifest *PluginManifest, trust *Trust, allowUnsigned bool) (string, error) {
	if trust.Configured() {
		if err := trust.Verify(manifest); err != nil {
			return "", err
		}
		return signatureVerified, nil
	}
	if !allowUnsigned {
		return "", fmt.Errorf("unsigned plugin packages are not allowed by this source")
	}
	if manifest.Signer != "" {
		return signatureUnverified, nil
	}
	return signatureUnsigned, nil
}

func loadLocksForInstall(path string) (*Locks, error) {
	locks, err := LoadLocks(path)
	if err == nil {
		return locks, nil
	}
	if errors.Is(err, os.ErrNotExist) {
		return &Locks{Pins: map[string]string{}, Installs: map[string]InstallState{}}, nil
	}
	return nil, err
}

// RequirePlainDir refuses a path that is not a plain directory: a symlink,
// a file or a missing entry never passes. The install core and the operator
// inbox scan share this one check.
func RequirePlainDir(path string) error {
	info, err := os.Lstat(path)
	if err != nil {
		return err
	}
	if !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("%q is not a plain directory", path)
	}
	return nil
}

func requireRegularFile(path string) error {
	info, err := os.Lstat(path)
	if err != nil {
		return err
	}
	if !IsRegularFileInfo(info) {
		return fmt.Errorf("%q is not a regular file", path)
	}
	return nil
}

// installFilePresent reports whether path names a regular file. A missing
// file is absence, not an error; a symlink or special file is refused so a
// mutation never stages or removes something it did not validate.
func installFilePresent(path string) (bool, error) {
	info, err := os.Lstat(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return false, nil
		}
		return false, err
	}
	if !IsRegularFileInfo(info) {
		return false, fmt.Errorf("%q is not a regular file", path)
	}
	return true, nil
}

// cleanupAfterCommit owns the post-commit cleanup policy: removing a
// leftover after the mutation already committed is best effort, and a
// failed removal is a logged warning, never a mutation error (R1-35). A
// missing file is already clean. The caller supplies the warning text
// naming its mutation and leftover; Uninstall and recoverArchive share
// this one owner, so the recovery failure-injection regression covers both.
func cleanupAfterCommit(path, warning string) {
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		logging.Printf("", "%s: %v", warning, err)
	}
}

// restoreArchive puts the pre-mutation bytes back after a failed commit, or
// removes a file the mutation created when none existed before. The no-follow
// rename-over owner keeps the restore atomic and never writes through a link
// planted at the archive entry (R3-C1); the error is returned so the caller
// surfaces it instead of swallowing a half-restored directory (R1-13).
func restoreArchive(path string, raw []byte, had bool) error {
	if !had {
		if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		return nil
	}
	return atomicfile.WriteFileNoFollow(path, raw, 0o600)
}

// commitFailure combines the primary commit error with any restore failures.
// Every restore failure is logged and named in the returned error, so a
// half-restored directory is never reported as a clean refusal.
func commitFailure(err error, restores ...error) error {
	var failures []string
	for _, restoreErr := range restores {
		if restoreErr != nil {
			logging.Printf("", "plugins: restore after failed commit: %v", restoreErr)
			failures = append(failures, restoreErr.Error())
		}
	}
	if len(failures) > 0 {
		return fmt.Errorf("%w; restore failed: %s", err, strings.Join(failures, "; "))
	}
	return err
}
