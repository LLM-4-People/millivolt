package plugins

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/LLM-4-People/millivolt/internal/plugins/wasmfixture"
)

// The ABI v1 canonical owner is sdk/abi/v1/schema.json in the nested SDK
// module. These contracts pin the core host mirror to that document
// mechanically: capability vocabulary, message field order/names/types,
// wire bounds, the import surface and the emitted event envelope. A hand
// edit on either side that the other does not share fails here (R1-7).

type abiSchema struct {
	ABI          string                  `json:"abi"`
	DeniedReturn uint32                  `json:"denied_return"`
	Capabilities []struct{ Name string } `json:"capabilities"`
	Events       []struct{ Type string } `json:"events"`
	Exports      []struct{ Name string } `json:"exports"`
	Imports      []struct {
		Name         string   `json:"name"`
		Capabilities []string `json:"capabilities"`
		Match        string   `json:"match"`
		Result       string   `json:"result"`
	} `json:"imports"`
	Limits      map[string]int64         `json:"limits"`
	Definitions map[string]abiDefinition `json:"definitions"`
}

type abiDefinition struct {
	Required   []string               `json:"required"`
	FieldOrder []string               `json:"x-field-order"`
	Properties map[string]abiProperty `json:"properties"`
}

type abiProperty struct {
	Type                 string       `json:"type"`
	Ref                  string       `json:"$ref"`
	Items                *abiProperty `json:"items"`
	AdditionalProperties *abiProperty `json:"additionalProperties"`
	XGoType              string       `json:"x-go-type"`
	XPointer             bool         `json:"x-pointer"`
	XOmitEmpty           bool         `json:"x-omitempty"`
}

func loadABISchema(t *testing.T) *abiSchema {
	t.Helper()
	// The test binary runs in the real package directory; the SDK schema is
	// tracked public source, never a virtual overlay file.
	raw, err := os.ReadFile("../../sdk/abi/v1/schema.json")
	if err != nil {
		t.Fatalf("read the canonical ABI owner: %v", err)
	}
	var schema abiSchema
	if err := json.Unmarshal(raw, &schema); err != nil {
		t.Fatal(err)
	}
	return &schema
}

// logRefusalVectors reads the shared Log-line refusal table the SDK
// generator writes beside the schema. The mock (in the sdk module) and the
// core host each own a refusal predicate, so both tests read this one table.
func logRefusalVectors(t *testing.T) (refused, clean []string) {
	t.Helper()
	raw, err := os.ReadFile("../../sdk/abi/v1/log_refusal_vectors.json")
	if err != nil {
		t.Fatalf("read the shared log refusal vectors: %v", err)
	}
	var vectors struct {
		Refused []string `json:"refused"`
		Clean   []string `json:"clean"`
	}
	if err := json.Unmarshal(raw, &vectors); err != nil {
		t.Fatal(err)
	}
	if len(vectors.Refused) == 0 || len(vectors.Clean) == 0 {
		t.Fatal("the shared log refusal vectors hold no refused or no clean lines")
	}
	return vectors.Refused, vectors.Clean
}

// abiShapeMatches compares one core field's type shape against the schema
// property independently of the SDK generator: JSON names and order are
// pinned exactly, while Go type names may differ between host and SDK as
// long as the wire kind (scalar kind, pointer, struct ref, slice, string
// map) agrees. Two implementations agreeing on one owner is the parity
// proof.
func abiShapeMatches(typ reflect.Type, property abiProperty) bool {
	if property.XPointer {
		if typ.Kind() != reflect.Ptr {
			return false
		}
		typ = typ.Elem()
	} else if typ.Kind() == reflect.Ptr {
		return false
	}
	switch {
	case property.Ref != "":
		return typ.Kind() == reflect.Struct
	case property.XGoType == "uint64":
		return typ.Kind() == reflect.Uint64
	case property.XGoType == "int64":
		return typ.Kind() == reflect.Int64
	case property.XGoType == "int":
		return typ.Kind() == reflect.Int
	case property.XGoType != "":
		// A named scalar such as EventType; the wire kind is string.
		return typ.Kind() == reflect.String
	case property.Type == "string":
		return typ.Kind() == reflect.String
	case property.Type == "integer":
		return typ.Kind() == reflect.Int || typ.Kind() == reflect.Int64 || typ.Kind() == reflect.Uint64
	case property.Type == "number":
		return typ.Kind() == reflect.Float64
	case property.Type == "array":
		return typ.Kind() == reflect.Slice && property.Items != nil && abiShapeMatches(typ.Elem(), *property.Items)
	case property.Type == "object" && property.AdditionalProperties != nil:
		return typ.Kind() == reflect.Map && typ.Key().Kind() == reflect.String &&
			abiShapeMatches(typ.Elem(), *property.AdditionalProperties)
	}
	return false
}

func TestABIContractMirror(t *testing.T) {
	schema := loadABISchema(t)

	var capabilities []string
	for _, capability := range schema.Capabilities {
		capabilities = append(capabilities, capability.Name)
	}
	if strings.Join(PluginCapabilities, ",") != strings.Join(capabilities, ",") {
		t.Errorf("PluginCapabilities = %v, schema declares %v", PluginCapabilities, capabilities)
	}
	if schema.ABI != "v1" {
		t.Errorf("schema abi = %q, the host implements v1", schema.ABI)
	}
	if uint32(hostDenied) != schema.DeniedReturn {
		t.Errorf("hostDenied = %d, schema declares %d", hostDenied, schema.DeniedReturn)
	}
	var events []string
	for _, event := range schema.Events {
		events = append(events, event.Type)
	}
	if strings.Join(events, ",") != "request.recorded" {
		t.Errorf("schema events = %v, the host publishes only request.recorded", events)
	}

	// Message mirror parity: field order, JSON names, omitempty, Go types.
	pairs := []struct {
		name string
		typ  reflect.Type
	}{
		{"Event", reflect.TypeOf(pluginEvent{})},
		{"Record", reflect.TypeOf(pluginRecord{})},
		{"Output", reflect.TypeOf(guestOutput{})},
		{"ToolDescriptor", reflect.TypeOf(ToolUI{})},
		{"UIPanel", reflect.TypeOf(PanelUI{})},
		{"MetricObservation", reflect.TypeOf(MetricObservation{})},
		{"HTTPFetchRequest", reflect.TypeOf(httpFetchRequest{})},
		{"HTTPFetchResponse", reflect.TypeOf(httpFetchResponse{})},
	}
	if len(pairs) != len(schema.Definitions) {
		t.Fatalf("schema defines %d messages, the host mirrors %d", len(schema.Definitions), len(pairs))
	}
	for _, pair := range pairs {
		definition, ok := schema.Definitions[pair.name]
		if !ok {
			t.Errorf("%s: no schema definition", pair.name)
			continue
		}
		if pair.typ.NumField() != len(definition.FieldOrder) {
			t.Errorf("%s: %d fields, schema orders %d", pair.name, pair.typ.NumField(), len(definition.FieldOrder))
			continue
		}
		for i, wire := range definition.FieldOrder {
			field := pair.typ.Field(i)
			property := definition.Properties[wire]
			tag := strings.Split(field.Tag.Get("json"), ",")
			if tag[0] != wire {
				t.Errorf("%s field %d: json name %q, schema orders %q", pair.name, i, tag[0], wire)
			}
			omitempty := len(tag) > 1 && tag[1] == "omitempty"
			if omitempty != property.XOmitEmpty {
				t.Errorf("%s.%s: omitempty=%t, schema says %t", pair.name, wire, omitempty, property.XOmitEmpty)
			}
			if !abiShapeMatches(field.Type, property) {
				t.Errorf("%s.%s: Go type %s does not match the schema shape %+v", pair.name, wire, field.Type, property)
			}
		}
	}

	// Wire bounds: every host guardrail reads its value from the schema.
	limits := map[string]int64{
		"max_message_bytes":                 maxOutputBytes,
		"max_logs_per_call":                 maxLogsPerCall,
		"max_log_bytes":                     maxLogBytes,
		"max_metric_doc_bytes":              maxMetricDocBytes,
		"max_metric_name_bytes":             maxMetricNameBytes,
		"max_metric_names":                  maxPluginMetrics,
		"max_descriptor_tools":              maxDescriptorTools,
		"max_descriptor_panels":             maxDescriptorPanels,
		"max_descriptor_name_bytes":         maxDescriptorNameBytes,
		"max_panel_data_entries":            maxPanelDataEntries,
		"max_panel_data_key_bytes":          maxPanelDataKeyBytes,
		"max_panel_data_value_bytes":        maxPanelDataValueBytes,
		"max_fetch_url_bytes":               maxFetchURLBytes,
		"max_fetch_header_bytes":            maxFetchHeaderBytes,
		"max_fetch_header_entries":          maxFetchHeaderEntries,
		"max_fetch_credential_id_bytes":     maxFetchCredentialIDBytes,
		"max_fetch_credential_header_bytes": maxFetchCredentialHeaderBytes,
		"max_fetch_request_bytes":           maxFetchRequestBytes,
		"max_fetch_response_bytes":          maxFetchResponseBytes,
		"max_fetch_timeout_ms":              int64(maxFetchTimeout / time.Millisecond),
	}
	if len(limits) != len(schema.Limits) {
		t.Fatalf("schema declares %d limits, the host pins %d", len(schema.Limits), len(limits))
	}
	for name, value := range limits {
		if schema.Limits[name] != value {
			t.Errorf("%s: host = %d, schema = %d", name, value, schema.Limits[name])
		}
	}
}

func TestABIContractImportSurface(t *testing.T) {
	schema := loadABISchema(t)
	var names []string
	for _, imp := range schema.Imports {
		names = append(names, imp.Name)
	}
	r := newTestRuntime(t)

	// Two pins over one schema. The table is compared in schema order, which
	// pins the order the builder pairs with its closures. The instantiated
	// host module is compared by name set, which pins what a guest can
	// actually import: an Export call beside the table loop would be real
	// and invisible to the table comparison.
	host := hostImportNames()
	if strings.Join(names, ",") != strings.Join(host, ",") {
		t.Fatalf("schema imports = %v, the host exports %v", names, host)
	}
	var exported []string
	for name := range r.host.ExportedFunctionDefinitions() {
		exported = append(exported, name)
	}
	slices.Sort(names)
	slices.Sort(exported)
	if !slices.Equal(names, exported) {
		t.Fatalf("schema imports = %v, the instantiated host module exports %v", names, exported)
	}

	// A guest importing exactly the schema surface with the full capability
	// set must instantiate: names and (i32, i32) -> i32 signatures agree, so
	// the fixture load is the mechanical proof of the signatures.
	dir := t.TempDir()
	code := wasmfixture.ModuleWith(names, wasmfixture.HandleBody(), nil)
	writePlugin(t, dir, "fixture", code, PluginCapabilities)
	if err := r.LoadDir(context.Background(), dir); err != nil {
		t.Fatalf("guest importing the schema surface failed to load: %v", err)
	}

	// A retired import name must fail closed, not silently resolve.
	retiredDir := t.TempDir()
	retired := wasmfixture.ModuleWith([]string{"mv_read_record"}, wasmfixture.HandleBody(), nil)
	writePlugin(t, retiredDir, "retired", retired, []string{"read:records"})
	r2 := newTestRuntime(t)
	if err := r2.LoadDir(context.Background(), retiredDir); err == nil {
		t.Fatal("a guest importing the retired mv_read_record must not load")
	}

	var exports []string
	for _, export := range schema.Exports {
		exports = append(exports, export.Name)
	}
	if strings.Join(exports, ",") != "mv_init,mv_handle,mv_shutdown" {
		t.Fatalf("schema exports = %v, the host requires mv_init, mv_handle, mv_shutdown", exports)
	}
}

func TestABIContractEventEnvelope(t *testing.T) {
	schema := loadABISchema(t)
	dir := t.TempDir()
	code := wasmfixture.ModuleWith([]string{"mv_read_input"},
		wasmfixture.HandleBody(wasmfixture.CallImport(0, wasmfixture.GuestBufferOffset, 8192)), nil)
	writePlugin(t, dir, "fixture", code, []string{"read:records"})
	r := newTestRuntime(t)
	if err := r.LoadDir(context.Background(), dir); err != nil {
		t.Fatal(err)
	}
	r.PublishRecord(context.Background(), recordForTest())
	mem, ok := r.instances[0].module.Memory().Read(wasmfixture.GuestBufferOffset, 8192)
	if !ok {
		t.Fatal("guest memory unreadable")
	}
	raw := bytes.TrimRight(mem, "\x00")
	var event pluginEvent
	if err := json.Unmarshal(raw, &event); err != nil {
		t.Fatalf("emitted envelope does not decode: %v (%q)", err, raw)
	}
	if event.Type != schema.Events[0].Type || event.Seq == 0 || event.Record == nil {
		t.Fatalf("emitted event = %+v, schema declares %q with a record payload", event, schema.Events[0].Type)
	}

	// The emitted record carries exactly the schema's field vocabulary:
	// required fields present, no undeclared field.
	var envelope map[string]json.RawMessage
	if err := json.Unmarshal(raw, &envelope); err != nil {
		t.Fatal(err)
	}
	recordDef := schema.Definitions["Record"]
	var record map[string]json.RawMessage
	if err := json.Unmarshal(envelope["record"], &record); err != nil {
		t.Fatal(err)
	}
	for _, field := range recordDef.Required {
		if _, ok := record[field]; !ok {
			t.Errorf("emitted record omits required schema field %q", field)
		}
	}
	for field := range record {
		if _, ok := recordDef.Properties[field]; !ok {
			t.Errorf("emitted record carries undeclared field %q", field)
		}
	}
	for field := range envelope {
		if _, ok := schema.Definitions["Event"].Properties[field]; !ok {
			t.Errorf("emitted envelope carries undeclared field %q", field)
		}
	}
}
