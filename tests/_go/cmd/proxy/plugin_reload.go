package main

import (
	"crypto/ed25519"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/LLM-4-People/millivolt/internal/config"
	"github.com/LLM-4-People/millivolt/internal/plugins"
)

// pluginReloadFixture extends liveReloadFixture with the plugin globals the
// reload path reads, saving and restoring them so the shared fixture stays
// honest for every other reload test.
func pluginReloadFixture(t *testing.T) {
	t.Helper()
	liveReloadFixture(t)
	oldTrust, oldDirOverride, oldCreds := livePluginTrust, livePluginDirOverride, livePluginCredentials
	t.Cleanup(func() {
		livePluginTrust, livePluginDirOverride, livePluginCredentials = oldTrust, oldDirOverride, oldCreds
	})
	livePluginTrust = nil
	livePluginDirOverride = ""
	livePluginCredentials = nil
}

func enablePacks(t *testing.T, packDir string) {
	t.Helper()
	liveCfg.PluginsEnabled = true
	liveCfg.PluginDir = packDir
	bootCfg = liveCfg.Clone()
}

func writePluginPack(t *testing.T, dir, name, body string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
}

// TestReloadReportsPluginBootBoundChanges is the R1-15 regression on the
// reload path: a persisted plugins_enabled/plugin_dir/plugin_boot_recovery
// change surfaces as restart_required even though the live snapshot keeps
// the boot values, and the /admin/config state reports the same keys.
func TestReloadReportsPluginBootBoundChanges(t *testing.T) {
	pluginReloadFixture(t)
	dir := t.TempDir()
	raw := "plugins_enabled: true\nplugin_dir: " + dir + "\nplugin_boot_recovery: false\n"
	if err := os.WriteFile(liveConfigPath, []byte(raw), 0o600); err != nil {
		t.Fatal(err)
	}
	skipped, err := reloadConfig()
	if err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{"plugins_enabled", "plugin_dir", "plugin_boot_recovery"} {
		if !slices.Contains(skipped, key) {
			t.Errorf("restart-required report missing %q: %v", key, skipped)
		}
	}
	// The live snapshot keeps the boot values: the subsystem's boot shape
	// never moves on a live process.
	if liveCfg.PluginsEnabled || liveCfg.PluginDir != "" || !liveCfg.PluginBootRecovery {
		t.Fatalf("live snapshot moved boot-bound plugin keys: enabled=%v dir=%q recovery=%v",
			liveCfg.PluginsEnabled, liveCfg.PluginDir, liveCfg.PluginBootRecovery)
	}
	// The Settings state surface reports the persisted change too.
	rec := httptest.NewRecorder()
	adminConfigHandler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/admin/config", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /admin/config = %d: %s", rec.Code, rec.Body.String())
	}
	var doc struct {
		RestartRequired []string `json:"restart_required"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &doc); err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{"plugins_enabled", "plugin_dir", "plugin_boot_recovery"} {
		if !slices.Contains(doc.RestartRequired, key) {
			t.Errorf("admin config restart_required missing %q: %v", key, doc.RestartRequired)
		}
	}
}

// TestReloadReMergesRulePacksAndReportsOrigins proves packs re-merge on every
// reload and the live snapshot carries RulePackOrigins through the clone into
// the /admin/config rule_packs section (the Settings write-back guard's input).
func TestReloadReMergesRulePacksAndReportsOrigins(t *testing.T) {
	pluginReloadFixture(t)
	packDir := t.TempDir()
	enablePacks(t, packDir)
	writePluginPack(t, packDir, "pack.yaml", "provider_aliases:\n  fixture-alias.example: fixture-canonical.example\n")
	if err := os.WriteFile(liveConfigPath, []byte("plugins_enabled: true\nplugin_dir: "+packDir+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	skipped, err := reloadConfig()
	if err != nil {
		t.Fatal(err)
	}
	if len(skipped) != 0 {
		t.Fatalf("boot-matching plugin keys reported as restart-required: %v", skipped)
	}
	if liveCfg.ProviderAliases["fixture-alias.example"] != "fixture-canonical.example" {
		t.Fatalf("pack alias not merged on reload: %+v", liveCfg.ProviderAliases)
	}
	if len(liveCfg.RulePackOrigins) != 1 || liveCfg.RulePackOrigins[0].File != "pack.yaml" ||
		!slices.Contains(liveCfg.RulePackOrigins[0].Keys, "provider_aliases") {
		t.Fatalf("live origins = %+v", liveCfg.RulePackOrigins)
	}
	rec := httptest.NewRecorder()
	adminConfigHandler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/admin/config", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /admin/config = %d: %s", rec.Code, rec.Body.String())
	}
	var doc struct {
		RulePacks []config.RulePackOrigin `json:"rule_packs"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &doc); err != nil {
		t.Fatal(err)
	}
	if len(doc.RulePacks) != 1 || doc.RulePacks[0].File != "pack.yaml" {
		t.Fatalf("admin rule_packs = %+v", doc.RulePacks)
	}
}

// TestReloadPackFailureKeepsCurrentConfig proves a bad pack fails the reload
// closed: the running config (including the previously merged pack keys) and
// the last_reload status stay honest.
func TestReloadPackFailureKeepsCurrentConfig(t *testing.T) {
	pluginReloadFixture(t)
	packDir := t.TempDir()
	enablePacks(t, packDir)
	writePluginPack(t, packDir, "good.yaml", "provider_aliases:\n  fixture-alias.example: fixture-canonical.example\n")
	if err := os.WriteFile(liveConfigPath, []byte("plugins_enabled: true\nplugin_dir: "+packDir+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := reloadConfig(); err != nil {
		t.Fatal(err)
	}
	writePluginPack(t, packDir, "zbad.yaml", "max_retries: 9\n")
	if _, err := reloadConfig(); err == nil || !strings.Contains(err.Error(), "rule packs") {
		t.Fatalf("bad pack accepted: %v", err)
	}
	if liveCfg.ProviderAliases["fixture-alias.example"] != "fixture-canonical.example" || liveCfg.MaxRetries != 5 {
		t.Fatalf("failed pack reload mutated the running config: aliases=%+v retries=%d", liveCfg.ProviderAliases, liveCfg.MaxRetries)
	}
	status := lastReloadDoc().(map[string]any)
	if status["ok"] != false {
		t.Fatalf("last_reload after the failed pack merge = %v", status)
	}
}

// TestReloadPackTrustRequired proves the reload merge enforces the boot
// trust policy: an unsigned pack under a configured trust store fails closed.
func TestReloadPackTrustRequired(t *testing.T) {
	pluginReloadFixture(t)
	pub, _, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	trustPath := filepath.Join(t.TempDir(), "trust.json")
	body, err := json.Marshal(map[string]any{
		"keys": []map[string]string{{"id": "release", "ed25519_public": hex.EncodeToString(pub)}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(trustPath, body, 0o600); err != nil {
		t.Fatal(err)
	}
	trust, err := plugins.LoadTrust(trustPath)
	if err != nil {
		t.Fatal(err)
	}
	livePluginTrust = trust
	packDir := t.TempDir()
	enablePacks(t, packDir)
	liveCfg.PluginTrustFile = trustPath
	bootCfg = liveCfg.Clone()
	writePluginPack(t, packDir, "unsigned.yaml", "provider_aliases:\n  fixture-alias.example: fixture-canonical.example\n")
	if err := os.WriteFile(liveConfigPath, []byte("plugins_enabled: true\nplugin_dir: "+packDir+"\nplugin_trust_file: "+trustPath+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := reloadConfig(); err == nil || !strings.Contains(err.Error(), "rule packs") {
		t.Fatalf("unsigned pack accepted under configured trust: %v", err)
	}
	if len(liveCfg.ProviderAliases) != 0 {
		t.Fatalf("failed trusted reload mutated the running config: %+v", liveCfg.ProviderAliases)
	}
}

// TestPluginDirCLIOverride follows the listen/db override pattern end to end:
// applyCLIOverrides applies the flag, the Settings Overrides map strips it
// from write-back, and reload re-applies it over the file value.
func TestPluginDirCLIOverride(t *testing.T) {
	pluginReloadFixture(t)
	overrideDir := t.TempDir()
	livePluginDirOverride = overrideDir

	cfg := config.Default()
	if err := applyCLIOverrides(cfg); err != nil {
		t.Fatal(err)
	}
	if cfg.PluginDir != overrideDir {
		t.Fatalf("plugin dir = %q, want the flag override", cfg.PluginDir)
	}
	// Boot ran with the override: the boot snapshot carries it.
	liveCfg.PluginDir = overrideDir
	bootCfg = liveCfg.Clone()
	h := adminConfigHandler()
	if h.Overrides["plugin_dir"] != overrideDir {
		t.Fatalf("Settings overrides = %+v, want plugin_dir pinned", h.Overrides)
	}
	otherDir := t.TempDir()
	if err := os.WriteFile(liveConfigPath, []byte("plugin_dir: "+otherDir+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	skipped, err := reloadConfig()
	if err != nil {
		t.Fatal(err)
	}
	if liveCfg.PluginDir != overrideDir {
		t.Fatalf("reload lost the flag override: plugin_dir = %q", liveCfg.PluginDir)
	}
	if slices.Contains(skipped, "plugin_dir") {
		t.Fatalf("flag-pinned plugin_dir reported as restart-required: %v", skipped)
	}
	// The persisted file differs from boot, but the flag pins the key for
	// the process lifetime, so the Settings state must not badge it.
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/admin/config", nil))
	var doc struct {
		RestartRequired []string `json:"restart_required"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &doc); err != nil {
		t.Fatal(err)
	}
	if slices.Contains(doc.RestartRequired, "plugin_dir") {
		t.Fatalf("flag-pinned plugin_dir badged restart_required: %v", doc.RestartRequired)
	}
}
