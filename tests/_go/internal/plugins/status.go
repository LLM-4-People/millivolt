package plugins

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/LLM-4-People/millivolt/internal/plugins/wasmfixture"
)

func TestStatusAndDescriptors(t *testing.T) {
	dir := t.TempDir()
	writePlugin(t, dir, "fixture", fixtureModule(), []string{"declare_ui_panel"})
	r := newTestRuntime(t)
	if err := r.LoadDir(context.Background(), dir); err != nil {
		t.Fatal(err)
	}
	r.PublishRecord(context.Background(), recordForTest())

	status := r.Status()
	if !status.Enabled || len(status.Modules) != 1 {
		t.Fatalf("status = %+v", status)
	}
	module := status.Modules[0]
	if module.ID != "fixture" || module.ABI != "v1" || len(module.Capabilities) != 1 {
		t.Fatalf("module status = %+v", module)
	}
	if len(status.Descriptors) != 1 {
		t.Fatalf("fixture declared one panel, got %+v", status.Descriptors)
	}
	ui := status.Descriptors[0]
	if ui.PluginID != "fixture" || len(ui.Panels) != 1 || ui.Panels[0].ID != "fixture" || ui.Panels[0].Data["status"] != "ok" {
		t.Fatalf("descriptor = %+v", ui)
	}
	if len(ui.Tools) != 0 {
		t.Fatalf("fixture declared no tools, got %+v", ui.Tools)
	}
}

func TestStatusNilReceiver(t *testing.T) {
	var r *Runtime
	status := r.Status()
	if status.Enabled || len(status.Modules) != 0 || len(status.Descriptors) != 0 {
		t.Fatalf("nil runtime status = %+v", status)
	}
	if r.Enabled() || r.Failures() != 0 || r.Denials() != 0 || r.LastOutput() != nil {
		t.Fatal("nil runtime must answer disabled empty state")
	}
	if err := r.Close(context.Background()); err != nil {
		t.Fatalf("nil runtime Close = %v", err)
	}
}

// TestStatusDenialsArePerInstance is the R1-35 regression: the PR kept only
// the last instance's denial count, so a multi-plugin set misreported. Each
// instance accumulates its own refusals across calls.
func TestStatusDenialsArePerInstance(t *testing.T) {
	bad := []byte(`{"panels":`)
	dir := t.TempDir()
	deniedCode := fixtureModuleWith([]string{"mv_write_output"},
		handleBody(callImport(0, 0, len(bad))), []dataChunk{{Offset: 0, Bytes: bad}})
	writePlugin(t, dir, "denied", deniedCode, []string{"declare_ui_panel"})
	writePlugin(t, dir, "quiet", fixtureModule(), []string{"declare_ui_panel"})
	r := newTestRuntime(t)
	if err := r.LoadDir(context.Background(), dir); err != nil {
		t.Fatal(err)
	}
	r.PublishRecord(context.Background(), recordForTest())
	r.PublishRecord(context.Background(), recordForTest())
	status := r.Status()
	byID := map[string]ModuleStatus{}
	for _, module := range status.Modules {
		byID[module.ID] = module
	}
	if byID["denied"].Denials != 2 {
		t.Fatalf("denied instance denials = %d, want 2 accumulated", byID["denied"].Denials)
	}
	if byID["quiet"].Denials != 0 {
		t.Fatalf("quiet instance denials = %d, want 0 (no last-instance-wins)", byID["quiet"].Denials)
	}
	if total := r.Denials(); total != 2 {
		t.Fatalf("Denials() = %d, want the per-instance sum 2", total)
	}
}

func TestStatusReportsArchiveFilename(t *testing.T) {
	dir := t.TempDir()
	writeRuntimeArchive(t, dir, "fixture", "0.1.0", fixtureModule(), []string{"declare_ui_panel"}, "", nil)
	r := newTestRuntime(t)
	if err := r.LoadDir(context.Background(), dir); err != nil {
		t.Fatal(err)
	}
	r.PublishRecord(context.Background(), recordForTest())
	status := r.Status()
	if len(status.Modules) != 1 || status.Modules[0].Module != "fixture.mvplugin" {
		t.Fatalf("status = %+v", status)
	}
	if len(status.Descriptors) != 1 {
		t.Fatalf("fixture declared one panel, got %+v", status.Descriptors)
	}
}

func TestVerifyReportsDigestDrift(t *testing.T) {
	dir := t.TempDir()
	code := fixtureModule()
	writePlugin(t, dir, "fixture", code, []string{"declare_ui_panel"})
	r := newTestRuntime(t)

	report, err := r.Verify(context.Background(), dir)
	if err != nil || !report.OK || len(report.Modules) != 1 || !report.Modules[0].OK {
		t.Fatalf("verify = %+v, %v", report, err)
	}

	manifestPath := filepath.Join(dir, "fixture.json")
	raw, err := os.ReadFile(manifestPath)
	if err != nil {
		t.Fatal(err)
	}
	changed := strings.Replace(string(raw), pluginHash(code), strings.Repeat("0", 64), 1)
	if err := os.WriteFile(manifestPath, []byte(changed), 0o600); err != nil {
		t.Fatal(err)
	}
	report, err = r.Verify(context.Background(), dir)
	if err != nil || report.OK || len(report.Modules) != 1 || !strings.Contains(report.Modules[0].Detail, "digest") {
		t.Fatalf("verify after drift = %+v, %v", report, err)
	}
}

func TestVerifyAcceptsArchive(t *testing.T) {
	dir := t.TempDir()
	writeRuntimeArchive(t, dir, "fixture", "0.1.0", fixtureModule(), []string{"log"}, "", nil)
	r := newTestRuntime(t)
	report, err := r.Verify(context.Background(), dir)
	if err != nil || !report.OK || len(report.Modules) != 1 {
		t.Fatalf("verify = %+v, %v", report, err)
	}
	if report.Modules[0].File != "fixture.mvplugin" || report.Modules[0].ID != "fixture" {
		t.Fatalf("verify entry = %+v", report.Modules[0])
	}
	if err := os.WriteFile(filepath.Join(dir, "fixture.mvplugin"), []byte("bad"), 0o600); err != nil {
		t.Fatal(err)
	}
	report, err = r.Verify(context.Background(), dir)
	if err != nil || report.OK || len(report.Modules) != 1 || report.Modules[0].OK {
		t.Fatalf("verify after tamper = %+v, %v", report, err)
	}
}

// TestVerifyAppliesBootPolicy is the H1 regression (ported from the security
// sandbox with neutral fixtures): Verify reported OK for archives the boot
// policy refuses (unsigned under configured trust, committed pin mismatch,
// version floor), so "verify: all ok" did not mean loadable. Verify now
// applies the same trust, committed-pin and floor policy as boot, without
// loading code, and a fully verified set still reports ok.
func TestVerifyAppliesBootPolicy(t *testing.T) {
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	code := fixtureModule()

	t.Run("unsigned under configured trust", func(t *testing.T) {
		dir := t.TempDir()
		trust, err := LoadTrust(writeTrust(t, dir, "release", pub))
		if err != nil {
			t.Fatal(err)
		}
		writeRuntimeArchive(t, dir, "gap", "0.1.0", code, []string{capLog}, "", nil)
		r := newTestRuntime(t)
		if err := r.LoadDirWithPolicy(context.Background(), dir, trust, nil); err == nil {
			t.Fatal("boot accepted an unsigned archive under configured trust")
		}
		report, err := r.Verify(context.Background(), dir)
		if err != nil {
			t.Fatal(err)
		}
		if report.OK || len(report.Modules) != 1 || !strings.Contains(report.Modules[0].Detail, "unsigned") {
			t.Fatalf("Verify reported loadable for an unsigned archive: %+v", report)
		}
	})

	t.Run("committed pin mismatch", func(t *testing.T) {
		dir := t.TempDir()
		trust, err := LoadTrust(writeTrust(t, dir, "release", pub))
		if err != nil {
			t.Fatal(err)
		}
		writeRuntimeArchive(t, dir, "pinned", "0.1.0", code, []string{capLog}, "release", priv)
		lockPath := filepath.Join(t.TempDir(), "plugins.lock.json")
		locks := &Locks{
			Pins:     map[string]string{"pinned.mvplugin": strings.Repeat("ab", 32)},
			Installs: map[string]InstallState{},
		}
		if err := locks.Save(lockPath); err != nil {
			t.Fatal(err)
		}
		r := newTestRuntime(t)
		r.SetLockPath(lockPath)
		if err := r.LoadDirWithPolicy(context.Background(), dir, trust, locks); err == nil || !strings.Contains(err.Error(), "pinned") {
			t.Fatalf("boot accepted a pin mismatch: %v", err)
		}
		report, err := r.Verify(context.Background(), dir)
		if err != nil {
			t.Fatal(err)
		}
		if report.OK || len(report.Modules) != 1 || !strings.Contains(report.Modules[0].Detail, "pinned") {
			t.Fatalf("Verify reported loadable despite the committed pin mismatch: %+v", report)
		}
	})

	t.Run("version floor", func(t *testing.T) {
		dir := t.TempDir()
		trust, err := LoadTrust(writeTrust(t, dir, "release", pub))
		if err != nil {
			t.Fatal(err)
		}
		manifest := &PluginManifest{
			ID:           "floor",
			Version:      "0.1.0",
			ABI:          "v1",
			MinMillivolt: "999.0.0",
			Capabilities: []string{capLog},
			Module:       PackageModuleName,
			ModuleSHA256: pluginHash(code),
			License:      "MIT",
		}
		signManifest(manifest, "release", priv)
		raw := makePackageZip(t,
			packageZipEntry{name: PackageManifestName, data: []byte(mustManifestJSON(t, manifest))},
			packageZipEntry{name: PackageModuleName, data: code},
		)
		if err := os.WriteFile(filepath.Join(dir, "floor.mvplugin"), raw, 0o600); err != nil {
			t.Fatal(err)
		}
		r := newTestRuntime(t)
		if err := r.LoadDirWithPolicy(context.Background(), dir, trust, nil); err == nil || !strings.Contains(err.Error(), "requires millivolt") {
			t.Fatalf("boot accepted an over-floor archive: %v", err)
		}
		report, err := r.Verify(context.Background(), dir)
		if err != nil {
			t.Fatal(err)
		}
		if report.OK || len(report.Modules) != 1 || !strings.Contains(report.Modules[0].Detail, "requires millivolt") {
			t.Fatalf("Verify reported loadable despite the version floor: %+v", report)
		}
	})

	t.Run("duplicate id", func(t *testing.T) {
		dir := t.TempDir()
		// A .wasm pair and a .mvplugin archive naming one id: boot refuses
		// the set, so Verify must report the same refusal, not all-ok (H1).
		writePlugin(t, dir, "dup", code, []string{capLog})
		writeRuntimeArchive(t, dir, "dup", "0.1.0", code, []string{capLog}, "", nil)
		r := newTestRuntime(t)
		bootErr := r.LoadDir(context.Background(), dir)
		if bootErr == nil || !strings.Contains(bootErr.Error(), "duplicate plugin id") {
			t.Fatalf("boot accepted a duplicate id: %v", bootErr)
		}
		report, err := r.Verify(context.Background(), dir)
		if err != nil {
			t.Fatal(err)
		}
		if report.OK {
			t.Fatalf("Verify reported loadable for a directory boot refuses: %+v", report)
		}
		dupRows := 0
		for _, row := range report.Modules {
			if strings.Contains(row.Detail, "duplicate plugin id") {
				dupRows++
			}
		}
		if dupRows != 1 {
			t.Fatalf("Verify rows = %+v, want exactly one duplicate-id refusal naming the cause", report.Modules)
		}
	})

	t.Run("verified set stays ok", func(t *testing.T) {
		dir := t.TempDir()
		trust, err := LoadTrust(writeTrust(t, dir, "release", pub))
		if err != nil {
			t.Fatal(err)
		}
		raw := writeRuntimeArchive(t, dir, "good", "0.1.0", code, []string{capLog}, "release", priv)
		lockPath := filepath.Join(t.TempDir(), "plugins.lock.json")
		locks := &Locks{Pins: map[string]string{}, Installs: map[string]InstallState{}}
		if err := locks.SetPin("good.mvplugin", pluginHash(raw)); err != nil {
			t.Fatal(err)
		}
		if err := locks.Save(lockPath); err != nil {
			t.Fatal(err)
		}
		r := newTestRuntime(t)
		r.SetLockPath(lockPath)
		if err := r.LoadDirWithPolicy(context.Background(), dir, trust, locks); err != nil {
			t.Fatalf("boot refused a fully verified archive: %v", err)
		}
		report, err := r.Verify(context.Background(), dir)
		if err != nil || !report.OK || len(report.Modules) != 1 || !report.Modules[0].OK || report.Modules[0].ID != "good" {
			t.Fatalf("Verify refused a fully verified archive: %+v, %v", report, err)
		}
	})

	t.Run("module bytes are not wasm", func(t *testing.T) {
		dir := t.TempDir()
		// A structurally valid package: real manifest, matching digest and
		// archive shape, but module bytes that cannot compile. Boot refuses
		// it, so Verify must not report it loadable (RB3).
		writeRuntimeArchive(t, dir, "shape", "0.1.0", []byte("this is not wasm at all"), []string{capLog}, "", nil)
		r := newTestRuntime(t)
		if err := r.LoadDir(context.Background(), dir); err == nil || !strings.Contains(err.Error(), "compile") {
			t.Fatalf("boot accepted non-WASM module bytes: %v", err)
		}
		report, err := r.Verify(context.Background(), dir)
		if err != nil {
			t.Fatal(err)
		}
		if report.OK || len(report.Modules) != 1 || !strings.Contains(report.Modules[0].Detail, "compile") {
			t.Fatalf("Verify reported loadable for non-WASM module bytes: %+v", report)
		}
	})

	t.Run("missing lifecycle export", func(t *testing.T) {
		dir := t.TempDir()
		writeRuntimeArchive(t, dir, "shape", "0.1.0", wasmfixture.ModuleMissingExport("mv_handle"), []string{capLog}, "", nil)
		r := newTestRuntime(t)
		if err := r.LoadDir(context.Background(), dir); err == nil || !strings.Contains(err.Error(), `missing export "mv_handle"`) {
			t.Fatalf("boot accepted a module without mv_handle: %v", err)
		}
		report, err := r.Verify(context.Background(), dir)
		if err != nil {
			t.Fatal(err)
		}
		if report.OK || len(report.Modules) != 1 || !strings.Contains(report.Modules[0].Detail, `missing export "mv_handle"`) {
			t.Fatalf("Verify reported loadable for a module without mv_handle: %+v", report)
		}
	})

	t.Run("void lifecycle export", func(t *testing.T) {
		// A lifecycle export declared () -> () violates the ABI's () -> i32
		// shape. The shared compile pre-flight must refuse it for both boot
		// and Verify, before any guest code runs (A3 N3/N4).
		for _, export := range []string{"mv_init", "mv_handle", "mv_shutdown"} {
			t.Run(export, func(t *testing.T) {
				dir := t.TempDir()
				writeRuntimeArchive(t, dir, "shape", "0.1.0", wasmfixture.ModuleVoidExport(export), []string{capLog}, "", nil)
				r := newTestRuntime(t)
				want := fmt.Sprintf("export %q must declare () -> i32", export)
				if err := r.LoadDir(context.Background(), dir); err == nil || !strings.Contains(err.Error(), want) {
					t.Fatalf("boot accepted a void %s: %v", export, err)
				}
				report, err := r.Verify(context.Background(), dir)
				if err != nil {
					t.Fatal(err)
				}
				if report.OK || len(report.Modules) != 1 || !strings.Contains(report.Modules[0].Detail, want) {
					t.Fatalf("Verify reported loadable for a void %s: %+v", export, report)
				}
			})
		}
	})

	t.Run("nil runtime refuses", func(t *testing.T) {
		dir := t.TempDir()
		writeRuntimeArchive(t, dir, "dev", "0.1.0", code, []string{capLog}, "", nil)
		var r *Runtime
		// A nil runtime cannot know the boot trust or committed pins, so it
		// refuses instead of silently skipping both.
		if _, err := r.Verify(context.Background(), dir); err == nil || !strings.Contains(err.Error(), "not loaded") {
			t.Fatalf("nil-runtime Verify = %v, want an explicit refusal", err)
		}
	})
}

func TestPinArchivePreservesInstallState(t *testing.T) {
	dir := t.TempDir()
	raw := writeRuntimeArchive(t, dir, "fixture", "0.1.0", fixtureModule(), []string{"log"}, "", nil)
	pkg, err := ReadPackage(raw)
	if err != nil {
		t.Fatal(err)
	}
	lockPath := filepath.Join(t.TempDir(), "plugins.lock.json")
	locks := &Locks{Pins: map[string]string{}, Installs: map[string]InstallState{}}
	if err := locks.SetInstall("fixture", InstallState{
		Version:         "0.1.0",
		Archive:         "fixture.mvplugin",
		Source:          "local",
		ResolvedVersion: "0.1.0",
		ArchiveSHA256:   pkg.ArchiveSHA256,
		InstalledAt:     "2026-01-01T00:00:00Z",
	}); err != nil {
		t.Fatal(err)
	}
	if err := locks.Save(lockPath); err != nil {
		t.Fatal(err)
	}
	r := newTestRuntime(t)
	if err := r.LoadDirWithPolicy(context.Background(), dir, nil, locks); err != nil {
		t.Fatal(err)
	}
	pinned, err := r.Pin(dir, lockPath)
	if err != nil {
		t.Fatal(err)
	}
	if len(pinned) != 1 || pinned[0] != "fixture.mvplugin" {
		t.Fatalf("pinned = %q", pinned)
	}
	loaded, err := LoadLocks(lockPath)
	if err != nil {
		t.Fatal(err)
	}
	if err := loaded.Check("fixture.mvplugin", pkg.ArchiveSHA256); err != nil {
		t.Fatalf("pin missing: %v", err)
	}
	if _, ok := loaded.Install("fixture"); !ok {
		t.Fatal("install metadata lost by Pin")
	}
}

func TestPinPreservesStateInstalledAfterBoot(t *testing.T) {
	dir := t.TempDir()
	raw := writeRuntimeArchive(t, dir, "fixture", "0.1.0", fixtureModule(), []string{"log"}, "", nil)
	pkg, err := ReadPackage(raw)
	if err != nil {
		t.Fatal(err)
	}
	lockPath := filepath.Join(t.TempDir(), "plugins.lock.json")
	r := newTestRuntime(t)
	bootLocks := &Locks{Pins: map[string]string{}, Installs: map[string]InstallState{}}
	if err := bootLocks.Save(lockPath); err != nil {
		t.Fatal(err)
	}
	if err := r.LoadDirWithPolicy(context.Background(), dir, nil, bootLocks); err != nil {
		t.Fatal(err)
	}
	// The installer commits its own state to disk and does not hot-swap the
	// boot-loaded runtime. Pin must read that authoritative state, not the
	// stale snapshot captured before the install.
	installed := &Locks{Pins: map[string]string{}, Installs: map[string]InstallState{}}
	if err := installed.SetInstall("fixture", InstallState{
		Version:         "0.1.0",
		Archive:         "fixture.mvplugin",
		Source:          "local",
		ResolvedVersion: "0.1.0",
		ArchiveSHA256:   pkg.ArchiveSHA256,
		InstalledAt:     "2026-01-01T00:00:00Z",
	}); err != nil {
		t.Fatal(err)
	}
	if err := installed.Save(lockPath); err != nil {
		t.Fatal(err)
	}
	if _, err := r.Pin(dir, lockPath); err != nil {
		t.Fatal(err)
	}
	loaded, err := LoadLocks(lockPath)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := loaded.Install("fixture"); !ok {
		t.Fatal("install metadata committed after boot was lost by Pin")
	}
}

func TestLoadDirWithPolicyRejectsArchivePinMismatch(t *testing.T) {
	dir := t.TempDir()
	writeRuntimeArchive(t, dir, "fixture", "0.1.0", fixtureModule(), []string{"log"}, "", nil)
	locks := &Locks{
		Pins:     map[string]string{"fixture.mvplugin": strings.Repeat("0", 64)},
		Installs: map[string]InstallState{},
	}
	r := newTestRuntime(t)
	err := r.LoadDirWithPolicy(context.Background(), dir, nil, locks)
	if err == nil || !strings.Contains(err.Error(), "pinned") {
		t.Fatalf("pin mismatch accepted: %v", err)
	}
}

// TestValidateGuestOutput drives every descriptor bound and capability gate
// at the validation owner: over-cap documents are rejected whole, never
// truncated, and every refusal is a static class string.
func TestValidateGuestOutput(t *testing.T) {
	bothCaps := &PluginManifest{Capabilities: []string{"declare_tool", "declare_ui_panel"}}
	toolOnly := &PluginManifest{Capabilities: []string{"declare_tool"}}
	panelOnly := &PluginManifest{Capabilities: []string{"declare_ui_panel"}}
	logOnly := &PluginManifest{Capabilities: []string{"log"}}
	manyTools := func(n int) string {
		var entries []string
		for i := 0; i < n; i++ {
			entries = append(entries, fmt.Sprintf(`{"name":"t%d","description":"d","capability":"read:metrics"}`, i))
		}
		return `{"tools":[` + strings.Join(entries, ",") + `]}`
	}
	manyPanels := func(n int) string {
		var entries []string
		for i := 0; i < n; i++ {
			entries = append(entries, fmt.Sprintf(`{"id":"p%d","title":"t"}`, i))
		}
		return `{"panels":[` + strings.Join(entries, ",") + `]}`
	}
	manyData := func(n int) string {
		var entries []string
		for i := 0; i < n; i++ {
			entries = append(entries, fmt.Sprintf(`"k%d":"v"`, i))
		}
		return `{"panels":[{"id":"p","title":"t","data":{` + strings.Join(entries, ",") + `}}]}`
	}
	for _, tc := range []struct {
		name     string
		raw      string
		manifest *PluginManifest
		valid    bool
	}{
		{"empty document", `{}`, bothCaps, true},
		{"valid tool", `{"tools":[{"name":"t","description":"d","capability":"read:metrics"}]}`, toolOnly, true},
		{"valid panel", string(fixtureResponse), panelOnly, true},
		{"malformed", `{"tools":`, bothCaps, false},
		{"unknown field", `{"tools":[],"logs":[]}`, bothCaps, false},
		{"duplicate key", `{"tools":[],"tools":[]}`, bothCaps, false},
		{"too many tools", manyTools(maxDescriptorTools + 1), bothCaps, false},
		{"tools at the cap", manyTools(maxDescriptorTools), bothCaps, true},
		{"too many panels", manyPanels(maxDescriptorPanels + 1), bothCaps, false},
		{"panels at the cap", manyPanels(maxDescriptorPanels), bothCaps, true},
		{"empty tool name", `{"tools":[{"name":"","description":"d","capability":"c"}]}`, bothCaps, false},
		{"oversized tool name", `{"tools":[{"name":"` + strings.Repeat("n", maxDescriptorNameBytes+1) + `","description":"d","capability":"c"}]}`, bothCaps, false},
		{"tool name at the cap", `{"tools":[{"name":"` + strings.Repeat("n", maxDescriptorNameBytes) + `","description":"d","capability":"c"}]}`, bothCaps, true},
		{"oversized description", `{"tools":[{"name":"t","description":"` + strings.Repeat("d", maxDescriptorNameBytes+1) + `","capability":"c"}]}`, bothCaps, false},
		{"oversized capability", `{"tools":[{"name":"t","description":"d","capability":"` + strings.Repeat("c", maxDescriptorNameBytes+1) + `"}]}`, bothCaps, false},
		{"empty panel id", `{"panels":[{"id":"","title":"t"}]}`, bothCaps, false},
		{"oversized panel id", `{"panels":[{"id":"` + strings.Repeat("p", maxDescriptorNameBytes+1) + `","title":"t"}]}`, bothCaps, false},
		{"oversized title", `{"panels":[{"id":"p","title":"` + strings.Repeat("t", maxDescriptorNameBytes+1) + `"}]}`, bothCaps, false},
		{"too many data entries", manyData(maxPanelDataEntries + 1), bothCaps, false},
		{"data at the cap", manyData(maxPanelDataEntries), bothCaps, true},
		{"empty data key", `{"panels":[{"id":"p","title":"t","data":{"":"v"}}]}`, bothCaps, false},
		{"oversized data key", `{"panels":[{"id":"p","title":"t","data":{"` + strings.Repeat("k", maxPanelDataKeyBytes+1) + `":"v"}}]}`, bothCaps, false},
		{"oversized data value", `{"panels":[{"id":"p","title":"t","data":{"k":"` + strings.Repeat("v", maxPanelDataValueBytes+1) + `"}}]}`, bothCaps, false},
		{"tools without declare_tool", `{"tools":[{"name":"t","description":"d","capability":"c"}]}`, panelOnly, false},
		{"panels without declare_ui_panel", string(fixtureResponse), toolOnly, false},
		{"log-only guest publishes nothing", string(fixtureResponse), logOnly, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			doc, err := validateGuestOutput([]byte(tc.raw), tc.manifest)
			if tc.valid && (err != nil || doc == nil) {
				t.Fatalf("valid document rejected: %v", err)
			}
			if !tc.valid {
				if err == nil {
					t.Fatal("invalid document accepted")
				}
				if doc != nil {
					t.Fatal("a rejected document returned a partial result")
				}
			}
		})
	}
}

// TestStatusManagedIsBootCaptured pins the H4 boot fact: an archive loaded
// with a committed install record is managed, a legacy .wasm pair never is,
// and the fact survives a post-boot record removal (uninstall). It is
// captured at boot in LoadDirWithPolicy, never re-derived from the current
// lock document, so a staged unload stays distinguishable from a boot-placed
// module that never had a record.
func TestStatusManagedIsBootCaptured(t *testing.T) {
	dir := t.TempDir()
	lockPath := filepath.Join(t.TempDir(), "plugins.lock.json")
	writeRuntimeArchive(t, dir, "managed", "0.1.0", fixtureModule(), []string{"log"}, "", nil)
	writePlugin(t, dir, "legacy", fixtureModule(), []string{"log"})
	r := newTestRuntime(t)
	r.SetLockPath(lockPath)
	locks, err := LoadLocks(lockPath)
	if err != nil {
		t.Fatal(err)
	}
	if err := r.LoadDirWithPolicy(context.Background(), dir, nil, locks); err != nil {
		t.Fatal(err)
	}
	// The projection is read through its JSON contract so the wire shape is
	// what the test pins, not the Go field name.
	managedOf := func() map[string]bool {
		raw, err := json.Marshal(r.Status())
		if err != nil {
			t.Fatal(err)
		}
		var doc struct {
			Modules []struct {
				ID      string `json:"id"`
				Managed bool   `json:"managed"`
			} `json:"modules"`
		}
		if err := json.Unmarshal(raw, &doc); err != nil {
			t.Fatal(err)
		}
		out := map[string]bool{}
		for _, m := range doc.Modules {
			out[m.ID] = m.Managed
		}
		return out
	}
	managed := managedOf()
	if !managed["managed"] || managed["legacy"] {
		t.Fatalf("boot managed facts = %v, want the recorded archive managed and the .wasm pair not", managed)
	}
	// A post-boot uninstall removes the record; the running instance keeps
	// its boot fact so the install projection can stage the unload.
	locks.RemoveInstall("managed")
	if err := locks.Save(lockPath); err != nil {
		t.Fatal(err)
	}
	if managed = managedOf(); !managed["managed"] {
		t.Fatalf("managed was re-derived from the current lock: %v", managed)
	}
}

// TestInstallStatusesProjection is the H4 projection table: the committed
// install set and the boot-loaded managed modules project onto one sorted
// entry per id, with the staged fact and the server-authoritative pending
// flag. A nil lock document is empty committed state, never a panic.
func TestInstallStatusesProjection(t *testing.T) {
	module := func(id, version string, managed bool) ModuleStatus {
		return ModuleStatus{ID: id, Version: version, Managed: managed}
	}
	// Inject the digest through the wire shape so this regression compiles
	// against the parent that does not yet project the field. The old mapper
	// silently drops it and exposes the same-version byte-change defect.
	withDigest := func(module ModuleStatus, digest string) ModuleStatus {
		raw, err := json.Marshal(module)
		if err != nil {
			t.Fatal(err)
		}
		var fields map[string]any
		if err := json.Unmarshal(raw, &fields); err != nil {
			t.Fatal(err)
		}
		fields["archive_sha256"] = digest
		raw, err = json.Marshal(fields)
		if err != nil {
			t.Fatal(err)
		}
		var out ModuleStatus
		if err := json.Unmarshal(raw, &out); err != nil {
			t.Fatal(err)
		}
		return out
	}
	record := func(version string) InstallState {
		return InstallState{Version: version, Source: "github:owner/repo@v" + version}
	}
	for _, tc := range []struct {
		name     string
		status   Status
		installs map[string]InstallState
		want     []InstallStatus
		pending  bool
	}{
		{
			name:   "empty set",
			status: Status{Modules: []ModuleStatus{}},
			want:   []InstallStatus{},
		},
		{
			name:     "settled loaded install",
			status:   Status{Modules: []ModuleStatus{module("alpha", "0.1.0", true)}},
			installs: map[string]InstallState{"alpha": record("0.1.0")},
			want: []InstallStatus{
				{ID: "alpha", Version: "0.1.0", Source: "github:owner/repo@v0.1.0", Loaded: true, LoadedVersion: "0.1.0"},
			},
		},
		{
			name:   "same version and same archive digest stays settled",
			status: Status{Modules: []ModuleStatus{withDigest(module("alpha", "0.1.0", true), strings.Repeat("a", 64))}},
			installs: map[string]InstallState{"alpha": func() InstallState {
				state := record("0.1.0")
				state.ArchiveSHA256 = strings.Repeat("a", 64)
				return state
			}()},
			want: []InstallStatus{
				{ID: "alpha", Version: "0.1.0", Source: "github:owner/repo@v0.1.0", ArchiveSHA256: strings.Repeat("a", 64), Loaded: true, LoadedVersion: "0.1.0", LoadedArchiveSHA256: strings.Repeat("a", 64)},
			},
		},
		{
			name:   "same version with different archive digest stages a load",
			status: Status{Modules: []ModuleStatus{withDigest(module("alpha", "0.1.0", true), strings.Repeat("a", 64))}},
			installs: map[string]InstallState{"alpha": func() InstallState {
				state := record("0.1.0")
				state.ArchiveSHA256 = strings.Repeat("b", 64)
				return state
			}()},
			want: []InstallStatus{
				{ID: "alpha", Version: "0.1.0", Source: "github:owner/repo@v0.1.0", ArchiveSHA256: strings.Repeat("b", 64), Loaded: true, LoadedVersion: "0.1.0", LoadedArchiveSHA256: strings.Repeat("a", 64), Staged: "load"},
			},
			pending: true,
		},
		{
			name:   "same version byte switch retains a neutral rollback direction",
			status: Status{Modules: []ModuleStatus{withDigest(module("alpha", "0.1.0", true), strings.Repeat("a", 64))}},
			installs: map[string]InstallState{"alpha": func() InstallState {
				state := record("0.1.0")
				state.ArchiveSHA256 = strings.Repeat("b", 64)
				state.Previous = &PreviousInstallState{
					Version: "0.1.0", Archive: "alpha.mvplugin.prev",
					ArchiveSHA256: strings.Repeat("a", 64), Source: state.Source,
				}
				return state
			}()},
			want: []InstallStatus{{
				ID: "alpha", Version: "0.1.0", Source: "github:owner/repo@v0.1.0",
				ArchiveSHA256: strings.Repeat("b", 64), Loaded: true, LoadedVersion: "0.1.0",
				LoadedArchiveSHA256: strings.Repeat("a", 64), Staged: "load",
				RollbackAvailable: true, RollbackDirection: "switch", RollbackVersion: "0.1.0",
				RollbackArchiveSHA256: strings.Repeat("a", 64), RollbackRestartRequired: false,
			}},
			pending: true,
		},
		{
			name:     "committed not loaded stages a load",
			status:   Status{Modules: []ModuleStatus{}},
			installs: map[string]InstallState{"beta": record("0.2.0")},
			want: []InstallStatus{
				{ID: "beta", Version: "0.2.0", Source: "github:owner/repo@v0.2.0", Staged: "load"},
			},
			pending: true,
		},
		{
			name:     "version change stages the committed version over the loaded one",
			status:   Status{Modules: []ModuleStatus{module("alpha", "0.1.0", true)}},
			installs: map[string]InstallState{"alpha": record("0.3.0")},
			want: []InstallStatus{
				{ID: "alpha", Version: "0.3.0", Source: "github:owner/repo@v0.3.0", Loaded: true, LoadedVersion: "0.1.0", Staged: "load"},
			},
			pending: true,
		},
		{
			name:   "removed record stages the unload of a managed module",
			status: Status{Modules: []ModuleStatus{module("alpha", "0.1.0", true)}},
			want: []InstallStatus{
				{ID: "alpha", Loaded: true, LoadedVersion: "0.1.0", Staged: "unload"},
			},
			pending: true,
		},
		{
			name:   "unmanaged loaded module without a record never stages an unload",
			status: Status{Modules: []ModuleStatus{module("legacy", "0.1.0", false)}},
			want:   []InstallStatus{},
		},
		{
			name:     "entries sort by id across both sources",
			status:   Status{Modules: []ModuleStatus{module("zeta", "0.1.0", true), module("alpha", "0.1.0", true)}},
			installs: map[string]InstallState{"beta": record("0.2.0")},
			want: []InstallStatus{
				{ID: "alpha", Loaded: true, LoadedVersion: "0.1.0", Staged: "unload"},
				{ID: "beta", Version: "0.2.0", Source: "github:owner/repo@v0.2.0", Staged: "load"},
				{ID: "zeta", Loaded: true, LoadedVersion: "0.1.0", Staged: "unload"},
			},
			pending: true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			locks := &Locks{Pins: map[string]string{}, Installs: tc.installs}
			got, pending := InstallStatuses(tc.status, locks)
			if pending != tc.pending {
				t.Fatalf("pending = %v, want %v", pending, tc.pending)
			}
			if !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("installs = %+v, want %+v", got, tc.want)
			}
		})
	}
	// A nil lock document is empty committed state: only managed loaded
	// modules project, and the result is always a non-nil slice.
	got, pending := InstallStatuses(Status{Modules: []ModuleStatus{}}, nil)
	if got == nil || len(got) != 0 || pending {
		t.Fatalf("nil locks projection = %+v (pending %v), want an empty non-nil slice", got, pending)
	}
}

// TestSameVersionReinstallProjectsLoadedArchiveDigest reproduces PROD-1:
// uninstall keeps the boot-loaded guest running, so a same-version reinstall
// with different capabilities must remain staged after a fresh lock read.
func TestSameVersionReinstallProjectsLoadedArchiveDigest(t *testing.T) {
	dir := t.TempDir()
	lockPath := filepath.Join(t.TempDir(), "plugins.lock.json")
	trust := devTrust(t)
	firstRaw := signedArchiveBytes(t, "alpha", "0.1.0", nil, "", "log")
	firstSource := writeSourceArchive(t, "alpha", firstRaw)
	if _, err := InstallFile(firstSource, dir, lockPath, trust, true); err != nil {
		t.Fatal(err)
	}
	r := newTestRuntime(t)
	r.SetLockPath(lockPath)
	locks, err := LoadLocks(lockPath)
	if err != nil {
		t.Fatal(err)
	}
	if err := r.LoadDirWithPolicy(context.Background(), dir, trust, locks); err != nil {
		t.Fatal(err)
	}
	loadedState, ok := locks.Install("alpha")
	if !ok {
		t.Fatal("boot adoption did not retain the alpha install record")
	}
	statusDigest := func() string {
		t.Helper()
		raw, err := json.Marshal(r.Status())
		if err != nil {
			t.Fatal(err)
		}
		var doc struct {
			Modules []struct {
				ID            string   `json:"id"`
				ArchiveSHA256 string   `json:"archive_sha256"`
				Capabilities  []string `json:"capabilities"`
			} `json:"modules"`
		}
		if err := json.Unmarshal(raw, &doc); err != nil {
			t.Fatal(err)
		}
		if len(doc.Modules) != 1 || doc.Modules[0].ID != "alpha" {
			t.Fatalf("loaded modules = %+v", doc.Modules)
		}
		if !reflect.DeepEqual(doc.Modules[0].Capabilities, []string{"log"}) {
			t.Fatalf("loaded capabilities = %v, want [log]", doc.Modules[0].Capabilities)
		}
		return doc.Modules[0].ArchiveSHA256
	}
	if digest := statusDigest(); digest == "" || digest != loadedState.ArchiveSHA256 {
		t.Fatalf("loaded archive digest = %q, committed boot digest = %q", digest, loadedState.ArchiveSHA256)
	}
	if err := Uninstall(dir, lockPath, "alpha"); err != nil {
		t.Fatal(err)
	}
	secondRaw := signedArchiveBytes(t, "alpha", "0.1.0", nil, "", "log", "emit_metric")
	secondSource := writeSourceArchive(t, "alpha", secondRaw)
	if _, err := InstallFile(secondSource, dir, lockPath, trust, true); err != nil {
		t.Fatal(err)
	}
	freshLocks, err := LoadLocks(lockPath)
	if err != nil {
		t.Fatal(err)
	}
	committed, ok := freshLocks.Install("alpha")
	if !ok || committed.ArchiveSHA256 == loadedState.ArchiveSHA256 {
		t.Fatalf("replacement install = %+v, present %v; want a different digest", committed, ok)
	}
	installs, pending := InstallStatuses(r.Status(), freshLocks)
	if !pending || len(installs) != 1 || installs[0].Staged != stagedLoad ||
		installs[0].Version != "0.1.0" || installs[0].LoadedVersion != "0.1.0" {
		t.Fatalf("same-version replacement projection = %+v (pending %v), want a staged load", installs, pending)
	}
	if digest := statusDigest(); digest != loadedState.ArchiveSHA256 {
		t.Fatalf("running digest changed after install: got %q, want boot digest %q", digest, loadedState.ArchiveSHA256)
	}
}

// TestRollbackProjectionRetainsDirectionAndRestartTruth proves the lock's
// retained previous archive is the next action target. Rolling back to the
// boot-loaded bytes settles the active install, but the next action is an
// explicit roll-forward and still needs a restart.
func TestRollbackProjectionRetainsDirectionAndRestartTruth(t *testing.T) {
	_, key, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	lockPath := filepath.Join(t.TempDir(), "plugins.lock.json")
	installFixture(t, dir, lockPath, key, "fixture", "0.1.0")
	trust := trustedTestTrust(t, key)
	r := newTestRuntime(t)
	r.SetLockPath(lockPath)
	locks, err := LoadLocks(lockPath)
	if err != nil {
		t.Fatal(err)
	}
	if err := r.LoadDirWithPolicy(context.Background(), dir, trust, locks); err != nil {
		t.Fatal(err)
	}
	next := fetchedArchive(t, "fixture", "0.2.0", key)
	if _, err := Update(context.Background(), UpdateRequest{ID: "fixture", Source: "github:owner/repo@latest"}, dir, lockPath, trust, fakeSource{fetched: next}); err != nil {
		t.Fatal(err)
	}
	project := func() (staged, direction, target string, restart, pending bool) {
		t.Helper()
		current, err := LoadLocks(lockPath)
		if err != nil {
			t.Fatal(err)
		}
		installs, isPending := InstallStatuses(r.Status(), current)
		raw, err := json.Marshal(installs)
		if err != nil {
			t.Fatal(err)
		}
		var rows []struct {
			Staged                  string `json:"staged"`
			RollbackDirection       string `json:"rollback_direction"`
			RollbackVersion         string `json:"rollback_version"`
			RollbackRestartRequired bool   `json:"rollback_restart_required"`
		}
		if err := json.Unmarshal(raw, &rows); err != nil {
			t.Fatal(err)
		}
		if len(rows) != 1 {
			t.Fatalf("projection rows = %+v", rows)
		}
		return rows[0].Staged, rows[0].RollbackDirection, rows[0].RollbackVersion,
			rows[0].RollbackRestartRequired, isPending
	}
	staged, direction, target, restart, pending := project()
	if staged != stagedLoad || direction != "rollback" || target != "0.1.0" || restart || !pending {
		t.Fatalf("updated projection = staged %q direction %q target %q restart %v pending %v", staged, direction, target, restart, pending)
	}
	if _, err := Rollback(dir, lockPath, "fixture", trust); err != nil {
		t.Fatal(err)
	}
	staged, direction, target, restart, pending = project()
	if staged != "" || direction != "rollforward" || target != "0.2.0" || !restart || pending {
		t.Fatalf("rolled-back projection = staged %q direction %q target %q restart %v pending %v", staged, direction, target, restart, pending)
	}
}
