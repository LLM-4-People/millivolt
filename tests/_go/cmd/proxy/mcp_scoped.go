package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/LLM-4-People/millivolt/internal/config"
	"github.com/LLM-4-People/millivolt/internal/mcp"
)

// scopedSurface lists what the production scoped constructor registers for
// one grant, so the endpoint comparison reads the real derived surface
// instead of a hand-picked tool list.
func scopedSurface(t *testing.T, grant mcp.CapabilitySet) map[string]bool {
	t.Helper()
	service, err := mcp.NewServiceWithTransportAndScopes(mcp.InProcessOrigin, mcpEndpointToken, mcp.LimitsFromConfig(config.Default()), http.DefaultTransport, grant)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	server := mcp.NewServer(service)
	serverTransport, clientTransport := sdk.NewInMemoryTransports()
	if _, err := server.Connect(ctx, serverTransport, nil); err != nil {
		t.Fatal(err)
	}
	session, err := sdk.NewClient(&sdk.Implementation{Name: "scoped-registry-probe", Version: "0.0.0"}, nil).
		Connect(ctx, clientTransport, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { session.Close() })
	listed, err := session.ListTools(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	return toolNameSet(listed)
}

// TestMCPHTTPEndpointScopedCredentials drives the whole scoped chain through
// the real operator mux and gate: a scoped Bearer initializes on /mcp, its
// tools/list is exactly the derived grant plus the local-only docs tools, a
// granted tool's internal call passes the gate's route enforcement with the
// caller's own credential, an ungranted tool is absent, and alternating
// credentials (full operator and two different grants) never share a cached
// server. The single-entry cache thrashes under the alternation; correctness
// is the property under test, not reuse.
func TestMCPHTTPEndpointScopedCredentials(t *testing.T) {
	const metricsToken = "scoped-metrics-fixture-credential"
	const recordsToken = "scoped-records-fixture-credential"
	const bothToken = "scoped-metrics-records-fixture-credential"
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
	gate := newOperatorGateWithCredentials(mcpEndpointToken, store, nil)
	mux, handler := newOperatorMux(gate, config.Default())

	var escaped atomic.Bool
	mux.HandleFunc("/metrics/prometheus", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		io.WriteString(w, "millivolt_fixture_metric 1\n")
	})
	mux.HandleFunc("/metrics/bootstrap", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, `{"seq":1,"feed_id":"f","counters":{"in_flight":0,"total_requests":0,"total_errors":0},`+
			`"storage":{"enabled":false,"dropped":0},"records":[]}`)
	})
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		escaped.Store(true)
		w.WriteHeader(http.StatusNoContent)
	})
	endpoint := httptest.NewServer(handler)
	t.Cleanup(endpoint.Close)

	metricsGrant, err := mcp.ParseCapabilities([]string{"read:metrics"})
	if err != nil {
		t.Fatal(err)
	}
	recordsGrant, err := mcp.ParseCapabilities([]string{"read:records"})
	if err != nil {
		t.Fatal(err)
	}
	bothGrant, err := mcp.ParseCapabilities([]string{"read:metrics", "read:records"})
	if err != nil {
		t.Fatal(err)
	}

	// A scoped initialize mints no dashboard cookie.
	initialize := `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"probe","version":"0"}}}`
	request, err := http.NewRequest(http.MethodPost, endpoint.URL+"/mcp", strings.NewReader(initialize))
	if err != nil {
		t.Fatal(err)
	}
	request.Header.Set("Authorization", "Bearer "+metricsToken)
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("Accept", "application/json, text/event-stream")
	response, err := http.DefaultClient.Do(request)
	if err != nil {
		t.Fatal(err)
	}
	body, err := io.ReadAll(response.Body)
	response.Body.Close()
	if err != nil {
		t.Fatal(err)
	}
	if response.StatusCode != http.StatusOK || !strings.Contains(string(body), "serverInfo") {
		t.Fatalf("scoped initialize: status = %d, body = %q", response.StatusCode, body)
	}
	if set := response.Header.Values("Set-Cookie"); len(set) != 0 {
		t.Fatalf("scoped /mcp minted a dashboard cookie: %q", set)
	}

	// Alternate credentials against the one endpoint: each listing must be
	// exactly its own derived surface, never the previous caller's. The full
	// operator row also pins that the scoped layer left the full surface
	// unchanged.
	for _, tc := range []struct {
		token string
		grant mcp.CapabilitySet
	}{
		{metricsToken, metricsGrant},
		{mcpEndpointToken, mcp.AllCapabilities()},
		{recordsToken, recordsGrant},
		{bothToken, bothGrant},
		{metricsToken, metricsGrant},
	} {
		session := connectMCPHTTP(t, endpoint.URL+"/mcp", tc.token)
		listed, err := session.ListTools(context.Background(), nil)
		if err != nil {
			t.Fatal(err)
		}
		if got, want := toolNameSet(listed), scopedSurface(t, tc.grant); !maps.Equal(got, want) {
			t.Fatalf("credential %q: tools/list = %v, want the derived surface %v", tc.token, got, want)
		}
	}

	// A granted tool executes through the marked internal path: the gate
	// re-validates the scoped Bearer and the derived route table admits the
	// call. prometheus needs read:metrics, which the metrics grant holds.
	session := connectMCPHTTP(t, endpoint.URL+"/mcp", metricsToken)
	document := mcpStructured(t, mcpCall(t, session, "prometheus", map[string]any{}))
	if lines, ok := document["lines"].(float64); !ok || lines < 1 {
		t.Fatalf("scoped prometheus result = %v, want at least one line", document)
	}
	// snapshot returns record rows, so it needs read:records too: the
	// metrics-only surface does not register it and the SDK refuses the call.
	if _, err := session.CallTool(context.Background(), &sdk.CallToolParams{Name: "snapshot", Arguments: map[string]any{}}); err == nil {
		t.Fatal("snapshot must not be callable on a read:metrics-only surface (it returns record rows)")
	}
	// An ungranted tool is not registered: the SDK refuses the call.
	if _, err := session.CallTool(context.Background(), &sdk.CallToolParams{Name: "query", Arguments: map[string]any{"sql": "SELECT 1"}}); err == nil {
		t.Fatal("an ungranted tool must not be callable on the scoped surface")
	}
	// explore IS registered for metrics-only (its admission is the aggregate
	// surface), but the key facet groups by key_hash, a records-class elevation:
	// the gate refuses the internal call at call time, so the tool returns an
	// error result and no key hash ever reaches the caller.
	keyFacet, err := session.CallTool(context.Background(), &sdk.CallToolParams{Name: "explore", Arguments: map[string]any{"dim": "key"}})
	if err != nil {
		t.Fatalf("explore dim=key transport: %v", err)
	}
	if !keyFacet.IsError {
		t.Fatalf("explore dim=key must be refused for read:metrics-only, got: %+v", keyFacet)
	}
	// With read:metrics AND read:records the snapshot executes end to end: the
	// gate admits the bootstrap fields=live internal call under the combined grant.
	bothSession := connectMCPHTTP(t, endpoint.URL+"/mcp", bothToken)
	snapshot := mcpStructured(t, mcpCall(t, bothSession, "snapshot", map[string]any{}))
	if _, ok := snapshot["seq"]; !ok {
		t.Fatalf("scoped snapshot result = %v, want the live snapshot", snapshot)
	}
	if escaped.Load() {
		t.Fatal("a scoped internal call escaped to the inference catch-all")
	}

	// Containment outside /mcp: the same scoped credential is denied on the
	// dashboard plane even though it just served tools.
	direct, err := http.NewRequest(http.MethodGet, endpoint.URL+"/admin/config", nil)
	if err != nil {
		t.Fatal(err)
	}
	direct.Header.Set("Authorization", "Bearer "+metricsToken)
	directResponse, err := http.DefaultClient.Do(direct)
	if err != nil {
		t.Fatal(err)
	}
	io.Copy(io.Discard, directResponse.Body)
	directResponse.Body.Close()
	if directResponse.StatusCode != http.StatusForbidden {
		t.Fatalf("scoped direct /admin/config: status = %d, want 403", directResponse.StatusCode)
	}
}

// TestMCPHTTPEndpointScopedToolExecution drives the four proven-failure
// tools and the two derivation-exposed ones (GAP1, R1-10) end to end through
// the real operator mux and gate: each credential holds exactly its tool's
// derived union, read from the capability owner, and every internal call the
// tool makes passes the gate's route enforcement with the caller's own
// credential. Before the derived boundary these tools hard-failed under
// their own grants; a regression in the derivation, the registration or the
// gate reddens here instead of shipping green.
func TestMCPHTTPEndpointScopedToolExecution(t *testing.T) {
	tools := []struct {
		name    string
		args    map[string]any
		wantKey string
	}{
		{"describe", map[string]any{}, "schema"},
		{"operator_state", map[string]any{}, "pause"},
		{"audit_captures_list", map[string]any{}, "records"},
		{"set_config", map[string]any{"values": map[string]any{"history_size": 100}}, "saved"},
		{"set_throttle", map[string]any{"provider": "local", "request_window": "1m"}, "state"},
		{"values", map[string]any{"dim": "model"}, "values"},
	}
	requirements := mcp.ToolRequirements()
	entries := make([]string, 0, len(tools))
	tokens := make(map[string]string, len(tools))
	for i, tc := range tools {
		token := fmt.Sprintf("scoped-execution-fixture-credential-%d", i)
		tokens[tc.name] = token
		sum := sha256.Sum256([]byte(token))
		scopes, err := json.Marshal(requirements[tc.name].Strings())
		if err != nil {
			t.Fatal(err)
		}
		entries = append(entries, fmt.Sprintf(`{"id":"exec-%d","hash":%q,"scopes":%s}`,
			i, hex.EncodeToString(sum[:]), scopes))
	}
	store := scopeTestStoreFromJSON(t, `{"credentials":[`+strings.Join(entries, ",")+`]}`)
	gate := newOperatorGateWithCredentials(mcpEndpointToken, store, nil)
	mux, handler := newOperatorMux(gate, config.Default())

	var escaped atomic.Bool
	answer := func(path, body string) {
		mux.HandleFunc(path, func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			io.WriteString(w, body)
		})
	}
	// Storage reads enabled so describe's schema probe, the capture listing
	// and the model fold all exercise their query routes.
	answer("/metrics/bootstrap", `{"seq":1,"feed_id":"f","counters":{"in_flight":0,"total_requests":0,"total_errors":0},`+
		`"storage":{"enabled":true,"dropped":0},"records":[]}`)
	answer("/metrics/query", `[{"value":"dev","requests":2}]`)
	answer("/admin/debug", `{"ok":true,"enabled":false,"sessions":[],"known_clients":["dev"],`+
		`"known_providers":["local"],"known_models":[],"ttl":"168h","max_bytes":"1MiB"}`)
	answer("/admin/pause", `{"ok":true,"paused":false}`)
	answer("/admin/quota", `{"ok":true}`)
	answer("/admin/restart", `{"ok":true,"available":true}`)
	mux.HandleFunc("/admin/throttle", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.Method == http.MethodPost {
			io.WriteString(w, `{"ok":true,"throttles":[],"known_providers":["local"]}`)
			return
		}
		io.WriteString(w, `{"ok":true,"throttles":[{"provider":"local","requests":10,"tokens":0}],"known_providers":["local"]}`)
	})
	mux.HandleFunc("/admin/config", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.Method == http.MethodPost {
			io.WriteString(w, `{"saved":true,"values":{},"restart_required":[]}`)
			return
		}
		io.WriteString(w, `{"revision":"rev","values":{},"effective":{},"defaults":{},`+
			`"fields":[],"restart_required":[],"writable":true,"path":"/etc/millivolt/proxy.yaml"}`)
	})
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		escaped.Store(true)
		w.WriteHeader(http.StatusNoContent)
	})
	endpoint := httptest.NewServer(handler)
	t.Cleanup(endpoint.Close)

	for _, tc := range tools {
		t.Run(tc.name, func(t *testing.T) {
			session := connectMCPHTTP(t, endpoint.URL+"/mcp", tokens[tc.name])
			document := mcpStructured(t, mcpCall(t, session, tc.name, tc.args))
			if _, ok := document[tc.wantKey]; !ok {
				t.Fatalf("%s under its derived grant %v: output has no %q key: %v",
					tc.name, requirements[tc.name].Strings(), tc.wantKey, document)
			}
		})
	}
	if escaped.Load() {
		t.Fatal("a scoped internal call escaped to the inference catch-all")
	}
}

// TestMCPScopedTokenMinimumLengthAdmission is the R6-C22 regression for the
// documented scoped-token length band (mcp.OperatorTokenMinLen bytes when
// presented). The credential store compares digests only, so a token shorter
// than the band whose digest is in the file must still be refused at the
// admission read; the full operator token is length-checked at boot. R7-C4:
// the minimum is enforced at the store read, so the outer gate and the session
// handshake classify a short listed token exactly as an unknown token of the
// same length (401, one burned failure), never as a known credential.
func TestMCPScopedTokenMinimumLengthAdmission(t *testing.T) {
	entry := func(id, token string) string {
		sum := sha256.Sum256([]byte(token))
		return fmt.Sprintf(`{"id":%q,"hash":%q,"scopes":["read:metrics"]}`, id, hex.EncodeToString(sum[:]))
	}
	one := "x"
	short := strings.Repeat("s", mcp.OperatorTokenMinLen-1)
	band := strings.Repeat("b", mcp.OperatorTokenMinLen)
	store := scopeTestStoreFromJSON(t, `{"credentials":[`+
		entry("one", one)+`,`+entry("short", short)+`,`+entry("band", band)+`]}`)
	gate := newOperatorGateWithCredentials(mcpEndpointToken, store, nil)
	for _, tc := range []struct {
		name     string
		token    string
		admitted bool
	}{
		{"one byte", one, false},
		{"one below the band", short, false},
		{"at the band", band, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			request := httptest.NewRequest(http.MethodPost, "/mcp", nil)
			request.Header.Set("Authorization", "Bearer "+tc.token)
			_, _, ok := gate.authorizeMCP(request)
			if ok != tc.admitted {
				t.Fatalf("token of %d bytes admitted = %t, want %t", len(tc.token), ok, tc.admitted)
			}
		})
	}

	// The outer gate and the session handshake read the store directly. For
	// each, the listed short token and an unknown token of the same length
	// must produce the same status and the same burned count: 401, one burned
	// failure, so the next authFailureThreshold-1 wrong guesses answer 401
	// and the one after that is locked out. Every probe uses a fresh gate so
	// each budget is observed alone.
	unknown := strings.Repeat("u", mcp.OperatorTokenMinLen-1)
	newGate := func() *operatorGate {
		return newOperatorGateWithCredentials(mcpEndpointToken, store, nil)
	}
	gatedStatus := func(g *operatorGate, token string) int {
		rec := httptest.NewRecorder()
		protectOperatorRequests(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusTeapot)
		}), g).ServeHTTP(rec, requestWithToken(http.MethodPost, "/mcp", token, false))
		return rec.Code
	}
	handshakeStatus := func(g *operatorGate, token string) int {
		rec := httptest.NewRecorder()
		r := httptest.NewRequest(http.MethodPost, "http://proxy.example/session", nil)
		r.Header.Set("Authorization", "Bearer "+token)
		g.handleOperatorSession(rec, r)
		return rec.Code
	}
	// outcome returns the status for the presented token and the number of
	// failures it burned, read from how many further wrong guesses still
	// answer 401 before the lockout (a fresh budget allows authFailureThreshold).
	outcome := func(status func(g *operatorGate, token string) int, token string) (int, int) {
		g := newGate()
		code := status(g, token)
		allowed := 0
		for ; allowed <= authFailureThreshold; allowed++ {
			if status(g, "wrong-operator-guess-"+strconv.Itoa(allowed)) != http.StatusUnauthorized {
				break
			}
		}
		return code, authFailureThreshold - allowed
	}
	for _, tc := range []struct {
		name   string
		status func(g *operatorGate, token string) int
	}{
		{"outer gate", gatedStatus},
		{"session handshake", handshakeStatus},
	} {
		t.Run(tc.name, func(t *testing.T) {
			listedCode, listedBurned := outcome(tc.status, short)
			unknownCode, unknownBurned := outcome(tc.status, unknown)
			if listedCode != http.StatusUnauthorized || listedBurned != 1 {
				t.Fatalf("listed short token: status = %d, burned = %d; want 401 and 1", listedCode, listedBurned)
			}
			if listedCode != unknownCode || listedBurned != unknownBurned {
				t.Fatalf("listed short token (%d, burned %d) differs from an unknown token of the same length (%d, burned %d)",
					listedCode, listedBurned, unknownCode, unknownBurned)
			}
		})
	}
}
