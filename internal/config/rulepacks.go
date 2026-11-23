package config

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/LLM-4-People/millivolt/internal/boundedread"
	"github.com/LLM-4-People/millivolt/internal/errtext"
	"gopkg.in/yaml.v3"
)

// Rule-pack bounds. Each file is read with an explicit byte limit before it is
// parsed, the directory listing is capped, and the total number of contributed
// rules is capped independently of the per-field caps Validate already owns.
const (
	RulePackMaxFiles      = 64
	RulePackMaxBytes      = 256 << 10
	RulePackMaxEntries    = 64
	RulePackMaxAllEntries = 256
)

// RulePackMaxPathLen is the one byte cap for a rule-pack or plugin path
// setting. Validate enforces it on every plugin path field independently,
// and the rule-pack apply path reads the same owner, so the load gate and
// the apply gate cannot drift apart.
const RulePackMaxPathLen = 4096

// RulePackOrigin records which pack contributed which keys. ApplyRulePacks
// populates it on the merged snapshot; it is runtime metadata, not persisted
// policy: Config carries it yaml:"-" json:"-", so it never reaches the schema
// registry, the written config or the config revision. The Settings write
// path reads it from the live snapshot to keep pack-contributed keys out of
// the persisted file (a write-back would duplicate on the next pack merge).
type RulePackOrigin struct {
	File string   `json:"file"`
	Keys []string `json:"keys"`
}

// rulePackKeyRule is one allowlisted rule-pack key with its entry count and
// merge behavior. rulePackKeyTable is the single owner of the keys a pack may
// contribute: the allowlist (rulePackKeys) and the plugins_enabled schema
// enumeration derive from it, and the count and merge dispatch read it, so a
// new key joins in exactly one place and the three cannot drift. Adding a key
// is a compatibility decision: it gives third-party data a new place to write,
// so new keys must still pass Validate with the same caps as the operator's
// own config.
type rulePackKeyRule struct {
	key   string
	count func(*Config) int
	merge func(dst, pack *Config) error
}

var rulePackKeyTable = []rulePackKeyRule{
	{key: "model_rules",
		count: func(c *Config) int { return len(c.ModelRules) },
		merge: func(dst, pack *Config) error {
			dst.ModelRules = append(dst.ModelRules, pack.ModelRules...)
			return nil
		}},
	{key: "provider_aliases",
		count: func(c *Config) int { return len(c.ProviderAliases) },
		merge: func(dst, pack *Config) error {
			merged, err := mergeRulePackMap(dst.ProviderAliases, pack.ProviderAliases, "provider_aliases")
			if err != nil {
				return err
			}
			dst.ProviderAliases = merged
			return nil
		}},
	{key: "providers",
		count: func(c *Config) int { return len(c.Providers) },
		merge: func(dst, pack *Config) error {
			merged, err := mergeRulePackMap(dst.Providers, pack.Providers, "providers")
			if err != nil {
				return err
			}
			dst.Providers = merged
			return nil
		}},
	{key: "request_overrides",
		count: func(c *Config) int { return len(c.RequestOverrides) },
		merge: func(dst, pack *Config) error {
			dst.RequestOverrides = append(dst.RequestOverrides, pack.RequestOverrides...)
			return nil
		}},
	{key: "sub_conversations",
		count: func(c *Config) int { return len(c.SubConversations) },
		merge: func(dst, pack *Config) error {
			dst.SubConversations = append(dst.SubConversations, pack.SubConversations...)
			return nil
		}},
}

// rulePackKeys is the allowlist derived from the one key table, in table order.
// The plugins_enabled schema help generates its enumeration from this slice, so
// the documented allowlist cannot drift from the keys the merge actually handles.
var rulePackKeys = func() []string {
	keys := make([]string, len(rulePackKeyTable))
	for i, r := range rulePackKeyTable {
		keys[i] = r.key
	}
	return keys
}()

// rulePackKeyRuleFor returns the one table rule for key. The allowlist gate in
// ApplyRulePacks runs first, so a key reaching the count or merge dispatch is
// always present; an unknown key returns false and is skipped, exactly as the
// former per-key switches did.
func rulePackKeyRuleFor(key string) (rulePackKeyRule, bool) {
	for _, r := range rulePackKeyTable {
		if r.key == key {
			return r, true
		}
	}
	return rulePackKeyRule{}, false
}

// PackVerifier approves one rule pack's exact bytes before any of its keys
// merge. config owns the boundary type so the merge never imports the
// plugins package; internal/plugins supplies the trust-backed adapter
// (Trust.RulePackVerifier). The name is the pack's directory entry name and
// data is the bounded file body the merge will parse.
type PackVerifier func(name string, data []byte) error

// ApplyRulePacks reads direct .yaml/.yml files from base.PluginDir when
// PluginsEnabled is set, merges their allowlisted keys into a clone of base,
// and validates the merged result. A bad pack fails closed: no partial merge
// is returned and the caller's config is never mutated. Directories are read
// in sorted filename order, so rule order is deterministic. The listing goes
// through the shared bounded-read owner, which caps MATCHING pack entries (not
// total directory entries) and stops at the first match beyond the cap (M17).
//
// Trust parity with modules: when PluginTrustFile is configured, every pack
// must pass the verifier (a nil verifier fails closed, never silently
// skipped); the plugins adapter then enforces the same policy as module
// manifests, including the empty-trust development mode. With no trust file
// configured, unsigned packs are the documented development mode and a nil
// verifier is accepted.
func ApplyRulePacks(base *Config, verify PackVerifier) (*Config, []RulePackOrigin, error) {
	if base == nil {
		return nil, nil, fmt.Errorf("rule packs: nil config")
	}
	out := base.Clone()
	if !base.PluginsEnabled || strings.TrimSpace(base.PluginDir) == "" {
		return out, nil, nil
	}
	if len(base.PluginDir) > RulePackMaxPathLen {
		return nil, nil, fmt.Errorf("plugin_dir: path must be at most %d bytes", RulePackMaxPathLen)
	}
	// A configured trust file is a promise that every pack is verified. A
	// nil verifier here would silently skip that promise, so the merge fails
	// closed instead (R1-11). The plugins adapter owns the signature policy,
	// including the empty-trust development mode.
	if base.PluginTrustFile != "" && verify == nil {
		return nil, nil, fmt.Errorf("rule packs: plugin_trust_file is configured but no pack verifier was provided")
	}
	tooMany := fmt.Errorf("plugin_dir: more than %d rule packs", RulePackMaxFiles)
	entries, err := boundedread.ListDir(base.PluginDir, RulePackMaxFiles,
		func(entry os.DirEntry) bool {
			ext := strings.ToLower(filepath.Ext(entry.Name()))
			return ext == ".yaml" || ext == ".yml"
		},
		func() error { return tooMany })
	if err != nil {
		if errors.Is(err, tooMany) {
			return nil, nil, err
		}
		return nil, nil, fmt.Errorf("plugin_dir %q: %w", base.PluginDir, err)
	}
	origins := make([]RulePackOrigin, 0)
	total := 0
	for _, entry := range entries {
		name := entry.Name()
		info, err := entry.Info()
		if err != nil {
			return nil, nil, rulePackEntryError(name, err)
		}
		if !info.Mode().IsRegular() {
			return nil, nil, fmt.Errorf("rule pack %q: not a regular file", name)
		}
		if info.Size() > RulePackMaxBytes {
			return nil, nil, fmt.Errorf("rule pack %q: %d bytes exceeds the %d byte cap", name, info.Size(), RulePackMaxBytes)
		}
		path := filepath.Join(base.PluginDir, name)
		body, err := readRulePack(path)
		if err != nil {
			return nil, nil, rulePackEntryError(name, err)
		}
		// Trust precedes parsing: unapproved bytes never reach the YAML
		// decoder or the merge, and a refusal fails the whole apply closed.
		if verify != nil {
			if err := verify(name, body); err != nil {
				return nil, nil, rulePackEntryError(name, err)
			}
		}
		pack, skipped, err := loadYAMLBytesFailClosed(path, body, false)
		if err != nil {
			return nil, nil, rulePackEntryError(name, err)
		}
		if len(skipped) != 0 {
			return nil, nil, fmt.Errorf("rule pack %q: dropped keys %q", name, strings.Join(skipped, ", "))
		}
		keys, err := rulePackPresentKeys(path, body)
		if err != nil {
			return nil, nil, rulePackEntryError(name, err)
		}
		for _, key := range keys {
			if !slices.Contains(rulePackKeys, key) {
				return nil, nil, fmt.Errorf("rule pack %q: key %q is not allowed in a rule pack (allowed: %s)",
					name, key, strings.Join(rulePackKeys, ", "))
			}
		}
		count := rulePackEntryCount(pack, keys)
		if count > RulePackMaxEntries {
			return nil, nil, fmt.Errorf("rule pack %q: %d entries exceeds the per-pack cap of %d", name, count, RulePackMaxEntries)
		}
		total += count
		if total > RulePackMaxAllEntries {
			return nil, nil, fmt.Errorf("rule pack %q: total entries exceed the cap of %d", name, RulePackMaxAllEntries)
		}
		if err := mergeRulePack(out, pack, keys); err != nil {
			return nil, nil, rulePackEntryError(name, err)
		}
		origins = append(origins, RulePackOrigin{File: name, Keys: keys})
	}
	if err := out.Validate(); err != nil {
		return nil, nil, fmt.Errorf("rule packs: merged config invalid: %s", errtext.Escape(err))
	}
	out.RulePackOrigins = origins
	return out, origins, nil
}

// rulePackEntryError names one pack-entry refusal with the pack name and the
// escaped external text. Entry errors embed guest-controlled filenames and
// YAML values verbatim (read PathError chains, yaml.v3 type errors), and the
// verifier is caller-supplied, so the escape belongs at this boundary, not
// only in the plugins adapter. Consumers format the text and never match
// sentinels on it, so flattening to escaped text keeps the diagnostic while
// no raw C0/DEL reaches a host log, stderr or audit sink (R2-C1, R3-C2). The
// merged-config validation wrap escapes the same way: pack-contributed labels
// and values reach Validate's error text.
func rulePackEntryError(name string, err error) error {
	return fmt.Errorf("rule pack %q: %s", name, errtext.Escape(err))
}

// readRulePack reads one pack through the shared bounded-read contract
// (internal/boundedread), the same pre-open gate ReadDocument and
// ReadBoundedFile use: a pack swapped for a FIFO before the open is refused,
// never opened, so the merge fails closed instead of hanging. The residual
// stat-to-open race stays documented at the shared owner; the capped read
// keeps the limit even if the file grows between the stat and the read.
func readRulePack(path string) ([]byte, error) {
	return boundedread.Read(path, RulePackMaxBytes,
		func() error { return fmt.Errorf("not a regular file") },
		func(int64) error { return fmt.Errorf("file exceeds the %d byte cap", RulePackMaxBytes) })
}

func rulePackPresentKeys(path string, body []byte) ([]string, error) {
	dec := yaml.NewDecoder(bytes.NewReader(body))
	var doc yaml.Node
	if err := dec.Decode(&doc); err != nil && err != io.EOF {
		return nil, parseConfig(path, err)
	}
	mapping, err := yamlDocumentMapping(&doc)
	if err != nil {
		return nil, parseConfig(path, err)
	}
	present, _, err := yamlMappingValues(mapping)
	if err != nil {
		return nil, parseConfig(path, err)
	}
	return slices.Sorted(maps.Keys(present)), nil
}

func rulePackEntryCount(pack *Config, keys []string) int {
	count := 0
	for _, key := range keys {
		if r, ok := rulePackKeyRuleFor(key); ok {
			count += r.count(pack)
		}
	}
	return count
}

func mergeRulePack(dst, pack *Config, keys []string) error {
	for _, key := range keys {
		if r, ok := rulePackKeyRuleFor(key); ok {
			if err := r.merge(dst, pack); err != nil {
				return err
			}
		}
	}
	return nil
}

// mergeRulePackMap refuses a duplicate label rather than silently replacing an
// operator's entry. The merged map is built from the destination so a failed
// merge never mutates dst. The refusal names the key and the pack-supplied
// label only; ApplyRulePacks crosses it through rulePackEntryError, the one
// boundary that names the pack and escapes the external label text.
func mergeRulePackMap[V any](dst, src map[string]V, key string) (map[string]V, error) {
	merged := make(map[string]V, len(dst)+len(src))
	maps.Copy(merged, dst)
	for _, label := range slices.Sorted(maps.Keys(src)) {
		if _, exists := merged[label]; exists {
			return nil, fmt.Errorf("%s.%s duplicates an existing key", key, label)
		}
		merged[label] = src[label]
	}
	return merged, nil
}
