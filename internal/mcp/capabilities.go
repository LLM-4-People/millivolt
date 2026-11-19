package mcp

import (
	"fmt"
	"net/http"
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

// RouteCall is one internal operator call shape: an HTTP method plus a route
// from the closed set beside the client. Methods are part of the shape because
// one route can require different capabilities for a read and a mutation
// (GET /admin/config reads, POST /admin/config writes).
type RouteCall struct {
	Method string
	Route  Route
}

// routeCapabilities is the single source of the capability boundary: every
// internal call shape the closed route set can produce maps to the one
// capability it requires. The tool-level boundary is DERIVED from this table
// (toolRoutes below), and the gate's internal-call enforcement reads it through
// RouteRequirement, so admission, registration and enforcement cannot drift
// apart. The table is total over the closed route set: a route no tool declares
// today (backup, restore, queue drain) still carries its requirement, so a
// future consumer inherits an explicit policy decision instead of an unmapped
// hole. No scoped credential reaches those routes today because tool
// registration is derived from the routes each tool declares. The open
// probes (healthz, readyz) carry a requirement for totality, but the gate's
// open-path exemption precedes admission, so they stay public and the table
// is never consulted for them.
var routeCapabilities = map[RouteCall]Capability{
	{http.MethodGet, RouteHealthz}:      CapabilityMetrics,
	{http.MethodGet, RouteReadyz}:       CapabilityMetrics,
	{http.MethodGet, RouteQuery}:        CapabilityRecords,
	{http.MethodGet, RouteExplorer}:     CapabilityMetrics,
	{http.MethodGet, RouteChart}:        CapabilityMetrics,
	{http.MethodGet, RouteLog}:          CapabilityRecords,
	{http.MethodGet, RouteBootstrap}:    CapabilityMetrics,
	{http.MethodGet, RoutePrometheus}:   CapabilityMetrics,
	{http.MethodGet, RoutePause}:        CapabilityControl,
	{http.MethodPost, RoutePause}:       CapabilityControl,
	{http.MethodGet, RouteThrottle}:     CapabilityControl,
	{http.MethodPost, RouteThrottle}:    CapabilityControl,
	{http.MethodGet, RouteQuota}:        CapabilityControl,
	{http.MethodPost, RouteQuota}:       CapabilityControl,
	{http.MethodGet, RouteDebug}:        CapabilityAudit,
	{http.MethodPost, RouteDebug}:       CapabilityAuditControl,
	{http.MethodGet, RouteDebugCapture}: CapabilityAudit,
	{http.MethodGet, RouteConfig}:       CapabilityConfig,
	{http.MethodPost, RouteConfig}:      CapabilityAdminConfig,
	{http.MethodPost, RouteReload}:      CapabilityAdminConfig,
	{http.MethodGet, RouteRestart}:      CapabilityAdminConfig,
	{http.MethodPost, RouteRestart}:     CapabilityAdminConfig,
	{http.MethodPost, RouteDrain}:       CapabilityControl,
	{http.MethodPost, RoutePurge}:       CapabilityAdminHistory,
	{http.MethodPost, RoutePurgeCount}:  CapabilityAdminHistory,
	{http.MethodGet, RouteBackup}:       CapabilityAdminConfig,
	{http.MethodPost, RouteRestore}:     CapabilityAdminConfig,
}

// RouteRequirement returns the capability one internal operator call requires.
// An unknown route or method is unmapped: the gate denies it fail-closed rather
// than letting a scoped credential inherit a broader surface.
func RouteRequirement(method string, route Route) (Capability, bool) {
	capability, ok := routeCapabilities[RouteCall{Method: method, Route: route}]
	return capability, ok
}

// RouteRequirements returns the whole internal-call capability table as a
// private copy. It is the derivation API the gate's contract tests enumerate,
// so the admission boundary and its tests read one owner instead of a
// hand-picked subset of routes.
func RouteRequirements() map[RouteCall]Capability {
	out := make(map[RouteCall]Capability, len(routeCapabilities))
	for call, capability := range routeCapabilities {
		out[call] = capability
	}
	return out
}

// toolRoutes declares every internal call each tool makes, read from the
// tool implementations (the client helpers they chain through included:
// querySQL and captureRecords probe RouteQuery, storageSignal and modelRules
// probe RouteBootstrap, CheckKnownProvider probes RouteDebug). The capability
// set a tool requires is the union of its routes' requirements, derived below
// and never hand-maintained in parallel. A tool absent from this map is not
// registered at all, so a new tool cannot silently escape the capability
// model; the local-only docs tools declare no routes and need no capability.
var toolRoutes = map[string][]RouteCall{
	"describe": {
		{http.MethodGet, RouteBootstrap}, // bootstrapFields("live"): storage signal, tool names
		{http.MethodGet, RouteDebug},     // capture vocabulary (best-effort note on failure)
		{http.MethodGet, RouteQuery},     // querySQL: the live schema probe
	},
	"docs_list":   {},
	"docs_search": {},
	"docs_read":   {},
	"query": {
		{http.MethodGet, RouteQuery}, // queryRows: the streamed SELECT
	},
	"explore": {
		{http.MethodGet, RouteExplorer},
	},
	"chart": {
		{http.MethodGet, RouteChart},
	},
	"records": {
		{http.MethodGet, RouteBootstrap}, // storageSignal
		{http.MethodGet, RouteLog},       // recordsPage
	},
	"snapshot": {
		{http.MethodGet, RouteBootstrap}, // bootstrapFields("live")
	},
	"prometheus": {
		{http.MethodGet, RoutePrometheus},
	},
	"audit_status": {
		{http.MethodGet, RouteDebug},     // session state and vocabularies
		{http.MethodGet, RouteBootstrap}, // storageSignal
	},
	"audit_start": {
		{http.MethodGet, RouteDebug},     // before-state and scope vocabulary
		{http.MethodGet, RouteBootstrap}, // storageSignal
		{http.MethodPost, RouteDebug},    // postDebug: create or edit
	},
	"audit_stop": {
		{http.MethodPost, RouteDebug}, // postDebug: stop one or all
	},
	"audit_captures_list": {
		{http.MethodGet, RouteBootstrap}, // storageSignal
		{http.MethodGet, RouteQuery},     // captureRecords -> querySQL
	},
	"audit_capture_get": {
		{http.MethodGet, RouteDebugCapture},
	},
	"operator_state": {
		{http.MethodGet, RoutePause},
		{http.MethodGet, RouteThrottle},
		{http.MethodGet, RouteQuota},
		{http.MethodGet, RouteRestart},
	},
	"set_pause": {
		{http.MethodPost, RoutePause},
	},
	"set_throttle": {
		{http.MethodGet, RouteDebug},    // CheckKnownProvider vocabulary guard
		{http.MethodGet, RouteThrottle}, // throttleLimit: window-only stored counts
		{http.MethodPost, RouteThrottle},
	},
	"resume_quota": {
		{http.MethodPost, RouteQuota},
	},
	"set_config": {
		{http.MethodGet, RouteConfig}, // revision pre-read when none is echoed
		{http.MethodPost, RouteConfig},
	},
	"reload_config": {
		{http.MethodPost, RouteReload},
	},
	"config_get": {
		{http.MethodGet, RouteConfig},
	},
	"values": {
		{http.MethodGet, RouteQuery},     // querySQL: the dimension fold pages
		{http.MethodGet, RouteBootstrap}, // modelRules: canonical model folding
	},
	"purge_preview": {
		{http.MethodPost, RoutePurgeCount},
	},
	"purge": {
		// The pre-delete re-check and the best-effort post-delete remaining
		// count are the same mapped call shape.
		{http.MethodPost, RoutePurgeCount},
		{http.MethodPost, RoutePurge},
	},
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
// route, and the totality contract test rejects it before any tree ships.
func deriveToolCapabilities() map[string]CapabilitySet {
	derived := make(map[string]CapabilitySet, len(toolRoutes))
	for tool, calls := range toolRoutes {
		set := make(CapabilitySet, len(calls))
		for _, call := range calls {
			capability, ok := routeCapabilities[call]
			if !ok {
				panic(fmt.Sprintf("mcp: tool %q declares %s %s with no capability requirement", tool, call.Method, call.Route))
			}
			set[capability] = true
		}
		derived[tool] = set
	}
	return derived
}
