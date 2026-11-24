package mcp

import (
	"context"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/LLM-4-People/millivolt/internal/config"
	"github.com/LLM-4-People/millivolt/internal/scheduler"
)

// OperatorStateOutput reads every operator control in one call: the pause
// holds, the provider limits, the storm/quota state and the restart status.
// Four separate reads would be four round trips for one question.
type OperatorStateOutput struct {
	Pause    map[string]any `json:"pause" jsonschema:"pause holds, known clients/providers and the default queue cap"`
	Throttle map[string]any `json:"throttle" jsonschema:"active provider limits with in-flight and queued state"`
	Quota    map[string]any `json:"quota" jsonschema:"storm state, including open provider quota gates"`
	Restart  map[string]any `json:"restart" jsonschema:"self-restart eligibility and status"`
	Problems []string       `json:"problems,omitempty" jsonschema:"surfaces that could not be read, with the reason"`
}

// OperatorStateInput takes no arguments.
type OperatorStateInput struct{}

// operatorStateReads are the four GET surfaces, in a fixed order so the output
// is deterministic. Each is independent: one failure is reported in Problems
// while the rest still answer.
var operatorStateReads = []struct {
	name  string
	route Route
}{
	{"pause", RoutePause},
	{"throttle", RouteThrottle},
	{"quota", RouteQuota},
	{"restart", RouteRestart},
}

// OperatorState reads pause, limits, quota/storm and restart status together.
func (s *Service) operatorState(ctx context.Context, _ OperatorStateInput) (*OperatorStateOutput, error) {
	out := &OperatorStateOutput{
		Pause:    map[string]any{},
		Throttle: map[string]any{},
		Quota:    map[string]any{},
		Restart:  map[string]any{},
		Problems: []string{},
	}
	values := map[string]*map[string]any{
		"pause": &out.Pause, "throttle": &out.Throttle,
		"quota": &out.Quota, "restart": &out.Restart,
	}
	var firstErr error
	for _, read := range operatorStateReads {
		var document map[string]any
		if err := s.client.getJSON(ctx, read.route, nil, &document); err != nil {
			out.Problems = append(out.Problems, read.name+": "+err.Error())
			if firstErr == nil {
				firstErr = fmt.Errorf("read %s: %v", read.name, err)
			}
			continue
		}
		*values[read.name] = document
	}
	if firstErr != nil && len(out.Problems) == len(operatorStateReads) {
		// Every surface failed: that is a connectivity or credential problem,
		// not four unrelated ones.
		return nil, firstErr
	}
	return out, nil
}

// SetPauseInput creates, edits or resumes pause holds.
type SetPauseInput struct {
	// Paused false resumes. With no HoldID it resumes EVERYTHING.
	Paused        bool     `json:"paused" jsonschema:"true parks matching new requests, false resumes"`
	HoldID        string   `json:"hold_id,omitempty" jsonschema:"edit or resume exactly this hold"`
	All           bool     `json:"all,omitempty" jsonschema:"hold ALL traffic. On a CREATE, naming no scope at all is the SAME global hold; on an EDIT (hold_id set), omitted scope fields preserve that hold's existing scope, so it is not widened"`
	New           bool     `json:"new,omitempty" jsonschema:"hold clients that were unseen when the hold was created"`
	Clients       []string `json:"clients,omitempty" jsonschema:"client scope; names within one dimension are alternatives"`
	Providers     []string `json:"providers,omitempty" jsonschema:"provider scope; set dimensions intersect"`
	Models        []string `json:"models,omitempty" jsonschema:"model scope; set dimensions intersect"`
	KeyHashes     []string `json:"key_hashes,omitempty" jsonschema:"upstream key hash scope; set dimensions intersect"`
	Conversations []string `json:"conversations,omitempty" jsonschema:"conversation scope; set dimensions intersect"`
	Duration      *string  `json:"duration,omitempty" jsonschema:"15m, 1h, 6h, 12h, 24h, or empty until resumed; omit on an edit to preserve the existing deadline"`
	MaxQueued     *int     `json:"max_queued,omitempty" jsonschema:"how many matching waiters the hold parks before refusing"`
}

// SetPauseOutput is the resulting pause state.
type SetPauseOutput struct {
	State   map[string]any `json:"state" jsonschema:"the full pause state after the change"`
	Resumed bool           `json:"resumed" jsonschema:"true when this call resumed rather than created or edited"`
	Scope   string         `json:"scope" jsonschema:"the scope the hold now covers"`
	Note    string         `json:"note" jsonschema:"what pause does and does not do"`
	Warning string         `json:"warning,omitempty" jsonschema:"the proxy applied the state in memory but could not persist it"`
}

// pauseNote states what a hold actually does, so a model does not promise a
// cancellation it cannot deliver.
const pauseNote = "a hold parks matching NEW sends and retries; in-flight requests are never cancelled, and excess waiting work can be refused"

// Document renders the POST /admin/pause body. It is the one owner of that
// request shape, shared by the MCP tool and the operator command. A resume
// carries only the optional hold id; scope fields are meaningful only on a
// create or edit and are refused by the proxy when paused is false.
func (in SetPauseInput) Document() (map[string]any, error) {
	body := map[string]any{"paused": in.Paused}
	if in.HoldID != "" {
		body["id"] = in.HoldID
	}
	if !in.Paused {
		// The proxy's resume clears every hold unless id names one; it has no
		// scope-selective resume. Refuse a scope instead of silently dropping
		// it, which would resume more traffic than the caller named.
		if in.All || in.New || in.Clients != nil || in.Providers != nil ||
			in.Models != nil || in.KeyHashes != nil || in.Conversations != nil ||
			in.Duration != nil || in.MaxQueued != nil {
			return nil, fmt.Errorf("a resume carries only hold_id; scope, duration and max_queued apply to a create or edit")
		}
		return body, nil
	}
	if in.Duration != nil {
		if err := validateCaptureDuration(*in.Duration); err != nil {
			return nil, fmt.Errorf("duration: %v", err)
		}
		body["duration"] = *in.Duration
	}
	if in.All && (in.New || in.Clients != nil || in.Providers != nil ||
		in.Models != nil || in.KeyHashes != nil || in.Conversations != nil) {
		return nil, fmt.Errorf("all cannot be combined with new or a scope dimension")
	}
	if in.All {
		body["all"] = true
	}
	if in.New {
		body["new"] = true
	}
	if in.Clients != nil {
		body["clients"] = in.Clients
	}
	if in.Providers != nil {
		body["providers"] = in.Providers
	}
	if in.Models != nil {
		body["models"] = in.Models
	}
	if in.KeyHashes != nil {
		body["key_hashes"] = in.KeyHashes
	}
	if in.Conversations != nil {
		body["conversations"] = in.Conversations
	}
	if in.MaxQueued != nil {
		if *in.MaxQueued < 0 {
			return nil, fmt.Errorf("max_queued must be >= 0")
		}
		body["max_queued"] = *in.MaxQueued
	}
	return body, nil
}

// SetPause creates, edits or resumes pause holds. In-flight requests always
// finish; this never disconnects them.
func (s *Service) setPause(ctx context.Context, in SetPauseInput) (*SetPauseOutput, error) {
	body, err := in.Document()
	if err != nil {
		return nil, err
	}
	var state map[string]any
	if err := s.client.postJSON(ctx, RoutePause, body, &state); err != nil {
		return nil, err
	}
	out := &SetPauseOutput{State: object(state), Resumed: !in.Paused, Note: pauseNote}
	if warning, ok := state["warning"].(string); ok {
		out.Warning = warning
	}
	out.Scope = describePauseState(in, state)
	return out, nil
}

// describePauseState prefers the hold the proxy actually installed for an edit.
// The request-derived fallback covers creates, resumes and a response whose
// hold cannot be found, but only the state summary tells the model that an
// omitted dimension was preserved rather than cleared.
func describePauseState(in SetPauseInput, state map[string]any) string {
	if !in.Paused || in.HoldID == "" {
		return describePauseScope(in)
	}
	holds, _ := state["holds"].([]any)
	for _, raw := range holds {
		hold, _ := raw.(map[string]any)
		if id, _ := hold["id"].(string); id == in.HoldID {
			return describePauseHold(in.HoldID, hold)
		}
	}
	return describePauseScope(in)
}

func describePauseHold(id string, hold map[string]any) string {
	all, _ := hold["all"].(bool)
	newc, _ := hold["new"].(bool)
	// One projection from the hold document to its scope sentence. Every
	// dimension the scheduler matches is named here, so a model-only hold is
	// never described to a model as a global pause.
	scope := pauseScopeParts(all, newc,
		pauseHoldNames(hold["clients"]), pauseHoldNames(hold["providers"]),
		pauseHoldNames(hold["models"]), pauseHoldNames(hold["key_hashes"]),
		pauseHoldNames(hold["conversations"]))
	if len(scope) == 0 {
		return "edited hold " + id + " in place"
	}
	return "edited hold " + id + ": " + strings.Join(scope, " and ")
}

// pauseScopeParts is the one scope sentence for a pause, shared by the
// request-derived and the state-derived descriptions so the two cannot name
// different dimensions for the same hold.
func pauseScopeParts(all, newc bool, clients, providers, models, keys, conversations []string) []string {
	parts := []string{}
	if all {
		parts = append(parts, "all traffic")
	}
	if newc {
		parts = append(parts, "clients unseen at hold creation")
	}
	for _, dim := range []struct {
		label  string
		values []string
	}{
		{"clients", clients}, {"providers", providers}, {"models", models},
		{"keys", keys}, {"conversations", conversations},
	} {
		if len(dim.values) > 0 {
			parts = append(parts, dim.label+" "+strings.Join(dim.values, ","))
		}
	}
	return parts
}

func pauseHoldNames(value any) []string {
	switch list := value.(type) {
	case []string:
		return list
	case []any:
		out := make([]string, 0, len(list))
		for _, raw := range list {
			if name, ok := raw.(string); ok {
				out = append(out, name)
			}
		}
		return out
	}
	return nil
}

func describePauseScope(in SetPauseInput) string {
	if !in.Paused {
		if in.HoldID != "" {
			return "resumed hold " + in.HoldID
		}
		return "resumed every hold"
	}
	nameless := in.HoldID == "" && !in.New && len(in.Clients) == 0 &&
		len(in.Providers) == 0 && len(in.Models) == 0 &&
		len(in.KeyHashes) == 0 && len(in.Conversations) == 0
	parts := pauseScopeParts(in.All || nameless, in.New,
		in.Clients, in.Providers, in.Models, in.KeyHashes, in.Conversations)
	if len(parts) == 0 {
		if in.HoldID != "" {
			return "edited hold " + in.HoldID + " in place"
		}
		return "no scope"
	}
	scope := strings.Join(parts, " and ")
	if in.HoldID != "" {
		return "edited hold " + in.HoldID + ": " + scope
	}
	return scope
}

// SetThrottleInput sets, merges or clears one provider's limits: the three cap
// dimensions plus the optional anti-burst ramp. Every optional field is a
// pointer (or, for a window, present only when non-empty), so an omitted
// property preserves the current policy instead of zeroing it.
type SetThrottleInput struct {
	Provider      string  `json:"provider" jsonschema:"the provider these limits apply to, across all clients and keys; must already be a known provider name"`
	Clear         bool    `json:"clear,omitempty" jsonschema:"remove this provider's policy entirely"`
	Concurrency   *int    `json:"concurrency,omitempty" jsonschema:"simultaneous in-flight requests, 0 to 100000; 0 disables the dimension"`
	Requests      *int64  `json:"requests,omitempty" jsonschema:"requests per window, 0 to 1000000000; 0 disables the dimension"`
	RequestWindow string  `json:"request_window,omitempty" jsonschema:"window for the request budget, 1s to 24h, for example 1m or 2h; required when a count is set and the provider has no window yet"`
	Tokens        *int64  `json:"tokens,omitempty" jsonschema:"tokens per window, 0 to 1000000000000; 0 disables the dimension"`
	TokenWindow   string  `json:"token_window,omitempty" jsonschema:"window for the token budget, 1s to 24h, for example 1m or 2h; required when a count is set and the provider has no window yet"`
	AntiBurst     *bool   `json:"anti_burst,omitempty" jsonschema:"ramp every provider+key group's concurrency from 1 up to the concurrency target; off by default, and inert unless concurrency is at least 2 and ramp_duration is greater than 0"`
	RampDuration  *string `json:"ramp_duration,omitempty" jsonschema:"time each provider+key group takes to reach the concurrency target, 1s to 24h, for example 10s or 5m; empty or 0s turns the ramp off"`
}

// SetThrottleOutput is the resulting limits state.
type SetThrottleOutput struct {
	State          map[string]any `json:"state" jsonschema:"every active provider limit after the change"`
	KnownProviders []string       `json:"known_providers" jsonschema:"providers a limit can be set on"`
	Note           string         `json:"note" jsonschema:"what these limits do and do not enforce"`
	Warning        string         `json:"warning,omitempty" jsonschema:"the proxy applied the state in memory but could not persist it"`
}

// throttleNote states the enforcement semantics honestly.
const throttleNote = "the request budget is a strict sliding window: no window of the configured length admits more than the configured count, " +
	"so an idle provider banks nothing and a busy one cannot spend future allowance as a present burst. The token budget is a refilled bucket " +
	"that permits oversized reservations by going into debt. anti_burst only ramps a fresh provider+key group up to the concurrency target " +
	"rather than capping concurrency bursts outright"

// The bands the proxy enforces on a provider limit. Applying them here turns a
// typo into a readable message instead of a 400, and stops a request the proxy
// would refuse after it was already assembled. They are read from the scheduler
// package, which owns them and which the proxy also reads, so this surface
// cannot carry a second copy that drifts from enforcement.
const (
	maxLimitConcurrency = scheduler.LimitConcurrencyMax
	maxLimitRequests    = scheduler.LimitRequestsMax
	maxLimitTokens      = scheduler.LimitTokensMax
	minLimitWindow      = scheduler.LimitWindowMin
	maxLimitWindow      = scheduler.LimitWindowMax
)

// setThrottleDescription is the model-visible documentation of set_throttle.
// The bands are formatted from the constants above, so a band change reaches
// the description automatically and no third hand-written copy can keep the
// old numbers; the proxy-parity guard pins those constants to
// internal/proxy/throttle.go.
var setThrottleDescription = fmt.Sprintf("Set one provider's budgets across all its clients and keys: "+
	"concurrency (0..%d), requests per window (0..%d) and tokens per window (0..%d). "+
	"Supplied dimensions merge with the current ones; 0 disables a dimension; clear removes the whole policy. "+
	"A window is %s to %dh, and it is REQUIRED whenever a count is set and the provider has no window yet. "+
	"A window-only change (no count) is accepted only when that dimension already has a stored count; "+
	"when nothing would be set it is refused here rather than returning a silent 200. "+
	"anti_burst is off by default: it ramps each provider+key group's concurrency from 1 up to the configured "+
	"concurrency over ramp_duration, and it is inert unless concurrency is at least 2 and ramp_duration is "+
	"greater than 0. ramp_duration uses the same %s to %dh grammar as a window; empty or 0s turns the ramp off. "+
	"An explicit on-ramp needs an active limit, which the proxy enforces and reports as a 400. "+
	"The provider is checked against the proxy's known-provider vocabulary, because writing a limit for an "+
	"unknown one would add that name to the proxy's vocabulary permanently, and the known names are offered "+
	"instead. That check FAILS OPEN: when the vocabulary cannot be read or is empty, an unknown name is "+
	"accepted rather than refusing every name. The request budget is a strict sliding window over the configured "+
	"length: no window of that length admits more than the configured count, so setting 100 per 1m really does stay "+
	"at or below 100 in any rolling minute. The token budget is a refilled bucket that permits an oversized "+
	"reservation by going into debt.",
	maxLimitConcurrency, maxLimitRequests, maxLimitTokens, minLimitWindow, int(maxLimitWindow/time.Hour),
	minLimitWindow, int(maxLimitWindow/time.Hour))

// throttleWindow parses a limit window the way the proxy's parseLimitWindow
// does: a Go duration, or an N/1d/2d form it converts to 24-hour units, then the
// 1s..24h band.
func throttleWindow(raw string) (time.Duration, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return 0, fmt.Errorf("window required")
	}
	var window time.Duration
	if len(trimmed) > 1 && (trimmed[len(trimmed)-1] == 'd' || trimmed[len(trimmed)-1] == 'D') {
		days, err := strconv.ParseFloat(trimmed[:len(trimmed)-1], 64)
		if err != nil || days <= 0 {
			return 0, fmt.Errorf("invalid window %q", raw)
		}
		window = time.Duration(days * float64(24*time.Hour))
	} else {
		parsed, err := time.ParseDuration(trimmed)
		if err != nil {
			return 0, fmt.Errorf("invalid window %q", raw)
		}
		window = parsed
	}
	if window < minLimitWindow || window > maxLimitWindow {
		return 0, fmt.Errorf("window must be %s..%s, got %q", minLimitWindow, maxLimitWindow, raw)
	}
	return window, nil
}

// throttleDocument is a validated request body plus the one merge case that
// still needs a stored-count read.
type throttleDocument struct {
	body       map[string]any
	windowOnly bool
}

// document renders the POST /admin/throttle body and reports whether the body
// changes a window without restating its count. The proxy merges that case into
// an existing policy, so the caller still has to prove the dimension already has
// a count.
func (in SetThrottleInput) document() (throttleDocument, error) {
	provider := strings.TrimSpace(in.Provider)
	if provider == "" {
		return throttleDocument{}, fmt.Errorf("provider is required")
	}
	body := map[string]any{"provider": provider}
	windowOnly := false
	if in.Clear {
		// Clear is a whole-policy action; a dimension beside it would be
		// dropped and the caller could believe a cap is active.
		if in.Concurrency != nil || in.Requests != nil || in.RequestWindow != "" ||
			in.Tokens != nil || in.TokenWindow != "" || in.AntiBurst != nil ||
			in.RampDuration != nil {
			return throttleDocument{}, fmt.Errorf("clear cannot be combined with limit dimensions")
		}
		body["clear"] = true
		return throttleDocument{body: body}, nil
	}
	if in.Concurrency != nil {
		if *in.Concurrency < 0 || *in.Concurrency > maxLimitConcurrency {
			return throttleDocument{}, fmt.Errorf("concurrency must be 0..%d", maxLimitConcurrency)
		}
		body["concurrency"] = *in.Concurrency
	}
	if in.Requests != nil {
		if *in.Requests < 0 || *in.Requests > maxLimitRequests {
			return throttleDocument{}, fmt.Errorf("requests must be 0..%d", maxLimitRequests)
		}
		body["requests"] = *in.Requests
	}
	if in.RequestWindow != "" {
		if _, err := throttleWindow(in.RequestWindow); err != nil {
			return throttleDocument{}, fmt.Errorf("request_window: %v", err)
		}
		body["request_window"] = in.RequestWindow
	}
	if in.Tokens != nil {
		if *in.Tokens < 0 || *in.Tokens > maxLimitTokens {
			return throttleDocument{}, fmt.Errorf("tokens must be 0..%d", maxLimitTokens)
		}
		body["tokens"] = *in.Tokens
	}
	if in.TokenWindow != "" {
		if _, err := throttleWindow(in.TokenWindow); err != nil {
			return throttleDocument{}, fmt.Errorf("token_window: %v", err)
		}
		body["token_window"] = in.TokenWindow
	}
	// The ramp duration's grammar, its 1s..24h band and the rule that an
	// explicit on-ramp needs an active limit belong to the proxy
	// (internal/proxy/throttle.go parseRampDuration and HandleThrottle). The
	// value is forwarded verbatim and a 400 comes back through the ordinary
	// error path; re-deriving the off spellings or the band here would be a
	// second duration vocabulary that can disagree with the one enforcing it.
	if in.AntiBurst != nil {
		body["anti_burst"] = *in.AntiBurst
	}
	if in.RampDuration != nil {
		body["ramp_duration"] = *in.RampDuration
	}
	windowOnly = (in.RequestWindow != "" && in.Requests == nil) || (in.TokenWindow != "" && in.Tokens == nil)
	if in.Concurrency == nil && in.Requests == nil && in.Tokens == nil &&
		in.AntiBurst == nil && in.RampDuration == nil && !windowOnly {
		return throttleDocument{}, fmt.Errorf("send concurrency, requests, tokens, anti_burst or ramp_duration: a body that names no dimension sets nothing")
	}
	return throttleDocument{body: body, windowOnly: windowOnly}, nil
}

// Document renders the POST /admin/throttle body for callers that do not need
// the window-only flag. This is the one owner of the request shape.
func (in SetThrottleInput) Document() (map[string]any, error) {
	document, err := in.document()
	return document.body, err
}

// PrepareThrottle validates one throttle request, guards the provider
// vocabulary and performs the stored-count read a window-only change needs.
// The command calls it before its preview; ApplyThrottle calls it again before
// sending so a value that changed while the operator read the preview is
// re-checked.
func (c *Client) PrepareThrottle(ctx context.Context, in SetThrottleInput) (map[string]any, error) {
	provider := strings.TrimSpace(in.Provider)
	document, err := in.document()
	if err != nil {
		return nil, err
	}
	// The body is validated first, then the provider vocabulary, then the
	// stored count. A syntax error must win over an unknown-provider error, and
	// a typo must win over the window-only "no count yet" symptom: writing a
	// limit for an unknown name permanently adds it to the vocabulary.
	if err := c.CheckKnownProvider(ctx, provider); err != nil {
		return nil, err
	}
	if document.windowOnly {
		current, err := c.throttleLimit(ctx, provider)
		if err != nil {
			return nil, fmt.Errorf("read the provider's current limits before a window-only change: %v", err)
		}
		if in.RequestWindow != "" && in.Requests == nil && current.requests == 0 {
			return nil, fmt.Errorf("request_window: provider %q has no request count yet, so a window alone would set nothing; send requests too", provider)
		}
		if in.TokenWindow != "" && in.Tokens == nil && current.tokens == 0 {
			return nil, fmt.Errorf("token_window: provider %q has no token count yet, so a window alone would set nothing; send tokens too", provider)
		}
	}
	return document.body, nil
}

// ApplyThrottle sends one prepared POST /admin/throttle.
func (c *Client) ApplyThrottle(ctx context.Context, in SetThrottleInput) (map[string]any, error) {
	body, err := c.PrepareThrottle(ctx, in)
	if err != nil {
		return nil, err
	}
	var state map[string]any
	if err := c.postJSON(ctx, RouteThrottle, body, &state); err != nil {
		return nil, err
	}
	return state, nil
}

// SetThrottle merges supplied dimensions into one provider's limits. An omitted
// dimension keeps its current value; 0 turns that dimension off.
//
// The provider name is checked against the operator's own known vocabulary
// first. The proxy ADDS an unknown provider to that vocabulary when a limit is
// set on it, so a typo would not fail - it would permanently pollute the set
// every later validation and every discovery list is built from.
func (s *Service) setThrottle(ctx context.Context, in SetThrottleInput) (*SetThrottleOutput, error) {
	state, err := s.client.ApplyThrottle(ctx, in)
	if err != nil {
		return nil, err
	}
	out := &SetThrottleOutput{State: object(state), KnownProviders: []string{}, Note: throttleNote}
	if known, ok := state["known_providers"].([]any); ok {
		out.KnownProviders = anyStrings(known)
	}
	if warning, ok := state["warning"].(string); ok {
		out.Warning = warning
	}
	return out, nil
}

// ResumeQuotaInput closes one provider's open retry-mode quota gate.
type ResumeQuotaInput struct {
	Provider string `json:"provider" jsonschema:"the provider whose quota gate should close"`
}

// ResumeQuotaOutput is the resulting storm/quota state.
type ResumeQuotaOutput struct {
	State   map[string]any `json:"state" jsonschema:"storm state after the resume"`
	Resumed bool           `json:"resumed" jsonschema:"true when no open quota gate remains for this provider"`
	Open    []string       `json:"open_gates" jsonschema:"providers that still have an open retry-mode quota gate"`
	Note    string         `json:"note" jsonschema:"what this does and does not affect"`
	Warning string         `json:"warning,omitempty" jsonschema:"the proxy applied the state in memory but could not persist it"`
}

// quotaNote separates the retry-mode gate from a manual hold.
const quotaNote = "this closes a provider's open retry-mode quota gate so parked sends resume immediately; " +
	"a manual-mode quota hold resumes through the pause surface instead"

// openQuotaGates reads the open retry-mode quota gates out of the storm document
// /admin/quota actually returns: {enabled, banner_enabled, storms}, where a
// provider's gate is the "quota" flag on its entry inside "storms". There is no
// top-level "quota_gates" list on this route; reading one made "resumed"
// permanently false, which is a confidently wrong answer on every call.
func openQuotaGates(state map[string]any) []string {
	storms, ok := state["storms"].([]any)
	if !ok {
		return []string{}
	}
	open := []string{}
	for _, entry := range storms {
		document, ok := entry.(map[string]any)
		if !ok {
			continue
		}
		if gate, _ := document["quota"].(bool); !gate {
			continue
		}
		if provider, _ := document["provider"].(string); provider != "" {
			open = append(open, provider)
		}
	}
	return open
}

// Document renders the POST /admin/quota body. It trims the provider once:
// the proxy compares the name verbatim, so a padded name would reach a
// different gate than a caller's later status read.
func (in ResumeQuotaInput) Document() (map[string]any, error) {
	provider := strings.TrimSpace(in.Provider)
	if provider == "" {
		return nil, fmt.Errorf("provider is required")
	}
	return map[string]any{"provider": provider, "resume": true}, nil
}

// ResumeQuota closes an open retry-mode quota gate. A provider with no open gate
// is a no-op state report: the gate may have recovered on its own.
func (s *Service) resumeQuota(ctx context.Context, in ResumeQuotaInput) (*ResumeQuotaOutput, error) {
	body, err := in.Document()
	if err != nil {
		return nil, err
	}
	provider := body["provider"].(string)
	var state map[string]any
	if err := s.client.postJSON(ctx, RouteQuota, body, &state); err != nil {
		return nil, err
	}
	out := &ResumeQuotaOutput{State: object(state), Open: []string{}, Note: quotaNote}
	if warning, ok := state["warning"].(string); ok {
		out.Warning = warning
	}
	out.Open = openQuotaGates(state)
	out.Resumed = !slices.Contains(out.Open, provider)
	return out, nil
}

// ConfigGetInput takes no arguments: the document is a property of the running
// proxy, not of a request.
type ConfigGetInput struct{}

// ConfigGetOutput is GET /admin/config: the one owner of that document's shape.
// set_config reads the same shape, so the two can never disagree about which
// key carries the revision.
type ConfigGetOutput struct {
	// Values are the config FILE's values. A supplied list or map in set_config
	// replaces that whole field, so this is what a structured key must be read
	// from before it is patched.
	Values map[string]any `json:"values" jsonschema:"the config file's current values"`
	// Effective are the RUNNING values, after CLI overrides. A key can differ
	// from Values when the process was started with a flag that overrides it.
	Effective map[string]any `json:"effective" jsonschema:"the values in force now, with CLI overrides applied"`
	// Defaults make an unchanged key recognizable: a value equal to the default
	// is a deliberate setting, not an absent one.
	Defaults map[string]any `json:"defaults" jsonschema:"built-in defaults"`
	// Fields is the schema: one descriptor per key with its type, category and
	// documentation, which is what makes a patch well typed.
	Fields     any `json:"fields" jsonschema:"the field schema: type, category and documentation per key"`
	Categories any `json:"categories,omitempty" jsonschema:"the field categories the dashboard groups by"`
	// RestartRequired names the keys whose value needs a process restart, not
	// just a reload, to take effect.
	RestartRequired []string `json:"restart_required" jsonschema:"keys whose value needs a process restart to take effect"`
	// Revision is what set_config echoes back so a concurrent write is rejected
	// instead of overwritten.
	Revision string `json:"revision" jsonschema:"pass this to set_config; a stale value is rejected with 409"`
	// Writable is false when the proxy was started with no -config path, in
	// which case set_config has nowhere to persist and will be refused.
	Writable bool `json:"writable" jsonschema:"false when the proxy has no config file, so set_config cannot persist"`
	// Overrides names the yaml keys the process pins outside the file (a CLI
	// flag such as -listen or -db-path). set_config strips them from a patch,
	// so this is why a patch can be accepted yet not change the running value.
	Overrides map[string]string `json:"overrides,omitempty" jsonschema:"keys pinned outside the file by the process; set_config strips them from a patch"`
	// RulePacks names the rule packs merged into the effective values and the
	// keys each contributed. set_config skips those pack-owned keys, so a
	// patch can never bake pack entries into the config file.
	RulePacks []config.RulePackOrigin `json:"rule_packs" jsonschema:"rule packs merged into the effective values; set_config skips the keys they own"`
	// UsageFields and ModelFields are the canonical vocabularies providers may
	// use for usage_keys and model metadata fields; the proxy published them
	// and the MCP surface used to drop them.
	UsageFields []string       `json:"usage_fields,omitempty" jsonschema:"canonical usage field names a provider usage_keys map may name"`
	ModelFields []string       `json:"model_fields,omitempty" jsonschema:"canonical model metadata field names"`
	Path        string         `json:"path,omitempty" jsonschema:"the config file this document came from"`
	Backup      map[string]any `json:"backup,omitempty" jsonschema:"config and database backup availability and policy"`
	LastReload  any            `json:"last_reload,omitempty" jsonschema:"outcome of the most recent configuration application"`
	Note        string         `json:"note" jsonschema:"how to use this document with set_config"`
}

// configNote is the workflow the set_config description points at.
const configNote = "patch with set_config by sending only the keys to change, plus this revision; " +
	"a supplied list or map replaces that whole field, so read it here first. Keys equal to their default are still real settings. " +
	"provider credential headers, last-reload error text, and backup-status error text are redacted here; use the operator CLI to reveal them. " +
	"overrides names the keys the process pins outside the file: set_config strips them from a patch, so a key listed there will not change. " +
	"rule_packs names the packs merged into the effective values: set_config skips the keys they own, so pack entries are never written into the file"

// GetConfig reads GET /admin/config into the shared document every caller
// decodes. The maps are normalized once here so a null map cannot reach a
// caller as a typed nil.
func (c *Client) GetConfig(ctx context.Context) (*ConfigGetOutput, error) {
	var document ConfigGetOutput
	if err := c.getJSON(ctx, RouteConfig, nil, &document); err != nil {
		return nil, err
	}
	document.Values = object(document.Values)
	document.Effective = object(document.Effective)
	document.Defaults = object(document.Defaults)
	document.Overrides = object(document.Overrides)
	document.UsageFields = list(document.UsageFields)
	document.ModelFields = list(document.ModelFields)
	document.RestartRequired = list(document.RestartRequired)
	document.RulePacks = list(document.RulePacks)
	return &document, nil
}

// ConfigGet returns the live configuration document: the values, the running
// overrides, the defaults, the per-key schema, the restart-required set and the
// revision a revision-checked patch must echo.
func (s *Service) configGet(ctx context.Context, _ ConfigGetInput) (*ConfigGetOutput, error) {
	document, err := s.client.GetConfig(ctx)
	if err != nil {
		return nil, err
	}
	// This surface feeds a model context, so credential-class provider
	// headers, reload error text (which can quote a rejected secret), and
	// backup-status error text (which can quote a rejected database path)
	// are redacted here. The client and CLI stay raw so `mvctl config get
	// --reveal` remains the explicit operator opt-in.
	document.Values = config.RedactProviderHeaders(document.Values, RedactionMarker)
	document.Effective = config.RedactProviderHeaders(document.Effective, RedactionMarker)
	document.LastReload = config.RedactLastReload(document.LastReload, RedactionMarker)
	document.Backup, _ = config.RedactBackupStatus(document.Backup, RedactionMarker).(map[string]any)
	document.Note = configNote
	return document, nil
}

// SetConfigInput is a revision-checked partial patch of the config file.
type SetConfigInput struct {
	// Values carries ONLY the keys to change. A supplied list or map replaces
	// that whole field, so read the current document first with config_get for
	// structured keys.
	Values map[string]any `json:"values" jsonschema:"only the keys to change; omitted keys are untouched"`
	// Revision must be the revision from a config read. Empty means "use the
	// current revision", which still fails closed against a concurrent write.
	Revision string `json:"revision,omitempty" jsonschema:"the revision config_get reported; a stale value is rejected with 409"`
}

// SetConfigOutput is the saved state.
type SetConfigOutput struct {
	Saved           bool           `json:"saved" jsonschema:"true when the config file was written"`
	RestartRequired []string       `json:"restart_required" jsonschema:"keys whose new value needs a process restart to take effect"`
	Values          map[string]any `json:"values,omitempty" jsonschema:"the saved config values"`
	// PackKeysSkipped names the pack-owned keys the patch carried that the
	// proxy left unchanged: rule packs own those keys at merge time, so
	// writing them back would bake pack data into the file.
	PackKeysSkipped []string `json:"pack_keys_skipped" jsonschema:"pack-owned keys present in the patch that were left unchanged; empty when none"`
	Error           string   `json:"error,omitempty" jsonschema:"set when the file was saved but the reload failed; the file already changed"`
	Warning         string   `json:"warning,omitempty" jsonschema:"the proxy's last-reload warning"`
}

// configPatch is the POST /admin/config response body, and the single owner of
// that shape. It is also decoded on a 500, because the proxy writes the file
// and only then reports a failed reload.
type configPatch struct {
	Saved           bool           `json:"saved"`
	Revision        string         `json:"revision"`
	RestartRequired []string       `json:"restart_required"`
	Values          map[string]any `json:"values"`
	PackKeysSkipped []string       `json:"pack_keys_skipped"`
	// Error is the proxy's flat failure text as well as its saved-but-not-
	// reloaded text, because both arrive in the same field.
	Error string `json:"error"`
}

// savedConfigStatuses are the non-2xx statuses on this one route that still
// carry the committed document. 500 is the proxy's saved-but-not-reloaded
// answer; 409 (a stale revision) and 401/403 are ordinary failures and stay
// errors, so a model never mistakes a rejection for a save.
var savedConfigStatuses = map[int]bool{http.StatusInternalServerError: true}

// SetConfig applies a revision-checked partial patch. This is the one owner of
// the POST shape, the committed-500 tolerance and the redacted failure text.
// The proxy validates the whole result before writing, strips CLI-overridden
// keys, and reports restart-required keys; a failed reload still leaves the
// file written, and that is reported as a save, not as an error.
func (c *Client) SetConfig(ctx context.Context, in SetConfigInput) (*SetConfigOutput, error) {
	if len(in.Values) == 0 {
		return nil, fmt.Errorf("values must name at least one key to change")
	}
	revision := in.Revision
	if revision == "" {
		current, err := c.GetConfig(ctx)
		if err != nil {
			return nil, fmt.Errorf("read the current config revision before patching: %v", err)
		}
		revision = current.Revision
		if revision == "" {
			return nil, fmt.Errorf("the proxy reported no config revision; the config file may not be writable")
		}
	}
	body := map[string]any{"values": in.Values, "revision": revision}
	var saved configPatch
	status, err := c.doJSONTolerating(ctx, http.MethodPost, RouteConfig, nil, body, &saved, savedConfigStatuses)
	if err != nil {
		return nil, err
	}
	if !saved.Saved {
		// A tolerated status that reports no save is an ordinary failure whose
		// .error text decoded into the same field; report it as one. The text
		// is redacted like every other caller-visible string on this path: the
		// proxy's reload failure can quote the request, credential included.
		return nil, &APIError{Status: status, Message: c.redact(errorMessage(saved.Error, status))}
	}
	out := &SetConfigOutput{
		Saved: saved.Saved, RestartRequired: list(saved.RestartRequired),
		Values: object(saved.Values), PackKeysSkipped: list(saved.PackKeysSkipped),
		Error: c.redact(saved.Error),
	}
	if out.Error != "" {
		out.Warning = "the config file was written but the reload failed: " + out.Error
	}
	return out, nil
}

// SetConfig is the MCP tool entry point over the shared client method.
func (s *Service) setConfig(ctx context.Context, in SetConfigInput) (*SetConfigOutput, error) {
	out, err := s.client.SetConfig(ctx, in)
	if err != nil {
		return nil, err
	}
	// Echo the saved document through the same model-context redaction as
	// config_get. mvctl calls the client directly and owns its own --reveal.
	out.Values = config.RedactProviderHeaders(out.Values, RedactionMarker)
	return out, nil
}

// ReloadConfigInput takes no arguments.
type ReloadConfigInput struct{}

// ReloadConfigOutput is the reload outcome.
type ReloadConfigOutput struct {
	OK              bool     `json:"ok" jsonschema:"true when the config file was re-read"`
	RestartRequired []string `json:"restart_required" jsonschema:"keys that changed but stay at their boot value until a restart"`
}

// ReloadConfig re-reads the config file. This is the one state-changing route
// the dashboard never calls.
func (s *Service) reloadConfig(ctx context.Context, _ ReloadConfigInput) (*ReloadConfigOutput, error) {
	var payload struct {
		OK              bool     `json:"ok"`
		RestartRequired []string `json:"restart_required"`
	}
	if err := s.client.postJSON(ctx, RouteReload, nil, &payload); err != nil {
		return nil, err
	}
	return &ReloadConfigOutput{OK: payload.OK, RestartRequired: list(payload.RestartRequired)}, nil
}

// PurgeFilterInput is the shared export/delete/count predicate. Every field is
// an exact match on a stored value; omitted fields do not constrain.
type PurgeFilterInput struct {
	Provider       string `json:"provider,omitempty" jsonschema:"exact provider label"`
	Model          string `json:"model,omitempty" jsonschema:"exact stored model name, never a canonicalized one"`
	Client         string `json:"client,omitempty" jsonschema:"exact client classification"`
	ConversationID string `json:"conversation_id,omitempty" jsonschema:"exact conversation id"`
	ErrorType      string `json:"error_type,omitempty" jsonschema:"exact final error type"`
	StatusCode     int    `json:"status_code,omitempty" jsonschema:"exact final HTTP status, 0 to 999; 0 omits the constraint"`
	HasError       bool   `json:"has_error,omitempty" jsonschema:"only requests that are errors under the canonical predicate"`
	HasDebug       bool   `json:"has_debug,omitempty" jsonschema:"only requests with a stored capture document; their capture documents are deleted too"`
	BeforeMs       int64  `json:"before_ms,omitempty" jsonschema:"only rows with started_at before this, unix milliseconds, 0 or greater"`
	AfterMs        int64  `json:"after_ms,omitempty" jsonschema:"only rows with started_at at or after this, unix milliseconds; must be strictly less than before_ms, and 0 or greater"`
}

// purgeStatusCodeMax mirrors the proxy's own status_code band
// (internal/storage/purge.go PurgeFilter.Validate), so a value the proxy would
// reject is a corrective message here instead of a raw 400.
const purgeStatusCodeMax = 999

// Validate applies the proxy's purge-filter rules client-side: the same status
// band, the same non-negative time bounds, and the same window ordering. It is
// the same validation the proxy's strict administrative decoder applies, so
// this is a fast, readable pre-check, never a second boundary.
func (f PurgeFilterInput) Validate() error {
	if f.StatusCode < 0 || f.StatusCode > purgeStatusCodeMax {
		return fmt.Errorf("status_code must be 0..%d", purgeStatusCodeMax)
	}
	if f.BeforeMs < 0 || f.AfterMs < 0 {
		return fmt.Errorf("before_ms and after_ms must be 0 or greater, unix milliseconds")
	}
	if f.BeforeMs != 0 && f.AfterMs >= f.BeforeMs {
		return fmt.Errorf("after_ms must be strictly less than before_ms: the window is (after_ms, before_ms)")
	}
	return nil
}

// IsEmpty reports whether the filter constrains nothing. An empty filter is the
// delete-everything command, and the MCP server refuses to send it. It reads the
// rendered document so a whitespace-only field counts as unset exactly like the
// wire does.
func (f PurgeFilterInput) IsEmpty() bool {
	return len(f.Document()) == 0
}

// Document renders the filter in the proxy's exact wire shape. String fields
// are trimmed once here, so a padded model or provider name previews its own
// rows instead of zero. Zero values are omitted so the proxy reads them as "no
// constraint", never as a match on 0. This is the one owner of the purge
// request shape, shared with the operator command; the tool-facing field
// "has_debug" maps to the proxy's "debug" here.
func (f PurgeFilterInput) Document() map[string]any {
	document := map[string]any{}
	if v := strings.TrimSpace(f.Provider); v != "" {
		document["provider"] = v
	}
	if v := strings.TrimSpace(f.Model); v != "" {
		document["model"] = v
	}
	if v := strings.TrimSpace(f.Client); v != "" {
		document["client"] = v
	}
	if v := strings.TrimSpace(f.ConversationID); v != "" {
		document["conversation_id"] = v
	}
	if v := strings.TrimSpace(f.ErrorType); v != "" {
		document["error_type"] = v
	}
	if f.StatusCode != 0 {
		document["status_code"] = f.StatusCode
	}
	if f.HasError {
		document["has_error"] = true
	}
	if f.HasDebug {
		document["debug"] = true
	}
	if f.BeforeMs != 0 {
		document["before_ms"] = f.BeforeMs
	}
	if f.AfterMs != 0 {
		document["after_ms"] = f.AfterMs
	}
	return document
}

// Body composes the POST /admin/purge wire document: the filter under "filter"
// and, when the caller previewed a count, that count under "reviewed_count" so
// the proxy re-checks it inside the delete transaction. The count route takes
// the same document without one.
func (f PurgeFilterInput) Body(reviewed *int64) map[string]any {
	body := map[string]any{"filter": f.Document()}
	if reviewed != nil {
		body["reviewed_count"] = *reviewed
	}
	return body
}

func (f PurgeFilterInput) describe() string {
	parts := []string{}
	for key, value := range f.Document() {
		parts = append(parts, fmt.Sprintf("%s=%v", key, value))
	}
	return strings.Join(parts, " ")
}

// PurgePreviewInput previews a deletion.
type PurgePreviewInput struct {
	Filter PurgeFilterInput `json:"filter" jsonschema:"the same predicate purge would use"`
}

// PurgePreviewOutput is the matched-row count plus the authorization for the
// matching deletion.
type PurgePreviewOutput struct {
	Count int64 `json:"count" jsonschema:"rows matching right now"`
	// PreviewToken is what authorizes the matching deletion. It is opaque and
	// carries the canonicalized filter, the count and an expiry, so a purge
	// cannot be authorized against a preview of a different row set - which a
	// bare count could not prevent, because two different filters can match the
	// same number of rows.
	PreviewToken string `json:"preview_token" jsonschema:"pass verbatim to purge; it authorizes THIS filter at THIS count, and expires"`
	Filter       string `json:"filter" jsonschema:"the predicate that was counted"`
	Warning      string `json:"warning" jsonschema:"what the preview does and does not fix"`
	Captures     string `json:"captures" jsonschema:"whether this filter also removes stored capture documents"`
	Verified     bool   `json:"verified" jsonschema:"true when the same filter was accepted by the proxy"`
}

// purgePreviewWarning is the standing caveat, stated narrowly on purpose. The
// preview count and the delete are two HTTP requests, but the delete carries
// the reviewed count back and the proxy re-counts it inside the delete
// transaction, so a population that moved in between refuses the deletion
// instead of removing rows the operator never saw.
const purgePreviewWarning = "the preview authorizes this filter at this count; the delete carries the count back and the proxy checks it inside the delete transaction, " +
	"so a row set that moved since the preview refuses the deletion instead of deleting unpredicted rows. A refused call needs a fresh purge_preview"

// PurgePreview counts the rows a purge filter would delete, without deleting
// anything, and issues the token that authorizes exactly that deletion.
func (s *Service) purgePreview(ctx context.Context, in PurgePreviewInput) (*PurgePreviewOutput, error) {
	if in.Filter.IsEmpty() {
		return nil, fmt.Errorf("filter must constrain at least one field; this server never previews or sends the delete-everything command")
	}
	if err := in.Filter.Validate(); err != nil {
		return nil, fmt.Errorf("filter: %v", err)
	}
	var payload struct {
		Count int64 `json:"count"`
	}
	if err := s.client.postJSON(ctx, RoutePurgeCount, in.Filter.Body(nil), &payload); err != nil {
		return nil, err
	}
	token, err := s.previewToken.issue(in.Filter, payload.Count, time.Now())
	if err != nil {
		return nil, err
	}
	return &PurgePreviewOutput{
		Count: payload.Count, Filter: in.Filter.describe(), Warning: purgePreviewWarning,
		Captures: captureEffect(in.Filter), PreviewToken: token, Verified: true,
	}, nil
}

// PurgeInput deletes history irreversibly.
type PurgeInput struct {
	Filter PurgeFilterInput `json:"filter" jsonschema:"the predicate to delete; must constrain at least one field"`
	// Confirmation must equal PurgeConfirmation exactly. It cannot be satisfied
	// by a plausible-looking guess.
	Confirmation string `json:"confirmation" jsonschema:"must be the exact phrase 'permanently delete the matching millivolt history'"`
	// PreviewToken must be the token purge_preview issued for THIS filter. It is
	// required, not optional: without it a deletion can be authorized against a
	// row set that was never previewed, and a count alone cannot bind two
	// different filters that happen to match the same number of rows.
	PreviewToken string `json:"preview_token" jsonschema:"the preview_token purge_preview returned for this exact filter; it expires"`
}

// PurgeConfirmation is the literal a caller must echo. A purge is the only
// irreversible call this server makes, so it is gated on a phrase no
// plausible-but-wrong argument can produce, on a token that proves a real
// preview of the SAME filter produced it, and on a filter that cannot be empty.
const PurgeConfirmation = "permanently delete the matching millivolt history"

// PurgeOutput is the deletion outcome.
type PurgeOutput struct {
	Deleted      bool   `json:"deleted" jsonschema:"true when the proxy accepted the deletion"`
	Filter       string `json:"filter" jsonschema:"the predicate that was applied"`
	Reviewed     int64  `json:"reviewed_count" jsonschema:"the count carried by the preview token this call was authorized against"`
	Recount      *int64 `json:"remaining_count,omitempty" jsonschema:"rows still matching right after the deletion; omitted when the post-delete recount failed"`
	Irreversible string `json:"irreversible" jsonschema:"what cannot be undone"`
	Captures     string `json:"captures" jsonschema:"what this deletion did to stored capture documents"`
	Note         string `json:"note" jsonschema:"what the deletion does not touch"`
}

// purgeIrreversible states the consequence in the output itself.
const purgeIrreversible = "deleted request history cannot be recovered from this API; only an operator backup taken beforehand can restore it"

// purgeNote states what survives, so a model does not over-promise.
const purgeNote = "the deletion preserves newer completions and in-flight work, and it does not reset live error-storm protection"

// captureEffect states, per filter, whether stored capture documents go too.
// The proxy deletes the request_debug rows of every matching request in the
// same transaction (internal/storage/purge.go), so a filter that reaches a
// captured request takes its capture with it. Stating the opposite would lose an
// operator their evidence.
func captureEffect(filter PurgeFilterInput) string {
	if filter.HasDebug {
		return "this filter explicitly selects captured requests, so their stored capture documents are deleted with them"
	}
	return "every matching request's stored capture document is deleted with it; only a filter that provably cannot reach a captured request " +
		"would spare them, and this server cannot know which those are. Take a backup first if you still need the evidence"
}

// Purge deletes matching history. It is irreversible, has no server-side
// confirmation and no two-step protocol: the credential and this tool's own
// guards are the whole gate. The guard is threefold and each part alone is
// insufficient: an exact confirmation phrase, a preview token that binds THIS
// filter to a real preview of it, and a filter that can never be empty. The
// delete-everything command (a bodyless request) is never sent by this tool.
func (s *Service) purge(ctx context.Context, in PurgeInput) (*PurgeOutput, error) {
	if in.Filter.IsEmpty() {
		return nil, fmt.Errorf("filter must constrain at least one field: this server never sends the empty-body command that deletes ALL history")
	}
	if err := in.Filter.Validate(); err != nil {
		return nil, fmt.Errorf("filter: %v", err)
	}
	if in.Confirmation != PurgeConfirmation {
		return nil, fmt.Errorf("confirmation must be the exact phrase %q; this call is irreversible and undoes itself by nothing", PurgeConfirmation)
	}
	reviewed, err := s.previewToken.verify(in.PreviewToken, in.Filter, time.Now())
	if err != nil {
		return nil, err
	}
	// Re-count immediately before deleting, so a row set that visibly moved
	// since the preview refuses the call with a readable message instead of an
	// opaque 409. The count also travels with the delete, where the proxy
	// counts it again inside the delete transaction; that pair is the actual
	// binding, this recount only produces the clearer error.
	var current struct {
		Count int64 `json:"count"`
	}
	if err := s.client.postJSON(ctx, RoutePurgeCount, in.Filter.Body(nil), &current); err != nil {
		return nil, fmt.Errorf("verify the reviewed count before deleting: %v", err)
	}
	if current.Count != reviewed {
		// Deliberately no numbers. A refusal that reports the live count is a
		// count oracle: a model calls purge again and the second call deletes.
		return nil, fmt.Errorf("the row set for this filter no longer matches the one purge_preview reviewed, so the deletion is refused. " +
			"Re-run purge_preview and confirm again against the count it reports")
	}
	if err := s.client.postJSON(ctx, RoutePurge, in.Filter.Body(&reviewed), nil); err != nil {
		return nil, err
	}
	out := &PurgeOutput{
		Deleted: true, Filter: in.Filter.describe(), Reviewed: reviewed,
		Irreversible: purgeIrreversible, Note: purgeNote, Captures: captureEffect(in.Filter),
	}
	// The post-delete recount is informational: it never fails the call.
	var remaining struct {
		Count int64 `json:"count"`
	}
	if err := s.client.postJSON(ctx, RoutePurgeCount, in.Filter.Body(nil), &remaining); err == nil {
		out.Recount = &remaining.Count
	}
	return out, nil
}

// anyStrings converts a decoded JSON string array.
func anyStrings(values []any) []string {
	out := make([]string, 0, len(values))
	for _, value := range values {
		if text, ok := value.(string); ok {
			out = append(out, text)
		}
	}
	return out
}
