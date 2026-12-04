package main

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/LLM-4-People/millivolt/internal/config"
	"github.com/LLM-4-People/millivolt/internal/logging/logtest"
	"github.com/LLM-4-People/millivolt/internal/metrics"
	"github.com/LLM-4-People/millivolt/internal/plugins"
	"github.com/LLM-4-People/millivolt/internal/plugins/wasmfixture"
)

func pluginHandlerConfig() *config.Config {
	cfg := config.Default()
	cfg.PluginsEnabled = false
	cfg.PluginDir = ""
	return cfg
}

// pluginDirConfig wires a disposable plugin dir and a lock path outside it:
// the placement gate refuses a lock co-located with plugin_dir, so the
// fixture mirrors the operator-trusted layout (lock beside the config, not
// inside the attacker-writable plugin directory).
func pluginDirConfig(t *testing.T) *config.Config {
	t.Helper()
	cfg := pluginHandlerConfig()
	cfg.PluginDir = t.TempDir()
	cfg.PluginLockFile = filepath.Join(t.TempDir(), "plugins.lock.json")
	return cfg
}

func pluginArchiveBytes(t *testing.T, id, version string, signer string, key ed25519.PrivateKey) []byte {
	t.Helper()
	return pluginArchiveWithCapabilities(t, id, version, signer, key, "emit_metric")
}

func pluginArchiveWithCapabilities(t *testing.T, id, version string, signer string, key ed25519.PrivateKey, capabilities ...string) []byte {
	t.Helper()
	return pluginArchiveWithModule(t, id, version, signer, key, wasmfixture.Module(), capabilities...)
}

// pluginArchiveWithModule builds one archive whose manifest and digest match
// the supplied module bytes, so a caller can present a structurally valid
// package with module bytes the host cannot compile.
func pluginArchiveWithModule(t *testing.T, id, version string, signer string, key ed25519.PrivateKey, module []byte, capabilities ...string) []byte {
	t.Helper()
	sum := sha256.Sum256(module)
	m := plugins.PluginManifest{
		ID:           id,
		Version:      version,
		ABI:          "v1",
		MinMillivolt: "0.1.0",
		Capabilities: capabilities,
		Module:       plugins.PackageModuleName,
		ModuleSHA256: hex.EncodeToString(sum[:]),
		License:      "MIT",
		Signer:       signer,
	}
	if key != nil {
		m.Signature = hex.EncodeToString(ed25519.Sign(key, m.SigningPayload()))
	}
	manifest, err := json.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	// The producer owner builds every valid archive, so a format change
	// propagates to this fixture instead of drifting beside it (A6, R2-C22).
	raw, err := plugins.WritePackage(manifest, module)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func writePluginArchive(t *testing.T, dir, id string, raw []byte) string {
	t.Helper()
	path := filepath.Join(dir, id+".mvplugin")
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func writePluginTrust(t *testing.T, pub ed25519.PublicKey) string {
	t.Helper()
	body, err := json.Marshal(map[string]any{
		"keys": []map[string]string{{
			"id":             "release",
			"ed25519_public": hex.EncodeToString(pub),
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "trust.json")
	if err := os.WriteFile(path, body, 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

type pluginFakeSource struct {
	fetched plugins.FetchedPlugin
}

func (f pluginFakeSource) Fetch(context.Context, string) (plugins.FetchedPlugin, error) {
	return f.fetched, nil
}

func pluginFetchedFixture(t *testing.T, id, version string, key ed25519.PrivateKey) plugins.FetchedPlugin {
	t.Helper()
	raw := pluginArchiveBytes(t, id, version, "release", key)
	return plugins.FetchedPlugin{
		Raw:             raw,
		Source:          "github:owner/repo@" + version,
		ResolvedVersion: version,
	}
}

func multipartPluginRequest(t *testing.T, raw []byte) *http.Request {
	t.Helper()
	var body bytes.Buffer
	writer := multipart.NewWriter(&body)
	part, err := writer.CreateFormFile("file", "fixture.mvplugin")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := part.Write(raw); err != nil {
		t.Fatal(err)
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodPost, "/admin/plugins/install", &body)
	req.Header.Set("Content-Type", writer.FormDataContentType())
	return req
}

func pluginJSONRequest(method, target, body string) *http.Request {
	return httptest.NewRequest(method, target, strings.NewReader(body))
}

// TestPluginUploadCapsReferenceTheArchiveOwner pins the R1-29 link: the
// upload gates read the archive owner's byte cap plus the named multipart
// overhead, never a parallel literal. A re-hardcoded equal value passes
// today and drifts the moment the archive cap changes; this row reddens
// then, so the read gate and the upload gate cannot disagree.
func TestPluginUploadCapsReferenceTheArchiveOwner(t *testing.T) {
	if pluginFormFileCap != plugins.MaxPackageArchiveBytes {
		t.Fatalf("pluginFormFileCap = %d, want the archive owner cap %d",
			pluginFormFileCap, plugins.MaxPackageArchiveBytes)
	}
	if pluginMultipartOverhead <= 0 {
		t.Fatalf("pluginMultipartOverhead = %d, want a positive named allowance", pluginMultipartOverhead)
	}
	if pluginUploadBodyCap != plugins.MaxPackageArchiveBytes+pluginMultipartOverhead {
		t.Fatalf("pluginUploadBodyCap = %d, want the archive cap %d plus the multipart overhead %d",
			pluginUploadBodyCap, plugins.MaxPackageArchiveBytes, pluginMultipartOverhead)
	}
}

func TestAdminPluginsGetWithoutRuntime(t *testing.T) {
	rec := httptest.NewRecorder()
	handlePlugins(nil, pluginHandlerConfig(), nil, nil, nil).ServeHTTP(rec, pluginJSONRequest(http.MethodGet, "/admin/plugins", ""))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d: %s", rec.Code, rec.Body.String())
	}
	var doc pluginStatusDoc
	if err := json.Unmarshal(rec.Body.Bytes(), &doc); err != nil {
		t.Fatal(err)
	}
	if doc.Status.Enabled || len(doc.Status.Modules) != 0 || doc.Config.Enabled {
		t.Fatalf("doc = %+v", doc)
	}
}

// TestAdminPluginsDocumentTrustConfigured pins the availability fact the
// dashboard mirrors: the management document reports the boot-loaded trust
// store's Configured() state, the same fact the remote check handler gates
// on, so one owner answers whether the check is available (R2-C18).
func TestAdminPluginsDocumentTrustConfigured(t *testing.T) {
	cfg, trust, key := trustedPluginUpdateFixture(t)
	docFact := func(store *plugins.Trust) bool {
		rec := httptest.NewRecorder()
		handlePlugins(nil, cfg, nil, store, nil).ServeHTTP(rec, pluginJSONRequest(http.MethodGet, "/admin/plugins", ""))
		if rec.Code != http.StatusOK {
			t.Fatalf("document status = %d: %s", rec.Code, rec.Body.String())
		}
		var doc struct {
			Config struct {
				TrustConfigured bool `json:"trust_configured"`
			} `json:"config"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &doc); err != nil {
			t.Fatal(err)
		}
		return doc.Config.TrustConfigured
	}
	if !docFact(trust) {
		t.Fatal("a configured trust store must report trust_configured=true in the management document")
	}
	if docFact(nil) {
		t.Fatal("an unconfigured trust store must report trust_configured=false in the management document")
	}
	// The check handler gates on the same fact: the configured store serves
	// the check, the nil store refuses it with the trust-required 403.
	source := pluginFakeSource{fetched: pluginFetchedFixture(t, "fixture", "0.2.0", key)}
	rec := httptest.NewRecorder()
	handlePluginUpdatesCheck(cfg, trust, source).ServeHTTP(rec, pluginJSONRequest(http.MethodGet, "/admin/plugins/updates/check?id=fixture", ""))
	if rec.Code != http.StatusOK {
		t.Fatalf("configured-trust check status = %d: %s", rec.Code, rec.Body.String())
	}
	rec = httptest.NewRecorder()
	handlePluginUpdatesCheck(cfg, nil, source).ServeHTTP(rec, pluginJSONRequest(http.MethodGet, "/admin/plugins/updates/check?id=fixture", ""))
	if rec.Code != http.StatusForbidden {
		t.Fatalf("unconfigured-trust check status = %d: %s", rec.Code, rec.Body.String())
	}
}

// TestAdminPluginsDocumentInboxCap pins V-FN2: the management document
// delivers the inbox scan's bulk bound from the one server constant
// (maxInboxEntries), so the install dialog copy reads a server fact instead
// of a hand-copied literal that drifts when the cap changes. The disabled
// status document carries the same fact: one builder answers both arms.
func TestAdminPluginsDocumentInboxCap(t *testing.T) {
	getCap := func(h http.Handler) int {
		t.Helper()
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, pluginJSONRequest(http.MethodGet, "/admin/plugins", ""))
		if rec.Code != http.StatusOK {
			t.Fatalf("document status = %d: %s", rec.Code, rec.Body.String())
		}
		var doc struct {
			Config struct {
				InboxCap int `json:"inbox_cap"`
			} `json:"config"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &doc); err != nil {
			t.Fatal(err)
		}
		return doc.Config.InboxCap
	}
	if got := getCap(handlePlugins(nil, pluginHandlerConfig(), nil, nil, nil)); got != maxInboxEntries {
		t.Fatalf("enabled-arm inbox_cap = %d, want the scan gate constant %d", got, maxInboxEntries)
	}
	mux := http.NewServeMux()
	registerPluginAdminRoutes(mux, nil, pluginHandlerConfig(), nil, nil, nil, nil)
	if got := getCap(mux); got != maxInboxEntries {
		t.Fatalf("disabled-arm inbox_cap = %d, want the scan gate constant %d", got, maxInboxEntries)
	}
}

// TestAdminPluginsVerifyRefusesDisabledPlatform is the RB3 second arm, now
// owned by the H3 registration gate: with plugins disabled every mutation
// pattern - verify included - maps to the one pluginDisabledHandler, so the
// action refuses with the uniform 403 constant before any body or storage is
// read, instead of reporting a policy it cannot apply.
func TestAdminPluginsVerifyRefusesDisabledPlatform(t *testing.T) {
	pub, _, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	cfg := pluginDirConfig(t)
	cfg.PluginTrustFile = writePluginTrust(t, pub)
	trust, err := plugins.LoadTrust(cfg.PluginTrustFile)
	if err != nil {
		t.Fatal(err)
	}
	writePluginArchive(t, cfg.PluginDir, "unsigned", pluginArchiveBytes(t, "unsigned", "0.1.0", "", nil))

	mux := http.NewServeMux()
	registerPluginAdminRoutes(mux, nil, cfg, nil, trust, nil, nil)
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, pluginJSONRequest(http.MethodPost, "/admin/plugins", `{"action":"verify"}`))
	if rec.Code != http.StatusForbidden {
		t.Fatalf("disabled-platform verify status = %d: %s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), pluginDisabledMsg) {
		t.Fatalf("disabled-platform verify body = %q, want %q", rec.Body.String(), pluginDisabledMsg)
	}
}

// TestAdminPluginsVerifyAppliesGuestShape proves the handler reaches the one
// Verify owner that applies the compile/export pre-flight: a structurally
// valid package whose module bytes are not WASM is reported not ok rather
// than answered with an error or an all-ok report.
func TestAdminPluginsVerifyAppliesGuestShape(t *testing.T) {
	cfg := pluginDirConfig(t)
	writePluginArchive(t, cfg.PluginDir, "shape", pluginArchiveWithModule(t, "shape", "0.1.0", "", nil, []byte("this is not wasm at all"), "log"))
	runtime, err := plugins.NewRuntime(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = runtime.Close(context.Background()) })

	rec := httptest.NewRecorder()
	handlePlugins(runtime, cfg, nil, nil, nil).ServeHTTP(rec, pluginJSONRequest(http.MethodPost, "/admin/plugins", `{"action":"verify"}`))
	if rec.Code != http.StatusOK {
		t.Fatalf("verify status = %d: %s", rec.Code, rec.Body.String())
	}
	var report plugins.VerifyReport
	if err := json.Unmarshal(rec.Body.Bytes(), &report); err != nil {
		t.Fatal(err)
	}
	if report.OK || len(report.Modules) != 1 || !strings.Contains(report.Modules[0].Detail, "compile") {
		t.Fatalf("verify report = %+v, want the non-WASM module refused", report)
	}
}

// TestAdminPluginsVerifyAndPinAreGlobal pins the honest global semantics: one
// verify reports every module in the directory and one pin records every
// module's digest. There is no per-id variant (the PR's per-row illusion).
func TestAdminPluginsVerifyAndPinAreGlobal(t *testing.T) {
	cfg := pluginDirConfig(t)
	writePluginArchive(t, cfg.PluginDir, "alpha", pluginArchiveBytes(t, "alpha", "0.1.0", "", nil))
	writePluginArchive(t, cfg.PluginDir, "beta", pluginArchiveBytes(t, "beta", "0.2.0", "", nil))
	runtime, err := plugins.NewRuntime(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = runtime.Close(context.Background()) })
	h := handlePlugins(runtime, cfg, nil, nil, nil)

	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, pluginJSONRequest(http.MethodPost, "/admin/plugins", `{"action":"verify"}`))
	if rec.Code != http.StatusOK {
		t.Fatalf("verify status = %d: %s", rec.Code, rec.Body.String())
	}
	var report plugins.VerifyReport
	if err := json.Unmarshal(rec.Body.Bytes(), &report); err != nil {
		t.Fatal(err)
	}
	if !report.OK || len(report.Modules) != 2 {
		t.Fatalf("global verify report = %+v", report)
	}

	// The lock document does not exist yet: the global pin creates it.
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, pluginJSONRequest(http.MethodPost, "/admin/plugins", `{"action":"pin"}`))
	if rec.Code != http.StatusOK {
		t.Fatalf("pin status = %d: %s", rec.Code, rec.Body.String())
	}
	var pinned struct {
		Pinned          []string `json:"pinned"`
		RestartRequired bool     `json:"restart_required"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &pinned); err != nil {
		t.Fatal(err)
	}
	if len(pinned.Pinned) != 2 {
		t.Fatalf("global pin response = %+v", pinned)
	}
	// The pin report carries the same restart fact as every other mutator:
	// the running process keeps its loaded pins, so applying the new pin file
	// always takes a restart (F18b). The dashboard consumes this field instead
	// of hardcoding the restart truth.
	if !pinned.RestartRequired {
		t.Fatalf("pin response restart_required = false, want true: %+v", pinned)
	}
	locks, err := plugins.LoadLocks(cfg.PluginLockFile)
	if err != nil {
		t.Fatal(err)
	}
	if len(locks.Pins) != 2 {
		t.Fatalf("pins = %+v", locks.Pins)
	}
}

func TestAdminPluginsRejectsUnknownActionAndMethod(t *testing.T) {
	h := handlePlugins(nil, pluginHandlerConfig(), nil, nil, nil)

	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, pluginJSONRequest(http.MethodPost, "/admin/plugins", `{"action":"enable"}`))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("unknown action status = %d", rec.Code)
	}

	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, pluginJSONRequest(http.MethodDelete, "/admin/plugins", ""))
	if rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("DELETE status = %d", rec.Code)
	}
	if got := rec.Header().Get("Allow"); got != "GET, POST" {
		t.Fatalf("Allow = %q", got)
	}
}

func TestAdminPluginsRejectsMalformedAndOversizedAction(t *testing.T) {
	h := handlePlugins(nil, pluginHandlerConfig(), nil, nil, nil)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, pluginJSONRequest(http.MethodPost, "/admin/plugins", `{"action":`))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("malformed action status = %d", rec.Code)
	}
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, pluginJSONRequest(http.MethodPost, "/admin/plugins", `{"action":"`+strings.Repeat("x", pluginActionBodyCap)+`"}`))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("oversized action status = %d", rec.Code)
	}
}

func TestAdminPluginsPinRequiresLockFile(t *testing.T) {
	cfg := pluginHandlerConfig()
	cfg.PluginDir = t.TempDir()
	rec := httptest.NewRecorder()
	handlePlugins(nil, cfg, nil, nil, nil).ServeHTTP(rec, pluginJSONRequest(http.MethodPost, "/admin/plugins", `{"action":"pin"}`))
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "plugin_lock_file") {
		t.Fatalf("pin without lock file: %d %s", rec.Code, rec.Body.String())
	}
}

// TestAdminPluginsPinNilRuntimeRefuses pins the server-side fact the R3-C4
// availability mirror reflects: with the platform disabled the boot leaves
// the runtime nil, and Pin refuses through the nil arm even when dir and
// lock file are configured. The dashboard disables plugin-pin on the
// boot-bound enabled gate instead of offering a button into this refusal.
func TestAdminPluginsPinNilRuntimeRefuses(t *testing.T) {
	cfg := pluginDirConfig(t)
	rec := httptest.NewRecorder()
	handlePlugins(nil, cfg, nil, nil, nil).ServeHTTP(rec, pluginJSONRequest(http.MethodPost, "/admin/plugins", `{"action":"pin"}`))
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "plugin dir is required") {
		t.Fatalf("nil-runtime pin with configured storage: %d %s", rec.Code, rec.Body.String())
	}
}

// TestPluginMutationStatus is the L11 classification pin: the one status owner
// every plugin admin arm shares maps the core's typed domain refusal to 400 and
// a commit/storage/unknown operational fault to 500, including wrapped causes.
func TestPluginMutationStatus(t *testing.T) {
	commit := &plugins.CommitError{Err: fmt.Errorf("lock write failed")}
	pathErr := &fs.PathError{Op: "write", Path: "fixture", Err: os.ErrPermission}
	linkErr := &os.LinkError{Op: "rename", Old: "a", New: "b", Err: os.ErrPermission}
	sysErr := &os.SyscallError{Syscall: "write", Err: os.ErrPermission}
	domain := plugins.NewRefusal(errors.New("plugin is not installed"))
	for _, tc := range []struct {
		name string
		err  error
		want int
	}{
		{"typed domain refusal", domain, http.StatusBadRequest},
		{"wrapped domain refusal", fmt.Errorf("update: %w", domain), http.StatusBadRequest},
		{"unknown operational failure", errors.New("unexpected operational failure"), http.StatusInternalServerError},
		{"wrapped unknown failure", fmt.Errorf("fetch: %w", errors.New("upstream unavailable")), http.StatusInternalServerError},
		{"URL transport timeout", &url.Error{Op: "Get", URL: "https://fixture.invalid", Err: context.DeadlineExceeded}, http.StatusInternalServerError},
		{"commit failure", commit, http.StatusInternalServerError},
		{"wrapped commit failure", fmt.Errorf("update: %w", commit), http.StatusInternalServerError},
		{"raw path error", pathErr, http.StatusInternalServerError},
		{"wrapped path error", fmt.Errorf("plugin locks %q: %w", "x", pathErr), http.StatusInternalServerError},
		{"link error", linkErr, http.StatusInternalServerError},
		{"syscall error", sysErr, http.StatusInternalServerError},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := pluginMutationStatus(tc.err); got != tc.want {
				t.Fatalf("pluginMutationStatus(%v) = %d, want %d", tc.err, got, tc.want)
			}
		})
	}
}

// TestAdminPluginStorageCommitIs500 is the L11 wire proof: a lock-document
// commit failure is a server fault (500), not a client refusal (400). Every
// mutator that commits the lock runs through commitFailure and the one status
// owner. The lock parent is read-only after fixture setup, so reads and policy
// checks succeed while the atomic replacement fails with a filesystem cause.
func TestAdminPluginStorageCommitIs500(t *testing.T) {
	installFixture := func(t *testing.T, cfg *config.Config) {
		t.Helper()
		rec := httptest.NewRecorder()
		handlePluginInstall(cfg, nil, nil).ServeHTTP(rec, multipartPluginRequest(t, pluginArchiveBytes(t, "fixture", "0.1.0", "", nil)))
		if rec.Code != http.StatusOK {
			t.Fatalf("fixture install: %d %s", rec.Code, rec.Body.String())
		}
	}
	for _, tc := range []struct {
		name  string
		setup func(*testing.T) (*config.Config, http.Handler, *http.Request)
	}{
		{"install", func(t *testing.T) (*config.Config, http.Handler, *http.Request) {
			cfg := pluginDirConfig(t)
			return cfg, handlePluginInstall(cfg, nil, nil), multipartPluginRequest(t, pluginArchiveBytes(t, "fixture", "0.1.0", "", nil))
		}},
		{"uninstall", func(t *testing.T) (*config.Config, http.Handler, *http.Request) {
			cfg := pluginDirConfig(t)
			installFixture(t, cfg)
			return cfg, handlePluginUninstall(cfg), pluginJSONRequest(http.MethodPost, "/admin/plugins/uninstall", `{"id":"fixture"}`)
		}},
		{"update", func(t *testing.T) (*config.Config, http.Handler, *http.Request) {
			cfg, trust, key := trustedPluginUpdateFixture(t)
			source := pluginFakeSource{fetched: pluginFetchedFixture(t, "fixture", "0.2.0", key)}
			return cfg, handlePluginUpdate(nil, cfg, trust, source), pluginJSONRequest(http.MethodPost, "/admin/plugins/update", `{"id":"fixture","source":"github:owner/repo@0.2.0"}`)
		}},
		{"rollback", func(t *testing.T) (*config.Config, http.Handler, *http.Request) {
			cfg, trust, key := trustedPluginUpdateFixture(t)
			source := pluginFakeSource{fetched: pluginFetchedFixture(t, "fixture", "0.2.0", key)}
			rec := httptest.NewRecorder()
			handlePluginUpdate(nil, cfg, trust, source).ServeHTTP(rec, pluginJSONRequest(http.MethodPost, "/admin/plugins/update", `{"id":"fixture","source":"github:owner/repo@0.2.0"}`))
			if rec.Code != http.StatusOK {
				t.Fatalf("fixture update: %d %s", rec.Code, rec.Body.String())
			}
			return cfg, handlePluginRollback(nil, cfg, trust), pluginJSONRequest(http.MethodPost, "/admin/plugins/rollback", `{"id":"fixture"}`)
		}},
		{"pin", func(t *testing.T) (*config.Config, http.Handler, *http.Request) {
			cfg := pluginDirConfig(t)
			writePluginArchive(t, cfg.PluginDir, "fixture", pluginArchiveBytes(t, "fixture", "0.1.0", "", nil))
			return cfg, handlePlugins(newPluginMutationRuntime(t), cfg, nil, nil, nil), pluginJSONRequest(http.MethodPost, "/admin/plugins", `{"action":"pin"}`)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg, handler, req := tc.setup(t)
			lockDir := filepath.Dir(cfg.PluginLockFile)
			if err := os.Chmod(lockDir, 0o500); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = os.Chmod(lockDir, 0o700) })
			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, req)
			if rec.Code != http.StatusInternalServerError {
				t.Fatalf("%s commit failure status = %d, want 500: %s", tc.name, rec.Code, rec.Body.String())
			}
		})
	}
}

func TestAdminPluginInstallUploadAndUninstall(t *testing.T) {
	cfg := pluginDirConfig(t)

	rec := httptest.NewRecorder()
	handlePluginInstall(cfg, nil, nil).ServeHTTP(rec, multipartPluginRequest(t, pluginArchiveBytes(t, "fixture", "0.1.0", "", nil)))
	if rec.Code != http.StatusOK {
		t.Fatalf("install status = %d: %s", rec.Code, rec.Body.String())
	}
	var report plugins.InstallReport
	if err := json.Unmarshal(rec.Body.Bytes(), &report); err != nil {
		t.Fatal(err)
	}
	if report.ID != "fixture" || report.Version != "0.1.0" {
		t.Fatalf("report = %+v", report)
	}
	if _, err := os.Stat(filepath.Join(cfg.PluginDir, "fixture.mvplugin")); err != nil {
		t.Fatal(err)
	}

	rec = httptest.NewRecorder()
	handlePluginUninstall(cfg).ServeHTTP(rec, pluginJSONRequest(http.MethodPost, "/admin/plugins/uninstall", `{"id":"fixture"}`))
	if rec.Code != http.StatusOK {
		t.Fatalf("uninstall status = %d: %s", rec.Code, rec.Body.String())
	}
	if _, err := os.Stat(filepath.Join(cfg.PluginDir, "fixture.mvplugin")); !os.IsNotExist(err) {
		t.Fatalf("archive survived uninstall: %v", err)
	}
}

// TestAdminPluginUploadStagesOnThePluginVolume proves upload staging follows
// the destination volume: a valid upload installs even when the process temp
// directory is unusable, because the staging file is created beside plugin_dir
// (M6). The earlier TMPDIR staging refused archives the plugin volume could
// hold, and a hardened deployment's small /tmp tmpfs capped the upload below
// the documented archive limit.
func TestAdminPluginUploadStagesOnThePluginVolume(t *testing.T) {
	cfg := pluginDirConfig(t)
	t.Setenv("TMPDIR", filepath.Join(t.TempDir(), "absent"))
	rec := httptest.NewRecorder()
	handlePluginInstall(cfg, nil, nil).ServeHTTP(rec, multipartPluginRequest(t, pluginArchiveBytes(t, "fixture", "0.1.0", "", nil)))
	if rec.Code != http.StatusOK {
		t.Fatalf("install with unusable TMPDIR status = %d: %s", rec.Code, rec.Body.String())
	}
	// The committed archive is the only directory entry: the suffix-less
	// staging file was consumed and cleaned up, never left beside it.
	entries, err := os.ReadDir(cfg.PluginDir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 || entries[0].Name() != "fixture.mvplugin" {
		t.Fatalf("plugin dir entries = %v, want only the committed archive", entries)
	}
}

func TestAdminPluginInstallUploadRefusals(t *testing.T) {
	cfg := pluginDirConfig(t)
	h := handlePluginInstall(cfg, nil, nil)

	// Malformed multipart body.
	rec := httptest.NewRecorder()
	req := pluginJSONRequest(http.MethodPost, "/admin/plugins/install", "this is not multipart")
	req.Header.Set("Content-Type", "multipart/form-data; boundary=xyz")
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("malformed multipart status = %d", rec.Code)
	}

	// Two file parts: exactly one archive per upload.
	var two bytes.Buffer
	writer := multipart.NewWriter(&two)
	for _, name := range []string{"a.mvplugin", "b.mvplugin"} {
		part, err := writer.CreateFormFile("file", name)
		if err != nil {
			t.Fatal(err)
		}
		part.Write(pluginArchiveBytes(t, "fixture", "0.1.0", "", nil))
	}
	writer.Close()
	rec = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodPost, "/admin/plugins/install", &two)
	req.Header.Set("Content-Type", writer.FormDataContentType())
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("two-file upload status = %d", rec.Code)
	}

	// Wrong extension and no file part.
	for _, body := range []struct {
		name     string
		filename string
		field    string
	}{
		{"wrong extension", "fixture.zip", "file"},
		{"no file part", "", "note"},
	} {
		var buf bytes.Buffer
		writer := multipart.NewWriter(&buf)
		if body.field == "file" {
			part, err := writer.CreateFormFile("file", body.filename)
			if err != nil {
				t.Fatal(err)
			}
			part.Write(pluginArchiveBytes(t, "fixture", "0.1.0", "", nil))
		} else {
			writer.WriteField("note", "hello")
		}
		writer.Close()
		rec = httptest.NewRecorder()
		req = httptest.NewRequest(http.MethodPost, "/admin/plugins/install", &buf)
		req.Header.Set("Content-Type", writer.FormDataContentType())
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("%s status = %d", body.name, rec.Code)
		}
	}

	// Wrong method.
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, pluginJSONRequest(http.MethodGet, "/admin/plugins/install", ""))
	if rec.Code != http.StatusMethodNotAllowed || rec.Header().Get("Allow") != "POST" {
		t.Fatalf("GET install: %d Allow=%q", rec.Code, rec.Header().Get("Allow"))
	}

	// Unconfigured dir/lock.
	rec = httptest.NewRecorder()
	handlePluginInstall(pluginHandlerConfig(), nil, nil).ServeHTTP(rec, multipartPluginRequest(t, pluginArchiveBytes(t, "fixture", "0.1.0", "", nil)))
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "plugin_dir") {
		t.Fatalf("unconfigured install: %d %s", rec.Code, rec.Body.String())
	}
}

// TestAdminPluginUploadOversizedRefused streams one file part past the upload
// cap (archive cap plus the named multipart overhead) and proves the refusal
// and the temp-file cleanup on the over-cap path.
func TestAdminPluginUploadOversizedRefused(t *testing.T) {
	cfg := pluginDirConfig(t)
	before := pluginUploadTempFiles(t, cfg.PluginDir)
	pr, pw := io.Pipe()
	writer := multipart.NewWriter(pw)
	go func() {
		part, err := writer.CreateFormFile("file", "big.mvplugin")
		if err != nil {
			pw.CloseWithError(err)
			return
		}
		zeros := make([]byte, 1<<20)
		for written := 0; written <= pluginUploadBodyCap; written += len(zeros) {
			if _, err := part.Write(zeros); err != nil {
				break
			}
		}
		writer.Close()
		pw.Close()
	}()
	req := httptest.NewRequest(http.MethodPost, "/admin/plugins/install", pr)
	req.Header.Set("Content-Type", writer.FormDataContentType())
	rec := httptest.NewRecorder()
	handlePluginInstall(cfg, nil, nil).ServeHTTP(rec, req)
	pr.Close()
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("oversized upload status = %d: %s", rec.Code, rec.Body.String())
	}
	if after := pluginUploadTempFiles(t, cfg.PluginDir); len(after) != len(before) {
		t.Fatalf("oversized upload leaked temp files: %v", after)
	}
	if _, err := os.Stat(filepath.Join(cfg.PluginDir, "big.mvplugin")); !os.IsNotExist(err) {
		t.Fatalf("oversized upload installed an archive: %v", err)
	}
}

// TestAdminPluginUploadBodyCapRefused is the R6-C9 regression for the request
// body cap itself: the over-cap test above is answered by the per-part file
// cap (32 MiB) before the body cap (archive cap plus multipart overhead) is
// consulted, so deleting the body cap left that test green. Here every part
// stays far under the file cap and only the multipart envelope pushes the body
// past the body cap, so the refusal can come from the body cap alone. The cap
// refuses before any file part is staged, so no temp file can exist here; the
// staged-file leak protection is owned by TestAdminPluginUploadCleanupOnRefusal.
func TestAdminPluginUploadBodyCapRefused(t *testing.T) {
	cfg := pluginDirConfig(t)
	pr, pw := io.Pipe()
	writer := multipart.NewWriter(pw)
	go func() {
		// Each 1 MiB non-file part is drained and skipped by the handler; the
		// envelope needs more than pluginUploadBodyCap of them to cross the
		// body cap with no file part anywhere near the file cap.
		chunk := make([]byte, 1<<20)
		for written := 0; written <= pluginUploadBodyCap; {
			part, err := writer.CreateFormField("padding")
			if err != nil {
				pw.CloseWithError(err)
				return
			}
			if _, err := part.Write(chunk); err != nil {
				return
			}
			written += len(chunk)
		}
		writer.Close()
		pw.Close()
	}()
	req := httptest.NewRequest(http.MethodPost, "/admin/plugins/install", pr)
	req.Header.Set("Content-Type", writer.FormDataContentType())
	rec := httptest.NewRecorder()
	handlePluginInstall(cfg, nil, nil).ServeHTTP(rec, req)
	pr.Close()
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("over-cap body status = %d: %s", rec.Code, rec.Body.String())
	}
	// The refusal must come from the body cap, not from the no-file-part
	// refusal: without the cap the handler drains every padding part and
	// answers "invalid plugin upload" with the same 400.
	if !strings.Contains(rec.Body.String(), "request body too large") {
		t.Fatalf("over-cap body must report the body cap: %s", rec.Body.String())
	}
}

// TestAdminPluginUploadCleanupOnRefusal proves the cleanup defer registered
// before the part loop removes the staged temp file on the second-file
// refusal path (the PR leaked it, R1-36).
func TestAdminPluginUploadCleanupOnRefusal(t *testing.T) {
	cfg := pluginDirConfig(t)
	before := pluginUploadTempFiles(t, cfg.PluginDir)
	var buf bytes.Buffer
	writer := multipart.NewWriter(&buf)
	for _, name := range []string{"a.mvplugin", "b.mvplugin"} {
		part, err := writer.CreateFormFile("file", name)
		if err != nil {
			t.Fatal(err)
		}
		part.Write(pluginArchiveBytes(t, "fixture", "0.1.0", "", nil))
	}
	writer.Close()
	req := httptest.NewRequest(http.MethodPost, "/admin/plugins/install", &buf)
	req.Header.Set("Content-Type", writer.FormDataContentType())
	rec := httptest.NewRecorder()
	handlePluginInstall(cfg, nil, nil).ServeHTTP(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("two-file upload status = %d", rec.Code)
	}
	if after := pluginUploadTempFiles(t, cfg.PluginDir); len(after) != len(before) {
		t.Fatalf("refused upload leaked temp files: %v", after)
	}
}

// pluginUploadTempFiles lists the upload staging entries in dir. Staging
// lives beside plugin_dir (M6), so the enabled-upload refusals scan the
// destination volume; a caller with no configured plugin dir scans the
// process temp directory to prove nothing stages there either.
func pluginUploadTempFiles(t *testing.T, dir string) []string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), "millivolt-plugin-upload-") {
			out = append(out, entry.Name())
		}
	}
	return out
}

func TestAdminPluginInstallRequiresDownloadsForSource(t *testing.T) {
	cfg := pluginDirConfig(t)
	rec := httptest.NewRecorder()
	handlePluginInstall(cfg, nil, nil).ServeHTTP(rec, pluginJSONRequest(http.MethodPost, "/admin/plugins/install", `{"source":"github:owner/repo@v0.1.0"}`))
	if rec.Code != http.StatusForbidden {
		t.Fatalf("status = %d: %s", rec.Code, rec.Body.String())
	}
}

func TestAdminPluginSourceInstallRequiresTrust(t *testing.T) {
	cfg := pluginDirConfig(t)
	cfg.PluginDownloadsEnabled = true
	_, key, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	source := pluginFakeSource{fetched: pluginFetchedFixture(t, "fixture", "0.1.0", key)}
	rec := httptest.NewRecorder()
	handlePluginInstall(cfg, nil, source).ServeHTTP(rec, pluginJSONRequest(http.MethodPost, "/admin/plugins/install", `{"source":"github:owner/repo@v0.1.0"}`))
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "trust") {
		t.Fatalf("status = %d: %s", rec.Code, rec.Body.String())
	}
	trust, err := plugins.LoadTrust(writePluginTrust(t, key.Public().(ed25519.PublicKey)))
	if err != nil {
		t.Fatal(err)
	}
	rec = httptest.NewRecorder()
	handlePluginInstall(cfg, trust, source).ServeHTTP(rec, pluginJSONRequest(http.MethodPost, "/admin/plugins/install", `{"source":"github:owner/repo@v0.1.0"}`))
	if rec.Code != http.StatusOK {
		t.Fatalf("trusted source install status = %d: %s", rec.Code, rec.Body.String())
	}
}

func TestAdminPluginInstallSourceAndActionExclusion(t *testing.T) {
	cfg := pluginDirConfig(t)
	cfg.PluginInboxDir = t.TempDir()
	h := handlePluginInstall(cfg, nil, nil)
	for _, body := range []string{
		`{"source":"github:owner/repo@v0.1.0","action":"install_inbox"}`,
		`{"action":"unknown"}`,
		`{}`,
		`{"source":`,
	} {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, pluginJSONRequest(http.MethodPost, "/admin/plugins/install", body))
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("body %q status = %d", body, rec.Code)
		}
	}
}

func inboxRequest(t *testing.T) *http.Request {
	t.Helper()
	return pluginJSONRequest(http.MethodPost, "/admin/plugins/install", `{"action":"install_inbox"}`)
}

func TestAdminPluginInboxScanInstallsValidFileAndKeepsInvalid(t *testing.T) {
	cfg := pluginDirConfig(t)
	cfg.PluginInboxDir = t.TempDir()

	writePluginArchive(t, cfg.PluginInboxDir, "inbox-fixture", pluginArchiveBytes(t, "inbox-fixture", "0.1.0", "", nil))
	invalid := filepath.Join(cfg.PluginInboxDir, "broken.mvplugin")
	if err := os.WriteFile(invalid, []byte("not an archive"), 0o600); err != nil {
		t.Fatal(err)
	}

	rec := httptest.NewRecorder()
	handlePluginInstall(cfg, nil, nil).ServeHTTP(rec, inboxRequest(t))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d: %s", rec.Code, rec.Body.String())
	}
	var report inboxInstallReport
	if err := json.Unmarshal(rec.Body.Bytes(), &report); err != nil {
		t.Fatal(err)
	}
	if report.Scanned != 2 || len(report.Installed) != 1 || len(report.Failed) != 1 || !report.RestartRequired {
		t.Fatalf("report = %+v", report)
	}
	if report.Installed[0].ID != "inbox-fixture" {
		t.Fatalf("installed = %+v", report.Installed[0])
	}
	if _, err := os.Stat(filepath.Join(cfg.PluginDir, "inbox-fixture.mvplugin")); err != nil {
		t.Fatalf("active archive missing: %v", err)
	}
	if raw, err := os.ReadFile(invalid); err != nil || string(raw) != "not an archive" {
		t.Fatalf("invalid inbox file changed or vanished: %q, %v", raw, err)
	}
}

// TestAdminPluginInboxScanConsumesInstalledArchives proves the inbox is a
// queue, not a shelf: a committed install removes its inbox file after the
// audit receipt, so a rescan reports no new work instead of an
// already-installed failure and the 16-entry cap never accumulates consumed
// archives (M11). Invalid files stay in place, covered by the sibling test.
func TestAdminPluginInboxScanConsumesInstalledArchives(t *testing.T) {
	cfg := pluginDirConfig(t)
	cfg.PluginInboxDir = t.TempDir()
	inboxPath := writePluginArchive(t, cfg.PluginInboxDir, "inbox-fixture", pluginArchiveBytes(t, "inbox-fixture", "0.1.0", "", nil))

	scan := func() inboxInstallReport {
		t.Helper()
		rec := httptest.NewRecorder()
		handlePluginInstall(cfg, nil, nil).ServeHTTP(rec, inboxRequest(t))
		if rec.Code != http.StatusOK {
			t.Fatalf("inbox scan status = %d: %s", rec.Code, rec.Body.String())
		}
		var report inboxInstallReport
		if err := json.Unmarshal(rec.Body.Bytes(), &report); err != nil {
			t.Fatal(err)
		}
		return report
	}

	first := scan()
	if first.Scanned != 1 || len(first.Installed) != 1 || len(first.Failed) != 0 || !first.RestartRequired {
		t.Fatalf("first scan = %+v, want one committed install", first)
	}
	if _, err := os.Stat(inboxPath); !os.IsNotExist(err) {
		t.Fatalf("installed inbox archive survived the scan: %v", err)
	}
	second := scan()
	if second.Scanned != 0 || len(second.Installed) != 0 || len(second.Failed) != 0 || second.RestartRequired {
		t.Fatalf("second scan = %+v, want no new work and no failure", second)
	}
}

func TestAdminPluginInboxScanRejectsSymlink(t *testing.T) {
	cfg := pluginDirConfig(t)
	cfg.PluginInboxDir = t.TempDir()

	target := writePluginArchive(t, cfg.PluginInboxDir, "target", pluginArchiveBytes(t, "target", "0.1.0", "", nil))
	link := filepath.Join(cfg.PluginInboxDir, "linked.mvplugin")
	if err := os.Symlink(target, link); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}

	rec := httptest.NewRecorder()
	handlePluginInstall(cfg, nil, nil).ServeHTTP(rec, inboxRequest(t))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d: %s", rec.Code, rec.Body.String())
	}
	var report inboxInstallReport
	if err := json.Unmarshal(rec.Body.Bytes(), &report); err != nil {
		t.Fatal(err)
	}
	if len(report.Failed) != 1 || report.Failed[0].File != "linked.mvplugin" || report.Failed[0].Error != "not a regular file" {
		t.Fatalf("symlink not rejected: %+v", report.Failed)
	}
}

func TestAdminPluginInboxScanBounding(t *testing.T) {
	cfg := pluginDirConfig(t)
	cfg.PluginInboxDir = t.TempDir()
	for i := 0; i <= maxInboxEntries; i++ {
		name := fmt.Sprintf("entry-%02d.mvplugin", i)
		if err := os.WriteFile(filepath.Join(cfg.PluginInboxDir, name), []byte("bad"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	rec := httptest.NewRecorder()
	handlePluginInstall(cfg, nil, nil).ServeHTTP(rec, inboxRequest(t))
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "more than") {
		t.Fatalf("bounded scan status = %d: %s", rec.Code, rec.Body.String())
	}
}

func TestAdminPluginInboxRequiresConfiguration(t *testing.T) {
	cfg := pluginDirConfig(t)
	rec := httptest.NewRecorder()
	handlePluginInstall(cfg, nil, nil).ServeHTTP(rec, inboxRequest(t))
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "plugin_inbox_dir") {
		t.Fatalf("status = %d: %s", rec.Code, rec.Body.String())
	}
}

func TestAdminPluginUninstallRefusals(t *testing.T) {
	cfg := pluginDirConfig(t)
	h := handlePluginUninstall(cfg)
	for _, body := range []string{`{"id":"../escape"}`, `{"id":"absent"}`, `{}`, `{"id":`} {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, pluginJSONRequest(http.MethodPost, "/admin/plugins/uninstall", body))
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("body %q status = %d: %s", body, rec.Code, rec.Body.String())
		}
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, pluginJSONRequest(http.MethodGet, "/admin/plugins/uninstall", ""))
	if rec.Code != http.StatusMethodNotAllowed || rec.Header().Get("Allow") != "POST" {
		t.Fatalf("GET uninstall: %d Allow=%q", rec.Code, rec.Header().Get("Allow"))
	}
	rec = httptest.NewRecorder()
	handlePluginUninstall(pluginHandlerConfig()).ServeHTTP(rec, pluginJSONRequest(http.MethodPost, "/admin/plugins/uninstall", `{"id":"fixture"}`))
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "plugin_dir") {
		t.Fatalf("unconfigured uninstall: %d %s", rec.Code, rec.Body.String())
	}
}

// trustedPluginUpdateFixture installs one signed archive through the source
// installer under configured trust, so the committed state carries a GitHub
// source line, and returns the config, trust store and signing key.
func trustedPluginUpdateFixture(t *testing.T) (*config.Config, *plugins.Trust, ed25519.PrivateKey) {
	t.Helper()
	cfg := pluginDirConfig(t)
	cfg.PluginDownloadsEnabled = true
	pub, key, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	cfg.PluginTrustFile = writePluginTrust(t, pub)
	trust, err := plugins.LoadTrust(cfg.PluginTrustFile)
	if err != nil {
		t.Fatal(err)
	}
	source := pluginFakeSource{fetched: pluginFetchedFixture(t, "fixture", "0.1.0", key)}
	rec := httptest.NewRecorder()
	handlePluginInstall(cfg, trust, source).ServeHTTP(rec, pluginJSONRequest(http.MethodPost, "/admin/plugins/install", `{"source":"github:owner/repo@0.1.0"}`))
	if rec.Code != http.StatusOK {
		t.Fatalf("fixture install: %d %s", rec.Code, rec.Body.String())
	}
	return cfg, trust, key
}

func TestAdminPluginUpdatesCheck(t *testing.T) {
	cfg, trust, key := trustedPluginUpdateFixture(t)
	source := pluginFakeSource{fetched: pluginFetchedFixture(t, "fixture", "0.2.0", key)}
	h := handlePluginUpdatesCheck(cfg, trust, source)

	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, pluginJSONRequest(http.MethodGet, "/admin/plugins/updates/check?id=fixture", ""))
	if rec.Code != http.StatusOK {
		t.Fatalf("check status = %d: %s", rec.Code, rec.Body.String())
	}
	var doc struct {
		Candidates []plugins.UpdateCandidate `json:"candidates"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &doc); err != nil {
		t.Fatal(err)
	}
	if len(doc.Candidates) != 1 || doc.Candidates[0].Version != "0.2.0" {
		t.Fatalf("candidates = %+v", doc.Candidates)
	}

	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, pluginJSONRequest(http.MethodPost, "/admin/plugins/updates/check?id=fixture", ""))
	if rec.Code != http.StatusMethodNotAllowed || rec.Header().Get("Allow") != "GET" {
		t.Fatalf("POST check: %d Allow=%q", rec.Code, rec.Header().Get("Allow"))
	}
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, pluginJSONRequest(http.MethodGet, "/admin/plugins/updates/check", ""))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("missing id status = %d", rec.Code)
	}
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, pluginJSONRequest(http.MethodGet, "/admin/plugins/updates/check?id=absent", ""))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("unknown id status = %d", rec.Code)
	}

	cfg.PluginDownloadsEnabled = false
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, pluginJSONRequest(http.MethodGet, "/admin/plugins/updates/check?id=fixture", ""))
	if rec.Code != http.StatusForbidden {
		t.Fatalf("downloads-disabled check status = %d", rec.Code)
	}
	cfg.PluginDownloadsEnabled = true
	rec = httptest.NewRecorder()
	handlePluginUpdatesCheck(cfg, nil, source).ServeHTTP(rec, pluginJSONRequest(http.MethodGet, "/admin/plugins/updates/check?id=fixture", ""))
	if rec.Code != http.StatusForbidden || !strings.Contains(rec.Body.String(), "plugin_trust_file") {
		t.Fatalf("trust-required check status = %d: %s", rec.Code, rec.Body.String())
	}
}

func TestAdminPluginUpdateAndRollback(t *testing.T) {
	cfg, trust, key := trustedPluginUpdateFixture(t)
	cfg.PluginsEnabled = true
	source := pluginFakeSource{fetched: pluginFetchedFixture(t, "fixture", "0.2.0", key)}
	runtime, err := plugins.NewRuntime(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = runtime.Close(context.Background()) })
	runtime.SetLockPath(cfg.PluginLockFile)
	locks, err := plugins.LoadLocks(cfg.PluginLockFile)
	if err != nil {
		t.Fatal(err)
	}
	if err := runtime.LoadDirWithPolicy(context.Background(), cfg.PluginDir, trust, locks); err != nil {
		t.Fatal(err)
	}

	rec := httptest.NewRecorder()
	handlePluginUpdate(runtime, cfg, trust, source).ServeHTTP(rec, pluginJSONRequest(http.MethodPost, "/admin/plugins/update", `{"id":"fixture","source":"github:owner/repo@latest"}`))
	if rec.Code != http.StatusOK {
		t.Fatalf("update status = %d: %s", rec.Code, rec.Body.String())
	}
	var report plugins.UpdateReport
	if err := json.Unmarshal(rec.Body.Bytes(), &report); err != nil {
		t.Fatal(err)
	}
	if report.FromVersion != "0.1.0" || report.ToVersion != "0.2.0" || !report.RestartRequired {
		t.Fatalf("update report = %+v", report)
	}

	rec = httptest.NewRecorder()
	handlePluginRollback(runtime, cfg, trust).ServeHTTP(rec, pluginJSONRequest(http.MethodPost, "/admin/plugins/rollback", `{"id":"fixture"}`))
	if rec.Code != http.StatusOK {
		t.Fatalf("rollback status = %d: %s", rec.Code, rec.Body.String())
	}
	var rollback plugins.RollbackReport
	if err := json.Unmarshal(rec.Body.Bytes(), &rollback); err != nil {
		t.Fatal(err)
	}
	if rollback.Version != "0.1.0" || rollback.RestartRequired {
		t.Fatalf("rollback to running bytes report = %+v, want restart_required false", rollback)
	}

	rec = httptest.NewRecorder()
	handlePlugins(runtime, cfg, nil, trust, nil).ServeHTTP(rec, pluginJSONRequest(http.MethodGet, "/admin/plugins", ""))
	if rec.Code != http.StatusOK {
		t.Fatalf("status after rollback = %d: %s", rec.Code, rec.Body.String())
	}
	var doc pluginInstallDoc
	if err := json.Unmarshal(rec.Body.Bytes(), &doc); err != nil {
		t.Fatal(err)
	}
	if doc.RestartPending || len(doc.Installs) != 1 {
		t.Fatalf("settled rollback document = %+v", doc)
	}
	entry := doc.Installs[0]
	if entry.Staged != "" || !entry.RollbackAvailable || entry.RollbackDirection != "rollforward" ||
		entry.RollbackVersion != "0.2.0" || entry.RollbackArchiveSHA256 == "" || !entry.RollbackRestartRequired {
		t.Fatalf("retained roll-forward projection = %+v", entry)
	}
}

func TestAdminPluginUpdateRefusals(t *testing.T) {
	cfg, trust, key := trustedPluginUpdateFixture(t)
	source := pluginFakeSource{fetched: pluginFetchedFixture(t, "fixture", "0.2.0", key)}
	h := handlePluginUpdate(nil, cfg, trust, source)

	for _, body := range []string{`{}`, `{"id":`, `{"id":"absent"}`} {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, pluginJSONRequest(http.MethodPost, "/admin/plugins/update", body))
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("body %q status = %d", body, rec.Code)
		}
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, pluginJSONRequest(http.MethodGet, "/admin/plugins/update", ""))
	if rec.Code != http.StatusMethodNotAllowed || rec.Header().Get("Allow") != "POST" {
		t.Fatalf("GET update: %d Allow=%q", rec.Code, rec.Header().Get("Allow"))
	}
	cfg.PluginDownloadsEnabled = false
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, pluginJSONRequest(http.MethodPost, "/admin/plugins/update", `{"id":"fixture"}`))
	if rec.Code != http.StatusForbidden {
		t.Fatalf("downloads-disabled update status = %d", rec.Code)
	}
	cfg.PluginDownloadsEnabled = true

	// Capability growth needs the explicit confirmation boolean.
	grownSource := pluginFakeSource{fetched: pluginFetchedWithCapabilities(t, "fixture", "0.3.0", key, "emit_metric", "read:records")}
	rec = httptest.NewRecorder()
	handlePluginUpdate(nil, cfg, trust, grownSource).ServeHTTP(rec, pluginJSONRequest(http.MethodPost, "/admin/plugins/update", `{"id":"fixture","source":"github:owner/repo@latest"}`))
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "capabilities") {
		t.Fatalf("capability growth status = %d: %s", rec.Code, rec.Body.String())
	}
	rec = httptest.NewRecorder()
	handlePluginUpdate(nil, cfg, trust, grownSource).ServeHTTP(rec, pluginJSONRequest(http.MethodPost, "/admin/plugins/update", `{"id":"fixture","source":"github:owner/repo@latest","confirm_capability_change":true}`))
	if rec.Code != http.StatusOK {
		t.Fatalf("confirmed capability growth status = %d: %s", rec.Code, rec.Body.String())
	}
}

func pluginFetchedWithCapabilities(t *testing.T, id, version string, key ed25519.PrivateKey, capabilities ...string) plugins.FetchedPlugin {
	t.Helper()
	raw := pluginArchiveWithCapabilities(t, id, version, "release", key, capabilities...)
	return plugins.FetchedPlugin{
		Raw:             raw,
		Source:          "github:owner/repo@" + version,
		ResolvedVersion: version,
	}
}

func TestAdminPluginRollbackRefusals(t *testing.T) {
	cfg, trust, _ := trustedPluginUpdateFixture(t)
	h := handlePluginRollback(nil, cfg, trust)
	for _, body := range []string{`{}`, `{"id":`, `{"id":"absent"}`, `{"id":"fixture"}`} {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, pluginJSONRequest(http.MethodPost, "/admin/plugins/rollback", body))
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("body %q status = %d: %s", body, rec.Code, rec.Body.String())
		}
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, pluginJSONRequest(http.MethodGet, "/admin/plugins/rollback", ""))
	if rec.Code != http.StatusMethodNotAllowed || rec.Header().Get("Allow") != "POST" {
		t.Fatalf("GET rollback: %d Allow=%q", rec.Code, rec.Header().Get("Allow"))
	}
}

// TestAdminPluginMethodRefusalsAudited is the R7-C10 regression: every plugin
// management route answers a wrong-method request with a JSON 405 through the
// shared method-gate owner, and the refusal writes its audit line like every
// other refused outcome (docs/routes.md promises it). The status, the Allow
// header and the JSON content type are asserted unchanged.
func TestAdminPluginMethodRefusalsAudited(t *testing.T) {
	buf, restore := logtest.Capture()
	t.Cleanup(restore)
	cfg := pluginHandlerConfig()
	for _, tc := range []struct {
		route  string
		allow  string
		reason string
		handle http.Handler
	}{
		{"plugin_install", "POST", "POST only (request was DELETE)", handlePluginInstall(cfg, nil, nil)},
		{"plugin_uninstall", "POST", "POST only (request was DELETE)", handlePluginUninstall(cfg)},
		{"plugin_updates_check", "GET", "GET only (request was DELETE)", handlePluginUpdatesCheck(cfg, nil, nil)},
		{"plugin_update", "POST", "POST only (request was DELETE)", handlePluginUpdate(nil, cfg, nil, nil)},
		{"plugin_rollback", "POST", "POST only (request was DELETE)", handlePluginRollback(nil, cfg, nil)},
		{"plugin_manage", "GET, POST", "GET, POST only (request was DELETE)", handlePlugins(nil, cfg, nil, nil, nil)},
	} {
		t.Run(tc.route, func(t *testing.T) {
			rec := httptest.NewRecorder()
			tc.handle.ServeHTTP(rec, pluginJSONRequest(http.MethodDelete, "/admin/plugins/x", ""))
			if rec.Code != http.StatusMethodNotAllowed || rec.Header().Get("Allow") != tc.allow {
				t.Fatalf("status = %d Allow = %q, want 405 and %q", rec.Code, rec.Header().Get("Allow"), tc.allow)
			}
			if got := rec.Header().Get("Content-Type"); !strings.HasPrefix(got, "application/json") {
				t.Fatalf("Content-Type = %q, want application/json", got)
			}
			want := fmt.Sprintf(`audit: %s outcome="refused" reason=%q`, tc.route, tc.reason)
			if !strings.Contains(buf.String(), want) {
				t.Fatalf("missing audit line %q in:\n%s", want, buf.String())
			}
		})
	}
}

// TestAdminPluginRefusalAuditLines is the R8-C2 regression: every
// transport-level plugin refusal (a malformed request shape or an unmet
// precondition) writes exactly one audit line naming its route with the same
// static reason the JSON body carries, so docs/routes.md's "every outcome"
// promise holds for the request-shape arms too. Each row drives one handler
// call under its own log capture.
func TestAdminPluginRefusalAuditLines(t *testing.T) {
	overCap := strings.Repeat("a", pluginActionBodyCap+1)
	storage := pluginHandlerConfig()
	storage.PluginDir, storage.PluginLockFile = t.TempDir(), filepath.Join(t.TempDir(), "locks.json")
	plain := pluginHandlerConfig()
	// storage has a configured trust and downloads enabled, so the rows that
	// reach a later arm (the check's id arm, the download guards' far side)
	// are answered by that arm and not by the guard before it. noDownloads
	// shares the trust and leaves downloads off for the three guard rows.
	storage.PluginDownloadsEnabled = true
	_, key, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	storage.PluginTrustFile = writePluginTrust(t, key.Public().(ed25519.PublicKey))
	trusted, err := plugins.LoadTrust(storage.PluginTrustFile)
	if err != nil {
		t.Fatal(err)
	}
	noDownloads := *storage
	noDownloads.PluginDownloadsEnabled = false
	for _, tc := range []struct {
		name    string
		route   string
		status  int
		method  string
		target  string
		body    string
		message string
		cfg     *config.Config
		trust   *plugins.Trust
		handle  func(cfg *config.Config, trust *plugins.Trust) http.Handler
	}{
		// POST /admin/plugins (manage).
		{"manage invalid json", "plugin_manage", http.StatusBadRequest, http.MethodPost, "/admin/plugins", "{", "invalid plugin request", plain, nil,
			func(cfg *config.Config, _ *plugins.Trust) http.Handler { return handlePlugins(nil, cfg, nil, nil, nil) }},
		{"manage over cap body", "plugin_manage", http.StatusBadRequest, http.MethodPost, "/admin/plugins", overCap, "invalid plugin request", plain, nil,
			func(cfg *config.Config, _ *plugins.Trust) http.Handler { return handlePlugins(nil, cfg, nil, nil, nil) }},
		{"manage unknown action", "plugin_manage", http.StatusBadRequest, http.MethodPost, "/admin/plugins", `{"action":"purge"}`, "action must be verify or pin", plain, nil,
			func(cfg *config.Config, _ *plugins.Trust) http.Handler { return handlePlugins(nil, cfg, nil, nil, nil) }},
		{"manage unknown field", "plugin_manage", http.StatusBadRequest, http.MethodPost, "/admin/plugins", `{"action":"verify","extra":1}`, "invalid plugin request", plain, nil,
			func(cfg *config.Config, _ *plugins.Trust) http.Handler { return handlePlugins(nil, cfg, nil, nil, nil) }},
		{"manage pin without lock file", "plugin_manage", http.StatusBadRequest, http.MethodPost, "/admin/plugins", `{"action":"pin"}`, "plugin_lock_file is not configured", plain, nil,
			func(cfg *config.Config, _ *plugins.Trust) http.Handler { return handlePlugins(nil, cfg, nil, nil, nil) }},
		// POST /admin/plugins/install.
		{"install invalid json", "plugin_install", http.StatusBadRequest, http.MethodPost, "/admin/plugins/install", "{", "invalid plugin request", storage, nil,
			func(cfg *config.Config, _ *plugins.Trust) http.Handler { return handlePluginInstall(cfg, nil, nil) }},
		{"install empty body", "plugin_install", http.StatusBadRequest, http.MethodPost, "/admin/plugins/install", "", "invalid plugin request", storage, nil,
			func(cfg *config.Config, _ *plugins.Trust) http.Handler { return handlePluginInstall(cfg, nil, nil) }},
		{"install over cap body", "plugin_install", http.StatusBadRequest, http.MethodPost, "/admin/plugins/install", overCap, "invalid plugin request", storage, nil,
			func(cfg *config.Config, _ *plugins.Trust) http.Handler { return handlePluginInstall(cfg, nil, nil) }},
		{"install unknown action", "plugin_install", http.StatusBadRequest, http.MethodPost, "/admin/plugins/install", `{"action":"purge"}`, "unknown plugin action", storage, nil,
			func(cfg *config.Config, _ *plugins.Trust) http.Handler { return handlePluginInstall(cfg, nil, nil) }},
		{"install source and action together", "plugin_install", http.StatusBadRequest, http.MethodPost, "/admin/plugins/install", `{"action":"install_inbox","source":"github:o/r@1.0.0"}`, "source and action are mutually exclusive", storage, nil,
			func(cfg *config.Config, _ *plugins.Trust) http.Handler { return handlePluginInstall(cfg, nil, nil) }},
		{"install empty source", "plugin_install", http.StatusBadRequest, http.MethodPost, "/admin/plugins/install", `{"source":""}`, "source is required", storage, nil,
			func(cfg *config.Config, _ *plugins.Trust) http.Handler { return handlePluginInstall(cfg, nil, nil) }},
		{"install storage unconfigured", "plugin_install", http.StatusBadRequest, http.MethodPost, "/admin/plugins/install", `{"source":"github:o/r@1.0.0"}`, pluginStorageUnconfiguredMsg, plain, nil,
			func(cfg *config.Config, _ *plugins.Trust) http.Handler { return handlePluginInstall(cfg, nil, nil) }},
		{"install downloads disabled", "plugin_install", http.StatusForbidden, http.MethodPost, "/admin/plugins/install", `{"source":"github:o/r@1.0.0"}`, pluginDownloadsDisabledMsg, &noDownloads, nil,
			func(cfg *config.Config, _ *plugins.Trust) http.Handler { return handlePluginInstall(cfg, nil, nil) }},
		// POST /admin/plugins/uninstall.
		{"uninstall invalid json", "plugin_uninstall", http.StatusBadRequest, http.MethodPost, "/admin/plugins/uninstall", "{", "id is required", storage, nil,
			func(cfg *config.Config, _ *plugins.Trust) http.Handler { return handlePluginUninstall(cfg) }},
		{"uninstall missing id", "plugin_uninstall", http.StatusBadRequest, http.MethodPost, "/admin/plugins/uninstall", `{}`, "id is required", storage, nil,
			func(cfg *config.Config, _ *plugins.Trust) http.Handler { return handlePluginUninstall(cfg) }},
		{"uninstall storage unconfigured", "plugin_uninstall", http.StatusBadRequest, http.MethodPost, "/admin/plugins/uninstall", `{"id":"fixture"}`, pluginStorageUnconfiguredMsg, plain, nil,
			func(cfg *config.Config, _ *plugins.Trust) http.Handler { return handlePluginUninstall(cfg) }},
		// GET /admin/plugins/updates/check.
		{"check downloads disabled", "plugin_updates_check", http.StatusForbidden, http.MethodGet, "/admin/plugins/updates/check?id=fixture", "", pluginDownloadsDisabledMsg, &noDownloads, nil,
			func(cfg *config.Config, trust *plugins.Trust) http.Handler {
				return handlePluginUpdatesCheck(cfg, trust, nil)
			}},
		{"check trust file missing", "plugin_updates_check", http.StatusForbidden, http.MethodGet, "/admin/plugins/updates/check?id=fixture", "", "plugin_trust_file is required for remote plugin checks", storage, nil,
			func(cfg *config.Config, trust *plugins.Trust) http.Handler {
				return handlePluginUpdatesCheck(cfg, trust, nil)
			}},
		{"check missing id", "plugin_updates_check", http.StatusBadRequest, http.MethodGet, "/admin/plugins/updates/check", "", "id is required", storage, trusted,
			func(cfg *config.Config, trust *plugins.Trust) http.Handler {
				return handlePluginUpdatesCheck(cfg, trust, nil)
			}},
		// POST /admin/plugins/update.
		{"update invalid json", "plugin_update", http.StatusBadRequest, http.MethodPost, "/admin/plugins/update", "{", "id is required", storage, nil,
			func(cfg *config.Config, _ *plugins.Trust) http.Handler { return handlePluginUpdate(nil, cfg, nil, nil) }},
		{"update missing id", "plugin_update", http.StatusBadRequest, http.MethodPost, "/admin/plugins/update", `{}`, "id is required", storage, nil,
			func(cfg *config.Config, _ *plugins.Trust) http.Handler { return handlePluginUpdate(nil, cfg, nil, nil) }},
		{"update downloads disabled", "plugin_update", http.StatusForbidden, http.MethodPost, "/admin/plugins/update", `{"id":"fixture"}`, pluginDownloadsDisabledMsg, &noDownloads, nil,
			func(cfg *config.Config, _ *plugins.Trust) http.Handler { return handlePluginUpdate(nil, cfg, nil, nil) }},
		// POST /admin/plugins/rollback.
		{"rollback invalid json", "plugin_rollback", http.StatusBadRequest, http.MethodPost, "/admin/plugins/rollback", "{", "id is required", storage, nil,
			func(cfg *config.Config, _ *plugins.Trust) http.Handler { return handlePluginRollback(nil, cfg, nil) }},
		{"rollback missing id", "plugin_rollback", http.StatusBadRequest, http.MethodPost, "/admin/plugins/rollback", `{}`, "id is required", storage, nil,
			func(cfg *config.Config, _ *plugins.Trust) http.Handler { return handlePluginRollback(nil, cfg, nil) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			buf, restore := logtest.Capture()
			defer restore()
			rec := httptest.NewRecorder()
			tc.handle(tc.cfg, tc.trust).ServeHTTP(rec, pluginJSONRequest(tc.method, tc.target, tc.body))
			if rec.Code != tc.status {
				t.Errorf("status = %d, want %d: %s", rec.Code, tc.status, rec.Body.String())
			}
			wantBody := fmt.Sprintf(`{"error":%q}`, tc.message)
			if got := strings.TrimSpace(rec.Body.String()); got != wantBody {
				t.Errorf("body = %s, want %s", got, wantBody)
			}
			want := fmt.Sprintf(`audit: %s outcome="refused" reason=%q`, tc.route, tc.message)
			if lines := strings.Count(buf.String(), "audit:"); lines != 1 {
				t.Errorf("audit lines = %d, want exactly 1 (%q)", lines, want)
			}
			if !strings.Contains(buf.String(), want) {
				t.Errorf("missing audit line %q in:\n%s", want, buf.String())
			}
		})
	}
}

// TestAdminPluginMutationAuditLines proves every operator plugin mutation
// emits one audit line through the shared audit owner with action, identity
// and outcome (R1-27).
func TestAdminPluginMutationAuditLines(t *testing.T) {
	buf, restore := logtest.Capture()
	t.Cleanup(restore)

	cfg, trust, key := trustedPluginUpdateFixture(t)
	source := pluginFakeSource{fetched: pluginFetchedFixture(t, "fixture", "0.2.0", key)}

	// R7-C9: the check fetches remotely on the operator's behalf, so both of
	// its outcomes write an audit line like every other mutating arm.
	rec := httptest.NewRecorder()
	handlePluginUpdatesCheck(cfg, trust, source).ServeHTTP(rec, pluginJSONRequest(http.MethodGet, "/admin/plugins/updates/check?id=fixture", ""))
	if rec.Code != http.StatusOK {
		t.Fatalf("updates check: %d %s", rec.Code, rec.Body.String())
	}
	rec = httptest.NewRecorder()
	handlePluginUpdatesCheck(cfg, trust, source).ServeHTTP(rec, pluginJSONRequest(http.MethodGet, "/admin/plugins/updates/check?id=missing", ""))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("refused updates check: %d %s", rec.Code, rec.Body.String())
	}

	rec = httptest.NewRecorder()
	handlePluginUpdate(nil, cfg, trust, source).ServeHTTP(rec, pluginJSONRequest(http.MethodPost, "/admin/plugins/update", `{"id":"fixture","source":"github:owner/repo@latest"}`))
	if rec.Code != http.StatusOK {
		t.Fatalf("update: %d %s", rec.Code, rec.Body.String())
	}
	rec = httptest.NewRecorder()
	handlePluginRollback(nil, cfg, trust).ServeHTTP(rec, pluginJSONRequest(http.MethodPost, "/admin/plugins/rollback", `{"id":"fixture"}`))
	if rec.Code != http.StatusOK {
		t.Fatalf("rollback: %d %s", rec.Code, rec.Body.String())
	}
	runtime, err := plugins.NewRuntime(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = runtime.Close(context.Background()) })
	rec = httptest.NewRecorder()
	handlePlugins(runtime, cfg, nil, nil, nil).ServeHTTP(rec, pluginJSONRequest(http.MethodPost, "/admin/plugins", `{"action":"pin"}`))
	if rec.Code != http.StatusOK {
		t.Fatalf("pin: %d %s", rec.Code, rec.Body.String())
	}
	rec = httptest.NewRecorder()
	handlePlugins(runtime, cfg, nil, nil, nil).ServeHTTP(rec, pluginJSONRequest(http.MethodPost, "/admin/plugins", `{"action":"verify"}`))
	if rec.Code != http.StatusOK {
		t.Fatalf("verify: %d %s", rec.Code, rec.Body.String())
	}
	rec = httptest.NewRecorder()
	handlePluginUninstall(cfg).ServeHTTP(rec, pluginJSONRequest(http.MethodPost, "/admin/plugins/uninstall", `{"id":"fixture"}`))
	if rec.Code != http.StatusOK {
		t.Fatalf("uninstall: %d %s", rec.Code, rec.Body.String())
	}

	logged := buf.String()
	for _, want := range []string{
		`audit: plugin_install id="fixture"`,
		`audit: plugin_updates_check id="fixture" outcome="ok" candidates="1"`,
		`audit: plugin_updates_check id="missing" outcome="refused"`,
		`audit: plugin_update id="fixture" from="0.1.0" to="0.2.0" outcome="ok"`,
		`audit: plugin_rollback id="fixture" version="0.1.0" outcome="ok"`,
		`audit: plugin_pin outcome="ok"`,
		`audit: plugin_verify outcome="ok"`,
		`audit: plugin_uninstall id="fixture" outcome="ok"`,
	} {
		if !strings.Contains(logged, want) {
			t.Errorf("missing audit line %q in:\n%s", want, logged)
		}
	}
	// No credential material rides an audit line: the trust file path is
	// configuration, but a token value must never appear.
	if strings.Contains(logged, "ed25519_public") {
		t.Errorf("audit lines leaked key material:\n%s", logged)
	}
}

// pluginInstallDoc decodes the H4/M7 management-document contract through its
// JSON shape, so the test pins what the dashboard consumes.
type pluginInstallDoc struct {
	Status struct {
		Modules []struct {
			ID            string `json:"id"`
			Managed       bool   `json:"managed"`
			ArchiveSHA256 string `json:"archive_sha256"`
		} `json:"modules"`
	} `json:"status"`
	Config struct {
		RulePacks []config.RulePackOrigin `json:"rule_packs"`
	} `json:"config"`
	Installs []struct {
		ID                      string `json:"id"`
		Version                 string `json:"version"`
		Source                  string `json:"source"`
		Loaded                  bool   `json:"loaded"`
		LoadedVersion           string `json:"loaded_version"`
		Staged                  string `json:"staged"`
		RollbackAvailable       bool   `json:"rollback_available"`
		RollbackDirection       string `json:"rollback_direction"`
		RollbackVersion         string `json:"rollback_version"`
		RollbackArchiveSHA256   string `json:"rollback_archive_sha256"`
		RollbackRestartRequired bool   `json:"rollback_restart_required"`
	} `json:"installs"`
	RestartPending bool   `json:"restart_pending"`
	InstallsError  string `json:"installs_error"`
}

// TestAdminPluginsDocumentCommittedInstalls is the H4 status-document
// regression: the management document projects the committed install set
// against the boot-loaded modules, one fresh lock read per request. A
// committed-but-not-loaded install stages a load, a version change stages the
// new version over the loaded one, and a removed record stages the unload of
// the still-running managed module. A corrupt lock document is installs_error
// (never a silent empty set), a missing document is empty committed state,
// and a disabled platform opens no plugin document at all (H3).
func TestAdminPluginsDocumentCommittedInstalls(t *testing.T) {
	cfg := pluginDirConfig(t)
	cfg.PluginsEnabled = true
	writePluginArchive(t, cfg.PluginDir, "alpha", pluginArchiveBytes(t, "alpha", "0.1.0", "", nil))
	runtime, err := plugins.NewRuntime(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = runtime.Close(context.Background()) })
	runtime.SetLockPath(cfg.PluginLockFile)
	locks, err := plugins.LoadLocks(cfg.PluginLockFile)
	if err != nil {
		t.Fatal(err)
	}
	if err := runtime.LoadDirWithPolicy(context.Background(), cfg.PluginDir, nil, locks); err != nil {
		t.Fatal(err)
	}
	h := handlePlugins(runtime, cfg, nil, nil, nil)
	getDoc := func() pluginInstallDoc {
		t.Helper()
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, pluginJSONRequest(http.MethodGet, "/admin/plugins", ""))
		if rec.Code != http.StatusOK {
			t.Fatalf("status GET = %d: %s", rec.Code, rec.Body.String())
		}
		var doc pluginInstallDoc
		if err := json.Unmarshal(rec.Body.Bytes(), &doc); err != nil {
			t.Fatal(err)
		}
		return doc
	}
	install := func(id, version string) plugins.InstallState {
		return plugins.InstallState{
			Version: version, Archive: plugins.PackageArchiveName(id),
			Source: "github:owner/repo@v" + version, ResolvedVersion: version,
			ArchiveSHA256: strings.Repeat("b", 64), InstalledAt: time.Now().UTC().Format(time.RFC3339),
		}
	}

	// Boot adoption recorded alpha: loaded, managed, settled, no pending.
	doc := getDoc()
	if len(doc.Installs) != 1 || doc.RestartPending || doc.InstallsError != "" {
		t.Fatalf("settled document = %+v", doc)
	}
	a := doc.Installs[0]
	if a.ID != "alpha" || !a.Loaded || a.LoadedVersion != "0.1.0" || a.Version != "0.1.0" || a.Staged != "" {
		t.Fatalf("settled install = %+v", a)
	}
	if len(doc.Status.Modules) != 1 || !doc.Status.Modules[0].Managed || doc.Status.Modules[0].ArchiveSHA256 == "" {
		t.Fatalf("boot-loaded module must be managed with its archive digest: %+v", doc.Status.Modules)
	}

	// A same-version replacement with different bytes remains staged after a
	// fresh status read; version equality alone cannot prove capability equality.
	state, _ := locks.Install("alpha")
	loadedDigest := doc.Status.Modules[0].ArchiveSHA256
	if state.ArchiveSHA256 != loadedDigest {
		t.Fatalf("boot install digest = %q, loaded digest = %q", state.ArchiveSHA256, loadedDigest)
	}
	state.ArchiveSHA256 = strings.Repeat("c", 64)
	if err := locks.SetPin(state.Archive, state.ArchiveSHA256); err != nil {
		t.Fatal(err)
	}
	if err := locks.SetInstall("alpha", state); err != nil {
		t.Fatal(err)
	}
	if err := locks.Save(cfg.PluginLockFile); err != nil {
		t.Fatal(err)
	}
	doc = getDoc()
	a = doc.Installs[0]
	if a.Staged != "load" || a.Version != "0.1.0" || a.LoadedVersion != "0.1.0" || !doc.RestartPending {
		t.Fatalf("same-version byte replacement install = %+v (pending %v)", a, doc.RestartPending)
	}

	// A committed-but-not-loaded install stages a load; the document follows
	// the lock on the next request (a fresh read, never a boot cache).
	if err := locks.SetInstall("beta", install("beta", "0.2.0")); err != nil {
		t.Fatal(err)
	}
	if err := locks.Save(cfg.PluginLockFile); err != nil {
		t.Fatal(err)
	}
	doc = getDoc()
	if !doc.RestartPending || len(doc.Installs) != 2 {
		t.Fatalf("staged-load document = %+v", doc)
	}
	b := doc.Installs[1]
	if b.ID != "beta" || b.Loaded || b.Staged != "load" || b.Version != "0.2.0" || b.Source != "github:owner/repo@v0.2.0" {
		t.Fatalf("staged install = %+v", b)
	}

	// An update stages the committed version over the loaded one.
	state, _ = locks.Install("alpha")
	state.Version = "0.3.0"
	if err := locks.SetInstall("alpha", state); err != nil {
		t.Fatal(err)
	}
	if err := locks.Save(cfg.PluginLockFile); err != nil {
		t.Fatal(err)
	}
	doc = getDoc()
	a = doc.Installs[0]
	if a.Staged != "load" || a.Version != "0.3.0" || a.LoadedVersion != "0.1.0" || !a.Loaded || !doc.RestartPending {
		t.Fatalf("staged-update install = %+v (pending %v)", a, doc.RestartPending)
	}

	// Removing the record stages the unload of the still-loaded module; the
	// boot-captured managed fact survives the removal.
	locks.RemoveInstall("alpha")
	if err := locks.Save(cfg.PluginLockFile); err != nil {
		t.Fatal(err)
	}
	doc = getDoc()
	a = doc.Installs[0]
	if a.ID != "alpha" || a.Staged != "unload" || !a.Loaded || a.LoadedVersion != "0.1.0" || a.Version != "" || !doc.RestartPending {
		t.Fatalf("staged-uninstall install = %+v (pending %v)", a, doc.RestartPending)
	}
	if !doc.Status.Modules[0].Managed {
		t.Fatalf("managed must stay boot-captured after the record removal: %+v", doc.Status.Modules)
	}

	// A corrupt lock document is a named read failure, never a silent empty
	// set; the loaded modules still render.
	if err := os.WriteFile(cfg.PluginLockFile, []byte(`{"pins":`), 0o600); err != nil {
		t.Fatal(err)
	}
	doc = getDoc()
	if !strings.Contains(doc.InstallsError, "plugin locks") || len(doc.Installs) != 0 || doc.RestartPending {
		t.Fatalf("corrupt-lock document = %+v", doc)
	}
	if len(doc.Status.Modules) != 1 {
		t.Fatalf("a lock read failure must not hide the loaded modules: %+v", doc.Status)
	}

	// A missing lock document is empty committed state, not an error.
	if err := os.Remove(cfg.PluginLockFile); err != nil {
		t.Fatal(err)
	}
	empty := handlePlugins(nil, cfg, nil, nil, nil)
	rec := httptest.NewRecorder()
	empty.ServeHTTP(rec, pluginJSONRequest(http.MethodGet, "/admin/plugins", ""))
	var nilDoc pluginInstallDoc
	if err := json.Unmarshal(rec.Body.Bytes(), &nilDoc); err != nil {
		t.Fatal(err)
	}
	if nilDoc.InstallsError != "" || len(nilDoc.Installs) != 0 || nilDoc.RestartPending {
		t.Fatalf("missing-lock document = %+v", nilDoc)
	}

	// A disabled platform opens no plugin document: even an unreadable lock
	// path answers the off state with no installs and no read error (H3).
	disabledCfg := pluginDirConfig(t)
	disabledCfg.PluginLockFile = t.TempDir() // a directory: a real read would fail
	mux := http.NewServeMux()
	registerPluginAdminRoutes(mux, nil, disabledCfg, nil, nil, nil, nil)
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, pluginJSONRequest(http.MethodGet, "/admin/plugins", ""))
	if rec.Code != http.StatusOK {
		t.Fatalf("disabled status GET = %d: %s", rec.Code, rec.Body.String())
	}
	var offDoc pluginInstallDoc
	if err := json.Unmarshal(rec.Body.Bytes(), &offDoc); err != nil {
		t.Fatal(err)
	}
	if offDoc.InstallsError != "" || len(offDoc.Installs) != 0 || offDoc.RestartPending {
		t.Fatalf("disabled platform opened a plugin document: %+v", offDoc)
	}
}

// TestAdminPluginsDocumentRulePackOrigins is the M7 status-document half: the
// pack origins come from the live provider on every request (a reload
// re-merges packs, so a boot-captured slice would go stale), and a nil
// provider answers an empty array, never null.
func TestAdminPluginsDocumentRulePackOrigins(t *testing.T) {
	cfg := pluginDirConfig(t)
	cfg.PluginsEnabled = true
	origins := []config.RulePackOrigin{{File: "pack.yaml", Keys: []string{"model_rules"}}}
	mux := http.NewServeMux()
	registerPluginAdminRoutes(mux, nil, cfg, nil, nil, nil, func() []config.RulePackOrigin { return origins })
	getPacks := func(m *http.ServeMux) []config.RulePackOrigin {
		t.Helper()
		rec := httptest.NewRecorder()
		m.ServeHTTP(rec, pluginJSONRequest(http.MethodGet, "/admin/plugins", ""))
		if rec.Code != http.StatusOK {
			t.Fatalf("status GET = %d: %s", rec.Code, rec.Body.String())
		}
		var doc pluginInstallDoc
		if err := json.Unmarshal(rec.Body.Bytes(), &doc); err != nil {
			t.Fatal(err)
		}
		return doc.Config.RulePacks
	}
	packs := getPacks(mux)
	if len(packs) != 1 || packs[0].File != "pack.yaml" || !slices.Equal(packs[0].Keys, []string{"model_rules"}) {
		t.Fatalf("rule_packs = %+v", packs)
	}
	// The provider is read per request: the next GET sees the re-merged set.
	origins = append(origins, config.RulePackOrigin{File: "two.yaml", Keys: []string{"provider_aliases"}})
	if packs = getPacks(mux); len(packs) != 2 {
		t.Fatalf("a re-merge must be visible on the next request: %+v", packs)
	}
	// A nil provider answers an empty array, never null.
	nilMux := http.NewServeMux()
	registerPluginAdminRoutes(nilMux, nil, cfg, nil, nil, nil, nil)
	if packs = getPacks(nilMux); packs == nil || len(packs) != 0 {
		t.Fatalf("nil provider rule_packs = %+v, want an empty array", packs)
	}
}

// TestPluginDocumentRevisionAndOmission pins the F16 document contract end to
// end with the real runtime and builder: the revision is a stable 64-hex over
// the slow facts, every witness (install projection, rule-pack origins, config
// facts, guest output) moves it, a delivery drop does NOT, and the bootstrap
// provider omits ONLY the descriptors on a matching echo while the admin GET
// always answers full. The bump points themselves are pinned in
// internal/plugins (TestSlowRevisionBumpMatrix).
func TestPluginDocumentRevisionAndOmission(t *testing.T) {
	cfg := pluginDirConfig(t)
	cfg.PluginsEnabled = true
	writePluginArchive(t, cfg.PluginDir, "alpha", pluginArchiveWithCapabilities(t, "alpha", "0.1.0", "", nil, "declare_ui_panel"))
	runtime, err := plugins.NewRuntime(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = runtime.Close(context.Background()) })
	runtime.SetLockPath(cfg.PluginLockFile)
	locks, err := plugins.LoadLocks(cfg.PluginLockFile)
	if err != nil {
		t.Fatal(err)
	}
	if err := runtime.LoadDirWithPolicy(context.Background(), cfg.PluginDir, nil, locks); err != nil {
		t.Fatal(err)
	}
	origins := []config.RulePackOrigin{}
	rulePacks := func() []config.RulePackOrigin { return origins }
	var delivery *pluginDelivery
	build := func(echo string) pluginStatusDoc {
		return pluginBootstrapDocument(echo, runtime, cfg, delivery, nil, rulePacks)
	}
	revisionOK := func(rev string) bool {
		if len(rev) != 64 {
			return false
		}
		b, err := hex.DecodeString(rev)
		return err == nil && len(b) == 32 && hex.EncodeToString(b) == rev
	}

	// The guest publishes a panel: the full document carries descriptors and
	// a well-formed revision, stable across identical reads.
	runtime.PublishRecord(context.Background(), deliveryRecord())
	full := build("")
	if !revisionOK(full.Revision) {
		t.Fatalf("revision = %q, want 64 lowercase hex", full.Revision)
	}
	if len(full.Status.Descriptors) != 1 {
		t.Fatalf("descriptors = %+v, want the published panel", full.Status.Descriptors)
	}
	if again := build(""); again.Revision != full.Revision {
		t.Fatalf("identical state answered two revisions: %q vs %q", again.Revision, full.Revision)
	}

	// A matching echo omits ONLY the descriptors: modules, config, installs
	// and the revision itself stay per tick.
	omitted := build(full.Revision)
	if len(omitted.Status.Descriptors) != 0 {
		t.Fatalf("matching echo carried descriptors: %+v", omitted.Status.Descriptors)
	}
	if omitted.Revision != full.Revision || len(omitted.Status.Modules) != 1 ||
		omitted.Config.Enabled != full.Config.Enabled || len(omitted.Installs) != len(full.Installs) ||
		omitted.RestartPending != full.RestartPending {
		t.Fatalf("matching echo dropped a non-descriptor fact: %+v", omitted)
	}
	// A stale echo answers the full document (the safe direction).
	if stale := build(strings.Repeat("0", 64)); len(stale.Status.Descriptors) != 1 {
		t.Fatal("stale echo omitted the descriptors")
	}
	// The admin GET always answers full, whatever the bootstrap echo does.
	rec := httptest.NewRecorder()
	handlePlugins(runtime, cfg, nil, nil, rulePacks).ServeHTTP(rec, pluginJSONRequest(http.MethodGet, "/admin/plugins", ""))
	var admin pluginStatusDoc
	if err := json.Unmarshal(rec.Body.Bytes(), &admin); err != nil {
		t.Fatal(err)
	}
	if len(admin.Status.Descriptors) != 1 || admin.Revision != full.Revision {
		t.Fatalf("admin GET = %+v, want the full document at the same revision", admin)
	}

	// The install projection witnesses every mutator: a committed install
	// moves the revision without any runtime bump (the builder re-reads the
	// lock per request).
	if err := locks.SetInstall("beta", plugins.InstallState{
		Version: "0.2.0", Archive: plugins.PackageArchiveName("beta"),
		Source: "github:owner/repo@v0.2.0", ResolvedVersion: "0.2.0",
		ArchiveSHA256: strings.Repeat("b", 64), InstalledAt: time.Now().UTC().Format(time.RFC3339),
	}); err != nil {
		t.Fatal(err)
	}
	if err := locks.Save(cfg.PluginLockFile); err != nil {
		t.Fatal(err)
	}
	staged := build("")
	if staged.Revision == full.Revision || !staged.RestartPending {
		t.Fatalf("a committed install did not move the revision: %q (pending %v)", staged.Revision, staged.RestartPending)
	}

	// The live rule-pack origins move it (a reload re-merges packs).
	origins = append(origins, config.RulePackOrigin{File: "pack.yaml", Keys: []string{"model_rules"}})
	if packed := build(""); packed.Revision == staged.Revision {
		t.Fatal("a rule-pack re-merge did not move the revision")
	}

	// The boot-bound config facts move it.
	cfg.PluginInboxDir = t.TempDir()
	if configured := build(""); configured.Revision == staged.Revision {
		t.Fatal("a config fact change did not move the revision")
	}

	// A guest output publication moves it (the slow counter).
	before := build("").Revision
	runtime.PublishRecord(context.Background(), deliveryRecord())
	if published := build(""); published.Revision == before {
		t.Fatal("a guest output publication did not move the revision")
	}

	// A delivery drop is a fast fact: the drop total moves, the revision does
	// not. The blocked fan-out keeps the dispatcher off the guest, so no
	// output publication rides along.
	d := newPluginDelivery(runtime)
	t.Cleanup(d.shutdown)
	started := make(chan struct{}, 1)
	d.fanOut = func(ctx context.Context, rec *metrics.Record) {
		select {
		case started <- struct{}{}:
		default:
		}
		<-ctx.Done()
	}
	delivery = d
	beforeDrop := build("")
	// One event reaches the blocked dispatcher first; the queue then fills
	// and the last publish drops (the fanOut write precedes every publish,
	// the same ordering the delivery mechanics tests use).
	d.publish(context.Background(), deliveryRecord())
	select {
	case <-started:
	case <-time.After(3 * time.Second):
		t.Fatal("the dispatcher never picked up the event")
	}
	for i := 0; i < pluginEventQueueCap+1; i++ {
		d.publish(context.Background(), deliveryRecord())
	}
	deadline := time.Now().Add(3 * time.Second)
	for d.dropped() == 0 && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	if d.dropped() == 0 {
		t.Fatal("the full queue counted no drop")
	}
	afterDrop := build("")
	if afterDrop.Revision != beforeDrop.Revision {
		t.Fatalf("a delivery drop moved the revision: %q vs %q", afterDrop.Revision, beforeDrop.Revision)
	}
	if afterDrop.Delivery == nil || afterDrop.Delivery.Dropped == beforeDrop.Delivery.Dropped {
		t.Fatalf("the drop total did not ride the document: %+v vs %+v", afterDrop.Delivery, beforeDrop.Delivery)
	}
}

// TestAdminPluginInboxBoundDocMatchesOwner pins the inbox row of the bounds
// table in docs/plugin-package.md to maxInboxEntries, the cmd/proxy constant
// that enforces it (R7-C12); the other rows live in internal/plugins and are
// pinned beside the manifest contract.
func TestAdminPluginInboxBoundDocMatchesOwner(t *testing.T) {
	raw, err := os.ReadFile("../../docs/plugin-package.md")
	if err != nil {
		t.Fatal(err)
	}
	want := fmt.Sprintf("| Inbox entries | %d; a directory holding more is refused whole |", maxInboxEntries)
	if !strings.Contains(string(raw), want) {
		t.Fatalf("the inbox bounds row does not state the owner's cap %d", maxInboxEntries)
	}
}

// TestAdminPluginContainersGuideMatchesOwners pins the archive and ingress
// figures of docs/containers.md to the constants that enforce them: the
// archive cap and the module count live in internal/plugins, the multipart
// overhead and the derived upload body cap in this package (R8-C7). The guest
// memory figures of the same paragraph are pinned beside maxMemoryPages in
// internal/plugins.
func TestAdminPluginContainersGuideMatchesOwners(t *testing.T) {
	raw, err := os.ReadFile("../../docs/containers.md")
	if err != nil {
		t.Fatal(err)
	}
	text := string(raw)
	for _, want := range []string{
		fmt.Sprintf("capped at %d MiB", plugins.MaxPackageArchiveBytes>>20),
		fmt.Sprintf("at most %d active modules", plugins.MaxPluginFiles),
		fmt.Sprintf("%d x %d MiB", plugins.MaxPluginFiles, plugins.MaxPackageArchiveBytes>>20),
		fmt.Sprintf("at least %d MiB request", pluginUploadBodyCap>>20),
	} {
		if !strings.Contains(text, want) {
			t.Errorf("docs/containers.md does not state %q", want)
		}
	}
}
