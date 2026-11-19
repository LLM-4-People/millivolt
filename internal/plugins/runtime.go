package plugins

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"github.com/LLM-4-People/millivolt/internal/adminjson"
	"github.com/LLM-4-People/millivolt/internal/atomicfile"
	"github.com/LLM-4-People/millivolt/internal/logging"
	"github.com/LLM-4-People/millivolt/internal/metrics"
	"github.com/tetratelabs/wazero"
	"github.com/tetratelabs/wazero/api"
	"github.com/tetratelabs/wazero/imports/wasi_snapshot_preview1"
)

// Runtime bounds. These are internal guardrails, not operator tunables: a
// plugin is untrusted code and cannot grow beyond them by editing config.
const (
	maxOutputBytes = 256 << 10 // ABI v1 MaxMessageBytes
	maxMemoryPages = 128       // 8 MiB linear memory for full-capability Go WASI guests
	// pluginCallLimit bounds mv_init, mv_handle and mv_shutdown alike: the
	// bounded http:fetch cap plus one second of guest work, derived from the
	// fetch owner so the two bounds cannot drift. PublishRecord derives it
	// from the caller's context, so a drain deadline shorter than the limit
	// wins and shutdown never waits past the drain budget.
	pluginCallLimit = maxFetchTimeout + time.Second

	// maxLogsPerCall bounds one guest call's log lines (ABI v1 MaxLogs) so a
	// guest cannot flood the process log inside its call window.
	maxLogsPerCall = 64
	// maxLogBytes bounds one log line (ABI v1 MaxLogBytes).
	maxLogBytes = 4 << 10
	// maxMetricDocBytes bounds one mv_emit_metric document: a name under
	// maxMetricNameBytes plus one JSON number and its envelope.
	maxMetricDocBytes = 1 << 10
	// maxMetricNameBytes bounds one observation name (ABI v1 MaxNameBytes).
	maxMetricNameBytes = 128
	// maxPluginMetrics bounds the distinct observation names one instance
	// retains (ABI v1 MaxMetrics); updates to a known name stay allowed.
	maxPluginMetrics = 64
)

type hostStateKey struct{}

// hostState is the per-call channel between the host imports and one guest
// invocation. It is created fresh for every call, so concurrent calls on
// different instances share nothing here; calls on one instance are
// serialized by instance.callMu because api.Function.Call is not
// goroutine-safe (R1-2).
type hostState struct {
	inst         *instance
	manifest     *PluginManifest
	recordID     string
	input        []byte
	output       []byte
	outputDoc    *guestOutput
	httpResponse []byte
	denials      int
	logs         int
}

// deny counts one refused host interaction and returns the denial sentinel.
// Every refusal path reads this owner, so the per-instance denial total and
// the per-call log line cannot disagree.
func (s *hostState) deny() uint32 {
	s.denials++
	return hostDenied
}

func (s *hostState) allow(capability string) uint32 {
	if !s.manifest.allows(capability) {
		return s.deny()
	}
	return 0
}

const hostDenied = ^uint32(0)

// guestControlBytes is the C0 + DEL set the guest text channels neutralize:
// a guest log line or error text must never forge physical log lines or
// drive the terminal an operator tails (F2). The raw-line contract refuses
// them whole; error text escapes them to visible spellings.
const guestControlBytes = "\x00\x01\x02\x03\x04\x05\x06\x07\x08\x09\x0a\x0b\x0c\x0d\x0e\x0f" +
	"\x10\x11\x12\x13\x14\x15\x16\x17\x18\x19\x1a\x1b\x1c\x1d\x1e\x1f\x7f"

// guestErrorText neutralizes one guest-derived error before it reaches the
// process log or a returned boot error. wazero embeds the guest's wasm
// name-section function names verbatim in trap errors, so a crafted name
// carrying newlines could forge physical log lines, including operator-action
// audit shapes that bypass the audit owner's own quoting. Every control
// character becomes a visible escape; trusted host formatting keeps its own
// newlines. This is the one sanitizer for the guest error channel (F2).
func guestErrorText(err error) string {
	if err == nil {
		return ""
	}
	text := err.Error()
	var out strings.Builder
	for i := 0; i < len(text); i++ {
		b := text[i]
		if strings.IndexByte(guestControlBytes, b) < 0 {
			out.WriteByte(b)
			continue
		}
		switch b {
		case '\n':
			out.WriteString(`\n`)
		case '\r':
			out.WriteString(`\r`)
		case '\t':
			out.WriteString(`\t`)
		default:
			fmt.Fprintf(&out, `\x%02x`, b)
		}
	}
	return out.String()
}

type instance struct {
	id       string
	manifest *PluginManifest
	handle   api.Function
	initFn   api.Function
	shutdown api.Function
	module   api.Module
	archive  string

	// callMu serializes every guest call on this instance: mv_init,
	// mv_handle and mv_shutdown. wazero's call engine keeps per-instance
	// mutable state, so two concurrent Calls on one module are a data race
	// even though the host state is per-call. Close takes the same lock,
	// which orders shutdown against in-flight PublishRecord calls.
	callMu sync.Mutex

	failures   atomic.Uint64
	denials    atomic.Uint64
	lastOutput atomic.Value // *outputDocument, immutable after publication

	metricsMu sync.Mutex
	metrics   map[string]float64
}

// Runtime owns all instantiated plugin modules. It is built once at boot;
// plugin changes require a restart.
type Runtime struct {
	mu             sync.Mutex
	rt             wazero.Runtime
	host           api.Module
	instances      []*instance
	seq            atomic.Uint64
	last           atomic.Value // *outputDocument
	trust          *Trust
	locks          *Locks
	lockPath       string
	httpAllowHosts map[string]struct{}
	bootRecovery   bool
	recoveries     []RecoveryEvent
}

// SetLockPath lets boot wire the lock file used for verified recovery.
func (r *Runtime) SetLockPath(path string) {
	if r != nil {
		r.lockPath = path
	}
}

// SetHTTPAllowHosts wires the operator allowlist for the generic http:fetch
// capability. It must be called before modules are loaded.
func (r *Runtime) SetHTTPAllowHosts(hosts []string) {
	if r != nil {
		r.httpAllowHosts = normalizeHTTPHosts(hosts)
	}
}

// SetBootRecovery wires plugin_boot_recovery before modules are loaded.
// True (the default) lets boot heal an invalid active archive from a fully
// verified previous archive, logged prominently and surfaced in status.
// False fails boot closed so the operator can inspect the tampered file.
func (r *Runtime) SetBootRecovery(enabled bool) {
	if r != nil {
		r.bootRecovery = enabled
	}
}

// NewRuntime builds the embedded WASM runtime with a hard memory ceiling and
// context-bound termination. Guests get no filesystem, network, environment
// or arguments: the module config sets none, and WASI preview1 socket calls
// fail against the closed default filesystem context. The ABI host functions
// remain the only I/O.
func NewRuntime(ctx context.Context) (*Runtime, error) {
	config := wazero.NewRuntimeConfigCompiler().
		WithMemoryLimitPages(maxMemoryPages).
		WithCloseOnContextDone(true)
	r := wazero.NewRuntimeWithConfig(ctx, config)
	// Go WASI guests import the preview1 clock/random interfaces.
	if _, err := wasi_snapshot_preview1.Instantiate(ctx, r); err != nil {
		_ = r.Close(ctx)
		return nil, err
	}
	out := &Runtime{rt: r, httpAllowHosts: map[string]struct{}{}, bootRecovery: true}
	host, err := registerHostFunctions(ctx, r, out)
	if err != nil {
		_ = r.Close(ctx)
		return nil, err
	}
	out.host = host
	return out, nil
}

// LoadDir is the development wrapper: no trust store and no digest pins.
func (r *Runtime) LoadDir(ctx context.Context, dir string) error {
	return r.LoadDirWithPolicy(ctx, dir, nil, nil)
}

// LoadDirWithPolicy verifies signatures and pins before instantiating any
// module. A bad manifest, signature, pin, digest, export or version floor
// fails the whole boot rather than loading a partial plugin set. Legacy
// .wasm pairs and single-file .mvplugin archives share the same policy. A
// verified previous archive is the only permitted recovery from an invalid
// active archive, and only while plugin_boot_recovery allows it.
func (r *Runtime) LoadDirWithPolicy(ctx context.Context, dir string, trust *Trust, locks *Locks) error {
	if r == nil {
		return fmt.Errorf("nil plugin runtime")
	}
	r.trust = trust
	r.locks = locks
	if dir == "" {
		return nil
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return fmt.Errorf("plugin dir %q: %w", dir, err)
	}
	count := 0
	seen := make(map[string]string, MaxPluginFiles)
	for _, entry := range entries {
		name := entry.Name()
		isModule := strings.HasSuffix(name, ".wasm")
		isArchive := strings.HasSuffix(name, ".mvplugin")
		if !isModule && !isArchive {
			continue
		}
		count++
		if count > MaxPluginFiles {
			return fmt.Errorf("plugin dir: more than %d modules", MaxPluginFiles)
		}
		info, err := entry.Info()
		if err != nil {
			return fmt.Errorf("plugin module %q: %w", name, err)
		}
		limit := maxModuleBytes
		if isArchive {
			limit = MaxPackageArchiveBytes
		}
		if !IsRegularFileInfo(info) || info.Size() > int64(limit) {
			return fmt.Errorf("plugin module %q: not a regular file under the %d byte cap", name, limit)
		}
		raw, err := ReadBoundedFile(filepath.Join(dir, name), limit)
		if err != nil {
			return err
		}
		var manifest *PluginManifest
		var code []byte
		var digest, archive string
		if isArchive {
			pkg, err := ReadPackage(raw)
			if err == nil && name != pkg.Manifest.ID+".mvplugin" {
				err = fmt.Errorf("manifest id is %q", pkg.Manifest.ID)
			}
			if err == nil {
				err = trust.Verify(pkg.Manifest)
			}
			if err == nil {
				err = locks.Check(name, pkg.ArchiveSHA256)
			}
			if err != nil {
				recovered, recoveryErr := r.recoverArchive(ctx, dir, name, trust, locks)
				if recoveryErr != nil {
					return fmt.Errorf("plugin archive %q: %w; recovery failed: %v", name, err, recoveryErr)
				}
				pkg = recovered
			}
			manifest, code, digest, archive = pkg.Manifest, pkg.Module, pkg.ArchiveSHA256, name
		} else {
			manifest, err = LoadPluginManifest(filepath.Join(dir, strings.TrimSuffix(name, ".wasm")+".json"))
			if err != nil {
				return err
			}
			code = raw
			sum := sha256.Sum256(code)
			digest = hex.EncodeToString(sum[:])
			if manifest.Module != name {
				return fmt.Errorf("plugin module %q: manifest names %q", name, manifest.Module)
			}
			if digest != manifest.ModuleSHA256 {
				return fmt.Errorf("plugin module %q: digest mismatch", name)
			}
		}
		if err := trust.Verify(manifest); err != nil {
			return fmt.Errorf("plugin module %q: %w", name, err)
		}
		if err := locks.Check(name, digest); err != nil {
			return fmt.Errorf("plugin module %q: %w", name, err)
		}
		// One explicit duplicate-id refusal at validation: a .wasm pair and
		// a .mvplugin archive naming the same id must fail with the real
		// cause, not wazero's module-name collision message (R1-35).
		if other, exists := seen[manifest.ID]; exists {
			return fmt.Errorf("plugin module %q: duplicate plugin id %q already loaded from %q", name, manifest.ID, other)
		}
		seen[manifest.ID] = name
		if err := r.load(ctx, manifest, code, archive); err != nil {
			return fmt.Errorf("plugin module %q: %w", name, err)
		}
	}
	return nil
}

// recoverArchive heals one invalid active archive from its recorded previous
// archive. The previous package must pass the full verification chain -
// package shape, install-state identity, signature and version floor -
// before anything is written. The active file is replaced through the one
// atomic rename-over owner, then the lock document commits; a failed lock
// commit restores the active file, and the previous archive is removed only
// after the commit, so a crash at any point leaves a recoverable state.
func (r *Runtime) recoverArchive(ctx context.Context, dir, name string, trust *Trust, locks *Locks) (*Package, error) {
	// Recovery mutates the active archive and the lock document, so it takes
	// the same process-wide mutation fence as every operator mutation.
	mutationMu.Lock()
	defer mutationMu.Unlock()
	if !r.bootRecovery {
		return nil, fmt.Errorf("plugin_boot_recovery is disabled; inspect the active archive")
	}
	if r == nil || locks == nil || r.lockPath == "" {
		return nil, fmt.Errorf("recovery requires a configured lock file")
	}
	id := strings.TrimSuffix(name, ".mvplugin")
	if !pluginIDPattern.MatchString(id) {
		return nil, fmt.Errorf("invalid archive name %q", name)
	}
	state, ok := locks.Install(id)
	if !ok || state.Previous == nil {
		return nil, fmt.Errorf("no previous archive for %q", id)
	}
	prevRaw, err := ReadBoundedFile(filepath.Join(dir, state.Previous.Archive), MaxPackageArchiveBytes)
	if err != nil {
		return nil, err
	}
	pkg, err := ReadPackage(prevRaw)
	if err != nil {
		return nil, err
	}
	if pkg.Manifest.ID != id || pkg.Manifest.Version != state.Previous.Version ||
		pkg.ArchiveSHA256 != state.Previous.ArchiveSHA256 {
		return nil, fmt.Errorf("previous archive does not match install state")
	}
	if err := trust.Verify(pkg.Manifest); err != nil {
		return nil, err
	}
	if err := CheckMinMillivolt(pkg.Manifest.MinMillivolt); err != nil {
		return nil, err
	}
	currentRaw, currentErr := ReadBoundedFile(filepath.Join(dir, name), MaxPackageArchiveBytes)
	next := locks.Clone()
	if err := next.SetPin(name, pkg.ArchiveSHA256); err != nil {
		return nil, err
	}
	if err := next.SetInstall(id, InstallState{
		Version:         pkg.Manifest.Version,
		Archive:         name,
		Source:          state.Previous.Source,
		ResolvedVersion: pkg.Manifest.Version,
		ArchiveSHA256:   pkg.ArchiveSHA256,
		InstalledAt:     time.Now().UTC().Format(time.RFC3339),
	}); err != nil {
		return nil, err
	}
	activePath := filepath.Join(dir, name)
	if err := atomicfile.WriteFile(activePath, prevRaw, 0o600); err != nil {
		return nil, err
	}
	if err := next.Save(r.lockPath); err != nil {
		if currentErr == nil {
			if restoreErr := atomicfile.WriteFile(activePath, currentRaw, 0o600); restoreErr != nil {
				logging.Printf("", "plugins: recovery restore of %s failed: %v", name, restoreErr)
			}
		}
		return nil, err
	}
	// Post-commit cleanup: a failed removal is a warning, never an error for
	// a mutation that already committed (R1-35).
	if err := os.Remove(filepath.Join(dir, state.Previous.Archive)); err != nil {
		logging.Printf("", "plugins: recovered %s but removing the previous archive failed: %v", name, err)
	}
	*locks = *next
	r.locks = locks
	logging.Printf("", "plugins: recovered %s from verified previous archive %s (version %s); the active archive was invalid",
		name, state.Previous.Archive, pkg.Manifest.Version)
	r.mu.Lock()
	r.recoveries = append(r.recoveries, RecoveryEvent{ID: id, Archive: name, Version: pkg.Manifest.Version})
	r.mu.Unlock()
	return pkg, nil
}

// Pin records the current digest of every valid module or archive and keeps
// any existing install metadata. It verifies signatures before writing.
func (r *Runtime) Pin(dir, lockPath string) ([]string, error) {
	mutationMu.Lock()
	defer mutationMu.Unlock()
	if r == nil || dir == "" {
		return nil, fmt.Errorf("plugin dir is required")
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	// Install and update commit state to the lock file without hot-swapping
	// the boot-loaded runtime. Read the committed document here so an explicit
	// pin cannot overwrite newer install metadata with the boot snapshot. A
	// missing document is empty committed state: the global pin action works
	// before the first install creates the file.
	pins, err := loadLocksForInstall(lockPath)
	if err != nil {
		return nil, err
	}
	count := 0
	var pinned []string
	for _, entry := range entries {
		name := entry.Name()
		isModule := strings.HasSuffix(name, ".wasm")
		isArchive := strings.HasSuffix(name, ".mvplugin")
		if !isModule && !isArchive {
			continue
		}
		count++
		if count > MaxPluginFiles {
			return nil, fmt.Errorf("plugin dir: more than %d modules", MaxPluginFiles)
		}
		info, err := entry.Info()
		if err != nil {
			return nil, err
		}
		limit := maxModuleBytes
		if isArchive {
			limit = MaxPackageArchiveBytes
		}
		if !IsRegularFileInfo(info) || info.Size() > int64(limit) {
			return nil, fmt.Errorf("plugin module %q: not a regular file under the %d byte cap", name, limit)
		}
		raw, err := ReadBoundedFile(filepath.Join(dir, name), limit)
		if err != nil {
			return nil, err
		}
		if isArchive {
			pkg, err := ReadPackage(raw)
			if err != nil {
				return nil, err
			}
			if name != pkg.Manifest.ID+".mvplugin" {
				return nil, fmt.Errorf("plugin archive %q: manifest id is %q", name, pkg.Manifest.ID)
			}
			if err := r.trust.Verify(pkg.Manifest); err != nil {
				return nil, fmt.Errorf("plugin archive %q: %w", name, err)
			}
			if err := pins.SetPin(name, pkg.ArchiveSHA256); err != nil {
				return nil, err
			}
			pinned = append(pinned, name)
			continue
		}
		manifest, err := LoadPluginManifest(filepath.Join(dir, strings.TrimSuffix(name, ".wasm")+".json"))
		if err != nil {
			return nil, err
		}
		sum := sha256.Sum256(raw)
		digest := hex.EncodeToString(sum[:])
		if digest != manifest.ModuleSHA256 {
			return nil, fmt.Errorf("plugin module %q: digest mismatch", name)
		}
		if err := r.trust.Verify(manifest); err != nil {
			return nil, fmt.Errorf("plugin module %q: %w", name, err)
		}
		if err := pins.SetPin(name, digest); err != nil {
			return nil, err
		}
		pinned = append(pinned, name)
	}
	if err := pins.Save(lockPath); err != nil {
		return nil, err
	}
	r.locks = pins
	return pinned, nil
}

// load compiles and instantiates exactly the verified in-memory bytes. The
// version floor is enforced here, the one choke point every boot load passes
// (R1-20). The guest's start function runs exactly once before mv_init.
func (r *Runtime) load(ctx context.Context, manifest *PluginManifest, code []byte, archive string) error {
	if err := CheckMinMillivolt(manifest.MinMillivolt); err != nil {
		return err
	}
	compiled, err := r.rt.CompileModule(ctx, code)
	if err != nil {
		return fmt.Errorf("compile: %w", err)
	}
	mod, err := r.rt.InstantiateModule(ctx, compiled, wazero.NewModuleConfig().
		WithName(manifest.ID).
		WithStartFunctions())
	if err != nil {
		return fmt.Errorf("instantiate: %w", err)
	}
	exports := map[string]api.Function{}
	for _, name := range []string{"mv_init", "mv_handle", "mv_shutdown"} {
		fn := mod.ExportedFunction(name)
		if fn == nil {
			_ = mod.Close(ctx)
			return fmt.Errorf("missing export %q", name)
		}
		exports[name] = fn
	}
	inst := &instance{
		id:       manifest.ID,
		manifest: manifest,
		module:   mod,
		archive:  archive,
		initFn:   exports["mv_init"],
		handle:   exports["mv_handle"],
		shutdown: exports["mv_shutdown"],
		metrics:  map[string]float64{},
	}
	state := &hostState{inst: inst, manifest: manifest}
	callCtx, cancel := context.WithTimeout(ctx, pluginCallLimit)
	defer cancel()
	// Go WASI guests export _start for runtime initialization; older reactor
	// builds export _initialize. Call exactly one before mv_init.
	initialize := mod.ExportedFunction("_start")
	initName := "_start"
	if initialize == nil {
		initialize = mod.ExportedFunction("_initialize")
		initName = "_initialize"
	}
	inst.callMu.Lock()
	defer inst.callMu.Unlock()
	if initialize != nil {
		if _, err := initialize.Call(callCtx); err != nil {
			_ = mod.Close(ctx)
			return fmt.Errorf("%s: %s", initName, guestErrorText(err))
		}
	}
	if _, err := inst.initFn.Call(withHostState(callCtx, state)); err != nil {
		_ = mod.Close(ctx)
		return fmt.Errorf("mv_init: %s", guestErrorText(err))
	}
	r.recordDenials(inst, state, "")
	r.mu.Lock()
	r.instances = append(r.instances, inst)
	r.mu.Unlock()
	return nil
}

// Enabled reports whether any plugin instance was loaded.
func (r *Runtime) Enabled() bool {
	if r == nil {
		return false
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.instances) > 0
}

// PublishRecord fans out a finalized record to all loaded analyzers. Plugin
// failures are logged and counted; they never reach the inference response.
// The caller's context bounds every guest call, so a drain deadline shorter
// than pluginCallLimit terminates guests inside the drain budget. Calls on
// one instance are serialized; different instances run sequentially here and
// share no mutable state.
func (r *Runtime) PublishRecord(parent context.Context, rec *metrics.Record) {
	if r == nil || rec == nil {
		return
	}
	r.mu.Lock()
	instances := append([]*instance(nil), r.instances...)
	r.mu.Unlock()
	if len(instances) == 0 {
		return
	}
	event := pluginEvent{
		Type: "request.recorded",
		Seq:  r.seq.Add(1),
		Record: &pluginRecord{
			ID:                 rec.ID,
			Start:              rec.Start.Format(time.RFC3339Nano),
			Status:             rec.StatusCode,
			Provider:           rec.Provider,
			Model:              rec.Model,
			Client:             rec.Client,
			DurationMs:         rec.End.Sub(rec.Start).Milliseconds(),
			InputTokens:        rec.Usage.InputTokens,
			OutputTokens:       rec.Usage.OutputTokens,
			ErrorType:          rec.ErrorType,
			Cost:               rec.Cost,
			RateLimitRemaining: rec.RateLimitRemaining,
		},
	}
	input, err := json.Marshal(event)
	if err != nil {
		logging.Printf(rec.ID, "plugins: marshal event: %v", err)
		return
	}
	for _, inst := range instances {
		state := &hostState{inst: inst, manifest: inst.manifest, recordID: rec.ID, input: input}
		ctx, cancel := context.WithTimeout(parent, pluginCallLimit)
		inst.callMu.Lock()
		_, callErr := inst.handle.Call(withHostState(ctx, state))
		inst.callMu.Unlock()
		cancel()
		if callErr != nil {
			inst.failures.Add(1)
			logging.Printf(rec.ID, "plugins: %s handle failed: %s", inst.id, guestErrorText(callErr))
		}
		if state.outputDoc != nil {
			doc := &outputDocument{raw: append([]byte(nil), state.output...), doc: state.outputDoc}
			inst.lastOutput.Store(doc)
			r.last.Store(doc)
		}
		r.recordDenials(inst, state, rec.ID)
	}
}

// recordDenials aggregates one call's refusals into the instance total and
// logs them once per call with the count, so multi-plugin denials never
// overwrite each other (R1-35).
func (r *Runtime) recordDenials(inst *instance, state *hostState, recordID string) {
	if state.denials == 0 {
		return
	}
	inst.denials.Add(uint64(state.denials))
	logging.Printf(recordID, "plugins: %s denied %d host calls", inst.id, state.denials)
}

// LastOutput is the most recent validated response document written by a
// guest. It is diagnostic state for tests and status reporting, never input
// to inference.
func (r *Runtime) LastOutput() []byte {
	if r == nil {
		return nil
	}
	value := r.last.Load()
	if value == nil {
		return nil
	}
	return append([]byte(nil), value.(*outputDocument).raw...)
}

// Failures counts guest call failures since boot across every instance.
func (r *Runtime) Failures() uint64 {
	if r == nil {
		return 0
	}
	r.mu.Lock()
	instances := append([]*instance(nil), r.instances...)
	r.mu.Unlock()
	var total uint64
	for _, inst := range instances {
		total += inst.failures.Load()
	}
	return total
}

// Denials counts refused host calls since boot across every instance.
func (r *Runtime) Denials() uint64 {
	if r == nil {
		return 0
	}
	r.mu.Lock()
	instances := append([]*instance(nil), r.instances...)
	r.mu.Unlock()
	var total uint64
	for _, inst := range instances {
		total += inst.denials.Load()
	}
	return total
}

// Close shuts down every guest and the runtime itself. Each shutdown call
// takes the instance's call lock, so an in-flight PublishRecord call
// completes (or hits its own deadline) before mv_shutdown runs.
func (r *Runtime) Close(ctx context.Context) error {
	if r == nil {
		return nil
	}
	r.mu.Lock()
	instances := append([]*instance(nil), r.instances...)
	r.mu.Unlock()
	var firstErr error
	for _, inst := range instances {
		state := &hostState{inst: inst, manifest: inst.manifest}
		callCtx, cancel := context.WithTimeout(ctx, pluginCallLimit)
		inst.callMu.Lock()
		_, err := inst.shutdown.Call(withHostState(callCtx, state))
		inst.callMu.Unlock()
		cancel()
		if err != nil {
			logging.Printf("", "plugins: %s shutdown failed: %s", inst.id, guestErrorText(err))
			if firstErr == nil {
				firstErr = err
			}
		}
		r.recordDenials(inst, state, "")
	}
	if err := r.rt.Close(ctx); err != nil && firstErr == nil {
		firstErr = err
	}
	return firstErr
}

func withHostState(ctx context.Context, state *hostState) context.Context {
	return context.WithValue(ctx, hostStateKey{}, state)
}

func currentState(ctx context.Context) *hostState {
	state, _ := ctx.Value(hostStateKey{}).(*hostState)
	return state
}

// writeTotal is the one total-size write contract shared by mv_read_input
// and mv_http_fetch_response: the return value is the total available byte
// count, and the host writes only when the guest's buffer fits the whole
// document. A larger return than the supplied capacity tells the guest the
// required size instead of silently truncating JSON into its memory (R1-32).
// hostDenied is the only sentinel above any realistic document size.
func writeTotal(mod api.Module, state *hostState, ptr, capacity uint32, data []byte) uint32 {
	total := uint32(len(data))
	if total > 0 && capacity >= total {
		if !mod.Memory().Write(ptr, data) {
			return state.deny()
		}
	}
	return total
}

// registerHostFunctions exports the ABI v1 host imports. Every data channel
// is gated by the manifest capability that names it; a refusal is counted,
// never a silent no-op success (R1-9). The dead PR imports mv_read_record,
// mv_read_config_view, mv_declare_tool and mv_declare_ui_panel are gone:
// declarations flow only through mv_write_output, and no config view exists.
func registerHostFunctions(ctx context.Context, rt wazero.Runtime, owner *Runtime) (api.Module, error) {
	builder := rt.NewHostModuleBuilder("env")
	readInput := func(ctx context.Context, mod api.Module, ptr, capacity uint32) uint32 {
		state := currentState(ctx)
		if state == nil {
			return hostDenied
		}
		if mod.Memory() == nil {
			return state.deny()
		}
		if code := state.allow(capReadRecords); code != 0 {
			return code
		}
		return writeTotal(mod, state, ptr, capacity, state.input)
	}
	writeOutput := func(ctx context.Context, mod api.Module, ptr, length uint32) uint32 {
		state := currentState(ctx)
		if state == nil {
			return hostDenied
		}
		if mod.Memory() == nil || length == 0 || length > maxOutputBytes {
			return state.deny()
		}
		if !state.manifest.allows(capDeclareTool) && !state.manifest.allows(capDeclareUIPanel) {
			return state.deny()
		}
		raw, ok := mod.Memory().Read(ptr, length)
		if !ok {
			return state.deny()
		}
		doc, err := validateGuestOutput(raw, state.manifest)
		if err != nil {
			logging.Printf(state.recordID, "plugins: %s output rejected: %v", state.manifest.ID, err)
			return state.deny()
		}
		state.output = append([]byte(nil), raw...)
		state.outputDoc = doc
		return 0
	}
	logLine := func(ctx context.Context, mod api.Module, ptr, length uint32) uint32 {
		state := currentState(ctx)
		if state == nil {
			return hostDenied
		}
		if mod.Memory() == nil || length == 0 || length > maxLogBytes {
			return state.deny()
		}
		if code := state.allow(capLog); code != 0 {
			return code
		}
		if state.logs >= maxLogsPerCall {
			return state.deny()
		}
		raw, ok := mod.Memory().Read(ptr, length)
		if !ok || !utf8.Valid(raw) || bytes.ContainsAny(raw, guestControlBytes) {
			return state.deny()
		}
		state.logs++
		logging.Printf(state.recordID, "plugin %s: %s", state.manifest.ID, raw)
		return 0
	}
	emitMetric := func(ctx context.Context, mod api.Module, ptr, length uint32) uint32 {
		state := currentState(ctx)
		if state == nil {
			return hostDenied
		}
		if mod.Memory() == nil || length == 0 || length > maxMetricDocBytes {
			return state.deny()
		}
		if code := state.allow(capEmitMetric); code != 0 {
			return code
		}
		raw, ok := mod.Memory().Read(ptr, length)
		if !ok {
			return state.deny()
		}
		var observation MetricObservation
		if err := adminjson.Unmarshal(raw, &observation); err != nil {
			return state.deny()
		}
		if observation.Name == "" || len(observation.Name) > maxMetricNameBytes ||
			math.IsNaN(observation.Value) || math.IsInf(observation.Value, 0) {
			return state.deny()
		}
		inst := state.inst
		inst.metricsMu.Lock()
		defer inst.metricsMu.Unlock()
		if _, exists := inst.metrics[observation.Name]; !exists && len(inst.metrics) >= maxPluginMetrics {
			return state.deny()
		}
		inst.metrics[observation.Name] = observation.Value
		return 0
	}
	fetchRequest := func(ctx context.Context, mod api.Module, ptr, length uint32) uint32 {
		state := currentState(ctx)
		if state == nil {
			return hostDenied
		}
		if mod.Memory() == nil || length == 0 || length > maxFetchRequestBytes {
			return state.deny()
		}
		if code := state.allow(capHTTPFetch); code != 0 {
			return code
		}
		raw, ok := mod.Memory().Read(ptr, length)
		if !ok {
			return state.deny()
		}
		result := fetchHTTP(ctx, raw, owner.httpAllowHosts)
		encoded, err := json.Marshal(result)
		if err != nil {
			return state.deny()
		}
		state.httpResponse = encoded
		return 0
	}
	fetchResponse := func(ctx context.Context, mod api.Module, ptr, capacity uint32) uint32 {
		state := currentState(ctx)
		if state == nil {
			return hostDenied
		}
		if mod.Memory() == nil || len(state.httpResponse) == 0 {
			return state.deny()
		}
		return writeTotal(mod, state, ptr, capacity, state.httpResponse)
	}
	builder.NewFunctionBuilder().WithFunc(readInput).Export("mv_read_input")
	builder.NewFunctionBuilder().WithFunc(writeOutput).Export("mv_write_output")
	builder.NewFunctionBuilder().WithFunc(logLine).Export("mv_log")
	builder.NewFunctionBuilder().WithFunc(emitMetric).Export("mv_emit_metric")
	builder.NewFunctionBuilder().WithFunc(fetchRequest).Export("mv_http_fetch_request")
	builder.NewFunctionBuilder().WithFunc(fetchResponse).Export("mv_http_fetch_response")
	return builder.Instantiate(ctx)
}

// pluginEvent mirrors the SDK's request.recorded envelope.
type pluginEvent struct {
	Type   string        `json:"type"`
	Seq    uint64        `json:"seq"`
	Record *pluginRecord `json:"record,omitempty"`
}

// pluginRecord is the redacted request summary: the observability fields of
// metrics.Record only, never headers, bodies, keys or conversation content.
type pluginRecord struct {
	ID                 string  `json:"id"`
	Start              string  `json:"start"`
	Status             int     `json:"status"`
	Provider           string  `json:"provider"`
	Model              string  `json:"model"`
	Client             string  `json:"client"`
	DurationMs         int64   `json:"duration_ms"`
	InputTokens        int64   `json:"input_tokens"`
	OutputTokens       int64   `json:"output_tokens"`
	ErrorType          string  `json:"error_type,omitempty"`
	Cost               float64 `json:"cost,omitempty"`
	RateLimitRemaining int     `json:"rate_limit_remaining,omitempty"`
}
