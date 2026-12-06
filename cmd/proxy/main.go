package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"log"

	"maps"
	"net"
	"net/http"
	"net/netip"
	"os"
	"os/signal"
	"runtime/debug"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/LLM-4-People/millivolt"
	"github.com/LLM-4-People/millivolt/internal/adminjson"
	"github.com/LLM-4-People/millivolt/internal/config"
	"github.com/LLM-4-People/millivolt/internal/logging"
	"github.com/LLM-4-People/millivolt/internal/mcp"
	"github.com/LLM-4-People/millivolt/internal/metrics"
	"github.com/LLM-4-People/millivolt/internal/plugins"
	"github.com/LLM-4-People/millivolt/internal/proxy"
	"github.com/LLM-4-People/millivolt/internal/storage"
	"github.com/LLM-4-People/millivolt/internal/web"
)

// Package-level state shared by the reload endpoint/handler and the reload
// helper. liveCfg is the live config (repointed to a fresh clone on reload
// so the next reload diffs against the latest applied values, never
// written in place: the boot object it starts as is the proxy's immutable
// boot snapshot); liveProxy is the running proxy server; liveConfigPath is
// the -config flag value.
var (
	liveMu   sync.Mutex
	reloadMu sync.Mutex // serializes reload transactions; Settings takes Handler.mu first; never held by readers
	// restoreHolders counts restores owning or waiting for reloadMu. A restore
	// may hold it across a whole streaming upload, so save and reload use the
	// count to refuse with 409 instead of blocking unboundedly on it.
	restoreHolders     atomic.Int32
	liveCfg            *config.Config
	bootCfg            *config.Config // immutable process-bound settings
	liveProxy          *proxy.Server
	liveBuf            *metrics.Buffer
	liveStore          *storage.Store
	liveConfigPath     string
	liveListenOverride string
	liveDBOverride     string
	// livePluginDirOverride is the -plugin-dir flag value, applied by the
	// same applyCLIOverrides owner as listen/db and stripped from Settings
	// write-back by the same Overrides map.
	livePluginDirOverride string
	// livePluginTrust is the boot-loaded plugin trust store. Trust changes
	// are boot-bound; reload re-merges rule packs with this one verifier.
	livePluginTrust *plugins.Trust
	// livePluginCredentials is the boot-loaded scoped credential store. The
	// operator gate admits its digests on /mcp and on the MCP transport's
	// marked internal calls; the full operator token remains the superset.
	livePluginCredentials *plugins.Credentials
	// dashPayload memoizes the bootstrap's exported config payload by live
	// config POINTER identity: a reload always publishes a fresh clone, so the
	// cache is invalidated by the swap itself and never by a time window. It
	// rides the liveCfg declaration because that pointer is its only key.
	// modelCanonMemo does the same for the model-rule snapshot the SSE observer
	// reads per event.
	dashPayload    config.PayloadMemo
	modelCanonMemo config.ModelCanonMemo
)

// methodRefusal is the one method decision behind rejectUnless and
// rejectUnlessJSON: it reports whether the request's method is refused and
// the reason text, which is the audit twin of the answer body, so a refusal
// and its audit line can never word themselves differently. A handler may
// name several supported methods; with several, the reason joins them with
// a comma ("GET, POST only (request was DELETE)").
func methodRefusal(r *http.Request, methods ...string) (reason string, refused bool) {
	for _, allowed := range methods {
		if r.Method == allowed {
			return "", false
		}
	}
	return strings.Join(methods, ", ") + " only (request was " + r.Method + ")", true
}

// allowedMethods is the Allow header of a method gate: the supported methods
// in the order the handler named them.
func allowedMethods(methods []string) string {
	return strings.Join(methods, ", ")
}

// eitherOnly is the answer body of a method gate with several supported
// methods ("GET or POST only"). One method keeps each gate's own wording.
func eitherOnly(methods []string) string {
	return strings.Join(methods, " or ") + " only"
}

// rejectUnless is the RFC 9110 method gate for mux handlers in this
// file. Mux patterns stay unmethoded so a wrong-method request cannot
// fall through to the LLM proxy; Allow lists the supported methods.
func rejectUnless(w http.ResponseWriter, r *http.Request, methods ...string) (refusal string) {
	reason, refused := methodRefusal(r, methods...)
	if !refused {
		return ""
	}
	w.Header().Set("Allow", allowedMethods(methods))
	answer := methods[0] + " only"
	if len(methods) > 1 {
		answer = eitherOnly(methods)
	}
	adminjson.WriteError(w, http.StatusMethodNotAllowed, answer)
	return reason
}

// rejectUnlessJSON is rejectUnless for the operator surfaces whose error
// contract is an application/json body (adminjson.WriteErrorJSON): same
// method decision, same Allow header, same audit twin.
func rejectUnlessJSON(w http.ResponseWriter, r *http.Request, methods ...string) (refusal string) {
	reason, refused := methodRefusal(r, methods...)
	if !refused {
		return ""
	}
	w.Header().Set("Allow", allowedMethods(methods))
	answer := methods[0]
	if len(methods) > 1 {
		answer = eitherOnly(methods)
	}
	adminjson.WriteErrorJSON(w, http.StatusMethodNotAllowed, answer)
	return reason
}

// newHTTPServer builds the proxy's http.Server: the caller-supplied request
// timeouts (the boot config's values, or the live config's read under liveMu
// by the restart handoff's clone), the inbound request-header byte cap
// (over-cap headers answer 431 before any handler), no WriteTimeout (it would
// cut off long-lived SSE streams), and the shared base context cancelled on
// shutdown so in-flight SSE streams abort immediately and Shutdown is never
// gated on their timeout. The main server and the restart handoff's clone
// share this one constructor.
func newHTTPServer(handler http.Handler, readHeaderTimeout, idleTimeout time.Duration, maxHeaderBytes int, policy func() deadlinePolicy, srvCtx context.Context) *http.Server {
	return &http.Server{
		// The deadline layer arms a per-request body-read bound and a per-write
		// progress bound, so no handler can pin a connection forever while the
		// server keeps its intentional zero ReadTimeout/WriteTimeout policy.
		Handler:           secureTransportHeaders(deadlineHandler{next: handler, policy: policy}),
		ReadHeaderTimeout: readHeaderTimeout,
		IdleTimeout:       idleTimeout,
		MaxHeaderBytes:    maxHeaderBytes,
		// No WriteTimeout: it would cut off long-lived SSE streams.
		BaseContext: func(net.Listener) context.Context { return srvCtx },
	}
}

// reservedNamespace is one reserved operator-plane namespace registration.
type reservedNamespace struct {
	pattern string
	handler http.Handler
}

// operatorNamespaces returns the reserved namespace registrations, generated
// from the canonical table in internal/web. The /admin, /metrics and /mcp
// namespaces own no unregistered handler: reserving both the roots and the
// subtrees means neither the unauthenticated gate nor an authenticated request
// can forward a namespace look-alike to the upstream catch-all. The /session
// root is the registered handshake itself: it is the one open operator route,
// kept outside /admin so an external authentication layer can front the admin
// plane without gating millivolt's own login, and its subtree row reserves every
// unregistered spelling. The open probes are registered roots for the same
// reason: a load balancer that spells /healthz/ must not get the inference
// catch-all's answer. Registered exact patterns (pause, config, agg/*, ...)
// keep mux precedence. newOperatorMux installs exactly this set, and the route
// tests drive that same function, so a dropped /admin, /session or /metrics
// registration fails the default suite instead of only the opt-in live one.
func operatorNamespaces(gate *operatorGate, dispatch http.Handler, boot *config.Config) []reservedNamespace {
	namespaces := make([]reservedNamespace, 0, 2*len(web.ReservedNamespaces()))
	for _, ns := range web.ReservedNamespaces() {
		if !ns.Reserved {
			continue
		}
		namespaces = append(namespaces,
			reservedNamespace{ns.Root, namespaceRootHandler(ns.Root, gate, dispatch, boot)},
			reservedNamespace{ns.Root + "/", http.NotFoundHandler()})
	}
	return namespaces
}

// namespaceRootHandler picks the root handler of one reserved namespace: the
// session handshake, the MCP endpoint (or its reserved 404 when disabled), the
// open probes, and the reserved 404 for everything else.
func namespaceRootHandler(root string, gate *operatorGate, dispatch http.Handler, boot *config.Config) http.Handler {
	switch root {
	case "/session":
		// The handshake mints the operator cookie; it is exempt from the
		// credential gate by definition and owns its own failure throttling
		// and same-origin wrapper.
		return sameOriginGuard(http.HandlerFunc(gate.handleOperatorSession))
	case "/healthz":
		return http.HandlerFunc(handleHealthz)
	case "/readyz":
		// liveStore is set before the mux is built; Ready is nil-safe, so a
		// disabled store answers ready.
		return handleReadyz(liveStore.Ready)
	case "/mcp":
		// Registered only when enabled; the root stays reserved otherwise -
		// the gate passes an authenticated /mcp to the mux, so an
		// unregistered root would fall through to the inference catch-all.
		if boot.MCPEnabled {
			return newMCPHandler(gate, dispatch, mcp.LimitsFromConfig(boot))
		}
	}
	return http.NotFoundHandler()
}

// newOperatorMux builds the route table the proxy serves and installs the
// reserved operator namespaces on it, returning the guarded handler those
// routes dispatch through. boot is the loaded configuration the table is
// built from once at startup. The guarded handler is built before installation
// so the MCP endpoint can dispatch its synthesized internal calls through the
// same gate every external request passes: the caller's Bearer is re-validated
// in process, and no second credential path exists. main calls this function
// and the route tests drive the same function, so an installation that main
// no longer performs is not masked by a test-local rebuild.
func newOperatorMux(gate *operatorGate, boot *config.Config) (*http.ServeMux, http.Handler) {
	mux := http.NewServeMux()
	handler := protectOperatorRequests(mux, gate)
	for _, namespace := range operatorNamespaces(gate, handler, boot) {
		mux.Handle(namespace.pattern, namespace.handler)
	}
	return mux, handler
}

// processDrain is the process-wide drain every fatal boot or resume path runs
// before exiting, so buffered metrics are not discarded by a bare os.Exit. main
// installs the single drainStore closure once the store and proxy exist; a nil
// value (a failure before they do) simply exits. It is a variable rather than a
// dependency because inheritedListener runs before the restarter is built.
var processDrain func()

// fatalDrain is the one fatal exit for the boot and resume paths that run after
// the store exists. log.Fatalf exits immediately and skips the write-channel
// drain and final flush, so a resumed-but-unusable process would drop every
// buffered record; this drains first and keeps Fatalf's exit status.
func fatalDrain(format string, args ...any) {
	logging.Printf("", format, args...)
	if processDrain != nil {
		processDrain()
	}
	os.Exit(1)
}

// pluginDocuments carries the boot-loaded plugin policy: the scoped credential
// store, the trust store, the rule-pack-merged config and the committed locks.
// A disabled platform opens no plugin document: every store is nil and the
// config passes through unmerged, so a malformed or missing trust, credential,
// lock or pack file cannot fail a disabled boot, and the nil credential store
// makes the operator gate refuse every scoped /mcp admission (H3).
type pluginDocuments struct {
	credentials *plugins.Credentials
	trust       *plugins.Trust
	locks       *plugins.Locks
	cfg         *config.Config
}

// loadPluginDocuments is the one plugin document boot-order owner: credentials
// -> trust -> rule packs (merged under the same trust verifier) -> locks. The
// static archive-set verifier is separate and read-only: LoadDirWithPolicy runs
// it for boot and Verify, and restore calls it directly without loading guests.
// The plugins_enabled switch gates the whole order before any document is opened.
// Every enabled failure is fail-closed with its named document class; a
// malformed trust or lock document never boots a partially verified plugin
// set. Config path validity is separate and still runs at load while disabled
// (config.Validate owns it); a typo-in-path stays silent until the status
// path string shows it.
func loadPluginDocuments(cfg *config.Config) (*pluginDocuments, error) {
	if !cfg.PluginsEnabled {
		return &pluginDocuments{cfg: cfg}, nil
	}
	credentials, err := plugins.LoadCredentials(cfg.PluginCredentialsFile)
	if err != nil {
		return nil, fmt.Errorf("plugin credentials: %w", err)
	}
	trust, err := plugins.LoadTrust(cfg.PluginTrustFile)
	if err != nil {
		return nil, fmt.Errorf("plugin trust: %w", err)
	}
	merged, _, err := config.ApplyRulePacks(cfg, trust.RulePackVerifier(cfg.PluginDir))
	if err != nil {
		return nil, fmt.Errorf("rule packs: %w", err)
	}
	locks, err := plugins.LoadLocks(cfg.PluginLockFile)
	if err != nil {
		return nil, fmt.Errorf("plugin locks: %w", err)
	}
	return &pluginDocuments{credentials: credentials, trust: trust, locks: locks, cfg: merged}, nil
}

// storageOptions is the one translation from configuration to the durable
// store's runtime options. Serving and the offline -migrate-db mode share it,
// so a schema-normalizing open uses the same limits as a real boot.
func storageOptions(cfg *config.Config) storage.Options {
	return storage.Options{
		WriteChanCap:  cfg.StorageWriteChanCap,
		BatchCap:      cfg.StorageBatchCap,
		FlushInterval: cfg.StorageFlushInterval,
		QueryTimeout:  cfg.StorageQueryTimeout,
		QueryMaxBytes: int(cfg.StorageQueryMaxBytes),
		QueryMaxRows:  cfg.StorageQueryMaxRows,
		// WriteTrackCap is an internal derivation (2x the ring), not a
		// config knob: the written-id set must cover every record the
		// ring can hold so the aggregate merge dedupes exactly.
		WriteTrackCap: cfg.HistorySize * 2,
		DebugMaxBytes: int64(cfg.DebugStoreMaxBytes),
	}
}

func main() {
	configPath := flag.String("config", "proxy.yaml", "path to config file (empty for built-in defaults)")
	printConfig := flag.Bool("print-config", false, "print documented built-in defaults as YAML and exit without loading configuration")
	printExampleConfig := flag.Bool("print-example-config", false, "print the documented example with enabled provider profiles and exit without loading configuration")
	printVersion := flag.Bool("version", false, "print application and source build metadata as JSON and exit without loading configuration")
	// Override flags let a dev instance run alongside the main one on a
	// different port + scratch DB (see scripts/dev.sh) without editing the
	// real config. Empty = keep the config-file/default value.
	listenOverride := flag.String("listen", "", "override listen address (e.g. 127.0.0.1:8081); keeps instances on distinct ports")
	dbOverride := flag.String("db-path", "", `override storage DB path ("" = config value; "none" = disable durable storage)`)
	pluginDirOverride := flag.String("plugin-dir", "", "override plugin dir (rule packs and modules; empty = config value)")
	// Offline migration: open the named database, apply every schema migration
	// and one-time repair, then exit without serving. The documentation-copy
	// workflow uses it to normalize a derived publication before sealing its
	// provenance, so the first server boot changes no published fact.
	migrateDB := flag.String("migrate-db", "", "open this database, apply all migrations and repairs, then exit without serving")
	// Lets scripts/dev.sh keep tracking the dev instance across UI-triggered
	// restarts: the handoff child inherits this flag and rewrites the file
	// with its own pid on boot.
	pidFile := flag.String("pid-file", "", "write the process pid to this file after boot")
	healthcheck := flag.Bool("healthcheck", false, "probe GET /healthz on the configured listen address and exit nonzero on failure (Docker HEALTHCHECK); loads config read-only")
	readycheck := flag.Bool("readycheck", false, "probe GET /readyz on the configured listen address and exit nonzero when storage is not ready (Compose readiness); loads config read-only")
	flag.Parse()
	// Boot-time globals the healthcheck and reload helpers share. Set before
	// any mode that reads configuration.
	liveConfigPath = *configPath
	liveListenOverride = *listenOverride
	liveDBOverride = *dbOverride
	livePluginDirOverride = *pluginDirOverride
	outputs := 0
	for _, enabled := range []bool{*printVersion, *printConfig, *printExampleConfig} {
		if enabled {
			outputs++
		}
	}
	if outputs > 1 {
		log.Fatal("-version, -print-config and -print-example-config are mutually exclusive")
	}
	if *printVersion {
		info, err := millivolt.CurrentBuild()
		if err != nil {
			log.Fatalf("version: %v", err)
		}
		if err := json.NewEncoder(os.Stdout).Encode(info); err != nil {
			log.Fatalf("version: %v", err)
		}
		return
	}
	// Printing configuration is read-only, even if operational flags name an
	// invalid config, database, PID file, or listen address.
	if *printConfig || *printExampleConfig {
		configuration := config.Default
		if *printExampleConfig {
			configuration = config.Example
		}
		if err := config.WriteYAML(os.Stdout, configuration()); err != nil {
			log.Fatalf("print config: %v", err)
		}
		return
	}
	// Offline migration is a standalone mutation: it needs no config file and
	// serves no HTTP. Run it before any mode that loads configuration or binds
	// a listener.
	if *migrateDB != "" {
		if *healthcheck || *readycheck {
			log.Fatal("-migrate-db cannot be combined with -healthcheck or -readycheck")
		}
		if *migrateDB == "none" {
			log.Fatal("-migrate-db needs a database path, not \"none\"")
		}
		store, err := storage.Open(*migrateDB, storageOptions(config.Default()))
		if err != nil {
			log.Fatalf("migrate %s: %v", *migrateDB, err)
		}
		if err := store.Close(); err != nil {
			log.Fatalf("migrate %s: close: %v", *migrateDB, err)
		}
		return
	}
	// Docker HEALTHCHECK mode: probe and exit; nothing below runs.
	if *healthcheck && *readycheck {
		log.Fatal("-healthcheck and -readycheck are mutually exclusive")
	}
	if *healthcheck {
		os.Exit(runHealthcheck())
	}
	if *readycheck {
		os.Exit(runReadycheck())
	}

	cfg, skipped, err := config.LoadFileRepair(*configPath)
	if err != nil {
		log.Fatalf("config: %v", err)
	}
	logDroppedConfigKeys(*configPath, skipped)
	recordReloadStatus(true, "", skipped, nil)
	if err := applyCLIOverrides(cfg); err != nil {
		log.Fatalf("config: %v", err)
	}
	// Plugin platform boot order: credentials -> trust -> rule packs (merged
	// under the same trust verifier) -> locks -> runtime. The enable switch
	// gates the whole order: a disabled platform opens no plugin document and
	// admits no scoped credential (H3). Every enabled failure is fail-closed
	// with one log line before the fatal exit; a malformed trust or lock
	// document never boots a partially verified plugin set.
	docs, err := loadPluginDocuments(cfg)
	if err != nil {
		log.Fatalf("%v", err)
	}
	cfg = docs.cfg
	trust := docs.trust
	livePluginCredentials = docs.credentials
	livePluginTrust = trust
	locks := docs.locks
	var pluginRuntime *plugins.Runtime
	var pluginDelivery *pluginDelivery
	if cfg.PluginsEnabled {
		pluginRuntime, err = plugins.NewRuntime(context.Background())
		if err != nil {
			log.Fatalf("plugin runtime: %v", err)
		}
		pluginRuntime.SetLockPath(cfg.PluginLockFile)
		pluginRuntime.SetHTTPAllowHosts(cfg.PluginHTTPAllowHosts)
		pluginRuntime.SetBootRecovery(cfg.PluginBootRecovery)
		if err := pluginRuntime.LoadDirWithPolicy(context.Background(), cfg.PluginDir, trust, locks); err != nil {
			log.Fatalf("plugin modules: %v", err)
		}
		pluginDelivery = newPluginDelivery(pluginRuntime)
	}
	// Publish the operator's classification extensions before storage opens:
	// the one-time in_band_status backfill classifies legacy rows, and it must
	// use the same effective vocabulary as every later request. This is the
	// same owner proxy.New and every reload install; the install is idempotent,
	// so the construction call is a no-op.
	proxy.InstallClassExtensions(cfg)
	// The soft runtime memory limit is startup-only by design: it must be
	// active before the startup projection preload allocates its burst. A
	// zero config value leaves an operator GOMEMLIMIT untouched and otherwise
	// applies a detected cgroup ceiling when GOMEMLIMIT is unset; GOGC is
	// independent (config_defaults.go, config_validate.go and memory.go own
	// the semantics).
	cgroupLimit, hasCgroup := cgroupMemoryMax()
	if limit := effectiveMemoryLimit(int64(cfg.MemoryLimit), os.Getenv("GOMEMLIMIT"), cgroupLimit, hasCgroup); limit > 0 {
		debug.SetMemoryLimit(limit)
		if cfg.MemoryLimit == 0 {
			logging.Printf("", "runtime: soft memory limit %d MiB from cgroup memory ceiling %d MiB", limit>>20, cgroupLimit>>20)
		}
	}

	buf := metrics.NewBuffer(cfg.HistorySize)

	// Durable storage is optional; a missing DB path skips it.
	var store *storage.Store
	var rec metrics.Recorder = buf
	if cfg.DBPath != "" {
		s, err := storage.Open(cfg.DBPath, storageOptions(cfg))
		if err != nil {
			log.Fatalf("storage: %v", err)
		}
		store = s
		liveStore = s

		// provider_aliases merge stored history before the ring backfill reads
		// it, so the dashboard groups one provider as one entity from the first
		// paint. A failed rename fails the boot (a bad value never applies
		// silently); totals are label-independent, so no rebuild is needed.
		if len(cfg.ProviderAliases) > 0 {
			renamed, err := s.RenameProviders(context.Background(), cfg.ProviderAliases)
			if err != nil {
				log.Fatalf("provider_aliases: %v", err)
			}
			if renamed > 0 {
				logging.Printf("", "provider_aliases: merged %d records into canonical labels", renamed)
			}
		}

		// Fan records out to both the ring buffer (live) and durable store.
		rec = s.Recorder(buf)

		// Backfill the ring buffer with recent history so the dashboard
		// survives restarts. Bounded by the store query timeout via
		// withQueryTimeout so a wedged read pool can't hang startup (the
		// signal handler isn't installed yet).
		recs, err := s.LoadRecent(context.Background(), cfg.HistorySize)
		if err != nil {
			// Degraded but not fatal: boot with an empty ring (history is still
			// in SQLite). Never fail silently - log the persistence failure.
			logging.Printf("", "backfill skipped: %v", err)
		} else {
			buf.Backfill(recs)
			logging.Printf("", "backfilled %d records from storage", len(recs))
		}
		// Cap full live snapshots to the newest window - durable storage is
		// on here, so applySnapshotLimit applies the cap (see its doc for the
		// full rule; the derivation is internal, not a tunable).
		applySnapshotLimit(buf, store, cfg.DashLogRows)
		// Prime the written-id set with the backfilled ids: these rows are
		// already durable. A fresh process with an empty written set would
		// merge the whole backfilled ring into the server aggregates as
		// "un-flushed" and double-count history (live bug - 33k vs 23k).
		if len(recs) > 0 {
			ids := make([]string, 0, len(recs))
			for _, r := range recs {
				ids = append(ids, r.ID)
			}
			s.MarkWritten(ids)
		}
	}

	proxySrv := proxy.New(cfg, rec)
	if store != nil {
		proxySrv.AttachPausePersist(store)
	}
	if pluginDelivery != nil {
		// The request path only enqueues; the dispatcher goroutine owns the
		// guest fan-out (R1-4). Wired before serving starts.
		proxySrv.PluginHook = pluginDelivery.publish
	}
	// Publish live state for config reload (SIGHUP + /admin/reload).
	liveCfg = cfg
	bootCfg = cfg.Clone()
	liveProxy = proxySrv
	liveBuf = buf
	liveConfigPath = *configPath

	// The operator gate's credential is process-bound (env only, re-read on
	// restart or handoff, never on reload). Failing the boot on an invalid
	// credential keeps deny-by-default honest - no silent weaker policy. The
	// boot-loaded scoped credential store rides the same gate: scoped
	// digests are admitted only on /mcp and the marked internal MCP calls.
	// The trust list, unlike the credential, hot-reloads: the resolver reads
	// the live snapshot per request (the drainTimeout precedent below).
	gate := newOperatorGateWithCredentials(mustOperatorToken(), livePluginCredentials, newTrustedProxiesResolver())

	mux, handler := newOperatorMux(gate, cfg)
	// Liveness and readiness are the open server routes besides inference:
	// Docker HEALTHCHECK and load balancers cannot carry the operator
	// credential. /healthz owns process liveness; /readyz adds the durable
	// pipeline (a wedged writer or a failed flush). Depth (feeds, dashboard)
	// stays on the gated surfaces. Both are installed by the namespace table
	// like every other reserved root, so their subtrees answer the reserved
	// 404 instead of the inference catch-all.
	// The SSE feed is not gzipped (it flushes event-by-event; every other
	// dashboard route is buffered text and compresses).
	mux.Handle("/metrics/live/stream", http.HandlerFunc(buf.HandleStream))
	mux.Handle(string(mcp.RoutePrometheus), http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// The storage block renders per scrape: queue depth and drops move
		// without a finalized record, so the ring-revision memo must not
		// freeze them.
		metrics.HandlePrometheus(w, r, buf, store.WritePrometheus)
	}))
	// Dashboard aggregates: every non-table metric surface is computed here
	// against all requests since inception (durable store + un-flushed ring
	// records, exact dedupe via the store's written-id set; ring-only when
	// durable storage is disabled).
	agg := web.NewAggAPI(buf, store, cfg.StorageQueryTimeout)
	if err := agg.PreloadHistory(context.Background()); err != nil {
		logging.Printf("", "dashboard: initial analytical history load failed (reads will retry): %v", err)
	}
	// Bootstrap state providers: the effective config, operator pause holds,
	// and provider limits ride the boot payload so a fresh page paints in one
	// round trip (same shapes as the dedicated GET endpoints - the shared
	// builders are the single owner).
	agg.Dash = func() any {
		liveMu.Lock()
		live := liveCfg
		liveMu.Unlock()
		// Export outside liveMu: the snapshot is immutable (a reload swaps the
		// pointer, never the object), so a bootstrap poll must not hold the
		// reload lock across the schema walk - and after the first poll it is a
		// map lookup, not a walk.
		return dashPayload.Map(live)
	}
	agg.Pause = func() any { return proxySrv.PauseSnapshot() }
	agg.Throttle = func() any { return proxySrv.ThrottleSnapshot() }
	agg.Debug = func() any { return proxySrv.DebugSnapshot() }
	agg.Storm = func() any { return proxySrv.StormSnapshot() }
	// The plugin status view rides the bootstrap with the same document as
	// GET /admin/plugins. A nil runtime answers the disabled, empty status,
	// so the section is safe when plugins are off; the config half reads the
	// boot snapshot because every plugin key is boot-bound, while the pack
	// origins read the LIVE merged snapshot (a reload re-merges packs). The
	// validated revision echo lets the provider omit unchanged descriptors
	// (F16); the admin GETs and the embedded seed always answer full.
	agg.Plugins = func(pluginsRev string) any {
		return pluginBootstrapDocument(pluginsRev, pluginRuntime, bootCfg, pluginDelivery, trust, liveRulePackOrigins)
	}
	// Model canonicalization rules (config.CanonicalModel semantics) ride the
	// bootstrap so the client mirror groups identically to the server fold;
	// read live per request so a Settings save hot-applies on the next tick.
	// The memo hands back one rule slice per live config: the observer's
	// compiled-rule cache skips its whole-set compare only for a repeated
	// backing array, and this provider is called per SSE event.
	agg.ModelCanon = func() config.ModelCanon {
		liveMu.Lock()
		defer liveMu.Unlock()
		return modelCanonMemo.Canon(liveCfg)
	}
	buf.SetModelObserver(agg.ObserveModels)
	proxySrv.ModelObserver = agg.ObserveModelNames
	// The agg endpoints are buffered dashboard JSON (log pages can be
	// hundreds of KB) - gzip like every other buffered dashboard route.
	aggGet := func(h http.HandlerFunc) http.Handler { return web.Gzip(h) }
	mux.Handle(string(mcp.RouteChart), aggGet(agg.HandleAggChart))
	mux.Handle(string(mcp.RouteExplorer), aggGet(agg.HandleAggExplorer))
	mux.Handle(string(mcp.RouteLog), aggGet(agg.HandleLogPage))
	mux.Handle(string(mcp.RouteBootstrap), aggGet(agg.HandleBootstrap))
	registerLogRoutes(mux, buf, store)
	// Profiling evidence for CPU/RAM work: the standard handlers under the
	// same operator gate as every /metrics route (pprof.go owns the mounting
	// contract).
	registerPprofRoutes(mux, func() time.Duration {
		liveMu.Lock()
		defer liveMu.Unlock()
		return liveCfg.ResponseWriteTimeout
	})

	// Operator pause: in-flight requests finish, new ones queue until resume.
	// The dashboard Pause/Resume button is the UI for this.
	mux.Handle(string(mcp.RoutePause), http.HandlerFunc(proxySrv.HandlePause))
	mux.Handle(string(mcp.RouteQuota), http.HandlerFunc(proxySrv.HandleQuotaPause))
	mux.Handle(string(mcp.RouteThrottle), http.HandlerFunc(proxySrv.HandleThrottle))
	mux.Handle(string(mcp.RouteDrain), http.HandlerFunc(proxySrv.HandleQueueDrain))
	mux.Handle(string(mcp.RouteDebug), http.HandlerFunc(proxySrv.HandleDebug))
	mux.Handle(string(mcp.RouteDebugCapture), web.Gzip(http.HandlerFunc(proxySrv.HandleDebugCapture)))

	// Config hot-reload. POST re-reads the config file and hot-applies the
	// reloadable subset with zero dropped requests (the listener never closes).
	// Startup-bound fields (listen, db_path, storage write pipeline, Open/AggAPI
	// query timeout, HTTP server timeouts, history_size) stay at their boot
	// consumers; reload still swaps the snapshot and reports them as
	// restart_required (GET /admin/config effective shows the new values).
	mux.Handle(string(mcp.RouteConfig), adminConfigHandler())
	registerBackupRoutes(mux)

	// Plugin management: the one registration owner maps every plugin route
	// from the boot-bound enable switch. Enabled, the boot-loaded runtime and
	// trust store are the policy owners and the source client is the
	// allowlisted GitHub fetcher; disabled, every mutation answers the one
	// refusal and the status document still renders the off state (H3).
	pluginSource := plugins.NewGitHubSource()
	registerPluginAdminRoutes(mux, pluginRuntime, bootCfg, pluginDelivery, trust, pluginSource, liveRulePackOrigins)

	mux.HandleFunc(string(mcp.RouteReload), reloadHandler())

	// Root serves the dashboard; web.DashPrefix is the allowlisted CSS/JS
	// tree (a miss is 404 - never forwarded to the LLM proxy). Register
	// both /dash and /dash/ so a slash-less path cannot fall through to
	// the catch-all proxy. Everything else is proxied.
	dashboard := web.Gzip(web.Handler(agg))
	dash := http.HandlerFunc(web.ServeDash) // immutable assets select precompressed bytes themselves
	mux.Handle("/{$}", dashboard)
	mux.Handle("/index.html", dashboard)
	for _, p := range web.BrandPaths() {
		mux.Handle(p, web.Brand(p))
	}
	mux.Handle(strings.TrimSuffix(web.DashPrefix, "/"), dash)
	mux.Handle(web.DashPrefix, dash)
	mux.Handle("/", proxySrv)

	dbDesc := cfg.DBPath
	if dbDesc == "" {
		dbDesc = "(in-memory only)"
	}
	logging.Printf("", "millivolt listening on %s  db=%s", cfg.Listen, dbDesc)

	// drainStore is the shared close before every loop exit (serve failure,
	// clean return, signal shutdown): stop the throttle writer and flush its
	// latest policy, then drain the write channel and final flush. logging.Printf -
	// never Fatalf - so a close failure still lets the exit path run. It is
	// defined before the listener so the fatal boot and resume paths, which
	// would otherwise os.Exit straight past the drain, can publish it here
	// (see fatalDrain).
	drainStore := func() {
		if proxySrv != nil {
			if err := proxySrv.CloseThrottlePersist(context.Background()); err != nil {
				logging.Printf("", "throttle persist close: %v", err)
			}
		}
		if store != nil {
			if err := store.Close(); err != nil {
				logging.Printf("", "storage close: %v", err)
			}
		}
		// Plugin fan-out drains last: the delivery shutdown cancels the
		// dispatcher's drain context (in-flight guest calls terminate),
		// accounts the remaining queued events, and closes the runtime.
		if pluginDelivery != nil {
			pluginDelivery.shutdown()
		}
	}
	processDrain = drainStore

	// Claim the port, killing any stale proxy instance holding it - unless
	// this process was started by a restart handoff, which passes the live
	// listening socket instead (claimPort must be bypassed then: the draining
	// parent still holds the port and would be exe-identity-matched and
	// SIGTERMed by our own port-claim logic).
	var ln net.Listener
	if inherited, ok := inheritedListener(); ok {
		ln = inherited
	} else {
		// The stale same-binary instance's exit path is SIGTERM → HTTP
		// drain bounded by its ShutdownTimeout → synchronous store Close
		// (write-channel drain plus final flush), so the kill grace must
		// exceed both; the margin covers the Close drain no config bounds.
		// The stale instance's own boot-time value is unknowable; this
		// fresh config's hot-reloadable ShutdownTimeout is the best
		// available estimate of it, and the margin covers the drain.
		grace := cfg.ShutdownTimeout + sigtermCloseDrainMargin
		ln, err = claimPort(cfg.Listen, grace)
		if err != nil {
			fatalDrain("serve: %v", err)
		}
	}
	// srvCtx is the base context for every request. Cancelling it on shutdown
	// aborts in-flight SSE streams (the metrics feed and proxied LLM streams)
	// immediately, so httpSrv.Shutdown isn't gated on them hitting the timeout.
	srvCtx, stopServing := context.WithCancel(context.Background())
	defer stopServing()

	// The request/response delivery policy is read per request so a config
	// reload applies to new requests while in-flight requests keep the values
	// they started with. liveCfg is the single owner of these settings.
	deadlinePolicyFn := func() deadlinePolicy {
		liveMu.Lock()
		defer liveMu.Unlock()
		return deadlinePolicy{
			bodyIdle:      liveCfg.RequestBodyIdleTimeout,
			bodyRead:      liveCfg.RequestBodyReadTimeout,
			responseWrite: liveCfg.ResponseWriteTimeout,
		}
	}
	httpSrv := newHTTPServer(handler, cfg.ReadHeaderTimeout, cfg.IdleTimeout, int(cfg.RequestHeaderMaxBytes), deadlinePolicyFn, srvCtx)
	// Serve in a goroutine; main blocks on the shutdown signal so we can shut
	// down gracefully and close storage only after in-flight requests finish.

	// Rebuild & graceful restart (dashboard Restart button → /admin/restart).
	// The restarter owns the handoff choreography; see restart.go for the
	// zero-lost-requests guarantees.
	// Declared before the deps literal because the flush closure below fences
	// reloads through this restarter's handoff/resume state.
	var rst *restarter
	rst = newRestarter(&restartDeps{
		listener: ln,
		server:   httpSrv,
		cloneServer: func() *http.Server {
			// The clone is built on the failed-handoff resume path, which
			// can overlap a SIGHUP or admin reload repointing the live
			// config to a fresh object; the timeout reads share liveMu with
			// reloadConfig (the drainTimeout precedent below).
			liveMu.Lock()
			readHeaderTimeout, idleTimeout := liveCfg.ReadHeaderTimeout, liveCfg.IdleTimeout
			maxHeaderBytes := int(liveCfg.RequestHeaderMaxBytes)
			liveMu.Unlock()
			return newHTTPServer(handler, readHeaderTimeout, idleTimeout, maxHeaderBytes, deadlinePolicyFn, srvCtx)
		},
		closeFeeds: buf.CloseFeeds,
		flushStore: func(ctx context.Context) error {
			// The flush is the durability barrier: no config reload may
			// start or commit after it, or a provider-alias rename or
			// operator persistence could write the store after the child
			// is told the parent is quiescent. A successful handoff exits
			// this process with the fence held; a failed one releases it
			// when serving resumes.
			fenceReloadsForHandoff(rst)
			if proxySrv != nil {
				if err := proxySrv.FlushThrottles(ctx); err != nil {
					return fmt.Errorf("throttle flush: %w", err)
				}
			}
			if store == nil {
				return nil
			}
			// Store.Flush drains the write channel and does not take a
			// context; race it so the handoff bound still holds. A timed-out
			// flush leaves its goroutine writing, which is harmless because
			// the store stays open on the aborted handoff.
			flushed := make(chan error, 1)
			go func() { flushed <- store.Flush() }()
			select {
			case err := <-flushed:
				return err
			case <-ctx.Done():
				return fmt.Errorf("store flush: %w", ctx.Err())
			}
		},
		drainTimeout: func() time.Duration {
			liveMu.Lock()
			defer liveMu.Unlock()
			return liveCfg.RestartDrainTimeout
		},
		args:    os.Args[1:],
		pidFile: *pidFile,
		claimPluginDir: func() error {
			return plugins.ClaimDir(cfg.PluginDir)
		},
		releasePluginDir: func() error {
			return plugins.ReleaseDir(cfg.PluginDir)
		},
	})
	// Self-restart eligibility rides the boot payload, so a binary that can
	// never restart (a -trimpath build, no source tree, no go toolchain) does
	// not offer a control whose only possible outcome is a refusal. Wired here
	// because the restarter computes eligibility at construction; the provider
	// is read per bootstrap, never cached.
	agg.Restart = rst.EligibilitySnapshot
	mux.HandleFunc(string(mcp.RouteRestart), rst.handleRestart)

	// A handoff child refreshes the pid file it inherited (scripts/dev.sh
	// stays authoritative across UI-triggered restarts), then tells the
	// waiting parent it is fully booted - store open, totals scanned, ring
	// backfilled, holds restored - and is about to serve. The write goes
	// through the restarter's one owner so this boot write and the resume
	// rewrite cannot drift.
	rst.refreshPIDFile()
	signalReady()

	serveErr := make(chan error, 1)
	go func() { serveErr <- httpSrv.Serve(ln) }()

	sigc := make(chan os.Signal, 1)
	signal.Notify(sigc, os.Interrupt, syscall.SIGTERM, syscall.SIGHUP)

	// Loop so SIGHUP reloads config without exiting; SIGINT/SIGTERM break out to
	// a graceful shutdown. A serve error exits immediately (store drained first).
	var shutdownSig os.Signal
loop:
	for {
		select {
		case err := <-serveErr:
			if rst.committed() || (errors.Is(err, http.ErrServerClosed) && rst.servingServer() != httpSrv) {
				// A restart handoff closed the listener deliberately
				// (httpSrv.Shutdown inside the choreography). Serve returning
				// is expected - the handoff goroutine owns the shutdown
				// sequence (drain → flush → spawn → exit) and must not be
				// preempted by this loop exiting the process mid-handoff,
				// which would kill the very streams being drained.
				continue
			}
			if err != nil && !errors.Is(err, http.ErrServerClosed) {
				// A mid-life serve failure. fatalDrain is the one fatal exit
				// after the store exists, so the drain gets the same ordering
				// guarantee the signal path gives.
				fatalDrain("serve: %v", err)
			}
			// Serve returned cleanly without a signal (e.g. listener closed).
			// Drain the store before exiting so no buffered metrics are lost.
			drainStore()
			return
		case sig := <-sigc:
			if sig == syscall.SIGHUP {
				// Config reload: hot-apply the reloadable subset with zero
				// dropped requests; report any restart-required field changes.
				// reloadConfig failure branches own the failure log lines.
				// Never wait here: a restart handoff holds the reload fence
				// through its store flush, and SIGTERM/SIGINT must still reach
				// this loop. A skipped SIGHUP is logged, not queued.
				skipped, ran, err := tryReloadConfig()
				if !ran {
					logging.Printf("", "received SIGHUP while a config transaction holds the reload lock; reload skipped")
					continue
				}
				if err == nil && len(skipped) > 0 {
					logging.Printf("", "config reloaded; restart required for: %s", strings.Join(skipped, ", "))
				} else if err == nil {
					logging.Printf("", "config reloaded from %s", liveConfigPath)
				}
				continue
			}
			if handoffDone := rst.handoffDone(); handoffDone != nil {
				// A restart handoff owns the shutdown sequence (drain → flush
				// → handoff → exit). Racing it with a second shutdown would
				// abort the very streams the handoff is draining; wait it out
				// and keep looping if serving resumed.
				logging.Printf("", "received %v during restart handoff; the handoff owns shutdown", sig)
				<-handoffDone
				continue
			}
			shutdownSig = sig
			break loop
		}
	}
	logging.Printf("", "received %s, shutting down", shutdownSig)

	// Abort live streams first so Shutdown returns promptly instead of waiting
	// the full timeout for SSE connections that never finish on their own.
	stopServing()

	liveMu.Lock()
	shutdownTo := liveCfg.ShutdownTimeout
	liveMu.Unlock()
	ctx, cancel := context.WithTimeout(context.Background(), shutdownTo)
	defer cancel()
	if err := rst.drain(ctx); err != nil && !errors.Is(err, context.DeadlineExceeded) {
		// DeadlineExceeded is a benign outcome for streaming workloads (a
		// connection outlived the grace window); anything else is real.
		logging.Printf("", "shutdown: %v", err)
	}
	// In-flight requests have completed (or been aborted); safe to close the
	// store, which drains its write channel regardless of the HTTP outcome.
	drainStore()
}

func logDroppedConfigKeys(path string, skipped []string) {
	if len(skipped) == 0 {
		return
	}
	logging.Printf("", "config: dropped unknown keys or salvaged fail-closed keys from %s: %s", path, strings.Join(skipped, ", "))
}

// newTrustedProxiesResolver builds the operator gate's live read of
// operator_trusted_proxies: the same liveMu/liveCfg mechanism the restart
// drainTimeout closure uses, so a reload applies the new trust list to the
// next gated request without rebuilding the gate or restarting the process.
// The parse cache is keyed by the live config POINTER (a reload always
// publishes a fresh clone), so steady-state requests cost one lock and one
// comparison, and the returned slice is shared immutable - callers read it,
// never mutate it. Entries are validation-guaranteed parseable; a parse
// failure is still handled fail-closed (trust NOTHING until the next reload)
// and logged once per offending snapshot through the central logger.
func newTrustedProxiesResolver() func() []netip.Prefix {
	var cachedCfg *config.Config
	var cached []netip.Prefix
	return func() []netip.Prefix {
		liveMu.Lock()
		defer liveMu.Unlock()
		if liveCfg == cachedCfg {
			return cached
		}
		cachedCfg = liveCfg
		cached = nil
		if liveCfg == nil {
			return nil
		}
		prefixes := make([]netip.Prefix, 0, len(liveCfg.OperatorTrustedProxies))
		for _, entry := range liveCfg.OperatorTrustedProxies {
			prefix, err := config.ParseOperatorTrustedProxy(entry)
			if err != nil {
				logging.Printf("", "operator gate: operator_trusted_proxies entry does not parse; trusting no proxy until the next reload: %v", err)
				return nil
			}
			prefixes = append(prefixes, prefix)
		}
		cached = prefixes
		return cached
	}
}

// reloadStatus carries the outcome of the most recent configuration
// application: the boot-time dropped-keys scan or a reload through
// reloadConfig (the single choke point for SIGHUP, POST /admin/reload,
// config saves and backup restores). The log lines remain the history; this
// is the structured view /admin/config serves as the dashboard's
// last_reload section (the Settings sheet renders it as its last-apply
// row).
var reloadStatus = struct {
	mu              sync.Mutex
	at              time.Time
	ok              bool
	err             string
	droppedKeys     []string
	restartRequired []string
}{}

// recordReloadStatus stores one application outcome. dropped and restart are
// copied; nil normalizes to the empty JSON array at read time.
func recordReloadStatus(ok bool, errMsg string, dropped, restart []string) {
	reloadStatus.mu.Lock()
	defer reloadStatus.mu.Unlock()
	reloadStatus.at = time.Now()
	reloadStatus.ok = ok
	reloadStatus.err = errMsg
	reloadStatus.droppedKeys = append([]string(nil), dropped...)
	reloadStatus.restartRequired = append([]string(nil), restart...)
}

// lastReloadDoc renders the /admin/config last_reload section. It returns
// nil before the first application so the section is omitted, matching the
// other nil-guarded callback sections.
func lastReloadDoc() any {
	reloadStatus.mu.Lock()
	defer reloadStatus.mu.Unlock()
	if reloadStatus.at.IsZero() {
		return nil
	}
	dropped := reloadStatus.droppedKeys
	if dropped == nil {
		dropped = []string{}
	}
	restart := reloadStatus.restartRequired
	if restart == nil {
		restart = []string{}
	}
	return map[string]any{
		"ok":               reloadStatus.ok,
		"error":            reloadStatus.err,
		"dropped_keys":     dropped,
		"restart_required": restart,
		"at":               reloadStatus.at.UnixMilli(),
	}
}

// lastReloadDropped is the dropped-key half of lastReloadDoc for the
// /admin/reload response. The caller holds reloadMu, so this reads the outcome
// of the transaction it just committed, never a later one; a successful
// reload always reports an array (empty, never null).
func lastReloadDropped() []string {
	reloadStatus.mu.Lock()
	defer reloadStatus.mu.Unlock()
	return append([]string{}, reloadStatus.droppedKeys...)
}

// liveRulePackOrigins reads the merged live snapshot's rule-pack origins
// under liveMu, the one read owner shared by the Settings write-back guard
// and the plugin status document's three call sites. The snapshot is
// immutable after publication (a reload swaps the pointer, never the
// object), so the returned slice is safe to encode after the lock is
// released. A reload re-merges packs, so a boot-only read would go stale.
func liveRulePackOrigins() []config.RulePackOrigin {
	liveMu.Lock()
	defer liveMu.Unlock()
	return liveCfg.RulePackOrigins
}

// adminConfigHandler wires the /admin/config handler. Boot and the reload
// status tests share this one constructor so the ReloadStatus wiring
// cannot silently drift out of main.
func adminConfigHandler() *config.Handler {
	ov := map[string]string{}
	if liveListenOverride != "" {
		ov["listen"] = liveListenOverride
	}
	if liveDBOverride != "" {
		ov["db_path"] = liveDBOverride
	}
	if livePluginDirOverride != "" {
		ov["plugin_dir"] = livePluginDirOverride
	}
	return &config.Handler{
		Path:    liveConfigPath,
		Startup: bootCfg,
		Effective: func() *config.Config {
			liveMu.Lock()
			defer liveMu.Unlock()
			return liveCfg.Clone()
		},
		Overrides: ov,
		// RulePacks reports the live snapshot's pack origins so the Settings
		// write-back guard keeps pack-contributed keys out of the persisted
		// file. The shared liveRulePackOrigins owner reads under liveMu; an
		// empty set answers nil so serveGet keeps its empty-array default.
		RulePacks: func() any {
			origins := liveRulePackOrigins()
			if len(origins) == 0 {
				return nil
			}
			return origins
		},
		// Settings POST holds Handler.mu then reloadMu (Serialize), so its
		// read/validate/write/reload cannot interleave with a backup restore
		// (which holds reloadMu alone) or another reload trigger. Persist is
		// the locked variant because this handler already holds reloadMu. A
		// restore's transaction spans its whole upload, so a save answers 409
		// instead of blocking on it.
		Serialize: func() (func(), bool) {
			return lockReloadTransaction()
		},
		Persist:      reloadConfigLocked,
		Backup:       backupStatus,
		ReloadStatus: lastReloadDoc,
	}
}

// reloadHandler wires POST /admin/reload: the HTTP choke point over
// reloadConfig (the shared application path SIGHUP, Settings saves and
// backup restores also use). Boot and the endpoint-shape test share this
// one constructor so the response contract cannot silently drift out of
// main (the adminConfigHandler precedent). The success log names
// liveConfigPath - the boot flag value it was seeded from - because the
// flag pointer is main-local; the two are equal for the process lifetime.
func reloadHandler() http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if refusal := rejectUnless(w, r, http.MethodPost); refusal != "" {
			return
		}
		w.Header().Set("Content-Type", "application/json")
		skipped, dropped, busy, err := reloadConfigWithDropped()
		if busy {
			adminjson.WriteError(w, http.StatusConflict, "a restore is running; retry the reload when it finishes")
			return
		}
		if err != nil {
			adminjson.WriteError(w, http.StatusBadRequest, err.Error())
			return
		}
		logging.Printf("", "config reloaded from %s (restart-required fields skipped: %s)", liveConfigPath, strings.Join(skipped, ","))
		enc, _ := json.Marshal(map[string]any{"ok": true, "restart_required": skipped, "dropped_keys": dropped})
		w.Write(enc)
	}
}

// applyCLIOverrides applies the startup flags that beat the file, then
// validates the effective document. The loader already validated the file
// before these overrides, so an override that is only invalid on its own would
// otherwise reach the listener or the store unchecked. This is the one function
// that applies the overrides, so no call site can forget the revalidation.
func applyCLIOverrides(cfg *config.Config) error {
	if liveListenOverride != "" {
		cfg.Listen = liveListenOverride
	}
	switch liveDBOverride {
	case "":
		// keep config value
	case "none":
		cfg.DBPath = "" // in-memory only
	default:
		cfg.DBPath = liveDBOverride
	}
	if livePluginDirOverride != "" {
		cfg.PluginDir = livePluginDirOverride
	}
	return cfg.Validate()
}

// reloadConfig re-reads the config file and hot-applies the reloadable subset
// to the running proxy with zero dropped requests. It returns the list of
// startup-bound fields that changed (listen, storage write pipeline, Open/AggAPI
// query timeout, HTTP server timeouts, history size, the plugin platform keys):
// those consumers stay at boot values, and ForceStartupBound keeps the published
// snapshot at the same boot values so the effective document reports the policy
// the process actually runs (M1). The persisted changes are reported as
// restart_required; next-boot consumers (backup staging and status) read the
// persisted document, not the running snapshot. The live cfg pointer is
// repointed to a fresh clone so a second reload diffs against the latest
// snapshot.
//
// reloadMu serializes reload transactions. A caller that must keep its own
// config read, write, reload and rollback in one transaction with every other
// reload trigger (backup restore) holds reloadMu and calls reloadConfigLocked.
func reloadConfig() ([]string, error) {
	reloadMu.Lock()
	defer reloadMu.Unlock()
	return reloadConfigLocked()
}

// reloadConfigWithDropped is the /admin/reload transaction: reloadConfig's
// lock plus the dropped-key report read while that lock is still held, so a
// concurrent reload cannot swap the status slot between the apply and the
// response. dropped_keys names only unknown/obsolete debris (invalid values
// fail the reload); it is never silently omitted from a success response.
// busy reports a restore holding the lock: its transaction can span a whole
// streaming upload, so the caller refuses instead of blocking on it.
func reloadConfigWithDropped() (skipped, dropped []string, busy bool, err error) {
	unlock, busy := lockReloadTransaction()
	if busy {
		return nil, nil, true, nil
	}
	defer unlock()
	skipped, err = reloadConfigLocked()
	return skipped, lastReloadDropped(), false, err
}

// lockRestoreTransaction serializes one restore against every other config
// transaction and marks the transaction as restore-owned until the returned
// unlock runs. A restore holds the lock across a streaming upload and a
// database-sized stage, so save and reload refuse during that window instead of
// waiting for it.
func lockRestoreTransaction() (unlock func()) {
	restoreHolders.Add(1)
	reloadMu.Lock()
	return func() {
		reloadMu.Unlock()
		restoreHolders.Add(-1)
	}
}

// lockReloadTransaction takes reloadMu for an operator save or reload. A
// restore owning or queued for it answers busy instead of blocking; any other
// holder (a reload, a handoff fence) is waited for as before. The count is
// raised before the restore takes the lock, so a failed attempt observes it,
// and it spans a queued second restore rather than only the holder.
func lockReloadTransaction() (unlock func(), busy bool) {
	if reloadMu.TryLock() {
		return reloadMu.Unlock, false
	}
	if restoreHolders.Load() > 0 {
		return nil, true
	}
	reloadMu.Lock()
	return reloadMu.Unlock, false
}

// tryReloadConfig is the signal-loop variant of reloadConfig. It never waits
// for the reload lock: a restart handoff holds it from the store-flush
// barrier until the handoff resolves, and a Settings save or backup restore
// may hold it for its own transaction. Signaling that it did not run lets the
// signal loop keep serving SIGTERM/SIGINT instead of blocking here.
func tryReloadConfig() (skipped []string, ran bool, err error) {
	if !reloadMu.TryLock() {
		return nil, false, nil
	}
	defer reloadMu.Unlock()
	skipped, err = reloadConfigLocked()
	return skipped, true, err
}

// fenceReloadsForHandoff takes the reload lock at the restart handoff's store
// flush barrier and holds it until the handoff resolves. A successful handoff
// exits the process with the lock held (nothing else can mutate after the
// child opens the database). A failed handoff closes the restarter's resume
// fence, and this watcher releases the lock so the resumed process can reload
// normally. Must be called only after the restart commit point, where
// handoffDone is non-nil.
func fenceReloadsForHandoff(rs *restarter) {
	reloadMu.Lock()
	done := rs.handoffDone()
	if done == nil {
		// Defensive: not inside a committed handoff, so there is no resume
		// fence to wait on and holding the lock would deadlock the process.
		reloadMu.Unlock()
		return
	}
	go func() {
		<-done
		reloadMu.Unlock()
	}()
}

// reloadConfigLocked is reloadConfig for a caller that already holds reloadMu.
// The caller must not take reloadMu again; see applyRestoreConfig.
func reloadConfigLocked() ([]string, error) {
	// Never hold the reader lock across file I/O or the history-wide
	// provider-alias rewrite: dashboard bootstrap, backup status, the restart
	// watch and shutdown read liveMu and must not stall behind an operator
	// reload.
	liveMu.Lock()
	current, store, srv, buf := liveCfg, liveStore, liveProxy, liveBuf
	liveMu.Unlock()
	fresh, dropped, err := config.LoadFileStrict(liveConfigPath)
	if err != nil {
		// last_reload is a mutable single slot; the process log is the
		// history, so every failure leaves exactly one record regardless
		// of the trigger (SIGHUP, POST /admin/reload, Settings save,
		// backup restore - they all funnel through here).
		logging.Printf("", "config reload failed (keeping current): %v", err)
		recordReloadStatus(false, err.Error(), nil, nil)
		return nil, err
	}
	logDroppedConfigKeys(liveConfigPath, dropped)
	if err := applyCLIOverrides(fresh); err != nil {
		logging.Printf("", "config reload failed (keeping current): %v", err)
		recordReloadStatus(false, err.Error(), dropped, nil)
		return nil, err
	}
	// Compute which startup-bound fields changed (these can't move on a live
	// process) so we can report them as restart-required. Schema().HotReload
	// is the single source of that classification. The diff runs against the
	// LOADED FILE before the boot-bound keys are forced back to boot values
	// below: a persisted boot-bound change must surface as restart_required
	// even though the live snapshot keeps the boot value (R1-15).
	skipped := config.StartupBoundChanges(bootCfg, fresh)
	// Rule packs re-merge on every reload under the boot-loaded trust
	// verifier. Every boot-bound key is forced to its boot value first, so
	// neither a pack nor a file edit can move the subsystem's boot shape on
	// a live process, and the effective document reports the policy the
	// process actually enforces (M1: plugin_trust_file included, so a
	// persisted trust change cannot publish a state the boot verifier does
	// not match). The merged snapshot carries RulePackOrigins for the
	// Settings write-back guard. A failed merge keeps the current config.
	packCfg := fresh.Clone()
	if err := config.ForceStartupBound(packCfg, bootCfg); err != nil {
		err = fmt.Errorf("boot-bound config: %w", err)
		logging.Printf("", "config reload failed (keeping current): %v", err)
		recordReloadStatus(false, err.Error(), dropped, nil)
		return nil, err
	}
	fresh, _, err = config.ApplyRulePacks(packCfg, livePluginTrust.RulePackVerifier(packCfg.PluginDir))
	if err != nil {
		err = fmt.Errorf("rule packs: %w", err)
		logging.Printf("", "config reload failed (keeping current): %v", err)
		recordReloadStatus(false, err.Error(), dropped, nil)
		return nil, err
	}
	// A changed provider_aliases map rewrites stored history through the
	// single-conn write pool (same serialization a filtered Clear relies
	// on). Run before the snapshot swap so a failed rename keeps the
	// running config. Records already in the in-memory ring keep their old
	// label until they age out or the process restarts; new requests
	// re-key immediately.
	if store != nil && !maps.Equal(current.ProviderAliases, fresh.ProviderAliases) {
		if _, err := store.RenameProviders(context.Background(), fresh.ProviderAliases); err != nil {
			err = fmt.Errorf("provider_aliases: %w", err)
			logging.Printf("", "config reload failed (keeping current): %v", err)
			recordReloadStatus(false, err.Error(), dropped, nil)
			return nil, err
		}
	}
	// Hot-apply the reloadable subset under the reader lock. The proxy swaps
	// its config snapshot and upstream transport atomically; in-flight requests
	// are unaffected, and the effective-config/model-canon readers never observe
	// a half-applied transaction. Everything held here is in-memory.
	liveMu.Lock()
	srv.Reload(fresh.Clone())
	// The full-snapshot cap derives from dash_log_rows (hot-reloadable) -
	// re-apply it so the boot-time bound can't drift from the live value.
	// The helper gates on durable storage exactly like boot: an
	// in-memory-only instance must stay unlimited (the ring is all
	// history; the paging fallback is dead without a store).
	applySnapshotLimit(buf, store, fresh.DashLogRows)
	liveCfg = fresh.Clone()
	liveMu.Unlock()
	// Keep the shared cfg in sync so the next reload diffs against the
	// latest. Publish a NEW object, never a whole-struct write through the
	// boot pointer: the object proxy.New captured is the immutable boot
	// snapshot every in-flight request reads unlocked, so an in-place write
	// races those readers (round-5 regression, pinned under -race in
	// tests/_go/cmd/proxy/reload_race.go). This clone is a separate object
	// from the one Reload received, so the server's snapshot and the live
	// config never alias each other's mutable future; with the swap the
	// boot object is never written again, as immutable as every later
	// snapshot.
	recordReloadStatus(true, "", dropped, skipped)
	return skipped, nil
}

// applySnapshotLimit is the one owner of the full-snapshot cap wiring, shared
// by boot and reload (dash_log_rows hot-reloads, so the bound is re-applied
// on every reload). Full live snapshots are capped to the newest
// BootRingCapMul × dashLogRows window only when durable storage backs the
// ring: a cursor-less client then needs just the first log pages, and older
// rows page from the store via /metrics/agg/log. With the store off, the
// ring is all history and that paging fallback is dead - capping would
// strand older rows until process restart (a silent miss of exactly the
// class the cursor protocol forbids) - so the limit stays unlimited.
func applySnapshotLimit(buf *metrics.Buffer, store *storage.Store, dashLogRows int) {
	if buf == nil {
		return
	}
	if store == nil {
		buf.SetSnapshotLimit(0)
		return
	}
	buf.SetSnapshotLimit(web.BootRingCapMul * dashLogRows)
}
