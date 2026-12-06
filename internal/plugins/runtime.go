package plugins

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/LLM-4-People/millivolt/internal/adminjson"
	"github.com/LLM-4-People/millivolt/internal/atomicfile"
	"github.com/LLM-4-People/millivolt/internal/errtext"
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
	// maxTableEntries caps a guest's declared table minimum and maximum before
	// instantiation. wazero v1.12.0's decoder refuses Min above 1<<27 (1 GiB of
	// 8-byte references per table on a 64-bit host) but does not decoder-cap Max;
	// this preflight rejects declared Min or Max above 1<<20 before host
	// allocation. Residuals are absent Max tables, whose nil-Max growth
	// approaches MaxUint32, and a per-table cap with no aggregate multi-table
	// ceiling (M5).
	maxTableEntries = 1 << 20
	// pluginCallLimit bounds mv_init, mv_handle and mv_shutdown alike: the
	// bounded http:fetch cap plus one second of guest work, derived from the
	// fetch owner so the two bounds cannot drift. PublishRecord derives it
	// from the caller's context, so a drain deadline shorter than the limit
	// wins and shutdown never waits past the drain budget.
	pluginCallLimit = maxFetchTimeout + time.Second

	// pluginLoadLimit bounds one guest's compile and instantiate stages at
	// boot and in Verify's pre-flight: a hostile module's compile, or a
	// looping start section (which wazero runs inside InstantiateModule), must
	// not hang boot on context.Background(). It is an internal guardrail in
	// the same class as pluginCallLimit, not a config key, and is generous
	// over a full-capability Go WASI guest's legitimate compile so a slow CI
	// still loads real plugins (M4).
	pluginLoadLimit = 30 * time.Second

	// maxLogsPerCall bounds one guest call's log lines (ABI v1
	// max_logs_per_call) so a guest cannot flood the process log inside its
	// call window.
	maxLogsPerCall = 64
	// maxLogBytes bounds one log line (ABI v1 MaxLogBytes).
	maxLogBytes = 4 << 10
	// maxMetricDocBytes bounds one mv_emit_metric document: a name under
	// maxMetricNameBytes plus one JSON number and its envelope.
	maxMetricDocBytes = 1 << 10
	// maxMetricNameBytes bounds one observation name (ABI v1
	// max_metric_name_bytes).
	maxMetricNameBytes = 128
	// maxPluginMetrics bounds the distinct observation names one instance
	// retains (ABI v1 max_metric_names); updates to a known name stay
	// allowed.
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

// guestControlBytes is the C0 + DEL set the guest text channels neutralize,
// owned by the shared errtext leaf below config and plugins: a guest log
// line or error text must never forge physical log lines or drive the
// terminal an operator tails (F2). The raw-line contract refuses them whole;
// error text escapes them to visible spellings.
const guestControlBytes = errtext.ControlBytes

// guestFormatControls reports the Unicode format controls (category Cf:
// bidi overrides, zero-width characters) that the byte-oriented
// guestControlBytes set cannot see. A guest text channel refuses them
// whole for the same reason it refuses C0 and DEL (F2, R7-C5).
func guestFormatControls(raw []byte) bool {
	return strings.ContainsFunc(string(raw), func(r rune) bool { return unicode.Is(unicode.Cf, r) })
}

// guestErrorText neutralizes one guest-derived error before it reaches the
// process log or a returned boot error, through the one shared escape leaf
// (errtext.Escape). wazero embeds the guest's wasm name-section function
// names verbatim in trap errors and import module names in compile/instantiate
// refusals, so a crafted name carrying newlines could forge physical log
// lines, including operator-action audit shapes that bypass the audit owner's
// own quoting. Every control character becomes a visible escape; trusted host
// formatting keeps its own newlines. This is the one sanitizer for the guest
// error channel (F2).
func guestErrorText(err error) string { return errtext.Escape(err) }

type instance struct {
	id       string
	manifest *PluginManifest
	handle   api.Function
	initFn   api.Function
	shutdown api.Function
	module   api.Module
	archive  string
	// archiveSHA256 is the digest of the exact archive bytes loaded at boot.
	// Like managed, it is immutable boot truth: later installs never change the
	// running instance, so status can compare committed bytes without re-reading
	// or re-hashing the live module.
	archiveSHA256 string
	// managed is captured once at boot (LoadDirWithPolicy): the instance
	// loaded from an archive with a committed install record. It never
	// changes afterwards, so a post-boot uninstall stays distinguishable
	// from a legacy .wasm pair that never had a record (H4).
	managed bool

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
	mu        sync.Mutex
	rt        wazero.Runtime
	host      api.Module
	instances []*instance
	seq       atomic.Uint64
	last      atomic.Value // *outputDocument
	// slowRev is the slow-content revision counter behind the status
	// document's revision (F16). It bumps ONLY when descriptor-bearing state
	// changes: module load, boot-recovery append, guest output publication and
	// the Close clear. Failures, denials and metrics are fast facts the
	// document carries per tick without a bump; the client's bounded fast walk
	// owns those. The counter is seeded with a boot-unique random value (the
	// feedID pattern) so two processes with identical config and load counts
	// cannot answer the same revision for different descriptor content.
	// Publication stores the output document BEFORE bumping, and the document
	// builder reads the counter BEFORE the status snapshot: Go's sequentially
	// consistent atomics then guarantee a snapshot taken after a counter read
	// sees every publication the counter includes, so a fresh revision never
	// rides stale descriptors. The reverse interleaving answers one stale
	// revision tick and self-heals on the next.
	slowRev        atomic.Uint64
	trust          *Trust
	lockPath       string
	httpAllowHosts map[string]struct{}
	bootRecovery   bool
	recoveries     []RecoveryEvent
	// closed fences new publishes once Close begins. Close sets it under mu
	// before taking any instance call lock and clears instances there, so a
	// publisher that acquires a call lock after an instance's mv_shutdown
	// always observes it (M2). atomic.Bool, not an RWMutex across guest calls:
	// a read lock held for a whole guest call would block every mu reader and
	// invert the call-lock order.
	closed atomic.Bool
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
// True lets boot heal an invalid active archive from a fully verified
// previous archive, logged prominently and surfaced in status. False fails
// boot closed so the operator can inspect the tampered file. NewRuntime
// defaults to closed: the operator default lives only in config.Default and
// reaches the runtime through this setter (A7).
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
	out := &Runtime{rt: r, httpAllowHosts: map[string]struct{}{}}
	// The boot-unique revision seed: crypto/rand never fails on the supported
	// platforms (Go 1.24+), the same read the ring's feedID owner makes.
	// crypto/rand.Read documents that it never returns an error and always
	// fills b, so discarding both results here is deliberate, not an
	// unchecked read.
	var seed [8]byte
	_, _ = rand.Read(seed[:])
	out.slowRev.Store(binary.LittleEndian.Uint64(seed[:]))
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
// active archive, and only while plugin_boot_recovery allows it. Before the
// scan, boot finishes interrupted update/rollback transactions against the
// committed lock and reconciles crashed-uninstall staging, and a verified active
// archive without an install record is adopted into the lock after the full
// static policy, so update/rollback/uninstall find a record (H2).
func (r *Runtime) LoadDirWithPolicy(ctx context.Context, dir string, trust *Trust, locks *Locks) error {
	if r == nil {
		return fmt.Errorf("nil plugin runtime")
	}
	r.trust = trust
	if dir == "" {
		return nil
	}
	if err := ClaimDir(dir); err != nil {
		return err
	}
	// Finish any interrupted update/rollback before scanning archives. The
	// committed lock alone selects the complete role pair to restore.
	if err := r.reconcileArchiveCommits(dir); err != nil {
		return err
	}
	// Reconcile uninstall staging before the scan so a crash-restored archive
	// loads on this boot; no configured lock path skips the sweep (H2).
	if err := sweepUninstallStaging(dir, r.lockPath); err != nil {
		return err
	}
	validation, err := validateStaticPluginSet(ctx, r.rt, dir, StaticPolicy{
		Trust:        trust,
		Locks:        locks,
		BootRecovery: r.bootRecovery,
		LockPath:     r.lockPath,
	})
	if err != nil {
		return err
	}
	defer func() { _ = validation.Close(ctx) }()
	if err := validation.BootError(); err != nil {
		return err
	}
	for _, plugin := range validation.plugins {
		entry := plugin.effective
		manifest, digest, archive := entry.manifest, entry.digest, ""
		if strings.HasSuffix(entry.name, PackageArchiveSuffix) {
			archive = entry.name
			if plugin.recovery != nil {
				recovered, recoveryErr := r.recoverArchive(ctx, dir, entry.name, locks, plugin.recovery)
				if recoveryErr != nil {
					return fmt.Errorf("plugin archive %q: %w; recovery failed: %v", entry.name, plugin.verifyErr, recoveryErr)
				}
				manifest, digest = recovered.Manifest, recovered.ArchiveSHA256
			}
		}
		// A verified active archive without an install record is adopted into
		// the lock before load, after the full static boot policy including
		// the duplicate-id refusal (H2). A .wasm pair (archive == "") carries
		// no install record by design and skips adoption.
		managed := false
		if archive != "" {
			if err := r.adoptVerifiedArchive(entry.name, manifest, digest, locks); err != nil {
				return fmt.Errorf("plugin module %q: %w", entry.name, err)
			}
			// The boot-captured managed fact: after adoption a verified
			// archive always has a record, but it is read from the lock, not
			// assumed, and a .wasm pair never reaches this branch (H4).
			_, managed = locks.Install(archiveID(archive))
		}
		if err := r.load(ctx, manifest, archive, digest, managed, plugin.compiled); err != nil {
			return fmt.Errorf("plugin module %q: %w", entry.name, err)
		}
	}
	return nil
}

// recoverArchive heals one invalid active archive from the previous package
// already verified by the shared static plugin-set owner. This function owns
// only the mutation: the active file is replaced through the one atomic
// no-follow rename-over owner - a symlink planted at the active entry is
// replaced, never written through, so recovery cannot destroy a file outside
// plugin_dir (R3-C1) - then the lock document commits; a failed lock commit
// restores the active file (or removes the created one when the active was
// unreadable) through the shared restore owner and surfaces every restore
// failure, and the previous archive is removed only after the commit, so a
// crash at any point leaves a recoverable state.
func (r *Runtime) recoverArchive(ctx context.Context, dir, name string, locks *Locks, verified *staticRecovery) (*Package, error) {
	// Recovery mutates the active archive and the lock document, so it takes
	// the same process-wide mutation fence as every operator mutation.
	mutationMu.Lock()
	defer mutationMu.Unlock()
	if !r.bootRecovery {
		return nil, fmt.Errorf("plugin_boot_recovery is disabled; inspect the active archive")
	}
	// The sole caller (LoadDirWithPolicy) refuses a nil runtime at its entry,
	// and bootRecovery above already dereferences r.
	if locks == nil || r.lockPath == "" {
		return nil, fmt.Errorf("recovery requires a configured lock file")
	}
	id := archiveID(name)
	if !pluginIDPattern.MatchString(id) {
		return nil, fmt.Errorf("invalid archive name %q", name)
	}
	state, ok := locks.Install(id)
	if !ok || state.Previous == nil {
		return nil, fmt.Errorf("no previous archive for %q", id)
	}
	if verified == nil {
		return nil, fmt.Errorf("recovery requires a statically verified previous archive")
	}
	prevRaw, pkg := verified.raw, verified.pkg
	currentRaw, currentErr := ReadBoundedFile(filepath.Join(dir, name), MaxPackageArchiveBytes)
	next := locks.Clone()
	if err := next.SetPin(name, pkg.ArchiveSHA256); err != nil {
		return nil, err
	}
	if err := next.SetInstall(id, stampInstallState(InstallState{
		Version:         pkg.Manifest.Version,
		Archive:         name,
		Source:          state.Previous.Source,
		ResolvedVersion: pkg.Manifest.Version,
		ArchiveSHA256:   pkg.ArchiveSHA256,
	})); err != nil {
		return nil, err
	}
	activePath := filepath.Join(dir, name)
	if err := atomicfile.WriteFileNoFollow(activePath, prevRaw, 0o600); err != nil {
		return nil, err
	}
	if err := next.Save(r.lockPath); err != nil {
		return nil, commitFailure(err, restoreArchive(activePath, currentRaw, currentErr == nil))
	}
	// Post-commit cleanup: a failed removal is a warning, never an error for
	// a mutation that already committed (R1-35).
	cleanupAfterCommit(filepath.Join(dir, state.Previous.Archive), fmt.Sprintf("plugins: recovered %s but removing the previous archive failed", name))
	*locks = *next
	logging.Printf("", "plugins: recovered %s from verified previous archive %s (version %s); the active archive was invalid",
		name, state.Previous.Archive, pkg.Manifest.Version)
	r.mu.Lock()
	r.recoveries = append(r.recoveries, RecoveryEvent{ID: id, Archive: name, Version: pkg.Manifest.Version})
	// The recovery event is slow content the status document carries.
	r.slowRev.Add(1)
	r.mu.Unlock()
	return pkg, nil
}

// Pin records the current digest of every valid module or archive and keeps
// any existing install metadata. It verifies signatures before writing.
func (r *Runtime) Pin(dir, lockPath string) ([]string, error) {
	mutationMu.Lock()
	defer mutationMu.Unlock()
	if r == nil || dir == "" {
		return nil, NewRefusal(fmt.Errorf("plugin dir is required"))
	}
	if err := requirePluginStorageDirs(dir, lockPath); err != nil {
		return nil, err
	}
	// Install and update commit state to the lock file without hot-swapping
	// the boot-loaded runtime. Read the committed document here so an explicit
	// pin cannot overwrite newer install metadata with the boot snapshot. A
	// missing document is empty committed state: the global pin action works
	// before the first install creates the file.
	pins, err := LoadLocks(lockPath)
	if err != nil {
		return nil, err
	}
	scanned, err := scanPluginDir(dir)
	if err != nil {
		return nil, err
	}
	var pinned []string
	for _, entry := range scanned {
		if entry.err != nil {
			return nil, fmt.Errorf("plugin module %q: %w", entry.name, entry.err)
		}
		// The shared scan owner's duplicate-id fact boot and Verify consume:
		// a set boot refuses must not be pinned either (L3).
		if entry.duplicate != nil {
			return nil, fmt.Errorf("plugin module %q: %w", entry.name, entry.duplicate)
		}
		if err := r.trust.Verify(entry.manifest); err != nil {
			return nil, fmt.Errorf("plugin module %q: %w", entry.name, err)
		}
		if err := pins.SetPin(entry.name, entry.digest); err != nil {
			return nil, err
		}
		pinned = append(pinned, entry.name)
	}
	if err := pins.Save(lockPath); err != nil {
		return nil, commitFailure(err)
	}
	return pinned, nil
}

// lifecycleExports is the ABI v1 lifecycle surface every guest exports. The
// shared static verifier's compile/export check reads this one list before boot
// instantiates a module, so a renamed or added export cannot be checked at one
// boundary and missed at the other.
var lifecycleExports = []string{"mv_init", "mv_handle", "mv_shutdown"}

// compileGuest compiles one guest and refuses a module that omits a lifecycle
// export or declares one with a shape other than the ABI's () -> i32. It runs
// no guest code: the start section executes at instantiation, not compilation,
// so the shared static verifier can apply the same shape pre-flight for boot,
// Verify and restore. A refused compile releases its compiled code through the
// same no-op closer wazero uses for an instantiation failure.
func compileGuest(ctx context.Context, rt wazero.Runtime, code []byte) (wazero.CompiledModule, error) {
	// Cap declared table sizes before wazero decodes or instantiates them.
	// buildTables allocates Min references per table; the decoder already
	// refuses Min above 1<<27 but does not decoder-cap Max. This pre-flight
	// rejects declared Min or Max above maxTableEntries from the bounded module
	// bytes before host allocation. Absent Max growth and aggregate multi-table
	// allocation remain residuals; this is the one choke point load and Verify
	// share (M5).
	if err := capTableSizes(code); err != nil {
		return nil, err
	}
	// The load deadline bounds compilation even when the caller passes
	// context.Background() (boot): wazero's compiler observes ctx per function.
	compileCtx, cancel := context.WithTimeout(ctx, pluginLoadLimit)
	defer cancel()
	compiled, err := rt.CompileModule(compileCtx, code)
	if err != nil {
		return nil, loadStageError("compile", err)
	}
	exported := compiled.ExportedFunctions()
	for _, name := range lifecycleExports {
		fn, ok := exported[name]
		if !ok {
			_ = compiled.Close(ctx)
			return nil, fmt.Errorf("missing export %q", name)
		}
		if params, results := fn.ParamTypes(), fn.ResultTypes(); len(params) != 0 ||
			len(results) != 1 || results[0] != api.ValueTypeI32 {
			_ = compiled.Close(ctx)
			return nil, fmt.Errorf("export %q must declare () -> i32", name)
		}
	}
	return compiled, nil
}

// loadStageError classifies one compile/instantiate refusal. A deadline
// termination - the internal pluginLoadLimit or a shorter caller deadline - is
// a named load refusal, never guest-derived text; every other error crosses
// the one escape owner because wazero embeds guest names verbatim (F2).
func loadStageError(stage string, err error) error {
	if errors.Is(err, context.DeadlineExceeded) {
		return fmt.Errorf("%s: load deadline exceeded", stage)
	}
	return fmt.Errorf("%s: %s", stage, guestErrorText(err))
}

// capTableSizes pre-validates the module's table section (id 4) from the
// bounded module bytes, capping every declared table's minimum AND maximum at
// maxTableEntries before wazero allocates references at instantiation or grows
// a table toward Max. It is the single owner of this cap for both boot load and
// Verify's pre-flight (compileGuest). The walk is minimal and deny-by-default:
// it understands the plain funcref/externref table encodings every supported
// producer emits and refuses exotic forms (initializer-expression tables,
// typed reference prefixes, shared limits) and malformed framing rather than
// skipping validation. Imported tables need no cap: wazero shares the exported
// instance without allocating, and the host modules export no tables, so a
// table import cannot resolve. Sections are ordered, so the walk stops at the
// first id above 4; a malformed module is refused here or by wazero's decoder.
func capTableSizes(code []byte) error {
	// Only parse a module carrying the WASM magic and version-1 header;
	// anything else is wazero's compile refusal (invalid magic), not a
	// table-cap concern, so the walker stays out of that diagnostic.
	if len(code) < 8 || !bytes.Equal(code[:8], []byte{0x00, 0x61, 0x73, 0x6d, 0x01, 0x00, 0x00, 0x00}) {
		return nil
	}
	pos := 8
	for pos < len(code) {
		id := code[pos]
		pos++
		size, n, err := readULEB32(code[pos:])
		if err != nil {
			return fmt.Errorf("table size cap: malformed section size: %w", err)
		}
		pos += n
		if size > uint64(len(code)-pos) {
			return fmt.Errorf("table size cap: section %d size exceeds module bytes", id)
		}
		payload := code[pos : pos+int(size)]
		pos += int(size)
		switch {
		case id == 0:
			// Custom sections may appear anywhere; skip.
		case id == 4:
			return capTableSection(payload)
		case id > 4:
			// Ordered sections: no table section can follow.
			return nil
		}
	}
	return nil
}

// capTableSection caps each table entry in one table section payload.
func capTableSection(payload []byte) error {
	count, n, err := readULEB32(payload)
	if err != nil {
		return fmt.Errorf("table size cap: malformed table count: %w", err)
	}
	rest := payload[n:]
	// Every entry needs at least a reference type, a limits flag and a minimum
	// (3 bytes). Bounding the count by the remaining bytes keeps the walk
	// proportional to the module rather than the declared count, and refuses a
	// count that could never decode.
	if count > uint64(len(rest))/3 {
		return fmt.Errorf("table size cap: table count %d exceeds module bytes", count)
	}
	for i := uint64(0); i < count; i++ {
		if len(rest) < 2 {
			return fmt.Errorf("table size cap: truncated table entry")
		}
		ref := rest[0]
		if ref != 0x70 && ref != 0x6F {
			return fmt.Errorf("table size cap: unsupported table reference type %#x", ref)
		}
		flags := rest[1]
		if flags != 0x00 && flags != 0x01 {
			return fmt.Errorf("table size cap: unsupported table limits flags %#x", flags)
		}
		rest = rest[2:]
		min, n, err := readULEB32(rest)
		if err != nil {
			return fmt.Errorf("table size cap: malformed table minimum: %w", err)
		}
		rest = rest[n:]
		if min > maxTableEntries {
			return fmt.Errorf("table size cap: table minimum %d exceeds %d entries", min, maxTableEntries)
		}
		if flags == 0x01 {
			max, n, err := readULEB32(rest)
			if err != nil {
				return fmt.Errorf("table size cap: malformed table maximum: %w", err)
			}
			rest = rest[n:]
			if max > maxTableEntries {
				return fmt.Errorf("table size cap: table maximum %d exceeds %d entries", max, maxTableEntries)
			}
		}
	}
	return nil
}

// readULEB32 reads one unsigned LEB128 value bounded to 32 bits (the wasm
// count/limits width), returning the value and the bytes consumed. Truncation
// and overflow are errors: deny by default rather than reading a partial value.
func readULEB32(b []byte) (uint64, int, error) {
	var val uint64
	var shift uint
	for i := 0; i < 5; i++ {
		if i >= len(b) {
			return 0, 0, fmt.Errorf("truncated")
		}
		part := b[i]
		val |= uint64(part&0x7f) << shift
		if part&0x80 == 0 {
			if i == 4 && part > 0x0f {
				return 0, 0, fmt.Errorf("overflow")
			}
			return val, i + 1, nil
		}
		shift += 7
	}
	return 0, 0, fmt.Errorf("overflow")
}

// callLifecycle invokes one ABI v1 lifecycle export (mv_init, mv_handle or
// mv_shutdown) and enforces its declared () -> i32 return contract: the first
// result is the guest's status, and a nonzero value is a guest failure the
// host records and does not retry. A call with no result violates the export
// shape the host compiled, so it is a failure too, never a silent success.
// Guest-derived call errors cross the one escape owner here, so every
// lifecycle channel is neutral before a caller logs or aggregates it.
func callLifecycle(ctx context.Context, fn api.Function) error {
	results, err := fn.Call(ctx)
	if err != nil {
		return errors.New(guestErrorText(err))
	}
	if len(results) == 0 {
		return fmt.Errorf("guest returned no status value")
	}
	return guestStatus(results[0])
}

// callGuestInitializer invokes the optional _start/_initialize runtime
// initializer. The ABI declares no status for it and Go WASI reactors return
// no result, so absence is success; when a module does declare a result, the
// same nonzero-failure rule applies so a failing initializer cannot load.
func callGuestInitializer(ctx context.Context, fn api.Function) error {
	results, err := fn.Call(ctx)
	if err != nil {
		return errors.New(guestErrorText(err))
	}
	if len(results) == 0 {
		return nil
	}
	return guestStatus(results[0])
}

// guestStatus is the one nonzero-return rule shared by the lifecycle exports
// and the optional runtime initializer.
func guestStatus(status uint64) error {
	if status == 0 {
		return nil
	}
	return fmt.Errorf("guest returned status %d", status)
}

// load instantiates exactly the bytes already compiled by the shared static
// plugin-set verifier. The guest's start function runs exactly once before
// mv_init. managed is the boot-captured install-fact from LoadDirWithPolicy (H4).
// archiveSHA256 is the exact verified archive digest captured at boot; legacy
// .wasm pairs carry an empty digest because they have no install archive.
func (r *Runtime) load(ctx context.Context, manifest *PluginManifest, archive, archiveSHA256 string, managed bool, compiled wazero.CompiledModule) error {
	if compiled == nil {
		return fmt.Errorf("missing statically compiled module")
	}
	// The start section runs inside InstantiateModule; the load deadline
	// bounds it (and the instantiation) even on a background caller context.
	instCtx, cancel := context.WithTimeout(ctx, pluginLoadLimit)
	// Guests stay anonymous so wazero exposes only the explicitly named host
	// modules (env and WASI) to imports. A manifest id is an install identity,
	// not an import namespace: naming a guest here would let a later guest
	// import its memory and bypass per-call capability checks (ARCH-1).
	mod, err := r.rt.InstantiateModule(instCtx, compiled, wazero.NewModuleConfig().
		WithName("").
		WithStartFunctions())
	cancel()
	if err != nil {
		return loadStageError("instantiate", err)
	}
	exports := make(map[string]api.Function, len(lifecycleExports))
	for _, name := range lifecycleExports {
		fn := mod.ExportedFunction(name)
		if fn == nil {
			// compileGuest owns the refusal; this guards the instance
			// invariant so a nil call can never panic.
			_ = mod.Close(ctx)
			return fmt.Errorf("missing export %q", name)
		}
		exports[name] = fn
	}
	inst := &instance{
		id:            manifest.ID,
		manifest:      manifest,
		module:        mod,
		archive:       archive,
		archiveSHA256: archiveSHA256,
		managed:       managed,
		initFn:        exports["mv_init"],
		handle:        exports["mv_handle"],
		shutdown:      exports["mv_shutdown"],
		metrics:       map[string]float64{},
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
		if err := callGuestInitializer(callCtx, initialize); err != nil {
			_ = mod.Close(ctx)
			return fmt.Errorf("%s: %s", initName, err)
		}
	}
	if err := callLifecycle(withHostState(callCtx, state), inst.initFn); err != nil {
		_ = mod.Close(ctx)
		return fmt.Errorf("mv_init: %s", err)
	}
	r.recordDenials(inst, state, "")
	r.mu.Lock()
	r.instances = append(r.instances, inst)
	// A loaded module changes the slow content (status, and the descriptors
	// it may publish): bump under the same lock that publishes the instance.
	r.slowRev.Add(1)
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

// SlowRevision reports the slow-content revision counter (see slowRev): the
// document builder composes it into the status document's revision, and the
// bootstrap echo gate compares against it. A nil runtime answers 0.
func (r *Runtime) SlowRevision() uint64 {
	if r == nil {
		return 0
	}
	return r.slowRev.Load()
}

// PublishRecord fans out a finalized record to all loaded analyzers. Plugin
// failures are logged and counted; they never reach the inference response.
// The caller's context bounds every guest call, so a drain deadline shorter
// than pluginCallLimit terminates guests inside the drain budget. Calls on
// one instance are serialized; different instances run sequentially here and
// share no mutable state. Once Close begins, the closed fence refuses the
// fan-out at each instance's call lock, so no guest runs after its mv_shutdown.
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
		// The fence is read AFTER the call lock, never before: Close sets it
		// before shutting an instance down and releases that instance's call
		// lock afterwards, so acquiring the lock here synchronizes with the
		// shutdown. A pre-lock check would race Close's shutdown of a
		// free-lock instance and admit a handle after its mv_shutdown (M2).
		if r.closed.Load() {
			inst.callMu.Unlock()
			cancel()
			return
		}
		callErr := callLifecycle(withHostState(ctx, state), inst.handle)
		inst.callMu.Unlock()
		cancel()
		if callErr != nil {
			inst.failures.Add(1)
			logging.Printf(rec.ID, "plugins: %s handle failed: %s", inst.id, callErr)
		}
		if state.outputDoc != nil {
			doc := &outputDocument{raw: append([]byte(nil), state.output...), doc: state.outputDoc}
			inst.lastOutput.Store(doc)
			r.last.Store(doc)
			// Store BEFORE bump: the document builder reads the counter before
			// the snapshot, so a counter that includes this bump always rides
			// a snapshot that includes this publication (see slowRev).
			r.slowRev.Add(1)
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

// Close shuts down every guest and the runtime itself. It first fences new
// publishes (closed) and clears the instance list under mu, so a PublishRecord
// that snapshotted the instances before the clear still refuses at the call
// lock, and one snapshotting after sees an empty set. Each shutdown call takes
// the instance's call lock, so an in-flight PublishRecord call completes (or
// hits its own deadline) before mv_shutdown runs. A nonzero mv_shutdown return
// is a guest failure aggregated into the returned error, named with its module
// and export.
func (r *Runtime) Close(ctx context.Context) error {
	if r == nil {
		return nil
	}
	r.mu.Lock()
	r.closed.Store(true)
	instances := append([]*instance(nil), r.instances...)
	r.instances = nil
	// The clear empties the slow content (modules, descriptors, enabled).
	r.slowRev.Add(1)
	r.mu.Unlock()
	var firstErr error
	for _, inst := range instances {
		state := &hostState{inst: inst, manifest: inst.manifest}
		callCtx, cancel := context.WithTimeout(ctx, pluginCallLimit)
		inst.callMu.Lock()
		err := callLifecycle(withHostState(callCtx, state), inst.shutdown)
		inst.callMu.Unlock()
		cancel()
		if err != nil {
			logging.Printf("", "plugins: %s shutdown failed: %s", inst.id, err)
			if firstErr == nil {
				// The aggregate return reaches the shutdown drain consumer
				// ("plugin runtime close: %v") on every process exit.
				// callLifecycle already neutralized the guest-derived text
				// through the same escape owner as the per-instance line, so
				// naming the module and export is the only addition.
				firstErr = fmt.Errorf("%s mv_shutdown: %w", inst.id, err)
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

// guestHasMemory reports whether the calling module declared a memory
// section. mod.Memory() is never a nil interface under wazero v1.12.0: a
// module without memory returns a nil *wasm.MemoryInstance inside a non-nil
// api.Memory value, so an interface nil check is always false and the next
// Read or Write dereferences the nil pointer. No method is called on the
// value here, because Size() panics on the typed nil too.
func guestHasMemory(mod api.Module) bool {
	mem := mod.Memory()
	return mem != nil && !reflect.ValueOf(mem).IsNil()
}

// writeTotal is the one total-size write contract shared by mv_read_input
// and mv_http_fetch_response: the return value is the total available byte
// count, and the host writes only when the guest's buffer fits the whole
// document. A larger return than the supplied capacity tells the guest the
// required size instead of silently truncating JSON into its memory (R1-32).
// hostDenied is the only sentinel above any realistic document size.
func writeTotal(mod api.Module, state *hostState, ptr, capacity uint32, data []byte) uint32 {
	total := uint32(len(data))
	if total > 0 && capacity >= total && guestHasMemory(mod) {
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
		if !guestHasMemory(mod) {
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
		if !guestHasMemory(mod) || length == 0 || length > maxOutputBytes {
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
		if !guestHasMemory(mod) || length == 0 || length > maxLogBytes {
			return state.deny()
		}
		if code := state.allow(capLog); code != 0 {
			return code
		}
		if state.logs >= maxLogsPerCall {
			return state.deny()
		}
		raw, ok := mod.Memory().Read(ptr, length)
		if !ok || !utf8.Valid(raw) || bytes.ContainsAny(raw, guestControlBytes) || guestFormatControls(raw) {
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
		if !guestHasMemory(mod) || length == 0 || length > maxMetricDocBytes {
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
		if !guestHasMemory(mod) || length == 0 || length > maxFetchRequestBytes {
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
		if !guestHasMemory(mod) || len(state.httpResponse) == 0 {
			return state.deny()
		}
		return writeTotal(mod, state, ptr, capacity, state.httpResponse)
	}
	// hostImports names the exported functions in schema order; the builder
	// pairs each name with its closure positionally, so the two lists cannot
	// disagree in length. TestABIContractImportSurface compares the table to
	// sdk/abi/v1/schema.json in schema order and the instantiated host
	// module's export names to the schema as a set.
	functions := []func(context.Context, api.Module, uint32, uint32) uint32{
		readInput, writeOutput, logLine, emitMetric, fetchRequest, fetchResponse,
	}
	if len(functions) != len(hostImports) {
		return nil, fmt.Errorf("plugin host imports: %d functions for %d names", len(functions), len(hostImports))
	}
	for i, name := range hostImports {
		builder.NewFunctionBuilder().WithFunc(functions[i]).Export(name)
	}
	return builder.Instantiate(ctx)
}

// hostImports is the ABI v1 host import surface: one entry per exported host
// function, in schema order. hostImportNames is the read access the ABI
// contract test uses; the builder loop in registerHostFunctions consumes the
// same table, so no second spelling of the names exists.
var hostImports = []string{
	"mv_read_input", "mv_write_output", "mv_log",
	"mv_emit_metric", "mv_http_fetch_request", "mv_http_fetch_response",
}

// hostImportNames returns a copy of the host import surface in schema order.
func hostImportNames() []string {
	return append([]string(nil), hostImports...)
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
