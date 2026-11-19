package main

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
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

// scopeTestVocabularyStore loads one credential per canonical capability, so
// the owner-derived admission table can present the exact grant each route
// requires (and a different one) without hand-picking routes or scopes.
func scopeTestVocabularyStore(t *testing.T) (*plugins.Credentials, map[mcp.Capability]string) {
	t.Helper()
	vocabulary := mcp.Vocabulary()
	tokens := make(map[mcp.Capability]string, len(vocabulary))
	entries := make([]string, 0, len(vocabulary))
	for i, capability := range vocabulary {
		token := fmt.Sprintf("scoped-vocabulary-fixture-credential-%d", i)
		tokens[capability] = token
		sum := sha256.Sum256([]byte(token))
		entries = append(entries, fmt.Sprintf(`{"id":"cap-%d","hash":%q,"scopes":[%q]}`,
			i, hex.EncodeToString(sum[:]), string(capability)))
	}
	store := scopeTestStoreFromJSON(t, `{"credentials":[`+strings.Join(entries, ",")+`]}`)
	return store, tokens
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
		{"scoped internal metrics admitted", http.MethodGet, "/metrics/bootstrap", scoped, true, http.StatusOK},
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
	for _, path := range []string{"/mcp", "/metrics/bootstrap"} {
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
// from, and nothing outside it is mapped.
func TestInternalRouteScopeIsTheOwnerTable(t *testing.T) {
	requirements := mcp.RouteRequirements()
	if len(requirements) == 0 {
		t.Fatal("the capability owner exposes no route requirements")
	}
	for call, capability := range requirements {
		got, ok := internalRouteScope(httptest.NewRequest(call.Method, string(call.Route), nil))
		if !ok || got != capability {
			t.Errorf("internalRouteScope(%s %s) = %q, %v; want %q", call.Method, call.Route, got, ok, capability)
		}
	}
	for _, r := range []*http.Request{
		httptest.NewRequest(http.MethodGet, "/v1/models", nil),
		httptest.NewRequest(http.MethodGet, "/admin/plugins", nil),
		httptest.NewRequest(http.MethodPost, "/metrics/query", nil),
		httptest.NewRequest(http.MethodDelete, "/admin/config", nil),
	} {
		if _, ok := internalRouteScope(r); ok {
			t.Errorf("internalRouteScope(%s %s) must stay unmapped", r.Method, r.URL.Path)
		}
	}
}

// TestScopedInternalAdmissionIsOwnerDerived presents, for every mapped call
// shape, the exact capability it requires (admitted) and a different single
// capability (denied). The table is the owner's whole route set, not a
// hand-picked subset, so a new route or a changed requirement is exercised
// the moment it lands. The gate's open-path exemption precedes admission, so
// the open probes in the closed set (healthz, readyz) are pinned as public:
// they need no credential at all and the capability table is never consulted
// for them. Which shapes are enforced is derived from gatedPath, the same
// owner the gate reads.
func TestScopedInternalAdmissionIsOwnerDerived(t *testing.T) {
	store, tokens := scopeTestVocabularyStore(t)
	h := scopeTestHandler(store)
	vocabulary := mcp.Vocabulary()
	for call, capability := range mcp.RouteRequirements() {
		t.Run(string(call.Route)+" "+call.Method, func(t *testing.T) {
			if !gatedPath(string(call.Route)) {
				// Open probe: admitted with no credential, whatever the
				// table maps, because the gate never reaches admission.
				rec := httptest.NewRecorder()
				h.ServeHTTP(rec, httptest.NewRequest(call.Method, string(call.Route), nil))
				if rec.Code != http.StatusOK {
					t.Fatalf("open probe %s %s: status = %d, want the public 200", call.Method, call.Route, rec.Code)
				}
				return
			}
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, requestWithToken(call.Method, string(call.Route), tokens[capability], true))
			if rec.Code != http.StatusOK {
				t.Fatalf("grant %q on %s %s: status = %d, want 200: %s", capability, call.Method, call.Route, rec.Code, rec.Body.String())
			}
			var other mcp.Capability
			for _, candidate := range vocabulary {
				if candidate != capability {
					other = candidate
					break
				}
			}
			rec = httptest.NewRecorder()
			h.ServeHTTP(rec, requestWithToken(call.Method, string(call.Route), tokens[other], true))
			if rec.Code != http.StatusForbidden {
				t.Fatalf("grant %q on %s %s (requires %q): status = %d, want 403", other, call.Method, call.Route, capability, rec.Code)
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
