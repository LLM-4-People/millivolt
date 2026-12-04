package main

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"strings"

	"github.com/LLM-4-People/millivolt/internal/adminjson"
	"github.com/LLM-4-People/millivolt/internal/config"
	"github.com/LLM-4-People/millivolt/internal/logging"
	"github.com/LLM-4-People/millivolt/internal/plugins"
)

// Plugin admin bounds. The upload caps reference the archive owner so the
// read gate and the upload gate cannot drift apart (R1-29); the multipart
// overhead is the named allowance for boundaries, headers and the form
// envelope around one archive.
const (
	pluginActionBodyCap     = 4096
	pluginMultipartOverhead = 1 << 20
	pluginUploadBodyCap     = plugins.MaxPackageArchiveBytes + pluginMultipartOverhead
	pluginFormFileCap       = plugins.MaxPackageArchiveBytes
	maxInboxEntries         = 16
)

var errInvalidUpload = plugins.NewRefusal(errors.New("invalid plugin upload"))

// pluginMutationStatus maps a plugin mutator error to its HTTP status, the one
// classification every plugin admin arm shares: a typed domain refusal is the
// client's to fix (400); a commit/storage fault or an unrecognized operational
// cause is the server's (500). commitFailure marks commit-stage faults with
// plugins.CommitError; raw storage errors (a lock read, a bounded archive read,
// an atomic write) carry a filesystem or syscall cause. Domain owners mark
// request/policy refusals with plugins.RefusalError, so an unknown error can
// never inherit 400. Post-commit cleanup warnings ride the success report,
// never this error path, so they cannot become 500s.
func pluginMutationStatus(err error) int {
	var commitErr *plugins.CommitError
	if errors.As(err, &commitErr) {
		return http.StatusInternalServerError
	}
	var pathErr *fs.PathError
	var linkErr *os.LinkError
	var sysErr *os.SyscallError
	if errors.As(err, &pathErr) || errors.As(err, &linkErr) || errors.As(err, &sysErr) {
		return http.StatusInternalServerError
	}
	var refusalErr *plugins.RefusalError
	if errors.As(err, &refusalErr) {
		return http.StatusBadRequest
	}
	return http.StatusInternalServerError
}

// Plugin transport guards: one named refusal per gate fact, shared by every
// route that enforces it, so the condition, status and message cannot drift
// between handlers (B11). Each guard reports whether the request may proceed.
const (
	pluginStorageUnconfiguredMsg = "plugin_dir and plugin_lock_file must be configured"
	pluginDownloadsDisabledMsg   = "plugin downloads are disabled"
	// pluginDisabledMsg is the one refusal for every plugin mutation on a
	// disabled platform: the enable switch is boot-bound, so the operator must
	// enable plugins and restart. One constant answers every mutation pattern
	// through the registration gate (H3).
	pluginDisabledMsg = "plugins are disabled; enable and restart"
)

// pluginDisabledHandler refuses one plugin mutation on a disabled platform
// with the one constant and one audit line naming the requested route. It
// reads no body and touches no storage: the registration gate maps every
// mutation pattern here before any handler precondition runs, so unconfigured
// storage cannot answer 400 while disabled (H3).
var pluginDisabledHandler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
	auditLog("plugin_disabled", "route", r.URL.Path, "outcome", "refused", "reason", pluginDisabledMsg)
	adminjson.WriteErrorJSON(w, http.StatusForbidden, pluginDisabledMsg)
})

// pluginDisabledStatusHandler answers GET /admin/plugins with the disabled
// status document while the platform is off, so the dashboard can render the
// off state; every other method is a mutation attempt and takes the one
// uniform refusal.
func pluginDisabledStatusHandler(runtime *plugins.Runtime, cfg *config.Config, delivery *pluginDelivery, trust *plugins.Trust, rulePacks func() []config.RulePackOrigin) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("Cache-Control", "no-store")
			writePluginsJSON(w, pluginStatusDocument(runtime, cfg, delivery, trust, rulePacks))
			return
		}
		pluginDisabledHandler.ServeHTTP(w, r)
	})
}

// registerPluginAdminRoutes is the one owner of the plugin admin route table:
// every plugin route is registered here exactly once, and a new route must
// choose a branch. Enabled, the handlers are the boot-loaded runtime's
// management surface. Disabled, GET /admin/plugins still answers the disabled
// status document and every mutation pattern maps to pluginDisabledHandler
// before requirePluginStorage or any body decode (H3). rulePacks reads the
// live snapshot's pack origins for the status document (M7); nil omits them.
func registerPluginAdminRoutes(mux *http.ServeMux, runtime *plugins.Runtime, cfg *config.Config, delivery *pluginDelivery, trust *plugins.Trust, source plugins.SourceFetcher, rulePacks func() []config.RulePackOrigin) {
	if cfg.PluginsEnabled {
		mux.Handle("/admin/plugins", handlePlugins(runtime, cfg, delivery, trust, rulePacks))
		mux.Handle("/admin/plugins/install", handlePluginInstall(cfg, trust, source))
		mux.Handle("/admin/plugins/uninstall", handlePluginUninstall(cfg))
		mux.Handle("/admin/plugins/updates/check", handlePluginUpdatesCheck(cfg, trust, source))
		mux.Handle("/admin/plugins/update", handlePluginUpdate(runtime, cfg, trust, source))
		mux.Handle("/admin/plugins/rollback", handlePluginRollback(runtime, cfg, trust))
		return
	}
	mux.Handle("/admin/plugins", pluginDisabledStatusHandler(runtime, cfg, delivery, trust, rulePacks))
	for _, pattern := range []string{
		"/admin/plugins/install",
		"/admin/plugins/uninstall",
		"/admin/plugins/updates/check",
		"/admin/plugins/update",
		"/admin/plugins/rollback",
	} {
		mux.Handle(pattern, pluginDisabledHandler)
	}
}

// refusePluginRequest is the one owner of a transport-level plugin refusal:
// it writes the audit line and the JSON error in one call, so every refused
// request shape is as visible as a commit. The reason is always one of the
// static messages named at the call site, never request bytes.
func refusePluginRequest(w http.ResponseWriter, route string, status int, message string) {
	auditLog(route, "outcome", "refused", "reason", message)
	adminjson.WriteErrorJSON(w, status, message)
}

// requirePluginStorage and requirePluginDownloads are the two shared plugin
// precondition guards. Each takes its route's audit action name so the
// refusal is written here once, not at every call site.
func requirePluginStorage(w http.ResponseWriter, cfg *config.Config, route string) bool {
	if cfg.PluginDir == "" || cfg.PluginLockFile == "" {
		refusePluginRequest(w, route, http.StatusBadRequest, pluginStorageUnconfiguredMsg)
		return false
	}
	return true
}

func requirePluginDownloads(w http.ResponseWriter, cfg *config.Config, route string) bool {
	if !cfg.PluginDownloadsEnabled {
		refusePluginRequest(w, route, http.StatusForbidden, pluginDownloadsDisabledMsg)
		return false
	}
	return true
}

type inboxFailure struct {
	File  string `json:"file"`
	Error string `json:"error"`
}

type inboxInstallReport struct {
	Scanned         int                     `json:"scanned"`
	Installed       []plugins.InstallReport `json:"installed"`
	Failed          []inboxFailure          `json:"failed,omitempty"`
	RestartRequired bool                    `json:"restart_required"`
}

// pluginStatusDoc is the management view. It carries no credential material:
// the credential file path is configuration, never a token. Installs is the
// committed install set projected against the boot-loaded modules, with the
// server-authoritative restart-pending fact beside it (H4); InstallsError
// names a real lock read/parse failure only - a missing lock document is
// empty committed state, never an error.
type pluginStatusDoc struct {
	Status         plugins.Status          `json:"status"`
	Config         pluginConfig            `json:"config"`
	Delivery       *pluginDeliveryStatus   `json:"delivery,omitempty"`
	Installs       []plugins.InstallStatus `json:"installs"`
	RestartPending bool                    `json:"restart_pending"`
	InstallsError  string                  `json:"installs_error,omitempty"`
	// Revision is the document's slow-content revision (sha256-hex, the
	// observer-revision shape): the bootstrap echo gate compares against it
	// and omits only the descriptors on a match. It covers the runtime's slow
	// counter, the config facts and the committed install projection - never
	// the descriptor bytes (F16).
	Revision string `json:"revision"`
}

// pluginDeliveryStatus surfaces the async fan-out's bounded queue and its
// counted drop total. A send landing after the final shutdown sweep is neither
// delivered nor counted; within that counted window, queue-full loss is visible
// to the operator instead of silent (R1-4).
type pluginDeliveryStatus struct {
	QueueCapacity int    `json:"queue_capacity"`
	Dropped       uint64 `json:"dropped"`
}

// pluginStatusDocument builds the one plugin management document shared by
// GET /admin/plugins and the bootstrap Plugins section. A nil runtime answers
// the disabled, empty status; a nil delivery omits the delivery section. The
// trust store is the boot-loaded policy the install and check handlers gate
// on, so the document's availability facts come from the same owner.
// rulePacks reads the LIVE merged snapshot's pack origins (a reload re-merges
// packs, so a boot-only read would go stale); nil means no pack facts. The
// committed install set is read once per request, and only while the platform
// is enabled: a disabled platform opens no plugin document (H3).
func pluginStatusDocument(runtime *plugins.Runtime, cfg *config.Config, delivery *pluginDelivery, trust *plugins.Trust, rulePacks func() []config.RulePackOrigin) pluginStatusDoc {
	// The slow counter is read BEFORE the status snapshot: a guest publication
	// stores its output before bumping the counter, so a snapshot taken after
	// this read sees every publication the counter includes (Go's sequentially
	// consistent atomics). The reverse interleaving answers one stale-revision
	// tick and self-heals on the next; a fresh revision riding stale descriptors
	// would strand the client's retained panels instead (F16).
	slowRev := runtime.SlowRevision()
	doc := pluginStatusDoc{
		Status:   runtime.Status(),
		Config:   pluginConfigFrom(cfg, trust),
		Installs: []plugins.InstallStatus{},
	}
	if rulePacks != nil {
		doc.Config.RulePacks = rulePacks()
	}
	if doc.Config.RulePacks == nil {
		doc.Config.RulePacks = []config.RulePackOrigin{}
	}
	if cfg.PluginsEnabled {
		locks, err := plugins.LoadLocks(cfg.PluginLockFile)
		if err != nil {
			doc.InstallsError = err.Error()
		} else {
			doc.Installs, doc.RestartPending = plugins.InstallStatuses(doc.Status, locks)
		}
	}
	if delivery != nil {
		doc.Delivery = &pluginDeliveryStatus{
			QueueCapacity: pluginEventQueueCap,
			Dropped:       delivery.dropped(),
		}
	}
	doc.Revision = pluginDocRevision(slowRev, doc)
	return doc
}

// pluginDocRevision composes the document's content revision: the identity
// marshal -> sha256 -> hex discipline the model observer owns
// (aggregate_observer.go), applied to the slow facts. The install projection
// witnesses EVERY mutator (install, uninstall, update, rollback, pin, recovery,
// boot adoption): each persists through Locks.Save and the builder re-reads the
// lock per request, so no second counter exists to forget. The config facts are
// boot-bound and the rule-pack origins read the live snapshot (a reload
// re-merges packs). Descriptors are never hashed: guest output bumps the slow
// counter. The identity is bounded-small (config plus the install set), so the
// per-tick revision costs a few hundred bytes of marshal, never the 1.3 MB
// descriptor document. The identity carries only plain data structs, so
// marshaling cannot fail (the modelCanonIdentity contract).
func pluginDocRevision(slowRev uint64, doc pluginStatusDoc) string {
	identity, _ := json.Marshal(struct {
		SlowRev        uint64                  `json:"slow_rev"`
		Config         pluginConfig            `json:"config"`
		Installs       []plugins.InstallStatus `json:"installs"`
		RestartPending bool                    `json:"restart_pending"`
		InstallsError  string                  `json:"installs_error"`
	}{slowRev, doc.Config, doc.Installs, doc.RestartPending, doc.InstallsError})
	sum := sha256.Sum256(identity)
	return hex.EncodeToString(sum[:])
}

// pluginBootstrapDocument serves the bootstrap Plugins section: the full
// management document, omitting ONLY the descriptors when the client's echoed
// plugins_rev matches the current revision (F16). The client merges its
// retained descriptors by reference on a match, so an unchanged tick carries
// no descriptor bytes. An absent or stale echo answers the full document - the
// safe direction. The admin GETs and the embedded seed pass no echo and always
// answer full; the comparison lives here, at the one bootstrap call site, so
// the document builder stays the full-document owner.
func pluginBootstrapDocument(pluginsRev string, runtime *plugins.Runtime, cfg *config.Config, delivery *pluginDelivery, trust *plugins.Trust, rulePacks func() []config.RulePackOrigin) pluginStatusDoc {
	doc := pluginStatusDocument(runtime, cfg, delivery, trust, rulePacks)
	if pluginsRev != "" && pluginsRev == doc.Revision {
		doc.Status.Descriptors = nil
	}
	return doc
}

type pluginConfig struct {
	Enabled         bool   `json:"enabled"`
	Dir             string `json:"dir"`
	CredentialsFile string `json:"credentials_file"`
	TrustFile       string `json:"trust_file"`
	// TrustConfigured is the boot-loaded trust policy's Configured() fact,
	// the same gate the remote check handler enforces; the dashboard mirrors
	// it instead of inferring configured-ness from the path (R2-C18).
	TrustConfigured bool   `json:"trust_configured"`
	LockFile        string `json:"lock_file"`
	InboxDir        string `json:"inbox_dir"`
	// InboxCap is the inbox scan's bulk bound (maxInboxEntries), delivered as
	// a read-only server fact so the install dialog copy reads the same owner
	// the scan gate enforces (V-FN2). It is an internal constant, not a
	// tunable config key.
	InboxCap  int  `json:"inbox_cap"`
	Downloads bool `json:"downloads_enabled"`
	// RulePacks are the live merged snapshot's pack origins: which packs
	// contributed which keys. The summary renders the platform switch and
	// the pack count from these facts, so a pack-only deployment (enabled,
	// zero modules) never reads as "disabled" (M7).
	RulePacks []config.RulePackOrigin `json:"rule_packs"`
}

// handlePlugins serves GET /admin/plugins and POST /admin/plugins with
// action=verify or action=pin. Both actions are GLOBAL: verify re-reads every
// module in the plugin directory and pin records every module's digest; the
// response reports every module, never one row. Enabling and disabling remain
// boot-time config changes; there is no route that pretends to hot-swap a
// WASM module. The registration gate installs this handler only while the
// platform is enabled; the disabled branch answers the status document and
// refuses every mutation uniformly (H3).
func handlePlugins(runtime *plugins.Runtime, cfg *config.Config, delivery *pluginDelivery, trust *plugins.Trust, rulePacks func() []config.RulePackOrigin) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Cache-Control", "no-store")
		switch r.Method {
		case http.MethodGet:
			writePluginsJSON(w, pluginStatusDocument(runtime, cfg, delivery, trust, rulePacks))
		case http.MethodPost:
			r.Body = http.MaxBytesReader(w, r.Body, pluginActionBodyCap)
			var request struct {
				Action string `json:"action"`
			}
			if err := adminjson.Decode(w, r, &request); err != nil {
				refusePluginRequest(w, "plugin_manage", http.StatusBadRequest, "invalid plugin request")
				return
			}
			switch request.Action {
			case "verify":
				report, err := runtime.Verify(r.Context(), cfg.PluginDir)
				if err != nil {
					auditLog("plugin_verify", "outcome", "error", "reason", err.Error())
					adminjson.WriteErrorJSON(w, pluginMutationStatus(err), err.Error())
					return
				}
				auditLog("plugin_verify", "outcome", "ok", "modules", len(report.Modules), "all_ok", report.OK)
				writePluginsJSON(w, report)
			case "pin":
				if cfg.PluginLockFile == "" {
					refusePluginRequest(w, "plugin_manage", http.StatusBadRequest, "plugin_lock_file is not configured")
					return
				}
				pinned, err := runtime.Pin(cfg.PluginDir, cfg.PluginLockFile)
				if err != nil {
					auditLog("plugin_pin", "outcome", "error", "reason", err.Error())
					adminjson.WriteErrorJSON(w, pluginMutationStatus(err), err.Error())
					return
				}
				auditLog("plugin_pin", "outcome", "ok", "pinned", len(pinned))
				// The pin report carries the same restart fact as every other
				// mutator: the running process keeps its loaded pins, so applying
				// the new pin file always takes a restart. The dashboard consumes
				// this field instead of hardcoding the restart truth (F18b).
				writePluginsJSON(w, struct {
					Pinned          []string `json:"pinned"`
					RestartRequired bool     `json:"restart_required"`
				}{Pinned: pinned, RestartRequired: true})
			default:
				refusePluginRequest(w, "plugin_manage", http.StatusBadRequest, "action must be verify or pin")
			}
		default:
			w.Header().Set("Allow", "GET, POST")
			adminjson.WriteErrorJSON(w, http.StatusMethodNotAllowed, "GET or POST")
			auditLog("plugin_manage", "outcome", "refused", "reason", "GET, POST only (request was "+r.Method+")")
		}
	})
}

// handlePluginInstall accepts one multipart upload, one bounded JSON source
// reference, or action=install_inbox. All three use the core installer. The
// trust store is the boot-loaded policy: trust file changes are boot-bound.
func handlePluginInstall(cfg *config.Config, trust *plugins.Trust, source plugins.SourceFetcher) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		if refusal := rejectUnlessJSON(w, r, http.MethodPost); refusal != "" {
			auditLog("plugin_install", "outcome", "refused", "reason", refusal)
			return
		}
		if !requirePluginStorage(w, cfg, "plugin_install") {
			return
		}
		if strings.HasPrefix(r.Header.Get("Content-Type"), "multipart/form-data") {
			r.Body = http.MaxBytesReader(w, r.Body, pluginUploadBodyCap)
			report, err := installUploadedPlugin(r, cfg, trust)
			if err != nil {
				auditLog("plugin_install", "source", "upload", "outcome", "refused", "reason", err.Error())
				adminjson.WriteErrorJSON(w, pluginMutationStatus(err), err.Error())
				return
			}
			auditLog("plugin_install", "id", report.ID, "version", report.Version, "source", "upload", "outcome", "ok")
			writePluginsJSON(w, report)
			return
		}

		r.Body = http.MaxBytesReader(w, r.Body, pluginActionBodyCap)
		var request struct {
			Source string `json:"source"`
			Action string `json:"action"`
		}
		if err := adminjson.Decode(w, r, &request); err != nil {
			refusePluginRequest(w, "plugin_install", http.StatusBadRequest, "invalid plugin request")
			return
		}
		if request.Action == "install_inbox" {
			if request.Source != "" {
				refusePluginRequest(w, "plugin_install", http.StatusBadRequest, "source and action are mutually exclusive")
				return
			}
			report, err := scanPluginInbox(cfg, trust)
			if err != nil {
				auditLog("plugin_install_inbox", "outcome", "error", "reason", err.Error())
				adminjson.WriteErrorJSON(w, pluginMutationStatus(err), err.Error())
				return
			}
			auditLog("plugin_install_inbox", "outcome", "ok", "scanned", report.Scanned,
				"installed", len(report.Installed), "failed", len(report.Failed))
			writePluginsJSON(w, report)
			return
		}
		if request.Action != "" {
			refusePluginRequest(w, "plugin_install", http.StatusBadRequest, "unknown plugin action")
			return
		}
		if request.Source == "" {
			refusePluginRequest(w, "plugin_install", http.StatusBadRequest, "source is required")
			return
		}
		if !requirePluginDownloads(w, cfg, "plugin_install") {
			return
		}
		report, err := plugins.InstallSource(r.Context(), request.Source, cfg.PluginDir, cfg.PluginLockFile, trust, source)
		if err != nil {
			// The raw source is never logged: a refused reference can carry
			// userinfo, and the refusal reason is a static class.
			auditLog("plugin_install", "source", "remote", "outcome", "refused", "reason", err.Error())
			adminjson.WriteErrorJSON(w, pluginMutationStatus(err), err.Error())
			return
		}
		auditLog("plugin_install", "id", report.ID, "version", report.Version, "source", "remote", "outcome", "ok")
		writePluginsJSON(w, report)
	})
}

// scanPluginInbox installs regular .mvplugin files from the configured inbox.
// A committed install consumes its inbox file right after the ok-audit
// receipt, so a rescan reports no new work instead of already-installed
// failures and the entry cap never accumulates consumed archives (M11).
// Invalid files remain in place and are reported; symlinks are never followed.
// Every file outcome gets one audit line, so a refused install is as visible
// as a committed one.
func scanPluginInbox(cfg *config.Config, trust *plugins.Trust) (inboxInstallReport, error) {
	report := inboxInstallReport{Installed: []plugins.InstallReport{}}
	if cfg.PluginInboxDir == "" {
		return report, plugins.NewRefusal(fmt.Errorf("plugin_inbox_dir is not configured"))
	}
	if err := plugins.RequirePlainDir(cfg.PluginInboxDir); err != nil {
		return report, err
	}
	dir, err := os.Open(cfg.PluginInboxDir)
	if err != nil {
		return report, err
	}
	defer dir.Close()
	names, err := dir.Readdirnames(maxInboxEntries + 1)
	if err != nil && err != io.EOF {
		return report, err
	}
	if len(names) > maxInboxEntries {
		return report, plugins.NewRefusal(fmt.Errorf("plugin inbox has more than %d entries", maxInboxEntries))
	}
	for _, name := range names {
		if !strings.HasSuffix(name, plugins.PackageArchiveSuffix) {
			continue
		}
		report.Scanned++
		if name != filepath.Base(name) || strings.ContainsAny(name, `/\\`) || name == "." || name == ".." {
			report.Failed = append(report.Failed, inboxFailure{File: name, Error: "invalid filename"})
			auditLog("plugin_install", "file", name, "source", "inbox", "outcome", "refused", "reason", "invalid filename")
			continue
		}
		path := filepath.Join(cfg.PluginInboxDir, name)
		info, err := os.Lstat(path)
		if err != nil {
			report.Failed = append(report.Failed, inboxFailure{File: name, Error: err.Error()})
			auditLog("plugin_install", "file", name, "source", "inbox", "outcome", "refused", "reason", err.Error())
			continue
		}
		if !plugins.IsRegularFileInfo(info) {
			report.Failed = append(report.Failed, inboxFailure{File: name, Error: "not a regular file"})
			auditLog("plugin_install", "file", name, "source", "inbox", "outcome", "refused", "reason", "not a regular file")
			continue
		}
		installed, err := plugins.InstallFile(path, cfg.PluginDir, cfg.PluginLockFile, trust, true)
		if err != nil {
			report.Failed = append(report.Failed, inboxFailure{File: name, Error: err.Error()})
			auditLog("plugin_install", "file", name, "source", "inbox", "outcome", "refused", "reason", err.Error())
			continue
		}
		report.Installed = append(report.Installed, installed)
		auditLog("plugin_install", "id", installed.ID, "version", installed.Version, "file", name, "source", "inbox", "outcome", "ok")
		// Post-commit consumption, audit-first: the receipt above is the
		// durable record, so the inbox file goes right after it. A failed
		// removal is a logged warning, never a mutation error (the shared
		// post-commit cleanup policy, R1-35); the install already committed.
		if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
			logging.Printf("", "plugins: installed inbox archive %s but removing it failed: %v", name, err)
		}
	}
	report.RestartRequired = len(report.Installed) > 0
	return report, nil
}

// handlePluginUninstall removes one installed archive and its state.
func handlePluginUninstall(cfg *config.Config) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		if refusal := rejectUnlessJSON(w, r, http.MethodPost); refusal != "" {
			auditLog("plugin_uninstall", "outcome", "refused", "reason", refusal)
			return
		}
		r.Body = http.MaxBytesReader(w, r.Body, pluginActionBodyCap)
		var request struct {
			ID string `json:"id"`
		}
		if err := adminjson.Decode(w, r, &request); err != nil || request.ID == "" {
			refusePluginRequest(w, "plugin_uninstall", http.StatusBadRequest, "id is required")
			return
		}
		if !requirePluginStorage(w, cfg, "plugin_uninstall") {
			return
		}
		if err := plugins.Uninstall(cfg.PluginDir, cfg.PluginLockFile, request.ID); err != nil {
			auditLog("plugin_uninstall", "id", request.ID, "outcome", "refused", "reason", err.Error())
			adminjson.WriteErrorJSON(w, pluginMutationStatus(err), err.Error())
			return
		}
		auditLog("plugin_uninstall", "id", request.ID, "outcome", "ok")
		writePluginsJSON(w, struct {
			ID              string `json:"id"`
			RestartRequired bool   `json:"restart_required"`
		}{ID: request.ID, RestartRequired: true})
	})
}

// handlePluginUpdatesCheck reports newer verified candidates without mutating
// files. Remote checks need configured trust and enabled downloads.
func handlePluginUpdatesCheck(cfg *config.Config, trust *plugins.Trust, source plugins.SourceFetcher) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		if refusal := rejectUnlessJSON(w, r, http.MethodGet); refusal != "" {
			auditLog("plugin_updates_check", "outcome", "refused", "reason", refusal)
			return
		}
		if !requirePluginDownloads(w, cfg, "plugin_updates_check") {
			return
		}
		if !trust.Configured() {
			refusePluginRequest(w, "plugin_updates_check", http.StatusForbidden, "plugin_trust_file is required for remote plugin checks")
			return
		}
		id := r.URL.Query().Get("id")
		if id == "" {
			refusePluginRequest(w, "plugin_updates_check", http.StatusBadRequest, "id is required")
			return
		}
		candidates, err := plugins.CheckUpdates(r.Context(), id, cfg.PluginLockFile, trust, source)
		if err != nil {
			auditLog("plugin_updates_check", "id", id, "outcome", "refused", "reason", err.Error())
			adminjson.WriteErrorJSON(w, pluginMutationStatus(err), err.Error())
			return
		}
		auditLog("plugin_updates_check", "id", id, "outcome", "ok", "candidates", len(candidates))
		writePluginsJSON(w, struct {
			Candidates []plugins.UpdateCandidate `json:"candidates"`
		}{Candidates: candidates})
	})
}

// handlePluginUpdate fetches, validates and stages one signed plugin update.
func handlePluginUpdate(runtime *plugins.Runtime, cfg *config.Config, trust *plugins.Trust, source plugins.SourceFetcher) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		if refusal := rejectUnlessJSON(w, r, http.MethodPost); refusal != "" {
			auditLog("plugin_update", "outcome", "refused", "reason", refusal)
			return
		}
		if !requirePluginDownloads(w, cfg, "plugin_update") {
			return
		}
		r.Body = http.MaxBytesReader(w, r.Body, pluginActionBodyCap)
		var request plugins.UpdateRequest
		if err := adminjson.Decode(w, r, &request); err != nil || request.ID == "" {
			refusePluginRequest(w, "plugin_update", http.StatusBadRequest, "id is required")
			return
		}
		report, err := plugins.Update(r.Context(), request, cfg.PluginDir, cfg.PluginLockFile, trust, source)
		if err != nil {
			auditLog("plugin_update", "id", request.ID, "outcome", "refused", "reason", err.Error())
			adminjson.WriteErrorJSON(w, pluginMutationStatus(err), err.Error())
			return
		}
		auditLog("plugin_update", "id", report.ID, "from", report.FromVersion, "to", report.ToVersion, "outcome", "ok")
		report.RestartRequired = runtime.RestartRequiredForArchive(report.ID, report.ArchiveSHA256)
		writePluginsJSON(w, report)
	})
}

// handlePluginRollback restores the recorded previous archive. The rollback
// keeps the rolled-from version as the new previous (roll-forward), so the
// action is reversible and the confirmation stays with the operator UI.
func handlePluginRollback(runtime *plugins.Runtime, cfg *config.Config, trust *plugins.Trust) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		if refusal := rejectUnlessJSON(w, r, http.MethodPost); refusal != "" {
			auditLog("plugin_rollback", "outcome", "refused", "reason", refusal)
			return
		}
		r.Body = http.MaxBytesReader(w, r.Body, pluginActionBodyCap)
		var request struct {
			ID string `json:"id"`
		}
		if err := adminjson.Decode(w, r, &request); err != nil || request.ID == "" {
			refusePluginRequest(w, "plugin_rollback", http.StatusBadRequest, "id is required")
			return
		}
		report, err := plugins.Rollback(cfg.PluginDir, cfg.PluginLockFile, request.ID, trust)
		if err != nil {
			auditLog("plugin_rollback", "id", request.ID, "outcome", "refused", "reason", err.Error())
			adminjson.WriteErrorJSON(w, pluginMutationStatus(err), err.Error())
			return
		}
		auditLog("plugin_rollback", "id", report.ID, "version", report.Version, "outcome", "ok")
		report.RestartRequired = runtime.RestartRequiredForArchive(report.ID, report.ArchiveSHA256)
		writePluginsJSON(w, report)
	})
}

// pluginUploadCapError keeps the bounded request-body cap a client refusal
// wherever it surfaces, including multipart Part.Close's silent discard.
func pluginUploadCapError(err error) error {
	var capErr *http.MaxBytesError
	if errors.As(err, &capErr) {
		return plugins.NewRefusal(err)
	}
	return err
}

// pluginUploadBodyError distinguishes malformed or over-cap request bodies from
// operational read/write failures without inspecting error text. The bounded
// upload reader reports its own cap as *http.MaxBytesError; a truncated MIME
// body reports io.ErrUnexpectedEOF. Other causes stay operational and therefore
// answer 500 through pluginMutationStatus.
func pluginUploadBodyError(err error) error {
	err = pluginUploadCapError(err)
	if errors.Is(err, io.ErrUnexpectedEOF) {
		return plugins.NewRefusal(err)
	}
	return err
}

// pluginUploadReadTracker records non-EOF errors from the body while the
// multipart parser consumes it. NextPart wraps those causes like its own parse
// errors, so the upload owner resets the tracker before each call and preserves
// operational causes while keeping the bounded body cap a typed refusal.
type pluginUploadReadTracker struct {
	io.ReadCloser
	err error
}

func (r *pluginUploadReadTracker) Read(p []byte) (int, error) {
	n, err := r.ReadCloser.Read(p)
	if err != nil && !errors.Is(err, io.EOF) {
		r.err = err
	}
	return n, err
}

// closePart discards a multipart part and classifies any tracked read cause.
// Part.Close returns nil even when its discard fails, so the tracker is the only
// witness. Every explicit close checks it before the next NextPart resets it.
func (r *pluginUploadReadTracker) closePart(part io.Closer) error {
	part.Close()
	return pluginUploadCapError(r.err)
}

// installUploadedPlugin streams one multipart file part into a private temp
// file staged beside plugin_dir and installs it. Staging follows the
// destination volume (the backup owner's pattern): a hardened deployment's
// small /tmp tmpfs never caps an upload the plugin volume can hold, and an
// unusable process temp directory cannot refuse a valid install (M6). The
// staging name carries NO archive suffix, so scanPluginDir's .wasm/.mvplugin
// filter never sees a partial upload. The cleanup defer is registered BEFORE
// the part loop, so every early return (second file, chmod, copy, close,
// over-cap) removes the temp file instead of leaking up to one archive cap
// (R1-36).
func installUploadedPlugin(r *http.Request, cfg *config.Config, trust *plugins.Trust) (plugins.InstallReport, error) {
	var report plugins.InstallReport
	if err := plugins.RequirePlainDir(cfg.PluginDir); err != nil {
		return report, err
	}
	body := &pluginUploadReadTracker{ReadCloser: r.Body}
	r.Body = body
	reader, err := r.MultipartReader()
	if err != nil {
		return report, plugins.NewRefusal(err)
	}
	var tempPath string
	defer func() {
		if tempPath != "" {
			os.Remove(tempPath)
		}
	}()
	fileCount := 0
	for {
		body.err = nil
		part, err := reader.NextPart()
		if err == io.EOF {
			break
		}
		if err != nil {
			if body.err != nil {
				return report, pluginUploadCapError(body.err)
			}
			return report, plugins.NewRefusal(err)
		}
		if part.FormName() != "file" || part.FileName() == "" {
			if err := body.closePart(part); err != nil {
				return report, err
			}
			continue
		}
		fileCount++
		if fileCount > 1 || !strings.HasSuffix(part.FileName(), plugins.PackageArchiveSuffix) {
			if err := body.closePart(part); err != nil {
				return report, err
			}
			return report, errInvalidUpload
		}
		tmp, err := os.CreateTemp(cfg.PluginDir, "millivolt-plugin-upload-*")
		if err != nil {
			if closeErr := body.closePart(part); closeErr != nil {
				return report, closeErr
			}
			return report, err
		}
		tempPath = tmp.Name()
		if err := tmp.Chmod(0o600); err != nil {
			tmp.Close()
			if closeErr := body.closePart(part); closeErr != nil {
				return report, closeErr
			}
			return report, err
		}
		written, err := io.Copy(tmp, io.LimitReader(part, pluginFormFileCap+1))
		closeErr := tmp.Close()
		partErr := body.closePart(part)
		if err != nil {
			// A cause recorded from the underlying body outranks a parser
			// sentinel with the same text, notably io.ErrUnexpectedEOF. The cap
			// remains a typed client refusal; every other recorded cause keeps
			// its exact identity and maps to an operational 500.
			if body.err != nil {
				return report, pluginUploadCapError(body.err)
			}
			return report, pluginUploadBodyError(err)
		}
		if closeErr != nil {
			return report, closeErr
		}
		if partErr != nil {
			return report, partErr
		}
		if written > pluginFormFileCap {
			return report, errInvalidUpload
		}
	}
	if tempPath == "" {
		return report, errInvalidUpload
	}
	return plugins.InstallFile(tempPath, cfg.PluginDir, cfg.PluginLockFile, trust, true)
}

func pluginConfigFrom(cfg *config.Config, trust *plugins.Trust) pluginConfig {
	return pluginConfig{
		Enabled:         cfg.PluginsEnabled,
		Dir:             cfg.PluginDir,
		CredentialsFile: cfg.PluginCredentialsFile,
		TrustFile:       cfg.PluginTrustFile,
		TrustConfigured: trust.Configured(),
		LockFile:        cfg.PluginLockFile,
		InboxDir:        cfg.PluginInboxDir,
		InboxCap:        maxInboxEntries,
		Downloads:       cfg.PluginDownloadsEnabled,
	}
}

func writePluginsJSON(w http.ResponseWriter, value any) {
	w.Header().Set("Content-Type", "application/json")
	if err := json.NewEncoder(w).Encode(value); err != nil {
		logging.Printf("", "plugins: encode admin response: %v", err)
	}
}
