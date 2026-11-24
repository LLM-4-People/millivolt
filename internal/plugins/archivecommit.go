package plugins

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/LLM-4-People/millivolt/internal/adminjson"
	"github.com/LLM-4-People/millivolt/internal/atomicfile"
	"github.com/LLM-4-People/millivolt/internal/boundedread"
	"github.com/LLM-4-People/millivolt/internal/logging"
)

// Archive update and rollback share one write-ahead commit protocol. Both
// canonical roles and both candidate roles are durable before either live
// archive changes. The pending record is written last, so an interruption
// before it exists leaves the committed archives untouched. The lock remains
// the sole commit point: boot compares it with the two recorded states and
// restores the matching role pair without guessing from archive bytes.
const (
	archiveCommitVersion       = 1
	archiveCommitPendingSuffix = ".commit.json"
	maxArchiveCommitBytes      = maxLockBytes

	archiveCommitOldActive   = "old-active"
	archiveCommitOldPrevious = "old-previous"
	archiveCommitNewActive   = "new-active"
	archiveCommitNewPrevious = "new-previous"
)

var archiveCommitStageRoles = []string{
	archiveCommitOldActive,
	archiveCommitOldPrevious,
	archiveCommitNewActive,
	archiveCommitNewPrevious,
}

// archiveCommitCheckpoint is the deterministic process-interruption seam used
// by the boundary tests. It is a no-op in production and runs under mutationMu
// at the four durable protocol boundaries.
var archiveCommitCheckpoint = func(string) {}

type archiveCommitRecord struct {
	Version int          `json:"version"`
	ID      string       `json:"id"`
	Old     InstallState `json:"old"`
	New     InstallState `json:"new"`
}

type archiveCommitRoles struct {
	oldActive      []byte
	oldPrevious    []byte
	hadOldPrevious bool
	newActive      []byte
	newPrevious    []byte
}

func archiveCommitDigest(raw []byte) string {
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}

func archiveCommitPendingName(id string) string {
	return "." + PackageArchiveName(id) + archiveCommitPendingSuffix
}

func archiveCommitStageName(id, role string) string {
	return "." + PackageArchiveName(id) + ".commit-" + role
}

func archiveCommitPendingID(name string) (string, bool) {
	if !strings.HasPrefix(name, ".") || !strings.HasSuffix(name, archiveCommitPendingSuffix) {
		return "", false
	}
	base := strings.TrimSuffix(strings.TrimPrefix(name, "."), archiveCommitPendingSuffix)
	id := archiveID(base)
	return id, pluginIDPattern.MatchString(id)
}

func sameInstallState(a, b InstallState) bool {
	if a.Version != b.Version || a.Archive != b.Archive || a.Source != b.Source ||
		a.ResolvedVersion != b.ResolvedVersion || a.ArchiveSHA256 != b.ArchiveSHA256 ||
		a.InstalledAt != b.InstalledAt {
		return false
	}
	if a.Previous == nil || b.Previous == nil {
		return a.Previous == nil && b.Previous == nil
	}
	return *a.Previous == *b.Previous
}

func lockMatchesArchiveCommit(locks *Locks, id string, want InstallState) bool {
	got, ok := locks.Install(id)
	return ok && sameInstallState(got, want) && locks.Pins[want.Archive] == want.ArchiveSHA256
}

// commitArchiveTransition is the one archive-commit owner for Update and
// Rollback. The caller holds mutationMu and has already verified every package
// and built next from the committed locks. A returned error restores the old
// canonical pair when possible; if restoration fails, the pending record stays
// intact so boot can finish the rollback idempotently.
func commitArchiveTransition(pluginDir, lockPath, id string, locks, next *Locks, roles archiveCommitRoles) error {
	old, ok := locks.Install(id)
	if !ok {
		return errPluginNotInstalled(id)
	}
	newState, ok := next.Install(id)
	if !ok || sameInstallState(old, newState) {
		return fmt.Errorf("archive commit for %q must record distinct committed states", id)
	}
	if old.Archive != PackageArchiveName(id) || newState.Archive != old.Archive || newState.Previous == nil {
		return fmt.Errorf("archive commit for %q has invalid archive roles", id)
	}
	if err := validateArchiveCommitRoles(old, newState, roles); err != nil {
		return err
	}
	if err := requirePluginStorageDirs(pluginDir, lockPath); err != nil {
		return err
	}
	pendingPath := filepath.Join(pluginDir, archiveCommitPendingName(id))
	if _, err := os.Lstat(pendingPath); err == nil {
		return fmt.Errorf("plugin %q has a pending archive commit; restart to recover it", id)
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}

	stages := []struct {
		role string
		raw  []byte
	}{
		{role: archiveCommitOldActive, raw: roles.oldActive},
		{role: archiveCommitNewActive, raw: roles.newActive},
		{role: archiveCommitNewPrevious, raw: roles.newPrevious},
	}
	if roles.hadOldPrevious {
		stages = append(stages, archiveCommitStage{role: archiveCommitOldPrevious, raw: roles.oldPrevious})
	}
	for _, stage := range stages {
		path := filepath.Join(pluginDir, archiveCommitStageName(id, stage.role))
		if err := writeDurableArchiveCommitFile(path, stage.raw); err != nil {
			return commitFailure(err, cleanupArchiveCommitStages(pluginDir, id))
		}
	}
	record, err := json.MarshalIndent(archiveCommitRecord{Version: archiveCommitVersion, ID: id, Old: old, New: newState}, "", "  ")
	if err != nil {
		return commitFailure(err, cleanupArchiveCommitStages(pluginDir, id))
	}
	record = append(record, '\n')
	if len(record) > maxArchiveCommitBytes {
		return commitFailure(fmt.Errorf("archive commit record exceeds the %d byte cap", maxArchiveCommitBytes), cleanupArchiveCommitStages(pluginDir, id))
	}
	// The pending record is the recovery fence. It becomes durable only after
	// every role it names is durable, and before either canonical write starts.
	if err := writeDurableArchiveCommitFile(pendingPath, record); err != nil {
		return commitFailure(err, cleanupArchiveCommitStages(pluginDir, id))
	}

	activePath := filepath.Join(pluginDir, old.Archive)
	previousPath := filepath.Join(pluginDir, previousArchiveName(id))
	restoreOld := func() error {
		previousErr := restoreArchive(previousPath, roles.oldPrevious, roles.hadOldPrevious)
		activeErr := restoreArchive(activePath, roles.oldActive, true)
		return errors.Join(activeErr, previousErr)
	}
	fail := func(primary error) error {
		if err := restoreOld(); err != nil {
			// Keep the pending record and every stage for boot recovery.
			return commitFailure(primary, err)
		}
		if err := removeArchiveCommitPending(pluginDir, pendingPath); err != nil {
			return commitFailure(primary, err)
		}
		return commitFailure(primary, cleanupArchiveCommitStages(pluginDir, id))
	}

	archiveCommitCheckpoint("before_first_write")
	if err := atomicfile.WriteFileNoFollow(activePath, roles.newActive, 0o600); err != nil {
		return fail(err)
	}
	archiveCommitCheckpoint("after_first_write")
	if err := atomicfile.WriteFileNoFollow(previousPath, roles.newPrevious, 0o600); err != nil {
		return fail(err)
	}
	archiveCommitCheckpoint("after_second_write")
	if err := next.Save(lockPath); err != nil {
		return fail(err)
	}
	archiveCommitCheckpoint("after_lock_commit")
	// The lock commit is complete. Cleanup is best effort: a surviving valid
	// pending record simply replays the already-committed new state at boot.
	cleanupCommittedArchiveCommit(pluginDir, id, pendingPath)
	return nil
}

type archiveCommitStage struct {
	role string
	raw  []byte
}

func validateArchiveCommitRoles(old, next InstallState, roles archiveCommitRoles) error {
	checks := []struct {
		label  string
		raw    []byte
		digest string
	}{
		{label: "old active", raw: roles.oldActive, digest: old.ArchiveSHA256},
		{label: "new active", raw: roles.newActive, digest: next.ArchiveSHA256},
		{label: "new previous", raw: roles.newPrevious, digest: next.Previous.ArchiveSHA256},
	}
	if old.Previous != nil {
		if !roles.hadOldPrevious {
			return fmt.Errorf("archive commit is missing the recorded old previous archive")
		}
		checks = append(checks, struct {
			label  string
			raw    []byte
			digest string
		}{label: "old previous", raw: roles.oldPrevious, digest: old.Previous.ArchiveSHA256})
	} else if roles.hadOldPrevious {
		return fmt.Errorf("archive commit carries an unrecorded old previous archive")
	}
	for _, check := range checks {
		if archiveCommitDigest(check.raw) != check.digest {
			return fmt.Errorf("archive commit %s does not match install state", check.label)
		}
	}
	return nil
}

func writeDurableArchiveCommitFile(path string, raw []byte) error {
	if err := atomicfile.WriteFileNoFollow(path, raw, 0o600); err != nil {
		return err
	}
	if err := syncArchiveCommitFile(path); err != nil {
		return err
	}
	return syncArchiveCommitDir(filepath.Dir(path))
}

func syncArchiveCommitFile(path string) error {
	file, err := os.Open(path)
	if err != nil {
		return err
	}
	if err := file.Sync(); err != nil {
		_ = file.Close()
		return err
	}
	return file.Close()
}

func syncArchiveCommitDir(path string) error {
	dir, err := os.Open(path)
	if err != nil {
		return err
	}
	if err := dir.Sync(); err != nil {
		_ = dir.Close()
		return err
	}
	return dir.Close()
}

func removeArchiveCommitPending(pluginDir, pendingPath string) error {
	if err := os.Remove(pendingPath); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return syncArchiveCommitDir(pluginDir)
}

func cleanupArchiveCommitStages(pluginDir, id string) error {
	var failures []error
	for _, role := range archiveCommitStageRoles {
		path := filepath.Join(pluginDir, archiveCommitStageName(id, role))
		if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
			failures = append(failures, err)
		}
	}
	return errors.Join(failures...)
}

func cleanupCommittedArchiveCommit(pluginDir, id, pendingPath string) {
	if err := removeArchiveCommitPending(pluginDir, pendingPath); err != nil {
		logging.Printf("", "plugins: committed archive update for %s but removing pending state failed: %v", id, err)
		return
	}
	if err := cleanupArchiveCommitStages(pluginDir, id); err != nil {
		logging.Printf("", "plugins: committed archive update for %s but removing staged state failed: %v", id, err)
	}
}

// listArchiveCommitPending is the shared bounded enumeration owner for boot
// reconciliation and the read-only static preflight. Both see the same pending
// names and the same cap refusal before parsing any transaction.
func listArchiveCommitPending(pluginDir string) ([]os.DirEntry, error) {
	tooMany := NewRefusal(fmt.Errorf("plugin dir: more than %d pending archive commits", MaxPluginFiles))
	entries, err := boundedread.ListDir(pluginDir, MaxPluginFiles,
		func(entry os.DirEntry) bool {
			_, ok := archiveCommitPendingID(entry.Name())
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

// archiveCommitRecoveryPlan is the parsed, fully digest-checked transaction.
// It performs no writes. Boot applies selectedRoles; the static preflight also
// validates every recorded role before accepting the effective next-boot set.
type archiveCommitRecoveryPlan struct {
	old           InstallState
	new           InstallState
	roles         archiveCommitRoles
	selected      InstallState
	selectedRoles archiveCommitRoles
	newMatch      bool
}

// inspectArchiveCommit is the one pending-transaction parser and lock matcher.
// The committed lock alone selects the complete role pair to restore; canonical
// archive bytes are never consulted to guess the direction.
func inspectArchiveCommit(pluginDir string, locks *Locks, pendingName string) (archiveCommitRecoveryPlan, error) {
	id, ok := archiveCommitPendingID(pendingName)
	if !ok {
		return archiveCommitRecoveryPlan{}, fmt.Errorf("invalid pending archive commit name")
	}
	pendingPath := filepath.Join(pluginDir, pendingName)
	if err := requireRegularFile(pendingPath); err != nil {
		return archiveCommitRecoveryPlan{}, err
	}
	raw, err := readBoundedInput(pendingPath, maxArchiveCommitBytes)
	if err != nil {
		return archiveCommitRecoveryPlan{}, err
	}
	var record archiveCommitRecord
	if err := adminjson.Unmarshal(raw, &record); err != nil {
		return archiveCommitRecoveryPlan{}, fmt.Errorf("invalid pending archive commit: %w", err)
	}
	if record.Version != archiveCommitVersion || record.ID != id ||
		record.Old.Archive != PackageArchiveName(id) || record.New.Archive != record.Old.Archive ||
		record.New.Previous == nil {
		return archiveCommitRecoveryPlan{}, fmt.Errorf("invalid pending archive commit state")
	}
	if err := record.Old.Validate(id); err != nil {
		return archiveCommitRecoveryPlan{}, fmt.Errorf("old archive commit state: %w", err)
	}
	if err := record.New.Validate(id); err != nil {
		return archiveCommitRecoveryPlan{}, fmt.Errorf("new archive commit state: %w", err)
	}
	oldMatch := lockMatchesArchiveCommit(locks, id, record.Old)
	newMatch := lockMatchesArchiveCommit(locks, id, record.New)
	if oldMatch == newMatch {
		return archiveCommitRecoveryPlan{}, fmt.Errorf("committed lock matches neither or both archive commit states")
	}

	roles, err := readArchiveCommitRoles(pluginDir, id, record.Old, record.New)
	if err != nil {
		return archiveCommitRecoveryPlan{}, err
	}
	plan := archiveCommitRecoveryPlan{
		old:      record.Old,
		new:      record.New,
		roles:    roles,
		selected: record.Old,
		newMatch: newMatch,
	}
	if newMatch {
		plan.selectedRoles = archiveCommitRoles{
			oldActive:      roles.newActive,
			oldPrevious:    roles.newPrevious,
			hadOldPrevious: true,
		}
	} else {
		plan.selectedRoles = roles
	}
	return plan, nil
}

// applyArchiveCommitRecovery restores the already-inspected committed pair and
// removes the transaction evidence. It remains idempotent if interrupted between
// the two canonical restores.
func applyArchiveCommitRecovery(pluginDir string, plan archiveCommitRecoveryPlan) error {
	id := archiveID(plan.selected.Archive)
	activePath := filepath.Join(pluginDir, plan.selected.Archive)
	previousPath := filepath.Join(pluginDir, previousArchiveName(id))
	if err := restoreArchive(activePath, plan.selectedRoles.oldActive, true); err != nil {
		return fmt.Errorf("restore active archive: %w", err)
	}
	if err := restoreArchive(previousPath, plan.selectedRoles.oldPrevious, plan.selectedRoles.hadOldPrevious); err != nil {
		return fmt.Errorf("restore previous archive: %w", err)
	}
	if err := syncArchiveCommitFile(activePath); err != nil {
		return err
	}
	if plan.selectedRoles.hadOldPrevious {
		if err := syncArchiveCommitFile(previousPath); err != nil {
			return err
		}
	}
	if err := syncArchiveCommitDir(pluginDir); err != nil {
		return err
	}
	if err := removeArchiveCommitPending(pluginDir, filepath.Join(pluginDir, archiveCommitPendingName(id))); err != nil {
		return err
	}
	if err := cleanupArchiveCommitStages(pluginDir, id); err != nil {
		logging.Printf("", "plugins: recovered archive commit for %s but removing staged state failed: %v", id, err)
	}
	committed := "old"
	if plan.newMatch {
		committed = "new"
	}
	logging.Printf("", "plugins: recovered interrupted archive commit for %s from committed %s state (version %s)", id, committed, plan.selected.Version)
	return nil
}

// reconcileArchiveCommits runs before the boot scan. It reads the committed
// lock, never the canonical archive bytes, to choose rollback or roll-forward.
// Both staged pairs are verified before any write. Recovery performs no guest
// execution, adoption, uninstall sweep or lock save.
func (r *Runtime) reconcileArchiveCommits(pluginDir string) error {
	mutationMu.Lock()
	defer mutationMu.Unlock()
	if err := RequirePlainDir(pluginDir); err != nil {
		return err
	}
	entries, err := listArchiveCommitPending(pluginDir)
	if err != nil {
		return err
	}
	if len(entries) == 0 {
		return nil
	}
	if r.lockPath == "" {
		return fmt.Errorf("pending archive commit requires a configured lock file")
	}
	locks, err := LoadLocks(r.lockPath)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		plan, err := inspectArchiveCommit(pluginDir, locks, entry.Name())
		if err != nil {
			return fmt.Errorf("pending archive commit %q: %w", entry.Name(), err)
		}
		if err := applyArchiveCommitRecovery(pluginDir, plan); err != nil {
			return fmt.Errorf("pending archive commit %q: %w", entry.Name(), err)
		}
	}
	return nil
}

func readArchiveCommitRoles(pluginDir, id string, old, next InstallState) (archiveCommitRoles, error) {
	roles := archiveCommitRoles{hadOldPrevious: old.Previous != nil}
	checks := []struct {
		role   string
		digest string
		target *[]byte
	}{
		{role: archiveCommitOldActive, digest: old.ArchiveSHA256, target: &roles.oldActive},
		{role: archiveCommitNewActive, digest: next.ArchiveSHA256, target: &roles.newActive},
		{role: archiveCommitNewPrevious, digest: next.Previous.ArchiveSHA256, target: &roles.newPrevious},
	}
	if old.Previous != nil {
		checks = append(checks, struct {
			role   string
			digest string
			target *[]byte
		}{role: archiveCommitOldPrevious, digest: old.Previous.ArchiveSHA256, target: &roles.oldPrevious})
	}
	for _, check := range checks {
		path := filepath.Join(pluginDir, archiveCommitStageName(id, check.role))
		if err := requireRegularFile(path); err != nil {
			return archiveCommitRoles{}, fmt.Errorf("archive commit stage %s: %w", check.role, err)
		}
		raw, err := readBoundedInput(path, MaxPackageArchiveBytes)
		if err != nil {
			return archiveCommitRoles{}, fmt.Errorf("archive commit stage %s: %w", check.role, err)
		}
		if archiveCommitDigest(raw) != check.digest {
			return archiveCommitRoles{}, fmt.Errorf("archive commit stage %s does not match install state", check.role)
		}
		*check.target = raw
	}
	return roles, validateArchiveCommitRoles(old, next, roles)
}
