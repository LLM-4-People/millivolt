// Package usagelimits is a reference ABI v1 plugin that tracks observed
// request volume, token use, cost and rate-limit signals for one provider
// label. It uses the generic http:fetch capability to read OpenCode Go quota
// with the subscription API key; no product-specific endpoint lives in
// millivolt core. Provider parsing stays in this guest, where the ABI
// allows it.
package usagelimits

import (
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"sync"

	v1 "github.com/LLM-4-People/millivolt/sdk/abi/v1"
	"github.com/LLM-4-People/millivolt/sdk/guest/go"
)

const (
	maxModels             = 64
	PanelID               = "opencode-usage-limits"
	ToolName              = "opencode_usage_summary"
	emptyModel            = "unknown"
	overflowModel         = "__other__"
	defaultProvider       = "opencode-go"
	capabilityRecord      = "read:records"
	quotaURL              = "https://opencode.ai/zen/go/v1/usage"
	quotaCredentialID     = "request"
	quotaCredentialHeader = "Authorization"
)

// PluginVersion is stamped by cmd/pluginpkg from plugin.json through the
// linker, so the manifest and the panel report one version owner. An
// unstamped development build reports the dev sentinel honestly.
var PluginVersion = "0.0.0-dev"

type zenUsageWindow struct {
	Status  string  `json:"status"`
	Percent float64 `json:"percent"`
}

type zenUsageResponse struct {
	Usage struct {
		Rolling zenUsageWindow `json:"rolling"`
		Weekly  zenUsageWindow `json:"weekly"`
		Monthly zenUsageWindow `json:"monthly"`
	} `json:"usage"`
}

// quotaMeter carries the one structured quota fact the panel publishes: the
// used percent. Emission clamps it to [0,100] and derives the remaining value
// once from the clamped percent; the UI renders both from the structured
// keys, so no display string repeats them.
type quotaMeter struct {
	Percent float64
}

type quotaSnapshot struct {
	Rolling *quotaMeter
	Weekly  *quotaMeter
	Monthly *quotaMeter
	Status  string
}

// meters is the demo's structured quota vocabulary: the window names it
// publishes as <name>_percent/_left. usage_test.go pins this set against the
// UI's PLUG_QUOTA_WINDOWS owner so the producer and consumer cannot drift.
func (s quotaSnapshot) meters() map[string]*quotaMeter {
	return map[string]*quotaMeter{
		"rolling": s.Rolling,
		"weekly":  s.Weekly,
		"monthly": s.Monthly,
	}
}

// Totals is one model's cumulative observed usage.
type Totals struct {
	Requests      int64
	InputTokens   int64
	OutputTokens  int64
	Cost          float64
	RateLimited   int
	LastRemaining int
}

// Plugin accumulates per-model totals from request.recorded events. The
// host is optional so tests and the conformance suite can wire any boundary;
// the WASI adapter injects the real one at init.
type Plugin struct {
	provider  string
	mu        sync.Mutex
	host      guest.Host
	totals    map[string]*Totals
	order     []string
	lastModel string
	quota     quotaSnapshot
}

// New creates a plugin for one provider label. An empty label uses the
// opencode-go sidecar label; "*" accepts every provider (used by
// conformance and neutral fixtures).
func New(provider string) *Plugin {
	if provider == "" {
		provider = defaultProvider
	}
	if provider == "*" {
		provider = ""
	}
	return &Plugin{provider: provider, totals: map[string]*Totals{}, quota: quotaSnapshot{Status: "unavailable"}}
}

// SetHost injects the capability-bearing host before Init.
func (p *Plugin) SetHost(h guest.Host) {
	if p != nil {
		p.host = h
	}
}

func (p *Plugin) Init() error     { return nil }
func (p *Plugin) Shutdown() error { return nil }

// Handle implements guest.Guest. Observations flow through the host imports
// during the call; the returned output carries declarations only.
func (p *Plugin) Handle(event v1.Event) (*v1.Output, error) {
	out := &v1.Output{}
	if event.Type != v1.EventRequestRecorded {
		return out, nil
	}
	rec := event.Record
	if rec == nil || (p.provider != "" && rec.Provider != p.provider) {
		return out, nil
	}
	model := rec.Model
	if model == "" {
		model = emptyModel
	}
	rateLimited := rec.Status == 429 || strings.Contains(strings.ToLower(rec.ErrorType), "rate")
	total := p.add(model, rec, rateLimited)
	if p.host != nil {
		p.host.EmitMetric("plugin.opencode_limits.requests", float64(total.Requests))
		p.host.EmitMetric("plugin.opencode_limits.input_tokens", float64(total.InputTokens))
		p.host.EmitMetric("plugin.opencode_limits.output_tokens", float64(total.OutputTokens))
		p.host.EmitMetric("plugin.opencode_limits.cost", total.Cost)
		p.host.EmitMetric("plugin.opencode_limits.rate_limited", float64(total.RateLimited))
		if total.LastRemaining > 0 {
			p.host.EmitMetric("plugin.opencode_limits.remaining", float64(total.LastRemaining))
		}
		if rateLimited {
			line := guest.CleanLogLine(fmt.Sprintf("%s rate-limited on %s", rec.Provider, model))
			p.host.Log(guest.BoundText(line, v1.MaxLogBytes))
		}
	}
	p.refreshQuota()
	out.Tools = []v1.ToolDescriptor{{
		Name:        ToolName,
		Description: "Summarize observed OpenCode request usage and rate limits",
		Capability:  capabilityRecord,
	}}
	out.Panels = []v1.UIPanel{{ID: PanelID, Title: "OpenCode Go usage", Data: p.PanelData()}}
	return out, nil
}

func quotaMeterFromWindow(window zenUsageWindow) *quotaMeter {
	if window.Status != "" && !strings.EqualFold(window.Status, "ok") &&
		!strings.EqualFold(window.Status, "limited") {
		return nil
	}
	return &quotaMeter{Percent: window.Percent}
}

func (p *Plugin) refreshQuota() {
	if p.host == nil {
		return
	}
	timeoutMs := 1500
	maxResponseBytes := v1.MaxFetchResponseBytes
	resp, ok := p.host.HTTPFetch(v1.HTTPFetchRequest{
		URL:              quotaURL,
		Method:           "GET",
		CredentialID:     quotaCredentialID,
		CredentialHeader: quotaCredentialHeader,
		TimeoutMs:        &timeoutMs,
		MaxResponseBytes: &maxResponseBytes,
	})
	if !ok || resp == nil || resp.Error != "" || resp.Status < 200 || resp.Status >= 300 {
		p.setQuotaUnavailable()
		return
	}
	var payload zenUsageResponse
	if json.Unmarshal([]byte(resp.Body), &payload) != nil {
		p.setQuotaUnavailable()
		return
	}
	usage := payload.Usage
	// All three windows absent (no status, no percent) is an empty usage
	// document: report unavailable instead of fabricating zero meters.
	if usage.Rolling.Percent == 0 && usage.Rolling.Status == "" &&
		usage.Weekly.Percent == 0 && usage.Weekly.Status == "" &&
		usage.Monthly.Percent == 0 && usage.Monthly.Status == "" {
		p.setQuotaUnavailable()
		return
	}
	p.mu.Lock()
	p.quota = quotaSnapshot{
		Rolling: quotaMeterFromWindow(usage.Rolling),
		Weekly:  quotaMeterFromWindow(usage.Weekly),
		Monthly: quotaMeterFromWindow(usage.Monthly),
		Status:  "ok",
	}
	p.mu.Unlock()
}

func (p *Plugin) setQuotaUnavailable() {
	p.mu.Lock()
	p.quota = quotaSnapshot{Status: "unavailable"}
	p.mu.Unlock()
}

func (p *Plugin) add(model string, rec *v1.Record, rateLimited bool) Totals {
	p.mu.Lock()
	defer p.mu.Unlock()
	if _, exists := p.totals[model]; !exists && len(p.totals) >= maxModels {
		model = overflowModel
	}
	total := p.totals[model]
	if total == nil {
		total = &Totals{}
		p.totals[model] = total
		p.order = append(p.order, model)
	}
	total.Requests++
	total.InputTokens += rec.InputTokens
	total.OutputTokens += rec.OutputTokens
	total.Cost += rec.Cost
	if rec.RateLimitRemaining > 0 {
		total.LastRemaining = rec.RateLimitRemaining
	}
	if rateLimited {
		total.RateLimited++
	}
	p.lastModel = model
	return *total
}

// PanelData is the bounded string view the core renders. Every value stays
// inside the descriptor bounds. Quota facts publish once, as structured
// numeric keys the UI renders as meters; no display row repeats them (B9).
func (p *Plugin) PanelData() map[string]string {
	p.mu.Lock()
	defer p.mu.Unlock()
	var requests, input, output, limited int64
	var cost float64
	remaining := 0
	for _, model := range p.order {
		total := p.totals[model]
		requests += total.Requests
		input += total.InputTokens
		output += total.OutputTokens
		cost += total.Cost
		limited += int64(total.RateLimited)
		if total.LastRemaining > remaining {
			remaining = total.LastRemaining
		}
	}
	status := "idle"
	if len(p.order) > 0 {
		status = "tracking"
	}
	quotaStatus := p.quota.Status
	if quotaStatus == "" {
		quotaStatus = "unavailable"
	}
	data := map[string]string{
		"provider":       p.provider,
		"requests":       fmt.Sprintf("%d", requests),
		"models":         fmt.Sprintf("%d", len(p.order)),
		"input_tokens":   fmt.Sprintf("%d", input),
		"output_tokens":  fmt.Sprintf("%d", output),
		"cost":           fmt.Sprintf("%.6f", cost),
		"rate_limited":   fmt.Sprintf("%d", limited),
		"plugin_version": PluginVersion,
		"remaining":      fmt.Sprintf("%d", remaining),
		"last_model":     guest.BoundText(p.lastModel, v1.MaxPanelDataValueBytes),
		"last_status":    status,
		"model_list":     guest.CompactList(p.order, v1.MaxPanelDataValueBytes),
		"quota_status":   quotaStatus,
	}
	for name, meter := range p.quota.meters() {
		if meter == nil {
			continue
		}
		// The UI range gate renders an out-of-range percent as unavailable,
		// which would read an exhausted window as absent data. Clamp at
		// emission and derive left from the clamped value, so the pair always
		// sums to 100 and exhaustion reads as 100% used / 0% left (R2-C6).
		percent := meter.Percent
		if percent < 0 {
			percent = 0
		}
		if percent > 100 {
			percent = 100
		}
		left := 100 - percent
		data[name+"_percent"] = strconv.FormatFloat(percent, 'f', -1, 64)
		data[name+"_left"] = strconv.FormatFloat(left, 'f', -1, 64)
	}
	return data
}

// Totals returns a snapshot for tests and status reporting.
func (p *Plugin) Totals() map[string]Totals {
	p.mu.Lock()
	defer p.mu.Unlock()
	out := make(map[string]Totals, len(p.totals))
	for model, total := range p.totals {
		out[model] = *total
	}
	return out
}
