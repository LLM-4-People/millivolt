package main

import (
	"bytes"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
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

// TestReloadForcesEveryBootBoundPluginKey is the M1 regression: reload forced
// only three of the nine boot-bound plugin keys back to boot values, so the
// effective config published the other six as "effective" while the runtime,
// routes and status kept the boot policy. Every boot-bound plugins key,
// derived from Schema() so a new key cannot hide from the table, must keep
// its boot value in the live snapshot and surface as restart-required.
func TestReloadForcesEveryBootBoundPluginKey(t *testing.T) {
	alternates := map[string]any{
		"plugins_enabled":          true,
		"plugin_dir":               t.TempDir(),
		"plugin_credentials_file":  filepath.Join(t.TempDir(), "credentials.json"),
		"plugin_trust_file":        filepath.Join(t.TempDir(), "trust.json"),
		"plugin_lock_file":         filepath.Join(t.TempDir(), "plugins.lock.json"),
		"plugin_inbox_dir":         filepath.Join(t.TempDir(), "inbox"),
		"plugin_downloads_enabled": true,
		"plugin_http_allow_hosts":  []string{"example.test:443"},
		"plugin_boot_recovery":     false,
	}
	var keys []string
	for _, f := range config.Schema() {
		if f.Category == "plugins" && !f.HotReload {
			keys = append(keys, f.Key)
		}
	}
	if len(keys) == 0 {
		t.Fatal("Schema() declares no boot-bound plugins keys")
	}
	for _, key := range keys {
		if _, ok := alternates[key]; !ok {
			t.Fatalf("boot-bound plugin key %q has no alternate value in the table", key)
		}
	}
	for _, key := range keys {
		t.Run(key, func(t *testing.T) {
			pluginReloadFixture(t)
			cfg := config.Default()
			if err := cfg.Apply(map[string]any{key: alternates[key]}); err != nil {
				t.Fatal(err)
			}
			// Cross-field dependencies (L14): supply the keys the dead-pair
			// rule requires so reload exercises this key's boot-bound forcing,
			// not the dependency refusal. A new dead-pair rule joins here.
			switch key {
			case "plugin_inbox_dir":
				cfg.PluginDir = t.TempDir()
				cfg.PluginLockFile = filepath.Join(t.TempDir(), "plugins.lock.json")
			case "plugin_downloads_enabled":
				cfg.PluginTrustFile = filepath.Join(t.TempDir(), "trust.json")
				cfg.PluginDir = t.TempDir()
				cfg.PluginLockFile = filepath.Join(t.TempDir(), "plugins.lock.json")
			}
			var buf bytes.Buffer
			if err := config.WriteYAML(&buf, cfg); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(liveConfigPath, buf.Bytes(), 0o600); err != nil {
				t.Fatal(err)
			}
			skipped, err := reloadConfig()
			if err != nil {
				t.Fatal(err)
			}
			if !slices.Contains(skipped, key) {
				t.Errorf("restart-required report missing %q: %v", key, skipped)
			}
			boot, live := bootCfg.Map()[key], liveCfg.Map()[key]
			if !reflect.DeepEqual(boot, live) {
				t.Errorf("live %s = %v, want the boot value %v", key, live, boot)
			}
		})
	}
}

// TestReloadTrustTransitionBootParity is the M1 security arm in both
// directions: a persisted plugin_trust_file change never moves the effective
// trust state away from boot, and the pack merge keeps running under the
// boot-loaded verifier. Boot development mode must not publish a configured
// trust path it does not enforce; boot configured trust must not publish a
// cleared path while it still refuses unsigned packs.
func TestReloadTrustTransitionBootParity(t *testing.T) {
	t.Run("boot development, persisted trust path", func(t *testing.T) {
		pluginReloadFixture(t)
		packDir := t.TempDir()
		enablePacks(t, packDir)
		writePluginPack(t, packDir, "unsigned.yaml", "provider_aliases:\n  fixture-alias.example: fixture-canonical.example\n")
		trustPath := filepath.Join(t.TempDir(), "trust.json")
		raw := "plugins_enabled: true\nplugin_dir: " + packDir + "\nplugin_trust_file: " + trustPath + "\n"
		if err := os.WriteFile(liveConfigPath, []byte(raw), 0o600); err != nil {
			t.Fatal(err)
		}
		skipped, err := reloadConfig()
		if err != nil {
			t.Fatal(err)
		}
		if !slices.Contains(skipped, "plugin_trust_file") {
			t.Errorf("restart-required report missing plugin_trust_file: %v", skipped)
		}
		if liveCfg.PluginTrustFile != "" {
			t.Errorf("live trust file = %q, want the boot development state (empty)", liveCfg.PluginTrustFile)
		}
		// The merge ran under the boot (development) verifier: the unsigned
		// pack merges, and the effective document honestly reports no trust
		// file rather than a path the live process does not enforce.
		if liveCfg.ProviderAliases["fixture-alias.example"] != "fixture-canonical.example" {
			t.Errorf("unsigned pack not merged under the boot development verifier: %+v", liveCfg.ProviderAliases)
		}
	})
	t.Run("boot configured trust, persisted clear", func(t *testing.T) {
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
		raw := "plugins_enabled: true\nplugin_dir: " + packDir + "\nplugin_trust_file: \"\"\n"
		if err := os.WriteFile(liveConfigPath, []byte(raw), 0o600); err != nil {
			t.Fatal(err)
		}
		skipped, err := reloadConfig()
		if err != nil {
			t.Fatal(err)
		}
		if !slices.Contains(skipped, "plugin_trust_file") {
			t.Errorf("restart-required report missing plugin_trust_file: %v", skipped)
		}
		if liveCfg.PluginTrustFile != trustPath {
			t.Errorf("live trust file = %q, want the boot configured path %q", liveCfg.PluginTrustFile, trustPath)
		}
		// The boot verifier still enforces trust on the next merge: an
		// unsigned pack fails closed even though the file cleared the path.
		writePluginPack(t, packDir, "unsigned.yaml", "provider_aliases:\n  fixture-alias.example: fixture-canonical.example\n")
		if _, err := reloadConfig(); err == nil || !strings.Contains(err.Error(), "rule packs") {
			t.Fatalf("unsigned pack accepted after the persisted trust clear: %v", err)
		}
		if liveCfg.PluginTrustFile != trustPath {
			t.Errorf("failed reload moved the trust file: %q", liveCfg.PluginTrustFile)
		}
	})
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
