package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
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
	entry := func(id, token, scope string) string {
		sum := sha256.Sum256([]byte(token))
		return fmt.Sprintf(`{"id":%q,"hash":%q,"scopes":[%q]}`, id, hex.EncodeToString(sum[:]), scope)
	}
	store := scopeTestStoreFromJSON(t, `{"credentials":[`+
		entry("metrics", metricsToken, "read:metrics")+`,`+
		entry("records", recordsToken, "read:records")+`]}`)
	gate := newOperatorGateWithCredentials(mcpEndpointToken, store)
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
	// call. prometheus and snapshot need read:metrics, which the grant holds.
	session := connectMCPHTTP(t, endpoint.URL+"/mcp", metricsToken)
	document := mcpStructured(t, mcpCall(t, session, "prometheus", map[string]any{}))
	if lines, ok := document["lines"].(float64); !ok || lines < 1 {
		t.Fatalf("scoped prometheus result = %v, want at least one line", document)
	}
	snapshot := mcpStructured(t, mcpCall(t, session, "snapshot", map[string]any{}))
	if _, ok := snapshot["seq"]; !ok {
		t.Fatalf("scoped snapshot result = %v, want the live snapshot", snapshot)
	}
	// An ungranted tool is not registered: the SDK refuses the call.
	if _, err := session.CallTool(context.Background(), &sdk.CallToolParams{Name: "query", Arguments: map[string]any{"sql": "SELECT 1"}}); err == nil {
		t.Fatal("an ungranted tool must not be callable on the scoped surface")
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
