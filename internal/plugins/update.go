package plugins

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	millivolt "github.com/LLM-4-People/millivolt"
	"github.com/LLM-4-People/millivolt/internal/atomicfile"
)

// UpdateCandidate is a newer release discovered for an installed plugin.
type UpdateCandidate struct {
	ID              string `json:"id"`
	CurrentVersion  string `json:"current_version"`
	Version         string `json:"version"`
	Source          string `json:"source"`
	ResolvedVersion string `json:"resolved_version"`
}

// CapabilityChanges reports permission changes in an update.
type CapabilityChanges struct {
	Added   []string `json:"added,omitempty"`
	Removed []string `json:"removed,omitempty"`
}

// UpdateRequest is the operator command for one staged plugin update.
type UpdateRequest struct {
	ID                      string `json:"id"`
	Source                  string `json:"source,omitempty"`
	ConfirmCapabilityChange bool   `json:"confirm_capability_change,omitempty"`
	AllowDowngrade          bool   `json:"allow_downgrade,omitempty"`
}

// UpdateReport is the non-secret result of one staged update.
type UpdateReport struct {
	ID                string            `json:"id"`
	FromVersion       string            `json:"from_version"`
	ToVersion         string            `json:"to_version"`
	Archive           string            `json:"archive"`
	ArchiveSHA256     string            `json:"archive_sha256"`
	Signature         string            `json:"signature"`
	Pin               string            `json:"pin"`
	CapabilityChanges CapabilityChanges `json:"capability_changes"`
	RestartRequired   bool              `json:"restart_required"`
}

// RollbackReport is the non-secret result of one rollback.
type RollbackReport struct {
	ID              string `json:"id"`
	Version         string `json:"version"`
	ArchiveSHA256   string `json:"archive_sha256"`
	Signature       string `json:"signature"`
	Pin             string `json:"pin"`
	RestartRequired bool   `json:"restart_required"`
}

// CheckUpdates resolves one installed plugin's source and reports a newer
// stable release. It never mutates archives or lock state. The candidate's
// signature and version floor are verified before it is surfaced: an unsigned
// or wrong-key release is never shown as an available update (R1-36).
func CheckUpdates(ctx context.Context, id, lockPath string, trust *Trust, fetcher SourceFetcher) ([]UpdateCandidate, error) {
	if fetcher == nil {
		return nil, fmt.Errorf("plugin source fetcher is not configured")
	}
	if !pluginIDPattern.MatchString(id) {
		return nil, fmt.Errorf("invalid plugin id %q", id)
	}
	locks, err := loadLocksForInstall(lockPath)
	if err != nil {
		return nil, err
	}
	state, ok := locks.Install(id)
	if !ok {
		return nil, fmt.Errorf("plugin %q is not installed", id)
	}
	if !strings.HasPrefix(state.Source, "github:") {
		return []UpdateCandidate{}, nil
	}
	ref, err := latestSource(state.Source)
	if err != nil {
		return nil, err
	}
	fetched, err := fetcher.Fetch(ctx, ref)
	if err != nil {
		return nil, err
	}
	if fetched.Package.Manifest.ID != id {
		return nil, fmt.Errorf("update id %q does not match installed plugin %q", fetched.Package.Manifest.ID, id)
	}
	if err := trust.Verify(fetched.Package.Manifest); err != nil {
		return nil, err
	}
	if err := CheckMinMillivolt(fetched.Package.Manifest.MinMillivolt); err != nil {
		return nil, err
	}
	comparison, err := millivolt.CompareVersions(fetched.Package.Manifest.Version, state.Version)
	if err != nil {
		return nil, err
	}
	if comparison <= 0 {
		return []UpdateCandidate{}, nil
	}
	return []UpdateCandidate{{
		ID:              id,
		CurrentVersion:  state.Version,
		Version:         fetched.Package.Manifest.Version,
		Source:          fetched.Source,
		ResolvedVersion: fetched.ResolvedVersion,
	}}, nil
}

// Update validates one fetched release and commits it with a one-version
// rollback archive. The network fetch runs outside the mutation fence; every
// check-and-commit step re-reads the committed lock document inside it, so a
// concurrent mutation can never be overwritten (R1-13). A failed commit
// restores the active and previous archives, and restore failures are
// surfaced. Version precedence is the canonical release owner's, never a
// parallel or lexicographic comparison.
func Update(ctx context.Context, req UpdateRequest, pluginDir, lockPath string, trust *Trust, fetcher SourceFetcher) (UpdateReport, error) {
	var report UpdateReport
	if pluginDir == "" || lockPath == "" {
		return report, fmt.Errorf("plugin dir and lock file are required")
	}
	if fetcher == nil {
		return report, fmt.Errorf("plugin source fetcher is not configured")
	}
	if trust == nil || !trust.Configured() {
		return report, fmt.Errorf("remote plugin updates require plugin_trust_file")
	}
	if !pluginIDPattern.MatchString(req.ID) {
		return report, fmt.Errorf("invalid plugin id %q", req.ID)
	}
	// Resolve the default source from the committed state before the fetch.
	// The fence re-reads the state below, so this read only chooses the URL.
	locks, err := loadLocksForInstall(lockPath)
	if err != nil {
		return report, err
	}
	state, ok := locks.Install(req.ID)
	if !ok {
		return report, fmt.Errorf("plugin %q is not installed", req.ID)
	}
	source := req.Source
	if source == "" {
		latest, err := latestSource(state.Source)
		if err != nil {
			return report, err
		}
		source = latest
	}
	fetched, err := fetcher.Fetch(ctx, source)
	if err != nil {
		return report, err
	}

	mutationMu.Lock()
	defer mutationMu.Unlock()
	locks, err = loadLocksForInstall(lockPath)
	if err != nil {
		return report, err
	}
	state, ok = locks.Install(req.ID)
	if !ok {
		return report, fmt.Errorf("plugin %q is not installed", req.ID)
	}
	manifest := fetched.Package.Manifest
	if manifest.ID != req.ID {
		return report, fmt.Errorf("update id %q does not match installed plugin %q", manifest.ID, req.ID)
	}
	comparison, err := millivolt.CompareVersions(manifest.Version, state.Version)
	if err != nil {
		return report, err
	}
	if comparison == 0 || (comparison < 0 && !req.AllowDowngrade) {
		return report, fmt.Errorf("update version %s is not newer than %s", manifest.Version, state.Version)
	}
	if err := CheckMinMillivolt(manifest.MinMillivolt); err != nil {
		return report, err
	}
	if err := trust.Verify(manifest); err != nil {
		return report, err
	}

	activePath := filepath.Join(pluginDir, state.Archive)
	currentRaw, err := readBoundedFile(activePath, MaxPackageArchiveBytes)
	if err != nil {
		return report, fmt.Errorf("current plugin archive: %w", err)
	}
	current, err := ReadPackage(currentRaw)
	if err != nil {
		return report, fmt.Errorf("current plugin archive: %w", err)
	}
	if current.Manifest.ID != req.ID {
		return report, fmt.Errorf("active archive id %q does not match %q", current.Manifest.ID, req.ID)
	}
	changes := diffCapabilities(current.Manifest.Capabilities, manifest.Capabilities)
	if len(changes.Added) > 0 && !req.ConfirmCapabilityChange {
		return report, fmt.Errorf("update adds capabilities: %s", strings.Join(changes.Added, ", "))
	}

	previousName := previousArchiveName(req.ID)
	previousPath := filepath.Join(pluginDir, previousName)
	oldPrev, hadPrev, err := readOptionalBoundedFile(previousPath)
	if err != nil {
		return report, err
	}

	next := locks.Clone()
	if err := next.SetPin(state.Archive, fetched.Package.ArchiveSHA256); err != nil {
		return report, err
	}
	if err := next.SetInstall(req.ID, InstallState{
		Version:         manifest.Version,
		Archive:         state.Archive,
		Source:          fetched.Source,
		ResolvedVersion: fetched.ResolvedVersion,
		ArchiveSHA256:   fetched.Package.ArchiveSHA256,
		InstalledAt:     time.Now().UTC().Format(time.RFC3339),
		Previous: &PreviousInstallState{
			Version:       state.Version,
			Archive:       previousName,
			ArchiveSHA256: current.ArchiveSHA256,
			Source:        state.Source,
		},
	}); err != nil {
		return report, err
	}

	// Crash-consistent commit order: stage the rollback source (the current
	// bytes) into the previous slot, replace the active archive, then commit
	// the lock document. Every write is the atomicfile owner's rename-over;
	// no live file is removed before its replacement lands (R1-13). A crash
	// before the lock commit leaves the old pin in force: boot either loads
	// the intact old archive or fails closed on the digest mismatch.
	if err := atomicfile.WriteFile(previousPath, currentRaw, 0o600); err != nil {
		return report, err
	}
	if err := atomicfile.WriteFile(activePath, fetched.Raw, 0o600); err != nil {
		return report, commitFailure(err, restoreArchive(previousPath, oldPrev, hadPrev))
	}
	if err := next.Save(lockPath); err != nil {
		return report, commitFailure(err,
			restoreArchive(activePath, currentRaw, true),
			restoreArchive(previousPath, oldPrev, hadPrev))
	}
	return UpdateReport{
		ID:                req.ID,
		FromVersion:       state.Version,
		ToVersion:         manifest.Version,
		Archive:           state.Archive,
		ArchiveSHA256:     fetched.Package.ArchiveSHA256,
		Signature:         "verified",
		Pin:               "updated",
		CapabilityChanges: changes,
		RestartRequired:   true,
	}, nil
}

// Rollback restores the recorded previous archive and pin, and preserves
// roll-forward: the rolled-from version becomes the new previous archive,
// fully verified before the commit (R1-35). Both archives must match their
// recorded digests and pass signature and version-floor checks; a tampered or
// untrusted archive on either side refuses the rollback.
func Rollback(pluginDir, lockPath, id string, trust *Trust) (RollbackReport, error) {
	var report RollbackReport
	mutationMu.Lock()
	defer mutationMu.Unlock()
	if pluginDir == "" || lockPath == "" {
		return report, fmt.Errorf("plugin dir and lock file are required")
	}
	if !pluginIDPattern.MatchString(id) {
		return report, fmt.Errorf("invalid plugin id %q", id)
	}
	locks, err := loadLocksForInstall(lockPath)
	if err != nil {
		return report, err
	}
	state, ok := locks.Install(id)
	if !ok {
		return report, fmt.Errorf("plugin %q is not installed", id)
	}
	if state.Previous == nil {
		return report, fmt.Errorf("plugin %q has no previous version", id)
	}
	prevPath := filepath.Join(pluginDir, state.Previous.Archive)
	prevRaw, err := readBoundedFile(prevPath, MaxPackageArchiveBytes)
	if err != nil {
		return report, fmt.Errorf("previous archive: %w", err)
	}
	prevPkg, err := ReadPackage(prevRaw)
	if err != nil {
		return report, err
	}
	if prevPkg.Manifest.ID != id || prevPkg.Manifest.Version != state.Previous.Version ||
		prevPkg.ArchiveSHA256 != state.Previous.ArchiveSHA256 {
		return report, fmt.Errorf("previous archive does not match install state")
	}
	if err := trust.Verify(prevPkg.Manifest); err != nil {
		return report, err
	}
	if err := CheckMinMillivolt(prevPkg.Manifest.MinMillivolt); err != nil {
		return report, err
	}

	activePath := filepath.Join(pluginDir, state.Archive)
	currentRaw, err := readBoundedFile(activePath, MaxPackageArchiveBytes)
	if err != nil {
		return report, fmt.Errorf("active archive: %w", err)
	}
	currentPkg, err := ReadPackage(currentRaw)
	if err != nil {
		return report, fmt.Errorf("active archive: %w", err)
	}
	if currentPkg.Manifest.ID != id || currentPkg.ArchiveSHA256 != state.ArchiveSHA256 {
		return report, fmt.Errorf("active archive does not match install state")
	}
	if err := trust.Verify(currentPkg.Manifest); err != nil {
		return report, err
	}
	if err := CheckMinMillivolt(currentPkg.Manifest.MinMillivolt); err != nil {
		return report, err
	}
	signature, err := installSignature(prevPkg.Manifest, trust, true)
	if err != nil {
		return report, err
	}

	next := locks.Clone()
	if err := next.SetPin(state.Archive, prevPkg.ArchiveSHA256); err != nil {
		return report, err
	}
	if err := next.SetInstall(id, InstallState{
		Version:         state.Previous.Version,
		Archive:         state.Archive,
		Source:          state.Previous.Source,
		ResolvedVersion: state.Previous.Version,
		ArchiveSHA256:   prevPkg.ArchiveSHA256,
		InstalledAt:     time.Now().UTC().Format(time.RFC3339),
		Previous: &PreviousInstallState{
			Version:       state.Version,
			Archive:       previousArchiveName(id),
			ArchiveSHA256: currentPkg.ArchiveSHA256,
			Source:        state.Source,
		},
	}); err != nil {
		return report, err
	}

	// Commit order: active archive, then the new previous (the rolled-from
	// bytes), then the lock document. A failed lock commit restores both
	// files and surfaces every restore failure. The previous archive is kept
	// after the commit: it is the roll-forward source, not debris.
	if err := atomicfile.WriteFile(activePath, prevRaw, 0o600); err != nil {
		return report, err
	}
	if err := atomicfile.WriteFile(prevPath, currentRaw, 0o600); err != nil {
		return report, commitFailure(err, restoreArchive(activePath, currentRaw, true))
	}
	if err := next.Save(lockPath); err != nil {
		return report, commitFailure(err,
			restoreArchive(activePath, currentRaw, true),
			restoreArchive(prevPath, prevRaw, true))
	}
	return RollbackReport{
		ID:              id,
		Version:         state.Previous.Version,
		ArchiveSHA256:   prevPkg.ArchiveSHA256,
		Signature:       signature,
		Pin:             "updated",
		RestartRequired: true,
	}, nil
}

func diffCapabilities(current, candidate []string) CapabilityChanges {
	have := make(map[string]bool, len(current))
	for _, capability := range current {
		have[capability] = true
	}
	want := make(map[string]bool, len(candidate))
	for _, capability := range candidate {
		want[capability] = true
	}
	var changes CapabilityChanges
	for capability := range want {
		if !have[capability] {
			changes.Added = append(changes.Added, capability)
		}
	}
	for capability := range have {
		if !want[capability] {
			changes.Removed = append(changes.Removed, capability)
		}
	}
	sort.Strings(changes.Added)
	sort.Strings(changes.Removed)
	return changes
}

func readOptionalBoundedFile(path string) ([]byte, bool, error) {
	raw, err := readBoundedFile(path, MaxPackageArchiveBytes)
	if err == nil {
		return raw, true, nil
	}
	if errors.Is(err, os.ErrNotExist) {
		return nil, false, nil
	}
	return nil, false, err
}
