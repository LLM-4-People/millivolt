package usagelimits

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"testing"

	v1 "github.com/LLM-4-People/millivolt/sdk/abi/v1"
	"github.com/LLM-4-People/millivolt/sdk/conformance"
	"github.com/LLM-4-People/millivolt/sdk/guest/go"
	"github.com/LLM-4-People/millivolt/sdk/mock"
)

func recordEvent(provider, model string, status int, errorType string, remaining int, cost float64) v1.Event {
	return v1.Event{
		Type: v1.EventRequestRecorded,
		Record: &v1.Record{
			ID:                 "req-" + model,
			Provider:           provider,
			Model:              model,
			Status:             status,
			ErrorType:          errorType,
			RateLimitRemaining: remaining,
			Cost:               cost,
			InputTokens:        100,
			OutputTokens:       20,
		},
	}
}

func allCapabilitiesHost() *mock.Host {
	return mock.New(v1.Capabilities...)
}

func runEvent(t *testing.T, p *Plugin, h *mock.Host, event v1.Event) {
	t.Helper()
	h.BeginCall()
	if _, err := guest.Run(p, h, event); err != nil {
		t.Fatal(err)
	}
}

func quotaBody(rolling, weekly, monthly string) string {
	return fmt.Sprintf(`{"usage":{"rolling":%s,"weekly":%s,"monthly":%s}}`, rolling, weekly, monthly)
}

func okWindow(percent float64, resetsAt string) string {
	return fmt.Sprintf(`{"status":"ok","percent":%g,"resetsAt":%q}`, percent, resetsAt)
}

func TestTracksOnlySelectedProvider(t *testing.T) {
	p := New("example.test")
	h := allCapabilitiesHost()
	p.SetHost(h)
	for _, event := range []v1.Event{
		recordEvent("example.test", "model-a", 200, "", 480, 0.001),
		recordEvent("example.test", "model-a", 429, "rate_limit", 120, 0.002),
		recordEvent("other.example", "foreign", 200, "", 99, 0.5),
	} {
		runEvent(t, p, h, event)
	}
	totals := p.Totals()
	if len(totals) != 1 {
		t.Fatalf("Totals() = %+v, want one model", totals)
	}
	sum := totals["model-a"]
	if sum.Requests != 2 || sum.RateLimited != 1 || sum.InputTokens != 200 || sum.LastRemaining != 120 {
		t.Fatalf("totals = %+v", sum)
	}
	if len(h.Metrics()) == 0 || len(h.Panels()) != 2 || len(h.Logs()) != 1 {
		t.Fatalf("metrics=%d panels=%d logs=%d", len(h.Metrics()), len(h.Panels()), len(h.Logs()))
	}
	if h.Panels()[1].ID != PanelID {
		t.Fatalf("panel = %+v", h.Panels()[1])
	}
	if denials := h.Denials(); len(denials) != 0 {
		t.Fatalf("unexpected denials: %v", denials)
	}
}

// TestUsesAllSixCapabilities proves the manifest declares exactly the six
// ABI v1 capabilities and the guest exercises each one: read:records through
// the delivered event, log and emit_metric and http:fetch through recorded
// host calls, declare_tool and declare_ui_panel through the output document.
func TestUsesAllSixCapabilities(t *testing.T) {
	declaration := readDeclaration(t)
	granted := append([]string(nil), declaration.Capabilities...)
	sort.Strings(granted)
	vocabulary := append([]string(nil), v1.Capabilities...)
	sort.Strings(vocabulary)
	if strings.Join(granted, ",") != strings.Join(vocabulary, ",") {
		t.Fatalf("plugin.json capabilities = %v, want the full six-capability vocabulary %v", granted, vocabulary)
	}

	p := New("example.test")
	h := allCapabilitiesHost()
	h.SetHTTPFetchResponse(&v1.HTTPFetchResponse{Status: 200, Body: quotaBody(
		okWindow(62, "2026-11-18T00:00:00Z"), okWindow(81, "2026-11-24T00:00:00Z"), okWindow(37, "2026-12-17T00:00:00Z"))})
	p.SetHost(h)
	runEvent(t, p, h, recordEvent("example.test", "model-a", 429, "rate_limit", 480, 0.001))

	calls := strings.Join(h.Calls(), ",")
	for _, name := range []string{"log", "emit_metric", "http_fetch", "write_output"} {
		if !strings.Contains(calls, name) {
			t.Fatalf("host calls %q missing %s", calls, name)
		}
	}
	if denials := h.Denials(); len(denials) != 0 {
		t.Fatalf("unexpected denials: %v", denials)
	}
	// read:records is exercised by the delivered event reaching the totals.
	if len(p.Totals()) != 1 {
		t.Fatal("the delivered record was not counted")
	}
	tools := h.Tools()
	if len(tools) == 0 || tools[0].Name != ToolName || tools[0].Capability != capabilityRecord {
		t.Fatalf("tools = %+v", tools)
	}
	panels := h.Panels()
	if len(panels) != 1 || panels[0].ID != PanelID {
		t.Fatalf("panels = %+v", panels)
	}
	for _, key := range []string{"provider", "requests", "models", "input_tokens", "output_tokens",
		"cost", "rate_limited", "remaining", "plugin_version", "quota_status",
		"rolling_percent", "rolling_left", "weekly_percent", "weekly_left", "monthly_percent", "monthly_left"} {
		if _, ok := panels[0].Data[key]; !ok {
			t.Fatalf("panel data missing %q: %+v", key, panels[0].Data)
		}
	}
}

func TestQuotaPanelFromHTTPFetch(t *testing.T) {
	p := New("example.test")
	h := allCapabilitiesHost()
	h.SetHTTPFetchResponse(&v1.HTTPFetchResponse{Status: 200, Body: quotaBody(
		okWindow(62, "2026-11-18T00:00:00Z"), okWindow(81, "2026-11-24T00:00:00Z"), okWindow(37, "2026-12-17T00:00:00Z"))})
	p.SetHost(h)
	runEvent(t, p, h, recordEvent("example.test", "model-a", 200, "", 480, 0.001))

	req, ok := h.LastHTTPRequest()
	if !ok || req.URL != quotaURL || req.CredentialID != quotaCredentialID || req.CredentialHeader != quotaCredentialHeader {
		t.Fatalf("fetch request = %+v ok=%t", req, ok)
	}
	if req.TimeoutMs == nil || *req.TimeoutMs != 1500 || req.MaxResponseBytes == nil || *req.MaxResponseBytes != v1.MaxFetchResponseBytes {
		t.Fatalf("fetch bounds = %+v", req)
	}
	data := h.Panels()[0].Data
	if data["quota_status"] != "ok" {
		t.Fatalf("quota data = %+v", data)
	}
	// Structured numeric fields carry the guest's own left value, and the
	// quota facts publish exactly once: no display row repeats them (B9).
	if data["rolling_percent"] != "62" || data["rolling_left"] != "38" ||
		data["weekly_left"] != "19" || data["monthly_left"] != "63" {
		t.Fatalf("numeric quota fields = %+v", data)
	}
	for _, key := range []string{"rolling", "weekly", "monthly"} {
		if _, ok := data[key]; ok {
			t.Fatalf("duplicate quota display row %q still emitted: %+v", key, data)
		}
	}
}

// TestQuotaFetchFailureModes covers improper usage: every fetch failure
// class must degrade to an honest unavailable panel, never a guest error
// and never a fabricated quota.
func TestQuotaFetchFailureModes(t *testing.T) {
	validBody := quotaBody(okWindow(62, ""), okWindow(81, ""), okWindow(37, ""))
	cases := []struct {
		name     string
		fetchCap bool
		response *v1.HTTPFetchResponse
	}{
		{"capability_denied", false, nil},
		{"transport_error", true, &v1.HTTPFetchResponse{Error: "fetch transport failed"}},
		{"allowlist_refused", true, &v1.HTTPFetchResponse{Error: "fetch host is not allowlisted"}},
		{"timeout", true, &v1.HTTPFetchResponse{Error: "fetch timed out"}},
		{"non_200", true, &v1.HTTPFetchResponse{Status: 500, Body: validBody}},
		{"redirect_status", true, &v1.HTTPFetchResponse{Status: 302, Body: validBody}},
		{"malformed_json", true, &v1.HTTPFetchResponse{Status: 200, Body: "{not json"}},
		{"over_cap_body", true, &v1.HTTPFetchResponse{Status: 200, Error: "fetch body exceeds host cap"}},
		{"empty_usage", true, &v1.HTTPFetchResponse{Status: 200, Body: `{"usage":{}}`}},
		{"wrong_shape", true, &v1.HTTPFetchResponse{Status: 200, Body: `{"limits":[1,2,3]}`}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			capabilities := []string{"log", "emit_metric", "read:records", "declare_tool", "declare_ui_panel"}
			if tc.fetchCap {
				capabilities = append(capabilities, "http:fetch")
			}
			h := mock.New(capabilities...)
			if tc.response != nil {
				h.SetHTTPFetchResponse(tc.response)
			}
			p := New("example.test")
			p.SetHost(h)
			runEvent(t, p, h, recordEvent("example.test", "model-a", 200, "", 480, 0.001))
			data := h.Panels()[0].Data
			if data["quota_status"] != "unavailable" {
				t.Fatalf("quota_status = %q, want unavailable", data["quota_status"])
			}
			for _, key := range []string{"rolling", "weekly", "monthly",
				"rolling_percent", "rolling_left", "weekly_percent", "weekly_left", "monthly_percent", "monthly_left"} {
				if _, ok := data[key]; ok {
					t.Fatalf("unavailable quota emitted %q: %+v", key, data)
				}
			}
			if !tc.fetchCap {
				if denials := h.Denials(); len(denials) == 0 {
					t.Fatal("the denied fetch must be recorded")
				}
			}
		})
	}
}

// TestQuotaWindowBoundaries pins the meter semantics at and beyond the
// window edges through the structured fields, including unknown statuses
// and a malformed reset timestamp on the wire (ignored, never fatal). The
// emission clamps percent to [0,100] and derives left from the clamped
// value, so an exhausted window reads as 100% used / 0% left instead of
// rendering "unavailable" in the UI range gate (R2-C6).
func TestQuotaWindowBoundaries(t *testing.T) {
	cases := []struct {
		name        string
		window      string
		wantPercent string
		wantLeft    string
	}{
		{"at_limit", `{"status":"ok","percent":100,"resetsAt":"2026-11-18T00:00:00Z"}`, "100", "0"},
		{"over_limit", `{"status":"ok","percent":130,"resetsAt":"2026-11-18T00:00:00Z"}`, "100", "0"},
		{"under_zero", `{"status":"ok","percent":-5,"resetsAt":"2026-11-18T00:00:00Z"}`, "0", "100"},
		{"status_limited", `{"status":"limited","percent":5,"resetsAt":"2026-11-18T00:00:00Z"}`, "5", "95"},
		{"fractional", `{"status":"ok","percent":62.5,"resetsAt":"2026-11-18T00:00:00Z"}`, "62.5", "37.5"},
		{"bad_resets", `{"status":"ok","percent":10,"resetsAt":"not-a-date"}`, "10", "90"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h := allCapabilitiesHost()
			h.SetHTTPFetchResponse(&v1.HTTPFetchResponse{Status: 200, Body: quotaBody(tc.window, okWindow(0, ""), okWindow(0, ""))})
			p := New("example.test")
			p.SetHost(h)
			runEvent(t, p, h, recordEvent("example.test", "model-a", 200, "", 0, 0))
			data := h.Panels()[0].Data
			if data["rolling_percent"] != tc.wantPercent || data["rolling_left"] != tc.wantLeft {
				t.Fatalf("rolling = %q/%q, want percent %q left %q",
					data["rolling_percent"], data["rolling_left"], tc.wantPercent, tc.wantLeft)
			}
		})
	}
	// An unknown window status drops the meter instead of fabricating one.
	h := allCapabilitiesHost()
	h.SetHTTPFetchResponse(&v1.HTTPFetchResponse{Status: 200, Body: quotaBody(
		`{"status":"weird","percent":50}`, okWindow(10, ""), okWindow(10, ""))})
	p := New("example.test")
	p.SetHost(h)
	runEvent(t, p, h, recordEvent("example.test", "model-a", 200, "", 0, 0))
	data := h.Panels()[0].Data
	if _, ok := data["rolling_percent"]; ok {
		t.Fatalf("unknown status fabricated a rolling meter: %+v", data)
	}
	if data["weekly_percent"] != "10" {
		t.Fatalf("the valid windows must survive the dropped one: %+v", data)
	}
}

// TestQuotaWindowVocabularyMatchesUI is the B9 single-source pin: the demo's
// structured window names must equal the UI's PLUG_QUOTA_WINDOWS vocabulary
// read from the canonical plugins.js owner, so a window added or renamed on
// either side reddens instead of silently rendering as plain text.
func TestQuotaWindowVocabularyMatchesUI(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("..", "..", "internal", "web", "static", "js", "plugins.js"))
	if err != nil {
		t.Fatal(err)
	}
	match := regexp.MustCompile(`PLUG_QUOTA_WINDOWS\s*=\s*\[([^\]]*)\]`).FindSubmatch(raw)
	if match == nil {
		t.Fatal("PLUG_QUOTA_WINDOWS vocabulary not found in plugins.js")
	}
	uiWindows := map[string]bool{}
	for _, name := range regexp.MustCompile(`'([^']+)'`).FindAllStringSubmatch(string(match[1]), -1) {
		uiWindows[name[1]] = true
	}
	demoWindows := map[string]bool{}
	for name := range (quotaSnapshot{}).meters() {
		demoWindows[name] = true
	}
	if len(uiWindows) == 0 || len(demoWindows) != len(uiWindows) {
		t.Fatalf("quota vocabulary drift: demo %v, UI %v", demoWindows, uiWindows)
	}
	for name := range demoWindows {
		if !uiWindows[name] {
			t.Fatalf("demo window %q absent from the UI vocabulary %v", name, uiWindows)
		}
	}
}

func TestModelOverflowAndBoundedPanel(t *testing.T) {
	p := New("*")
	h := allCapabilitiesHost()
	p.SetHost(h)
	for i := 0; i < maxModels+6; i++ {
		runEvent(t, p, h, recordEvent("example.test", fmt.Sprintf("model-%03d", i), 200, "", 0, 0))
	}
	totals := p.Totals()
	if len(totals) != maxModels+1 {
		t.Fatalf("totals = %d models, want %d plus the overflow bucket", len(totals), maxModels)
	}
	if _, ok := totals[overflowModel]; !ok {
		t.Fatal("overflow bucket missing")
	}
	data := h.Panels()[len(h.Panels())-1].Data
	if len(data) > v1.MaxPanelDataEntries {
		t.Fatalf("panel data has %d entries, cap %d", len(data), v1.MaxPanelDataEntries)
	}
	if len(data["model_list"]) > v1.MaxPanelDataValueBytes || !strings.Contains(data["model_list"], "+") {
		t.Fatalf("model_list = %q, want a bounded compact list", data["model_list"])
	}
	for key, value := range data {
		if len(key) > v1.MaxPanelDataKeyBytes || len(value) > v1.MaxPanelDataValueBytes {
			t.Fatalf("panel entry %q out of bounds (%d bytes)", key, len(value))
		}
	}
	if denials := h.Denials(); len(denials) != 0 {
		t.Fatalf("unexpected denials: %v", denials)
	}
}

func TestLongAndHostileValuesBounded(t *testing.T) {
	p := New("example.test")
	h := allCapabilitiesHost()
	p.SetHost(h)
	longModel := strings.Repeat("m", v1.MaxPanelDataValueBytes+50)
	runEvent(t, p, h, recordEvent("example.test", longModel, 429, "rate_limit", 0, 0))
	data := h.Panels()[0].Data
	if len(data["last_model"]) > v1.MaxPanelDataValueBytes {
		t.Fatalf("last_model = %d bytes, cap %d", len(data["last_model"]), v1.MaxPanelDataValueBytes)
	}
	for _, line := range h.Logs() {
		if strings.ContainsAny(line, "\r\n") || len(line) > v1.MaxLogBytes {
			t.Fatalf("log line violates the raw-line contract: %q", line)
		}
	}
	if denials := h.Denials(); len(denials) != 0 {
		t.Fatalf("unexpected denials: %v", denials)
	}
}

func TestNilRecordAndUnknownEventTolerated(t *testing.T) {
	p := New("example.test")
	h := allCapabilitiesHost()
	p.SetHost(h)
	runEvent(t, p, h, v1.Event{Type: v1.EventRequestRecorded})
	runEvent(t, p, h, v1.Event{Type: "probe.unknown"})
	if len(p.Totals()) != 0 {
		t.Fatal("nothing should be counted")
	}
	if denials := h.Denials(); len(denials) != 0 {
		t.Fatalf("unexpected denials: %v", denials)
	}
}

func TestPluginVersionReported(t *testing.T) {
	p := New("example.test")
	h := allCapabilitiesHost()
	p.SetHost(h)
	runEvent(t, p, h, recordEvent("example.test", "model-a", 200, "", 0, 0))
	if data := h.Panels()[0].Data; data["plugin_version"] != PluginVersion {
		t.Fatalf("plugin_version = %q, want the stamped variable %q", data["plugin_version"], PluginVersion)
	}
}

func TestPassesSharedConformance(t *testing.T) {
	failures := conformance.Run(func(h guest.Host) guest.Guest {
		p := New("*")
		p.SetHost(h)
		return p
	})
	for _, failure := range failures {
		t.Errorf("%s: %s", failure.Case, failure.Detail)
	}
}

// readDeclaration loads the tracked plugin.json, the producer's source
// declaration, so tests pin the shipped manifest inputs.
func readDeclaration(t *testing.T) struct {
	ID           string   `json:"id"`
	Version      string   `json:"version"`
	License      string   `json:"license"`
	Capabilities []string `json:"capabilities"`
	Main         string   `json:"main"`
} {
	t.Helper()
	raw, err := os.ReadFile("plugin.json")
	if err != nil {
		t.Fatal(err)
	}
	var declaration struct {
		ID           string   `json:"id"`
		Version      string   `json:"version"`
		License      string   `json:"license"`
		Capabilities []string `json:"capabilities"`
		Main         string   `json:"main"`
	}
	if err := json.Unmarshal(raw, &declaration); err != nil {
		t.Fatal(err)
	}
	if declaration.ID != PanelID {
		t.Fatalf("plugin.json id = %q, want %q", declaration.ID, PanelID)
	}
	if _, err := os.Stat(declaration.Main); err != nil {
		t.Fatalf("plugin.json main package %q: %v", declaration.Main, err)
	}
	return declaration
}
