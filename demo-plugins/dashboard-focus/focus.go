// Package dashboardfocus is a visual UI sample plugin. It turns redacted
// request events into bounded, core-rendered descriptors that act like a
// small control deck: unicode meters, compact traffic rows and a generic
// composition note. It never supplies HTML or CSS, never modifies another
// guest, and never names another plugin: composing installed plugin panels
// into the focus view is core-owned and generic.
package dashboardfocus

import (
	"fmt"
	"sort"
	"strings"
	"sync"

	v1 "github.com/LLM-4-People/millivolt/sdk/abi/v1"
	"github.com/LLM-4-People/millivolt/sdk/guest/go"
)

const (
	PanelID    = "dashboard-focus"
	meterWidth = 6
	maxRecent  = 10
	maxList    = 5
)

// logSanitizer keeps guest log lines inside the raw-line contract even when
// a tracked label carries control characters.
var logSanitizer = strings.NewReplacer("\r", " ", "\n", " ")

type totals struct {
	Requests      int64
	Input         int64
	Output        int64
	Errors        int64
	RateLimited   int64
	Cost          float64
	DurationMs    int64
	LastRemaining int
}

// Plugin accumulates a bounded traffic summary and publishes visual layout
// descriptors. Everything it emits is escaped text rendered by core widgets.
type Plugin struct {
	mu        sync.Mutex
	host      guest.Host
	totals    map[string]*totals
	order     []string
	clients   map[string]int64
	recentTPS []float64
	lastModel string
}

func New() *Plugin {
	return &Plugin{
		totals:  map[string]*totals{},
		clients: map[string]int64{},
	}
}

// SetHost injects the capability-bearing host before Init.
func (p *Plugin) SetHost(h guest.Host) {
	if p != nil {
		p.host = h
	}
}

func (p *Plugin) Init() error     { return nil }
func (p *Plugin) Shutdown() error { return nil }

// Handle implements guest.Guest. Every request.recorded event republishes
// the bounded snapshot; unknown events and absent records are tolerated.
func (p *Plugin) Handle(event v1.Event) (*v1.Output, error) {
	out := &v1.Output{}
	if event.Type != v1.EventRequestRecorded {
		return out, nil
	}
	p.mu.Lock()
	newKey := p.recordLocked(event.Record)
	data, panels := p.snapshotLocked()
	p.mu.Unlock()
	if len(panels) > 0 {
		panels[0].Data = data
	}
	if p.host != nil {
		p.host.EmitMetric("dashboard_focus_panels", float64(len(panels)))
		if newKey != "" {
			line := logSanitizer.Replace("focus: tracking " + newKey)
			p.host.Log(guest.BoundText(line, v1.MaxLogBytes))
		}
	}
	out.Panels = panels
	return out, nil
}

// recordLocked folds one record into the summary and returns the newly
// tracked provider/model key, empty when nothing new appeared.
func (p *Plugin) recordLocked(rec *v1.Record) string {
	if rec == nil {
		return ""
	}
	key := rec.Provider + "/" + rec.Model
	t := p.totals[key]
	newKey := ""
	if t == nil {
		t = &totals{}
		p.totals[key] = t
		p.order = append(p.order, key)
		newKey = key
	}
	t.Requests++
	t.Input += rec.InputTokens
	t.Output += rec.OutputTokens
	t.Cost += rec.Cost
	t.DurationMs += rec.DurationMs
	if rec.Status >= 400 {
		t.Errors++
	}
	if rec.Status == 429 {
		t.RateLimited++
	}
	if rec.RateLimitRemaining > t.LastRemaining {
		t.LastRemaining = rec.RateLimitRemaining
	}
	if rec.Client != "" {
		p.clients[rec.Client]++
	}
	if rec.DurationMs > 0 && rec.OutputTokens > 0 {
		p.recentTPS = append(p.recentTPS, float64(rec.OutputTokens)*1000/float64(rec.DurationMs))
		if len(p.recentTPS) > maxRecent {
			p.recentTPS = p.recentTPS[len(p.recentTPS)-maxRecent:]
		}
	}
	p.lastModel = rec.Model
	return newKey
}

func (p *Plugin) snapshotLocked() (map[string]string, []v1.UIPanel) {
	var requests, input, output, errors, limited int64
	var cost float64
	for _, key := range p.order {
		t := p.totals[key]
		if t == nil {
			continue
		}
		requests += t.Requests
		input += t.Input
		output += t.Output
		errors += t.Errors
		limited += t.RateLimited
		cost += t.Cost
	}
	health := meter(requests-errors, requests, meterWidth)
	traffic := meter(requests, max64(requests, 1), meterWidth)
	errorMeter := meter(errors, max64(requests, 1), meterWidth)
	topModel := topKey(p.totals, p.order)
	topClient := topCount(p.clients)
	tps := sparkline(p.recentTPS)
	modelList := compactList(p.order)
	clientList := compactCounts(p.clients)
	data := map[string]string{
		"view":             "focus",
		"arrange":          "▰▰▰▱▱ QUOTA · TRAFFIC · PLUGINS",
		"heading":          fmt.Sprintf("◉ Control deck · %d req · %d tok · $%.6f", requests, input+output, cost),
		"note":             fmt.Sprintf("▰ REQ %d %s | ▰ ERR %d %s | ▰ RL %d | ▰ TOK %d/%d | ▰ TPS %s | ▰ CLIENTS %s | QUOTA composed by core from installed plugin panels", requests, traffic, errors, errorMeter, limited, input, output, tps, clientList),
		"requests":         fmt.Sprintf("%d %s", requests, traffic),
		"models":           fmt.Sprintf("%d · %s", len(p.order), topModel),
		"input_tokens":     fmt.Sprintf("%d", input),
		"output_tokens":    fmt.Sprintf("%d", output),
		"errors":           fmt.Sprintf("%d %s", errors, health),
		"last_model":       p.lastModel,
		"model_list":       modelList,
		"cost":             fmt.Sprintf("%.6f", cost),
		"rate_limited":     fmt.Sprintf("%d", limited),
		"top_client":       topClient,
		"throughput_spark": tps,
	}
	for key, value := range data {
		data[key] = guest.BoundText(value, v1.MaxPanelDataValueBytes)
	}
	rows := []struct {
		id    string
		title string
	}{
		{PanelID, "◉ FOCUS LAYOUT · quota + traffic + plugins"},
		{"visual-traffic", fmt.Sprintf("▰ TRAFFIC   %d req  %s", requests, traffic)},
		{"visual-health", fmt.Sprintf("▰ HEALTH    %d err  %s", errors, errorMeter)},
		{"visual-tokens", fmt.Sprintf("▰ TOKENS    %d in / %d out", input, output)},
		{"visual-models", fmt.Sprintf("▰ MODELS    %s", modelList)},
		{"visual-clients", fmt.Sprintf("▰ CLIENTS   %s", clientList)},
		{"visual-rate", fmt.Sprintf("▰ RATE      %d limited  %s", limited, sparkline(p.recentTPS))},
		{"visual-quota", "▰ QUOTA     composed by core from installed plugin panels"},
	}
	panels := make([]v1.UIPanel, 0, len(rows))
	for _, row := range rows {
		title := guest.BoundText(row.title, v1.MaxDescriptorNameBytes)
		panels = append(panels, v1.UIPanel{ID: row.id, Title: title, Data: map[string]string{
			"view": "visual-row", "row": title,
		}})
	}
	return data, panels
}

func max64(a, b int64) int64 {
	if a > b {
		return a
	}
	return b
}

func meter(value, max int64, width int) string {
	if max <= 0 || width <= 0 {
		return strings.Repeat("▱", width)
	}
	filled := int(value * int64(width) / max)
	if filled < 0 {
		filled = 0
	}
	if filled > width {
		filled = width
	}
	return strings.Repeat("▰", filled) + strings.Repeat("▱", width-filled)
}

func sparkline(values []float64) string {
	if len(values) == 0 {
		return "▁▁▁▁▁▁"
	}
	steps := []rune{'▁', '▂', '▃', '▄', '▅', '▆', '▇', '█'}
	var out strings.Builder
	for _, value := range values {
		idx := int(value/8) % len(steps)
		if idx < 0 {
			idx = 0
		}
		out.WriteRune(steps[idx])
	}
	return out.String()
}

func topKey(counts map[string]*totals, order []string) string {
	best, bestN := "", int64(-1)
	for _, key := range order {
		if t := counts[key]; t != nil && t.Requests > bestN {
			best, bestN = key, t.Requests
		}
	}
	return best
}

func topCount(counts map[string]int64) string {
	best, bestN := "", int64(-1)
	for key, n := range counts {
		if n > bestN || (n == bestN && key < best) {
			best, bestN = key, n
		}
	}
	if best == "" {
		return "none"
	}
	return fmt.Sprintf("%s:%d", best, bestN)
}

func compactList(values []string) string {
	if len(values) == 0 {
		return "none"
	}
	items := append([]string(nil), values...)
	if len(items) > maxList {
		items = append(items[:maxList:maxList], fmt.Sprintf("+%d", len(values)-maxList))
	}
	return strings.Join(items, ", ")
}

func compactCounts(counts map[string]int64) string {
	if len(counts) == 0 {
		return "none"
	}
	keys := make([]string, 0, len(counts))
	for key := range counts {
		keys = append(keys, key)
	}
	sort.Slice(keys, func(i, j int) bool {
		if counts[keys[i]] == counts[keys[j]] {
			return keys[i] < keys[j]
		}
		return counts[keys[i]] > counts[keys[j]]
	})
	items := make([]string, 0, maxList)
	for i, key := range keys {
		if i >= maxList {
			break
		}
		items = append(items, fmt.Sprintf("%s:%d", key, counts[key]))
	}
	return strings.Join(items, ", ")
}
