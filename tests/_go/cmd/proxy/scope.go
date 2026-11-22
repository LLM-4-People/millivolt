package main

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"testing"

	"github.com/LLM-4-People/millivolt/internal/mcp"
	"github.com/LLM-4-People/millivolt/internal/plugins"
)

const scopeTestFullToken = "full-operator-fixture-credential"

// scopeTestStore loads one scoped credential through the real file boundary.
func scopeTestStore(t *testing.T, token string, scopes ...string) *plugins.Credentials {
	t.Helper()
	sum := sha256.Sum256([]byte(token))
	body := fmt.Sprintf(`{"credentials":[{"id":"analyzer","hash":%q,"scopes":[`, hex.EncodeToString(sum[:]))
	for i, scope := range scopes {
		if i > 0 {
			body += ","
		}
		body += fmt.Sprintf("%q", scope)
	}
	body += `]}]}`
	return scopeTestStoreFromJSON(t, body)
}

func scopeTestStoreFromJSON(t *testing.T, body string) *plugins.Credentials {
	t.Helper()
	path := filepath.Join(t.TempDir(), "credentials.json")
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	store, err := plugins.LoadCredentials(path)
	if err != nil {
		t.Fatal(err)
	}
	return store
}

func scopeTestHandler(store *plugins.Credentials) http.Handler {
	gate := newOperatorGateWithCredentials(scopeTestFullToken, store, nil)
	next := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	})
	return protectOperatorRequests(next, gate)
}

func requestWithToken(method, path, token string, internal bool) *http.Request {
	r := httptest.NewRequest(method, path, nil)
	r.Header.Set("Authorization", "Bearer "+token)
	if internal {
		r = r.WithContext(markInternalMCP(r.Context()))
	}
	return r
}

// TestScopedCredentialMCPBoundary is the containment table: a scoped Bearer
// is admitted on /mcp and on the unforgeable marked internal path with the
// required capability, and nowhere else. The dashboard plane, an unmapped
// operator route and a spoofed internal header all stay denied.
func TestScopedCredentialMCPBoundary(t *testing.T) {
	const scoped = "plugin-scoped-fixture-credential"
	h := scopeTestHandler(scopeTestStore(t, scoped, "read:metrics"))

	cases := []struct {
		name     string
		method   string
		path     string
		token    string
		internal bool
		want     int
	}{
		{"scoped MCP admitted", http.MethodPost, "/mcp", scoped, false, http.StatusOK},
		{"scoped direct metrics denied", http.MethodGet, "/metrics/bootstrap", scoped, false, http.StatusForbidden},
		{"scoped direct admin denied", http.MethodGet, "/admin/config", scoped, false, http.StatusForbidden},
		{"scoped dashboard denied", http.MethodGet, "/", scoped, false, http.StatusForbidden},
		{"scoped internal metrics admitted", http.MethodGet, "/metrics/bootstrap?fields=storage", scoped, true, http.StatusOK},
		{"scoped internal record-view denied", http.MethodGet, "/metrics/bootstrap?fields=live", scoped, true, http.StatusForbidden},
		{"scoped internal key-facet denied", http.MethodGet, "/metrics/agg/explorer?dim=key", scoped, true, http.StatusForbidden},
		{"scoped internal mutation denied", http.MethodPost, "/admin/pause", scoped, true, http.StatusForbidden},
		{"scoped internal ungranted read denied", http.MethodGet, "/metrics/query", scoped, true, http.StatusForbidden},
		{"scoped internal unmapped admin route denied", http.MethodGet, "/admin/plugins", scoped, true, http.StatusForbidden},
		{"scoped internal unmapped stream route denied", http.MethodGet, "/metrics/live/stream", scoped, true, http.StatusForbidden},
		{"scoped internal unmapped method denied", http.MethodPost, "/metrics/query", scoped, true, http.StatusForbidden},
		{"full token direct metrics admitted", http.MethodGet, "/metrics/bootstrap", scopeTestFullToken, false, http.StatusOK},
		{"full token internal mutation admitted", http.MethodPost, "/admin/pause", scopeTestFullToken, true, http.StatusOK},
		{"wrong token denied", http.MethodGet, "/metrics/bootstrap", "wrong-token", false, http.StatusUnauthorized},
		{"wrong token internal denied", http.MethodGet, "/metrics/bootstrap", "wrong-token", true, http.StatusUnauthorized},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, requestWithToken(tc.method, tc.path, tc.token, tc.internal))
			if rec.Code != tc.want {
				t.Fatalf("status = %d, want %d: %s", rec.Code, tc.want, rec.Body.String())
			}
		})
	}

	// A scoped admission never mints the dashboard session cookie, on /mcp
	// or on a marked internal call.
	for _, path := range []string{"/mcp", "/metrics/bootstrap?fields=storage"} {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, requestWithToken(http.MethodGet, path, scoped, path != "/mcp"))
		if set := rec.Header().Values("Set-Cookie"); len(set) != 0 {
			t.Fatalf("scoped admission on %s minted a cookie: %q", path, set)
		}
	}
}

// TestInternalRouteScopeIsTheOwnerTable drives EVERY entry of the capability
// owner's route table through the gate-facing delegation, plus the unmapped
// shapes: the gate reads the same single source the tool boundary is derived
// from, and nothing outside it is mapped. Each selector-shaped entry is
// presented with its own selector value, so the gate resolves the exact shape
// the table keys, not the route's default.
func TestInternalRouteScopeIsTheOwnerTable(t *testing.T) {
	requirements := mcp.RouteRequirements()
	if len(requirements) == 0 {
		t.Fatal("the capability owner exposes no route requirements")
	}
	for call, required := range requirements {
		got, ok := internalRouteScope(httptest.NewRequest(call.Method, scopedTarget(call), nil))
		if !ok || !sameCapabilitySet(got, required) {
			t.Errorf("internalRouteScope(%s %s selector %q) = %v, %v; want %v",
				call.Method, call.Route, call.Selector, got.Strings(), ok, required.Strings())
		}
	}
	for _, r := range []*http.Request{
		httptest.NewRequest(http.MethodGet, "/v1/models", nil),
		httptest.NewRequest(http.MethodGet, "/admin/plugins", nil),
		httptest.NewRequest(http.MethodPost, "/metrics/query", nil),
		httptest.NewRequest(http.MethodDelete, "/admin/config", nil),
		// Unknown selectors and the empty explorer selector stay unmapped.
		httptest.NewRequest(http.MethodGet, "/metrics/bootstrap?fields=bogus", nil),
		httptest.NewRequest(http.MethodGet, "/metrics/agg/explorer?dim=bogus", nil),
		httptest.NewRequest(http.MethodGet, "/metrics/agg/explorer", nil),
		// A repeated selector is ambiguous, never first-wins.
		httptest.NewRequest(http.MethodGet, "/metrics/bootstrap?fields=live&fields=storage", nil),
		httptest.NewRequest(http.MethodGet, "/metrics/agg/explorer?dim=key&dim=provider", nil),
	} {
		if _, ok := internalRouteScope(r); ok {
			t.Errorf("internalRouteScope(%s %s) must stay unmapped", r.Method, r.URL.Path)
		}
	}
}

// scopedTarget renders one call shape as the request target the gate reads: the
// route plus its selector under the owner's selector key. A shape with no
// selector (or an empty one) is the bare route.
func scopedTarget(call mcp.RouteCall) string {
	target := string(call.Route)
	if key := mcp.RouteSelectorKey(call.Route); key != "" && call.Selector != "" {
		target += "?" + key + "=" + url.QueryEscape(call.Selector)
	}
	return target
}

// sameCapabilitySet compares two required sets by membership in both directions.
func sameCapabilitySet(a, b mcp.CapabilitySet) bool {
	return len(a) == len(b) && a.AllowsAll(b) && b.AllowsAll(a)
}

// TestScopedInternalAdmissionIsOwnerDerived presents, for every mapped call
// shape, a credential holding exactly the required set (admitted) and, for each
// member, a credential missing that member (denied), plus a credential holding a
// different capability (denied). The table is the owner's whole route set, not a
// hand-picked subset, so a new route, selector or changed requirement is
// exercised the moment it lands, and every member of a multi-capability data
// class is proven load-bearing. The gate's open-path exemption precedes
// admission, so the open probes in the closed set (healthz, readyz) are pinned
// as public: they need no credential at all and the capability table is never
// consulted for them. Which shapes are enforced is derived from gatedPath, the
// same owner the gate reads.
func TestScopedInternalAdmissionIsOwnerDerived(t *testing.T) {
	vocabulary := mcp.Vocabulary()
	// Each variant gets its own one-credential store: the credential file caps
	// at 64 entries, and the whole table with its drop variants exceeds that.
	const token = "scoped-admission-fixture-credential"
	handlerFor := func(t *testing.T, scopes mcp.CapabilitySet) http.Handler {
		t.Helper()
		sum := sha256.Sum256([]byte(token))
		encoded, err := json.Marshal(scopes.Strings())
		if err != nil {
			t.Fatal(err)
		}
		body := fmt.Sprintf(`{"credentials":[{"id":"probe","hash":%q,"scopes":%s}]}`, hex.EncodeToString(sum[:]), encoded)
		return scopeTestHandler(scopeTestStoreFromJSON(t, body))
	}
	present := func(t *testing.T, h http.Handler, call mcp.RouteCall) int {
		t.Helper()
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, requestWithToken(call.Method, scopedTarget(call), token, true))
		return rec.Code
	}
	for call, required := range mcp.RouteRequirements() {
		t.Run(string(call.Route)+" "+call.Method+" "+call.Selector, func(t *testing.T) {
			if !gatedPath(string(call.Route)) {
				// Open probe: admitted with no credential, whatever the table
				// maps, because the gate never reaches admission.
				rec := httptest.NewRecorder()
				handlerFor(t, required).ServeHTTP(rec, httptest.NewRequest(call.Method, scopedTarget(call), nil))
				if rec.Code != http.StatusOK {
					t.Fatalf("open probe %s %s: status = %d, want the public 200", call.Method, call.Route, rec.Code)
				}
				return
			}
			if code := present(t, handlerFor(t, required), call); code != http.StatusOK {
				t.Fatalf("grant %v on %s %s selector %q: status = %d, want 200", required.Strings(), call.Method, call.Route, call.Selector, code)
			}
			// Every member is load-bearing: without it the call is refused. A
			// single-member set drops to a different capability rather than an
			// empty grant, which the denial arm below also covers.
			for capability := range required {
				narrower := mcp.CapabilitySet{}
				for other := range required {
					if other != capability {
						narrower[other] = true
					}
				}
				if len(narrower) == 0 {
					for _, candidate := range vocabulary {
						if candidate != capability {
							narrower[candidate] = true
							break
						}
					}
				}
				if code := present(t, handlerFor(t, narrower), call); code != http.StatusForbidden {
					t.Fatalf("without %q on %s %s selector %q (requires %v): status = %d, want 403",
						capability, call.Method, call.Route, call.Selector, required.Strings(), code)
				}
			}
			// A completely different capability is refused too.
			for _, candidate := range vocabulary {
				if !required[candidate] {
					if code := present(t, handlerFor(t, mcp.CapabilitySet{candidate: true}), call); code != http.StatusForbidden {
						t.Fatalf("grant %q on %s %s selector %q (requires %v): status = %d, want 403",
							candidate, call.Method, call.Route, call.Selector, required.Strings(), code)
					}
					break
				}
			}
		})
	}
}

// TestScopedSelectorEnforcementAtCallTime pins the selector elevation the
// admission union cannot express: a metrics-only credential keeps explore and
// the aggregate bootstrap views, but the records-class shapes (explorer dim=key,
// bootstrap fields=live/default) are refused at call time, and a records-only
// credential reaches the record rows but not the metrics-only views. The full
// operator token reaches every shape. This is the H6 data-class gate exercised
// through the real operator gate, not the registration derivation.
func TestScopedSelectorEnforcementAtCallTime(t *testing.T) {
	const metricsToken = "scoped-selector-metrics-fixture"
	const recordsToken = "scoped-selector-records-fixture"
	const bothToken = "scoped-selector-both-fixture"
	entry := func(id, token string, scopes ...string) string {
		sum := sha256.Sum256([]byte(token))
		encoded, err := json.Marshal(scopes)
		if err != nil {
			t.Fatal(err)
		}
		return fmt.Sprintf(`{"id":%q,"hash":%q,"scopes":%s}`, id, hex.EncodeToString(sum[:]), encoded)
	}
	store := scopeTestStoreFromJSON(t, `{"credentials":[`+
		entry("metrics", metricsToken, "read:metrics")+`,`+
		entry("records", recordsToken, "read:records")+`,`+
		entry("both", bothToken, "read:metrics", "read:records")+`]}`)
	h := scopeTestHandler(store)
	do := func(method, target, token string) int {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, requestWithToken(method, target, token, true))
		return rec.Code
	}
	for _, tc := range []struct {
		name   string
		target string
		token  string
		want   int
	}{
		{"metrics keeps aggregate facet", "/metrics/agg/explorer?dim=provider", metricsToken, http.StatusOK},
		{"metrics refused key facet", "/metrics/agg/explorer?dim=key", metricsToken, http.StatusForbidden},
		{"metrics keeps storage view", "/metrics/bootstrap?fields=storage", metricsToken, http.StatusOK},
		{"metrics keeps model_canon view", "/metrics/bootstrap?fields=model_canon", metricsToken, http.StatusOK},
		{"metrics refused live view", "/metrics/bootstrap?fields=live", metricsToken, http.StatusForbidden},
		{"metrics refused default view", "/metrics/bootstrap", metricsToken, http.StatusForbidden},
		{"records reaches key facet", "/metrics/agg/explorer?dim=key", recordsToken, http.StatusOK},
		{"records refused aggregate facet", "/metrics/agg/explorer?dim=provider", recordsToken, http.StatusForbidden},
		{"records refused live view (needs metrics too)", "/metrics/bootstrap?fields=live", recordsToken, http.StatusForbidden},
		{"records refused storage view", "/metrics/bootstrap?fields=storage", recordsToken, http.StatusForbidden},
		{"both reaches key facet", "/metrics/agg/explorer?dim=key", bothToken, http.StatusOK},
		{"both reaches live view", "/metrics/bootstrap?fields=live", bothToken, http.StatusOK},
		{"both reaches storage view", "/metrics/bootstrap?fields=storage", bothToken, http.StatusOK},
		{"full token reaches key facet", "/metrics/agg/explorer?dim=key", scopeTestFullToken, http.StatusOK},
		{"full token reaches live view", "/metrics/bootstrap?fields=live", scopeTestFullToken, http.StatusOK},
		{"unknown selector refused even for both", "/metrics/bootstrap?fields=bogus", bothToken, http.StatusForbidden},
		{"unknown facet refused even for both", "/metrics/agg/explorer?dim=bogus", bothToken, http.StatusForbidden},
		{"ambiguous selector refused even for both", "/metrics/bootstrap?fields=live&fields=storage", bothToken, http.StatusForbidden},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if code := do(http.MethodGet, tc.target, tc.token); code != tc.want {
				t.Fatalf("%s: status = %d, want %d", tc.target, code, tc.want)
			}
		})
	}
}

// TestSpoofedInternalHeaderIsIgnored pins that the internal mark is a context
// value only: a header an external client can set never opens the internal
// path for a scoped credential.
func TestSpoofedInternalHeaderIsIgnored(t *testing.T) {
	const scoped = "plugin-scoped-fixture-credential"
	h := scopeTestHandler(scopeTestStore(t, scoped, "read:metrics"))
	r := httptest.NewRequest(http.MethodGet, "/metrics/bootstrap", nil)
	r.Header.Set("Authorization", "Bearer "+scoped)
	r.Header.Set("X-Millivolt-Internal-MCP", "1")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, r)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("spoofed internal header status = %d, want 403", rec.Code)
	}
}

// TestAuthorizeMCPScopes pins the endpoint's one admission read: the full
// token yields the nil superset, a scoped token yields exactly its grant, and
// a wrong or absent credential (or an unarmed plane) never authorizes.
func TestAuthorizeMCPScopes(t *testing.T) {
	const scoped = "plugin-scoped-fixture-credential"
	gate := newOperatorGateWithCredentials(scopeTestFullToken, scopeTestStore(t, scoped, "read:metrics"), nil)

	token, scopes, ok := gate.authorizeMCP(requestWithToken(http.MethodPost, "/mcp", scopeTestFullToken, false))
	if !ok || token != scopeTestFullToken || !scopes.Allows(mcp.CapabilityAdminHistory) {
		t.Fatalf("full token: ok=%v scopes=%v", ok, scopes.Strings())
	}
	token, scopes, ok = gate.authorizeMCP(requestWithToken(http.MethodPost, "/mcp", scoped, false))
	if !ok || token != scoped || !scopes.Allows(mcp.CapabilityMetrics) || scopes.Allows(mcp.CapabilityAdminHistory) {
		t.Fatalf("scoped token: ok=%v scopes=%v", ok, scopes.Strings())
	}
	if _, _, ok := gate.authorizeMCP(requestWithToken(http.MethodPost, "/mcp", "wrong-token", false)); ok {
		t.Fatal("wrong token must not authorize")
	}
	if _, _, ok := gate.authorizeMCP(httptest.NewRequest(http.MethodPost, "/mcp", nil)); ok {
		t.Fatal("a credential-less request must not authorize")
	}
	unarmed := newOperatorGateWithCredentials("", scopeTestStore(t, scoped, "read:metrics"), nil)
	if _, _, ok := unarmed.authorizeMCP(requestWithToken(http.MethodPost, "/mcp", scoped, false)); ok {
		t.Fatal("an unarmed plane must not authorize a scoped credential")
	}
}

// TestScopedAdmissionIsLockoutNeutral is the R1-16 regression. A scoped
// credential is design-distributed to third-party plugin code: if its
// admission cleared the operator brute-force budget (the PR called
// success(ip) before the capability check), an attacker could alternate
// scoped requests with operator-token guesses from one address and reset the
// escalating lockout forever. Scoped admission must neither clear nor burn
// the budget: wrong operator guesses accumulate through interleaved scoped
// successes, the lockout denies the operator plane while scoped /mcp keeps
// working, and only a correct operator credential clears the history.
func TestScopedAdmissionIsLockoutNeutral(t *testing.T) {
	const scoped = "plugin-scoped-fixture-credential"
	gate := newOperatorGateWithCredentials(scopeTestFullToken, scopeTestStore(t, scoped, "read:metrics"), nil)
	h := protectOperatorRequests(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}), gate)
	do := func(r *http.Request) int {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, r)
		return rec.Code
	}

	// Alternate scoped successes with wrong operator guesses. The scoped
	// requests must not reset the failure count the guesses accumulate.
	for i := 0; i < authFailureThreshold; i++ {
		if code := do(requestWithToken(http.MethodPost, "/mcp", scoped, false)); code != http.StatusOK {
			t.Fatalf("scoped request %d: status = %d, want 200", i, code)
		}
		if code := do(requestWithToken(http.MethodGet, "/metrics/bootstrap", "wrong-operator-guess", false)); code != http.StatusUnauthorized {
			t.Fatalf("wrong guess %d: status = %d, want 401", i, code)
		}
	}
	// The budget crossed the threshold: the next wrong guess is locked out
	// even though every second request was a valid scoped admission.
	if code := do(requestWithToken(http.MethodGet, "/metrics/bootstrap", "wrong-operator-guess", false)); code != http.StatusTooManyRequests {
		t.Fatalf("after %d interleaved guesses: status = %d, want the 429 lockout (a scoped success cleared the budget)", authFailureThreshold, code)
	}
	// The lockout is operator-plane only: the scoped credential keeps working.
	if code := do(requestWithToken(http.MethodPost, "/mcp", scoped, false)); code != http.StatusOK {
		t.Fatalf("scoped /mcp while locked: status = %d, want 200", code)
	}
	// A correct operator credential is proof, not a guess: it is admitted
	// through the lockout and clears the history.
	if code := do(requestWithToken(http.MethodGet, "/metrics/bootstrap", scopeTestFullToken, false)); code != http.StatusOK {
		t.Fatalf("correct operator token while locked: status = %d, want 200", code)
	}
	if code := do(requestWithToken(http.MethodGet, "/metrics/bootstrap", "wrong-operator-guess", false)); code != http.StatusUnauthorized {
		t.Fatalf("after the operator cleared the budget: status = %d, want 401 (fresh budget)", code)
	}
}

// TestScopedAdmissionDoesNotBurnTheBudget pins the other half of neutrality:
// scoped traffic - admitted /mcp calls, containment 403s and narrow-capability
// 403s on marked internal calls - is not a credential guess, so it never
// counts toward the operator lockout.
func TestScopedAdmissionDoesNotBurnTheBudget(t *testing.T) {
	const scoped = "plugin-scoped-fixture-credential"
	gate := newOperatorGateWithCredentials(scopeTestFullToken, scopeTestStore(t, scoped, "read:metrics"), nil)
	h := protectOperatorRequests(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}), gate)
	do := func(r *http.Request) int {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, r)
		return rec.Code
	}
	for i := 0; i < authFailureThreshold*2; i++ {
		if code := do(requestWithToken(http.MethodPost, "/mcp", scoped, false)); code != http.StatusOK {
			t.Fatalf("scoped /mcp %d: status = %d", i, code)
		}
		if code := do(requestWithToken(http.MethodGet, "/admin/config", scoped, false)); code != http.StatusForbidden {
			t.Fatalf("scoped containment %d: status = %d", i, code)
		}
		if code := do(requestWithToken(http.MethodPost, "/admin/pause", scoped, true)); code != http.StatusForbidden {
			t.Fatalf("scoped narrow internal %d: status = %d", i, code)
		}
	}
	// The first wrong operator guess is still a plain 401: no scoped request
	// burned the budget.
	if code := do(requestWithToken(http.MethodGet, "/metrics/bootstrap", "wrong-operator-guess", false)); code != http.StatusUnauthorized {
		t.Fatalf("first wrong guess after scoped traffic: status = %d, want 401 (scoped traffic burned the budget)", code)
	}
}
