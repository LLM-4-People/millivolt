package plugins

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"github.com/LLM-4-People/millivolt/internal/atomicfile"
	"github.com/LLM-4-People/millivolt/internal/boundedread"
	"github.com/LLM-4-People/millivolt/internal/logging"
)

// mutationMu serializes every plugin mutation's check-and-commit and the
// process-lifetime plugin_dir claim registry across the process. Its holders
// fall in four categories: the install path (InstallFile and InstallSource,
// the Uninstall, staging-sweep and boot-adoption helpers), the committed-state
// transitions (Update, Rollback and Pin), the archive recovery and
// pending-transaction reconciliation (recoverArchive and
// reconcileArchiveCommits), and the claim registry (ClaimDir and ReleaseDir).
// The lock document is a read-modify-write of one file;
// without this fence two concurrent same-id installs both pass the existence
// check, the second rename silently replaces the first and both report success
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
	errPluginStorageUnconfigured = NewRefusal(errors.New("plugin dir and lock file are required"))
	errPluginSourceUnconfigured  = NewRefusal(errors.New("plugin source fetcher is not configured"))
)

func errInvalidPluginID(id string) error { return NewRefusal(fmt.Errorf("invalid plugin id %q", id)) }

const errPluginNotInstalledFormat = "plugin %q is not installed"

func errPluginNotInstalled(id string) error {
	return NewRefusal(fmt.Errorf(errPluginNotInstalledFormat, id))
}

// Uninstall staging facts. uninstallStagingInfix is the one staging-name infix
// fact: Uninstall's CreateTemp pattern and the boot sweep's matcher compose
// from it, so the staged names and their reconciliation cannot drift apart.
// maxUninstallStagingFiles caps the staging entries one boot sweep reconciles:
// an uninstall stages at most the active and the previous archive per plugin,
// so the bound derives from the module cap. Both are internal guardrails, not
// operator tunables.
const (
	uninstallStagingInfix    = "-uninstall-"
	maxUninstallStagingFiles = 2 * MaxPluginFiles
)

// sourceBoot is the install-source label for an archive boot adopted into the
// lock: the bytes were placed in plugin_dir outside any operator mutation (a
// crash between an install's archive write and its lock commit, or a documented
// boot placement), and boot recorded them after the full static boot policy.
const sourceBoot = "boot"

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
	raw, err := readBoundedInput(src, MaxPackageArchiveBytes)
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
	if err := requirePluginStorageDirs(pluginDir, lockPath); err != nil {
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
		return InstallReport{}, NewRefusal(fmt.Errorf("plugin id %q is not a valid archive name", id))
	}
	active := filepath.Join(pluginDir, archiveName)
	previous := filepath.Join(pluginDir, previousArchiveName(id))
	if _, err := os.Lstat(active); err == nil {
		return InstallReport{}, NewRefusal(fmt.Errorf("plugin %q is already installed", id))
	} else if !errors.Is(err, os.ErrNotExist) {
		return InstallReport{}, err
	}
	if _, err := os.Lstat(previous); err == nil {
		return InstallReport{}, NewRefusal(fmt.Errorf("plugin %q has a stale previous archive", id))
	} else if !errors.Is(err, os.ErrNotExist) {
		return InstallReport{}, err
	}

	locks, err := LoadLocks(lockPath)
	if err != nil {
		return InstallReport{}, err
	}
	if _, exists := locks.Install(id); exists {
		return InstallReport{}, NewRefusal(fmt.Errorf("plugin %q is already installed", id))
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
	if err := requirePluginStorageDirs(pluginDir, lockPath); err != nil {
		return err
	}

	locks, err := LoadLocks(lockPath)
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
		tmp, err := os.CreateTemp(pluginDir, "."+filepath.Base(path)+uninstallStagingInfix+"*")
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

// uninstallStagingOriginal returns the original archive filename one uninstall
// staging entry was renamed from, or false when name is not a staging name.
// The shape composes from the format facts: a leading dot, the active or
// previous archive name (packagePinPattern owns the id grammar and the archive
// suffix), the staging infix and CreateTemp's decimal sequence. The LAST infix
// occurrence separates the sequence, so an id containing the infix still
// parses. This is a name match only: the caller validates the entry kind
// before touching anything, so a staging-named symlink is never followed.
func uninstallStagingOriginal(name string) (string, bool) {
	if !strings.HasPrefix(name, ".") {
		return "", false
	}
	base := name[1:]
	idx := strings.LastIndex(base, uninstallStagingInfix)
	if idx < 0 {
		return "", false
	}
	orig, sequence := base[:idx], base[idx+len(uninstallStagingInfix):]
	if sequence == "" {
		return "", false
	}
	for _, c := range sequence {
		if c < '0' || c > '9' {
			return "", false
		}
	}
	if packagePinPattern.MatchString(orig) {
		return orig, true
	}
	if active, ok := strings.CutSuffix(orig, previousArchiveSuffix); ok && packagePinPattern.MatchString(active) {
		return orig, true
	}
	return "", false
}

// listUninstallStaging is the shared bounded name enumeration used by the boot
// sweep and the read-only static preflight.
func listUninstallStaging(pluginDir string) ([]os.DirEntry, error) {
	tooMany := NewRefusal(fmt.Errorf("plugin dir: more than %d uninstall staging entries", maxUninstallStagingFiles))
	entries, err := boundedread.ListDir(pluginDir, maxUninstallStagingFiles,
		func(entry os.DirEntry) bool {
			_, ok := uninstallStagingOriginal(entry.Name())
			return ok
		},
		func() error { return tooMany })
	if err != nil {
		if errors.Is(err, tooMany) {
			return nil, err
		}
		return nil, fmt.Errorf("plugin dir %q: %w", pluginDir, err)
	}
	return entries, nil
}

// uninstallStagingRestores is the one committed-lock decision for a staged
// archive. originalPresent describes the effective next-boot view; when the
// original is absent and still recorded, the pre-commit uninstall is undone.
func uninstallStagingRestores(locks *Locks, orig string, originalPresent bool) bool {
	if originalPresent {
		return false
	}
	active := strings.TrimSuffix(orig, previousArchiveSuffix)
	state, recorded := locks.Install(archiveID(active))
	return recorded && (state.Archive == orig ||
		(state.Previous != nil && state.Previous.Archive == orig))
}

// sweepUninstallStaging reconciles the private staging entries a crashed
// uninstall left behind, immediately before the boot scan so a restored
// archive loads on the same boot (H2). The committed lock decides each entry:
// when it records the original and the original is absent, the staging entry
// is renamed back (the uninstall never committed); otherwise the entry is
// post-commit debris and is removed through the shared cleanup policy. The
// lock document is never written. Only regular files are touched, through the
// entry's own lstat-backed Info, so a staging-named symlink or special file is
// left alone. A restore failure fails boot; a delete failure is a logged
// warning. The bounded listing caps matching staging names and refuses cap+1
// with a named error before anything is deleted. No configured lock path means
// no committed state to reconcile against, so the sweep skips.
func sweepUninstallStaging(pluginDir, lockPath string) error {
	if lockPath == "" {
		return nil
	}
	mutationMu.Lock()
	defer mutationMu.Unlock()
	entries, err := listUninstallStaging(pluginDir)
	if err != nil {
		return err
	}
	if len(entries) == 0 {
		return nil
	}
	locks, err := LoadLocks(lockPath)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		name := entry.Name()
		orig, _ := uninstallStagingOriginal(name)
		info, err := entry.Info()
		if err != nil {
			return fmt.Errorf("uninstall staging %q: %w", name, err)
		}
		if !IsRegularFileInfo(info) {
			continue
		}
		original := filepath.Join(pluginDir, orig)
		present, err := installFilePresent(original)
		if err != nil {
			return fmt.Errorf("uninstall staging %q: %w", name, err)
		}
		staged := filepath.Join(pluginDir, name)
		if uninstallStagingRestores(locks, orig, present) {
			// Rename replaces the directory entry without following anything
			// planted at the original name.
			if err := os.Rename(staged, original); err != nil {
				return fmt.Errorf("uninstall staging %q: restore of %s: %w", name, orig, err)
			}
			continue
		}
		cleanupAfterCommit(staged, fmt.Sprintf("plugins: sweep removing staged entry %s failed", name))
	}
	return nil
}

// adoptVerifiedArchive records one verified active archive that boot found
// without an install record: the missing second half of an install whose lock
// commit never landed, or a documented boot placement (H2 W1). The caller
// (LoadDirWithPolicy) has already applied the full static boot policy - shape,
// trust, committed pins and the duplicate-id refusal - and the committed pin
// and version floor are re-checked inside the fence before any write. Only the
// lock document is written, atomically through Save; the archive bytes are
// never rewritten. A failed commit fails boot: an unrecorded archive is never
// loaded. An existing record is never overwritten, a .wasm pair never reaches
// this helper (InstallState requires the archive name), and no configured lock
// path means nothing to adopt into.
func (r *Runtime) adoptVerifiedArchive(name string, manifest *PluginManifest, digest string, locks *Locks) error {
	if r.lockPath == "" {
		return nil
	}
	mutationMu.Lock()
	defer mutationMu.Unlock()
	committed, err := LoadLocks(r.lockPath)
	if err != nil {
		return err
	}
	id := archiveID(name)
	if _, exists := committed.Install(id); exists {
		return nil
	}
	if err := committed.Check(name, digest); err != nil {
		return err
	}
	if err := CheckMinMillivolt(manifest.MinMillivolt); err != nil {
		return err
	}
	next := committed.Clone()
	if err := next.SetPin(name, digest); err != nil {
		return err
	}
	if err := next.SetInstall(id, stampInstallState(InstallState{
		Version:         manifest.Version,
		Archive:         name,
		Source:          sourceBoot,
		ResolvedVersion: manifest.Version,
		ArchiveSHA256:   digest,
	})); err != nil {
		return err
	}
	if err := next.Save(r.lockPath); err != nil {
		return err
	}
	if locks != nil {
		*locks = *next
	}
	logging.Printf("", "plugins: adopted boot-placed archive %s (version %s) into the install lock", name, manifest.Version)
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
		return "", NewRefusal(fmt.Errorf("unsigned plugin packages are not allowed by this source"))
	}
	if manifest.Signer != "" {
		return signatureUnverified, nil
	}
	return signatureUnsigned, nil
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
		return NewRefusal(fmt.Errorf("%q is not a plain directory", path))
	}
	return nil
}

// requirePluginStorageDirs is the one plain-dir precondition every plugin
// mutator shares inside the mutation fence: the plugin directory and the lock
// file's parent must both be plain directories, so a mutation never stages,
// replaces or removes through a symlink, file or missing entry it did not
// validate. It is distinct from the transport-level configured-key check
// (cmd/proxy requirePluginStorage) and from the inbox scan's own RequirePlainDir
// on plugin_inbox_dir, which guards a different directory.
func requirePluginStorageDirs(pluginDir, lockPath string) error {
	if err := RequirePlainDir(pluginDir); err != nil {
		return err
	}
	return RequirePlainDir(filepath.Dir(lockPath))
}

func requireRegularFile(path string) error {
	info, err := os.Lstat(path)
	if err != nil {
		return err
	}
	if !IsRegularFileInfo(info) {
		return NewRefusal(fmt.Errorf("%q is not a regular file", path))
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
		return false, NewRefusal(fmt.Errorf("%q is not a regular file", path))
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

// CommitError marks a commit-stage or storage failure: a mutation could not
// durably write its archives or lock document, or restore them after a failed
// commit. It is a server-side fault (the operator's storage, not the client's
// request), so the admin status owner maps it to 500 while a domain refusal
// stays 400. commitFailure is the one constructor; Unwrap preserves the primary
// cause for errors.Is.
type CommitError struct {
	Err error
}

func (e *CommitError) Error() string { return e.Err.Error() }
func (e *CommitError) Unwrap() error { return e.Err }

// commitFailure combines the primary commit error with any restore failures.
// Every restore failure is logged and named in the returned error, so a
// half-restored directory is never reported as a clean refusal. The result is
// always a CommitError so the admin boundary classifies it as a server fault.
func commitFailure(err error, restores ...error) error {
	var failures []string
	for _, restoreErr := range restores {
		if restoreErr != nil {
			logging.Printf("", "plugins: restore after failed commit: %v", restoreErr)
			failures = append(failures, restoreErr.Error())
		}
	}
	if len(failures) > 0 {
		return &CommitError{Err: fmt.Errorf("%w; restore failed: %s", err, strings.Join(failures, "; "))}
	}
	return &CommitError{Err: err}
}
