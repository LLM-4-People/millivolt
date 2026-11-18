package config

import (
	"bytes"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"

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

// rulePackKeys is the whole set of config keys a pack may contribute. Adding a
// key here is a compatibility decision: it gives third-party data a new place
// to write, so new keys must still pass Validate with the same caps as the
// operator's own config. The plugins_enabled schema help generates its key
// enumeration from this slice, so the documented allowlist cannot drift.
var rulePackKeys = []string{
	"model_rules",
	"provider_aliases",
	"providers",
	"request_overrides",
	"sub_conversations",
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
// in sorted filename order, so rule order is deterministic.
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
	entries, err := os.ReadDir(base.PluginDir)
	if err != nil {
		return nil, nil, fmt.Errorf("plugin_dir %q: %w", base.PluginDir, err)
	}
	origins := make([]RulePackOrigin, 0)
	total := 0
	files := 0
	for _, entry := range entries {
		name := entry.Name()
		ext := strings.ToLower(filepath.Ext(name))
		if ext != ".yaml" && ext != ".yml" {
			continue
		}
		files++
		if files > RulePackMaxFiles {
			return nil, nil, fmt.Errorf("plugin_dir: more than %d rule packs", RulePackMaxFiles)
		}
		info, err := entry.Info()
		if err != nil {
			return nil, nil, fmt.Errorf("rule pack %q: %w", name, err)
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
			return nil, nil, fmt.Errorf("rule pack %q: %w", name, err)
		}
		// Trust precedes parsing: unapproved bytes never reach the YAML
		// decoder or the merge, and a refusal fails the whole apply closed.
		if verify != nil {
			if err := verify(name, body); err != nil {
				return nil, nil, fmt.Errorf("rule pack %q: %w", name, err)
			}
		}
		pack, skipped, err := loadYAMLBytesFailClosed(path, body, false)
		if err != nil {
			return nil, nil, fmt.Errorf("rule pack %q: %w", name, err)
		}
		if len(skipped) != 0 {
			return nil, nil, fmt.Errorf("rule pack %q: dropped keys %q", name, strings.Join(skipped, ", "))
		}
		keys, err := rulePackPresentKeys(path, body)
		if err != nil {
			return nil, nil, fmt.Errorf("rule pack %q: %w", name, err)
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
		if err := mergeRulePack(out, pack, keys, name); err != nil {
			return nil, nil, err
		}
		origins = append(origins, RulePackOrigin{File: name, Keys: keys})
	}
	if err := out.Validate(); err != nil {
		return nil, nil, fmt.Errorf("rule packs: merged config invalid: %w", err)
	}
	out.RulePackOrigins = origins
	return out, origins, nil
}

// readRulePack bounds the read independently of the stat check: a file that
// grows between the two cannot make us allocate past the cap. The post-open
// regular-file check repeats the directory-entry gate for the stat-to-open
// race, so a pack swapped for a FIFO cannot hang the merge.
func readRulePack(path string) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("not a regular file")
	}
	body, err := io.ReadAll(io.LimitReader(f, RulePackMaxBytes+1))
	if err != nil {
		return nil, err
	}
	if len(body) > RulePackMaxBytes {
		return nil, fmt.Errorf("file exceeds the %d byte cap", RulePackMaxBytes)
	}
	return body, nil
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
		switch key {
		case "model_rules":
			count += len(pack.ModelRules)
		case "provider_aliases":
			count += len(pack.ProviderAliases)
		case "providers":
			count += len(pack.Providers)
		case "request_overrides":
			count += len(pack.RequestOverrides)
		case "sub_conversations":
			count += len(pack.SubConversations)
		}
	}
	return count
}

func mergeRulePack(dst, pack *Config, keys []string, file string) error {
	for _, key := range keys {
		switch key {
		case "model_rules":
			dst.ModelRules = append(dst.ModelRules, pack.ModelRules...)
		case "request_overrides":
			dst.RequestOverrides = append(dst.RequestOverrides, pack.RequestOverrides...)
		case "sub_conversations":
			dst.SubConversations = append(dst.SubConversations, pack.SubConversations...)
		case "provider_aliases":
			merged, err := mergeRulePackMap(dst.ProviderAliases, pack.ProviderAliases, "provider_aliases", file)
			if err != nil {
				return err
			}
			dst.ProviderAliases = merged
		case "providers":
			merged, err := mergeRulePackMap(dst.Providers, pack.Providers, "providers", file)
			if err != nil {
				return err
			}
			dst.Providers = merged
		}
	}
	return nil
}

// mergeRulePackMap refuses a duplicate label rather than silently replacing an
// operator's entry. The merged map is built from the destination so a failed
// merge never mutates dst.
func mergeRulePackMap[V any](dst, src map[string]V, key, file string) (map[string]V, error) {
	merged := make(map[string]V, len(dst)+len(src))
	maps.Copy(merged, dst)
	for _, label := range slices.Sorted(maps.Keys(src)) {
		if _, exists := merged[label]; exists {
			return nil, fmt.Errorf("rule pack %q: %s.%s duplicates an existing key", file, key, label)
		}
		merged[label] = src[label]
	}
	return merged, nil
}
