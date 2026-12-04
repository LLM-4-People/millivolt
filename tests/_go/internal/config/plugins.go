package config

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"syscall"
	"testing"
)

// pluginPathFields enumerates every plugin path setting with its setter, so
// the length-check table drives each field independently through the real
// Validate boundary. A new path field joins this list deliberately.
var pluginPathFields = []struct {
	key string
	set func(*Config, string)
}{
	{"plugin_dir", func(c *Config, v string) { c.PluginDir = v }},
	{"plugin_credentials_file", func(c *Config, v string) { c.PluginCredentialsFile = v }},
	{"plugin_trust_file", func(c *Config, v string) { c.PluginTrustFile = v }},
	{"plugin_lock_file", func(c *Config, v string) { c.PluginLockFile = v }},
	{"plugin_inbox_dir", func(c *Config, v string) { c.PluginInboxDir = v }},
}

// TestPluginPathWhitespaceAndControlBytesRefused is the R6-C10 regression:
// the length-only gate admitted a whitespace-only or control-byte path, which
// one owner trimmed to "off" (rule packs) while another claimed it as a
// directory named with spaces. Every path key refuses the spelling at
// Validate, naming itself, and the plain spellings stay accepted.
func TestPluginPathWhitespaceAndControlBytesRefused(t *testing.T) {
	refused := []struct {
		name  string
		value string
	}{
		{"whitespace only", "   "},
		{"leading space", " /srv/plugins"},
		{"trailing space", "/srv/plugins "},
		{"NUL byte", "/srv/plu\x00gins"},
		{"newline", "/srv/plugins\n"},
	}
	for _, f := range pluginPathFields {
		for _, tc := range refused {
			t.Run(f.key+" "+tc.name, func(t *testing.T) {
				c := Default()
				f.set(c, tc.value)
				if f.key == "plugin_inbox_dir" {
					c.PluginDir = "pdir"
					c.PluginLockFile = "plock.json"
				}
				err := c.Validate()
				if err == nil {
					t.Fatalf("%s = %q accepted, want a refusal", f.key, tc.value)
				}
				if !strings.HasPrefix(err.Error(), f.key+":") {
					t.Fatalf("refusal must name %s itself: %v", f.key, err)
				}
			})
		}
		t.Run(f.key+" plain spelling accepted", func(t *testing.T) {
			c := Default()
			f.set(c, "/srv/plugins/inner space")
			if f.key == "plugin_inbox_dir" {
				c.PluginDir = "pdir"
				c.PluginLockFile = "plock.json"
			}
			if err := c.Validate(); err != nil {
				t.Fatalf("%s with an inner space rejected: %v", f.key, err)
			}
		})
	}
	// The exact divergence: an enabled platform with a whitespace-only
	// plugin_dir used to load, skip rule packs and claim a directory named
	// with spaces.
	c := Default()
	c.PluginsEnabled = true
	c.PluginDir = "   "
	err := c.Validate()
	if err == nil || !strings.HasPrefix(err.Error(), "plugin_dir:") {
		t.Fatalf("enabled platform with a whitespace-only plugin_dir: %v", err)
	}
}

// TestPluginDirectoryResolvesUnconditionally is the R7-C8 regression: the
// two plugin directories were resolved only inside the security-file
// placement gate, which returns early when no lock, trust or credentials
// file is configured, so plugin_dir set to an existing regular file (a
// spelling the resolver refuses) loaded cleanly exactly when an unrelated
// key was unset. The directories now resolve as their own rule at Validate;
// a missing directory stays accepted as absence.
func TestPluginDirectoryResolvesUnconditionally(t *testing.T) {
	root := t.TempDir()
	file := filepath.Join(root, "not-a-dir")
	if err := os.WriteFile(file, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	sep := string(filepath.Separator)
	for _, f := range []struct {
		key string
		set func(*Config, string)
	}{
		{"plugin_dir", func(c *Config, v string) { c.PluginDir = v }},
		{"plugin_inbox_dir", func(c *Config, v string) { c.PluginInboxDir = v }},
	} {
		for _, enabled := range []bool{false, true} {
			name := f.key + " on a regular file"
			if enabled {
				name += " enabled"
			}
			t.Run(name, func(t *testing.T) {
				c := Default()
				c.PluginsEnabled = enabled
				f.set(c, file+sep)
				if f.key == "plugin_inbox_dir" {
					c.PluginDir = filepath.Join(root, "plugins")
					c.PluginLockFile = filepath.Join(root, "plugins.lock.json")
				}
				err := c.Validate()
				if err == nil {
					t.Fatalf("%s set to a regular file with no security file configured accepted, want a refusal", f.key)
				}
				if !strings.HasPrefix(err.Error(), f.key+":") || !errors.Is(err, syscall.ENOTDIR) {
					t.Fatalf("refusal must name %s and ENOTDIR: %v", f.key, err)
				}
			})
		}
	}
	t.Run("missing directory accepted", func(t *testing.T) {
		c := Default()
		c.PluginDir = filepath.Join(root, "missing", "plugins")
		if err := c.Validate(); err != nil {
			t.Fatalf("missing plugin_dir rejected: %v", err)
		}
	})
}

// TestPluginPathLengthChecksAreIndependent is the R1-22 regression: the
// ported PR checked plugin_inbox_dir only inside an over-long plugin_lock_file
// branch and named the wrong field, so an over-long lock path alone loaded
// cleanly and failed later at boot, misattributed. Every path field must be
// rejected on its own, at the one RulePackMaxPathLen cap, naming its own key.
func TestPluginPathLengthChecksAreIndependent(t *testing.T) {
	// longPath builds a path of exactly n bytes from short components (each at
	// most 8 bytes), so resolution never hits ENAMETOOLONG on a single huge
	// component; absent components are appended literally.
	longPath := func(n int) string {
		var parts []string
		remaining := n
		for remaining > 0 {
			sep := 0
			if len(parts) > 0 {
				sep = 1
			}
			avail := remaining - sep
			if avail <= 0 {
				break
			}
			l := avail
			if l > 8 {
				l = 8
			}
			parts = append(parts, strings.Repeat("a", l))
			remaining -= sep + l
		}
		return strings.Join(parts, "/")
	}
	// value picks the fixture spelling per field. Both plugin directories
	// resolve through physpath at Validate (R7-C8), which absolutizes against
	// cwd and lstats each prefix. The kernel resolves at most PATH_MAX-1
	// (4095) absolute bytes, one less than the 4096 config cap, so an at-cap
	// directory cannot survive resolution from any cwd: acceptance is proven
	// at the resolvable ceiling with an absolute short-component path, while
	// the over-cap arm (n > cap) fires the length check first and proves the
	// config cap itself. plugin_inbox_dir coexists with plugin_lock_file
	// (L14). The file keys are not resolved without a coexisting security
	// file, so a single n-byte component isolates their length check.
	value := func(key string, n int) string {
		if key == "plugin_inbox_dir" || key == "plugin_dir" {
			if n > RulePackMaxPathLen {
				return "/" + longPath(n-1)
			}
			return "/" + longPath(4094)
		}
		return strings.Repeat("a", n)
	}
	satisfyDeps := func(c *Config, key string) {
		if key == "plugin_inbox_dir" {
			c.PluginDir = "pdir"
			c.PluginLockFile = "plock.json"
		}
	}
	for _, f := range pluginPathFields {
		t.Run(f.key, func(t *testing.T) {
			c := Default()
			f.set(c, value(f.key, RulePackMaxPathLen))
			satisfyDeps(c, f.key)
			if err := c.Validate(); err != nil {
				t.Fatalf("%s at the cap was rejected: %v", f.key, err)
			}
			c = Default()
			f.set(c, value(f.key, RulePackMaxPathLen+1))
			satisfyDeps(c, f.key)
			err := c.Validate()
			if err == nil {
				t.Fatalf("%s over the cap was accepted on its own", f.key)
			}
			if !strings.Contains(err.Error(), f.key+":") {
				t.Fatalf("error must name %s itself: %v", f.key, err)
			}
			if want := fmt.Sprintf("at most %d bytes", RulePackMaxPathLen); !strings.Contains(err.Error(), want) {
				t.Fatalf("error must state the single cap owner %q: %v", want, err)
			}
		})
	}
	// The exact PR defect shape: an over-long lock file with a valid inbox
	// must fail naming plugin_lock_file, never plugin_inbox_dir.
	c := Default()
	c.PluginLockFile = strings.Repeat("a", RulePackMaxPathLen+1)
	c.PluginInboxDir = "inbox"
	err := c.Validate()
	if err == nil || !strings.Contains(err.Error(), "plugin_lock_file:") || strings.Contains(err.Error(), "plugin_inbox_dir") {
		t.Fatalf("over-long lock file with a valid inbox: %v", err)
	}

	// R8-C6: a relative directory value at the cap is inside the byte cap
	// but unresolvable, because the resolver makes it absolute against the
	// working directory and the kernel resolves at most PATH_MAX-1 bytes.
	// The refusal names the key and the real rule, never the raw lstat text.
	for _, f := range pluginPathFields {
		if f.key != "plugin_dir" && f.key != "plugin_inbox_dir" {
			continue
		}
		t.Run(f.key+" relative at the cap", func(t *testing.T) {
			c := Default()
			f.set(c, longPath(RulePackMaxPathLen))
			satisfyDeps(c, f.key)
			err := c.Validate()
			if err == nil {
				t.Fatal("a relative directory path at the cap was accepted although it cannot resolve")
			}
			if !strings.HasPrefix(err.Error(), f.key+": path is too long to resolve") {
				t.Fatalf("error must name %s and the resolution rule: %v", f.key, err)
			}
			if want := fmt.Sprintf("under %d bytes", RulePackMaxPathLen); !strings.Contains(err.Error(), want) {
				t.Fatalf("error must state the absolute-path rule %q: %v", want, err)
			}
			if strings.Contains(err.Error(), "file name too long") {
				t.Fatalf("error leaks the raw resolver text: %v", err)
			}
		})
	}

	// R9-C9: the kernel gives ENAMETOOLONG for a single component over
	// NAME_MAX as well as for a path over the byte cap, and does not say
	// which. One message names both causes. A 256-byte component is refused
	// with the component wording, a 255-byte component is accepted, and the
	// total-length cause above prints the same message.
	resolutionMessage := fmt.Sprintf("path is too long to resolve (the absolute path must stay under %d bytes and no component may exceed %d bytes)", RulePackMaxPathLen, maxPathComponentBytes)
	for _, f := range pluginPathFields {
		if f.key != "plugin_dir" && f.key != "plugin_inbox_dir" {
			continue
		}
		t.Run(f.key+" component over NAME_MAX", func(t *testing.T) {
			c := Default()
			f.set(c, filepath.Join(t.TempDir(), strings.Repeat("a", maxPathComponentBytes+1)))
			satisfyDeps(c, f.key)
			err := c.Validate()
			if err == nil {
				t.Fatal("a directory path with a component over NAME_MAX was accepted")
			}
			if !strings.Contains(err.Error(), f.key+": "+resolutionMessage) {
				t.Fatalf("error must name %s and both causes, want %q: %v", f.key, resolutionMessage, err)
			}
		})
		// A short symlink whose target carries the long component is refused
		// with the same styled message (R10-C10): the cause is not visible
		// in the configured spelling, so the message cannot be keyed on it.
		t.Run(f.key+" component over NAME_MAX through a symlink", func(t *testing.T) {
			root := t.TempDir()
			if err := os.Symlink(filepath.Join(root, strings.Repeat("a", maxPathComponentBytes+1)), filepath.Join(root, "short")); err != nil {
				t.Fatal(err)
			}
			c := Default()
			link := filepath.Join(root, "short")
			f.set(c, link)
			satisfyDeps(c, f.key)
			// The refusal must come from resolving the link: the configured
			// value itself is the short symlink, not the long component.
			configured := map[string]string{"plugin_dir": c.PluginDir, "plugin_inbox_dir": c.PluginInboxDir}[f.key]
			if configured != link {
				t.Fatalf("%s was configured as %q, not as the symlink %q", f.key, configured, link)
			}
			err := c.Validate()
			if err == nil {
				t.Fatal("a symlink to a component over NAME_MAX was accepted")
			}
			if !strings.Contains(err.Error(), f.key+": "+resolutionMessage) {
				t.Fatalf("error must name %s and both causes, want %q: %v", f.key, resolutionMessage, err)
			}
			if strings.Contains(err.Error(), "file name too long") {
				t.Fatalf("error leaks the raw resolver text: %v", err)
			}
		})
		t.Run(f.key+" component at NAME_MAX", func(t *testing.T) {
			c := Default()
			f.set(c, filepath.Join(t.TempDir(), strings.Repeat("a", maxPathComponentBytes)))
			satisfyDeps(c, f.key)
			if err := c.Validate(); err != nil {
				t.Fatalf("a component of exactly NAME_MAX bytes was rejected: %v", err)
			}
		})
		t.Run(f.key+" relative at the cap prints one message", func(t *testing.T) {
			c := Default()
			f.set(c, longPath(RulePackMaxPathLen))
			satisfyDeps(c, f.key)
			err := c.Validate()
			if err == nil {
				t.Fatal("a relative directory path at the cap was accepted although it cannot resolve")
			}
			if !strings.Contains(err.Error(), resolutionMessage) {
				t.Fatalf("the total-length cause must print the same message, want %q: %v", resolutionMessage, err)
			}
		})
	}
}

// TestPluginHTTPAllowHostsValidation drives the fetch-boundary shape rules at
// both sides of every cap: entry count, per-entry byte length, and the exact
// host[:port] charset (a scheme or userinfo form is rejected, never parsed).
func TestPluginHTTPAllowHostsValidation(t *testing.T) {
	hosts := func(n int) []string {
		out := make([]string, n)
		for i := range out {
			out[i] = fmt.Sprintf("host-%02d.example.invalid", i)
		}
		return out
	}
	longHost := strings.Repeat("a", PluginHTTPAllowHostMaxLen-len(".example")) + ".example"
	if len(longHost) != PluginHTTPAllowHostMaxLen {
		t.Fatalf("test fixture host length = %d, want %d", len(longHost), PluginHTTPAllowHostMaxLen)
	}
	for _, tc := range []struct {
		name  string
		list  []string
		valid bool
	}{
		{"empty list", []string{}, true},
		{"nil list", nil, true},
		{"one host", []string{"plugins.example.invalid"}, true},
		{"host with port", []string{"plugins.example.invalid:8443"}, true},
		{"at the entry cap", hosts(PluginHTTPAllowHostsMax), true},
		{"above the entry cap", hosts(PluginHTTPAllowHostsMax + 1), false},
		{"at the byte cap", []string{longHost}, true},
		{"above the byte cap", []string{longHost + "a"}, false},
		{"empty entry", []string{""}, false},
		{"leading whitespace", []string{" plugins.example.invalid"}, false},
		{"trailing whitespace", []string{"plugins.example.invalid "}, false},
		{"scheme form", []string{"https://plugins.example.invalid"}, false},
		{"userinfo form", []string{"user@plugins.example.invalid"}, false},
		{"path", []string{"plugins.example.invalid/path"}, false},
		{"query", []string{"plugins.example.invalid?x=1"}, false},
		{"fragment", []string{"plugins.example.invalid#x"}, false},
		{"space inside", []string{"plugins example.invalid"}, false},
		{"tab inside", []string{"plugins\texample.invalid"}, false},
		{"newline inside", []string{"plugins\nexample.invalid"}, false},
		{"carriage return inside", []string{"plugins\rexample.invalid"}, false},
		{"second entry invalid", []string{"plugins.example.invalid", ""}, false},
		// The canonical host[:port] grammar (L1): dead forms the charset
		// check alone admitted are refused at load, never clamped.
		{"wildcard prefix", []string{"*.example.invalid"}, false},
		{"wildcard inside", []string{"plugins.*.invalid"}, false},
		{"port zero", []string{"plugins.example.invalid:0"}, false},
		{"port above the band", []string{"plugins.example.invalid:65536"}, false},
		{"non-numeric port", []string{"plugins.example.invalid:abc"}, false},
		{"empty port", []string{"plugins.example.invalid:"}, false},
		{"hostless port", []string{":8443"}, false},
		{"unbracketed ipv6", []string{"2001:db8::1"}, false},
		{"bracketed ipv6", []string{"[2001:db8::1]"}, true},
		{"bracketed ipv6 with port", []string{"[::1]:8443"}, true},
		{"bracketed non-ip host", []string{"[plugins.example.invalid]"}, false},
		{"uppercase host", []string{"PLUGINS.example.invalid"}, false},
		{"percent-escaped host", []string{"plugins%2eexample.invalid"}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := Default()
			c.PluginHTTPAllowHosts = tc.list
			err := c.Validate()
			if tc.valid && err != nil {
				t.Fatalf("valid allowlist rejected: %v", err)
			}
			if !tc.valid {
				if err == nil {
					t.Fatal("invalid allowlist accepted")
				}
				if !strings.Contains(err.Error(), "plugin_http_allow_hosts") {
					t.Fatalf("error must name plugin_http_allow_hosts: %v", err)
				}
			}
		})
	}
	// A non-lowercase spelling is refused with the canonical image to use,
	// the same remedy the allowed_base_urls dead-form gate gives.
	upper := Default()
	upper.PluginHTTPAllowHosts = []string{"PLUGINS.example.invalid"}
	err := upper.Validate()
	if err == nil || !strings.Contains(err.Error(), `use "plugins.example.invalid"`) {
		t.Fatalf("uppercase host refusal must name the canonical spelling: %v", err)
	}
	// The clone copies the slice (no aliasing of the source): the same
	// fully-independent-snapshot contract every other top-level list
	// carries (R3-C6). A nil allowlist stays nil, so absent and empty never
	// merge into one value.
	src := Default()
	src.PluginHTTPAllowHosts = []string{"a.example"}
	clone := src.Clone()
	clone.PluginHTTPAllowHosts[0] = "mutated.example"
	if src.PluginHTTPAllowHosts[0] != "a.example" {
		t.Fatal("Clone aliases the plugin_http_allow_hosts slice")
	}
	nilSrc := Default()
	nilSrc.PluginHTTPAllowHosts = nil
	if nilClone := nilSrc.Clone(); nilClone.PluginHTTPAllowHosts != nil {
		t.Fatal("Clone turned a nil allowlist into an empty slice")
	}
	// The default allowlist is empty but never nil (it exports as a JSON
	// array); the clone keeps that distinction instead of merging empty
	// into absent.
	if emptyClone := Default().Clone(); emptyClone.PluginHTTPAllowHosts == nil {
		t.Fatal("Clone turned the empty default allowlist into nil")
	}
}

// TestPluginCrossFieldDependencies is the L14/CONFIG-1 regression: a setting
// that can never take effect must be refused at load, naming every missing key.
// Downloads need trust for signed remote sources and both storage keys for the
// install/update routes; the inbox needs the same storage pair. Valid complete
// dependencies and downloads-disabled controls load.
func TestPluginCrossFieldDependencies(t *testing.T) {
	for _, tc := range []struct {
		name     string
		set      func(*Config)
		wantKeys []string
	}{
		{"downloads without trust", func(c *Config) { c.PluginDownloadsEnabled = true },
			[]string{"plugin_downloads_enabled", "plugin_trust_file", "plugin_dir", "plugin_lock_file"}},
		{"downloads without dir or lock", func(c *Config) {
			c.PluginDownloadsEnabled = true
			c.PluginTrustFile = "ptrust.json"
		}, []string{"plugin_downloads_enabled", "plugin_dir", "plugin_lock_file"}},
		{"downloads without lock", func(c *Config) {
			c.PluginDownloadsEnabled = true
			c.PluginTrustFile = "ptrust.json"
			c.PluginDir = "pdir"
		}, []string{"plugin_downloads_enabled", "plugin_lock_file"}},
		{"downloads without dir", func(c *Config) {
			c.PluginDownloadsEnabled = true
			c.PluginTrustFile = "ptrust.json"
			c.PluginLockFile = "plock.json"
		}, []string{"plugin_downloads_enabled", "plugin_dir"}},
		{"downloads with complete dependencies", func(c *Config) {
			c.PluginDownloadsEnabled = true
			c.PluginTrustFile = "ptrust.json"
			c.PluginDir = "pdir"
			c.PluginLockFile = "plock.json"
		}, nil},
		{"downloads disabled needs no storage", func(c *Config) {
			c.PluginTrustFile = "ptrust.json"
		}, nil},
		{"inbox without dir or lock", func(c *Config) { c.PluginInboxDir = "pinbox" },
			[]string{"plugin_inbox_dir", "plugin_dir", "plugin_lock_file"}},
		{"inbox without lock", func(c *Config) { c.PluginInboxDir = "pinbox"; c.PluginDir = "pdir" },
			[]string{"plugin_inbox_dir", "plugin_lock_file"}},
		{"inbox without dir", func(c *Config) { c.PluginInboxDir = "pinbox"; c.PluginLockFile = "plock.json" },
			[]string{"plugin_inbox_dir", "plugin_dir"}},
		{"inbox with dir and lock", func(c *Config) {
			c.PluginInboxDir = "pinbox"
			c.PluginDir = "pdir"
			c.PluginLockFile = "plock.json"
		}, nil},
		{"all off", func(c *Config) {}, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := Default()
			tc.set(c)
			err := c.Validate()
			if len(tc.wantKeys) == 0 {
				if err != nil {
					t.Fatalf("valid plugin pair rejected: %v", err)
				}
				return
			}
			if err == nil {
				t.Fatal("dead plugin cross-field pair accepted")
			}
			for _, key := range tc.wantKeys {
				if !strings.Contains(err.Error(), key) {
					t.Fatalf("error must name %s: %v", key, err)
				}
			}
		})
	}
}

// TestPluginDefaultsDenyByDefault pins the shipped posture from the one
// defaults owner: the platform is off, every path is empty, the fetch
// allowlist is an empty list (never nil, so it exports as a JSON array), and
// no rule-pack metadata is present. Boot recovery is the one default-true
// plugin key: it heals an invalid archive from a verified previous one and
// grants nothing by itself.
func TestPluginDefaultsDenyByDefault(t *testing.T) {
	c := Default()
	if c.PluginsEnabled {
		t.Error("Default().PluginsEnabled = true, want false")
	}
	if c.PluginDownloadsEnabled {
		t.Error("Default().PluginDownloadsEnabled = true, want false")
	}
	if !c.PluginBootRecovery {
		t.Error("Default().PluginBootRecovery = false, want the healing switch on")
	}
	for _, f := range pluginPathFields {
		if v := c.fieldValue(f.key).(string); v != "" {
			t.Errorf("Default().%s = %q, want empty", f.key, v)
		}
	}
	if c.PluginHTTPAllowHosts == nil || len(c.PluginHTTPAllowHosts) != 0 {
		t.Errorf("Default().PluginHTTPAllowHosts = %#v, want an empty non-nil list", c.PluginHTTPAllowHosts)
	}
	if c.RulePackOrigins != nil {
		t.Errorf("Default().RulePackOrigins = %#v, want nil", c.RulePackOrigins)
	}
	if err := c.Validate(); err != nil {
		t.Fatalf("Default() with the plugin surface is invalid: %v", err)
	}
	b, err := json.Marshal(c.Map()["plugin_http_allow_hosts"])
	if err != nil || string(b) != "[]" {
		t.Fatalf("plugin_http_allow_hosts JSON = %s (%v), want []", b, err)
	}
}

// TestPluginSchemaMetadata pins the plugins category and the nine boot-bound
// fields: the numeric caps are schema metadata owned by the same constants
// Validate reads, the help describes the fetch boundary honestly (no
// credential guarantee, no runtime facts owned by another package), and the
// category and surface fields name the module surface with the shipped labels
// so a pack-only revert cannot regenerate green.
func TestPluginSchemaMetadata(t *testing.T) {
	var category *Category
	for _, c := range Categories() {
		if c.ID == "plugins" {
			c := c
			category = &c
			break
		}
	}
	if category == nil || category.Label == "" || category.Help == "" {
		t.Fatalf("plugins category missing or undocumented: %+v", category)
	}
	wantKind := map[string]Kind{
		"plugins_enabled":          KindBool,
		"plugin_dir":               KindString,
		"plugin_credentials_file":  KindString,
		"plugin_trust_file":        KindString,
		"plugin_lock_file":         KindString,
		"plugin_inbox_dir":         KindString,
		"plugin_downloads_enabled": KindBool,
		"plugin_http_allow_hosts":  KindStrings,
		"plugin_boot_recovery":     KindBool,
	}
	for key, kind := range wantKind {
		f := FieldByKey(key)
		if f == nil {
			t.Errorf("%s missing from Schema()", key)
			continue
		}
		if f.Category != "plugins" || f.Kind != kind || f.HotReload {
			t.Errorf("%s = category %q kind %q hot_reload %v, want plugins/%s/false", key, f.Category, f.Kind, f.HotReload, kind)
		}
		if strings.Contains(f.Help, "Guests never receive credentials") {
			t.Errorf("%s help still claims guests never receive credentials", key)
		}
	}
	for _, f := range pluginPathFields {
		schema := FieldByKey(f.key)
		if schema == nil || schema.Max == nil || *schema.Max != RulePackMaxPathLen {
			t.Errorf("%s schema max = %+v, want the RulePackMaxPathLen owner (%d)", f.key, schema, RulePackMaxPathLen)
		}
	}
	hosts := FieldByKey("plugin_http_allow_hosts")
	if hosts == nil || hosts.Max == nil || *hosts.Max != PluginHTTPAllowHostsMax {
		t.Fatalf("plugin_http_allow_hosts schema max = %+v, want %d", hosts, PluginHTTPAllowHostsMax)
	}
	for _, stale := range []string{"5s timeout", "64 KiB"} {
		if strings.Contains(hosts.Help, stale) {
			t.Errorf("plugin_http_allow_hosts help hardcodes the runtime fact %q owned by the fetch implementation", stale)
		}
	}
	for _, want := range []string{"fetch boundary", "not a credential guarantee"} {
		if !strings.Contains(hosts.Help, want) {
			t.Errorf("plugin_http_allow_hosts help omits %q: %s", want, hosts.Help)
		}
	}
	enabled := FieldByKey("plugins_enabled")
	if enabled == nil || !strings.Contains(enabled.Help, "Restart required") || !strings.Contains(enabled.Help, "re-merged on reload") {
		t.Errorf("plugins_enabled help must separate the boot-bound switch from reloadable pack contents: %+v", enabled)
	}
	// A8 module-surface truthfulness: the category and the two surface fields
	// must name the sandboxed module surface, not just rule packs, and the two
	// labels must be the shipped module wording. Reverting to pack-only help or
	// the retired pack labels reddens here even after regeneration (R2-C12).
	dir := FieldByKey("plugin_dir")
	if enabled == nil || dir == nil {
		t.Fatalf("plugins_enabled/plugin_dir missing from Schema()")
	}
	if enabled.Label != "Enable plugins" {
		t.Errorf("plugins_enabled label = %q, want %q", enabled.Label, "Enable plugins")
	}
	if dir.Label != "Plugin directory" {
		t.Errorf("plugin_dir label = %q, want %q", dir.Label, "Plugin directory")
	}
	for _, want := range []string{"exclusive single-writer claim", "local filesystem", "operator convention"} {
		if !strings.Contains(dir.Help, want) {
			t.Errorf("plugin_dir help omits %q: %s", want, dir.Help)
		}
	}
	lock := FieldByKey("plugin_lock_file")
	if lock == nil {
		t.Fatal("plugin_lock_file missing from Schema()")
	}
	for _, want := range []string{"Different plugin_dir values must not share this lock file", "not a shared lock document"} {
		if !strings.Contains(lock.Help, want) {
			t.Errorf("plugin_lock_file help omits %q: %s", want, lock.Help)
		}
	}
	downloads := FieldByKey("plugin_downloads_enabled")
	if downloads == nil {
		t.Fatal("plugin_downloads_enabled missing from Schema()")
	}
	for _, want := range []string{"plugin_trust_file", "plugin_dir", "plugin_lock_file", "refused at load"} {
		if !strings.Contains(downloads.Help, want) {
			t.Errorf("plugin_downloads_enabled help omits dependency %q: %s", want, downloads.Help)
		}
	}
	const moduleSurface = ".wasm manifest pairs and .mvplugin archives"
	for _, f := range []struct {
		name string
		help string
	}{
		{"plugins category", category.Help},
		{"plugins_enabled", enabled.Help},
		{"plugin_dir", dir.Help},
	} {
		if !strings.Contains(f.help, moduleSurface) {
			t.Errorf("%s help omits the module surface %q: %s", f.name, moduleSurface, f.help)
		}
	}
	for _, f := range []struct {
		name string
		help string
	}{
		{"plugins category", category.Help},
		{"plugins_enabled", enabled.Help},
	} {
		if !strings.Contains(f.help, "WASM modules") {
			t.Errorf("%s help omits %q: %s", f.name, "WASM modules", f.help)
		}
	}
	// Negative pin: a category description that names rule packs but no module
	// surface is the pack-only regression, whatever its exact wording.
	if strings.Contains(category.Help, "rule packs") && !strings.Contains(category.Help, "modules") {
		t.Errorf("plugins category help is pack-only (names rule packs, no module surface): %s", category.Help)
	}
}

// TestPluginSchemaFieldCountGuidesMatchOwner pins the spelled-out count of
// plugin configuration fields in the two documents that state it to the
// number of plugins-category fields in Schema(). The documents spell the
// number in words, so the words are this test's own table.
func TestPluginSchemaFieldCountGuidesMatchOwner(t *testing.T) {
	count := 0
	for _, field := range Schema() {
		if field.Category == "plugins" {
			count++
		}
	}
	words := []string{"zero", "one", "two", "three", "four", "five", "six", "seven", "eight", "nine", "ten",
		"eleven", "twelve", "thirteen", "fourteen", "fifteen", "sixteen"}
	if count >= len(words) {
		t.Fatalf("plugins category holds %d fields; extend the number words table", count)
	}
	for _, path := range []string{"docs/plugin-ecosystem.md", "docs/dashboard.md"} {
		text := strings.Join(strings.Fields(repositoryText(t, path)), " ")
		want := fmt.Sprintf("holds the %s boot-bound configuration fields", words[count])
		if path == "docs/dashboard.md" {
			want = fmt.Sprintf("holds the %s configuration fields", words[count])
		}
		if !strings.Contains(text, want) {
			t.Errorf("%s does not state %q (%d plugins fields in Schema())", path, want, count)
		}
	}
}

// TestPluginsCategoryHelpDerivedFromSchema pins the M1 summary derivation:
// the category's reload sentence classifies every plugins key exactly as the
// per-field HotReload flag does, never a hand-picked subset. While every
// plugins key is boot-bound the sentence must say so; the old two-key
// wording is the regression, whatever the surrounding prose.
func TestPluginsCategoryHelpDerivedFromSchema(t *testing.T) {
	var category *Category
	for _, c := range Categories() {
		if c.ID == "plugins" {
			c := c
			category = &c
			break
		}
	}
	if category == nil {
		t.Fatal("plugins category missing from Categories()")
	}
	var boot, hot []string
	for _, f := range Schema() {
		if f.Category != "plugins" {
			continue
		}
		if f.HotReload {
			hot = append(hot, f.Key)
		} else {
			boot = append(boot, f.Key)
		}
	}
	if len(boot) == 0 {
		t.Fatal("Schema() declares no boot-bound plugins keys")
	}
	if len(hot) == 0 {
		if !strings.Contains(category.Help, "Every plugin key is boot-bound; restart to change them.") {
			t.Errorf("category help omits the derived all-boot-bound sentence: %s", category.Help)
		}
	} else {
		for _, key := range boot {
			if !strings.Contains(category.Help, key) {
				t.Errorf("boot-bound key %s absent from the category summary: %s", key, category.Help)
			}
		}
	}
	if strings.Contains(category.Help, "The plugins_enabled switch and plugin_dir are boot-bound") {
		t.Error("category help still names the hand-picked two-key subset")
	}
}

// TestRulePackOriginsAreRuntimeMetadata pins the origins contract: excluded
// from the exported payload, the written YAML and the config revision;
// deep-copied by Clone; and rejected as an input key on both the YAML and
// Settings paths, so metadata can never be injected as policy.
func TestRulePackOriginsAreRuntimeMetadata(t *testing.T) {
	c := Default()
	c.RulePackOrigins = []RulePackOrigin{{File: "pack.yaml", Keys: []string{"providers", "model_rules"}}}
	if _, ok := c.Map()["rule_pack_origins"]; ok {
		t.Error("Map() exports rule_pack_origins")
	}
	var buf bytes.Buffer
	if err := WriteYAML(&buf, c); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(buf.String(), "rule_pack_origins") {
		t.Error("WriteYAML renders rule_pack_origins")
	}
	if configRevision(c) != configRevision(Default()) {
		t.Error("rule-pack origins changed the config revision")
	}
	clone := c.Clone()
	clone.RulePackOrigins[0].File = "other.yaml"
	clone.RulePackOrigins[0].Keys[0] = "changed"
	if c.RulePackOrigins[0].File != "pack.yaml" || c.RulePackOrigins[0].Keys[0] != "providers" {
		t.Errorf("Clone aliases the origins metadata: %+v", c.RulePackOrigins)
	}
	if Default().Clone().RulePackOrigins != nil {
		t.Error("Clone must preserve nil origins")
	}
	if err := c.Apply(map[string]any{"rule_pack_origins": []any{}}); err == nil {
		t.Error("Apply accepted rule_pack_origins as a setting")
	}
	path := filepath.Join(t.TempDir(), "c.yaml")
	if err := os.WriteFile(path, []byte("rule_pack_origins:\n  - file: hostile.yaml\n    keys: [providers]\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	got, skipped, err := LoadFileStrict(path)
	if err != nil {
		t.Fatalf("origins debris failed the load instead of being dropped: %v", err)
	}
	if got.RulePackOrigins != nil {
		t.Errorf("YAML injected origins metadata: %+v", got.RulePackOrigins)
	}
	found := false
	for _, key := range skipped {
		if key == "rule_pack_origins" {
			found = true
		}
	}
	if !found {
		t.Errorf("origins debris not reported as dropped: %v", skipped)
	}
}

// settingsRestartRequired serves GET /admin/config and decodes the
// restart_required list, the one badge surface the Settings sheet reads.
func settingsRestartRequired(t *testing.T, h *Handler) []string {
	t.Helper()
	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, httptest.NewRequest(http.MethodGet, "/admin/config", nil))
	if rr.Code != http.StatusOK {
		t.Fatalf("GET /admin/config = %d %s", rr.Code, rr.Body.String())
	}
	var doc struct {
		RestartRequired []string `json:"restart_required"`
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &doc); err != nil {
		t.Fatal(err)
	}
	return doc.RestartRequired
}

// TestSettingsRestartRequiredSurvivesBootBoundEffective is the R1-15
// regression: the ported PR forced plugins_enabled/plugin_dir back to their
// boot values in the reloaded snapshot before diffing, so the effective
// snapshot always equalled boot for those keys and Settings answered "saved"
// with no restart badge while the runtime kept the boot value. The persisted
// file, not the forced effective snapshot, must drive the boot-bound diff.
// The Effective wiring below reproduces exactly the forced snapshot the PR's
// reload produced.
func TestSettingsRestartRequiredSurvivesBootBoundEffective(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.yaml")
	boot := Default()
	persisted := Default()
	persisted.PluginsEnabled = true
	persisted.PluginDir = "rule-packs"
	if err := WriteFile(path, persisted); err != nil {
		t.Fatal(err)
	}
	effective := persisted.Clone()
	effective.PluginsEnabled = boot.PluginsEnabled
	effective.PluginDir = boot.PluginDir
	h := &Handler{
		Path:      path,
		Startup:   boot,
		Effective: func() *Config { return effective.Clone() },
	}
	got := settingsRestartRequired(t, h)
	for _, key := range []string{"plugins_enabled", "plugin_dir"} {
		if !slices.Contains(got, key) {
			t.Fatalf("restart_required = %v, want %s badge despite the boot-bound effective value", got, key)
		}
	}
	// A save of an unrelated hot-reloadable key keeps the badge in the POST
	// response too: the persisted boot-bound change still awaits a restart.
	post := settingsPost(h, configRevision(persisted), `{"max_retries":2}`)
	if post.Code != http.StatusOK {
		t.Fatalf("POST = %d %s", post.Code, post.Body.String())
	}
	var saved struct {
		RestartRequired []string `json:"restart_required"`
	}
	if err := json.Unmarshal(post.Body.Bytes(), &saved); err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{"plugins_enabled", "plugin_dir"} {
		if !slices.Contains(saved.RestartRequired, key) {
			t.Fatalf("save response restart_required = %v, want %s", saved.RestartRequired, key)
		}
	}
	// Reverting the persisted file to the boot values clears the badge: the
	// report tracks the persisted intent, not a sticky plugin-key list.
	if err := WriteFile(path, Default()); err != nil {
		t.Fatal(err)
	}
	if got := settingsRestartRequired(t, h); len(got) != 0 {
		t.Fatalf("restart_required = %v after reverting to boot, want empty", got)
	}
}

// TestSettingsRestartRequiredIgnoresCLIOverrides pins the override arm of the
// persisted-file diff: a CLI-overridden key is pinned by its flag for the
// process lifetime, so a file value that differs from the boot snapshot must
// not badge restart, while a non-overridden boot-bound change still does.
func TestSettingsRestartRequiredIgnoresCLIOverrides(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.yaml")
	file := Default()
	file.Listen = "127.0.0.1:9090"
	file.HistorySize = Default().HistorySize + 1
	if err := WriteFile(path, file); err != nil {
		t.Fatal(err)
	}
	boot := Default()
	boot.Listen = "127.0.0.1:8081"
	h := &Handler{
		Path:      path,
		Startup:   boot,
		Overrides: map[string]string{"listen": "127.0.0.1:8081"},
		Effective: func() *Config {
			e := file.Clone()
			e.Listen = boot.Listen
			return e
		},
	}
	got := settingsRestartRequired(t, h)
	if slices.Contains(got, "listen") {
		t.Fatalf("restart_required = %v, a CLI-overridden key must not badge", got)
	}
	if !slices.Contains(got, "history_size") {
		t.Fatalf("restart_required = %v, want the history_size badge", got)
	}
}

// rulePackFixture builds the persisted operator config and the pack-merged
// effective snapshot with origins marking every pack-contributed key. The
// pack entries are distinct labels/rules so a bake-in is observable.
func rulePackFixture(t *testing.T) (operator, pack *Config) {
	t.Helper()
	operator = Default()
	operator.Providers = map[string]ProviderOverride{
		"operator.example": {CostKeys: []string{"usage.cost"}},
	}
	operator.ProviderAliases = map[string]string{"old.operator.example": "operator.example"}
	operator.ModelRules = []ModelRule{{Mode: "lower"}}
	operator.RequestOverrides = []RequestOverride{{Client: "operator-client", Headers: map[string]string{"x-operator-hint": "v1"}}}
	operator.SubConversations = []SubConversation{{Client: "operator-client", Params: []string{"sessionKey"}}}
	pack = operator.Clone()
	pack.Providers["pack.example"] = ProviderOverride{CostKeys: []string{"usage.total"}}
	pack.ProviderAliases["old.pack.example"] = "pack.example"
	pack.ModelRules = append(pack.ModelRules, ModelRule{Mode: "exact", From: "pack-model", To: "model"})
	pack.RequestOverrides = append(pack.RequestOverrides, RequestOverride{Client: "pack-client", Headers: map[string]string{"x-pack-hint": "v1"}})
	pack.SubConversations = append(pack.SubConversations, SubConversation{Client: "pack-client", Params: []string{"packKey"}})
	pack.RulePackOrigins = []RulePackOrigin{{
		File: "pack.yaml",
		Keys: []string{"providers", "provider_aliases", "model_rules", "request_overrides", "sub_conversations"},
	}}
	return operator, pack
}

// TestSettingsPostCannotBakeRulePackEntries is the R1-12 regression: the
// documented config_get -> set_config flow serves the pack-merged effective
// document, and posting it back used to bake the pack entries into
// proxy.yaml; the next reload merged the packs again and duplicate labels
// failed boot (lists double-appended silently). With origins marking the
// pack-contributed keys, a POST of the effective document must persist only
// the non-pack entries, so the next merge cannot duplicate.
func TestSettingsPostCannotBakeRulePackEntries(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.yaml")
	operator, pack := rulePackFixture(t)
	if err := WriteFile(path, operator); err != nil {
		t.Fatal(err)
	}
	// The revision and the expected persisted shape come from the loaded
	// file, exactly as GET /admin/config serves them: load normalizes empty
	// collections, so a hand-built config is not the persisted identity.
	baseline, _, err := LoadFileStrict(path)
	if err != nil {
		t.Fatal(err)
	}
	h := &Handler{
		Path:      path,
		Startup:   Default(),
		Effective: func() *Config { return pack.Clone() },
	}
	// The round-trip: post the effective document (every schema key, pack
	// entries included) plus one legitimate non-pack edit.
	values := pack.Map()
	values["max_retries"] = 2
	body, err := json.Marshal(map[string]any{"revision": configRevision(baseline), "values": values})
	if err != nil {
		t.Fatal(err)
	}
	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, httptest.NewRequest(http.MethodPost, "/admin/config", bytes.NewReader(body)))
	if rr.Code != http.StatusOK {
		t.Fatalf("round-trip POST = %d %s", rr.Code, rr.Body.String())
	}
	got, err := LoadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	// Pack-contributed keys keep exactly the persisted operator entries: no
	// pack label can collide and no pack rule can double-append on the next
	// merge. The non-pack edit still applies.
	for _, check := range []struct {
		key  string
		got  any
		want any
	}{
		{"providers", got.Providers, baseline.Providers},
		{"provider_aliases", got.ProviderAliases, baseline.ProviderAliases},
		{"model_rules", got.ModelRules, baseline.ModelRules},
		{"request_overrides", got.RequestOverrides, baseline.RequestOverrides},
		{"sub_conversations", got.SubConversations, baseline.SubConversations},
	} {
		if !reflect.DeepEqual(check.got, check.want) {
			t.Errorf("%s baked pack entries into the file:\n got %#v\nwant %#v", check.key, check.got, check.want)
		}
	}
	if got.MaxRetries != 2 {
		t.Errorf("max_retries = %d, want the non-pack edit applied (2)", got.MaxRetries)
	}
	// The response keeps the persisted/effective distinction: values show the
	// operator-only file, effective still carries the live pack merge.
	var saved struct {
		Values    map[string]any `json:"values"`
		Effective map[string]any `json:"effective"`
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &saved); err != nil {
		t.Fatal(err)
	}
	if providers, ok := saved.Values["providers"].(map[string]any); !ok || providers["pack.example"] != nil {
		t.Errorf("save response values carry the pack provider: %v", saved.Values["providers"])
	}
	if providers, ok := saved.Effective["providers"].(map[string]any); !ok || providers["pack.example"] == nil {
		t.Errorf("save response effective lost the live pack merge: %v", saved.Effective["providers"])
	}
	// A pack-key-only edit is not persisted either: the save keeps the file's
	// own entries for that key instead of writing the form value.
	edit := map[string]any{"providers": map[string]any{
		"operator.example": map[string]any{"cost_keys": []any{"usage.changed"}},
		"extra.example":    map[string]any{},
	}}
	post := settingsPost(h, configRevision(got), mustJSON(t, edit))
	if post.Code != http.StatusOK {
		t.Fatalf("pack-key edit POST = %d %s", post.Code, post.Body.String())
	}
	after, err := LoadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(after.Providers, baseline.Providers) {
		t.Errorf("pack-key edit changed the persisted providers: %#v", after.Providers)
	}
}

// TestSettingsPostAppliesPackKeyEditsWithoutOrigins pins the guard's dormant
// arm: with no rule-pack origins on the live snapshot, no pack merge is live
// and every key stays writable, so an ordinary providers save persists.
func TestSettingsPostAppliesPackKeyEditsWithoutOrigins(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.yaml")
	operator, _ := rulePackFixture(t)
	if err := WriteFile(path, operator); err != nil {
		t.Fatal(err)
	}
	baseline, _, err := LoadFileStrict(path)
	if err != nil {
		t.Fatal(err)
	}
	h := &Handler{
		Path:      path,
		Startup:   Default(),
		Effective: func() *Config { return baseline.Clone() },
	}
	edit := map[string]any{"providers": map[string]any{
		"operator.example": map[string]any{"cost_keys": []any{"usage.changed"}},
	}}
	post := settingsPost(h, configRevision(baseline), mustJSON(t, edit))
	if post.Code != http.StatusOK {
		t.Fatalf("POST = %d %s", post.Code, post.Body.String())
	}
	got, err := LoadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if len(got.Providers) != 1 || !reflect.DeepEqual(got.Providers["operator.example"].CostKeys, []string{"usage.changed"}) {
		t.Errorf("providers = %#v, want the edit persisted without origins", got.Providers)
	}
}

// mustJSON encodes a Settings values object for the POST helper.
func mustJSON(t *testing.T, v any) string {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// TestPluginBootRecoveryToggle pins the recovery switch through the config
// owners: default true, boot-bound (a persisted change badges restart), and
// writable through the one Apply boundary as a real boolean.
func TestPluginBootRecoveryToggle(t *testing.T) {
	if !Default().PluginBootRecovery {
		t.Fatal("Default().PluginBootRecovery = false, want true")
	}
	field := FieldByKey("plugin_boot_recovery")
	if field == nil || field.Kind != KindBool || field.Category != "plugins" || field.HotReload {
		t.Fatalf("plugin_boot_recovery schema = %+v, want a boot-bound bool in plugins", field)
	}
	boot := Default()
	changed := Default()
	changed.PluginBootRecovery = false
	if changes := StartupBoundChanges(boot, changed); !slices.Contains(changes, "plugin_boot_recovery") {
		t.Fatalf("StartupBoundChanges = %v, want the plugin_boot_recovery badge", changes)
	}
	applied := Default()
	if err := applied.Apply(map[string]any{"plugin_boot_recovery": false}); err != nil {
		t.Fatalf("Apply plugin_boot_recovery: %v", err)
	}
	if applied.PluginBootRecovery {
		t.Fatal("Apply did not persist the false toggle")
	}
	if err := applied.Validate(); err != nil {
		t.Fatalf("Validate after the toggle: %v", err)
	}
	if err := applied.Apply(map[string]any{"plugin_boot_recovery": "not-a-bool"}); err == nil {
		t.Fatal("Apply accepted a non-boolean value for the bool toggle")
	}
}

// TestPluginLockPlacementGate is the R4-C1 regression: validatePlugins denies
// a plugin_lock_file whose real path lies inside plugin_dir or
// plugin_inbox_dir, fail-closed naming both keys, and accepts an outside
// placement. Those directories hold attacker-writable guest entries while
// Locks.Save commits through the atomicfile follow contract, so a co-located
// lock is a plantable symlink-overwrite channel. Resolution mirrors the kernel
// on both sides: the raw spelling is walked physically (never lexically cleaned
// first), so an intermediate link component cannot smuggle the lock inside, a
// co-located link flipped to an outside victim is refused by its literal
// placement, and a lock configured outside but linking in is refused by its
// resolved target - including a dangling leaf's destination and any in-dir hop
// of the leaf's chain (V4-1/V4-2). Containment covers EVERY traversed physical
// prefix of the resolution, not just the leaf chain: intermediate real
// directories, links and literally-appended absent components in both the
// parent walk and the leaf's destination walk are each attacker-flippable when
// they lie inside a plugin directory, so a spelling that reads them is refused
// even when its final target is outside (V4F-1 full containment). Only
// entirely-outside resolutions are accepted. Relative/.. spellings and a
// non-existent lock resolve through their parents. Before R4-C1 validatePlugins
// was length-only and accepted every co-located placement below.
func TestPluginLockPlacementGate(t *testing.T) {
	// placement builds a config with one plugin directory and a lock path,
	// then returns the Validate error so each arm asserts the gate's verdict.
	placement := func(t *testing.T, dirKey, dir, lock string) error {
		t.Helper()
		c := Default()
		switch dirKey {
		case "plugin_dir":
			c.PluginDir = dir
		case "plugin_inbox_dir":
			c.PluginInboxDir = dir
		}
		c.PluginLockFile = lock
		return c.Validate()
	}
	requireRefused := func(t *testing.T, err error, dirKey string) {
		t.Helper()
		if err == nil {
			t.Fatal("co-located lock accepted, want the placement gate refusal")
		}
		if !strings.Contains(err.Error(), "plugin_lock_file:") || !strings.Contains(err.Error(), dirKey) {
			t.Fatalf("refusal must name both plugin_lock_file and %s: %v", dirKey, err)
		}
	}

	t.Run("co-located in plugin_dir refused", func(t *testing.T) {
		dir := t.TempDir()
		err := placement(t, "plugin_dir", dir, filepath.Join(dir, "plugins.lock.json"))
		requireRefused(t, err, "plugin_dir")
	})
	t.Run("co-located in plugin_inbox_dir refused", func(t *testing.T) {
		dir := t.TempDir()
		err := placement(t, "plugin_inbox_dir", dir, filepath.Join(dir, "plugins.lock.json"))
		requireRefused(t, err, "plugin_inbox_dir")
	})
	t.Run("outside lock accepted", func(t *testing.T) {
		root := t.TempDir()
		dir := filepath.Join(root, "plugins")
		if err := os.Mkdir(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := placement(t, "plugin_dir", dir, filepath.Join(root, "config", "plugins.lock.json")); err != nil {
			t.Fatalf("outside lock rejected: %v", err)
		}
	})
	t.Run("dot dot through a regular file refused (R7-C7)", func(t *testing.T) {
		// A lock spelled through an existing regular file never places the
		// file anywhere the kernel could read, so it is refused at Validate
		// and named, instead of being collapsed to the file's parent.
		root := t.TempDir()
		dir := filepath.Join(root, "plugins")
		if err := os.Mkdir(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		file := filepath.Join(root, "not-a-dir")
		if err := os.WriteFile(file, []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
		// The raw spelling keeps the "file/.." sequence: filepath.Join would
		// collapse it before Validate could see it.
		lock := file + string(filepath.Separator) + ".." + string(filepath.Separator) + "plugins.lock.json"
		err := placement(t, "plugin_dir", dir, lock)
		if err == nil {
			t.Fatal("lock spelled through a regular file accepted, want the placement gate refusal")
		}
		if !strings.Contains(err.Error(), "plugin_lock_file:") || !errors.Is(err, syscall.ENOTDIR) {
			t.Fatalf("refusal must name plugin_lock_file and ENOTDIR: %v", err)
		}
	})
	t.Run("empty lock accepted", func(t *testing.T) {
		if err := placement(t, "plugin_dir", t.TempDir(), ""); err != nil {
			t.Fatalf("empty lock rejected: %v", err)
		}
	})
	t.Run("no plugin directory accepted", func(t *testing.T) {
		c := Default()
		c.PluginLockFile = filepath.Join(t.TempDir(), "plugins.lock.json")
		if err := c.Validate(); err != nil {
			t.Fatalf("lock with no plugin directory rejected: %v", err)
		}
	})
	t.Run("relative dot-dot resolved into plugin_dir refused", func(t *testing.T) {
		root := t.TempDir()
		dir := filepath.Join(root, "plugins")
		if err := os.Mkdir(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		err := placement(t, "plugin_dir", dir, filepath.Join(dir, "..", "plugins", "plugins.lock.json"))
		requireRefused(t, err, "plugin_dir")
	})
	t.Run("non-existent lock parent resolved into plugin_dir refused", func(t *testing.T) {
		dir := t.TempDir()
		err := placement(t, "plugin_dir", dir, filepath.Join(dir, "not-created-yet", "plugins.lock.json"))
		requireRefused(t, err, "plugin_dir")
	})
	t.Run("sibling prefix directory is not inside", func(t *testing.T) {
		root := t.TempDir()
		dir := filepath.Join(root, "plugins")
		if err := os.Mkdir(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := placement(t, "plugin_dir", dir, filepath.Join(root, "plugins-other", "plugins.lock.json")); err != nil {
			t.Fatalf("sibling-prefix lock rejected as inside: %v", err)
		}
	})

	// Symlink arms need link support; the gate resolves real paths, so a
	// platform without symlinks cannot exercise the resolution contract.
	t.Run("symlinked lock resolving into plugin_dir refused", func(t *testing.T) {
		root := t.TempDir()
		dir := filepath.Join(root, "plugins")
		if err := os.Mkdir(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		target := filepath.Join(dir, "real-lock.json")
		if err := os.WriteFile(target, []byte("{}"), 0o600); err != nil {
			t.Fatal(err)
		}
		lock := filepath.Join(root, "config", "plugins.lock.json")
		if err := os.Mkdir(filepath.Dir(lock), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(target, lock); err != nil {
			t.Skipf("symlinks unavailable: %v", err)
		}
		err := placement(t, "plugin_dir", dir, lock)
		requireRefused(t, err, "plugin_dir")
	})
	t.Run("co-located link flipped to outside victim refused", func(t *testing.T) {
		root := t.TempDir()
		dir := filepath.Join(root, "plugins")
		if err := os.Mkdir(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		victim := filepath.Join(root, "victim.json")
		if err := os.WriteFile(victim, []byte("victim"), 0o600); err != nil {
			t.Fatal(err)
		}
		lock := filepath.Join(dir, "plugins.lock.json")
		if err := os.Symlink(victim, lock); err != nil {
			t.Skipf("symlinks unavailable: %v", err)
		}
		// The resolved target is outside, but the literal entry is co-located:
		// the gate must refuse by placement, not follow the link out.
		err := placement(t, "plugin_dir", dir, lock)
		requireRefused(t, err, "plugin_dir")
	})
	t.Run("intermediate symlink component into plugin_dir refused", func(t *testing.T) {
		root := t.TempDir()
		dir := filepath.Join(root, "plugins")
		if err := os.Mkdir(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		// A lock whose parent is a symlink into plugin_dir: the lexical path
		// is outside, the real parent is inside.
		linkParent := filepath.Join(root, "link-parent")
		if err := os.Symlink(dir, linkParent); err != nil {
			t.Skipf("symlinks unavailable: %v", err)
		}
		err := placement(t, "plugin_dir", dir, filepath.Join(linkParent, "plugins.lock.json"))
		requireRefused(t, err, "plugin_dir")
	})
	t.Run("plugin_dir symlink resolves for containment", func(t *testing.T) {
		root := t.TempDir()
		realDir := filepath.Join(root, "real-plugins")
		if err := os.Mkdir(realDir, 0o700); err != nil {
			t.Fatal(err)
		}
		dirLink := filepath.Join(root, "plugins")
		if err := os.Symlink(realDir, dirLink); err != nil {
			t.Skipf("symlinks unavailable: %v", err)
		}
		// The lock is co-located in the real directory the link names.
		err := placement(t, "plugin_dir", dirLink, filepath.Join(realDir, "plugins.lock.json"))
		requireRefused(t, err, "plugin_dir")
	})

	// V4-1/V4-2/V4F-1: the gate must mirror the kernel's physical resolution of
	// the RAW spelling and contain every traversed prefix. A lexical Clean
	// before resolution collapses a ".." that the kernel resolves only after
	// following the symlink before it; an existence-only leaf follow loses a
	// dangling link's destination and its in-dir hops; and leaf-chain-only
	// containment misses intermediate in-dir entries (links, real dirs, absent
	// names) an attacker can plant or flip. The V4-1/V4-2 arms reddened at
	// be115241; the flipped reverse arm and the V4F-1 traversal arms reddened at
	// e1e47d51 (gate accepts the plantable placement).
	t.Run("raw symlink dot-dot physically inside refused", func(t *testing.T) {
		root := t.TempDir()
		dir := filepath.Join(root, "plugins")
		sub := filepath.Join(dir, "sub")
		if err := os.MkdirAll(sub, 0o700); err != nil {
			t.Fatal(err)
		}
		link := filepath.Join(root, "link")
		if err := os.Symlink(sub, link); err != nil {
			t.Skipf("symlinks unavailable: %v", err)
		}
		// The RAW spelling is what YAML delivers: the kernel follows
		// link -> dir/sub then resolves ".." to dir, so the physical entry is
		// dir/lock.json (inside). Cleaning first would see root/lock.json
		// (outside) and miss it (V4-1).
		lock := root + "/link/../lock.json"
		err := placement(t, "plugin_dir", dir, lock)
		requireRefused(t, err, "plugin_dir")
	})
	t.Run("raw symlink dot-dot traversing plugin dir refused", func(t *testing.T) {
		root := t.TempDir()
		dir := filepath.Join(root, "plugins")
		outside := filepath.Join(root, "outside")
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(outside, 0o700); err != nil {
			t.Fatal(err)
		}
		link := filepath.Join(dir, "link")
		if err := os.Symlink(outside, link); err != nil {
			t.Skipf("symlinks unavailable: %v", err)
		}
		// Physical resolution lands at root/lock.json (outside), but the walk
		// reads dir and dir/link, both attacker-writable: flipping the in-dir
		// link redirects the ".." over any outside victim. Any traversal
		// through a plugin directory is refused, not just an inside final
		// target (V4F-1 arm a; supersedes the earlier accept-reverse case,
		// which was pre-research and encoded leaf-chain-only containment).
		lock := dir + "/link/../lock.json"
		for _, dirKey := range []string{"plugin_dir", "plugin_inbox_dir"} {
			t.Run(dirKey, func(t *testing.T) {
				requireRefused(t, placement(t, dirKey, dir, lock), dirKey)
			})
		}
	})
	t.Run("dangling outside lock symlink into plugin_dir refused", func(t *testing.T) {
		root := t.TempDir()
		dir := filepath.Join(root, "plugins")
		cfgDir := filepath.Join(root, "config")
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(cfgDir, 0o700); err != nil {
			t.Fatal(err)
		}
		lock := filepath.Join(cfgDir, "plugins.lock.json")
		// Dangling: the destination inside plugin_dir does not exist yet. Lstat
		// still sees the leaf link, so its destination must be resolved (V4-2a).
		if err := os.Symlink(filepath.Join(dir, "plugins.lock.json"), lock); err != nil {
			t.Skipf("symlinks unavailable: %v", err)
		}
		err := placement(t, "plugin_dir", dir, lock)
		requireRefused(t, err, "plugin_dir")
	})
	t.Run("planted in-dir hop to outside victim refused", func(t *testing.T) {
		root := t.TempDir()
		dir := filepath.Join(root, "plugins")
		cfgDir := filepath.Join(root, "config")
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(cfgDir, 0o700); err != nil {
			t.Fatal(err)
		}
		victim := filepath.Join(root, "victim.json")
		if err := os.WriteFile(victim, []byte("victim"), 0o600); err != nil {
			t.Fatal(err)
		}
		hop := filepath.Join(dir, "plugins.lock.json")
		if err := os.Symlink(victim, hop); err != nil {
			t.Skipf("symlinks unavailable: %v", err)
		}
		lock := filepath.Join(cfgDir, "plugins.lock.json")
		if err := os.Symlink(hop, lock); err != nil {
			t.Fatal(err)
		}
		// The final target is outside, but the chain hops the attacker-writable
		// plugin_dir entry, which can be flipped to any victim (V4-2b).
		err := placement(t, "plugin_dir", dir, lock)
		requireRefused(t, err, "plugin_dir")
	})

	// V4F-1 arms b/c/d: intermediate in-dir entries and real-dir traversals
	// inside the leaf's destination are resolved physically but were never
	// contained at e1e47d51 (hop recording was leaf-chain-only). Each spelling
	// below resolves to an OUTSIDE final target while reading an attacker-
	// writable in-dir component the attacker can flip before Save; the gate
	// must refuse the traversal at load.
	t.Run("real in-dir entry pass-through refused", func(t *testing.T) {
		root := t.TempDir()
		dir := filepath.Join(root, "plugins")
		sub := filepath.Join(dir, "sub")
		cfgDir := filepath.Join(root, "config")
		if err := os.MkdirAll(sub, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(cfgDir, 0o700); err != nil {
			t.Fatal(err)
		}
		// sub is a REAL in-dir directory: resolution exits to
		// root/config/lock.json (outside), but the walk reads dir/sub, which an
		// attacker can replace with a link to any victim (V4F-1 arm b).
		lock := dir + "/sub/../../config/lock.json"
		err := placement(t, "plugin_dir", dir, lock)
		requireRefused(t, err, "plugin_dir")
	})
	t.Run("missing in-dir nonfinal component refused", func(t *testing.T) {
		root := t.TempDir()
		dir := filepath.Join(root, "plugins")
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		// newdir is ABSENT at load: the walker appends it literally and the
		// resolution exits to root/lock.json (outside). The attacker can create
		// newdir as a link inside plugin_dir before Save (V4F-1 arm c). The
		// in-dir prefix itself is contained; no separate missing-nonfinal rule
		// is needed, and a legitimate outside lock whose parent does not exist
		// yet must stay accepted.
		lock := dir + "/newdir/../../lock.json"
		err := placement(t, "plugin_dir", dir, lock)
		requireRefused(t, err, "plugin_dir")
	})
	t.Run("leaf destination real-dir traversal refused", func(t *testing.T) {
		root := t.TempDir()
		dir := filepath.Join(root, "plugins")
		sub := filepath.Join(dir, "sub")
		cfgDir := filepath.Join(root, "config")
		if err := os.MkdirAll(sub, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(cfgDir, 0o700); err != nil {
			t.Fatal(err)
		}
		lock := filepath.Join(cfgDir, "lock.json")
		// The outside leaf link's destination routes through the REAL in-dir
		// dir/sub and exits via ".." to root/safe.json (outside). Literal,
		// resolved target and leaf hops are all outside; the destination walk
		// still reads attacker-writable dir/sub (V4F-1 arm d). Save never
		// re-validates, so the load-time gate must refuse.
		if err := os.Symlink(dir+"/sub/../../safe.json", lock); err != nil {
			t.Skipf("symlinks unavailable: %v", err)
		}
		err := placement(t, "plugin_dir", dir, lock)
		requireRefused(t, err, "plugin_dir")
	})
	// Full-containment property: every traversal shape that reads an in-dir
	// component is refused under BOTH dir keys regardless of the final target.
	// Mechanical generalization of the four V4F-1 probes; a new traversal shape
	// joins this table rather than a one-off arm.
	t.Run("full containment refuses every in-dir traversal", func(t *testing.T) {
		for _, shape := range []struct {
			name  string
			build func(t *testing.T, root, dir string) string
		}{
			{"in-dir link and dot-dot", func(t *testing.T, root, dir string) string {
				outside := filepath.Join(root, "outside")
				if err := os.MkdirAll(outside, 0o700); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink(outside, filepath.Join(dir, "link")); err != nil {
					t.Skipf("symlinks unavailable: %v", err)
				}
				return dir + "/link/../lock.json"
			}},
			{"in-dir real dir and dot-dot", func(t *testing.T, root, dir string) string {
				if err := os.MkdirAll(filepath.Join(dir, "sub"), 0o700); err != nil {
					t.Fatal(err)
				}
				return dir + "/sub/../../config/lock.json"
			}},
			{"missing in-dir nonfinal", func(t *testing.T, root, dir string) string {
				return dir + "/newdir/../../lock.json"
			}},
			{"leaf destination in-dir real dir", func(t *testing.T, root, dir string) string {
				if err := os.MkdirAll(filepath.Join(dir, "sub"), 0o700); err != nil {
					t.Fatal(err)
				}
				cfgDir := filepath.Join(root, "config")
				if err := os.MkdirAll(cfgDir, 0o700); err != nil {
					t.Fatal(err)
				}
				lock := filepath.Join(cfgDir, "lock.json")
				if err := os.Symlink(dir+"/sub/../../safe.json", lock); err != nil {
					t.Skipf("symlinks unavailable: %v", err)
				}
				return lock
			}},
		} {
			for _, dirKey := range []string{"plugin_dir", "plugin_inbox_dir"} {
				t.Run(shape.name+"/"+dirKey, func(t *testing.T) {
					root := t.TempDir()
					dir := filepath.Join(root, "plugins")
					if err := os.MkdirAll(dir, 0o700); err != nil {
						t.Fatal(err)
					}
					lock := shape.build(t, root, dir)
					requireRefused(t, placement(t, dirKey, dir, lock), dirKey)
				})
			}
		}
	})
	t.Run("symlink loop fails closed", func(t *testing.T) {
		root := t.TempDir()
		dir := filepath.Join(root, "plugins")
		cfgDir := filepath.Join(root, "config")
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(cfgDir, 0o700); err != nil {
			t.Fatal(err)
		}
		lock := filepath.Join(cfgDir, "plugins.lock.json")
		if err := os.Symlink(lock, lock); err != nil {
			t.Skipf("symlinks unavailable: %v", err)
		}
		// A self-referential link must fail closed on the bounded hop count,
		// never hang load validation.
		if err := placement(t, "plugin_dir", dir, lock); err == nil {
			t.Fatal("symlink loop accepted, want a fail-closed resolution refusal")
		}
	})

	// Preservation arms (probe-verified at be115241, green before and after):
	// legitimate outside deployment symlinks stay accepted and the degenerate
	// co-location spellings stay refused, so the strengthened resolution breaks
	// no accepted case.
	t.Run("outside symlinked lock accepted", func(t *testing.T) {
		root := t.TempDir()
		dir := filepath.Join(root, "plugins")
		cfgDir := filepath.Join(root, "config")
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(cfgDir, 0o700); err != nil {
			t.Fatal(err)
		}
		target := filepath.Join(cfgDir, "real-lock.json")
		if err := os.WriteFile(target, []byte("{}"), 0o600); err != nil {
			t.Fatal(err)
		}
		lock := filepath.Join(cfgDir, "plugins.lock.json")
		if err := os.Symlink(target, lock); err != nil {
			t.Skipf("symlinks unavailable: %v", err)
		}
		if err := placement(t, "plugin_dir", dir, lock); err != nil {
			t.Fatalf("legitimate outside symlinked lock rejected: %v", err)
		}
		// A dangling outside target stays accepted too (the first commit creates it).
		dangling := filepath.Join(cfgDir, "future.lock.json")
		if err := os.Symlink(filepath.Join(cfgDir, "not-yet.json"), dangling); err != nil {
			t.Fatal(err)
		}
		if err := placement(t, "plugin_dir", dir, dangling); err != nil {
			t.Fatalf("outside dangling symlinked lock rejected: %v", err)
		}
	})
	t.Run("lock equal to plugin_dir refused", func(t *testing.T) {
		dir := t.TempDir()
		err := placement(t, "plugin_dir", dir, dir)
		requireRefused(t, err, "plugin_dir")
	})
	t.Run("trailing separators refused like clean spelling", func(t *testing.T) {
		dir := t.TempDir()
		sep := string(filepath.Separator)
		err := placement(t, "plugin_dir", dir+sep, filepath.Join(dir, "plugins.lock.json")+sep)
		requireRefused(t, err, "plugin_dir")
	})
	t.Run("lock ending in a separator on an existing file outside plugin_dir refused", func(t *testing.T) {
		// R6-C5: before the kernel-faithful resolver rule this spelling passed
		// the gate, booted once with empty lock state, and the next boot died
		// because the reader cannot open a trailing separator on a file.
		root := t.TempDir()
		dir := filepath.Join(root, "plugins")
		if err := os.Mkdir(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		lock := filepath.Join(root, "config", "plugins.lock.json")
		if err := os.MkdirAll(filepath.Dir(lock), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(lock, []byte("{}"), 0o600); err != nil {
			t.Fatal(err)
		}
		err := placement(t, "plugin_dir", dir, lock+string(filepath.Separator))
		if err == nil {
			t.Fatal("lock ending in a separator on an existing file accepted, want a refusal")
		}
		if !strings.Contains(err.Error(), "plugin_lock_file:") {
			t.Fatalf("refusal must name plugin_lock_file: %v", err)
		}
	})
	t.Run("deep non-existent parent inside plugin_dir refused", func(t *testing.T) {
		dir := t.TempDir()
		err := placement(t, "plugin_dir", dir, filepath.Join(dir, "a", "b", "c", "plugins.lock.json"))
		requireRefused(t, err, "plugin_dir")
	})
}
