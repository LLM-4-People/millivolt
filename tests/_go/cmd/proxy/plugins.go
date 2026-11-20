package main

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/LLM-4-People/millivolt/internal/config"
	"github.com/LLM-4-People/millivolt/internal/logging/logtest"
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
	pkg, err := plugins.ReadPackage(raw)
	if err != nil {
		t.Fatal(err)
	}
	return plugins.FetchedPlugin{
		Raw: raw, Package: pkg,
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
	handlePlugins(nil, pluginHandlerConfig(), nil, nil).ServeHTTP(rec, pluginJSONRequest(http.MethodGet, "/admin/plugins", ""))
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
		handlePlugins(nil, cfg, nil, store).ServeHTTP(rec, pluginJSONRequest(http.MethodGet, "/admin/plugins", ""))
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

// TestAdminPluginsVerifyRefusesDisabledPlatform is the RB3 second arm: with
// plugins disabled the handler received a nil runtime, so Verify skipped the
// boot trust and the committed pins and reported an unsigned archive
// loadable even though a configured trust policy would refuse it at boot. The
// disabled platform now refuses the action with one explicit result instead
// of reporting a policy it cannot apply.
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

	rec := httptest.NewRecorder()
	handlePlugins(nil, cfg, nil, trust).ServeHTTP(rec, pluginJSONRequest(http.MethodPost, "/admin/plugins", `{"action":"verify"}`))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("disabled-platform verify status = %d: %s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), pluginDisabledVerifyMsg) {
		t.Fatalf("disabled-platform verify body = %q, want %q", rec.Body.String(), pluginDisabledVerifyMsg)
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
	handlePlugins(runtime, cfg, nil, nil).ServeHTTP(rec, pluginJSONRequest(http.MethodPost, "/admin/plugins", `{"action":"verify"}`))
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
	h := handlePlugins(runtime, cfg, nil, nil)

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
		Pinned []string `json:"pinned"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &pinned); err != nil {
		t.Fatal(err)
	}
	if len(pinned.Pinned) != 2 {
		t.Fatalf("global pin response = %+v", pinned)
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
	h := handlePlugins(nil, pluginHandlerConfig(), nil, nil)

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
	h := handlePlugins(nil, pluginHandlerConfig(), nil, nil)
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
	handlePlugins(nil, cfg, nil, nil).ServeHTTP(rec, pluginJSONRequest(http.MethodPost, "/admin/plugins", `{"action":"pin"}`))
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
	handlePlugins(nil, cfg, nil, nil).ServeHTTP(rec, pluginJSONRequest(http.MethodPost, "/admin/plugins", `{"action":"pin"}`))
	if rec.Code != http.StatusInternalServerError || !strings.Contains(rec.Body.String(), "plugin dir is required") {
		t.Fatalf("nil-runtime pin with configured storage: %d %s", rec.Code, rec.Body.String())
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
	before := pluginUploadTempFiles(t)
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
	if after := pluginUploadTempFiles(t); len(after) != len(before) {
		t.Fatalf("oversized upload leaked temp files: %v", after)
	}
	if _, err := os.Stat(filepath.Join(cfg.PluginDir, "big.mvplugin")); !os.IsNotExist(err) {
		t.Fatalf("oversized upload installed an archive: %v", err)
	}
}

// TestAdminPluginUploadCleanupOnRefusal proves the cleanup defer registered
// before the part loop removes the staged temp file on the second-file
// refusal path (the PR leaked it, R1-36).
func TestAdminPluginUploadCleanupOnRefusal(t *testing.T) {
	cfg := pluginDirConfig(t)
	before := pluginUploadTempFiles(t)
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
	if after := pluginUploadTempFiles(t); len(after) != len(before) {
		t.Fatalf("refused upload leaked temp files: %v", after)
	}
}

func pluginUploadTempFiles(t *testing.T) []string {
	t.Helper()
	entries, err := os.ReadDir(os.TempDir())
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
	source := pluginFakeSource{fetched: pluginFetchedFixture(t, "fixture", "0.2.0", key)}

	rec := httptest.NewRecorder()
	handlePluginUpdate(cfg, trust, source).ServeHTTP(rec, pluginJSONRequest(http.MethodPost, "/admin/plugins/update", `{"id":"fixture","source":"github:owner/repo@latest"}`))
	if rec.Code != http.StatusOK {
		t.Fatalf("update status = %d: %s", rec.Code, rec.Body.String())
	}
	var report plugins.UpdateReport
	if err := json.Unmarshal(rec.Body.Bytes(), &report); err != nil {
		t.Fatal(err)
	}
	if report.FromVersion != "0.1.0" || report.ToVersion != "0.2.0" {
		t.Fatalf("update report = %+v", report)
	}

	rec = httptest.NewRecorder()
	handlePluginRollback(cfg, trust).ServeHTTP(rec, pluginJSONRequest(http.MethodPost, "/admin/plugins/rollback", `{"id":"fixture"}`))
	if rec.Code != http.StatusOK {
		t.Fatalf("rollback status = %d: %s", rec.Code, rec.Body.String())
	}
	var rollback plugins.RollbackReport
	if err := json.Unmarshal(rec.Body.Bytes(), &rollback); err != nil {
		t.Fatal(err)
	}
	if rollback.Version != "0.1.0" {
		t.Fatalf("rollback report = %+v", rollback)
	}
}

func TestAdminPluginUpdateRefusals(t *testing.T) {
	cfg, trust, key := trustedPluginUpdateFixture(t)
	source := pluginFakeSource{fetched: pluginFetchedFixture(t, "fixture", "0.2.0", key)}
	h := handlePluginUpdate(cfg, trust, source)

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
	handlePluginUpdate(cfg, trust, grownSource).ServeHTTP(rec, pluginJSONRequest(http.MethodPost, "/admin/plugins/update", `{"id":"fixture","source":"github:owner/repo@latest"}`))
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "capabilities") {
		t.Fatalf("capability growth status = %d: %s", rec.Code, rec.Body.String())
	}
	rec = httptest.NewRecorder()
	handlePluginUpdate(cfg, trust, grownSource).ServeHTTP(rec, pluginJSONRequest(http.MethodPost, "/admin/plugins/update", `{"id":"fixture","source":"github:owner/repo@latest","confirm_capability_change":true}`))
	if rec.Code != http.StatusOK {
		t.Fatalf("confirmed capability growth status = %d: %s", rec.Code, rec.Body.String())
	}
}

func pluginFetchedWithCapabilities(t *testing.T, id, version string, key ed25519.PrivateKey, capabilities ...string) plugins.FetchedPlugin {
	t.Helper()
	raw := pluginArchiveWithCapabilities(t, id, version, "release", key, capabilities...)
	pkg, err := plugins.ReadPackage(raw)
	if err != nil {
		t.Fatal(err)
	}
	return plugins.FetchedPlugin{
		Raw: raw, Package: pkg,
		Source:          "github:owner/repo@" + version,
		ResolvedVersion: version,
	}
}

func TestAdminPluginRollbackRefusals(t *testing.T) {
	cfg, trust, _ := trustedPluginUpdateFixture(t)
	h := handlePluginRollback(cfg, trust)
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

// TestAdminPluginMutationAuditLines proves every operator plugin mutation
// emits one audit line through the shared audit owner with action, identity
// and outcome (R1-27).
func TestAdminPluginMutationAuditLines(t *testing.T) {
	buf, restore := logtest.Capture()
	t.Cleanup(restore)

	cfg, trust, key := trustedPluginUpdateFixture(t)
	source := pluginFakeSource{fetched: pluginFetchedFixture(t, "fixture", "0.2.0", key)}

	rec := httptest.NewRecorder()
	handlePluginUpdate(cfg, trust, source).ServeHTTP(rec, pluginJSONRequest(http.MethodPost, "/admin/plugins/update", `{"id":"fixture","source":"github:owner/repo@latest"}`))
	if rec.Code != http.StatusOK {
		t.Fatalf("update: %d %s", rec.Code, rec.Body.String())
	}
	rec = httptest.NewRecorder()
	handlePluginRollback(cfg, trust).ServeHTTP(rec, pluginJSONRequest(http.MethodPost, "/admin/plugins/rollback", `{"id":"fixture"}`))
	if rec.Code != http.StatusOK {
		t.Fatalf("rollback: %d %s", rec.Code, rec.Body.String())
	}
	runtime, err := plugins.NewRuntime(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = runtime.Close(context.Background()) })
	rec = httptest.NewRecorder()
	handlePlugins(runtime, cfg, nil, nil).ServeHTTP(rec, pluginJSONRequest(http.MethodPost, "/admin/plugins", `{"action":"pin"}`))
	if rec.Code != http.StatusOK {
		t.Fatalf("pin: %d %s", rec.Code, rec.Body.String())
	}
	rec = httptest.NewRecorder()
	handlePlugins(runtime, cfg, nil, nil).ServeHTTP(rec, pluginJSONRequest(http.MethodPost, "/admin/plugins", `{"action":"verify"}`))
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
