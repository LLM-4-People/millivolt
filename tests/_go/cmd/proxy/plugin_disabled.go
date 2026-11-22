package main

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/LLM-4-People/millivolt/internal/config"
	"github.com/LLM-4-People/millivolt/internal/logging/logtest"
	"github.com/LLM-4-People/millivolt/internal/plugins"
)

// H3 disabled-platform regressions. The plugins_enabled switch gates the whole
// plugin boot order and the admin route table: a disabled boot opens no plugin
// document (a malformed or missing trust, credential, lock or pack file cannot
// fail it), the nil credential store makes the operator gate refuse every
// scoped /mcp admission, and every plugin mutation pattern answers one 403
// constant before any storage, body or action is read. The full operator token
// and MCP stay enabled. Config path validity still runs at load while disabled
// (Validate owns it); a typo-in-path is silent until the status path string.

// writePluginCredentialsFile writes one valid scoped credential document and
// returns its path: the file itself loads, so a disabled-boot refusal proves
// the gate, not a malformed fixture.
func writePluginCredentialsFile(t *testing.T, token string) string {
	t.Helper()
	sum := sha256.Sum256([]byte(token))
	body := fmt.Sprintf(`{"credentials":[{"id":"analyzer","hash":%q,"scopes":["read:metrics"]}]}`,
		hex.EncodeToString(sum[:]))
	path := filepath.Join(t.TempDir(), "credentials.json")
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

// TestLoadPluginDocumentsDisabledOpensNoDocument is the boot-seam table: with
// plugins_enabled false the seam returns nil stores and the unchanged config
// for malformed, missing and non-regular trust/credential/lock paths and a bad
// pack, while the same documents fail the enabled boot closed with their named
// class. A non-regular path (a directory) proves no document is even opened.
func TestLoadPluginDocumentsDisabledOpensNoDocument(t *testing.T) {
	malformed := map[string]string{
		"credentials": `{"credentials":`,
		"trust":       `{"keys":`,
		"lock":        `{"pins":`,
	}
	for _, tc := range []struct {
		name         string
		setup        func(t *testing.T, cfg *config.Config)
		enabledClass string
	}{
		{"malformed credentials", func(t *testing.T, cfg *config.Config) {
			cfg.PluginCredentialsFile = writeRawPluginDoc(t, malformed["credentials"])
		}, "plugin credentials:"},
		{"malformed trust", func(t *testing.T, cfg *config.Config) {
			cfg.PluginTrustFile = writeRawPluginDoc(t, malformed["trust"])
		}, "plugin trust:"},
		{"malformed lock", func(t *testing.T, cfg *config.Config) {
			cfg.PluginLockFile = writeRawPluginDoc(t, malformed["lock"])
		}, "plugin locks:"},
		{"missing credentials", func(t *testing.T, cfg *config.Config) {
			cfg.PluginCredentialsFile = filepath.Join(t.TempDir(), "absent.json")
		}, "plugin credentials:"},
		{"missing trust", func(t *testing.T, cfg *config.Config) {
			cfg.PluginTrustFile = filepath.Join(t.TempDir(), "absent.json")
		}, "plugin trust:"},
		{"non-regular credentials", func(t *testing.T, cfg *config.Config) {
			cfg.PluginCredentialsFile = t.TempDir()
		}, "plugin credentials:"},
		{"non-regular trust", func(t *testing.T, cfg *config.Config) {
			cfg.PluginTrustFile = t.TempDir()
		}, "plugin trust:"},
		{"non-regular lock", func(t *testing.T, cfg *config.Config) {
			cfg.PluginLockFile = t.TempDir()
		}, "plugin locks:"},
		{"bad rule pack", func(t *testing.T, cfg *config.Config) {
			dir := t.TempDir()
			if err := os.WriteFile(filepath.Join(dir, "bad.yaml"), []byte("listen: \":9999\"\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			cfg.PluginDir = dir
		}, "rule packs:"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := config.Default()
			tc.setup(t, cfg)
			docs, err := loadPluginDocuments(cfg)
			if err != nil {
				t.Fatalf("disabled boot opened a plugin document: %v", err)
			}
			if docs.credentials != nil || docs.trust != nil || docs.locks != nil {
				t.Fatalf("disabled boot loaded stores: %+v", docs)
			}
			if docs.cfg != cfg {
				t.Fatal("disabled boot merged or cloned the config")
			}
			cfg.PluginsEnabled = true
			if _, err := loadPluginDocuments(cfg); err == nil || !strings.Contains(err.Error(), tc.enabledClass) {
				t.Fatalf("enabled boot error = %v, want the fail-closed %q class", err, tc.enabledClass)
			}
		})
	}
}

func writeRawPluginDoc(t *testing.T, body string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "doc.json")
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

// TestLoadPluginDocumentsEnabledLoadsThePolicy is the enabled happy path: the
// seam loads the credential and trust stores, merges the packs and reads the
// committed locks (a missing lock document is empty committed state).
func TestLoadPluginDocumentsEnabledLoadsThePolicy(t *testing.T) {
	pub, key, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	cfg := config.Default()
	cfg.PluginsEnabled = true
	cfg.PluginDir = t.TempDir()
	cfg.PluginCredentialsFile = writePluginCredentialsFile(t, "scoped-enabled-fixture-credential")
	cfg.PluginTrustFile = writePluginTrust(t, pub)
	cfg.PluginLockFile = filepath.Join(t.TempDir(), "plugins.lock.json")
	pack := []byte("model_rules: []\n")
	if err := os.WriteFile(filepath.Join(cfg.PluginDir, "pack.yaml"), pack, 0o600); err != nil {
		t.Fatal(err)
	}
	// Configured trust requires a valid sidecar signature bound to the pack's
	// exact bytes, the same policy boot applies to every pack.
	sidecar := fmt.Sprintf(`{"signer":"release","signature":%q}`,
		hex.EncodeToString(ed25519.Sign(key, plugins.RulePackSigningPayload("pack.yaml", pack))))
	if err := os.WriteFile(filepath.Join(cfg.PluginDir, "pack.yaml.sig"), []byte(sidecar), 0o600); err != nil {
		t.Fatal(err)
	}
	docs, err := loadPluginDocuments(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if docs.credentials == nil || docs.credentials.Len() != 1 {
		t.Fatalf("credential store = %+v", docs.credentials)
	}
	if docs.trust == nil || !docs.trust.Configured() {
		t.Fatalf("trust store = %+v", docs.trust)
	}
	if docs.locks == nil {
		t.Fatal("lock store is nil")
	}
	if docs.cfg == cfg || len(docs.cfg.RulePackOrigins) != 1 {
		t.Fatalf("merged config = %+v", docs.cfg.RulePackOrigins)
	}
}

// TestDisabledPluginAdminRoutesRefuseEveryMutation drives the one registration
// owner with unconfigured storage: every mutation pattern answers 403 with the
// exact pluginDisabledMsg constant and one audit line, before any storage,
// body or action is read; GET /admin/plugins still answers the disabled status
// document; a multipart upload stages no temp file.
func TestDisabledPluginAdminRoutesRefuseEveryMutation(t *testing.T) {
	logs, restore := logtest.Capture()
	t.Cleanup(restore)
	cfg := pluginHandlerConfig()
	mux := http.NewServeMux()
	registerPluginAdminRoutes(mux, nil, cfg, nil, nil, nil, nil)

	mutations := []struct{ method, target, body string }{
		{http.MethodPost, "/admin/plugins", `{"action":"verify"}`},
		{http.MethodPost, "/admin/plugins", `{"action":"pin"}`},
		{http.MethodPost, "/admin/plugins", `{"action":"unknown"}`},
		{http.MethodPost, "/admin/plugins/install", `{"source":"github:owner/repo@v0.1.0"}`},
		{http.MethodPost, "/admin/plugins/install", `{"action":"install_inbox"}`},
		{http.MethodGet, "/admin/plugins/install", ""},
		{http.MethodPost, "/admin/plugins/uninstall", `{"id":"fixture"}`},
		{http.MethodGet, "/admin/plugins/updates/check?id=fixture", ""},
		{http.MethodPost, "/admin/plugins/update", `{"id":"fixture"}`},
		{http.MethodPost, "/admin/plugins/rollback", `{"id":"fixture"}`},
		{http.MethodDelete, "/admin/plugins", ""},
	}
	// No plugin dir is configured here, so any staging would have to land in
	// the process temp directory; the enabled-upload refusals scan plugin_dir.
	before := pluginUploadTempFiles(t, os.TempDir())
	for _, tc := range mutations {
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, pluginJSONRequest(tc.method, tc.target, tc.body))
		if rec.Code != http.StatusForbidden {
			t.Fatalf("%s %s status = %d: %s", tc.method, tc.target, rec.Code, rec.Body.String())
		}
		var body struct {
			Error string `json:"error"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
			t.Fatal(err)
		}
		if body.Error != pluginDisabledMsg {
			t.Fatalf("%s %s error = %q, want the exact constant %q", tc.method, tc.target, body.Error, pluginDisabledMsg)
		}
	}
	// A multipart upload refuses before any temp file is staged.
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, multipartPluginRequest(t, pluginArchiveBytes(t, "fixture", "0.1.0", "", nil)))
	if rec.Code != http.StatusForbidden {
		t.Fatalf("disabled multipart install status = %d: %s", rec.Code, rec.Body.String())
	}
	if after := pluginUploadTempFiles(t, os.TempDir()); len(after) != len(before) {
		t.Fatalf("disabled upload staged temp files: %v", after)
	}
	// One audit line per mutation, naming the route path; the status GET adds
	// none.
	logged := logs.String()
	if got := strings.Count(logged, "audit: plugin_disabled "); got != len(mutations)+1 {
		t.Fatalf("plugin_disabled audit lines = %d, want %d:\n%s", got, len(mutations)+1, logged)
	}
	for _, tc := range mutations {
		path := tc.target
		if i := strings.Index(path, "?"); i >= 0 {
			path = path[:i]
		}
		want := fmt.Sprintf("audit: plugin_disabled route=%q outcome=\"refused\"", path)
		if !strings.Contains(logged, want) {
			t.Errorf("missing audit line %q in:\n%s", want, logged)
		}
	}

	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, pluginJSONRequest(http.MethodGet, "/admin/plugins", ""))
	if rec.Code != http.StatusOK {
		t.Fatalf("disabled status GET = %d: %s", rec.Code, rec.Body.String())
	}
	var doc pluginStatusDoc
	if err := json.Unmarshal(rec.Body.Bytes(), &doc); err != nil {
		t.Fatal(err)
	}
	if doc.Status.Enabled || len(doc.Status.Modules) != 0 || doc.Config.Enabled || doc.Config.TrustConfigured {
		t.Fatalf("disabled status document = %+v", doc)
	}
	if got := strings.Count(logs.String(), "audit: plugin_disabled "); got != len(mutations)+1 {
		t.Fatalf("the status GET emitted a mutation audit line: %d lines", got)
	}
}

// TestDisabledPluginMutationsRefuseFullOperatorToken proves the refusal sits
// behind the operator gate: the full token is admitted by the gate and every
// mutation still answers the one 403 constant, while the status GET answers
// 200. The full operator token and MCP remain enabled while plugins are off.
func TestDisabledPluginMutationsRefuseFullOperatorToken(t *testing.T) {
	cfg := pluginHandlerConfig()
	gate := newOperatorGate(mcpEndpointToken, nil)
	mux, handler := newOperatorMux(gate, cfg)
	registerPluginAdminRoutes(mux, nil, cfg, nil, nil, nil, nil)
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)

	for _, target := range []string{"/admin/plugins", "/admin/plugins/install", "/admin/plugins/uninstall", "/admin/plugins/update", "/admin/plugins/rollback"} {
		request, err := http.NewRequest(http.MethodPost, server.URL+target, strings.NewReader(`{"action":"verify","id":"fixture"}`))
		if err != nil {
			t.Fatal(err)
		}
		request.Header.Set("Authorization", "Bearer "+mcpEndpointToken)
		request.Header.Set("Content-Type", "application/json")
		response, err := http.DefaultClient.Do(request)
		if err != nil {
			t.Fatal(err)
		}
		body, err := io.ReadAll(response.Body)
		response.Body.Close()
		if err != nil {
			t.Fatal(err)
		}
		if response.StatusCode != http.StatusForbidden || !strings.Contains(string(body), pluginDisabledMsg) {
			t.Fatalf("full-token POST %s = %d %q, want the 403 disabled constant", target, response.StatusCode, body)
		}
	}
	request, err := http.NewRequest(http.MethodGet, server.URL+"/admin/plugins", nil)
	if err != nil {
		t.Fatal(err)
	}
	request.Header.Set("Authorization", "Bearer "+mcpEndpointToken)
	response, err := http.DefaultClient.Do(request)
	if err != nil {
		t.Fatal(err)
	}
	response.Body.Close()
	if response.StatusCode != http.StatusOK {
		t.Fatalf("full-token disabled status GET = %d, want 200", response.StatusCode)
	}
}

// TestDisabledPluginScopedCredentialRefused is the admission revocation: the
// credential file itself is valid, but the disabled seam never loads it, so the
// gate's nil store refuses the scoped token at /mcp (and everywhere else) while
// the full operator token still initializes MCP.
func TestDisabledPluginScopedCredentialRefused(t *testing.T) {
	const scopedToken = "scoped-disabled-fixture-credential"
	path := writePluginCredentialsFile(t, scopedToken)
	if _, err := plugins.LoadCredentials(path); err != nil {
		t.Fatalf("the fixture credential file must be valid: %v", err)
	}
	cfg := config.Default()
	cfg.PluginCredentialsFile = path
	docs, err := loadPluginDocuments(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if docs.credentials != nil {
		t.Fatal("the disabled boot loaded the scoped credential store")
	}
	gate := newOperatorGateWithCredentials(mcpEndpointToken, docs.credentials, nil)
	mux, handler := newOperatorMux(gate, cfg)
	registerPluginAdminRoutes(mux, nil, cfg, nil, nil, nil, nil)
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)

	initialize := `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"probe","version":"0"}}}`
	post := func(target, token string) (int, string) {
		request, err := http.NewRequest(http.MethodPost, server.URL+target, strings.NewReader(initialize))
		if err != nil {
			t.Fatal(err)
		}
		request.Header.Set("Authorization", "Bearer "+token)
		request.Header.Set("Content-Type", "application/json")
		request.Header.Set("Accept", "application/json, text/event-stream")
		response, err := http.DefaultClient.Do(request)
		if err != nil {
			t.Fatal(err)
		}
		defer response.Body.Close()
		body, err := io.ReadAll(response.Body)
		if err != nil {
			t.Fatal(err)
		}
		return response.StatusCode, string(body)
	}
	if status, body := post("/mcp", scopedToken); status != http.StatusUnauthorized {
		t.Fatalf("scoped /mcp while disabled = %d %q, want the 401 refusal", status, body)
	}
	if status, body := post("/admin/plugins", scopedToken); status != http.StatusUnauthorized {
		t.Fatalf("scoped plugin route while disabled = %d %q, want the 401 refusal", status, body)
	}
	if status, body := post("/mcp", mcpEndpointToken); status != http.StatusOK || !strings.Contains(body, "serverInfo") {
		t.Fatalf("full-token /mcp while disabled = %d %q, want the enabled MCP surface", status, body)
	}
}

// TestEnabledPluginAdminRoutesUnchanged is the enabled-branch smoke: the one
// registration owner wires today's handlers when the platform is on.
func TestEnabledPluginAdminRoutesUnchanged(t *testing.T) {
	cfg := pluginDirConfig(t)
	cfg.PluginsEnabled = true
	runtime, err := plugins.NewRuntime(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = runtime.Close(context.Background()) })
	mux := http.NewServeMux()
	registerPluginAdminRoutes(mux, runtime, cfg, nil, nil, nil, nil)

	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, pluginJSONRequest(http.MethodGet, "/admin/plugins", ""))
	if rec.Code != http.StatusOK {
		t.Fatalf("enabled status GET = %d: %s", rec.Code, rec.Body.String())
	}
	var doc pluginStatusDoc
	if err := json.Unmarshal(rec.Body.Bytes(), &doc); err != nil {
		t.Fatal(err)
	}
	if !doc.Config.Enabled {
		t.Fatalf("enabled status document = %+v", doc)
	}
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, pluginJSONRequest(http.MethodPost, "/admin/plugins", `{"action":"verify"}`))
	if rec.Code != http.StatusOK {
		t.Fatalf("enabled verify = %d: %s", rec.Code, rec.Body.String())
	}
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, multipartPluginRequest(t, pluginArchiveBytes(t, "fixture", "0.1.0", "", nil)))
	if rec.Code != http.StatusOK {
		t.Fatalf("enabled install = %d: %s", rec.Code, rec.Body.String())
	}
}
