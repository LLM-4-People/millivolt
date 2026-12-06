package mcp

import (
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strings"
)

// Capability is one permission a scoped credential may hold. It does not
// replace the operator token: it narrows which tools are registered and which
// internal operator routes the caller may reach. It is deliberately distinct
// from the Scope filter type in scope.go, which describes traffic selection.
type Capability string

const (
	CapabilityMetrics      Capability = "read:metrics"
	CapabilityRecords      Capability = "read:records"
	CapabilityAudit        Capability = "read:audit"
	CapabilityConfig       Capability = "read:config"
	CapabilityControl      Capability = "control:pause"
	CapabilityAuditControl Capability = "control:audit"
	CapabilityAdminConfig  Capability = "admin:config"
	CapabilityAdminHistory Capability = "admin:history"
)

// validCapabilities is the closed vocabulary accepted from a credential file.
// An unknown capability is a load error, never a silently ignored string.
// plugin:manage is deliberately absent: no tool and no route consumes it, so
// plugin management stays operator-only through the dashboard. Re-adding it
// requires a real consumer in the same change; the vocabulary drift contract
// rejects a capability nothing requires.
var validCapabilities = []Capability{
	CapabilityMetrics,
	CapabilityRecords,
	CapabilityAudit,
	CapabilityConfig,
	CapabilityControl,
	CapabilityAuditControl,
	CapabilityAdminConfig,
	CapabilityAdminHistory,
}

// Vocabulary returns the closed capability vocabulary in stable order. It is
// the enumeration owner for consumers outside this package (the plugin
// credential store's reconciliation contract and the drift tests), so no
// caller keeps a second copy of the list. The result is a private copy.
func Vocabulary() []Capability { return slices.Clone(validCapabilities) }

// CapabilitySet is a caller's granted permissions. A nil set is the full
// operator superset; an empty non-nil set grants nothing.
type CapabilitySet map[Capability]bool

// AllCapabilities is the full operator credential's capability set.
func AllCapabilities() CapabilitySet { return nil }

// ParseCapabilities validates and deduplicates a credential file's strings.
// It is the one validation owner: the plugin credential store admits exactly
// the spellings this function accepts.
func ParseCapabilities(values []string) (CapabilitySet, error) {
	set := make(CapabilitySet, len(values))
	for _, value := range values {
		capability := Capability(strings.TrimSpace(value))
		if !slices.Contains(validCapabilities, capability) {
			return nil, fmt.Errorf("unknown capability %q", value)
		}
		set[capability] = true
	}
	return set, nil
}

// Allows reports whether the set grants a required capability. Only the full
// operator superset (nil) bypasses this check.
func (s CapabilitySet) Allows(required Capability) bool {
	if s == nil {
		return true
	}
	return s[required]
}

// AllowsAll reports whether the set grants every capability in required. An
// empty requirement (a local-only tool) is granted to every caller, including
// an empty non-nil set.
func (s CapabilitySet) AllowsAll(required CapabilitySet) bool {
	for capability := range required {
		if !s.Allows(capability) {
			return false
		}
	}
	return true
}

// Key is the capability half of the per-credential server cache key.
func (s CapabilitySet) Key() string {
	if s == nil {
		return "all"
	}
	keys := make([]string, 0, len(s))
	for capability := range s {
		keys = append(keys, string(capability))
	}
	slices.Sort(keys)
	return strings.Join(keys, ",")
}

// Strings is a stable, sorted view for tests and diagnostics. It never
// includes credential material.
func (s CapabilitySet) Strings() []string {
	if s == nil {
		return []string{"*"}
	}
	out := make([]string, 0, len(s))
	for capability := range s {
		out = append(out, string(capability))
	}
	slices.Sort(out)
	return out
}

// RouteCall is one internal operator call shape: an HTTP method, a route from
// the closed set beside the client, and the closed selector argument that
// changes the data class. Methods are part of the shape because one route can
// require different capabilities for a read and a mutation (GET /admin/config
// reads, POST /admin/config writes). The selector is the one query argument
// whose value selects a different class on the same route: fields on bootstrap
// and dim on explorer. A shape whose class does not depend on a selector carries
// the empty selector.
type RouteCall struct {
	Method   string
	Route    Route
	Selector string
}

// explorerKeyDim is the one explorer facet that groups by a record identity
// field (key_hash) rather than returning aggregates, so it is records-class
// while every other facet is metrics-class. It is named once here and read by
// both the route table and the explore admission fold below.
const explorerKeyDim = "key"

// capabilitySet builds a required-capability set from its members.
func capabilitySet(capabilities ...Capability) CapabilitySet {
	set := make(CapabilitySet, len(capabilities))
	for _, capability := range capabilities {
		set[capability] = true
	}
	return set
}

// routeCapabilities is the single source of the capability boundary: every
// internal call shape the closed route set can produce maps to the data class
// it requires, expressed as a capability set. One capability is one data class:
// read:metrics is aggregates only, read:records is record rows (including
// key_hash and client_ip), read:audit is captured request/response bodies. The
// tool-level boundary is DERIVED from this table (toolRoutes below), and the
// gate's internal-call enforcement reads it through RouteRequirement with the
// request's own selector, so admission, registration and enforcement cannot
// drift apart.
//
// The selector-shaped routes carry one entry per closed selector value:
// bootstrap's fields views (the default and live return record rows, storage
// and model_canon return aggregates) and explorer's dim facets (key returns
// key-hash identity values, every other facet returns aggregates). An unknown
// selector is unmapped, so the gate denies it fail-closed rather than letting a
// scoped credential inherit a broader class. The table is total over the closed
// route set: a route no tool declares today (backup, restore, queue drain) still
// carries its requirement, so a future consumer inherits an explicit policy
// decision instead of an unmapped hole. The open probes (healthz, readyz) carry
// a requirement for totality, but the gate's open-path exemption precedes
// admission, so they stay public and the table is never consulted for them.
var routeCapabilities = buildRouteCapabilities()

func buildRouteCapabilities() map[RouteCall]CapabilitySet {
	table := map[RouteCall]CapabilitySet{
		{http.MethodGet, RouteHealthz, ""}:      capabilitySet(CapabilityMetrics),
		{http.MethodGet, RouteReadyz, ""}:       capabilitySet(CapabilityMetrics),
		{http.MethodGet, RouteQuery, ""}:        capabilitySet(CapabilityRecords),
		{http.MethodGet, RouteChart, ""}:        capabilitySet(CapabilityMetrics),
		{http.MethodGet, RouteLog, ""}:          capabilitySet(CapabilityRecords),
		{http.MethodGet, RoutePrometheus, ""}:   capabilitySet(CapabilityMetrics),
		{http.MethodGet, RoutePause, ""}:        capabilitySet(CapabilityControl),
		{http.MethodPost, RoutePause, ""}:       capabilitySet(CapabilityControl),
		{http.MethodGet, RouteThrottle, ""}:     capabilitySet(CapabilityControl),
		{http.MethodPost, RouteThrottle, ""}:    capabilitySet(CapabilityControl),
		{http.MethodGet, RouteQuota, ""}:        capabilitySet(CapabilityControl),
		{http.MethodPost, RouteQuota, ""}:       capabilitySet(CapabilityControl),
		{http.MethodGet, RouteDebug, ""}:        capabilitySet(CapabilityAudit),
		{http.MethodPost, RouteDebug, ""}:       capabilitySet(CapabilityAuditControl),
		{http.MethodGet, RouteDebugCapture, ""}: capabilitySet(CapabilityAudit),
		{http.MethodGet, RouteConfig, ""}:       capabilitySet(CapabilityConfig),
		{http.MethodPost, RouteConfig, ""}:      capabilitySet(CapabilityAdminConfig),
		{http.MethodPost, RouteReload, ""}:      capabilitySet(CapabilityAdminConfig),
		{http.MethodGet, RouteRestart, ""}:      capabilitySet(CapabilityAdminConfig),
		{http.MethodPost, RouteRestart, ""}:     capabilitySet(CapabilityAdminConfig),
		{http.MethodPost, RouteDrain, ""}:       capabilitySet(CapabilityControl),
		{http.MethodPost, RoutePurge, ""}:       capabilitySet(CapabilityAdminHistory),
		{http.MethodPost, RoutePurgeCount, ""}:  capabilitySet(CapabilityAdminHistory),
		{http.MethodGet, RouteBackup, ""}:       capabilitySet(CapabilityAdminConfig),
		{http.MethodPost, RouteRestore, ""}:     capabilitySet(CapabilityAdminConfig),
		// bootstrap views: the default document and the live view both carry the
		// recent record rows, so they are metrics AND records; the storage and
		// model_canon probes carry only derived state.
		{http.MethodGet, RouteBootstrap, ""}:            capabilitySet(CapabilityMetrics, CapabilityRecords),
		{http.MethodGet, RouteBootstrap, "live"}:        capabilitySet(CapabilityMetrics, CapabilityRecords),
		{http.MethodGet, RouteBootstrap, "storage"}:     capabilitySet(CapabilityMetrics),
		{http.MethodGet, RouteBootstrap, "model_canon"}: capabilitySet(CapabilityMetrics),
	}
	// explorer facets: derived from the closed Dimensions vocabulary so every
	// facet is classified here and a new one cannot land unmapped. The key facet
	// is the records-class identity elevation; every other facet is aggregates.
	for _, dim := range Dimensions {
		class := capabilitySet(CapabilityMetrics)
		if dim == explorerKeyDim {
			class = capabilitySet(CapabilityRecords)
		}
		table[RouteCall{Method: http.MethodGet, Route: RouteExplorer, Selector: dim}] = class
	}
	return table
}

// RouteRequirement returns the capability set one internal operator call
// requires, given its method, route and the selector value the request carries.
// An unknown route, method or selector is unmapped: the gate denies it
// fail-closed rather than letting a scoped credential inherit a broader surface.
func RouteRequirement(method string, route Route, selector string) (CapabilitySet, bool) {
	set, ok := routeCapabilities[RouteCall{Method: method, Route: route, Selector: selector}]
	return set, ok
}

// RouteRequirements returns the whole internal-call capability table as a
// private copy. It is the derivation API the gate's contract tests enumerate,
// so the admission boundary and its tests read one owner instead of a
// hand-picked subset of routes.
func RouteRequirements() map[RouteCall]CapabilitySet {
	out := make(map[RouteCall]CapabilitySet, len(routeCapabilities))
	for call, set := range routeCapabilities {
		copied := make(CapabilitySet, len(set))
		for capability := range set {
			copied[capability] = true
		}
		out[call] = copied
	}
	return out
}

// RouteSelectorKey names the closed query argument whose value selects the data
// class for a route, or "" when the route's class does not depend on a selector.
// It is the one owner of which argument is the selector, so the gate and its
// contract tests read the same key the table is keyed by.
func RouteSelectorKey(route Route) string {
	switch route {
	case RouteBootstrap:
		return "fields"
	case RouteExplorer:
		return "dim"
	default:
		return ""
	}
}

// CallSelector reads the one closed selector argument a route's data class
// depends on from the request's raw query string. A route with no selector
// returns ("", true). A malformed query or a repeated selector key is ambiguous:
// ok is false so the gate denies fail-closed instead of guessing a class. The
// parse is url.ParseQuery, the same read adminjson.StrictQuery uses, so the gate
// and the handler agree on the selector value for every query the handler
// accepts. An absent selector returns "" (the route's default shape); whether
// that shape is mapped is the table's decision, not this reader's.
func CallSelector(route Route, rawQuery string) (string, bool) {
	key := RouteSelectorKey(route)
	if key == "" {
		return "", true
	}
	values, err := url.ParseQuery(rawQuery)
	if err != nil {
		return "", false
	}
	listed := values[key]
	if len(listed) > 1 {
		return "", false
	}
	if len(listed) == 0 {
		return "", true
	}
	return listed[0], true
}

// toolRoutes declares every internal call each tool makes, read from the
// tool implementations (the client helpers they chain through included:
// querySQL and captureRecords probe RouteQuery, storageSignal and modelRules
// probe RouteBootstrap, CheckKnownProvider probes RouteDebug). Each bootstrap
// call names the fields view the implementation actually requests, so the
// derived requirement is the data class that view returns. The capability set a
// tool requires is the union of its routes' requirements, derived below and
// never hand-maintained in parallel. A tool absent from this map is not
// registered at all, so a new tool cannot silently escape the capability model;
// the local-only docs tools declare no routes and need no capability.
//
// explore is the one caller-selected selector: its admission is the aggregate
// surface (every facet except key), and the key facet is a records-class
// elevation the gate enforces at call time from the same route table. The
// aggregate shapes are folded from Dimensions below so a new aggregate facet is
// admitted without a second list.
var toolRoutes = buildToolRoutes()

func buildToolRoutes() map[string][]RouteCall {
	routes := map[string][]RouteCall{
		"describe": {
			{http.MethodGet, RouteBootstrap, "live"}, // bootstrapFields("live"): storage signal, tool names
			{http.MethodGet, RouteDebug, ""},         // capture vocabulary (best-effort note on failure)
			{http.MethodGet, RouteQuery, ""},         // querySQL: the live schema probe
		},
		"docs_list":   {},
		"docs_search": {},
		"docs_read":   {},
		"query": {
			{http.MethodGet, RouteQuery, ""}, // queryRows: the streamed SELECT or PRAGMA
		},
		"chart": {
			{http.MethodGet, RouteChart, ""},
		},
		"records": {
			{http.MethodGet, RouteBootstrap, "storage"}, // storageSignal
			{http.MethodGet, RouteLog, ""},              // recordsPage
		},
		"snapshot": {
			{http.MethodGet, RouteBootstrap, "live"}, // bootstrapFields("live"): the recent record rows
		},
		"prometheus": {
			{http.MethodGet, RoutePrometheus, ""},
		},
		"audit_status": {
			{http.MethodGet, RouteDebug, ""},            // session state and vocabularies
			{http.MethodGet, RouteBootstrap, "storage"}, // storageSignal
		},
		"audit_start": {
			{http.MethodGet, RouteDebug, ""},            // before-state and scope vocabulary
			{http.MethodGet, RouteBootstrap, "storage"}, // storageSignal
			{http.MethodPost, RouteDebug, ""},           // postDebug: create or edit
		},
		"audit_stop": {
			{http.MethodPost, RouteDebug, ""}, // postDebug: stop one or all
		},
		"audit_captures_list": {
			{http.MethodGet, RouteBootstrap, "storage"}, // storageSignal
			{http.MethodGet, RouteQuery, ""},            // captureRecords -> querySQL
		},
		"audit_capture_get": {
			{http.MethodGet, RouteDebugCapture, ""},
		},
		"operator_state": {
			{http.MethodGet, RoutePause, ""},
			{http.MethodGet, RouteThrottle, ""},
			{http.MethodGet, RouteQuota, ""},
			{http.MethodGet, RouteRestart, ""},
		},
		"set_pause": {
			{http.MethodPost, RoutePause, ""},
		},
		"set_throttle": {
			{http.MethodGet, RouteDebug, ""},    // CheckKnownProvider vocabulary guard
			{http.MethodGet, RouteThrottle, ""}, // throttleLimit: window-only stored counts
			{http.MethodPost, RouteThrottle, ""},
		},
		"resume_quota": {
			{http.MethodPost, RouteQuota, ""},
		},
		"set_config": {
			{http.MethodGet, RouteConfig, ""}, // revision pre-read when none is echoed
			{http.MethodPost, RouteConfig, ""},
		},
		"reload_config": {
			{http.MethodPost, RouteReload, ""},
		},
		"config_get": {
			{http.MethodGet, RouteConfig, ""},
		},
		"values": {
			{http.MethodGet, RouteQuery, ""},                // querySQL: the dimension fold pages
			{http.MethodGet, RouteBootstrap, "model_canon"}, // modelRules: canonical model folding
		},
		"purge_preview": {
			{http.MethodPost, RoutePurgeCount, ""},
		},
		"purge": {
			// The pre-delete re-check and the best-effort post-delete remaining
			// count are the same mapped call shape.
			{http.MethodPost, RoutePurgeCount, ""},
			{http.MethodPost, RoutePurge, ""},
		},
	}
	// explore's admission is its aggregate surface. The key facet is excluded
	// here because it is a records-class elevation enforced at call time, not an
	// admission requirement: a metrics-only caller keeps explore and is refused
	// only on dim=key.
	for _, dim := range Dimensions {
		if dim != explorerKeyDim {
			routes["explore"] = append(routes["explore"], RouteCall{Method: http.MethodGet, Route: RouteExplorer, Selector: dim})
		}
	}
	return routes
}

// ToolRequirements returns the derived tool-level capability boundary as a
// private copy. It is the derivation API the gate-chain execution tests read
// to grant exactly one tool's derived union, so an end-to-end test never
// hand-maintains a second scope list beside the owner.
func ToolRequirements() map[string]CapabilitySet {
	out := make(map[string]CapabilitySet, len(toolCapabilities))
	for tool, set := range toolCapabilities {
		copied := make(CapabilitySet, len(set))
		for capability := range set {
			copied[capability] = true
		}
		out[tool] = copied
	}
	return out
}

// toolCapabilities is the derived tool-level boundary: each tool's required
// set is the union of its declared routes' requirements. It is computed once
// from the two owners above, so a route requirement change reaches every
// consumer (registration omission and the gate's enforcement) without a
// second map to maintain.
var toolCapabilities = deriveToolCapabilities()

// deriveToolCapabilities folds toolRoutes through routeCapabilities. A
// declared call with no requirement is a static owner inconsistency, not a
// runtime condition: it panics at initialization with the offending tool and
// route, and the totality contract test rejects it before any tree ships. Each
// call contributes its whole required set, so a selector-shaped view that
// returns record rows adds read:records to the tool's admission union.
func deriveToolCapabilities() map[string]CapabilitySet {
	derived := make(map[string]CapabilitySet, len(toolRoutes))
	for tool, calls := range toolRoutes {
		set := make(CapabilitySet)
		for _, call := range calls {
			required, ok := routeCapabilities[call]
			if !ok {
				panic(fmt.Sprintf("mcp: tool %q declares %s %s (selector %q) with no capability requirement", tool, call.Method, call.Route, call.Selector))
			}
			for capability := range required {
				set[capability] = true
			}
		}
		derived[tool] = set
	}
	return derived
}
