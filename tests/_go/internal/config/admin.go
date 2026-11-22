package config

import (
	"bytes"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

func settingsPost(h *Handler, revision, values string) *httptest.ResponseRecorder {
	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, httptest.NewRequest(http.MethodPost, "/admin/config", strings.NewReader(`{"revision":"`+revision+`","values":`+values+`}`)))
	return rr
}

func TestSettingsStrictSaveBoundary(t *testing.T) {
	h := &Handler{Path: filepath.Join(t.TempDir(), "config.yaml")}
	revision := configRevision(Default())
	for _, raw := range []string{
		`null`, `[]`, ` `, `{"values":{}}`,
		`{"revision":"` + revision + `","values":{},"typo":1}`,
		`{"revision":"` + revision + `","values":{},"values":{"max_retries":1}}`,
		`{"revision":"` + revision + `","values":{}} {}`,
		`{"revision":"` + revision + `","values":{"model_rules":[{"mode":"lower","typo":true}]}}`,
	} {
		rr := httptest.NewRecorder()
		h.ServeHTTP(rr, httptest.NewRequest(http.MethodPost, "/admin/config", strings.NewReader(raw)))
		if rr.Code != http.StatusBadRequest {
			t.Fatalf("%s: status=%d body=%s", raw, rr.Code, rr.Body.String())
		}
		if _, err := os.Stat(h.Path); !os.IsNotExist(err) {
			t.Fatalf("rejected input wrote a file: %v", err)
		}
	}
}

// TestSettingsMinInt64ByteSizeStaysAlive is the C1 regression: the admin
// range check formats the rejected value, and formatting math.MinInt64 used to
// negate it, overflow, and recurse until the process died with a stack
// overflow. The handler must answer 400 and leave the test process running.
func TestSettingsMinInt64ByteSizeStaysAlive(t *testing.T) {
	h := &Handler{Path: filepath.Join(t.TempDir(), "config.yaml")}
	rr := settingsPost(h, configRevision(Default()), `{"backup_max_bytes":-9223372036854775808}`)
	if rr.Code != http.StatusBadRequest {
		t.Fatalf("MinInt64 byte size: status=%d body=%s", rr.Code, rr.Body.String())
	}
	if !strings.Contains(rr.Body.String(), "backup_max_bytes") {
		t.Fatalf("rejection must name the field: %s", rr.Body.String())
	}
	if _, err := os.Stat(h.Path); !os.IsNotExist(err) {
		t.Fatalf("rejected MinInt64 value wrote a file: %v", err)
	}
}

// TestSettingsControlByteLabelErrorStaysDecodable is the L6 regression: a
// provider_aliases key carrying a control byte reaches the operator error
// body through Validate's label echo. The old body spliced the message with
// strconv.Quote, whose \xNN escapes are not valid JSON escapes, so the
// dashboard received an undecodable 400. The body must decode as JSON and
// name the offending label (its control byte, escaped by encoding/json as
// \u0001, survives the round trip).
func TestSettingsControlByteLabelErrorStaysDecodable(t *testing.T) {
	h := &Handler{Path: filepath.Join(t.TempDir(), "config.yaml")}
	rr := settingsPost(h, configRevision(Default()), `{"provider_aliases":{"\u0001":"\u0001"}}`)
	if rr.Code != http.StatusBadRequest {
		t.Fatalf("status=%d body=%s", rr.Code, rr.Body.String())
	}
	if _, err := os.Stat(h.Path); !os.IsNotExist(err) {
		t.Fatalf("rejected alias map wrote a file")
	}
	var decoded struct {
		Error string `json:"error"`
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &decoded); err != nil {
		t.Fatalf("control-byte label error body is not valid JSON: %v (%q)", err, rr.Body.String())
	}
	if !strings.Contains(decoded.Error, "cannot alias a label to itself") || !strings.Contains(decoded.Error, "\x01") {
		t.Fatalf("error %q must name the offending label", decoded.Error)
	}
}

func TestSettingsInvalidAllowlistCannotDisableRestriction(t *testing.T) {
	for _, list := range []string{`[""]`, `[" "]`, `["https://safe.example", ""]`, `[null]`} {
		t.Run(list, func(t *testing.T) {
			c := Default()
			c.AllowedBaseURLs = []string{"https://safe.example"}
			h := &Handler{Path: filepath.Join(t.TempDir(), "config.yaml")}
			if err := WriteFile(h.Path, c); err != nil {
				t.Fatal(err)
			}
			rr := settingsPost(h, configRevision(c), `{"allowed_base_urls":`+list+`}`)
			if rr.Code != http.StatusBadRequest {
				t.Fatalf("invalid allowlist accepted: %d %s", rr.Code, rr.Body.String())
			}
			got, err := LoadFile(h.Path)
			if err != nil || !reflect.DeepEqual(got.AllowedBaseURLs, c.AllowedBaseURLs) {
				t.Fatalf("restriction changed: %v %v", got, err)
			}
		})
	}
}

func TestSettingsListenSyntaxValidatedBeforeSave(t *testing.T) {
	for _, address := range []string{"not-an-address", "127.0.0.1:-1", ":65536", "http://localhost:9000", "bad host:9000"} {
		c := Default()
		c.Listen = address
		if err := c.Validate(); err == nil {
			t.Errorf("invalid listen accepted: %q", address)
		}
	}
}

func TestSettingsConcurrentRevisionAndReadIsolation(t *testing.T) {
	h := &Handler{Path: filepath.Join(t.TempDir(), "config.yaml")}
	revision := configRevision(Default())
	start := make(chan struct{})
	results := make(chan *httptest.ResponseRecorder, 2)
	for _, value := range []string{`{"max_retries":2}`, `{"max_retries":3}`} {
		go func() { <-start; results <- settingsPost(h, revision, value) }()
	}
	close(start)
	codes := map[int]int{}
	for range 2 {
		codes[(<-results).Code]++
	}
	if codes[200] != 1 || codes[409] != 1 {
		t.Fatalf("one stale writer must fail: %v", codes)
	}
	cur, err := LoadFile(h.Path)
	if err != nil {
		t.Fatal(err)
	}
	entered, release := make(chan struct{}), make(chan struct{})
	h.Persist = func() ([]string, error) { close(entered); <-release; return nil, nil }
	go func() { results <- settingsPost(h, configRevision(cur), `{"max_retries":4}`) }()
	<-entered
	got := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		rr := httptest.NewRecorder()
		h.ServeHTTP(rr, httptest.NewRequest(http.MethodGet, "/admin/config", nil))
		got <- rr
	}()
	select {
	case rr := <-got:
		t.Error("GET exposed a half-completed save/reload")
		got <- rr
	case <-time.After(20 * time.Millisecond):
	}
	close(release)
	if rr := <-results; rr.Code != 200 {
		t.Fatalf("save=%d %s", rr.Code, rr.Body.String())
	}
	rr := <-got
	if rr.Code != 200 || rr.Header().Get("Cache-Control") != "no-store" || !strings.Contains(rr.Body.String(), `"max_retries":4`) {
		t.Fatalf("GET after save: %d %s", rr.Code, rr.Body.String())
	}
}

// TestSettingsTransactionHookBracketsSave pins the POST transaction hook:
// Serialize is entered before the file read/validate/write/reload and released
// after Persist (including the stale-revision rejection, which never persists).
// Production wires it to reloadMu so a Settings save cannot interleave with a
// backup restore.
func TestSettingsTransactionHookBracketsSave(t *testing.T) {
	h := &Handler{Path: filepath.Join(t.TempDir(), "config.yaml")}
	var events []string
	h.Serialize = func() (func(), bool) {
		events = append(events, "enter")
		return func() { events = append(events, "exit") }, false
	}
	h.Persist = func() ([]string, error) {
		events = append(events, "persist")
		return nil, nil
	}
	rr := settingsPost(h, configRevision(Default()), `{"max_retries":2}`)
	if rr.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", rr.Code, rr.Body.String())
	}
	if want := []string{"enter", "persist", "exit"}; !slices.Equal(events, want) {
		t.Fatalf("transaction events = %v, want %v", events, want)
	}

	events = nil
	rr = settingsPost(h, configRevision(Default()), `{"max_retries":3}`)
	if rr.Code != http.StatusConflict {
		t.Fatalf("stale save status=%d body=%s, want 409", rr.Code, rr.Body.String())
	}
	if want := []string{"enter", "exit"}; !slices.Equal(events, want) {
		t.Fatalf("stale-save events = %v, want %v", events, want)
	}
}

// TestSettingsSaveRefusesWhileTheTransactionIsBusy pins the busy arm: a
// restore can hold the serializer across a whole upload, so a save answers a
// distinct 409 instead of waiting, and neither the file nor Persist is touched.
func TestSettingsSaveRefusesWhileTheTransactionIsBusy(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(path, []byte("max_retries: 2\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	h := &Handler{Path: path}
	h.Serialize = func() (func(), bool) { return nil, true }
	persisted := false
	h.Persist = func() ([]string, error) {
		persisted = true
		return nil, nil
	}
	// A revision the file would reject is still refused for being busy, so the
	// check happens before the file read.
	rr := settingsPost(h, "stale", `{"max_retries":3}`)
	if rr.Code != http.StatusConflict {
		t.Fatalf("busy save status = %d %s, want 409", rr.Code, rr.Body.String())
	}
	if persisted {
		t.Fatal("a busy save persisted")
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), "max_retries: 3") {
		t.Fatalf("a busy save wrote the file: %q", raw)
	}
}

func TestSettingsReloadFailureReportsSavedRevision(t *testing.T) {
	h := &Handler{
		Path:      filepath.Join(t.TempDir(), "config.yaml"),
		Persist:   func() ([]string, error) { return nil, errors.New("storage unavailable") },
		Effective: Default,
	}
	rr := settingsPost(h, configRevision(Default()), `{"max_retries":2}`)
	var result struct {
		Saved     bool           `json:"saved"`
		Revision  string         `json:"revision"`
		Values    map[string]any `json:"values"`
		Effective map[string]any `json:"effective"`
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &result); err != nil {
		t.Fatal(err)
	}
	if rr.Code != 500 || !result.Saved || result.Revision == "" || result.Values["max_retries"] != float64(2) || result.Effective["max_retries"] != float64(Default().MaxRetries) {
		t.Fatalf("save/reload distinction lost: %d %s", rr.Code, rr.Body.String())
	}
	h.Persist = nil
	if next := settingsPost(h, result.Revision, `{"max_retries":3}`); next.Code != 200 {
		t.Fatalf("returned revision cannot resume editing: %d %s", next.Code, next.Body.String())
	}
	cur, _ := LoadFile(h.Path)
	h.Persist = func() ([]string, error) { return nil, os.WriteFile(h.Path, []byte("invalid: ["), 0o600) }
	if next := settingsPost(h, configRevision(cur), `{"max_retries":4}`); next.Code != 500 {
		t.Fatalf("failed readback must not panic or succeed: %d %s", next.Code, next.Body.String())
	}
}

func TestSettingsRestartWarningMatchesGetAndPost(t *testing.T) {
	h := &Handler{Path: filepath.Join(t.TempDir(), "config.yaml"), Startup: Default()}
	revision := configRevision(Default())
	for _, values := range []string{`{"db_path":""}`, `{"quality_retries":0}`} {
		post := settingsPost(h, revision, values)
		var saved map[string]any
		if err := json.Unmarshal(post.Body.Bytes(), &saved); err != nil {
			t.Fatal(err)
		}
		if post.Code != 200 || !reflect.DeepEqual(saved["restart_required"], []any{"db_path"}) {
			t.Fatalf("save lost boot-relative warning: %d %s", post.Code, post.Body.String())
		}
		rr := httptest.NewRecorder()
		h.ServeHTTP(rr, httptest.NewRequest(http.MethodGet, "/admin/config", nil))
		var loaded map[string]any
		if err := json.Unmarshal(rr.Body.Bytes(), &loaded); err != nil {
			t.Fatal(err)
		}
		for _, key := range []string{"restart_required", "revision", "values", "effective"} {
			if !reflect.DeepEqual(saved[key], loaded[key]) {
				t.Fatalf("GET/POST drift for %s", key)
			}
		}
		revision = loaded["revision"].(string)
	}
}

func TestWriteYAMLStringIdentityAndPrivateMode(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.yaml")
	for _, text := range []string{"null", "~", "true", "1e3", "trailing ", " leading", "a\\b", "hé😀", "line\nnext"} {
		c := Default()
		c.DBPath = text
		c.ProviderAliases = map[string]string{"null": "~"}
		c.ModelRules = []ModelRule{{Mode: "exact", From: "null", To: "~"}}
		if err := WriteFile(path, c); err != nil {
			t.Fatal(err)
		}
		loaded, err := LoadFile(path)
		if err != nil {
			t.Fatalf("%q: %v", text, err)
		}
		if !reflect.DeepEqual(c.Map(), loaded.Map()) {
			t.Fatalf("YAML changed string %q: db_path=%q aliases=%v rules=%v", text, loaded.DBPath, loaded.ProviderAliases, loaded.ModelRules)
		}
		info, err := os.Stat(path)
		if err != nil || info.Mode().Perm() != 0o600 {
			t.Fatalf("mode=%v err=%v", info, err)
		}
	}
	if err := os.Chmod(path, 0o640); err != nil {
		t.Fatal(err)
	}
	if err := WriteFile(path, Default()); err != nil {
		t.Fatal(err)
	}
	info, _ := os.Stat(path)
	if info.Mode().Perm() != 0o640 {
		t.Fatalf("existing mode changed: %v", info.Mode())
	}
	var wg sync.WaitGroup
	errs := make(chan error, 8)
	for range 8 {
		wg.Go(func() { errs <- WriteFile(path, Default()) })
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}
	if _, err := LoadFile(path); err != nil {
		t.Fatal(err)
	}
	entries, err := os.ReadDir(filepath.Dir(path))
	if err != nil || len(entries) != 1 {
		t.Fatalf("temporary files leaked: %v %v", entries, err)
	}
}

// settingsWireDoc is the strict decoder for the GET/POST /admin/config
// response document, pinned to the CURRENT key set. A re-added or renamed
// key (the W15 drop removed the save response's top-level ok; the round-seven
// mutation round proved re-adds go unnoticed) must redden here. Sections the
// dashboard re-fetches as opaque server-owned maps (fields, categories,
// defaults, values, effective, backup, last_reload, rule_packs) decode as raw
// JSON: their inner shapes are owned by Schema/Categories/Default/Map, the
// reload-status owner and ApplyRulePacks.
type settingsWireDoc struct {
	RestartRequired []string        `json:"restart_required"`
	Values          json.RawMessage `json:"values"`
	Revision        string          `json:"revision"`
	Effective       json.RawMessage `json:"effective"`
	Fields          json.RawMessage `json:"fields"`
	Categories      json.RawMessage `json:"categories"`
	Defaults        json.RawMessage `json:"defaults"`
	RulePacks       json.RawMessage `json:"rule_packs,omitempty"`
	Overrides       map[string]any  `json:"overrides"`
	Writable        bool            `json:"writable"`
	Path            string          `json:"path"`
	UsageFields     json.RawMessage `json:"usage_fields"`
	ModelFields     json.RawMessage `json:"model_fields"`
	Backup          json.RawMessage `json:"backup,omitempty"`
	LastReload      json.RawMessage `json:"last_reload,omitempty"`
	Saved           bool            `json:"saved,omitempty"`
	Error           string          `json:"error,omitempty"`
}

// TestSettingsDocWireKeysStrict runs one strict decode over both real
// responses (GET and POST) with every optional section wired, so each key
// the dashboard consumes is the only one present.
func TestSettingsDocWireKeysStrict(t *testing.T) {
	h := &Handler{
		Path:      filepath.Join(t.TempDir(), "config.yaml"),
		Startup:   Default(),
		Effective: Default,
		Overrides: map[string]string{"listen": "127.0.0.1:8081"},
		Backup:    func() map[string]any { return map[string]any{"config": true} },
		ReloadStatus: func() any {
			return map[string]any{"ok": true, "dropped_keys": []string{}, "restart_required": []string{}, "at": int64(1)}
		},
	}
	strict := func(t *testing.T, body []byte) settingsWireDoc {
		t.Helper()
		var doc settingsWireDoc
		dec := json.NewDecoder(bytes.NewReader(body))
		dec.DisallowUnknownFields()
		if err := dec.Decode(&doc); err != nil {
			t.Fatalf("strict decode: %v\n%s", err, body)
		}
		return doc
	}

	get := httptest.NewRecorder()
	h.ServeHTTP(get, httptest.NewRequest(http.MethodGet, "/admin/config", nil))
	if get.Code != 200 {
		t.Fatalf("GET status = %d body=%s", get.Code, get.Body.String())
	}
	doc := strict(t, get.Body.Bytes())
	if doc.Saved || doc.Error != "" {
		t.Fatalf("GET doc carries save-only keys: %+v", doc)
	}
	if !doc.Writable || doc.Path != h.Path || len(doc.Overrides) != 1 {
		t.Fatalf("GET doc identity = %+v", doc)
	}
	if len(doc.Backup) == 0 || len(doc.LastReload) == 0 {
		t.Fatalf("GET doc omitted wired sections: %s", get.Body.String())
	}
	// Producer-side presence: every section the dashboard consumes must be
	// in the GET doc, not merely decodable when present. The dashboard's
	// degraded modes (canonicalUsageFields and canonicalModelFields fall
	// back to their first-paint lists when the section is missing) must not
	// be the only witness of a producer-side drop.
	for _, section := range []struct {
		name string
		raw  json.RawMessage
	}{
		{"values", doc.Values},
		{"effective", doc.Effective},
		{"fields", doc.Fields},
		{"categories", doc.Categories},
		{"defaults", doc.Defaults},
		{"usage_fields", doc.UsageFields},
		{"model_fields", doc.ModelFields},
		{"rule_packs", doc.RulePacks},
	} {
		if len(section.raw) == 0 || string(section.raw) == "null" {
			t.Errorf("GET doc omitted the %s section the dashboard consumes", section.name)
		}
	}
	if doc.Revision == "" {
		t.Error("GET doc omitted revision")
	}
	if doc.RestartRequired == nil {
		t.Error("GET doc omitted restart_required (the state builder always serves a list)")
	}

	// The save response carries the STATE subset only (restart_required,
	// values, revision, effective) plus saved, last_reload and error - the
	// dashboard merges those into the doc its GET already fetched
	// (settings.js saveSettings). A re-added GET-only key reddens here.
	post := settingsPost(h, doc.Revision, `{"max_retries":2}`)
	if post.Code != 200 {
		t.Fatalf("POST status = %d body=%s", post.Code, post.Body.String())
	}
	var saved struct {
		RestartRequired []string        `json:"restart_required"`
		Values          json.RawMessage `json:"values"`
		Revision        string          `json:"revision"`
		Effective       json.RawMessage `json:"effective"`
		LastReload      json.RawMessage `json:"last_reload,omitempty"`
		Saved           bool            `json:"saved,omitempty"`
		Error           string          `json:"error,omitempty"`
	}
	dec := json.NewDecoder(bytes.NewReader(post.Body.Bytes()))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&saved); err != nil {
		t.Fatalf("strict decode of the save response: %v\n%s", err, post.Body.String())
	}
	if !saved.Saved || saved.Error != "" || saved.Revision == "" {
		t.Fatalf("save response = %+v, want saved state with a fresh revision", saved)
	}
	if len(saved.Values) == 0 || len(saved.Effective) == 0 || saved.RestartRequired == nil {
		t.Fatalf("save response omitted the state sections: %s", post.Body.String())
	}
	if len(saved.LastReload) == 0 {
		t.Fatalf("save response omitted the wired last_reload section: %s", post.Body.String())
	}

	h.Persist = func() ([]string, error) { return nil, errors.New("reload rejected") }
	post = settingsPost(h, saved.Revision, `{"max_retries":3}`)
	if post.Code != 500 {
		t.Fatalf("failed-reload POST status = %d body=%s", post.Code, post.Body.String())
	}
	var failed struct {
		RestartRequired []string        `json:"restart_required"`
		Values          json.RawMessage `json:"values"`
		Revision        string          `json:"revision"`
		Effective       json.RawMessage `json:"effective"`
		LastReload      json.RawMessage `json:"last_reload,omitempty"`
		Saved           bool            `json:"saved,omitempty"`
		Error           string          `json:"error,omitempty"`
	}
	dec = json.NewDecoder(bytes.NewReader(post.Body.Bytes()))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&failed); err != nil {
		t.Fatalf("strict decode of the failed-reload response: %v\n%s", err, post.Body.String())
	}
	if !failed.Saved || !strings.Contains(failed.Error, "reload rejected") {
		t.Fatalf("failed-reload response = %+v, want saved plus the reload error", failed)
	}
	if len(failed.Values) == 0 || len(failed.Effective) == 0 || failed.RestartRequired == nil {
		t.Fatalf("failed-reload response omitted the state sections: %s", post.Body.String())
	}
}

// TestSettingsRejectsInvalidBaseConfig pins TC7-1: an invalid recognized value
// in the base file must fail the Settings read with 500 and leave the bytes
// untouched, never silently load a default and write it back.
func TestSettingsRejectsInvalidBaseConfig(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.yaml")
	raw := []byte("max_retries: not-an-int\n")
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	h := &Handler{Path: path}
	rr := settingsPost(h, "revision", `{}`)
	if rr.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d, want 500: %s", rr.Code, rr.Body.String())
	}
	got, err := os.ReadFile(path)
	if err != nil || !bytes.Equal(got, raw) {
		t.Fatalf("invalid base file was rewritten: %v\n%s", err, got)
	}
}

// TestSettingsMissingConfigUsesDefaults pins the Settings read path for a
// missing file: the documented default document, not a failed read. An
// unreadable or invalid document still fails closed.
func TestSettingsMissingConfigUsesDefaults(t *testing.T) {
	h := &Handler{Path: filepath.Join(t.TempDir(), "missing.yaml")}
	got, err := h.fileConfig()
	if err != nil {
		t.Fatalf("fileConfig missing file = %v", err)
	}
	if !reflect.DeepEqual(got, Default()) {
		t.Fatalf("missing file config = %+v, want the built-in defaults", got)
	}
}

// TestSettingsSaveNamesPackOwnedKeysSkipped pins the M8 save answer: pack-owned
// keys actually present in the POST are skipped and named once each in sorted
// order, the non-pack keys still save, and a POST without pack keys carries no
// skip list at all.
func TestSettingsSaveNamesPackOwnedKeysSkipped(t *testing.T) {
	packCfg := Default()
	packCfg.RulePackOrigins = []RulePackOrigin{
		{File: "packs/example.yaml", Keys: []string{"model_rules", "providers"}},
		{File: "packs/second.yaml", Keys: []string{"model_rules"}},
	}
	h := &Handler{
		Path:      filepath.Join(t.TempDir(), "config.yaml"),
		Effective: func() *Config { return packCfg },
	}
	rr := settingsPost(h, configRevision(Default()), `{"model_rules":[],"providers":{},"max_retries":2}`)
	var result struct {
		Saved           bool           `json:"saved"`
		Revision        string         `json:"revision"`
		PackKeysSkipped []string       `json:"pack_keys_skipped"`
		Values          map[string]any `json:"values"`
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &result); err != nil {
		t.Fatal(err)
	}
	if rr.Code != 200 || !result.Saved {
		t.Fatalf("save failed: %d %s", rr.Code, rr.Body.String())
	}
	if len(result.PackKeysSkipped) != 2 || result.PackKeysSkipped[0] != "model_rules" || result.PackKeysSkipped[1] != "providers" {
		t.Fatalf("pack-owned keys not named once each in order: %s", rr.Body.String())
	}
	if result.Values["max_retries"] != float64(2) {
		t.Fatalf("the non-pack key must still save: %s", rr.Body.String())
	}
	next := settingsPost(h, result.Revision, `{"max_retries":3}`)
	var plain struct {
		Saved           bool     `json:"saved"`
		PackKeysSkipped []string `json:"pack_keys_skipped"`
	}
	if err := json.Unmarshal(next.Body.Bytes(), &plain); err != nil {
		t.Fatal(err)
	}
	if next.Code != 200 || !plain.Saved || len(plain.PackKeysSkipped) != 0 {
		t.Fatalf("a POST without pack keys must carry no skip list: %d %s", next.Code, next.Body.String())
	}
}
