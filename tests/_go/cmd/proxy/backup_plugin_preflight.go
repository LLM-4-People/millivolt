package main

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/LLM-4-People/millivolt/internal/backup"
	"github.com/LLM-4-People/millivolt/internal/config"
)

// pluginPreflightConfig builds a restored config with the plugin platform
// enabled in an operator-trusted layout: plugin_dir and the security files
// live in separate scratch directories, mirroring the placement gate. The
// trust file is absent by default; each case supplies the documents it needs.
func pluginPreflightConfig(t *testing.T) *config.Config {
	t.Helper()
	cfg := config.Default()
	cfg.PluginsEnabled = true
	cfg.PluginDir = t.TempDir()
	cfg.PluginTrustFile = filepath.Join(t.TempDir(), "trust.json")
	cfg.PluginLockFile = filepath.Join(t.TempDir(), "plugins.lock.json")
	return cfg
}

// pluginPreflightTrust writes a configured trust document: one key with the
// trust owner's 64-lowercase-hex shape.
func pluginPreflightTrust(t *testing.T, path string) {
	t.Helper()
	body := `{"keys":[{"id":"release","ed25519_public":"` + strings.Repeat("ab", 32) + `"}]}`
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
}

// TestRestorePreflightsPluginDocuments pins the M10 preflight: a config
// restore runs the same plugin document order boot runs (credentials ->
// trust -> rule packs -> locks) against the effective restored config before
// writing, so a plugins_enabled document the next boot would refuse never
// reaches the file. The boot policy mirrors exactly: a disabled platform
// opens no document and a missing lock is empty committed state.
func TestRestorePreflightsPluginDocuments(t *testing.T) {
	cases := []struct {
		name    string
		mutate  func(*testing.T, *config.Config)
		wantErr string
	}{
		{"missing trust refused", func(t *testing.T, c *config.Config) {}, "plugin trust"},
		{"zero-key trust refused", func(t *testing.T, c *config.Config) {
			if err := os.WriteFile(c.PluginTrustFile, []byte(`{"keys":[]}`), 0o600); err != nil {
				t.Fatal(err)
			}
		}, "plugin trust"},
		{"missing credentials refused", func(t *testing.T, c *config.Config) {
			c.PluginCredentialsFile = filepath.Join(t.TempDir(), "credentials.json")
		}, "plugin credentials"},
		{"unsigned pack under trust refused", func(t *testing.T, c *config.Config) {
			pluginPreflightTrust(t, c.PluginTrustFile)
			if err := os.WriteFile(filepath.Join(c.PluginDir, "pack.yaml"), []byte("model_rules: []\n"), 0o600); err != nil {
				t.Fatal(err)
			}
		}, "rule packs"},
		{"downloads without dir or lock refused", func(t *testing.T, c *config.Config) {
			c.PluginDownloadsEnabled = true
			pluginPreflightTrust(t, c.PluginTrustFile)
			c.PluginDir = ""
			c.PluginLockFile = ""
		}, "plugin_downloads_enabled"},
		{"downloads without lock refused", func(t *testing.T, c *config.Config) {
			c.PluginDownloadsEnabled = true
			pluginPreflightTrust(t, c.PluginTrustFile)
			c.PluginLockFile = ""
		}, "plugin_downloads_enabled"},
		{"downloads without dir refused", func(t *testing.T, c *config.Config) {
			c.PluginDownloadsEnabled = true
			pluginPreflightTrust(t, c.PluginTrustFile)
			c.PluginDir = ""
		}, "plugin_downloads_enabled"},
		{"downloads with complete dependencies accepted", func(t *testing.T, c *config.Config) {
			c.PluginDownloadsEnabled = true
			pluginPreflightTrust(t, c.PluginTrustFile)
		}, ""},
		{"downloads disabled without storage accepted", func(t *testing.T, c *config.Config) {
			pluginPreflightTrust(t, c.PluginTrustFile)
			c.PluginDir = ""
			c.PluginLockFile = ""
		}, ""},
		{"missing lock tolerated", func(t *testing.T, c *config.Config) {
			pluginPreflightTrust(t, c.PluginTrustFile)
		}, ""},
		{"disabled skips documents", func(t *testing.T, c *config.Config) {
			c.PluginsEnabled = false
		}, ""},
	}
	for _, mode := range []string{"replace", "merge"} {
		for _, tc := range cases {
			t.Run(mode+"/"+tc.name, func(t *testing.T) {
				liveReloadFixture(t)
				previous := []byte("max_retries: 7\n")
				if err := os.WriteFile(liveConfigPath, previous, 0o600); err != nil {
					t.Fatal(err)
				}
				cfg := pluginPreflightConfig(t)
				tc.mutate(t, cfg)
				var incoming bytes.Buffer
				if err := config.WriteYAML(&incoming, cfg); err != nil {
					t.Fatal(err)
				}
				plan, err := prepareRestoreConfig(incoming.Bytes(), mode)
				if tc.wantErr != "" {
					if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
						t.Fatalf("restore error = %v, want the %q refusal", err, tc.wantErr)
					}
					if plan != nil {
						t.Fatal("a refused restore returned a plan")
					}
					got, readErr := os.ReadFile(liveConfigPath)
					if readErr != nil || !bytes.Equal(got, previous) {
						t.Fatalf("refused restore changed the live config: %v", readErr)
					}
					return
				}
				if err != nil {
					t.Fatalf("boot-loadable restore refused: %v", err)
				}
				if plan == nil {
					t.Fatal("accepted restore returned no plan")
				}
			})
		}
	}
}

// TestRestoreRouteRefusesUnbootablePluginConfig drives the same preflight
// through the operator route: a config-only restore of a plugins_enabled
// document with a missing trust file answers 400 before any write.
func TestRestoreRouteRefusesUnbootablePluginConfig(t *testing.T) {
	liveReloadFixture(t)
	previous := []byte("max_retries: 7\n")
	if err := os.WriteFile(liveConfigPath, previous, 0o600); err != nil {
		t.Fatal(err)
	}
	cfg := pluginPreflightConfig(t)
	var incoming bytes.Buffer
	if err := config.WriteYAML(&incoming, cfg); err != nil {
		t.Fatal(err)
	}
	raw, err := backup.Encode("", backup.Archive{Config: incoming.Bytes()})
	if err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	registerBackupRoutes(mux)
	rr := httptest.NewRecorder()
	mux.ServeHTTP(rr, httptest.NewRequest(http.MethodPost, "/admin/restore?config=1", bytes.NewReader(raw)))
	if rr.Code != http.StatusBadRequest || !strings.Contains(rr.Body.String(), "plugin trust") {
		t.Fatalf("restore status = %d: %s", rr.Code, rr.Body.String())
	}
	got, err := os.ReadFile(liveConfigPath)
	if err != nil || !bytes.Equal(got, previous) {
		t.Fatalf("refused restore changed the live config: %v", err)
	}
}
