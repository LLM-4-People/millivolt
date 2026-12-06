package mcp

import (
	"net/http"
	"testing"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"
)

// reconcileCanned answers every internal route the registered surface can
// reach, so each tool executes end to end against the recording fake. The
// bodies are the same neutral fixtures the reach-the-proxy test uses; the
// throttle read names one provider with stored counts so a window-only
// set_throttle exercises its stored-count read, and the purge route answers
// the delete the preview authorized.
func reconcileCanned(proxy *fakeProxy) {
	proxy.json(http.MethodGet, schemaPath, `[{"value":"dev","requests":2}]`)
	proxy.json(http.MethodGet, bootstrapPath, minimalBootstrap)
	proxy.json(http.MethodGet, debugPath, liveDebugStatus)
	proxy.json(http.MethodGet, explorerPath, `{"dim":"provider","total":1,"groups":[{"name":"local"}],"rail":{},"scope":{}}`)
	proxy.json(http.MethodGet, chartPath, `{"now_ms":1,"from_ms":0,"bucket_ms":1,"buckets":[]}`)
	proxy.json(http.MethodGet, logPath, `{"records":[{"id":"r1"}],"more":false,"cursor_ms":1,"cursor_id":"r1"}`)
	proxy.respond(http.MethodGet, prometheusPat, cannedResponse{Status: 200, ContentType: "text/plain", Body: "x 1\n"})
	proxy.json(http.MethodGet, capturePath, `{"id":"c1","started_at":1}`)
	proxy.json(http.MethodGet, pausePath, `{"ok":true,"paused":false}`)
	proxy.json(http.MethodGet, throttlePath, `{"ok":true,"throttles":[{"provider":"local","requests":10,"tokens":0}],"known_providers":["local"]}`)
	proxy.json(http.MethodGet, quotaPath, `{"ok":true}`)
	proxy.json(http.MethodGet, restartPath, `{"ok":true,"available":true}`)
	proxy.json(http.MethodGet, configPath, `{"revision":"rev","values":{},"effective":{},"defaults":{},`+
		`"fields":[],"restart_required":[],"writable":true,"path":"/etc/millivolt/proxy.yaml"}`)
	proxy.json(http.MethodPost, pausePath, `{"ok":true,"paused":true}`)
	proxy.json(http.MethodPost, throttlePath, `{"ok":true,"throttles":[],"known_providers":["local"]}`)
	proxy.json(http.MethodPost, quotaPath, `{"ok":true}`)
	proxy.json(http.MethodPost, configPath, `{"saved":true,"values":{},"restart_required":[]}`)
	proxy.json(http.MethodPost, reloadPath, `{"ok":true,"restart_required":[]}`)
	proxy.json(http.MethodPost, purgeCountPat, `{"count":2}`)
	proxy.json(http.MethodPost, purgePath, `{"ok":true,"deleted":2}`)
	proxy.json(http.MethodPost, debugPath, `{"ok":true,"enabled":true,"sessions":[{"id":"s1","ran_ms":1,"captures":0}],`+
		`"known_clients":[],"known_providers":[],"known_models":[],"ttl":"168h","max_bytes":"1MiB"}`)
}

// scopedExecutionArguments picks, per tool, the arguments that exercise its
// WHOLE route declaration: the window-only throttle change performs the
// stored-count read, the revision-less config patch performs the pre-read,
// the model dimension folds through the bootstrap rule read, and purge
// carries the preview token its own preview issued on the same session.
func scopedExecutionArguments(t *testing.T, session *sdk.ClientSession, name string) map[string]any {
	t.Helper()
	switch name {
	case "docs_search":
		return map[string]any{"query": "operator token"}
	case "docs_read":
		return map[string]any{"path": "docs/mcp.md", "section": "tools"}
	case "query":
		return map[string]any{"sql": "SELECT 1", "max_rows": 5}
	case "explore":
		return map[string]any{"dim": "provider"}
	case "chart":
		return map[string]any{"window": "5"}
	case "records":
		return map[string]any{"limit": 10}
	case "audit_start":
		return map[string]any{"clients": []any{"dev"}, "confirm": auditConfirmStart}
	case "audit_stop":
		return map[string]any{"session_id": "s1"}
	case "audit_capture_get":
		return map[string]any{"record_id": "c1"}
	case "set_pause":
		return map[string]any{"paused": true, "all": true}
	case "set_throttle":
		return map[string]any{"provider": "local", "request_window": "1m"}
	case "resume_quota":
		return map[string]any{"provider": "local"}
	case "set_config":
		return map[string]any{"values": map[string]any{"history_size": 100}}
	case "values":
		return map[string]any{"dim": "model"}
	case "purge_preview":
		return map[string]any{"filter": map[string]any{"provider": "local"}}
	case "purge":
		preview := structured(t, call(t, session, "purge_preview",
			map[string]any{"filter": map[string]any{"provider": "local"}}))
		token, _ := preview["preview_token"].(string)
		if token == "" {
			t.Fatal("purge_preview returned no preview_token")
		}
		return map[string]any{
			"filter":        map[string]any{"provider": "local"},
			"confirmation":  PurgeConfirmation,
			"preview_token": token,
		}
	default:
		return map[string]any{}
	}
}

// TestScopedToolExecutionReconcilesRoutes is the GAP1 execution contract:
// EVERY registered tool runs end to end under exactly its derived capability
// grant, and the routes it actually calls reconcile with its toolRoutes
// declaration. An implementation that calls an undeclared route or selector
// re-creates the R1-10 hard-fail class (the derived grant misses the shape's
// capability and the gate refuses the call); a declaration that keeps a route
// the tool no longer calls is a dead policy row. Either drift reddens here
// instead of shipping green. The local-only docs tools must reach the proxy
// zero times.
//
// Reconciliation is exact in the call direction (every observed method, route
// AND selector is declared) and route-level in the reverse direction: a
// selector-shaped tool (explore) declares a fan of selector shapes for one
// route and exercises one of them per execution, so requiring every declared
// selector to be observed would flag the fan as dead rows. The route-level
// reverse still catches a dead route, and the selector totality contract
// (TestSelectorShapesAreTotalAndClassified) owns the per-selector coverage.
func TestScopedToolExecutionReconcilesRoutes(t *testing.T) {
	for _, name := range registeredToolNames {
		t.Run(name, func(t *testing.T) {
			proxy := newFakeProxy(t)
			reconcileCanned(proxy)
			service, err := NewServiceWithTransportAndScopes(proxy.origin(), testToken, defaultTestLimits(), nil, toolCapabilities[name])
			if err != nil {
				t.Fatal(err)
			}
			session := connect(t, service)
			arguments := scopedExecutionArguments(t, session, name)
			before := len(proxy.requests())
			result := call(t, session, name, arguments)
			if result.IsError {
				t.Fatalf("%s failed under its derived grant %v: %s",
					name, toolCapabilities[name].Strings(), textOf(t, result))
			}
			observed := map[RouteCall]bool{}
			observedRoutes := map[RouteCall]bool{}
			for _, request := range proxy.requests()[before:] {
				assertAuth(t, request)
				route := Route(request.Path)
				selector, ok := CallSelector(route, request.Query.Encode())
				if !ok {
					t.Fatalf("%s produced an ambiguous selector query on %s: %q", name, route, request.Query.Encode())
				}
				observed[RouteCall{Method: request.Method, Route: route, Selector: selector}] = true
				observedRoutes[RouteCall{Method: request.Method, Route: route}] = true
			}
			declared := map[RouteCall]bool{}
			declaredRoutes := map[RouteCall]bool{}
			for _, routeCall := range toolRoutes[name] {
				declared[routeCall] = true
				declaredRoutes[RouteCall{Method: routeCall.Method, Route: routeCall.Route}] = true
			}
			for routeCall := range observed {
				if !declared[routeCall] {
					t.Errorf("%s called %s %s (selector %q), which its declaration omits; the derived grant would miss the shape's capability",
						name, routeCall.Method, routeCall.Route, routeCall.Selector)
				}
			}
			for routeCall := range declaredRoutes {
				if !observedRoutes[routeCall] {
					t.Errorf("%s declares %s %s, which this execution never called; the declaration carries a dead route",
						name, routeCall.Method, routeCall.Route)
				}
			}
		})
	}
}
