package plugins

import (
	"context"
	"fmt"
	"sort"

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
	ID           string              `json:"id"`
	Version      string              `json:"version"`
	ABI          string              `json:"abi"`
	Module       string              `json:"module"`
	License      string              `json:"license"`
	Capabilities []string            `json:"capabilities"`
	Failures     uint64              `json:"failures"`
	Denials      uint64              `json:"denials"`
	Metrics      []MetricObservation `json:"metrics,omitempty"`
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
			ID:           inst.id,
			Version:      inst.manifest.Version,
			ABI:          inst.manifest.ABI,
			Module:       moduleName,
			License:      inst.manifest.License,
			Capabilities: append([]string(nil), inst.manifest.Capabilities...),
			Failures:     inst.failures.Load(),
			Denials:      inst.denials.Load(),
			Metrics:      inst.metricSnapshot(),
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
		return VerifyReport{OK: false, Modules: []VerifyEntry{}}, fmt.Errorf("plugin runtime is not loaded")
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
