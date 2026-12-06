package mcp

import (
	"context"
	"fmt"
	"net/url"
	"strconv"
	"strings"

	"github.com/LLM-4-People/millivolt/internal/config"
)

// Scope is the one owner of the explorer's filter grammar, shared by the
// explore, chart and records tools. The proxy parses it; this encodes it once
// so no tool can spell `f=dim:id` differently, split on the wrong colon, or
// smuggle a second status selector.
//
// Grammar, as the proxy accepts it:
//   - `dim:id` repeated, at most 64, split on the FIRST colon. Filters are
//     AND-ed across dimensions and OR-ed within one dimension's values
//     (several `f=model:a`, `f=model:b` entries are alternatives).
//   - `s=` is a single selector: the status the dashboard presents (the
//     derived in-band status when a committed success hid a failure, otherwise
//     an exact HTTP status code 0..9999), or one of the live in-flight classes.
//     It is NOT the explorer's status class vocabulary, which travels as
//     `f=status:2xx`.
//
// The JSON names are the tool-facing argument names: a tool input embeds Scope,
// and encoding/json promotes an embedded struct's tagged fields, so every tool
// that accepts a scope names them identically.
type Scope struct {
	// Filters are raw `dim:id` strings as the caller wrote them.
	Filters []string `json:"filters,omitempty" jsonschema:"repeated dim:id filters, AND-ed across dimensions and OR-ed within one dimension"`
	// Status is the single s= selector, empty for none. Its published schema
	// text is a hand copy of the owners below (statusCodeMin/Max and
	// LiveStatusClasses); the MCP suite's TestScopeSchemaStatesTheOwnerBounds
	// parses it and fails when either drifts.
	Status string `json:"status,omitempty" jsonschema:"displayed status: the effective in-band status when a committed success hid a failure, otherwise an exact HTTP status code 0..9999, or a live class: streaming, paused, throttled, pending"`
}

// LiveStatusClasses are the in-flight states the Requests-card status selector
// accepts alongside exact codes. internal/web owns the same set
// (LiveStatusClasses); the web-side contract test compares the two exactly.
var LiveStatusClasses = []string{"streaming", "paused", "throttled", "pending"}

// Dimensions are the explorer's facet dimensions. The proxy owns the canonical
// set; this list exists so a tool description can name them and so a bad value
// is rejected locally with a useful message instead of a bare 400.
var Dimensions = []string{"client", "provider", "model", "conversation", "key", "status", "time", "tool", "error"}

// maxScopeFilters mirrors the proxy's repeated-filter bound.
const maxScopeFilters = 64

// statusCodeMin and statusCodeMax bound the s= selector's exact HTTP status
// code form. The guide quotes both ends, so the drift guard derives its
// expected phrase from these constants instead of repeating the numbers.
const (
	statusCodeMin = 0
	statusCodeMax = 9999
)

// Validate applies the grammar the proxy enforces, so a malformed scope is a
// readable tool message rather than a round trip. Deny by default: an unknown
// dimension or status is rejected instead of being ignored.
func (s Scope) Validate() error {
	if len(s.Filters) > maxScopeFilters {
		return fmt.Errorf("at most %d filters are allowed, got %d", maxScopeFilters, len(s.Filters))
	}
	for _, filter := range s.Filters {
		if err := validateScopeFilter(filter); err != nil {
			return err
		}
	}
	return validateScopeStatus(s.Status)
}

func validateScopeFilter(filter string) error {
	dim, id, ok := strings.Cut(filter, ":")
	if !ok || dim == "" || id == "" {
		return fmt.Errorf("filter %q must be dim:id, for example provider:x.ai or status:2xx", filter)
	}
	for _, known := range Dimensions {
		if dim == known {
			return nil
		}
	}
	return fmt.Errorf("filter dimension %q is unknown; use one of %s", dim, strings.Join(Dimensions, ", "))
}

func validateScopeStatus(status string) error {
	_, ok := canonicalScopeStatus(status)
	if ok {
		return nil
	}
	return fmt.Errorf("status %q must be the displayed status (an exact HTTP status code %d..%d, or the effective in-band status) or one of %s",
		status, statusCodeMin, statusCodeMax, strings.Join(LiveStatusClasses, ", "))
}

// canonicalScopeStatus applies the same canonicalization the proxy's parseScope
// applies: a live class stays verbatim, and a numeric code is rendered in
// canonical decimal form ("0200" and "+200" become "200"). Accepting a
// non-canonical spelling and forwarding it unchanged made the selector match
// zero records with no error. ok is false only for input outside the grammar.
func canonicalScopeStatus(status string) (string, bool) {
	if status == "" {
		return "", true
	}
	for _, class := range LiveStatusClasses {
		if status == class {
			return status, true
		}
	}
	code, err := strconv.Atoi(status)
	if err != nil || code < statusCodeMin || code > statusCodeMax {
		return "", false
	}
	return strconv.Itoa(code), true
}

// query renders the scope into the proxy's query parameters. It is the only
// place f= and s= are produced.
func (s Scope) query() url.Values {
	values := url.Values{}
	for _, filter := range s.Filters {
		values.Add("f", filter)
	}
	if s.Status != "" {
		if canonical, ok := canonicalScopeStatus(s.Status); ok {
			values.Set("s", canonical)
		} else {
			values.Set("s", s.Status)
		}
	}
	return values
}

// merge copies base query values and overlays the scope's parameters, so a
// tool's own single-occurrence key (dim, window, limit) and the scope coexist
// in one deterministic encoding.
func (s Scope) merge(base url.Values) url.Values {
	values := url.Values{}
	for key, list := range base {
		for _, value := range list {
			values.Add(key, value)
		}
	}
	for key, list := range s.query() {
		values[key] = append(values[key], list...)
	}
	return values
}

// ModelCanonMap is the raw-to-canonical model name mapping the server applied
// to a page, exactly as /metrics/agg/log publishes it (internal/web
// observeModelNames). The proxy owns canonicalization - it comes from the
// configured model_rules - and a model that groups by the raw model column
// would otherwise split one canonical family across every spelling. It is a
// pointer because the field is absent when the page carried no names.
type ModelCanonMap struct {
	// Revision is the content identity of the rule set that produced the map.
	// It changes when the rules change, which is the signal that a page and its
	// map came from different canonicalizations.
	Revision string `json:"revision"`
	// Names maps each raw stored model spelling to its canonical name.
	Names map[string]string `json:"names"`
	// Rules is the rule set, present only on the full bootstrap form. It is
	// the proxy's own config.ModelRule shape so the client can fold through
	// config.ApplyModelRules, the same semantic owner the proxy uses.
	Rules []config.ModelRule `json:"rules,omitempty"`
}

// RecordsPage is one durable newest-first page from /metrics/agg/log. The
// proxy scans a bounded number of rows per call, so a page can be short or
// empty while `more` is still true; callers must treat a non-advancing cursor
// as exhaustion instead of looping.
type RecordsPage struct {
	Records    []map[string]any `json:"records"`
	ModelCanon *ModelCanonMap   `json:"model_canon,omitempty"`
	More       bool             `json:"more"`
	CursorMs   int64            `json:"cursor_ms"`
	CursorID   string           `json:"cursor_id"`
}

// pageCursor is one paired keyset position. Presence is explicit because a
// stored record id may be empty: a nil cursor means "start at durable newest",
// while a non-nil cursor with an empty ID is the exact empty primary key.
type pageCursor struct {
	StartMs int64
	ID      string
}

// LogPageQuery renders the one /metrics/agg/log page grammar. A nil cursor
// omits both cursor keys; a supplied pair sends before_id even when empty,
// because an empty stored record id is a real keyset position. The command and
// the MCP records tool share this builder.
func LogPageQuery(limit int, beforeMs *int64, beforeID *string) url.Values {
	values := url.Values{}
	values.Set("limit", strconv.Itoa(limit))
	if beforeMs != nil && beforeID != nil {
		values.Set("before_ms", strconv.FormatInt(*beforeMs, 10))
		values.Set("before_id", *beforeID)
	}
	return values
}

// recordsPage fetches one page. A nil before starts at durable newest; a
// non-nil before is the paired keyset cursor, and its empty ID is still sent
// explicitly. limit must already be inside the proxy's page band.
func (c *Client) recordsPage(ctx context.Context, query url.Values, before *pageCursor, limit int) (*RecordsPage, error) {
	var beforeMs *int64
	var beforeID *string
	if before != nil {
		beforeMs, beforeID = &before.StartMs, &before.ID
	}
	values := LogPageQuery(limit, beforeMs, beforeID)
	for key, list := range query {
		for _, value := range list {
			values.Add(key, value)
		}
	}
	var page RecordsPage
	if err := c.getJSON(ctx, RouteLog, values, &page); err != nil {
		return nil, err
	}
	return &page, nil
}
