// Package mock is a neutral recording host for ABI v1 guest tests. It
// enforces the same capability gates and wire bounds as the core host, so a
// guest that passes against it behaves at the real boundary, and it records
// every call, observation, declaration and denial for assertions. It never
// touches the network: fetch answers are canned or supplied by a responder.
package mock

import (
	"math"
	"strings"
	"sync"
	"unicode"
	"unicode/utf8"

	v1 "github.com/LLM-4-People/millivolt/sdk/abi/v1"
	"github.com/LLM-4-People/millivolt/sdk/guest/go"
)

// Host is one recording host instance. Create it with the capabilities the
// manifest grants; every other call is denied and recorded, exactly like the
// core host's counted refusals.
type Host struct {
	mu           sync.Mutex
	capabilities map[string]bool

	calls         []string
	logs          []string
	metrics       []v1.MetricObservation
	outputs       []v1.Output
	fetchRequests []v1.HTTPFetchRequest
	denials       []string

	fetchResponse  *v1.HTTPFetchResponse
	fetchResponder func(v1.HTTPFetchRequest) (*v1.HTTPFetchResponse, bool)

	callLogs    int
	metricNames map[string]bool
}

// New builds a host granting exactly the listed capabilities.
func New(capabilities ...string) *Host {
	granted := make(map[string]bool, len(capabilities))
	for _, capability := range capabilities {
		granted[capability] = true
	}
	return &Host{capabilities: granted, metricNames: map[string]bool{}}
}

// BeginCall starts one guest-call window, resetting the per-call log budget
// the way the core host creates fresh per-call state. Call it before each
// guest.Run.
func (h *Host) BeginCall() {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.callLogs = 0
}

func (h *Host) allows(capability string) bool { return h.capabilities[capability] }

func (h *Host) deny(call string) {
	h.calls = append(h.calls, call)
	h.denials = append(h.denials, call)
}

// guestControlBytes and guestFormatControls mirror the core host's raw-line
// refusal set: every C0 control and DEL, not just CR/LF (F2), and every
// Unicode format control (category Cf, R7-C5). The ABI contract describes the
// set; both boundaries enforce it so a guest cannot pass one and differ at
// the other. The host's predicate is package-private in internal/plugins,
// which this module cannot import, so one predicate per module is the design.
// The lines both predicates must agree on have one owner: the log_refusal
// table in abi/v1/schema.json, generated into log_refusal_vectors.json and
// read by TestLogBounds here and by the core host's log test.
const guestControlBytes = "\x00\x01\x02\x03\x04\x05\x06\x07\x08\x09\x0a\x0b\x0c\x0d\x0e\x0f" +
	"\x10\x11\x12\x13\x14\x15\x16\x17\x18\x19\x1a\x1b\x1c\x1d\x1e\x1f\x7f"

// guestFormatControls reports whether line carries a Unicode format control
// (category Cf): bidi overrides and zero-width characters.
func guestFormatControls(line string) bool {
	return strings.ContainsFunc(line, func(r rune) bool { return unicode.Is(unicode.Cf, r) })
}

// Log enforces the raw-line contract: one non-empty UTF-8 line without any
// C0 control, DEL or Unicode format control, at most MaxLogBytes bytes, at
// most MaxLogsPerCall lines per call.
func (h *Host) Log(line string) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	if !h.allows("log") || line == "" || len(line) > v1.MaxLogBytes ||
		!utf8.ValidString(line) || strings.ContainsAny(line, guestControlBytes) || guestFormatControls(line) ||
		h.callLogs >= v1.MaxLogsPerCall {
		h.deny("log")
		return false
	}
	h.calls = append(h.calls, "log")
	h.callLogs++
	h.logs = append(h.logs, line)
	return true
}

// EmitMetric enforces the observation contract: a bounded name, a finite
// value, and at most MaxMetricNames distinct names per instance. Updates to
// a known name stay allowed and replace the value in Metrics.
func (h *Host) EmitMetric(name string, value float64) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	if !h.allows("emit_metric") || name == "" || len(name) > v1.MaxMetricNameBytes ||
		math.IsNaN(value) || math.IsInf(value, 0) {
		h.deny("emit_metric")
		return false
	}
	if !h.metricNames[name] && len(h.metricNames) >= v1.MaxMetricNames {
		h.deny("emit_metric")
		return false
	}
	h.calls = append(h.calls, "emit_metric")
	h.metricNames[name] = true
	for i := range h.metrics {
		if h.metrics[i].Name == name {
			h.metrics[i].Value = value
			return true
		}
	}
	h.metrics = append(h.metrics, v1.MetricObservation{Name: name, Value: value})
	return true
}

// HTTPFetch records the request and answers with the canned response or the
// installed responder. Without the capability the call is denied. Request
// bounds mirror the host: out-of-range parameters are refused, not clamped.
func (h *Host) HTTPFetch(req v1.HTTPFetchRequest) (*v1.HTTPFetchResponse, bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if !h.allows("http:fetch") {
		h.deny("http_fetch")
		return nil, false
	}
	if req.URL == "" || len(req.URL) > v1.MaxFetchURLBytes ||
		(req.Method != "" && !strings.EqualFold(req.Method, "GET")) ||
		len(req.Headers) > v1.MaxFetchHeaderEntries ||
		len(req.CredentialID) > v1.MaxFetchCredentialIDBytes || len(req.CredentialHeader) > v1.MaxFetchCredentialHeaderBytes ||
		(req.TimeoutMs != nil && (*req.TimeoutMs <= 0 || *req.TimeoutMs > v1.MaxFetchTimeoutMs)) ||
		(req.MaxResponseBytes != nil && (*req.MaxResponseBytes <= 0 || *req.MaxResponseBytes > v1.MaxFetchResponseBytes)) {
		h.deny("http_fetch")
		return nil, false
	}
	headerBytes := 0
	for name, value := range req.Headers {
		if name == "" || strings.ContainsAny(name, ":\r\n") || strings.ContainsAny(value, "\r\n") {
			h.deny("http_fetch")
			return nil, false
		}
		headerBytes += len(name) + len(value)
	}
	if headerBytes > v1.MaxFetchHeaderBytes {
		h.deny("http_fetch")
		return nil, false
	}
	h.calls = append(h.calls, "http_fetch")
	h.fetchRequests = append(h.fetchRequests, req)
	if h.fetchResponder != nil {
		return h.fetchResponder(req)
	}
	if h.fetchResponse != nil {
		copied := *h.fetchResponse
		return &copied, true
	}
	return &v1.HTTPFetchResponse{Status: 200, Body: "{}"}, true
}

// WriteOutput validates the declaration document through the shared guest
// bounds owner and the capability gates: tools need declare_tool, panels
// need declare_ui_panel, and at least one of the two must be granted.
func (h *Host) WriteOutput(doc v1.Output) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	if !h.allows("declare_tool") && !h.allows("declare_ui_panel") {
		h.deny("write_output")
		return false
	}
	if len(doc.Tools) > 0 && !h.allows("declare_tool") {
		h.deny("write_output")
		return false
	}
	if len(doc.Panels) > 0 && !h.allows("declare_ui_panel") {
		h.deny("write_output")
		return false
	}
	if guest.ValidateOutput(&doc) != nil {
		h.deny("write_output")
		return false
	}
	h.calls = append(h.calls, "write_output")
	h.outputs = append(h.outputs, doc)
	return true
}

// SetHTTPFetchResponse installs one canned answer for every fetch.
func (h *Host) SetHTTPFetchResponse(resp *v1.HTTPFetchResponse) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.fetchResponse = resp
}

// SetHTTPFetchResponder installs a per-request answer function, for tests
// that vary the response by URL or sequence.
func (h *Host) SetHTTPFetchResponder(fn func(v1.HTTPFetchRequest) (*v1.HTTPFetchResponse, bool)) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.fetchResponder = fn
}

// Calls lists every attempted host call in order, allowed or denied.
func (h *Host) Calls() []string { return h.snapshotStrings(&h.calls) }

// Logs lists the accepted log lines.
func (h *Host) Logs() []string { return h.snapshotStrings(&h.logs) }

// Denials lists the refused calls.
func (h *Host) Denials() []string { return h.snapshotStrings(&h.denials) }

func (h *Host) snapshotStrings(field *[]string) []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return append([]string(nil), *field...)
}

// Metrics lists the retained observations, latest value per name.
func (h *Host) Metrics() []v1.MetricObservation {
	h.mu.Lock()
	defer h.mu.Unlock()
	return append([]v1.MetricObservation(nil), h.metrics...)
}

// Outputs lists the accepted declaration documents.
func (h *Host) Outputs() []v1.Output {
	h.mu.Lock()
	defer h.mu.Unlock()
	return append([]v1.Output(nil), h.outputs...)
}

// Tools flattens every declared tool across accepted outputs.
func (h *Host) Tools() []v1.ToolDescriptor {
	h.mu.Lock()
	defer h.mu.Unlock()
	var out []v1.ToolDescriptor
	for _, doc := range h.outputs {
		out = append(out, doc.Tools...)
	}
	return out
}

// Panels flattens every declared panel across accepted outputs.
func (h *Host) Panels() []v1.UIPanel {
	h.mu.Lock()
	defer h.mu.Unlock()
	var out []v1.UIPanel
	for _, doc := range h.outputs {
		out = append(out, doc.Panels...)
	}
	return out
}

// FetchRequests lists the accepted fetch requests.
func (h *Host) FetchRequests() []v1.HTTPFetchRequest {
	h.mu.Lock()
	defer h.mu.Unlock()
	return append([]v1.HTTPFetchRequest(nil), h.fetchRequests...)
}

// LastHTTPRequest returns the most recent accepted fetch request.
func (h *Host) LastHTTPRequest() (v1.HTTPFetchRequest, bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if len(h.fetchRequests) == 0 {
		return v1.HTTPFetchRequest{}, false
	}
	return h.fetchRequests[len(h.fetchRequests)-1], true
}
