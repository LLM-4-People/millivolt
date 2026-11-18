package config

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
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

// TestPluginPathLengthChecksAreIndependent is the R1-22 regression: the
// ported PR checked plugin_inbox_dir only inside an over-long plugin_lock_file
// branch and named the wrong field, so an over-long lock path alone loaded
// cleanly and failed later at boot, misattributed. Every path field must be
// rejected on its own, at the one RulePackMaxPathLen cap, naming its own key.
func TestPluginPathLengthChecksAreIndependent(t *testing.T) {
	for _, f := range pluginPathFields {
		t.Run(f.key, func(t *testing.T) {
			c := Default()
			f.set(c, strings.Repeat("a", RulePackMaxPathLen))
			if err := c.Validate(); err != nil {
				t.Fatalf("%s at the cap was rejected: %v", f.key, err)
			}
			c = Default()
			f.set(c, strings.Repeat("a", RulePackMaxPathLen+1))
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
}

// TestPluginDefaultsDenyByDefault pins the shipped posture from the one
// defaults owner: the platform is off, every path is empty, the fetch
// allowlist is an empty list (never nil, so it exports as a JSON array), and
// no rule-pack metadata is present.
func TestPluginDefaultsDenyByDefault(t *testing.T) {
	c := Default()
	if c.PluginsEnabled {
		t.Error("Default().PluginsEnabled = true, want false")
	}
	if c.PluginDownloadsEnabled {
		t.Error("Default().PluginDownloadsEnabled = true, want false")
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

// TestPluginSchemaMetadata pins the plugins category and the eight boot-bound
// fields: the numeric caps are schema metadata owned by the same constants
// Validate reads, and the help describes the fetch boundary honestly (no
// credential guarantee, no runtime facts owned by another package).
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
