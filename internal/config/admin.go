package config

import (
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net/http"
	"sort"
	"sync"

	"github.com/LLM-4-People/millivolt/internal/adminjson"
	"github.com/LLM-4-People/millivolt/internal/format"
	"github.com/LLM-4-People/millivolt/internal/logging"
	"github.com/LLM-4-People/millivolt/internal/metrics"
)

// Handler is GET/POST /admin/config. GET returns the schema (the single
// registry the dashboard renders) plus file values, defaults, and the
// process-effective snapshot. POST applies a values object onto the file
// config, validates, writes YAML, then hot-reloads via Persist.
//
// Lowest choke point: the same Schema / Apply / Validate / WriteFile path
// every caller uses. Unknown keys 400. A failed validate never writes.
// CLI-overridden and rule-pack-contributed keys are excluded from the form
// values before the apply, so neither a flag nor a pack merge can be baked
// into the file.
type Handler struct {
	// Serialize the file read/compare/write/reload transaction. Revision checks
	// also reject stale full-form saves from another tab instead of losing edits.
	mu sync.Mutex
	// Path is the config file. Empty means in-memory defaults only; POST
	// is rejected because there is nowhere to persist.
	Path string
	// Effective returns the running snapshot (CLI overrides applied).
	Effective func() *Config
	// Startup is the immutable process-start snapshot, including CLI overrides.
	// It owns restart-required comparisons even after multiple saves/reloads.
	Startup *Config
	// Overrides are yaml-key → value for CLI flags that must not be written
	// back into the file (dev instance -listen / -db-path).
	Overrides map[string]string
	// Persist is called AFTER a successful WriteFile to hot-apply. Production
	// persists through reloadConfigLocked (LoadFileStrict + CLI overrides +
	// Server.Reload); a clean WriteFile is still applied and reported. Nil is
	// write-only (tests).
	Persist func() (restartRequired []string, err error)
	// Serialize brackets the POST file read/validate/write/reload transaction
	// with the process-wide config-application serializer. Production wires it
	// to reloadMu, the same lock SIGHUP, /admin/reload and backup restore hold,
	// so a Settings save cannot interleave with a restore's read/write/reload.
	// It returns the release function and whether the transaction is refused:
	// a restore holds the serializer across a whole streaming upload, so busy
	// answers 409 instead of blocking for the upload. It runs after Handler.mu
	// is acquired, so the lock order is Handler.mu -> serializer.
	// Persist must then be the locked variant and must not acquire the
	// serializer again.
	Serialize func() (release func(), busy bool)
	// Backup reports whether Settings can download/restore config and
	// database. Nil omits the object (tests).
	Backup func() map[string]any
	// ReloadStatus reports the outcome of the most recent configuration
	// application (the boot dropped-keys scan or a reload) for the
	// dashboard's last_reload section; the Settings sheet renders it as
	// its last-apply row. Nil omits the section; a nil return omits it
	// too (tests).
	// RulePacks reports which rule packs contributed to the live snapshot.
	// Nil omits the object; production wires it to liveCfg.RulePackOrigins.
	RulePacks    func() any
	ReloadStatus func() any
}

func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	switch r.Method {
	case http.MethodGet:
		h.serveGet(w)
	case http.MethodPost:
		h.servePost(w, r)
	default:
		w.Header().Set("Allow", "GET, POST")
		adminjson.WriteError(w, http.StatusMethodNotAllowed, "GET or POST only")
	}
}

func (h *Handler) serveGet(w http.ResponseWriter) {
	h.mu.Lock()
	defer h.mu.Unlock()
	file, err := h.fileConfig()
	if err != nil {
		adminjson.WriteError(w, http.StatusInternalServerError, err.Error())
		return
	}
	body := h.state(file)
	var origins any = []RulePackOrigin{}
	if h.RulePacks != nil {
		if v := h.RulePacks(); v != nil {
			origins = v
		}
	}
	body["rule_packs"] = origins
	body["fields"] = Schema()
	body["categories"] = Categories()
	body["defaults"] = Default().Map()
	body["overrides"] = h.Overrides
	body["writable"] = h.Path != ""
	body["path"] = h.Path
	body["usage_fields"] = metrics.CanonicalUsageFields
	body["model_fields"] = format.CanonicalModelFields
	if h.Backup != nil {
		b := h.Backup()
		if b == nil {
			b = map[string]any{}
		}
		b["modified"] = DiffKeys(file, Default())
		body["backup"] = b
	}
	if h.ReloadStatus != nil {
		if s := h.ReloadStatus(); s != nil {
			body["last_reload"] = s
		}
	}
	// Marshal first, then write: a streaming encoder cannot tell a marshal
	// bug from a dead socket, so only a real encode failure logs (write
	// noise stays unlogged) - the same discipline as the web.go bootstrap
	// writer.
	b, err := json.Marshal(body)
	if err != nil {
		logging.Printf("", "admin config: encode failed: %v", err)
		adminjson.WriteError(w, http.StatusInternalServerError, err.Error())
		return
	}
	w.Write(append(b, '\n'))
}

func (h *Handler) servePost(w http.ResponseWriter, r *http.Request) {
	if h.Path == "" {
		adminjson.WriteError(w, http.StatusBadRequest, "no config file; start with -config to persist settings")
		return
	}
	var body struct {
		Values   map[string]any `json:"values"`
		Revision string         `json:"revision"`
	}
	if err := adminjson.Decode(w, r, &body); err != nil {
		adminjson.WriteError(w, http.StatusBadRequest, err.Error())
		return
	}
	if body.Values == nil || body.Revision == "" {
		adminjson.WriteError(w, http.StatusBadRequest, "values object and revision required")
		return
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.Serialize != nil {
		release, busy := h.Serialize()
		if busy {
			adminjson.WriteError(w, http.StatusConflict, "a restore is running; retry the save when it finishes")
			return
		}
		defer release()
	}
	cur, err := h.fileConfig()
	if err != nil {
		adminjson.WriteError(w, http.StatusInternalServerError, err.Error())
		return
	}
	if body.Revision != configRevision(cur) {
		adminjson.WriteError(w, http.StatusConflict, "settings changed since they were loaded; revert to reload before applying")
		return
	}
	// CLI-overridden keys are never taken from the form - writing the
	// effective listen (dev :8081) into proxy.yaml would retarget prod.
	for k := range h.Overrides {
		delete(body.Values, k)
	}
	// Rule-pack-contributed keys are owned by the packs at merge time: the
	// effective document config_get serves carries pack entries, and writing
	// them back would bake them into the file, so the next pack merge would
	// duplicate labels or double-append rules. Keep the persisted file's own
	// entries for those keys, the same form-value exclusion as CLI overrides.
	// Name the keys this POST actually carried so the save answer reports what
	// was left unchanged instead of silently dropping it (M8).
	packSkipped := make(map[string]bool)
	for _, key := range h.packOriginKeys() {
		if _, present := body.Values[key]; present {
			packSkipped[key] = true
		}
		delete(body.Values, key)
	}
	if err := cur.Apply(body.Values); err != nil {
		adminjson.WriteError(w, http.StatusBadRequest, err.Error())
		return
	}
	if err := cur.Validate(); err != nil {
		adminjson.WriteError(w, http.StatusBadRequest, err.Error())
		return
	}
	if err := WriteFile(h.Path, cur); err != nil {
		adminjson.WriteError(w, http.StatusInternalServerError, err.Error())
		return
	}
	var reloadErr error
	if h.Persist != nil {
		_, reloadErr = h.Persist()
	}
	file, err := h.fileConfig()
	if err != nil {
		adminjson.WriteError(w, http.StatusInternalServerError, "settings saved, but reading them back failed: "+err.Error())
		return
	}
	result := h.state(file)
	result["saved"] = true
	if len(packSkipped) > 0 {
		keys := make([]string, 0, len(packSkipped))
		for key := range packSkipped {
			keys = append(keys, key)
		}
		sort.Strings(keys)
		result["pack_keys_skipped"] = keys
	}
	if h.ReloadStatus != nil {
		if s := h.ReloadStatus(); s != nil {
			result["last_reload"] = s
		}
	}
	if reloadErr != nil {
		result["error"] = "settings saved, but reload failed: " + reloadErr.Error()
		w.WriteHeader(http.StatusInternalServerError)
	}
	// Post-commit write: the settings are already saved and the reload
	// outcome recorded, so an encode failure here cannot be acted on and is
	// never logged. The map holds schema-owned values, so marshal cannot
	// fail anyway - same class discipline as SSE response writes.
	_ = json.NewEncoder(w).Encode(result)
}

// packOriginKeys returns the config keys the live snapshot's rule packs
// contributed. ApplyRulePacks stamps RulePackOrigins on the merged snapshot;
// no Effective or no origins means no pack merge is live and every key stays
// writable. The POST transaction holds the reload serializer in production,
// so the origins read here cannot race a concurrent pack merge.
func (h *Handler) packOriginKeys() []string {
	if h.Effective == nil {
		return nil
	}
	effective := h.Effective()
	if effective == nil {
		return nil
	}
	var keys []string
	for _, origin := range effective.RulePackOrigins {
		keys = append(keys, origin.Keys...)
	}
	return keys
}

// GET and POST share the same persisted/effective/restart state builder.
func (h *Handler) state(file *Config) map[string]any {
	effective := file
	if h.Effective != nil {
		if e := h.Effective(); e != nil {
			effective = e
		}
	}
	skipped := h.restartRequired(file)
	if skipped == nil {
		skipped = []string{}
	}
	return map[string]any{
		"restart_required": skipped,
		"values":           file.Map(),
		"revision":         configRevision(file),
		"effective":        effective.Map(),
	}
}

// restartRequired reports the boot-bound keys whose persisted value differs
// from the boot snapshot. The persisted file, not the effective snapshot, is
// the comparison basis: boot-bound consumers keep their boot values until a
// restart, and the reload path may force boot-bound keys back to boot in the
// live snapshot (rule packs must not move plugins_enabled/plugin_dir), which
// would otherwise hide a persisted change behind a silent "saved". The file
// is what the next boot loads, so it is the honest restart signal even when
// a reload failed or has not run yet. CLI-overridden keys are pinned by their
// flag for the process lifetime, so no restart can apply a different value.
func (h *Handler) restartRequired(file *Config) []string {
	changes := StartupBoundChanges(h.Startup, file)
	if len(h.Overrides) == 0 {
		return changes
	}
	kept := make([]string, 0, len(changes))
	for _, key := range changes {
		if _, overridden := h.Overrides[key]; !overridden {
			kept = append(kept, key)
		}
	}
	return kept
}

// Map contains only schema-owned JSON values; encoding/json sorts map keys,
// making this identity independent of YAML comments or map iteration order.
func configRevision(c *Config) string {
	b, _ := json.Marshal(c.Map())
	return fmt.Sprintf("%x", sha256.Sum256(b))
}

func (h *Handler) fileConfig() (*Config, error) {
	if h.Path == "" {
		return Default(), nil
	}
	// Settings is an operational consumer, not boot repair: an invalid
	// recognized value must fail the read so a stale revision is never
	// written back with a silent default.
	c, _, err := LoadFileStrict(h.Path)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return Default(), nil
		}
		return nil, fmt.Errorf("load config: %w", err)
	}
	return c, nil
}
