package guest

import (
	"strings"
	"testing"
	"unicode"
	"unicode/utf8"

	v1 "github.com/LLM-4-People/millivolt/sdk/abi/v1"
)

type stubGuest struct {
	out *v1.Output
	err error
}

func (g stubGuest) Init() error                         { return nil }
func (g stubGuest) Shutdown() error                     { return nil }
func (g stubGuest) Handle(v1.Event) (*v1.Output, error) { return g.out, g.err }

type recordingHost struct {
	written []v1.Output
}

func (h *recordingHost) Log(string) bool                 { return true }
func (h *recordingHost) EmitMetric(string, float64) bool { return true }
func (h *recordingHost) HTTPFetch(v1.HTTPFetchRequest) (*v1.HTTPFetchResponse, bool) {
	return nil, false
}
func (h *recordingHost) WriteOutput(doc v1.Output) bool {
	h.written = append(h.written, doc)
	return true
}

func TestRunWritesValidatedOutput(t *testing.T) {
	out := &v1.Output{Panels: []v1.UIPanel{{ID: "panel", Title: "Panel"}}}
	h := &recordingHost{}
	got, err := Run(stubGuest{out: out}, h, v1.Event{Type: v1.EventRequestRecorded})
	if err != nil || got != out || len(h.written) != 1 {
		t.Fatalf("Run = %+v err=%v written=%d", got, err, len(h.written))
	}
}

func TestRunRejectsInvalidGuestResults(t *testing.T) {
	h := &recordingHost{}
	if _, err := Run(nil, h, v1.Event{}); err == nil {
		t.Fatal("nil guest must be refused")
	}
	if _, err := Run(stubGuest{}, nil, v1.Event{}); err == nil {
		t.Fatal("nil host must be refused")
	}
	if _, err := Run(stubGuest{out: nil}, h, v1.Event{}); err == nil {
		t.Fatal("nil output must be refused")
	}
	overCap := &v1.Output{Panels: make([]v1.UIPanel, v1.MaxDescriptorPanels+1)}
	for i := range overCap.Panels {
		overCap.Panels[i] = v1.UIPanel{ID: "panel"}
	}
	if _, err := Run(stubGuest{out: overCap}, h, v1.Event{}); err == nil {
		t.Fatal("over-cap output must be refused before any write")
	}
	if len(h.written) != 0 {
		t.Fatal("a refused output must not reach the host")
	}
}

func TestValidateOutputBounds(t *testing.T) {
	longName := strings.Repeat("x", v1.MaxDescriptorNameBytes+1)
	longValue := strings.Repeat("v", v1.MaxPanelDataValueBytes+1)
	longKey := strings.Repeat("k", v1.MaxPanelDataKeyBytes+1)
	cases := []struct {
		name string
		out  v1.Output
		want bool
	}{
		{"empty", v1.Output{}, true},
		{"tool", v1.Output{Tools: []v1.ToolDescriptor{{Name: "tool"}}}, true},
		{"tool_no_name", v1.Output{Tools: []v1.ToolDescriptor{{}}}, false},
		{"tool_long_name", v1.Output{Tools: []v1.ToolDescriptor{{Name: longName}}}, false},
		{"tool_long_description", v1.Output{Tools: []v1.ToolDescriptor{{Name: "tool", Description: longName}}}, false},
		{"panel", v1.Output{Panels: []v1.UIPanel{{ID: "panel"}}}, true},
		{"panel_no_id", v1.Output{Panels: []v1.UIPanel{{}}}, false},
		{"panel_long_title", v1.Output{Panels: []v1.UIPanel{{ID: "panel", Title: longName}}}, false},
		{"panel_long_value", v1.Output{Panels: []v1.UIPanel{{ID: "panel", Data: map[string]string{"k": longValue}}}}, false},
		{"panel_long_key", v1.Output{Panels: []v1.UIPanel{{ID: "panel", Data: map[string]string{longKey: "v"}}}}, false},
		{"panel_empty_key", v1.Output{Panels: []v1.UIPanel{{ID: "panel", Data: map[string]string{"": "v"}}}}, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := ValidateOutput(&tc.out)
			if (err == nil) != tc.want {
				t.Fatalf("ValidateOutput err=%v, want valid=%t", err, tc.want)
			}
		})
	}
	data := map[string]string{}
	for i := 0; i <= v1.MaxPanelDataEntries; i++ {
		data[string(rune('a'+i))] = "v"
	}
	if err := ValidateOutput(&v1.Output{Panels: []v1.UIPanel{{ID: "panel", Data: data}}}); err == nil {
		t.Fatal("over-cap panel data must be refused")
	}
}

func TestBoundText(t *testing.T) {
	if got := BoundText("short", 10); got != "short" {
		t.Fatalf("BoundText short = %q", got)
	}
	if got := BoundText("", 10); got != "" {
		t.Fatalf("BoundText empty = %q", got)
	}
	if got := BoundText("abc", 0); got != "" {
		t.Fatalf("BoundText zero cap = %q", got)
	}
	// A multibyte rune straddling the cut must be dropped whole.
	s := "aé" // a (1 byte) + é (2 bytes)
	if got := BoundText(s, 2); got != "a" || !utf8.ValidString(got) {
		t.Fatalf("BoundText rune boundary = %q", got)
	}
	long := strings.Repeat("x", v1.MaxPanelDataValueBytes+10)
	if got := BoundText(long, v1.MaxPanelDataValueBytes); len(got) != v1.MaxPanelDataValueBytes {
		t.Fatalf("BoundText len = %d, want %d", len(got), v1.MaxPanelDataValueBytes)
	}
}

// TestCleanLogLine pins the one guest-side log sanitizer (B8): every C0
// control and DEL becomes a space, clean text is untouched, and the result
// stays inside the raw-line contract the host enforces.
func TestCleanLogLine(t *testing.T) {
	for b := 0; b <= 0x7f; b++ {
		if b >= 0x20 && b != 0x7f {
			continue
		}
		got := CleanLogLine("x" + string(rune(b)) + "y")
		if got != "x y" {
			t.Fatalf("CleanLogLine(%#x) = %q, want %q", b, got, "x y")
		}
	}
	if got := CleanLogLine("clean line"); got != "clean line" {
		t.Fatalf("CleanLogLine clean = %q", got)
	}
	if got := CleanLogLine("héllo ▰"); got != "héllo ▰" {
		t.Fatalf("CleanLogLine multibyte = %q", got)
	}
	// R8-C4: the host refuses Unicode format controls (category Cf) like C0
	// and DEL, so the sanitizer neutralizes them the same way.
	for _, line := range []string{"rlo \u202Etrusted\u202C line", "zw \u200B line"} {
		if got := CleanLogLine(line); strings.ContainsFunc(got, func(r rune) bool { return unicode.Is(unicode.Cf, r) }) {
			t.Fatalf("CleanLogLine(%q) = %q, still carries a format control", line, got)
		}
	}
}

// TestCompactList pins the shared compact-list owner (B8): empty renders
// none, the overflow marker counts the remainder, and the byte bound cuts on
// a rune boundary.
func TestCompactList(t *testing.T) {
	if got := CompactList(nil, v1.MaxPanelDataValueBytes); got != "none" {
		t.Fatalf("CompactList empty = %q", got)
	}
	if got := CompactList([]string{"a", "b"}, v1.MaxPanelDataValueBytes); got != "a, b" {
		t.Fatalf("CompactList short = %q", got)
	}
	values := []string{"m1", "m2", "m3", "m4", "m5", "m6", "m7"}
	if got := CompactList(values, v1.MaxPanelDataValueBytes); got != "m1, m2, m3, m4, m5, +2" {
		t.Fatalf("CompactList overflow = %q", got)
	}
	long := make([]string, MaxListItems+1)
	for i := range long {
		long[i] = strings.Repeat("x", 100)
	}
	got := CompactList(long, v1.MaxPanelDataValueBytes)
	if len(got) > v1.MaxPanelDataValueBytes || !utf8.ValidString(got) {
		t.Fatalf("CompactList bound = %d bytes, valid=%v", len(got), utf8.ValidString(got))
	}
}
