package dashboardfocus

import (
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"testing"

	v1 "github.com/LLM-4-People/millivolt/sdk/abi/v1"
	"github.com/LLM-4-People/millivolt/sdk/conformance"
	"github.com/LLM-4-People/millivolt/sdk/guest/go"
	"github.com/LLM-4-People/millivolt/sdk/mock"
)

func recordEvent(provider, model, client string, status int, input, output int64, cost float64, durationMs int64) v1.Event {
	return v1.Event{
		Type: v1.EventRequestRecorded,
		Record: &v1.Record{
			ID:           "req-" + model,
			Provider:     provider,
			Model:        model,
			Client:       client,
			Status:       status,
			InputTokens:  input,
			OutputTokens: output,
			Cost:         cost,
			DurationMs:   durationMs,
		},
	}
}

func runEvent(t *testing.T, p *Plugin, h *mock.Host, event v1.Event) {
	t.Helper()
	h.BeginCall()
	if _, err := guest.Run(p, h, event); err != nil {
		t.Fatal(err)
	}
}

func TestFocusPublishesVisualControlDeck(t *testing.T) {
	p := New()
	h := mock.New(v1.Capabilities...)
	p.SetHost(h)
	events := []v1.Event{
		recordEvent("example.test", "model-a", "client-a", 200, 20, 1, 0.1, 1000),
		recordEvent("example.test", "model-a", "client-a", 429, 4, 0, 0.2, 2000),
	}
	const wantPanels = 8
	for _, event := range events {
		runEvent(t, p, h, event)
	}
	panels := h.Panels()
	if len(panels) != len(events)*wantPanels {
		t.Fatalf("declared panels = %d, want %d", len(panels), len(events)*wantPanels)
	}
	last := panels[len(panels)-wantPanels:]
	if last[0].ID != PanelID {
		t.Fatalf("first panel = %q, want %q", last[0].ID, PanelID)
	}
	data := last[0].Data
	want := map[string]string{
		"view": "focus", "input_tokens": "24", "output_tokens": "1",
		"last_model": "model-a", "cost": "0.300000", "rate_limited": "1",
		"top_client": "client-a:2", "throughput_spark": "▁",
	}
	for key, value := range want {
		if data[key] != value {
			t.Errorf("%s = %q, want %q", key, data[key], value)
		}
	}
	if !strings.Contains(data["requests"], "2 ") || !strings.Contains(data["requests"], "▰") {
		t.Errorf("requests meter = %q", data["requests"])
	}
	if !strings.Contains(data["errors"], "1 ") || !strings.Contains(data["errors"], "▱") {
		t.Errorf("error meter = %q", data["errors"])
	}
	if !strings.Contains(data["note"], "▰ REQ 2") {
		t.Errorf("visual note = %q", data["note"])
	}
	ids := map[string]bool{}
	for _, panel := range last {
		ids[panel.ID] = true
		if !strings.ContainsAny(panel.Title, "▰◉") {
			t.Errorf("panel %q title is not visual: %q", panel.ID, panel.Title)
		}
	}
	for _, id := range []string{PanelID, "visual-traffic", "visual-health", "visual-tokens", "visual-models", "visual-clients", "visual-rate", "visual-quota"} {
		if !ids[id] {
			t.Errorf("missing visual panel %q", id)
		}
	}
	metrics := h.Metrics()
	if len(metrics) != 1 || metrics[0].Name != "dashboard_focus_panels" || metrics[0].Value != wantPanels {
		t.Fatalf("metrics = %+v", metrics)
	}
	if denials := h.Denials(); len(denials) != 0 {
		t.Fatalf("unexpected denials: %v", denials)
	}
}

// TestCompositionIsGeneric pins the design decision: the focus demo never
// names another plugin. Composing installed panels into the focus view is
// core-owned, so no hardcoded demo id may reappear in any descriptor.
func TestCompositionIsGeneric(t *testing.T) {
	p := New()
	h := mock.New(v1.Capabilities...)
	p.SetHost(h)
	runEvent(t, p, h, recordEvent("example.test", "model-a", "client-a", 200, 20, 1, 0.1, 1000))
	for _, panel := range h.Panels() {
		if strings.Contains(panel.Title, "opencode") {
			t.Errorf("panel %q title names another plugin: %q", panel.ID, panel.Title)
		}
		for key, value := range panel.Data {
			if key == "include_plugin" || key == "include_panel" {
				t.Errorf("panel %q carries a hardcoded composition key %q", panel.ID, key)
			}
			if strings.Contains(value, "opencode-usage-limits") {
				t.Errorf("panel %q data %q names another plugin: %q", panel.ID, key, value)
			}
		}
	}
	if !strings.Contains(h.Panels()[0].Data["note"], "composed by core") {
		t.Fatalf("layout note must describe generic core composition: %q", h.Panels()[0].Data["note"])
	}
}

// TestImproperUsage covers the tolerance and bound contracts: absent
// records, unknown events, denied capabilities and hostile label sizes.
func TestImproperUsage(t *testing.T) {
	t.Run("nil_record", func(t *testing.T) {
		p := New()
		h := mock.New(v1.Capabilities...)
		p.SetHost(h)
		runEvent(t, p, h, v1.Event{Type: v1.EventRequestRecorded})
		if len(h.Panels()) != 8 {
			t.Fatalf("panels = %d, want the snapshot even without a record", len(h.Panels()))
		}
	})
	t.Run("unknown_event", func(t *testing.T) {
		p := New()
		h := mock.New(v1.Capabilities...)
		p.SetHost(h)
		runEvent(t, p, h, v1.Event{Type: "probe.unknown"})
		if len(h.Outputs()) != 1 || len(h.Outputs()[0].Panels) != 0 {
			t.Fatalf("outputs = %+v, want one empty declaration", h.Outputs())
		}
	})
	t.Run("denied_host", func(t *testing.T) {
		p := New()
		h := mock.New()
		p.SetHost(h)
		runEvent(t, p, h, recordEvent("example.test", "model-a", "client-a", 200, 20, 1, 0.1, 1000))
		if len(h.Denials()) == 0 {
			t.Fatal("the denying host must record refusals")
		}
	})
	t.Run("hostile_labels", func(t *testing.T) {
		p := New()
		h := mock.New(v1.Capabilities...)
		p.SetHost(h)
		long := strings.Repeat("x", v1.MaxPanelDataValueBytes+80)
		runEvent(t, p, h, recordEvent(long, long, long, 200, 20, 1, 0.1, 1000))
		runEvent(t, p, h, recordEvent("example.test", "model\r\ninjected", "client-a", 429, 4, 0, 0.2, 2000))
		for _, panel := range h.Panels() {
			if len(panel.Title) > v1.MaxDescriptorNameBytes {
				t.Fatalf("panel %q title = %d bytes, cap %d", panel.ID, len(panel.Title), v1.MaxDescriptorNameBytes)
			}
			for key, value := range panel.Data {
				if len(key) > v1.MaxPanelDataKeyBytes || len(value) > v1.MaxPanelDataValueBytes {
					t.Fatalf("panel %q entry %q out of bounds (%d bytes)", panel.ID, key, len(value))
				}
			}
		}
		for _, line := range h.Logs() {
			if strings.ContainsAny(line, "\r\n") {
				t.Fatalf("log line carries control characters: %q", line)
			}
		}
		if denials := h.Denials(); len(denials) != 0 {
			t.Fatalf("unexpected denials: %v", denials)
		}
	})
}

func TestManyRecordsStayBounded(t *testing.T) {
	p := New()
	h := mock.New(v1.Capabilities...)
	p.SetHost(h)
	for i := 0; i < 100; i++ {
		runEvent(t, p, h, recordEvent(fmt.Sprintf("provider-%d", i%7), fmt.Sprintf("model-%03d", i),
			fmt.Sprintf("client-%d", i%5), 200+i%3*100, int64(i), int64(i%4), float64(i)/1000, int64(100+i)))
	}
	for _, out := range h.Outputs() {
		if err := guest.ValidateOutput(&out); err != nil {
			t.Fatalf("output violates bounds: %v", err)
		}
	}
	data := h.Panels()[len(h.Panels())-8].Data
	if !strings.Contains(data["model_list"], "+") {
		t.Fatalf("model_list must stay compact: %q", data["model_list"])
	}
	if denials := h.Denials(); len(denials) != 0 {
		t.Fatalf("unexpected denials: %v", denials)
	}
}

func TestPassesSharedConformance(t *testing.T) {
	failures := conformance.Run(func(h guest.Host) guest.Guest {
		p := New()
		p.SetHost(h)
		return p
	})
	for _, failure := range failures {
		t.Errorf("%s: %s", failure.Case, failure.Detail)
	}
}

// TestDeclaration pins the shipped manifest inputs: the focus demo observes
// and declares panels only, so it requests neither fetch nor tool rights.
func TestDeclaration(t *testing.T) {
	raw, err := os.ReadFile("plugin.json")
	if err != nil {
		t.Fatal(err)
	}
	var declaration struct {
		ID           string   `json:"id"`
		Version      string   `json:"version"`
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
	for _, capability := range declaration.Capabilities {
		found := false
		for _, known := range v1.Capabilities {
			if capability == known {
				found = true
			}
		}
		if !found {
			t.Fatalf("unknown capability %q", capability)
		}
		if capability == "http:fetch" || capability == "declare_tool" {
			t.Fatalf("the focus demo declares no tools and fetches nothing, but requests %q", capability)
		}
	}
}
