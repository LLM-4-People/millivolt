package mock

import (
	"encoding/json"
	"math"
	"os"
	"strings"
	"testing"
	"unicode"

	v1 "github.com/LLM-4-People/millivolt/sdk/abi/v1"
	"github.com/LLM-4-People/millivolt/sdk/guest/go"
)

func TestCapabilityDenialsAreRecorded(t *testing.T) {
	h := New()
	if h.Log("line") || h.EmitMetric("name", 1) {
		t.Fatal("an ungranted capability must be denied")
	}
	if _, ok := h.HTTPFetch(v1.HTTPFetchRequest{URL: "https://example.test/"}); ok {
		t.Fatal("fetch must be denied without http:fetch")
	}
	if h.WriteOutput(v1.Output{}) {
		t.Fatal("output must be denied without declaration capabilities")
	}
	if denials := h.Denials(); len(denials) != 4 {
		t.Fatalf("denials = %v, want four recorded refusals", denials)
	}
	if calls := h.Calls(); len(calls) != 4 {
		t.Fatalf("calls = %v, want every attempt recorded", calls)
	}
}

// loadLogRefusalVectors reads the shared Log-line refusal table generated
// beside the schema. The core host's test reads the same file.
func loadLogRefusalVectors(t *testing.T) (refused, clean []string) {
	t.Helper()
	raw, err := os.ReadFile("../abi/v1/log_refusal_vectors.json")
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

func TestLogBounds(t *testing.T) {
	h := New("log")
	long := strings.Repeat("x", v1.MaxLogBytes+1)
	refused, clean := loadLogRefusalVectors(t)
	type logCase struct {
		name string
		line string
		want bool
	}
	cases := []logCase{
		// The empty line and the byte cap are the mock's own bounds; the
		// invalid UTF-8 line cannot be spelled in the JSON vector table.
		{"empty", "", false},
		{"over_cap", long, false},
		{"invalid_utf8", string([]byte{0xff, 0xfe}), false},
	}
	for _, line := range refused {
		cases = append(cases, logCase{"refused: " + line, line, false})
	}
	for _, line := range clean {
		cases = append(cases, logCase{"clean: " + line, line, true})
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h.BeginCall()
			if got := h.Log(tc.line); got != tc.want {
				t.Fatalf("Log(%q) = %t, want %t", tc.line, got, tc.want)
			}
		})
	}
	h.BeginCall()
	for i := 0; i < v1.MaxLogsPerCall; i++ {
		if !h.Log("line") {
			t.Fatalf("log %d denied inside the per-call budget", i)
		}
	}
	if h.Log("one too many") {
		t.Fatal("the per-call log budget must be enforced")
	}
	h.BeginCall()
	if !h.Log("fresh call") {
		t.Fatal("BeginCall must reset the per-call budget")
	}
}

func TestMetricBounds(t *testing.T) {
	h := New("emit_metric")
	if h.EmitMetric("", 1) || h.EmitMetric(strings.Repeat("n", v1.MaxMetricNameBytes+1), 1) ||
		h.EmitMetric("nan", math.NaN()) || h.EmitMetric("inf", math.Inf(1)) {
		t.Fatal("invalid observations must be denied")
	}
	for i := 0; i < v1.MaxMetricNames; i++ {
		if !h.EmitMetric(string(rune('a'+i%26))+strings.Repeat("x", i/26), float64(i)) {
			t.Fatalf("metric %d denied inside the name budget", i)
		}
	}
	if h.EmitMetric("one.name.too.many", 1) {
		t.Fatal("the distinct-name budget must be enforced")
	}
	if !h.EmitMetric("a", 99) {
		t.Fatal("updating a known name must stay allowed")
	}
	metrics := h.Metrics()
	for _, observation := range metrics {
		if observation.Name == "a" && observation.Value != 99 {
			t.Fatalf("latest value per name = %+v, want 99", observation)
		}
	}
	if len(metrics) != v1.MaxMetricNames {
		t.Fatalf("retained %d names, want %d", len(metrics), v1.MaxMetricNames)
	}
}

func TestFetchBoundsAndRecording(t *testing.T) {
	h := New("http:fetch")
	zero, overCap, overTimeout := 0, v1.MaxFetchResponseBytes+1, v1.MaxFetchTimeoutMs+1
	cases := []struct {
		name string
		req  v1.HTTPFetchRequest
		want bool
	}{
		{"plain", v1.HTTPFetchRequest{URL: "https://example.test/"}, true},
		{"empty_url", v1.HTTPFetchRequest{}, false},
		{"long_url", v1.HTTPFetchRequest{URL: "https://example.test/" + strings.Repeat("x", v1.MaxFetchURLBytes)}, false},
		{"post", v1.HTTPFetchRequest{URL: "https://example.test/", Method: "POST"}, false},
		{"zero_timeout", v1.HTTPFetchRequest{URL: "https://example.test/", TimeoutMs: &zero}, false},
		{"over_timeout", v1.HTTPFetchRequest{URL: "https://example.test/", TimeoutMs: &overTimeout}, false},
		{"over_cap", v1.HTTPFetchRequest{URL: "https://example.test/", MaxResponseBytes: &overCap}, false},
		{"bad_header", v1.HTTPFetchRequest{URL: "https://example.test/", Headers: map[string]string{"Bad:Name": "v"}}, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if _, ok := h.HTTPFetch(tc.req); ok != tc.want {
				t.Fatalf("HTTPFetch(%+v) ok=%t, want %t", tc.req, ok, tc.want)
			}
		})
	}
	h.SetHTTPFetchResponse(&v1.HTTPFetchResponse{Status: 200, Body: `{"ok":true}`})
	resp, ok := h.HTTPFetch(v1.HTTPFetchRequest{URL: "https://example.test/usage"})
	if !ok || resp.Status != 200 || resp.Body != `{"ok":true}` {
		t.Fatalf("canned response = %+v ok=%t", resp, ok)
	}
	last, ok := h.LastHTTPRequest()
	if !ok || last.URL != "https://example.test/usage" {
		t.Fatalf("last request = %+v ok=%t", last, ok)
	}
}

func TestOutputCapabilitySplit(t *testing.T) {
	panelsOnly := New("declare_ui_panel")
	if panelsOnly.WriteOutput(v1.Output{Tools: []v1.ToolDescriptor{{Name: "tool"}}}) {
		t.Fatal("tools must be denied without declare_tool")
	}
	if !panelsOnly.WriteOutput(v1.Output{Panels: []v1.UIPanel{{ID: "panel"}}}) {
		t.Fatal("panels must be accepted with declare_ui_panel")
	}
	toolsOnly := New("declare_tool")
	if toolsOnly.WriteOutput(v1.Output{Panels: []v1.UIPanel{{ID: "panel"}}}) {
		t.Fatal("panels must be denied without declare_ui_panel")
	}
	if !toolsOnly.WriteOutput(v1.Output{Tools: []v1.ToolDescriptor{{Name: "tool"}}}) {
		t.Fatal("tools must be accepted with declare_tool")
	}
	overCap := New("declare_ui_panel")
	data := map[string]string{}
	for i := 0; i <= v1.MaxPanelDataEntries; i++ {
		data[string(rune('a'+i))] = "v"
	}
	if overCap.WriteOutput(v1.Output{Panels: []v1.UIPanel{{ID: "panel", Data: data}}}) {
		t.Fatal("an over-cap panel must be refused whole")
	}
	if len(overCap.Outputs()) != 0 {
		t.Fatal("a refused output must not be recorded")
	}
}

// TestCleanLogLineParity pins the guest-side sanitizer against the host
// refusal set (B8 + F2): for every line the shared refusal table refuses,
// the sanitized line is accepted, so a guest using guest.CleanLogLine cannot
// produce a line the real host would deny. The table is generated beside
// the schema, so a new refused shape is fed to this parity check without a
// hand-copied row (R10-C6).
func TestCleanLogLineParity(t *testing.T) {
	h := New("log")
	for i := 0; i < len(guestControlBytes); i++ {
		b := guestControlBytes[i]
		line := guest.CleanLogLine("x" + string(rune(b)) + "y")
		if !h.Log(line) {
			t.Fatalf("sanitized line for control %#x was refused: %q", b, line)
		}
	}
	refused, clean := loadLogRefusalVectors(t)
	for _, vector := range refused {
		line := guest.CleanLogLine(vector)
		if strings.ContainsFunc(line, func(r rune) bool {
			return r < 0x20 || r == 0x7f || unicode.Is(unicode.Cf, r)
		}) {
			t.Errorf("sanitized refused vector still carries a refused rune: %q -> %q", vector, line)
		}
		if !h.Log(line) {
			t.Errorf("sanitized refused vector was still refused: %q -> %q", vector, line)
		}
	}
	for _, vector := range clean {
		if line := guest.CleanLogLine(vector); line != vector {
			t.Errorf("sanitized clean vector changed: %q -> %q", vector, line)
		}
	}
}
