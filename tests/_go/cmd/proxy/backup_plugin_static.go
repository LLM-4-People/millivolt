package main

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/LLM-4-People/millivolt/internal/config"
	"github.com/LLM-4-People/millivolt/internal/plugins"
	"github.com/LLM-4-People/millivolt/internal/plugins/wasmfixture"
)

// pluginPreflightFiles captures every operator document the static preflight
// can observe. A refused restore must leave all of them byte-identical, and an
// accepted read-only preflight must not adopt an archive or create a lock.
func pluginPreflightFiles(t *testing.T, cfg *config.Config) map[string][]byte {
	t.Helper()
	out := map[string][]byte{}
	capture := func(path string) {
		raw, err := os.ReadFile(path)
		if errors.Is(err, fs.ErrNotExist) {
			out[path] = nil
			return
		}
		if err != nil {
			t.Fatal(err)
		}
		out[path] = raw
	}
	entries, err := os.ReadDir(cfg.PluginDir)
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		capture(filepath.Join(cfg.PluginDir, entry.Name()))
	}
	capture(cfg.PluginLockFile)
	capture(cfg.PluginTrustFile)
	capture(liveConfigPath)
	return out
}

func assertPluginPreflightFiles(t *testing.T, cfg *config.Config, before map[string][]byte) {
	t.Helper()
	after := pluginPreflightFiles(t, cfg)
	if len(after) != len(before) {
		t.Fatalf("preflight changed the plugin document set: before=%v after=%v", before, after)
	}
	for path, want := range before {
		got, ok := after[path]
		if !ok || !bytes.Equal(got, want) {
			t.Fatalf("preflight changed %s: before=%q after=%q present=%v", path, want, got, ok)
		}
	}
}

func pluginPreflightInstall(t *testing.T, locks *plugins.Locks, id, version string, active, previous []byte) {
	t.Helper()
	if err := locks.SetPin(plugins.PackageArchiveName(id), pluginHash(active)); err != nil {
		t.Fatal(err)
	}
	state := plugins.InstallState{
		Version:         version,
		Archive:         plugins.PackageArchiveName(id),
		Source:          "local",
		ResolvedVersion: version,
		ArchiveSHA256:   pluginHash(active),
		InstalledAt:     time.Now().UTC().Format(time.RFC3339),
	}
	if previous != nil {
		state.Previous = &plugins.PreviousInstallState{
			Version:       "0.1.0",
			Archive:       plugins.PackageArchiveName(id) + ".prev",
			ArchiveSHA256: pluginHash(previous),
			Source:        "local",
		}
	}
	if err := locks.SetInstall(id, state); err != nil {
		t.Fatal(err)
	}
}

// TestRestorePreflightsStaticPluginSet is the PROD-2 regression. Restore uses
// the same read-only static policy as boot and Verify, including recovery
// eligibility, before it can publish the config member.
func TestRestorePreflightsStaticPluginSet(t *testing.T) {
	cases := []struct {
		name         string
		configure    func(*testing.T, *config.Config, ed25519.PrivateKey)
		wantErr      string
		bootRecovery bool
	}{
		{name: "corrupt archive refused", wantErr: "invalid zip", configure: func(t *testing.T, c *config.Config, _ ed25519.PrivateKey) {
			if err := os.WriteFile(filepath.Join(c.PluginDir, "broken.mvplugin"), []byte("not a zip archive"), 0o600); err != nil {
				t.Fatal(err)
			}
		}},
		{name: "unsigned archive under trust refused", wantErr: "unsigned", configure: func(t *testing.T, c *config.Config, _ ed25519.PrivateKey) {
			writePluginArchive(t, c.PluginDir, "unsigned", pluginArchiveBytes(t, "unsigned", "0.1.0", "", nil))
		}},
		{name: "pin mismatch refused", wantErr: "pinned", configure: func(t *testing.T, c *config.Config, key ed25519.PrivateKey) {
			raw := pluginArchiveBytes(t, "pinned", "0.1.0", "release", key)
			writePluginArchive(t, c.PluginDir, "pinned", raw)
			locks := &plugins.Locks{}
			if err := locks.SetPin("pinned.mvplugin", strings.Repeat("ab", 32)); err != nil {
				t.Fatal(err)
			}
			if err := locks.Save(c.PluginLockFile); err != nil {
				t.Fatal(err)
			}
		}},
		{name: "export invalid archive refused", wantErr: `missing export "mv_handle"`, configure: func(t *testing.T, c *config.Config, key ed25519.PrivateKey) {
			raw := pluginArchiveWithModule(t, "shape", "0.1.0", "release", key, wasmfixture.ModuleMissingExport("mv_handle"), "log")
			writePluginArchive(t, c.PluginDir, "shape", raw)
		}},
		{name: "valid archive accepted", configure: func(t *testing.T, c *config.Config, key ed25519.PrivateKey) {
			writePluginArchive(t, c.PluginDir, "valid", pluginArchiveBytes(t, "valid", "0.1.0", "release", key))
		}},
		{name: "disabled platform skips corrupt archive", configure: func(t *testing.T, c *config.Config, _ ed25519.PrivateKey) {
			c.PluginsEnabled = false
			if err := os.WriteFile(filepath.Join(c.PluginDir, "broken.mvplugin"), []byte("not a zip archive"), 0o600); err != nil {
				t.Fatal(err)
			}
		}},
		{name: "missing lock is empty committed state", configure: func(t *testing.T, c *config.Config, key ed25519.PrivateKey) {
			writePluginArchive(t, c.PluginDir, "valid", pluginArchiveBytes(t, "valid", "0.1.0", "release", key))
		}},
		{name: "valid active and previous accepted", configure: func(t *testing.T, c *config.Config, key ed25519.PrivateKey) {
			active := pluginArchiveBytes(t, "valid", "0.2.0", "release", key)
			previous := pluginArchiveBytes(t, "valid", "0.1.0", "release", key)
			writePluginArchive(t, c.PluginDir, "valid", active)
			if err := os.WriteFile(filepath.Join(c.PluginDir, "valid.mvplugin.prev"), previous, 0o600); err != nil {
				t.Fatal(err)
			}
			locks := &plugins.Locks{}
			pluginPreflightInstall(t, locks, "valid", "0.2.0", active, previous)
			if err := locks.Save(c.PluginLockFile); err != nil {
				t.Fatal(err)
			}
		}},
		{name: "recovery eligible corrupt active accepted", bootRecovery: true, configure: func(t *testing.T, c *config.Config, key ed25519.PrivateKey) {
			active := pluginArchiveBytes(t, "recover", "0.2.0", "release", key)
			previous := pluginArchiveBytes(t, "recover", "0.1.0", "release", key)
			if err := os.WriteFile(filepath.Join(c.PluginDir, "recover.mvplugin"), []byte("not a zip archive"), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(c.PluginDir, "recover.mvplugin.prev"), previous, 0o600); err != nil {
				t.Fatal(err)
			}
			locks := &plugins.Locks{}
			pluginPreflightInstall(t, locks, "recover", "0.2.0", active, previous)
			if err := locks.Save(c.PluginLockFile); err != nil {
				t.Fatal(err)
			}
		}},
		{name: "recovery disabled corrupt active refused", wantErr: "plugin_boot_recovery", configure: func(t *testing.T, c *config.Config, key ed25519.PrivateKey) {
			active := pluginArchiveBytes(t, "recover", "0.2.0", "release", key)
			previous := pluginArchiveBytes(t, "recover", "0.1.0", "release", key)
			if err := os.WriteFile(filepath.Join(c.PluginDir, "recover.mvplugin"), []byte("not a zip archive"), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(c.PluginDir, "recover.mvplugin.prev"), previous, 0o600); err != nil {
				t.Fatal(err)
			}
			locks := &plugins.Locks{}
			pluginPreflightInstall(t, locks, "recover", "0.2.0", active, previous)
			if err := locks.Save(c.PluginLockFile); err != nil {
				t.Fatal(err)
			}
		}},
		{name: "untrusted previous cannot recover active", bootRecovery: true, wantErr: "previous archive", configure: func(t *testing.T, c *config.Config, key ed25519.PrivateKey) {
			active := pluginArchiveBytes(t, "recover", "0.2.0", "release", key)
			previous := pluginArchiveBytes(t, "recover", "0.1.0", "", nil)
			if err := os.WriteFile(filepath.Join(c.PluginDir, "recover.mvplugin"), []byte("not a zip archive"), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(c.PluginDir, "recover.mvplugin.prev"), previous, 0o600); err != nil {
				t.Fatal(err)
			}
			locks := &plugins.Locks{}
			pluginPreflightInstall(t, locks, "recover", "0.2.0", active, previous)
			if err := locks.Save(c.PluginLockFile); err != nil {
				t.Fatal(err)
			}
		}},
	}
	for _, mode := range []string{"replace", "merge"} {
		for _, tc := range cases {
			t.Run(mode+"/"+tc.name, func(t *testing.T) {
				liveReloadFixture(t)
				previous := []byte("max_retries: 7\n")
				if err := os.WriteFile(liveConfigPath, previous, 0o600); err != nil {
					t.Fatal(err)
				}
				pub, key, err := ed25519.GenerateKey(rand.Reader)
				if err != nil {
					t.Fatal(err)
				}
				cfg := pluginPreflightConfig(t)
				cfg.PluginTrustFile = writePluginTrust(t, pub)
				cfg.PluginBootRecovery = tc.bootRecovery
				tc.configure(t, cfg, key)
				before := pluginPreflightFiles(t, cfg)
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
				} else if err != nil || plan == nil {
					t.Fatalf("static-valid restore = plan:%v err:%v", plan, err)
				}
				assertPluginPreflightFiles(t, cfg, before)
			})
		}
	}
}

// TestRestoreStaticPreflightMatchesNextBootFailure proves the omitted check is
// the exact static failure the next boot observes, without claiming that guest
// initialization can be predicted.
func TestRestoreStaticPreflightMatchesNextBootFailure(t *testing.T) {
	liveReloadFixture(t)
	previous := []byte("max_retries: 7\n")
	if err := os.WriteFile(liveConfigPath, previous, 0o600); err != nil {
		t.Fatal(err)
	}
	pub, _, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	cfg := pluginPreflightConfig(t)
	cfg.PluginTrustFile = writePluginTrust(t, pub)
	cfg.PluginBootRecovery = false
	if err := os.WriteFile(filepath.Join(cfg.PluginDir, "broken.mvplugin"), []byte("not a zip archive"), 0o600); err != nil {
		t.Fatal(err)
	}
	docs, err := loadPluginDocuments(cfg)
	if err != nil {
		t.Fatal(err)
	}
	runtime, err := plugins.NewRuntime(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = runtime.Close(context.Background()) })
	runtime.SetLockPath(cfg.PluginLockFile)
	runtime.SetBootRecovery(false)
	bootErr := runtime.LoadDirWithPolicy(context.Background(), cfg.PluginDir, docs.trust, docs.locks)
	if bootErr == nil || !strings.Contains(bootErr.Error(), "invalid zip") {
		t.Fatalf("next boot error = %v, want the corrupt archive refusal", bootErr)
	}
	before := pluginPreflightFiles(t, cfg)
	var incoming bytes.Buffer
	if err := config.WriteYAML(&incoming, cfg); err != nil {
		t.Fatal(err)
	}
	plan, err := prepareRestoreConfig(incoming.Bytes(), "replace")
	if err == nil || plan != nil || !strings.Contains(err.Error(), "invalid zip") {
		t.Fatalf("restore preflight = plan:%v err:%v, want the same static refusal", plan, err)
	}
	assertPluginPreflightFiles(t, cfg, before)
}

// Keep the digest helper local to this regression corpus explicit: archive
// identity is the whole package digest, not the module digest.
func pluginHash(raw []byte) string {
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}
