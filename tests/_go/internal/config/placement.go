package config

// H1 regression: the placement gate is one owner for every plugin security
// file, not just the lock. plugin_trust_file and plugin_credentials_file select
// the signers and credential digests the process trusts; a co-located entry in
// an attacker-writable plugin directory is a plantable channel exactly like the
// lock (a guest can replace the trust store or flip a link to redirect a
// follow-commit). Before H1 only plugin_lock_file was gated, so an inside-placed
// trust or credentials file loaded cleanly. This table drives all three keys
// through the real Validate boundary with the same shapes, plus the inbox
// protection decision: plugin_inbox_dir is attacker-writable by design (it
// receives untrusted .mvplugin drops), so it is a protected directory for every
// security file, not only the lock.

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// pluginFileKeys enumerates the security files the one placement owner gates,
// each with its setter, so a new file key joins the table deliberately.
var pluginFileKeys = []struct {
	key string
	set func(*Config, string)
}{
	{"plugin_lock_file", func(c *Config, v string) { c.PluginLockFile = v }},
	{"plugin_trust_file", func(c *Config, v string) { c.PluginTrustFile = v }},
	{"plugin_credentials_file", func(c *Config, v string) { c.PluginCredentialsFile = v }},
}

// TestPluginSecurityFilePlacementGate generalizes the lock placement contract
// to every plugin security file. Each key is refused when its literal entry,
// resolved target or any traversed physical prefix lies inside plugin_dir or
// plugin_inbox_dir, and accepted only for an entirely-outside resolution. The
// refusal names the offending file key and the protected directory key.
func TestPluginSecurityFilePlacementGate(t *testing.T) {
	// placement builds a config with one protected directory and one security
	// file, then returns the Validate verdict.
	placement := func(t *testing.T, fileKey string, set func(*Config, string), dirKey, dir, file string) error {
		t.Helper()
		c := Default()
		switch dirKey {
		case "plugin_dir":
			c.PluginDir = dir
		case "plugin_inbox_dir":
			c.PluginInboxDir = dir
			// The inbox cross-field dependency (L14) requires plugin_dir and
			// plugin_lock_file. Supply valid outside ones so the placement
			// gate, not the dead-pair rule, is the refusal this test exercises.
			// A plugin_lock_file test key overwrites the lock below with its own
			// (inside or outside) value, which is exactly the shape under test.
			c.PluginDir = t.TempDir()
			c.PluginLockFile = filepath.Join(t.TempDir(), "lock.json")
		}
		set(c, file)
		return c.Validate()
	}
	requireRefused := func(t *testing.T, err error, fileKey, dirKey string) {
		t.Helper()
		if err == nil {
			t.Fatalf("%s inside %s accepted, want the placement gate refusal", fileKey, dirKey)
		}
		if !strings.Contains(err.Error(), fileKey+":") || !strings.Contains(err.Error(), dirKey) {
			t.Fatalf("refusal must name both %s and %s: %v", fileKey, dirKey, err)
		}
	}

	for _, file := range pluginFileKeys {
		t.Run(file.key, func(t *testing.T) {
			for _, dirKey := range []string{"plugin_dir", "plugin_inbox_dir"} {
				t.Run(dirKey, func(t *testing.T) {
					t.Run("direct inside refused", func(t *testing.T) {
						dir := t.TempDir()
						err := placement(t, file.key, file.set, dirKey, dir, filepath.Join(dir, "security.json"))
						requireRefused(t, err, file.key, dirKey)
					})
					t.Run("symlink resolved inside refused", func(t *testing.T) {
						root := t.TempDir()
						dir := filepath.Join(root, "plugins")
						cfgDir := filepath.Join(root, "config")
						if err := os.MkdirAll(dir, 0o700); err != nil {
							t.Fatal(err)
						}
						if err := os.MkdirAll(cfgDir, 0o700); err != nil {
							t.Fatal(err)
						}
						target := filepath.Join(dir, "security.json")
						if err := os.WriteFile(target, []byte("{}"), 0o600); err != nil {
							t.Fatal(err)
						}
						link := filepath.Join(cfgDir, "security.json")
						if err := os.Symlink(target, link); err != nil {
							t.Skipf("symlinks unavailable: %v", err)
						}
						requireRefused(t, placement(t, file.key, file.set, dirKey, dir, link), file.key, dirKey)
					})
					t.Run("dangling link into dir refused", func(t *testing.T) {
						root := t.TempDir()
						dir := filepath.Join(root, "plugins")
						cfgDir := filepath.Join(root, "config")
						if err := os.MkdirAll(dir, 0o700); err != nil {
							t.Fatal(err)
						}
						if err := os.MkdirAll(cfgDir, 0o700); err != nil {
							t.Fatal(err)
						}
						link := filepath.Join(cfgDir, "security.json")
						if err := os.Symlink(filepath.Join(dir, "not-created-yet.json"), link); err != nil {
							t.Skipf("symlinks unavailable: %v", err)
						}
						requireRefused(t, placement(t, file.key, file.set, dirKey, dir, link), file.key, dirKey)
					})
					t.Run("traversed prefix inside refused", func(t *testing.T) {
						root := t.TempDir()
						dir := filepath.Join(root, "plugins")
						outside := filepath.Join(root, "outside")
						if err := os.MkdirAll(dir, 0o700); err != nil {
							t.Fatal(err)
						}
						if err := os.MkdirAll(outside, 0o700); err != nil {
							t.Fatal(err)
						}
						if err := os.Symlink(outside, filepath.Join(dir, "link")); err != nil {
							t.Skipf("symlinks unavailable: %v", err)
						}
						// The final target is outside, but the walk reads the
						// attacker-writable in-dir link, which can be flipped to
						// redirect the ".." over any outside victim.
						raw := dir + "/link/../security.json"
						requireRefused(t, placement(t, file.key, file.set, dirKey, dir, raw), file.key, dirKey)
					})
					t.Run("legitimate outside accepted", func(t *testing.T) {
						root := t.TempDir()
						dir := filepath.Join(root, "plugins")
						cfgDir := filepath.Join(root, "config")
						if err := os.MkdirAll(dir, 0o700); err != nil {
							t.Fatal(err)
						}
						if err := os.MkdirAll(cfgDir, 0o700); err != nil {
							t.Fatal(err)
						}
						if err := placement(t, file.key, file.set, dirKey, dir, filepath.Join(cfgDir, "security.json")); err != nil {
							t.Fatalf("outside %s rejected: %v", file.key, err)
						}
					})
					t.Run("outside deployment symlink accepted", func(t *testing.T) {
						root := t.TempDir()
						dir := filepath.Join(root, "plugins")
						cfgDir := filepath.Join(root, "config")
						if err := os.MkdirAll(dir, 0o700); err != nil {
							t.Fatal(err)
						}
						if err := os.MkdirAll(cfgDir, 0o700); err != nil {
							t.Fatal(err)
						}
						target := filepath.Join(cfgDir, "real-security.json")
						if err := os.WriteFile(target, []byte("{}"), 0o600); err != nil {
							t.Fatal(err)
						}
						link := filepath.Join(cfgDir, "security.json")
						if err := os.Symlink(target, link); err != nil {
							t.Skipf("symlinks unavailable: %v", err)
						}
						if err := placement(t, file.key, file.set, dirKey, dir, link); err != nil {
							t.Fatalf("legitimate outside symlinked %s rejected: %v", file.key, err)
						}
					})
				})
			}
			t.Run("empty key accepted", func(t *testing.T) {
				if err := placement(t, file.key, file.set, "plugin_dir", t.TempDir(), ""); err != nil {
					t.Fatalf("empty %s rejected: %v", file.key, err)
				}
			})
		})
	}
}
