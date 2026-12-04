package v1

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/LLM-4-People/millivolt/sdk/internal/gen"
)

// TestGeneratedFilesMatchSchema is the in-module half of the generation
// drift gate: every checked-in artifact (messages.go, contract.md and the
// shared log_refusal_vectors.json) must be exactly what the one renderer
// produces from schema.json today. The artifact list is the generator's own,
// so a new artifact cannot be left out of this test.
func TestGeneratedFilesMatchSchema(t *testing.T) {
	schema, err := gen.Load("schema.json")
	if err != nil {
		t.Fatal(err)
	}
	artifacts, err := schema.Artifacts()
	if err != nil {
		t.Fatal(err)
	}
	for _, artifact := range artifacts {
		got, err := os.ReadFile(artifact.Name)
		if err != nil {
			t.Fatal(err)
		}
		if string(got) != string(artifact.Body) {
			t.Errorf("%s drifted from schema.json; run go run ./cmd/gen", artifact.Name)
		}
	}
}

// TestLogRefusalVectorsMatchSchema pins the shared Log-line refusal table to
// its owner: every line the schema lists appears in the generated vector
// document, so the mock and the core host tests read what schema.json says.
func TestLogRefusalVectorsMatchSchema(t *testing.T) {
	schema, err := gen.Load("schema.json")
	if err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile("log_refusal_vectors.json")
	if err != nil {
		t.Fatal(err)
	}
	var vectors struct {
		Schema  string   `json:"schema_sha256"`
		Refused []string `json:"refused"`
		Clean   []string `json:"clean"`
	}
	if err := json.Unmarshal(raw, &vectors); err != nil {
		t.Fatal(err)
	}
	if vectors.Schema != schema.Digest() || !slices.Equal(vectors.Refused, schema.LogRefusal.Refused) ||
		!slices.Equal(vectors.Clean, schema.LogRefusal.Clean) {
		t.Fatalf("log_refusal_vectors.json does not mirror schema.json's log_refusal table and digest")
	}
}

// TestMessagesMatchSchema pins every generated struct to the schema by
// reflection: field order, JSON names, omitempty, pointer shape and Go type.
// A generator bug that renders consistently wrong bytes fails here even
// though the freshness check passes.
func TestMessagesMatchSchema(t *testing.T) {
	schema, err := gen.Load("schema.json")
	if err != nil {
		t.Fatal(err)
	}
	types := map[string]reflect.Type{
		"Event":             reflect.TypeOf(Event{}),
		"Record":            reflect.TypeOf(Record{}),
		"Output":            reflect.TypeOf(Output{}),
		"ToolDescriptor":    reflect.TypeOf(ToolDescriptor{}),
		"UIPanel":           reflect.TypeOf(UIPanel{}),
		"MetricObservation": reflect.TypeOf(MetricObservation{}),
		"HTTPFetchRequest":  reflect.TypeOf(HTTPFetchRequest{}),
		"HTTPFetchResponse": reflect.TypeOf(HTTPFetchResponse{}),
	}
	if len(types) != len(schema.Definitions) {
		t.Fatalf("schema defines %d messages, the package pins %d", len(schema.Definitions), len(types))
	}
	for name, typ := range types {
		definition, ok := schema.Definitions[name]
		if !ok {
			t.Errorf("%s: no schema definition", name)
			continue
		}
		if typ.NumField() != len(definition.FieldOrder) {
			t.Errorf("%s: %d fields, schema orders %d", name, typ.NumField(), len(definition.FieldOrder))
			continue
		}
		for i, wire := range definition.FieldOrder {
			field := typ.Field(i)
			property := definition.Properties[wire]
			tag := strings.Split(field.Tag.Get("json"), ",")
			if tag[0] != wire {
				t.Errorf("%s field %d: json name %q, schema orders %q", name, i, tag[0], wire)
			}
			omitempty := len(tag) > 1 && tag[1] == "omitempty"
			if omitempty != property.XOmitEmpty {
				t.Errorf("%s.%s: omitempty=%t, schema says %t", name, wire, omitempty, property.XOmitEmpty)
			}
			if (field.Type.Kind() == reflect.Ptr) != property.XPointer {
				t.Errorf("%s.%s: pointer=%t, schema says %t", name, wire, field.Type.Kind() == reflect.Ptr, property.XPointer)
			}
			if want := schema.GoType(property); strings.ReplaceAll(field.Type.String(), "v1.", "") != want {
				t.Errorf("%s.%s: Go type %s, schema resolves %s", name, wire, field.Type, want)
			}
		}
	}
}

// TestConstantsMatchSchema pins the generated vocabulary and bounds to the
// schema owner, so a hand edit to messages.go cannot drift silently.
func TestConstantsMatchSchema(t *testing.T) {
	schema, err := gen.Load("schema.json")
	if err != nil {
		t.Fatal(err)
	}
	if ABI != schema.ABI {
		t.Errorf("ABI = %q, schema says %q", ABI, schema.ABI)
	}
	if Denied != schema.DeniedReturn {
		t.Errorf("Denied = %d, schema says %d", Denied, schema.DeniedReturn)
	}
	if strings.Join(Capabilities, ",") != strings.Join(capabilityNames(schema), ",") {
		t.Errorf("Capabilities = %v, schema says %v", Capabilities, capabilityNames(schema))
	}
	if string(EventRequestRecorded) != schema.Events[0].Type {
		t.Errorf("EventRequestRecorded = %q, schema says %q", EventRequestRecorded, schema.Events[0].Type)
	}
	limits := map[string]int64{
		"max_message_bytes":                 MaxMessageBytes,
		"max_logs_per_call":                 MaxLogsPerCall,
		"max_log_bytes":                     MaxLogBytes,
		"max_metric_doc_bytes":              MaxMetricDocBytes,
		"max_metric_name_bytes":             MaxMetricNameBytes,
		"max_metric_names":                  MaxMetricNames,
		"max_descriptor_tools":              MaxDescriptorTools,
		"max_descriptor_panels":             MaxDescriptorPanels,
		"max_descriptor_name_bytes":         MaxDescriptorNameBytes,
		"max_panel_data_entries":            MaxPanelDataEntries,
		"max_panel_data_key_bytes":          MaxPanelDataKeyBytes,
		"max_panel_data_value_bytes":        MaxPanelDataValueBytes,
		"max_fetch_url_bytes":               MaxFetchURLBytes,
		"max_fetch_header_bytes":            MaxFetchHeaderBytes,
		"max_fetch_header_entries":          MaxFetchHeaderEntries,
		"max_fetch_credential_id_bytes":     MaxFetchCredentialIDBytes,
		"max_fetch_credential_header_bytes": MaxFetchCredentialHeaderBytes,
		"max_fetch_request_bytes":           MaxFetchRequestBytes,
		"max_fetch_response_bytes":          MaxFetchResponseBytes,
		"max_fetch_timeout_ms":              MaxFetchTimeoutMs,
	}
	if len(limits) != len(schema.Limits) {
		t.Fatalf("schema declares %d limits, the package pins %d", len(schema.Limits), len(limits))
	}
	for name, value := range limits {
		if schema.Limits[name] != value {
			t.Errorf("%s = %d, schema says %d", name, value, schema.Limits[name])
		}
	}
}

// TestSchemaDefinitionBoundsMatchLimits is the A3 single-source gate: the
// limits map owns every wire bound, and each numeric JSON-Schema definition
// bound is a rendering of one limit key. A drift on either side, a removed
// bound, a removed limit or a new max bound without an owner row must fail
// Load before any generated byte is written, so a limits edit can never
// regenerate consistently while the definitions (and any JSON-Schema
// consumer) silently disagree.
func TestSchemaDefinitionBoundsMatchLimits(t *testing.T) {
	raw, err := os.ReadFile("schema.json")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := gen.Load("schema.json"); err != nil {
		t.Fatalf("the committed schema must load: %v", err)
	}
	for _, tc := range []struct {
		name   string
		mutate func(string) string
	}{
		{"definition bound drift", func(s string) string {
			return strings.Replace(s, `"maxItems": 16`, `"maxItems": 15`, 1)
		}},
		{"limit drift", func(s string) string {
			return strings.Replace(s, `"max_descriptor_tools": 16`, `"max_descriptor_tools": 15`, 1)
		}},
		{"definition bound removed", func(s string) string {
			return strings.Replace(s, "\"maxItems\": 16,\n          ", "", 1)
		}},
		{"limit removed", func(s string) string {
			return strings.Replace(s, "\"max_descriptor_tools\": 16,\n    ", "", 1)
		}},
		{"new max bound without a table row", func(s string) string {
			return strings.Replace(s, `"method": {"type": "string", "enum": ["GET"],`,
				`"method": {"type": "string", "maxLength": 128, "enum": ["GET"],`, 1)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mutated := tc.mutate(string(raw))
			if mutated == string(raw) {
				t.Fatal("mutation did not change the schema: the fixture spelling drifted")
			}
			path := filepath.Join(t.TempDir(), "schema.json")
			if err := os.WriteFile(path, []byte(mutated), 0o600); err != nil {
				t.Fatal(err)
			}
			if _, err := gen.Load(path); err == nil {
				t.Fatal("Load accepted a schema whose definition bounds disagree with the limits owner")
			}
		})
	}
}

func capabilityNames(schema *gen.Schema) []string {
	names := make([]string, 0, len(schema.Capabilities))
	for _, capability := range schema.Capabilities {
		names = append(names, capability.Name)
	}
	return names
}

// TestContractNamesTheSurface proves the generated contract document names
// every export, import, capability and event the schema declares. The list
// is derived from the owner, never hand-picked.
func TestContractNamesTheSurface(t *testing.T) {
	schema, err := gen.Load("schema.json")
	if err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile("contract.md")
	if err != nil {
		t.Fatal(err)
	}
	contract := string(raw)
	var names []string
	for _, export := range schema.Exports {
		names = append(names, export.Name)
	}
	for _, imp := range schema.Imports {
		names = append(names, imp.Name)
	}
	names = append(names, capabilityNames(schema)...)
	for _, event := range schema.Events {
		names = append(names, event.Type)
	}
	for _, limit := range schema.LimitNames() {
		names = append(names, gen.GoName(limit))
	}
	for _, name := range names {
		if !strings.Contains(contract, name) {
			t.Errorf("contract.md omits %q", name)
		}
	}
}

// TestSkillCapabilityListMatchesSchema pins the hand-written SKILL.md
// capability vocabulary to the schema owner: the backticked list in the
// "Capabilities are closed" sentence must equal schema.Capabilities in
// order. The prose is not generated, so this contract assertion is what
// keeps the duplicated fact from drifting (R2-C14).
func TestSkillCapabilityListMatchesSchema(t *testing.T) {
	schema, err := gen.Load("schema.json")
	if err != nil {
		t.Fatal(err)
	}
	root, err := gen.SkillRepoRoot("schema.json")
	if err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(filepath.Join(root, "skills", "millivolt-plugin", "SKILL.md"))
	if err != nil {
		t.Fatal(err)
	}
	sentence := regexp.MustCompile(`Capabilities are closed:([^.]*\.)`).FindSubmatch(raw)
	if sentence == nil {
		t.Fatal("SKILL.md is missing the 'Capabilities are closed' sentence")
	}
	quoted := regexp.MustCompile("`([^`]+)`").FindAllSubmatch(sentence[1], -1)
	names := make([]string, 0, len(quoted))
	for _, q := range quoted {
		names = append(names, string(q[1]))
	}
	if want := capabilityNames(schema); strings.Join(names, ",") != strings.Join(want, ",") {
		t.Errorf("SKILL.md capabilities = %v, schema says %v", names, want)
	}
}

// buildModeProseCopies is the hand-written prose copy set the build-mode pin
// reads from the repository root. The completeness census
// (TestBuildModeCopyCompleteness) shares it, so a new hand-written copy joins
// both the pin and the census deliberately rather than drifting unpinned.
var buildModeProseCopies = []string{
	"skills/millivolt-plugin/SKILL.md",
	"sdk/README.md",
	"docs/plugin-authoring.md",
	"demo-plugins/README.md",
	"tests/_go/cmd/pluginpkg/verify.go",
}

// TestSkillBuildModeMatchesProducer pins the build-mode token to its one
// behavioral owner (R3-C8, the R2-C14 residual): cmd/pluginpkg/build.go's
// GuestBuildMode constant is what the producer actually builds with, and
// every prose copy - the hand-written SKILL.md, the sdk and demo READMEs and
// the authoring guide, the derived skill references and the standalone
// contract - must carry the same token. The standalone contract renderer
// works outside the repository and cannot read the producer, so its token is
// contract-pinned here rather than derived; the in-repo skill references
// derive it at render time.
func TestSkillBuildModeMatchesProducer(t *testing.T) {
	root, err := gen.SkillRepoRoot("schema.json")
	if err != nil {
		t.Fatal(err)
	}
	buildGoPath := filepath.Join(root, "cmd", "pluginpkg", "build.go")
	mode, err := gen.ProducerBuildMode(buildGoPath)
	if err != nil {
		t.Fatal(err)
	}
	buildRaw, err := os.ReadFile(buildGoPath)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(buildRaw), `"-buildmode=" + GuestBuildMode`) {
		t.Fatal("build.go args do not consume the GuestBuildMode constant")
	}
	token := "-buildmode=" + mode
	schema, err := gen.Load("schema.json")
	if err != nil {
		t.Fatal(err)
	}
	abi, err := schema.SkillABI(root)
	if err != nil {
		t.Fatal(err)
	}
	build, err := gen.SkillBuildPublish(root)
	if err != nil {
		t.Fatal(err)
	}
	contract, err := schema.Contract()
	if err != nil {
		t.Fatal(err)
	}
	texts := map[string]string{
		"references/abi.md":               string(abi),
		"references/build-and-publish.md": string(build),
		"abi/v1/contract.md":              string(contract),
	}
	for _, rel := range buildModeProseCopies {
		raw, err := os.ReadFile(filepath.Join(root, rel))
		if err != nil {
			t.Fatal(err)
		}
		texts[rel] = string(raw)
	}
	spelling := regexp.MustCompile(`-buildmode=[A-Za-z0-9-]+`)
	for name, text := range texts {
		if !strings.Contains(text, token) {
			t.Errorf("%s omits the producer build mode %q", name, token)
		}
		for _, found := range spelling.FindAllString(text, -1) {
			if found != token {
				t.Errorf("%s carries %q, the producer builds %q", name, found, token)
			}
		}
	}
}

// TestBuildModeCopyCompleteness is the build-mode-copy completeness census
// (R4-C5, the R3-C8 class extended to a missed copy): every literal
// -buildmode=<mode> prose copy in the tree must be a pinned texts-map member
// or a declared generated/renderer owner, so a ninth hand-written copy cannot
// drift unpinned. The hand-written set is shared with the pin
// (buildModeProseCopies); the derived skill references and standalone contract
// are byte-gated by gen -skill -check / gen -check, the standalone renderer
// produces the contract, and the embedded docs.json twin is site-byte-gated.
// A new literal copy outside this covered set reddens here.
func TestBuildModeCopyCompleteness(t *testing.T) {
	root, err := gen.SkillRepoRoot("schema.json")
	if err != nil {
		t.Fatal(err)
	}
	covered := map[string]bool{}
	for _, rel := range buildModeProseCopies {
		covered[rel] = true
	}
	for _, rel := range []string{
		"skills/millivolt-plugin/references/abi.md",
		"skills/millivolt-plugin/references/build-and-publish.md",
		"sdk/abi/v1/contract.md",
		"sdk/internal/gen/gen.go",
		"internal/docs/docs.json",
	} {
		covered[rel] = true
	}
	spelling := regexp.MustCompile(`-buildmode=[A-Za-z0-9-]+`)
	skipDirs := map[string]bool{".git": true, "node_modules": true, "site": true, ".venv": true, "agents": true}
	err = filepath.WalkDir(root, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			if skipDirs[d.Name()] {
				return filepath.SkipDir
			}
			return nil
		}
		switch filepath.Ext(path) {
		case ".md", ".go", ".json":
		default:
			return nil
		}
		rel, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		raw, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		if spelling.Match(raw) && !covered[filepath.ToSlash(rel)] {
			t.Errorf("unpinned build-mode prose copy: %s (add it to buildModeProseCopies or declare it generated)", filepath.ToSlash(rel))
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

// TestSkillAbiProseMatchesSchema pins the rendered abi prose to the schema's
// abi field (R3-C8): the quick reference title and manifest line, the
// contract's prose and the messages package comment render s.ABI instead of
// a hardcoded version, and the hand-written SKILL.md constraint carries the
// same version. A schema abi bump without a prose update reddens here even
// when the generated bytes are regenerated consistently.
func TestSkillAbiProseMatchesSchema(t *testing.T) {
	schema, err := gen.Load("schema.json")
	if err != nil {
		t.Fatal(err)
	}
	root, err := gen.SkillRepoRoot("schema.json")
	if err != nil {
		t.Fatal(err)
	}
	abi, err := schema.SkillABI(root)
	if err != nil {
		t.Fatal(err)
	}
	contract, err := schema.Contract()
	if err != nil {
		t.Fatal(err)
	}
	messages, err := schema.Messages()
	if err != nil {
		t.Fatal(err)
	}
	skill, err := os.ReadFile(filepath.Join(root, "skills", "millivolt-plugin", "SKILL.md"))
	if err != nil {
		t.Fatal(err)
	}
	manifestLine := fmt.Sprintf("`abi: %q`", schema.ABI)
	if !strings.Contains(string(abi), "# ABI "+schema.ABI+" quick reference") {
		t.Errorf("abi.md title does not carry schema.ABI %q", schema.ABI)
	}
	if !strings.Contains(string(abi), manifestLine) {
		t.Errorf("abi.md manifest line does not carry schema.ABI %q", schema.ABI)
	}
	if !strings.Contains(string(contract), "ABI "+schema.ABI+" is deliberately narrow") {
		t.Errorf("contract.md prose does not carry schema.ABI %q", schema.ABI)
	}
	if !strings.Contains(string(contract), manifestLine) {
		t.Errorf("contract.md versioning does not carry schema.ABI %q", schema.ABI)
	}
	if !strings.Contains(string(contract), "## Non-goals for "+schema.ABI) {
		t.Errorf("contract.md non-goals heading does not carry schema.ABI %q", schema.ABI)
	}
	if !strings.Contains(string(messages), "plugin ABI "+schema.ABI+".") {
		t.Errorf("messages.go package comment does not carry schema.ABI %q", schema.ABI)
	}
	if !strings.Contains(string(skill), "- ABI is "+schema.ABI+".") {
		t.Errorf("SKILL.md constraint does not carry schema.ABI %q", schema.ABI)
	}
}
