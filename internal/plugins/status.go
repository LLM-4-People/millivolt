package plugins

import (
	"context"
	"fmt"
	"sort"

	"github.com/LLM-4-People/millivolt"
	"github.com/LLM-4-People/millivolt/internal/adminjson"
)

// Status is the read-only management view of the boot-loaded plugin set.
// It contains no credential material and no guest-supplied markup.
type Status struct {
	Enabled     bool            `json:"enabled"`
	Modules     []ModuleStatus  `json:"modules"`
	Descriptors []ModuleUI      `json:"descriptors,omitempty"`
	Recoveries  []RecoveryEvent `json:"recoveries,omitempty"`
}

type ModuleStatus struct {
	ID      string `json:"id"`
	Version string `json:"version"`
	ABI     string `json:"abi"`
	Module  string `json:"module"`
	License string `json:"license"`
	// ArchiveSHA256 is the exact verified archive digest captured at boot. It is
	// empty for a legacy .wasm pair and never re-derived from current lock state.
	ArchiveSHA256 string              `json:"archive_sha256,omitempty"`
	Capabilities  []string            `json:"capabilities"`
	Failures      uint64              `json:"failures"`
	Denials       uint64              `json:"denials"`
	Metrics       []MetricObservation `json:"metrics,omitempty"`
	// Managed is the boot-captured fact that this instance loaded from a
	// committed install record (LoadDirWithPolicy marks it once, after boot
	// adoption). It is never re-derived from the current lock document: a
	// post-boot uninstall removes the record while the module keeps running,
	// and only the boot fact can tell that staged unload apart from a legacy
	// .wasm pair that never had a record (H4).
	Managed bool `json:"managed"`
}

// MetricObservation is one bounded numeric observation a guest recorded
// through mv_emit_metric. Only the latest value per name is retained.
type MetricObservation struct {
	Name  string  `json:"name"`
	Value float64 `json:"value"`
}

// RecoveryEvent records one boot-time healing of an invalid active archive
// from its fully verified previous archive, so the operator sees in status
// what the prominent boot log line reported.
type RecoveryEvent struct {
	ID      string `json:"id"`
	Archive string `json:"archive"`
	Version string `json:"version"`
}

type ModuleUI struct {
	PluginID string    `json:"plugin_id"`
	Tools    []ToolUI  `json:"tools,omitempty"`
	Panels   []PanelUI `json:"panels,omitempty"`
}

type ToolUI struct {
	Name        string `json:"name"`
	Description string `json:"description"`
	Capability  string `json:"capability"`
}

type PanelUI struct {
	ID    string            `json:"id"`
	Title string            `json:"title"`
	Data  map[string]string `json:"data,omitempty"`
}

// guestOutput is the one declaration channel: the document a guest writes
// through mv_write_output. Logs and metrics never travel in this document;
// they flow through the gated mv_log and mv_emit_metric imports, and a guest
// error is a log line, so the output schema carries declarations only.
type guestOutput struct {
	Tools  []ToolUI  `json:"tools"`
	Panels []PanelUI `json:"panels"`
}

// Descriptor bounds mirror the ABI v1 wire caps. A document that exceeds
// any of them is rejected whole with a counted denial, never truncated:
// silent truncation let a guest publish a partial UI the operator never
// approved (R1-32).
const (
	maxDescriptorTools     = 16
	maxDescriptorPanels    = 16
	maxDescriptorNameBytes = 128
	maxPanelDataEntries    = 24
	maxPanelDataKeyBytes   = 64
	maxPanelDataValueBytes = 256
)

// outputDocument is the validated form of one guest output: the exact bytes
// the guest wrote plus the decoded declarations. It is immutable after
// publication, so status snapshots can share it without copying.
type outputDocument struct {
	raw []byte
	doc *guestOutput
}

// validateGuestOutput applies the strict adminjson boundary and every
// descriptor bound at the guest-call trust boundary, before anything is
// stored or published. Capability gating is part of validation: tools
// require declare_tool and panels require declare_ui_panel, so a log-only
// guest publishes nothing. Every error is a static class string, safe to
// log and to count; no guest content enters the diagnostic.
func validateGuestOutput(raw []byte, manifest *PluginManifest) (*guestOutput, error) {
	var doc guestOutput
	if err := adminjson.Unmarshal(raw, &doc); err != nil {
		return nil, fmt.Errorf("malformed output document")
	}
	if len(doc.Tools) > maxDescriptorTools {
		return nil, fmt.Errorf("too many tools")
	}
	if len(doc.Panels) > maxDescriptorPanels {
		return nil, fmt.Errorf("too many panels")
	}
	if len(doc.Tools) > 0 && !manifest.allows(capDeclareTool) {
		return nil, fmt.Errorf("tools declared without the declare_tool capability")
	}
	if len(doc.Panels) > 0 && !manifest.allows(capDeclareUIPanel) {
		return nil, fmt.Errorf("panels declared without the declare_ui_panel capability")
	}
	for _, tool := range doc.Tools {
		if tool.Name == "" || len(tool.Name) > maxDescriptorNameBytes {
			return nil, fmt.Errorf("tool name out of bounds")
		}
		if len(tool.Description) > maxDescriptorNameBytes || len(tool.Capability) > maxDescriptorNameBytes {
			return nil, fmt.Errorf("tool descriptor field out of bounds")
		}
	}
	for _, panel := range doc.Panels {
		if panel.ID == "" || len(panel.ID) > maxDescriptorNameBytes {
			return nil, fmt.Errorf("panel id out of bounds")
		}
		if len(panel.Title) > maxDescriptorNameBytes {
			return nil, fmt.Errorf("panel title out of bounds")
		}
		if len(panel.Data) > maxPanelDataEntries {
			return nil, fmt.Errorf("too many panel data entries")
		}
		for key, value := range panel.Data {
			if key == "" || len(key) > maxPanelDataKeyBytes || len(value) > maxPanelDataValueBytes {
				return nil, fmt.Errorf("panel data entry out of bounds")
			}
		}
	}
	return &doc, nil
}

// Status returns a snapshot of loaded modules and the descriptors they have
// emitted. A descriptor is data for the core UI to render, never HTML or JS.
// A nil runtime answers a disabled, empty status.
func (r *Runtime) Status() Status {
	status := Status{Modules: []ModuleStatus{}}
	if r == nil {
		return status
	}
	r.mu.Lock()
	instances := append([]*instance(nil), r.instances...)
	recoveries := append([]RecoveryEvent(nil), r.recoveries...)
	r.mu.Unlock()
	status.Enabled = len(instances) > 0
	status.Recoveries = recoveries
	for _, inst := range instances {
		moduleName := inst.manifest.Module
		if inst.archive != "" {
			moduleName = inst.archive
		}
		status.Modules = append(status.Modules, ModuleStatus{
			ID:            inst.id,
			Version:       inst.manifest.Version,
			ABI:           inst.manifest.ABI,
			Module:        moduleName,
			License:       inst.manifest.License,
			ArchiveSHA256: inst.archiveSHA256,
			Capabilities:  append([]string(nil), inst.manifest.Capabilities...),
			Failures:      inst.failures.Load(),
			Denials:       inst.denials.Load(),
			Metrics:       inst.metricSnapshot(),
			Managed:       inst.managed,
		})
		if value := inst.lastOutput.Load(); value != nil {
			doc := value.(*outputDocument).doc
			ui := ModuleUI{
				PluginID: inst.id,
				Tools:    append([]ToolUI(nil), doc.Tools...),
				Panels:   append([]PanelUI(nil), doc.Panels...),
			}
			if len(ui.Tools) > 0 || len(ui.Panels) > 0 {
				status.Descriptors = append(status.Descriptors, ui)
			}
		}
	}
	return status
}

// metricSnapshot returns the instance's observations sorted by name.
func (i *instance) metricSnapshot() []MetricObservation {
	i.metricsMu.Lock()
	defer i.metricsMu.Unlock()
	if len(i.metrics) == 0 {
		return nil
	}
	out := make([]MetricObservation, 0, len(i.metrics))
	for name, value := range i.metrics {
		out = append(out, MetricObservation{Name: name, Value: value})
	}
	sort.Slice(out, func(a, b int) bool { return out[a].Name < out[b].Name })
	return out
}

// The staged vocabulary: what a process restart will do to one install.
// stagedLoad covers a committed archive that is not loaded yet and a
// committed version that differs from the loaded one (update/rollback);
// stagedUnload covers a boot-managed module whose install record is gone.
const (
	stagedLoad   = "load"
	stagedUnload = "unload"

	rollbackDirectionBackward   = "rollback"
	rollbackDirectionForward    = "rollforward"
	rollbackDirectionByteSwitch = "switch"
)

// InstallStatus is one committed install projected against the boot-loaded
// set, so the operator sees what a restart will change instead of inferring
// it from a session receipt (H4). Version and Source come from the lock
// record; LoadedVersion is the running module's version. Staged is "load",
// "unload" or "" (settled). A loaded archive is settled only when both its
// version and boot-captured archive digest match the committed install.
// Rollback* projects the retained previous archive as the next reversible
// action, including server-classified direction and restart truth.
type InstallStatus struct {
	ID                      string `json:"id"`
	Version                 string `json:"version"`
	Source                  string `json:"source"`
	ArchiveSHA256           string `json:"archive_sha256,omitempty"`
	Loaded                  bool   `json:"loaded"`
	LoadedVersion           string `json:"loaded_version,omitempty"`
	LoadedArchiveSHA256     string `json:"loaded_archive_sha256,omitempty"`
	Staged                  string `json:"staged"`
	RollbackAvailable       bool   `json:"rollback_available"`
	RollbackDirection       string `json:"rollback_direction,omitempty"`
	RollbackVersion         string `json:"rollback_version,omitempty"`
	RollbackArchiveSHA256   string `json:"rollback_archive_sha256,omitempty"`
	RollbackRestartRequired bool   `json:"rollback_restart_required"`
}

// archiveRestartRequired is the single loaded-versus-target byte comparison.
// It sees the boot snapshot, so callers never infer restart truth from version
// strings or from the mutable lock alone.
func archiveRestartRequired(status Status, id, targetDigest string) bool {
	if targetDigest == "" {
		return true
	}
	for _, module := range status.Modules {
		if module.ID == id {
			return module.ArchiveSHA256 != targetDigest
		}
	}
	return true
}

// RestartRequiredForArchive reports whether loading targetDigest for id would
// replace the boot-loaded bytes. A nil runtime has no loaded match and therefore
// always requires a restart.
func (r *Runtime) RestartRequiredForArchive(id, targetDigest string) bool {
	if r == nil {
		return true
	}
	return archiveRestartRequired(r.Status(), id, targetDigest)
}

// InstallStatuses projects the committed install set (the lock document)
// against the boot-loaded status: one entry per id in the union of recorded
// installs and managed loaded modules, sorted by id, plus whether any entry
// is staged. A recorded install whose archive is not loaded - or whose
// committed version or archive digest differs from the loaded one - stages a
// load; a managed loaded module whose record is gone stages an unload. Digest
// equality is authoritative for capability equality because capabilities live
// inside the hashed archive. A legacy .wasm pair or a lockless boot load carries
// Managed=false and never stages an unload: without a boot record there is no
// committed state to remove. The caller reads the lock document once per status
// request; a missing document is empty committed state (LoadLocks), never an
// error.
func InstallStatuses(status Status, locks *Locks) ([]InstallStatus, bool) {
	loaded := make(map[string]ModuleStatus, len(status.Modules))
	for _, m := range status.Modules {
		loaded[m.ID] = m
	}
	ids := make(map[string]bool)
	if locks != nil {
		for id := range locks.Installs {
			ids[id] = true
		}
	}
	for id, m := range loaded {
		if m.Managed {
			ids[id] = true
		}
	}
	out := make([]InstallStatus, 0, len(ids))
	pending := false
	for id := range ids {
		entry := InstallStatus{ID: id}
		state, recorded := locks.Install(id)
		if recorded {
			entry.Version = state.Version
			entry.Source = state.Source
			entry.ArchiveSHA256 = state.ArchiveSHA256
		}
		m, isLoaded := loaded[id]
		entry.Loaded = isLoaded
		if isLoaded {
			entry.LoadedVersion = m.Version
			entry.LoadedArchiveSHA256 = m.ArchiveSHA256
		}
		if recorded && state.Previous != nil {
			previous := state.Previous
			entry.RollbackVersion = previous.Version
			entry.RollbackArchiveSHA256 = previous.ArchiveSHA256
			entry.RollbackRestartRequired = archiveRestartRequired(status, id, previous.ArchiveSHA256)
			comparison, err := millivolt.CompareVersions(previous.Version, state.Version)
			if err != nil {
				// LoadLocks validates versions. Keep a hand-built invalid state
				// fail-closed rather than guessing a direction in the UI.
				entry.RollbackDirection = ""
			} else {
				entry.RollbackAvailable = true
				switch {
				case comparison < 0:
					entry.RollbackDirection = rollbackDirectionBackward
				case comparison > 0:
					entry.RollbackDirection = rollbackDirectionForward
				default:
					entry.RollbackDirection = rollbackDirectionByteSwitch
				}
			}
		}
		switch {
		case recorded && (!isLoaded || state.Version != m.Version || state.ArchiveSHA256 != m.ArchiveSHA256):
			entry.Staged = stagedLoad
		case !recorded && isLoaded && m.Managed:
			entry.Staged = stagedUnload
		}
		if entry.Staged != "" {
			pending = true
		}
		out = append(out, entry)
	}
	sort.Slice(out, func(a, b int) bool { return out[a].ID < out[b].ID })
	return out, pending
}

// VerifyReport is the result of re-reading plugin files without loading them.
type VerifyReport struct {
	OK      bool          `json:"ok"`
	Modules []VerifyEntry `json:"modules"`
}

type VerifyEntry struct {
	File   string `json:"file"`
	ID     string `json:"id,omitempty"`
	OK     bool   `json:"ok"`
	Detail string `json:"detail,omitempty"`
}

// Verify re-checks the committed plugin files through the shared directory
// scan without running guest code, applying the boot policy explicitly: trust
// signatures, the committed digest pins, the version floor, the duplicate-id
// refusal and the compile/export pre-flight for every module. Boot
// additionally instantiates each accepted module and runs its start function
// and mv_init, so an all-ok report means the set passes every static boot check
// and compiles with the full lifecycle export surface; it does not prove the
// guest's initialization succeeds. The pins come from the committed lock
// document, not the boot snapshot, so state committed after boot is honored.
// Each entry becomes one report row; an entry refusal is the row's detail,
// never a silent pass. A nil runtime refuses: it cannot know the boot trust or
// committed pins, and must not report a policy it cannot apply.
func (r *Runtime) Verify(ctx context.Context, dir string) (VerifyReport, error) {
	if r == nil {
		return VerifyReport{OK: false, Modules: []VerifyEntry{}}, NewRefusal(fmt.Errorf("plugin runtime is not loaded"))
	}
	report := VerifyReport{OK: true, Modules: []VerifyEntry{}}
	if dir == "" {
		return report, nil
	}
	scanned, err := scanPluginDir(dir)
	if err != nil {
		return report, err
	}
	trust := r.trust
	var locks *Locks
	if r.lockPath != "" {
		locks, err = LoadLocks(r.lockPath)
		if err != nil {
			return report, err
		}
	}
	for _, entry := range scanned {
		item := VerifyEntry{File: entry.name}
		if entry.manifest != nil {
			item.ID = entry.manifest.ID
		}
		err := entry.err
		if err == nil {
			err = trust.Verify(entry.manifest)
		}
		if err == nil {
			err = locks.Check(entry.name, entry.digest)
		}
		if err == nil {
			err = CheckMinMillivolt(entry.manifest.MinMillivolt)
		}
		if err == nil {
			// The shared scan owner's duplicate-id fact: a set boot refuses
			// is never reported loadable (H1).
			err = entry.duplicate
		}
		if err == nil {
			// The same compile/export pre-flight boot applies before it
			// instantiates, with no guest code executed (RB3).
			err = r.checkGuest(ctx, entry.module)
		}
		if err != nil {
			item.Detail = err.Error()
		} else {
			item.OK = true
		}
		report.OK = report.OK && item.OK
		report.Modules = append(report.Modules, item)
	}
	return report, nil
}
