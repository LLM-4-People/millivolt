package mcp

import (
	"context"
	"net/http"
	"strings"
	"testing"
)

// TestQueryPragmaRows pins the widened query surface end to end through the
// tool: a PRAGMA statement reaches the proxy verbatim as the one q parameter
// and its rows map onto the same rows/row_count/bytes/truncation output a
// SELECT produces. The data class is unchanged - query stays records-class
// and the result is still {rows}, never a new shape.
func TestQueryPragmaRows(t *testing.T) {
	proxy := newFakeProxy(t)
	proxy.json(http.MethodGet, schemaPath, `[{"cid":0,"name":"id","type":"TEXT","notnull":1,"dflt_value":null,"pk":1}]`)
	service := newTestService(t, proxy, Limits{})
	ctx := context.Background()

	out, err := service.query(ctx, QueryInput{SQL: "PRAGMA table_info(requests)"})
	if err != nil {
		t.Fatalf("pragma query: %v", err)
	}
	if out.RowCount != 1 || len(out.Rows) != 1 || out.Rows[0]["name"] != "id" || out.Rows[0]["type"] != "TEXT" {
		t.Fatalf("table_info output = %+v, want the one id column row", out)
	}
	if out.Truncation.Truncated {
		t.Fatalf("a one-row pragma result must not claim truncation: %+v", out.Truncation)
	}
	request := proxy.requestsFor(http.MethodGet, schemaPath)[0]
	assertAuth(t, request)
	assertQuery(t, request, "q", "PRAGMA table_info(requests)")

	// A single-value read is the same one-row result shape.
	proxy.json(http.MethodGet, schemaPath, `[{"journal_mode":"wal"}]`)
	mode, err := service.query(ctx, QueryInput{SQL: "PRAGMA journal_mode"})
	if err != nil {
		t.Fatalf("journal_mode query: %v", err)
	}
	if mode.RowCount != 1 || mode.Rows[0]["journal_mode"] != "wal" {
		t.Fatalf("journal_mode output = %+v, want one row reading wal", mode)
	}
	assertQuery(t, proxy.last(t), "q", "PRAGMA journal_mode")
}

// TestQueryPragmaMirrorIsNotABoundary pins the mirror's coarse contract: a
// PRAGMA prefix passes the local pre-check and every form - including the
// assignments and unknowns only the server allowlist can judge - is forwarded
// verbatim, because the allowlist lives server-side and a second local
// boundary would drift from it. A terminator and a foreign prefix are still
// the clear local refusals.
func TestQueryPragmaMirrorIsNotABoundary(t *testing.T) {
	for _, q := range []string{
		"PRAGMA table_info(requests)",
		"PRAGMA journal_mode",
		"pragma TABLE_INFO('requests')",
		// The proxy's refusal, never a second local boundary.
		"PRAGMA journal_mode = WAL",
		"PRAGMA wal_checkpoint",
		"PRAGMA not_a_real_pragma",
	} {
		values, err := QueryValues(q)
		if err != nil {
			t.Errorf("QueryValues(%q) = %v, want the mirror to forward it", q, err)
			continue
		}
		if values.Get("q") != q {
			t.Errorf("QueryValues(%q) rendered q=%q, want the statement verbatim", q, values.Get("q"))
		}
	}
	for _, q := range []string{
		"",
		"PRAGMA journal_mode; SELECT 1",
		"SELECT 1; PRAGMA journal_mode",
		"UPDATE requests SET model='x'",
	} {
		if _, err := QueryValues(q); err == nil {
			t.Errorf("QueryValues(%q) = nil, want the local refusal", q)
		}
	}
}

// TestScopedQueryPragmaExecution pins the scoped-token arm of the widened
// surface: a records-only credential keeps query and executes a PRAGMA end to
// end through the real SDK session, a metrics-only credential does not
// register query at all, and ToolRequirements() is unchanged - query still
// requires exactly read:records. The registered description must name the
// PRAGMA surface so the advertised contract cannot drift back to SELECT-only.
func TestScopedQueryPragmaExecution(t *testing.T) {
	requirement := ToolRequirements()["query"]
	if len(requirement) != 1 || !requirement[CapabilityRecords] {
		t.Fatalf("query requirement = %v, want exactly read:records", requirement.Strings())
	}

	proxy := newFakeProxy(t)
	proxy.json(http.MethodGet, schemaPath, `[{"journal_mode":"wal"}]`)
	records, err := ParseCapabilities([]string{"read:records"})
	if err != nil {
		t.Fatal(err)
	}
	service, err := NewServiceWithTransportAndScopes(proxy.origin(), testToken, defaultTestLimits(), nil, records)
	if err != nil {
		t.Fatal(err)
	}
	session := connect(t, service)
	listed, err := session.ListTools(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, tool := range listed.Tools {
		if tool.Name == "query" {
			found = true
			if !strings.Contains(tool.Description, "PRAGMA") {
				t.Fatalf("the query description must name the PRAGMA surface: %q", tool.Description)
			}
		}
	}
	if !found {
		t.Fatal("a records-only credential must keep query")
	}
	result := call(t, session, "query", map[string]any{"sql": "PRAGMA journal_mode"})
	if result.IsError {
		t.Fatalf("pragma query under read:records failed: %s", textOf(t, result))
	}
	out := structured(t, result)
	if out["row_count"] != float64(1) {
		t.Fatalf("row_count = %v, want 1", out["row_count"])
	}
	rows, ok := out["rows"].([]any)
	if !ok || len(rows) != 1 {
		t.Fatalf("rows = %v, want one row", out["rows"])
	}
	row, ok := rows[0].(map[string]any)
	if !ok || row["journal_mode"] != "wal" {
		t.Fatalf("row = %v, want journal_mode wal", rows[0])
	}
	assertQuery(t, proxy.last(t), "q", "PRAGMA journal_mode")

	metricsOnly, err := ParseCapabilities([]string{"read:metrics"})
	if err != nil {
		t.Fatal(err)
	}
	metricsService, err := NewServiceWithTransportAndScopes(proxy.origin(), testToken, defaultTestLimits(), nil, metricsOnly)
	if err != nil {
		t.Fatal(err)
	}
	metricsSession := connect(t, metricsService)
	metricsListed, err := metricsSession.ListTools(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, tool := range metricsListed.Tools {
		if tool.Name == "query" {
			t.Fatal("a metrics-only credential must not register query")
		}
	}
}
