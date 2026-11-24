package plugins

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strings"

	"github.com/tetratelabs/wazero"
)

// StaticPolicy is the complete read-only boot policy for one plugin set. Locks
// are the committed state already loaded by the caller; a missing document is
// empty state. BootRecovery and LockPath decide whether an invalid active
// archive may be replaced by its recorded previous archive at the next boot.
type StaticPolicy struct {
	Trust        *Trust
	Locks        *Locks
	BootRecovery bool
	LockPath     string
}

// staticPlugin retains both the on-disk entry (Verify reports its exact
// failure) and the effective next-boot entry (boot may heal it). compiled is
// owned by StaticValidation and is closed on every exit path.
type staticPlugin struct {
	entry       scannedPlugin
	effective   scannedPlugin
	verifyErr   error
	compiled    wazero.CompiledModule
	recovery    *staticRecovery
	recoveryErr error
}

type staticRecovery struct {
	raw []byte
	pkg *Package
}

// StaticValidation is one fully scanned, statically checked effective plugin
// set. It has performed no adoption, sweep, recovery, lock save, instantiation
// or lifecycle call. Boot consumes its compiled modules; Verify and restore
// close them without running guest code.
type StaticValidation struct {
	plugins []staticPlugin
}

// Close releases every compiled module. Closing a CompiledModule is safe after
// it has been instantiated, so boot may close the validation immediately after
// loading while the instantiated guests remain alive.
func (v *StaticValidation) Close(ctx context.Context) error {
	if v == nil {
		return nil
	}
	var failures []error
	for _, plugin := range v.plugins {
		if plugin.compiled != nil {
			if err := plugin.compiled.Close(ctx); err != nil {
				failures = append(failures, err)
			}
		}
	}
	v.plugins = nil
	return errors.Join(failures...)
}

// BootError names the first effective-set refusal. A recoverable archive is
// accepted only when its previous package passed the same static policy and
// compiled with the full lifecycle export surface.
func (v *StaticValidation) BootError() error {
	if v == nil {
		return nil
	}
	for _, plugin := range v.plugins {
		if plugin.entry.duplicate != nil {
			return fmt.Errorf("plugin module %q: %w", plugin.entry.name, plugin.entry.duplicate)
		}
		if plugin.effective.err == nil {
			continue
		}
		if strings.HasSuffix(plugin.entry.name, PackageArchiveSuffix) {
			return fmt.Errorf("plugin archive %q: %w; recovery failed: %v", plugin.entry.name, plugin.effective.err, plugin.recoveryErr)
		}
		return fmt.Errorf("plugin module %q: %w", plugin.entry.name, plugin.effective.err)
	}
	return nil
}

// newStaticCompiler creates the bounded compiler-only resource used by restore.
// It has no host modules and never instantiates a guest, so no start section or
// lifecycle export can execute.
func newStaticCompiler(ctx context.Context) (wazero.Runtime, error) {
	return wazero.NewRuntimeWithConfig(ctx, wazero.NewRuntimeConfigCompiler().
		WithMemoryLimitPages(maxMemoryPages).
		WithCloseOnContextDone(true)), nil
}

// CheckStaticPluginSet is the restore-facing read-only boundary. It creates and
// closes its own compiler on every path and refuses before the caller performs
// any persistent write.
func CheckStaticPluginSet(ctx context.Context, dir string, policy StaticPolicy) error {
	if dir == "" {
		return nil
	}
	compiler, err := newStaticCompiler(ctx)
	if err != nil {
		return err
	}
	validation, validateErr := validateStaticPluginSet(ctx, compiler, dir, policy)
	if validateErr != nil {
		_ = validation.Close(ctx)
		return errors.Join(validateErr, compiler.Close(ctx))
	}
	return errors.Join(validation.BootError(), validation.Close(ctx), compiler.Close(ctx))
}

// validateStaticPluginSet is the one static plugin-set verifier shared by boot,
// Verify and restore. It overlays the committed result of pending archive
// transactions and pre-commit uninstall staging without writing either, then
// applies scan shape, trust, pins, floor, duplicate-id and compile/export checks.
func validateStaticPluginSet(ctx context.Context, compiler wazero.Runtime, dir string, policy StaticPolicy) (*StaticValidation, error) {
	validation := &StaticValidation{plugins: []staticPlugin{}}
	if dir == "" {
		return validation, nil
	}
	if err := RequirePlainDir(dir); err != nil {
		return validation, err
	}
	files := staticPluginFiles{dir: dir, data: map[string][]byte{}, absent: map[string]bool{}}
	if err := overlayArchiveCommits(&files, policy); err != nil {
		return validation, err
	}
	if err := overlayUninstallStaging(&files, policy.Locks); err != nil {
		return validation, err
	}
	scanned, err := scanPluginDir(dir)
	if err != nil {
		return validation, err
	}
	scanned = overlayScannedArchives(scanned, files.data)
	if len(scanned) > MaxPluginFiles {
		return validation, NewRefusal(fmt.Errorf("plugin dir: more than %d modules", MaxPluginFiles))
	}
	sortScannedPlugins(scanned)
	markDuplicateIDs(scanned)
	for _, entry := range scanned {
		validation.plugins = append(validation.plugins, validateStaticPlugin(ctx, compiler, files, entry, policy))
	}
	return validation, nil
}

// staticPluginFiles is the read-only effective next-boot view. Pending commit
// recovery and uninstall staging only replace or add archive bytes here; no
// temporary files or directory mutations are performed.
type staticPluginFiles struct {
	dir    string
	data   map[string][]byte
	absent map[string]bool
}

func (f *staticPluginFiles) present(name string) (bool, error) {
	if f.absent[name] {
		return false, nil
	}
	if _, ok := f.data[name]; ok {
		return true, nil
	}
	return installFilePresent(filepath.Join(f.dir, name))
}

func (f *staticPluginFiles) read(name string, limit int) ([]byte, error) {
	if raw, ok := f.data[name]; ok {
		if len(raw) > limit {
			return nil, NewRefusal(fmt.Errorf("file exceeds the %d byte cap", limit))
		}
		return raw, nil
	}
	return readBoundedInput(filepath.Join(f.dir, name), limit)
}

// overlayArchiveCommits reuses the phase-1 transaction parser and lock matcher.
// Every recorded role must be a trusted, in-floor package matching its record;
// the committed lock selects which complete pair becomes effective.
func overlayArchiveCommits(files *staticPluginFiles, policy StaticPolicy) error {
	entries, err := listArchiveCommitPending(files.dir)
	if err != nil {
		return err
	}
	if len(entries) == 0 {
		return nil
	}
	if policy.LockPath == "" {
		return fmt.Errorf("pending archive commit requires a configured lock file")
	}
	for _, entry := range entries {
		plan, err := inspectArchiveCommit(files.dir, policy.Locks, entry.Name())
		if err != nil {
			return fmt.Errorf("pending archive commit %q: %w", entry.Name(), err)
		}
		roles := []struct {
			raw  []byte
			rec  storedArchive
			role string
		}{
			{raw: plan.roles.oldActive, rec: plan.old.stored(), role: archiveCommitOldActive},
			{raw: plan.roles.newActive, rec: plan.new.stored(), role: archiveCommitNewActive},
			{raw: plan.roles.newPrevious, rec: plan.new.Previous.stored(), role: archiveCommitNewPrevious},
		}
		if plan.old.Previous != nil {
			roles = append(roles, struct {
				raw  []byte
				rec  storedArchive
				role string
			}{raw: plan.roles.oldPrevious, rec: plan.old.Previous.stored(), role: archiveCommitOldPrevious})
		}
		for _, role := range roles {
			pkg, err := ReadPackage(role.raw)
			if err != nil {
				return fmt.Errorf("pending archive commit %q role %s: %w", entry.Name(), role.role, err)
			}
			if err := verifyPackageIdentity(pkg, archiveID(plan.selected.Archive), role.rec); err != nil {
				return fmt.Errorf("pending archive commit %q role %s: %w", entry.Name(), role.role, err)
			}
			if err := verifyPackagePolicy(pkg, policy.Trust); err != nil {
				return fmt.Errorf("pending archive commit %q role %s: %w", entry.Name(), role.role, err)
			}
		}
		files.data[plan.selected.Archive] = plan.selectedRoles.oldActive
		previous := previousArchiveName(archiveID(plan.selected.Archive))
		if plan.selectedRoles.hadOldPrevious {
			files.data[previous] = plan.selectedRoles.oldPrevious
			delete(files.absent, previous)
		} else {
			files.absent[previous] = true
			delete(files.data, previous)
		}
	}
	return nil
}

// overlayUninstallStaging applies the boot sweep's shared lock decision to the
// read-only view. Post-commit debris is ignored, exactly as the sweep removes it
// before the real boot scan.
func overlayUninstallStaging(files *staticPluginFiles, locks *Locks) error {
	if locks == nil {
		return nil
	}
	entries, err := listUninstallStaging(files.dir)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		info, err := entry.Info()
		if err != nil {
			return fmt.Errorf("uninstall staging %q: %w", entry.Name(), err)
		}
		if !IsRegularFileInfo(info) {
			continue
		}
		orig, _ := uninstallStagingOriginal(entry.Name())
		present, err := files.present(orig)
		if err != nil {
			return fmt.Errorf("uninstall staging %q: %w", entry.Name(), err)
		}
		if !uninstallStagingRestores(locks, orig, present) {
			continue
		}
		raw, err := files.read(entry.Name(), MaxPackageArchiveBytes)
		if err != nil {
			return fmt.Errorf("uninstall staging %q: %w", entry.Name(), err)
		}
		files.data[orig] = raw
		delete(files.absent, orig)
	}
	return nil
}

func overlayScannedArchives(scanned []scannedPlugin, data map[string][]byte) []scannedPlugin {
	byName := make(map[string]int, len(scanned))
	for i := range scanned {
		byName[scanned[i].name] = i
	}
	for name, raw := range data {
		if !strings.HasSuffix(name, PackageArchiveSuffix) {
			continue
		}
		entry := scanArchiveBytes(name, raw)
		if i, ok := byName[name]; ok {
			scanned[i] = entry
			continue
		}
		byName[name] = len(scanned)
		scanned = append(scanned, entry)
	}
	return scanned
}

func validateStaticPlugin(ctx context.Context, compiler wazero.Runtime, files staticPluginFiles, entry scannedPlugin, policy StaticPolicy) staticPlugin {
	plugin := staticPlugin{entry: entry, effective: entry}
	if entry.err == nil {
		plugin.effective.err = policy.Trust.Verify(entry.manifest)
	}
	if plugin.effective.err == nil {
		plugin.effective.err = policy.Locks.Check(entry.name, entry.digest)
	}
	if plugin.effective.err == nil {
		plugin.effective.err = CheckMinMillivolt(entry.manifest.MinMillivolt)
	}
	if plugin.effective.err == nil {
		plugin.effective.err = entry.duplicate
	}
	if plugin.effective.err == nil {
		compiled, err := compileGuest(ctx, compiler, entry.module)
		if err != nil {
			plugin.effective.err = err
		} else {
			plugin.compiled = compiled
		}
	}
	plugin.verifyErr = plugin.effective.err
	if plugin.effective.err == nil || entry.duplicate != nil || !strings.HasSuffix(entry.name, PackageArchiveSuffix) {
		return plugin
	}
	plugin.recoveryErr = validateStaticRecovery(ctx, compiler, files, entry, policy, &plugin)
	return plugin
}

// validateStaticRecovery checks the one permitted healing source without
// writing it. The active entry keeps its original error for Verify; boot uses
// the verified previous package and its compiled module as the effective entry.
func validateStaticRecovery(ctx context.Context, compiler wazero.Runtime, files staticPluginFiles, entry scannedPlugin, policy StaticPolicy, plugin *staticPlugin) error {
	if !policy.BootRecovery {
		return fmt.Errorf("plugin_boot_recovery is disabled; inspect the active archive")
	}
	if policy.Locks == nil || policy.LockPath == "" {
		return fmt.Errorf("recovery requires a configured lock file")
	}
	id := archiveID(entry.name)
	if !pluginIDPattern.MatchString(id) {
		return fmt.Errorf("invalid archive name %q", entry.name)
	}
	state, ok := policy.Locks.Install(id)
	if !ok || state.Previous == nil {
		return fmt.Errorf("no previous archive for %q", id)
	}
	raw, err := files.read(state.Previous.Archive, MaxPackageArchiveBytes)
	if err != nil {
		return err
	}
	pkg, err := verifyStoredPackage(raw, id, state.Previous.stored(), policy.Trust, policy.Locks)
	if err != nil {
		return fmt.Errorf("previous archive: %w", err)
	}
	compiled, err := compileGuest(ctx, compiler, pkg.Module)
	if err != nil {
		return fmt.Errorf("previous archive: %w", err)
	}
	plugin.recovery = &staticRecovery{raw: raw, pkg: pkg}
	plugin.compiled = compiled
	plugin.effective = scannedPlugin{
		name:     entry.name,
		manifest: pkg.Manifest,
		module:   pkg.Module,
		digest:   pkg.ArchiveSHA256,
	}
	return nil
}
