package config

import (
	"encoding/json"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"testing"

	"github.com/LLM-4-People/millivolt/internal/errtext"
)

func writePack(t *testing.T, dir, name, body string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
}

func enabledBase(dir string) *Config {
	c := Default()
	c.PluginsEnabled = true
	c.PluginDir = dir
	return c
}

// trustPathOutside returns a trust file path in its own directory, outside the
// plugin directory: the placement gate refuses a trust file co-located with
// attacker-writable plugin entries (H1). These pack fixtures only need the path
// configured (the stub verifier or the nil-verifier refusal owns the verdict),
// so the file itself need not exist.
func trustPathOutside(t *testing.T) string {
	t.Helper()
	return filepath.Join(t.TempDir(), "trust.json")
}

func TestRulePacksMergeAllowedKeysInFileOrder(t *testing.T) {
	dir := t.TempDir()
	writePack(t, dir, "b-rules.yaml", "model_rules:\n  - mode: lower\nrequest_overrides:\n  - client: pack-client\n    headers:\n      X-Pack: yes\n")
	writePack(t, dir, "a-aliases.yml", "provider_aliases:\n  old.example: new.example\n")
	// Non-YAML neighbours are ignored, not treated as invalid packs.
	writePack(t, dir, "README.txt", "not a pack")

	base := enabledBase(dir)
	merged, origins, err := ApplyRulePacks(base, nil)
	if err != nil {
		t.Fatalf("ApplyRulePacks: %v", err)
	}
	if len(merged.ModelRules) != len(base.ModelRules)+1 {
		t.Fatalf("model_rules: got %d, want %d", len(merged.ModelRules), len(base.ModelRules)+1)
	}
	if len(merged.RequestOverrides) != 1 || merged.RequestOverrides[0].Client != "pack-client" {
		t.Fatalf("request_overrides: got %+v", merged.RequestOverrides)
	}
	if merged.ProviderAliases["old.example"] != "new.example" {
		t.Fatalf("provider_aliases: got %+v", merged.ProviderAliases)
	}
	if len(origins) != 2 || origins[0].File != "a-aliases.yml" || origins[1].File != "b-rules.yaml" {
		t.Fatalf("origins out of order: %+v", origins)
	}
	if len(origins[0].Keys) != 1 || origins[0].Keys[0] != "provider_aliases" {
		t.Fatalf("origin keys: %+v", origins[0])
	}
	if !reflect.DeepEqual(merged.RulePackOrigins, origins) {
		t.Fatalf("merged snapshot origins = %+v, want %+v", merged.RulePackOrigins, origins)
	}
	if base.PluginsEnabled != true || base.PluginDir != dir || len(base.ModelRules) != len(merged.ModelRules)-1 {
		t.Fatal("ApplyRulePacks mutated its input")
	}
	if len(base.RulePackOrigins) != 0 {
		t.Fatalf("ApplyRulePacks stamped origins on its input: %+v", base.RulePackOrigins)
	}
}

// TestRulePackLoadDocumentShapes pins the canonical loader's exact presence
// keys, repair report and refusals for every document shape ApplyRulePacks uses.
func TestRulePackLoadDocumentShapes(t *testing.T) {
	tests := []struct {
		name        string
		body        string
		repair      bool
		wantKeys    []string
		wantSkipped []string
		wantErr     string
	}{
		{"empty", "", false, nil, nil, ""},
		{"mapping", "sub_conversations: []\nmodel_rules: []\n", false, []string{"model_rules", "sub_conversations"}, nil, ""},
		{"unknown key", "mystery_key: 1\nmodel_rules: []\n", false, []string{"model_rules", "mystery_key"}, []string{"mystery_key"}, ""},
		{"duplicate key", "model_rules: []\nmodel_rules: []\n", false, nil, nil, `parse config pack.yaml: duplicate key "model_rules" at line 2 (first defined at line 1)`},
		{"extra document refused", "model_rules: []\n---\nmodel_rules: []\n", false, nil, nil, "parse config pack.yaml: multiple YAML documents"},
		{"extra document repaired", "model_rules: []\n---\nmodel_rules: []\n", true, []string{"model_rules"}, []string{skippedExtraDocument}, ""},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			result, err := loadYAMLBytesFailClosedResult("pack.yaml", []byte(test.body), test.repair)
			if test.wantErr != "" {
				if err == nil || err.Error() != test.wantErr {
					t.Fatalf("load error = %v, want %q", err, test.wantErr)
				}
				if result != nil {
					t.Fatalf("refused load returned a result: %+v", result)
				}
				return
			}
			if err != nil {
				t.Fatalf("load: %v", err)
			}
			if result == nil || result.cfg == nil {
				t.Fatal("successful load returned no config")
			}
			if !reflect.DeepEqual(result.keys, test.wantKeys) {
				t.Fatalf("keys = %v, want %v", result.keys, test.wantKeys)
			}
			if !reflect.DeepEqual(result.skipped, test.wantSkipped) {
				t.Fatalf("skipped = %v, want %v", result.skipped, test.wantSkipped)
			}
		})
	}
}

// TestRulePackPresenceDecodeIsSingular is the ARCH-3 regression: ApplyRulePacks
// must consume the canonical loader's presence result, never reparse the body.
func TestRulePackPresenceDecodeIsSingular(t *testing.T) {
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, "rulepacks.go", nil, 0)
	if err != nil {
		t.Fatalf("parse rulepacks.go: %v", err)
	}
	resultLoads := 0
	ast.Inspect(file, func(n ast.Node) bool {
		fn, ok := n.(*ast.FuncDecl)
		if !ok {
			return true
		}
		if fn.Name.Name == "rulePackPresentKeys" {
			t.Error("rulePackPresentKeys still exists; presence keys must come from the canonical loader")
		}
		if fn.Name.Name != "ApplyRulePacks" {
			return true
		}
		ast.Inspect(fn.Body, func(n ast.Node) bool {
			call, ok := n.(*ast.CallExpr)
			if !ok {
				return true
			}
			name, ok := call.Fun.(*ast.Ident)
			if !ok {
				return true
			}
			switch name.Name {
			case "loadYAMLBytesFailClosedResult":
				resultLoads++
			case "loadYAMLBytesFailClosed", "rulePackPresentKeys":
				t.Errorf("ApplyRulePacks calls %s instead of the result-returning canonical loader", name.Name)
			}
			return true
		})
		return false
	})
	if resultLoads != 1 {
		t.Errorf("ApplyRulePacks result-loader calls = %d, want exactly 1", resultLoads)
	}
	ast.Inspect(file, func(n ast.Node) bool {
		call, ok := n.(*ast.CallExpr)
		if !ok {
			return true
		}
		selector, ok := call.Fun.(*ast.SelectorExpr)
		if !ok || selector.Sel.Name != "NewDecoder" {
			return true
		}
		pkg, ok := selector.X.(*ast.Ident)
		if ok && pkg.Name == "yaml" {
			t.Error("rulepacks.go still creates a second YAML decoder")
		}
		return true
	})
}

// TestRulePacksOriginsAndCountsUseLoaderKeys drives every allowlisted field
// through the canonical loader. Its exact key slice must own the origin and the
// entry count, and the same slice must select the field's merge rule.
func TestRulePacksOriginsAndCountsUseLoaderKeys(t *testing.T) {
	fixtures := []struct {
		key  string
		body string
	}{
		{"model_rules", "model_rules:\n  - mode: lower\n"},
		{"provider_aliases", "provider_aliases:\n  old.example: new.example\n"},
		{"providers", "providers:\n  pack.example: {}\n"},
		{"request_overrides", "request_overrides:\n  - client: pack-client\n    headers:\n      X-Pack: yes\n"},
		{"sub_conversations", "sub_conversations:\n  - client: pack-client\n    params: [packKey]\n"},
	}
	for _, fixture := range fixtures {
		t.Run(fixture.key, func(t *testing.T) {
			result, err := loadYAMLBytesFailClosedResult("pack.yaml", []byte(fixture.body), false)
			if err != nil {
				t.Fatalf("load: %v", err)
			}
			if !reflect.DeepEqual(result.keys, []string{fixture.key}) {
				t.Fatalf("loader keys = %v, want [%s]", result.keys, fixture.key)
			}
			if got := rulePackEntryCount(result.cfg, result.keys); got != 1 {
				t.Fatalf("entry count from loader keys = %d, want 1", got)
			}
			dir := t.TempDir()
			writePack(t, dir, "pack.yaml", fixture.body)
			base := enabledBase(dir)
			merged, origins, err := ApplyRulePacks(base, nil)
			if err != nil {
				t.Fatalf("ApplyRulePacks: %v", err)
			}
			if len(origins) != 1 || !reflect.DeepEqual(origins[0].Keys, result.keys) {
				t.Fatalf("origins = %+v, want exact loader keys %v", origins, result.keys)
			}
			rule, ok := rulePackKeyRuleFor(fixture.key)
			if !ok {
				t.Fatalf("no merge rule for %q", fixture.key)
			}
			if got := rule.count(merged) - rule.count(base); got != 1 {
				t.Fatalf("merged %s entries = %d, want 1", fixture.key, got)
			}
		})
	}
}

func TestRulePacksRejectUnknownKeyWithoutPartialMerge(t *testing.T) {
	dir := t.TempDir()
	writePack(t, dir, "bad.yaml", "model_rules:\n  - mode: lower\nlisten: \":9999\"\n")
	cfg, origins, err := ApplyRulePacks(enabledBase(dir), nil)
	if err == nil {
		t.Fatalf("ApplyRulePacks = %+v, %+v, want an error", cfg, origins)
	}
	if cfg != nil || origins != nil {
		t.Fatalf("failed merge returned data: %+v %+v", cfg, origins)
	}
	if !strings.Contains(err.Error(), `key "listen" is not allowed`) {
		t.Fatalf("error %q must name the disallowed key", err)
	}
}

func TestRulePacksRejectDuplicateProviderLabel(t *testing.T) {
	dir := t.TempDir()
	writePack(t, dir, "dup.yaml", "providers:\n  neutral.example:\n    usage_keys: {}\n")
	base := enabledBase(dir)
	base.Providers = map[string]ProviderOverride{"neutral.example": {}}
	_, _, err := ApplyRulePacks(base, nil)
	if err == nil || !strings.Contains(err.Error(), "duplicates an existing key") {
		t.Fatalf("ApplyRulePacks error = %v, want a duplicate-label failure", err)
	}
}

// TestRulePacksRejectCrossPackDuplicateLabels is the T18 gap: two packs
// claiming the same map label must fail closed naming the later file.
func TestRulePacksRejectCrossPackDuplicateLabels(t *testing.T) {
	dir := t.TempDir()
	writePack(t, dir, "a.yaml", "providers:\n  shared.example: {}\n")
	writePack(t, dir, "b.yaml", "providers:\n  shared.example: {}\n")
	_, _, err := ApplyRulePacks(enabledBase(dir), nil)
	if err == nil || !strings.Contains(err.Error(), `rule pack "b.yaml"`) || !strings.Contains(err.Error(), "duplicates an existing key") {
		t.Fatalf("cross-pack duplicate label = %v, want b.yaml named", err)
	}
}

// TestRulePacksRejectAliasDuplicateAgainstBase is the T18 gap: a pack alias
// colliding with the operator's own alias map must fail, never replace it.
func TestRulePacksRejectAliasDuplicateAgainstBase(t *testing.T) {
	dir := t.TempDir()
	writePack(t, dir, "aliases.yaml", "provider_aliases:\n  old.example: other.example\n")
	base := enabledBase(dir)
	base.ProviderAliases = map[string]string{"old.example": "new.example"}
	_, _, err := ApplyRulePacks(base, nil)
	if err == nil || !strings.Contains(err.Error(), "provider_aliases.old.example duplicates an existing key") {
		t.Fatalf("alias duplicate against base = %v, want the duplicate-label failure", err)
	}
	if base.ProviderAliases["old.example"] != "new.example" {
		t.Fatal("failed alias merge mutated the base map")
	}
}

// TestRulePacksDuplicateLabelRefusalEscapesControlBytes is the V3-1 regression
// (ported from the round-3 verification probe with neutral fixtures): the
// cross-pack duplicate-label refusal embeds a pack-supplied map label, so it
// must cross the one escape boundary (rulePackEntryError) like every other
// external-text return in ApplyRulePacks. Non-whitespace C0/DEL bytes pass
// validateProviderLabel, so without the boundary they reached the boot/reload
// sinks raw (R2-C1, R3-C2). The refusal stays fail-closed and names the later
// pack exactly once: the single-prefix shape is load-bearing, so a
// re-introduced inner prefix (doubled naming, R3-C7-class drift) reddens the
// count assertion. The newline arm is blocked earlier by the label guard.
func TestRulePacksDuplicateLabelRefusalEscapesControlBytes(t *testing.T) {
	tests := []struct {
		name  string
		key   string
		label string
		want  string
	}{
		{"esc providers", "providers", `"\x1bforged"`, `\x1b`},
		{"bel providers", "providers", `"\x07forged"`, `\x07`},
		{"nul providers", "providers", `"\x00forged"`, `\x00`},
		{"del providers", "providers", `"\x7fforged"`, `\x7f`},
		{"esc aliases", "provider_aliases", `"\x1bforged"`, `\x1b`},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			dir := t.TempDir()
			value := "{}"
			if test.key == "provider_aliases" {
				value = "new.example"
			}
			body := test.key + ":\n  " + test.label + ": " + value + "\n"
			writePack(t, dir, "a.yaml", body)
			writePack(t, dir, "b.yaml", body)
			cfg, origins, err := ApplyRulePacks(enabledBase(dir), nil)
			if err == nil {
				t.Fatal("crafted duplicate label merged, want a fail-closed refusal")
			}
			if cfg != nil || origins != nil {
				t.Fatalf("refused merge returned data: %+v %+v", cfg, origins)
			}
			if strings.ContainsAny(err.Error(), errtext.ControlBytes) {
				t.Fatalf("raw C0/DEL byte survives in the refusal: %q", err.Error())
			}
			if strings.Count(err.Error(), `rule pack "b.yaml"`) != 1 ||
				!strings.Contains(err.Error(), "duplicates an existing key") {
				t.Fatalf("refusal must name the later pack exactly once and the duplicate: %q", err.Error())
			}
			if !strings.Contains(err.Error(), test.key+"."+test.want+"forged") {
				t.Fatalf("refusal lost the escaped label diagnostic %q: %q", test.want, err.Error())
			}
		})
	}
	// The newline arm never reaches the merge: validateProviderLabel blocks
	// whitespace at pack load, and that refusal is already neutral.
	t.Run("newline blocked by label guard", func(t *testing.T) {
		dir := t.TempDir()
		body := "providers:\n  \"\\nforged\": {}\n"
		writePack(t, dir, "a.yaml", body)
		writePack(t, dir, "b.yaml", body)
		_, _, err := ApplyRulePacks(enabledBase(dir), nil)
		if err == nil || !strings.Contains(err.Error(), "must not contain whitespace") {
			t.Fatalf("newline label = %v, want the label-guard whitespace refusal", err)
		}
		if strings.Contains(err.Error(), "duplicates an existing key") {
			t.Fatalf("newline label reached the merge refusal: %q", err.Error())
		}
		if strings.ContainsAny(err.Error(), errtext.ControlBytes) {
			t.Fatalf("raw C0/DEL byte survives in the label-guard refusal: %q", err.Error())
		}
	})
}

func TestRulePacksEnforcePerPackEntryCap(t *testing.T) {
	dir := t.TempDir()
	var body strings.Builder
	body.WriteString("request_overrides:\n")
	for i := 0; i < RequestOverridesMax+1; i++ {
		fmt.Fprintf(&body, "  - client: c%d\n    headers:\n      X-Test: yes\n", i)
	}
	writePack(t, dir, "many.yaml", body.String())
	_, _, err := ApplyRulePacks(enabledBase(dir), nil)
	if err == nil || (!strings.Contains(err.Error(), "per-pack cap") && !strings.Contains(err.Error(), "exceeds the cap of 64")) {
		t.Fatalf("ApplyRulePacks error = %v, want a cap failure", err)
	}
}

// TestRulePacksPerPackCapOnUncappedField drives RulePackMaxEntries itself:
// providers has no per-field count cap, so 65 entries in one pack must hit
// the per-pack entry cap rather than a field cap.
func TestRulePacksPerPackCapOnUncappedField(t *testing.T) {
	dir := t.TempDir()
	var body strings.Builder
	body.WriteString("providers:\n")
	for i := 0; i < RulePackMaxEntries+1; i++ {
		fmt.Fprintf(&body, "  p%03d.example: {}\n", i)
	}
	writePack(t, dir, "many.yaml", body.String())
	_, _, err := ApplyRulePacks(enabledBase(dir), nil)
	if err == nil || !strings.Contains(err.Error(), "per-pack cap") {
		t.Fatalf("ApplyRulePacks error = %v, want the per-pack entry cap", err)
	}
}

// TestRulePacksTotalEntryCapBoundary pins RulePackMaxAllEntries at both
// sides: four packs of 64 providers merge at exactly 256, one more entry
// fails closed.
func TestRulePacksTotalEntryCapBoundary(t *testing.T) {
	dir := t.TempDir()
	pack := func(name string, start, count int) {
		var body strings.Builder
		body.WriteString("providers:\n")
		for i := start; i < start+count; i++ {
			fmt.Fprintf(&body, "  p%03d.example: {}\n", i)
		}
		writePack(t, dir, name, body.String())
	}
	for i := 0; i < RulePackMaxAllEntries/RulePackMaxEntries; i++ {
		pack(fmt.Sprintf("pack-%d.yaml", i), i*RulePackMaxEntries, RulePackMaxEntries)
	}
	merged, origins, err := ApplyRulePacks(enabledBase(dir), nil)
	if err != nil {
		t.Fatalf("total at the cap refused: %v", err)
	}
	if len(merged.Providers) != RulePackMaxAllEntries || len(origins) != 4 {
		t.Fatalf("merged providers = %d, origins = %d, want %d and 4", len(merged.Providers), len(origins), RulePackMaxAllEntries)
	}
	pack("pack-extra.yaml", RulePackMaxAllEntries, 1)
	_, _, err = ApplyRulePacks(enabledBase(dir), nil)
	if err == nil || !strings.Contains(err.Error(), "total entries exceed the cap") {
		t.Fatalf("total above the cap = %v, want the total entry cap", err)
	}
}

// TestRulePacksFileCountCapBoundary pins RulePackMaxFiles at both sides.
func TestRulePacksFileCountCapBoundary(t *testing.T) {
	dir := t.TempDir()
	for i := 0; i < RulePackMaxFiles; i++ {
		writePack(t, dir, fmt.Sprintf("pack-%02d.yaml", i), "model_rules: []\n")
	}
	_, origins, err := ApplyRulePacks(enabledBase(dir), nil)
	if err != nil || len(origins) != RulePackMaxFiles {
		t.Fatalf("file count at the cap = %d origins, %v", len(origins), err)
	}
	writePack(t, dir, "pack-extra.yaml", "model_rules: []\n")
	_, _, err = ApplyRulePacks(enabledBase(dir), nil)
	if err == nil || !strings.Contains(err.Error(), "more than 64 rule packs") {
		t.Fatalf("file count above the cap = %v, want the file cap", err)
	}
}

// TestRulePacksUnrelatedNeighborsDoNotCountAgainstTheCap is the M17
// no-over-refusal regression: a directory holding many unrelated files plus a
// few packs merges cleanly, because RulePackMaxFiles counts matching .yaml/.yml
// entries only (case-insensitive extension). A total-entry cap at the pack
// limit reddens here.
func TestRulePacksUnrelatedNeighborsDoNotCountAgainstTheCap(t *testing.T) {
	dir := t.TempDir()
	for i := 0; i < 300; i++ {
		writePack(t, dir, fmt.Sprintf("note-%03d.txt", i), "not a pack")
	}
	writePack(t, dir, "a.yaml", "model_rules: []\n")
	writePack(t, dir, "b.yml", "model_rules: []\n")
	writePack(t, dir, "c.YAML", "model_rules: []\n")
	_, origins, err := ApplyRulePacks(enabledBase(dir), nil)
	if err != nil {
		t.Fatalf("many unrelated neighbors refused the merge: %v", err)
	}
	if len(origins) != 3 || origins[0].File != "a.yaml" || origins[1].File != "b.yml" || origins[2].File != "c.YAML" {
		t.Fatalf("origins = %+v, want exactly the three sorted packs", origins)
	}
}

func TestRulePacksRejectOversizedFile(t *testing.T) {
	dir := t.TempDir()
	writePack(t, dir, "huge.yaml", strings.Repeat("x", RulePackMaxBytes+1))
	_, _, err := ApplyRulePacks(enabledBase(dir), nil)
	if err == nil || !strings.Contains(err.Error(), "byte cap") {
		t.Fatalf("ApplyRulePacks error = %v, want the byte cap", err)
	}
}

// TestRulePacksRejectNonRegularEntries is the T18 gap: a symlinked pack and
// a directory named like a pack are refused, never followed.
func TestRulePacksRejectNonRegularEntries(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "real.txt")
	writePack(t, dir, "real.txt", "model_rules:\n  - mode: lower\n")
	if err := os.Symlink(target, filepath.Join(dir, "link.yaml")); err != nil {
		t.Fatal(err)
	}
	_, _, err := ApplyRulePacks(enabledBase(dir), nil)
	if err == nil || !strings.Contains(err.Error(), `rule pack "link.yaml": not a regular file`) {
		t.Fatalf("symlinked pack = %v, want the regular-file refusal", err)
	}
	if err := os.Remove(filepath.Join(dir, "link.yaml")); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(dir, "dir.yaml"), 0o700); err != nil {
		t.Fatal(err)
	}
	_, _, err = ApplyRulePacks(enabledBase(dir), nil)
	if err == nil || !strings.Contains(err.Error(), `rule pack "dir.yaml": not a regular file`) {
		t.Fatalf("directory-named pack = %v, want the regular-file refusal", err)
	}
}

// TestRulePacksRejectMalformedDocuments is the T18 gap: malformed YAML, a
// non-mapping document, dropped keys, unknown nested fields, extra documents
// and duplicate top-level keys all fail closed without a partial merge.
func TestRulePacksRejectMalformedDocuments(t *testing.T) {
	tests := []struct {
		name string
		body string
		want string
	}{
		{"malformed yaml", "model_rules: [unclosed\n", "rule pack"},
		{"sequence document", "- mode: lower\n", "YAML mapping"},
		{"scalar document", "just a string\n", "YAML mapping"},
		{"unknown key dropped", "model_rules: []\nmystery_key: 1\n", "dropped keys"},
		{"unknown nested field", "request_overrides:\n  - client: c\n    mystery: true\n", "rule pack"},
		{"extra document", "model_rules: []\n---\nmodel_rules: []\n", "multiple YAML documents"},
		{"duplicate top-level key", "model_rules: []\nmodel_rules: []\n", "duplicate key"},
		{"invalid value", "model_rules:\n  - mode: sideways\n", "rule pack"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			dir := t.TempDir()
			writePack(t, dir, "bad.yaml", test.body)
			cfg, origins, err := ApplyRulePacks(enabledBase(dir), nil)
			if err == nil || !strings.Contains(err.Error(), test.want) {
				t.Fatalf("ApplyRulePacks = %v, want substring %q", err, test.want)
			}
			if cfg != nil || origins != nil {
				t.Fatalf("failed merge returned data: %+v %+v", cfg, origins)
			}
		})
	}
}

// TestRulePacksMergedValidateFailure is the T18 gap: a pack that is valid on
// its own can still push the merged config past a field cap; the merged
// Validate must fail closed.
func TestRulePacksMergedValidateFailure(t *testing.T) {
	dir := t.TempDir()
	writePack(t, dir, "ten.yaml", "model_rules:\n"+strings.Repeat("  - mode: lower\n", 10))
	base := enabledBase(dir)
	base.ModelRules = make([]ModelRule, ModelRulesMax-4)
	for i := range base.ModelRules {
		base.ModelRules[i] = ModelRule{Mode: "lower"}
	}
	_, _, err := ApplyRulePacks(base, nil)
	if err == nil || !strings.Contains(err.Error(), "merged config invalid") || !strings.Contains(err.Error(), "model_rules") {
		t.Fatalf("merged cap failure = %v, want the merged Validate refusal", err)
	}
}

// TestRulePacksMergeProvidersAndSubConversations is the T18 gap: the two
// allowlisted keys the PR suite never merged successfully.
func TestRulePacksMergeProvidersAndSubConversations(t *testing.T) {
	dir := t.TempDir()
	writePack(t, dir, "pack.yaml", "providers:\n  pack.example:\n    cost_keys:\n      - usage.total\nsub_conversations:\n  - client: pack-client\n    params:\n      - packKey\n")
	base := enabledBase(dir)
	base.Providers = map[string]ProviderOverride{"operator.example": {CostKeys: []string{"usage.cost"}}}
	merged, origins, err := ApplyRulePacks(base, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(merged.Providers) != 2 || !reflect.DeepEqual(merged.Providers["pack.example"].CostKeys, []string{"usage.total"}) {
		t.Fatalf("providers = %+v", merged.Providers)
	}
	if len(merged.SubConversations) != 1 || merged.SubConversations[0].Client != "pack-client" {
		t.Fatalf("sub_conversations = %+v", merged.SubConversations)
	}
	if len(origins) != 1 || !reflect.DeepEqual(origins[0].Keys, []string{"providers", "sub_conversations"}) {
		t.Fatalf("origins = %+v, want the sorted contributed keys", origins)
	}
	if len(base.Providers) != 1 || len(base.SubConversations) != 0 {
		t.Fatal("merge mutated the base config")
	}
}

// TestRulePacksReapplyIdempotent pins the reload contract: applying the same
// packs to the same base twice yields an identical merged config and origins,
// so a reload re-merge cannot accumulate rules.
func TestRulePacksReapplyIdempotent(t *testing.T) {
	dir := t.TempDir()
	writePack(t, dir, "a.yaml", "model_rules:\n  - mode: lower\nprovider_aliases:\n  old.example: new.example\n")
	writePack(t, dir, "b.yaml", "providers:\n  pack.example: {}\nrequest_overrides:\n  - client: c\n    headers:\n      X-Pack: yes\n")
	base := enabledBase(dir)
	first, firstOrigins, err := ApplyRulePacks(base, nil)
	if err != nil {
		t.Fatal(err)
	}
	second, secondOrigins, err := ApplyRulePacks(base, nil)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(first, second) || !reflect.DeepEqual(firstOrigins, secondOrigins) {
		t.Fatal("re-applying the same packs changed the merged result")
	}
	if !reflect.DeepEqual(first.RulePackOrigins, second.RulePackOrigins) {
		t.Fatal("re-applying the same packs changed the stamped origins")
	}
}

func TestRulePacksDisabledIgnoresDirectory(t *testing.T) {
	dir := t.TempDir()
	writePack(t, dir, "bad.yaml", "this: is not a valid pack key\n")
	base := Default()
	base.PluginDir = dir
	cfg, origins, err := ApplyRulePacks(base, nil)
	if err != nil {
		t.Fatalf("ApplyRulePacks with plugins disabled: %v", err)
	}
	if origins != nil || len(cfg.RulePackOrigins) != 0 {
		t.Fatalf("disabled packs produced origins: %+v", origins)
	}
	// An empty directory path disables loading even when enabled.
	enabled := Default()
	enabled.PluginsEnabled = true
	cfg, origins, err = ApplyRulePacks(enabled, nil)
	if err != nil || origins != nil || len(cfg.RulePackOrigins) != 0 {
		t.Fatalf("empty plugin_dir = %+v, %+v, %v", cfg, origins, err)
	}
}

func TestRulePacksBaseGuards(t *testing.T) {
	if _, _, err := ApplyRulePacks(nil, nil); err == nil {
		t.Fatal("nil base accepted")
	}
	base := enabledBase(filepath.Join(t.TempDir(), "absent"))
	if _, _, err := ApplyRulePacks(base, nil); err == nil {
		t.Fatal("missing plugin_dir accepted")
	}
	base = enabledBase(strings.Repeat("a", RulePackMaxPathLen+1))
	if _, _, err := ApplyRulePacks(base, nil); err == nil || !strings.Contains(err.Error(), "plugin_dir") {
		t.Fatalf("over-long plugin_dir = %v, want the path cap", err)
	}
}

// TestRulePacksTrustConfiguredRequiresVerifier is the R1-11 boundary
// contract: with plugin_trust_file configured, a nil verifier must fail
// closed. The PR-style apply merged unsigned packs regardless of trust.
func TestRulePacksTrustConfiguredRequiresVerifier(t *testing.T) {
	dir := t.TempDir()
	writePack(t, dir, "pack.yaml", "model_rules:\n  - mode: lower\n")
	base := enabledBase(dir)
	base.PluginTrustFile = trustPathOutside(t)
	cfg, origins, err := ApplyRulePacks(base, nil)
	if err == nil {
		t.Fatalf("unsigned pack merged with trust configured and no verifier: %+v", cfg)
	}
	if cfg != nil || origins != nil {
		t.Fatalf("failed closed merge returned data: %+v %+v", cfg, origins)
	}
	if !strings.Contains(err.Error(), "verifier") {
		t.Fatalf("error %q must name the missing verifier", err)
	}
	// The disabled switch needs no verifier: nothing is merged.
	base.PluginsEnabled = false
	if _, _, err := ApplyRulePacks(base, nil); err != nil {
		t.Fatalf("disabled packs with trust configured: %v", err)
	}
}

// TestRulePacksVerifierContract drives the config side of the trust boundary
// with a stub verifier: exact name/bytes per pack in sorted order, refusal
// propagation without a partial merge, and the unsigned development mode.
func TestRulePacksVerifierContract(t *testing.T) {
	dir := t.TempDir()
	writePack(t, dir, "b.yaml", "model_rules:\n  - mode: lower\n")
	writePack(t, dir, "a.yaml", "provider_aliases:\n  old.example: new.example\n")
	writePack(t, dir, "README.txt", "not a pack")
	packA, err := os.ReadFile(filepath.Join(dir, "a.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	packB, err := os.ReadFile(filepath.Join(dir, "b.yaml"))
	if err != nil {
		t.Fatal(err)
	}

	base := enabledBase(dir)
	base.PluginTrustFile = trustPathOutside(t)
	var calls []string
	approve := func(name string, data []byte) error {
		calls = append(calls, name)
		want := packA
		if name == "b.yaml" {
			want = packB
		}
		if !reflect.DeepEqual(data, want) {
			return fmt.Errorf("verifier received wrong bytes for %s", name)
		}
		return nil
	}
	merged, origins, err := ApplyRulePacks(base, approve)
	if err != nil {
		t.Fatalf("approved packs refused: %v", err)
	}
	if len(merged.ProviderAliases) != 1 || len(origins) != 2 {
		t.Fatalf("approved merge = %+v, %+v", merged, origins)
	}
	if !reflect.DeepEqual(calls, []string{"a.yaml", "b.yaml"}) {
		t.Fatalf("verifier calls = %v, want sorted packs only", calls)
	}

	// A refusal fails the whole merge closed, naming the pack and the cause.
	refuse := func(name string, data []byte) error {
		if name == "b.yaml" {
			return fmt.Errorf("signature is invalid")
		}
		return nil
	}
	cfg, origins, err := ApplyRulePacks(base, refuse)
	if err == nil || !strings.Contains(err.Error(), `rule pack "b.yaml"`) || !strings.Contains(err.Error(), "signature is invalid") {
		t.Fatalf("refused pack = %v, want the pack named with the cause", err)
	}
	if cfg != nil || origins != nil {
		t.Fatalf("refused merge returned data: %+v %+v", cfg, origins)
	}

	// Without a trust file a nil verifier is the documented development mode.
	dev := enabledBase(dir)
	if _, _, err := ApplyRulePacks(dev, nil); err != nil {
		t.Fatalf("dev-mode unsigned packs refused: %v", err)
	}
}

// TestRulePackKeysHelpTie pins the single owner: the plugins_enabled help
// enumerates exactly rulePackKeys, and the allowlist itself is the confirmed
// five-key compatibility set.
func TestRulePackKeysHelpTie(t *testing.T) {
	want := []string{"model_rules", "provider_aliases", "providers", "request_overrides", "sub_conversations"}
	if !reflect.DeepEqual(rulePackKeys, want) {
		t.Fatalf("rulePackKeys = %v, want the confirmed allowlist %v", rulePackKeys, want)
	}
	field := FieldByKey("plugins_enabled")
	if field == nil || !strings.Contains(field.Help, strings.Join(rulePackKeys, ", ")) {
		t.Fatalf("plugins_enabled help must enumerate rulePackKeys verbatim: %+v", field)
	}
	trust := FieldByKey("plugin_trust_file")
	if trust == nil || !strings.Contains(trust.Help, "rule pack") {
		t.Fatalf("plugin_trust_file help must state the pack signature policy: %+v", trust)
	}
}

// TestRulePackKeyTableIsTheSingleOwner is the L5 regression: the allowlist, the
// entry count and the merge all derive from one key table, so a new key joins
// in exactly one place and the three cannot drift. The allowlist equals the
// table keys in order, every allowlisted key has exactly one table rule, and
// each rule counts and merges its own key behaviorally.
func TestRulePackKeyTableIsTheSingleOwner(t *testing.T) {
	keys := make([]string, len(rulePackKeyTable))
	for i, r := range rulePackKeyTable {
		keys[i] = r.key
	}
	if !reflect.DeepEqual(rulePackKeys, keys) {
		t.Fatalf("rulePackKeys = %v, want the table keys %v", rulePackKeys, keys)
	}
	// One single-entry pack fixture per key, built directly so the count and
	// merge dispatch are exercised without the YAML pipeline.
	fixture := map[string]func(*Config){
		"model_rules":       func(c *Config) { c.ModelRules = []ModelRule{{Mode: "lower"}} },
		"provider_aliases":  func(c *Config) { c.ProviderAliases = map[string]string{"old.example": "new.example"} },
		"providers":         func(c *Config) { c.Providers = map[string]ProviderOverride{"p.example": {}} },
		"request_overrides": func(c *Config) { c.RequestOverrides = []RequestOverride{{Client: "c"}} },
		"sub_conversations": func(c *Config) { c.SubConversations = []SubConversation{{Client: "c", Params: []string{"f"}}} },
	}
	for _, r := range rulePackKeyTable {
		t.Run(r.key, func(t *testing.T) {
			build, ok := fixture[r.key]
			if !ok {
				t.Fatalf("no single-entry fixture for table key %q", r.key)
			}
			if r.count == nil || r.merge == nil {
				t.Fatalf("table key %q missing a count or merge function", r.key)
			}
			pack := Default()
			build(pack)
			if got := r.count(pack); got != 1 {
				t.Fatalf("count(%q) = %d, want 1", r.key, got)
			}
			if got := rulePackEntryCount(pack, []string{r.key}); got != 1 {
				t.Fatalf("rulePackEntryCount(%q) = %d, want 1", r.key, got)
			}
			dst := &Config{}
			if err := mergeRulePack(dst, pack, []string{r.key}); err != nil {
				t.Fatalf("mergeRulePack(%q): %v", r.key, err)
			}
			if got := r.count(dst); got != 1 {
				t.Fatalf("merged %q count = %d, want 1", r.key, got)
			}
		})
	}
	// Every allowlisted key has exactly one table rule: no unhandled allowlist
	// entry (the old drift) and no duplicate rule.
	for _, key := range rulePackKeys {
		n := 0
		for _, r := range rulePackKeyTable {
			if r.key == key {
				n++
			}
		}
		if n != 1 {
			t.Fatalf("allowlisted key %q has %d table rules, want exactly 1", key, n)
		}
	}
}

func TestAdminConfigDocReportsRulePackOrigins(t *testing.T) {
	h := &Handler{
		Path:    filepath.Join(t.TempDir(), "config.yaml"),
		Startup: Default(),
		Effective: func() *Config {
			return Default()
		},
		RulePacks: func() any {
			return []RulePackOrigin{{File: "a.yaml", Keys: []string{"model_rules"}}}
		},
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/admin/config", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /admin/config status = %d: %s", rec.Code, rec.Body.String())
	}
	var body struct {
		RulePacks []RulePackOrigin `json:"rule_packs"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if len(body.RulePacks) != 1 || body.RulePacks[0].File != "a.yaml" {
		t.Fatalf("rule_packs in GET doc = %+v", body.RulePacks)
	}
	// Without the hook the document still carries an empty list, never null.
	h.RulePacks = nil
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/admin/config", nil))
	if !strings.Contains(rec.Body.String(), `"rule_packs":[]`) {
		t.Fatalf("rule_packs without the hook = %s", rec.Body.String())
	}
}

// TestApplyRulePacksBoundaryCompleteness is the R4-C3 escape-census
// completeness pin (the serve_error_exit AST pattern, parsed not grepped): it
// scopes to the ApplyRulePacks boundary function and pins its declared
// external-text boundary set, so a new unclassified raw sibling reddens. Every
// pack-entry error return crosses rulePackEntryError (the one escape boundary
// for entry errors), the merged-config validation wrap crosses errtext.Escape,
// and the only fmt.Errorf that wraps a bare error identifier is the declared
// operator-directory channel (os.ReadDir on base.PluginDir, an operator-config
// path, not pack text). A new raw %v/%w wrap of an entry error adds a second
// bare-error fmt.Errorf outside the escape owners and reddens here; removing
// an escape-owner call reddens the count. Operator-authored config text is a
// separate policy class and is not smuggled into this external-text pin.
func TestApplyRulePacksBoundaryCompleteness(t *testing.T) {
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, "rulepacks.go", nil, 0)
	if err != nil {
		t.Fatalf("parse rulepacks.go: %v", err)
	}
	var body *ast.BlockStmt
	for _, decl := range file.Decls {
		fn, ok := decl.(*ast.FuncDecl)
		if ok && fn.Name.Name == "ApplyRulePacks" {
			body = fn.Body
		}
	}
	if body == nil {
		t.Fatal("ApplyRulePacks not found in rulepacks.go")
	}
	entryErrorBoundary := 0
	mergedValidateEscape := 0
	bareErrorWraps := 0
	ast.Inspect(body, func(n ast.Node) bool {
		call, ok := n.(*ast.CallExpr)
		if !ok {
			return true
		}
		switch fun := call.Fun.(type) {
		case *ast.Ident:
			if fun.Name == "rulePackEntryError" {
				entryErrorBoundary++
			}
		case *ast.SelectorExpr:
			pkg, _ := fun.X.(*ast.Ident)
			if pkg == nil {
				return true
			}
			if pkg.Name == "errtext" && fun.Sel.Name == "Escape" {
				mergedValidateEscape++
			}
			if pkg.Name == "fmt" && fun.Sel.Name == "Errorf" {
				// A bare error identifier argument (not nested in an escape
				// call) is a raw wrap. The only declared one is the
				// operator-directory channel.
				for _, arg := range call.Args[1:] {
					if ident, ok := arg.(*ast.Ident); ok && ident.Name == "err" {
						bareErrorWraps++
						format, ok := call.Args[0].(*ast.BasicLit)
						if !ok || format.Kind != token.STRING {
							t.Errorf("bare-error fmt.Errorf without a literal format")
							continue
						}
						text, err := strconv.Unquote(format.Value)
						if err != nil || text != "plugin_dir %q: %w" {
							t.Errorf("new raw external-text sibling in ApplyRulePacks: fmt.Errorf(%q, ..., err) must cross rulePackEntryError or errtext.Escape", text)
						}
					}
				}
			}
		}
		return true
	})
	if entryErrorBoundary != 5 {
		t.Errorf("rulePackEntryError entry-error boundaries = %d, want the declared 5 (info, read, verify, load result, merge)", entryErrorBoundary)
	}
	if mergedValidateEscape != 1 {
		t.Errorf("errtext.Escape merged-validate boundaries = %d, want the declared 1", mergedValidateEscape)
	}
	if bareErrorWraps != 1 {
		t.Errorf("bare-error fmt.Errorf wraps = %d, want only the declared operator-directory channel", bareErrorWraps)
	}
}
