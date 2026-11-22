package mcp

import (
	"context"
	"net/http"
	"os"
	"regexp"
	"slices"
	"strings"
	"testing"
)

// TestCapabilitySetSemantics pins the grant algebra: the nil set is the full
// operator superset, an empty non-nil set grants nothing, parsing validates
// and deduplicates against the closed vocabulary, and the cache key and
// diagnostic views are stable and sorted.
func TestCapabilitySetSemantics(t *testing.T) {
	if !AllCapabilities().Allows(CapabilityAdminHistory) || !AllCapabilities().AllowsAll(toolCapabilities["purge"]) {
		t.Fatal("the full operator credential must allow every capability")
	}
	if AllCapabilities().Key() != "all" {
		t.Fatalf("full scope key = %q", AllCapabilities().Key())
	}
	if got := AllCapabilities().Strings(); len(got) != 1 || got[0] != "*" {
		t.Fatalf("full scope strings = %v", got)
	}
	set, err := ParseCapabilities([]string{"read:metrics", "read:metrics", " read:records "})
	if err != nil {
		t.Fatal(err)
	}
	if !set.Allows(CapabilityMetrics) || !set.Allows(CapabilityRecords) || set.Allows(CapabilityAdminHistory) {
		t.Fatalf("unexpected grants: %v", set.Strings())
	}
	if got := strings.Join(set.Strings(), ","); got != "read:metrics,read:records" {
		t.Fatalf("scope strings = %q", got)
	}
	if set.Key() != "read:metrics,read:records" {
		t.Fatalf("scope key = %q", set.Key())
	}
	empty := CapabilitySet{}
	if empty.Allows(CapabilityMetrics) || empty.AllowsAll(toolCapabilities["snapshot"]) {
		t.Fatal("an empty set must not inherit full access")
	}
	if !empty.AllowsAll(CapabilitySet{}) {
		t.Fatal("an empty requirement (a local-only tool) is granted to every caller")
	}
	if _, err := ParseCapabilities([]string{"read:everything"}); err == nil || !strings.Contains(err.Error(), "unknown capability") {
		t.Fatalf("ParseCapabilities error = %v, want unknown capability", err)
	}
}

// routeConstantPattern reads the closed Route set from its source, the same
// shape tests/python/mcp_docs.py parses for the docs route table. Go cannot
// reflect over constants, so the totality contract parses them too: a new
// constant missing from closedRoutes fails here instead of drifting past the
// enumeration owner.
var routeConstantPattern = regexp.MustCompile(`(?m)^\t(Route\w+)\s+Route\s*=\s*"([^"]+)"`)

// TestRouteCapabilityTableIsTotal pins the single source of the boundary:
// every route in the closed set carries at least one capability requirement,
// every mapped call names a closed route and a vocabulary capability, and the
// enumeration owner agrees with the constants themselves.
func TestRouteCapabilityTableIsTotal(t *testing.T) {
	source, err := os.ReadFile("client.go")
	if err != nil {
		t.Fatal(err)
	}
	constants := map[Route]bool{}
	for _, match := range routeConstantPattern.FindAllStringSubmatch(string(source), -1) {
		constants[Route(match[2])] = true
	}
	if len(constants) == 0 {
		t.Fatal("no Route constants parsed from client.go")
	}
	if len(constants) != len(closedRoutes) {
		t.Fatalf("closedRoutes enumerates %d routes, client.go declares %d", len(closedRoutes), len(constants))
	}
	for _, route := range closedRoutes {
		if !constants[route] {
			t.Fatalf("closedRoutes names %q, which is no Route constant", route)
		}
		mapped := false
		for call := range routeCapabilities {
			if call.Route == route {
				mapped = true
			}
		}
		if !mapped {
			t.Errorf("route %q has no capability requirement", route)
		}
	}
	vocabulary := Vocabulary()
	for call, set := range routeCapabilities {
		if !constants[call.Route] {
			t.Errorf("requirement names %q, which is outside the closed route set", call.Route)
		}
		if len(set) == 0 {
			t.Errorf("%s %s (selector %q) maps an empty requirement", call.Method, call.Route, call.Selector)
		}
		for capability := range set {
			if !slices.Contains(vocabulary, capability) {
				t.Errorf("%s %s requires %q, which is outside the vocabulary", call.Method, call.Route, capability)
			}
		}
		if call.Method != http.MethodGet && call.Method != http.MethodPost {
			t.Errorf("%s %s: the client only issues GET and POST", call.Method, call.Route)
		}
	}
}

// TestSelectorShapesAreTotalAndClassified pins the data-class selector contract:
// every closed bootstrap fields view and every explorer dim facet is mapped, the
// identity-bearing shapes require read:records, the aggregate shapes require
// read:metrics, and an unknown selector is unmapped (fail-closed). The selector
// vocabularies are read from their owners (the bootstrap view set the handler
// accepts and Dimensions), not hand-picked.
func TestSelectorShapesAreTotalAndClassified(t *testing.T) {
	// bootstrap views: default and live return record rows; storage and
	// model_canon return aggregates.
	for _, tc := range []struct {
		fields string
		want   CapabilitySet
	}{
		{"", capabilitySet(CapabilityMetrics, CapabilityRecords)},
		{"live", capabilitySet(CapabilityMetrics, CapabilityRecords)},
		{"storage", capabilitySet(CapabilityMetrics)},
		{"model_canon", capabilitySet(CapabilityMetrics)},
	} {
		got, ok := RouteRequirement(http.MethodGet, RouteBootstrap, tc.fields)
		if !ok || !equalCapabilitySets(got, tc.want) {
			t.Errorf("bootstrap fields=%q maps %v (ok=%v), want %v", tc.fields, got.Strings(), ok, tc.want.Strings())
		}
	}
	// explorer facets: key is the records-class identity elevation, every other
	// closed dimension is aggregates.
	for _, dim := range Dimensions {
		want := capabilitySet(CapabilityMetrics)
		if dim == explorerKeyDim {
			want = capabilitySet(CapabilityRecords)
		}
		got, ok := RouteRequirement(http.MethodGet, RouteExplorer, dim)
		if !ok || !equalCapabilitySets(got, want) {
			t.Errorf("explorer dim=%q maps %v (ok=%v), want %v", dim, got.Strings(), ok, want.Strings())
		}
	}
	// Unknown selectors and the empty explorer selector are unmapped: the gate
	// denies them rather than inheriting a class.
	for _, tc := range []struct {
		route    Route
		selector string
	}{
		{RouteBootstrap, "bogus"},
		{RouteExplorer, "bogus"},
		{RouteExplorer, ""},
	} {
		if _, ok := RouteRequirement(http.MethodGet, tc.route, tc.selector); ok {
			t.Errorf("%s selector=%q must stay unmapped", tc.route, tc.selector)
		}
	}
}

// equalCapabilitySets compares two required sets by membership.
func equalCapabilitySets(a, b CapabilitySet) bool {
	if len(a) != len(b) {
		return false
	}
	for capability := range a {
		if !b[capability] {
			return false
		}
	}
	return true
}

// TestDataClassesAreOneCapabilityEach pins the model the whole boundary rests
// on: read:metrics is aggregates, read:records is record rows (key_hash,
// client_ip), read:audit is captured bodies. The shapes that return each class
// require exactly that capability, and the body path is audit-only.
func TestDataClassesAreOneCapabilityEach(t *testing.T) {
	for _, tc := range []struct {
		name string
		call RouteCall
		want CapabilitySet
	}{
		{"snapshot reads record rows", RouteCall{http.MethodGet, RouteBootstrap, "live"}, capabilitySet(CapabilityMetrics, CapabilityRecords)},
		{"durable log rows", RouteCall{http.MethodGet, RouteLog, ""}, capabilitySet(CapabilityRecords)},
		{"ad-hoc SQL rows", RouteCall{http.MethodGet, RouteQuery, ""}, capabilitySet(CapabilityRecords)},
		{"key facet is identity", RouteCall{http.MethodGet, RouteExplorer, explorerKeyDim}, capabilitySet(CapabilityRecords)},
		{"chart aggregates", RouteCall{http.MethodGet, RouteChart, ""}, capabilitySet(CapabilityMetrics)},
		{"storage probe aggregates", RouteCall{http.MethodGet, RouteBootstrap, "storage"}, capabilitySet(CapabilityMetrics)},
		{"capture body is audit", RouteCall{http.MethodGet, RouteDebugCapture, ""}, capabilitySet(CapabilityAudit)},
	} {
		got, ok := routeCapabilities[tc.call]
		if !ok || !equalCapabilitySets(got, tc.want) {
			t.Errorf("%s: %s %s (selector %q) maps %v (ok=%v), want %v",
				tc.name, tc.call.Method, tc.call.Route, tc.call.Selector, got.Strings(), ok, tc.want.Strings())
		}
	}
	// explore's admission is the aggregate surface, so a metrics-only caller
	// keeps the tool; the key facet is enforced at call time, not admission.
	if !equalCapabilitySets(toolCapabilities["explore"], capabilitySet(CapabilityMetrics)) {
		t.Errorf("explore admission = %v, want the aggregate {read:metrics} surface", toolCapabilities["explore"].Strings())
	}
	// snapshot's admission includes records, so metrics-only loses it.
	if !toolCapabilities["snapshot"].Allows(CapabilityRecords) {
		t.Errorf("snapshot admission = %v, want it to require read:records", toolCapabilities["snapshot"].Strings())
	}
}

// TestAuditBodyPathIsAuditScoped pins the capture-body data class: the only
// body-reading tool (audit_capture_get) requires read:audit, so a records-only
// or metrics-only credential cannot read bodies. The sidecar-free listing reads
// the storage signal (metrics) and the requests rows (records), never a body, so
// it requires metrics AND records. A records+audit grant gets bodies but does
// not list (the listing's storage-signal read is metrics-class); the full audit
// grant lists and gets.
func TestAuditBodyPathIsAuditScoped(t *testing.T) {
	if !equalCapabilitySets(toolCapabilities["audit_capture_get"], capabilitySet(CapabilityAudit)) {
		t.Errorf("audit_capture_get = %v, want {read:audit}", toolCapabilities["audit_capture_get"].Strings())
	}
	if !equalCapabilitySets(toolCapabilities["audit_captures_list"], capabilitySet(CapabilityMetrics, CapabilityRecords)) {
		t.Errorf("audit_captures_list = %v, want {read:metrics, read:records}", toolCapabilities["audit_captures_list"].Strings())
	}
	const token = "0123456789abcdef"
	listed := func(scopes CapabilitySet) map[string]bool {
		service, err := NewServiceWithTransportAndScopes("http://127.0.0.1:8081", token, defaultTestLimits(), nil, scopes)
		if err != nil {
			t.Fatal(err)
		}
		session := connect(t, service)
		result, err := session.ListTools(context.Background(), nil)
		if err != nil {
			t.Fatal(err)
		}
		names := map[string]bool{}
		for _, tool := range result.Tools {
			names[tool.Name] = true
		}
		return names
	}
	for _, tc := range []struct {
		name              string
		grant             CapabilitySet
		wantGet, wantList bool
	}{
		{"audit only", capabilitySet(CapabilityAudit), true, false},
		{"records only", capabilitySet(CapabilityRecords), false, false},
		{"metrics only", capabilitySet(CapabilityMetrics), false, false},
		{"records+metrics", capabilitySet(CapabilityRecords, CapabilityMetrics), false, true},
		{"records+audit", capabilitySet(CapabilityRecords, CapabilityAudit), true, false},
		{"full audit grant", capabilitySet(CapabilityMetrics, CapabilityRecords, CapabilityAudit), true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			names := listed(tc.grant)
			if names["audit_capture_get"] != tc.wantGet {
				t.Errorf("audit_capture_get registered = %v, want %v", names["audit_capture_get"], tc.wantGet)
			}
			if names["audit_captures_list"] != tc.wantList {
				t.Errorf("audit_captures_list registered = %v, want %v", names["audit_captures_list"], tc.wantList)
			}
		})
	}
}

// TestToolDeclarationsMatchTheRegisteredSurface pins both directions of the
// deny-by-default registration: every registered tool declares its routes in
// the owner, and every declaration names a registered tool. A new tool
// without a declaration is omitted for every caller; a stale declaration
// cannot linger.
func TestToolDeclarationsMatchTheRegisteredSurface(t *testing.T) {
	if len(toolRoutes) != len(registeredToolNames) {
		t.Fatalf("toolRoutes declares %d tools, the registered surface has %d", len(toolRoutes), len(registeredToolNames))
	}
	for _, name := range registeredToolNames {
		if _, ok := toolRoutes[name]; !ok {
			t.Errorf("registered tool %q has no route declaration", name)
		}
	}
	for name := range toolRoutes {
		if !slices.Contains(registeredToolNames, name) {
			t.Errorf("route declaration names %q, which is not registered", name)
		}
	}
}

// TestToolCapabilitiesAreTheDerivedUnion recomputes every tool's requirement
// from the route table independently of the derivation and pins the named
// R1-10 failures: a tool whose granted set missed a route it actually calls
// hard-failed with its own scopes (fail-closed, no escape). The rows below are
// the proven failures plus the two further gaps the honest derivation exposes
// (set_throttle's provider-vocabulary read, values' SQL fold).
func TestToolCapabilitiesAreTheDerivedUnion(t *testing.T) {
	requirements := RouteRequirements()
	for tool, calls := range toolRoutes {
		want := CapabilitySet{}
		for _, call := range calls {
			required, ok := requirements[call]
			if !ok {
				t.Fatalf("tool %q declares %s %s (selector %q) with no requirement", tool, call.Method, call.Route, call.Selector)
			}
			for capability := range required {
				want[capability] = true
			}
		}
		got := toolCapabilities[tool]
		if len(got) != len(want) {
			t.Fatalf("tool %q derived %v, want the union %v", tool, got.Strings(), want.Strings())
		}
		for capability := range want {
			if !got[capability] {
				t.Fatalf("tool %q derived %v, missing %q from the union %v", tool, got.Strings(), capability, want.Strings())
			}
		}
	}
	// The proven failures, pinned as consequences of the derivation.
	for _, tc := range []struct {
		tool       string
		capability Capability
		why        string
	}{
		{"describe", CapabilityRecords, "the schema probe queries /metrics/query when storage is enabled"},
		{"operator_state", CapabilityControl, "reads /admin/pause, /admin/throttle and /admin/quota"},
		{"operator_state", CapabilityAdminConfig, "reads /admin/restart"},
		{"audit_captures_list", CapabilityRecords, "captureRecords probes /metrics/query"},
		{"set_config", CapabilityConfig, "the revision pre-read is GET /admin/config"},
		{"set_throttle", CapabilityAudit, "CheckKnownProvider reads GET /admin/debug"},
		{"values", CapabilityRecords, "the dimension fold queries /metrics/query"},
		{"values", CapabilityMetrics, "model folding reads /metrics/bootstrap"},
	} {
		if !toolCapabilities[tc.tool].Allows(tc.capability) {
			t.Errorf("%s must require %q: %s", tc.tool, tc.capability, tc.why)
		}
	}
}

// TestScopedRegistrationIsDerivedFromRoutes drives the real registration for
// the WHOLE surface, owner-derived: a tool is listed exactly when the caller
// holds its derived union. Every required capability is load-bearing (removing
// any one omits the tool), and the local-only docs tools need no capability.
func TestScopedRegistrationIsDerivedFromRoutes(t *testing.T) {
	const token = "0123456789abcdef"
	listed := func(t *testing.T, scopes CapabilitySet) map[string]bool {
		t.Helper()
		service, err := NewServiceWithTransportAndScopes("http://127.0.0.1:8081", token, defaultTestLimits(), nil, scopes)
		if err != nil {
			t.Fatal(err)
		}
		session := connect(t, service)
		result, err := session.ListTools(context.Background(), nil)
		if err != nil {
			t.Fatal(err)
		}
		names := map[string]bool{}
		for _, tool := range result.Tools {
			names[tool.Name] = true
		}
		return names
	}
	for _, name := range registeredToolNames {
		required := toolCapabilities[name]
		t.Run(name, func(t *testing.T) {
			granted := listed(t, required)
			if !granted[name] {
				t.Fatalf("tool %q must be registered with its derived grants %v", name, required.Strings())
			}
			for capability := range required {
				narrower := CapabilitySet{}
				for other := range required {
					if other != capability {
						narrower[other] = true
					}
				}
				if listed(t, narrower)[name] {
					t.Fatalf("tool %q must be omitted without %q", name, capability)
				}
			}
			empty := listed(t, CapabilitySet{})
			if empty[name] != (len(required) == 0) {
				t.Fatalf("tool %q with an empty grant: listed = %v, want %v", name, empty[name], len(required) == 0)
			}
		})
	}
	// The full operator surface stays the whole registry, unchanged.
	full := listed(t, AllCapabilities())
	if len(full) != len(registeredToolNames) {
		t.Fatalf("full operator surface = %d tools, want the registered %d", len(full), len(registeredToolNames))
	}
}

// TestCapabilityVocabularyHasConsumers is the dead-vocabulary drift guard
// (R1-28): every declared capability is required by at least one route and by
// at least one registered tool's derived set, and nothing outside the
// vocabulary is required anywhere. plugin:manage is the named exclusion: it
// had no consumer, so it is gone until a real one lands in the same change.
func TestCapabilityVocabularyHasConsumers(t *testing.T) {
	vocabulary := Vocabulary()
	if slices.Contains(vocabulary, Capability("plugin:manage")) {
		t.Fatal("plugin:manage has no tool or route consumer and must stay out of the vocabulary")
	}
	if _, err := ParseCapabilities([]string{"plugin:manage"}); err == nil {
		t.Fatal("the credential parser must refuse plugin:manage")
	}
	routeConsumers := map[Capability]bool{}
	for _, set := range routeCapabilities {
		for capability := range set {
			routeConsumers[capability] = true
		}
	}
	toolConsumers := map[Capability]bool{}
	for _, set := range toolCapabilities {
		for capability := range set {
			toolConsumers[capability] = true
		}
	}
	for _, capability := range vocabulary {
		if !routeConsumers[capability] {
			t.Errorf("capability %q has no route consumer", capability)
		}
		if !toolConsumers[capability] {
			t.Errorf("capability %q has no tool consumer", capability)
		}
	}
	for capability := range routeConsumers {
		if !slices.Contains(vocabulary, capability) {
			t.Errorf("route table requires %q, which is outside the vocabulary", capability)
		}
	}
	for capability := range toolConsumers {
		if !slices.Contains(vocabulary, capability) {
			t.Errorf("tool derivation requires %q, which is outside the vocabulary", capability)
		}
	}
}

// TestScopeChangesServerCacheKey pins that the capability set is part of the
// cache identity: the same token with different grants never shares a cached
// server, and the key is not the raw credential.
func TestScopeChangesServerCacheKey(t *testing.T) {
	const token = "0123456789abcdef"
	metricsOnly, err := ParseCapabilities([]string{"read:metrics"})
	if err != nil {
		t.Fatal(err)
	}
	recordsOnly, err := ParseCapabilities([]string{"read:records"})
	if err != nil {
		t.Fatal(err)
	}
	a, err := NewServiceWithTransportAndScopes("http://127.0.0.1:8081", token, defaultTestLimits(), nil, metricsOnly)
	if err != nil {
		t.Fatal(err)
	}
	b, err := NewServiceWithTransportAndScopes("http://127.0.0.1:8081", token, defaultTestLimits(), nil, recordsOnly)
	if err != nil {
		t.Fatal(err)
	}
	full, err := NewServiceWithTransport("http://127.0.0.1:8081", token, defaultTestLimits(), nil)
	if err != nil {
		t.Fatal(err)
	}
	if a.credentialKey() == b.credentialKey() {
		t.Fatal("different scope sets must not share a cached server")
	}
	if a.credentialKey() == full.credentialKey() {
		t.Fatal("a scoped credential must not share the full operator's cached server")
	}
	if a.credentialKey() == token {
		t.Fatal("cache key must not be the raw credential")
	}
	if !strings.Contains(a.credentialKey(), "read:metrics") {
		t.Fatalf("cache key must carry the scope set: %q", a.credentialKey())
	}
}

// TestScopedServiceToolCountIsTheDerivedSurface is the compact count pin the
// scoped service advertises: for each single-capability grant, the listed
// surface is exactly the docs tools plus the tools whose derived union is a
// subset of the grant. The expectation is computed from the owner, not a
// hand-picked tool list.
func TestScopedServiceToolCountIsTheDerivedSurface(t *testing.T) {
	const token = "0123456789abcdef"
	for _, capability := range Vocabulary() {
		grant := CapabilitySet{capability: true}
		want := 0
		for _, name := range registeredToolNames {
			if grant.AllowsAll(toolCapabilities[name]) {
				want++
			}
		}
		service, err := NewServiceWithTransportAndScopes("http://127.0.0.1:8081", token, defaultTestLimits(), nil, grant)
		if err != nil {
			t.Fatal(err)
		}
		session := connect(t, service)
		listed, err := session.ListTools(context.Background(), nil)
		if err != nil {
			t.Fatal(err)
		}
		if len(listed.Tools) != want {
			t.Errorf("grant %q lists %d tools, want the derived %d", capability, len(listed.Tools), want)
		}
	}
}
