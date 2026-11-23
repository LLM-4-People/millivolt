package storage

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
)

func TestHandleQueryRejectsNonSelect(t *testing.T) {
	path := testDatabase(t)
	s, err := Open(path, testOpts)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()

	reject := []string{
		"DROP TABLE requests",
		"  delete from requests",
		"INSERT INTO requests (id) VALUES ('x')",
		"SELECT * FROM requests; DROP TABLE requests", // multi-statement
		"WITH x AS (SELECT 1) SELECT * FROM x",        // not SELECT-leading
		"UPDATE requests SET model='x'",
		"SELECT payload FROM request_debug", // capture bodies are audit-class
	}
	for _, q := range reject {
		req := httptest.NewRequest("GET", "/metrics/query?q="+url.QueryEscape(q), nil)
		w := httptest.NewRecorder()
		s.HandleQuery(w, req)
		if w.Code != http.StatusBadRequest {
			t.Errorf("q=%q: status = %d, want 400", q, w.Code)
		}
	}

	// A legit SELECT works and returns JSON.
	req := httptest.NewRequest("GET", "/metrics/query?q="+url.QueryEscape("SELECT COUNT(*) AS n FROM requests"), nil)
	w := httptest.NewRecorder()
	s.HandleQuery(w, req)
	if w.Code != http.StatusOK {
		t.Errorf("valid SELECT: status = %d, want 200 (body: %s)", w.Code, w.Body.String())
	}
	// No permissive CORS header on the query endpoint.
	if got := w.Header().Get("Access-Control-Allow-Origin"); got != "" {
		t.Errorf("ACAO = %q, want unset", got)
	}

	post := httptest.NewRequest(http.MethodPost, "/metrics/query?q="+url.QueryEscape("SELECT 1"), nil)
	pw := httptest.NewRecorder()
	s.HandleQuery(pw, post)
	if pw.Code != http.StatusMethodNotAllowed {
		t.Errorf("POST query: status = %d, want 405", pw.Code)
	}
	if got := pw.Header().Get("Allow"); got != "GET" {
		t.Errorf("POST query Allow = %q, want GET", got)
	}
}

// TestHandleQueryStrictQuery pins the route's single consumed key under the
// strict-query rule: a malformed pair the lenient read would drop answers
// the invalid-query 400 (not the missing-q wording a dropped pair self-heals
// into), and a repeated q is denied, never first-wins.
func TestHandleQueryStrictQuery(t *testing.T) {
	path := testDatabase(t)
	s, err := Open(path, testOpts)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()

	errorText := func(w *httptest.ResponseRecorder) string {
		var body struct {
			Error string `json:"error"`
		}
		if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
			t.Fatalf("body is not the flat error shape: %v (%q)", err, w.Body.String())
		}
		return body.Error
	}

	req := httptest.NewRequest(http.MethodGet, "/metrics/query", nil)
	req.URL.RawQuery = "q=%zz"
	w := httptest.NewRecorder()
	s.HandleQuery(w, req)
	if w.Code != http.StatusBadRequest || errorText(w) != "invalid query" {
		t.Fatalf("malformed q: status=%d error=%q, want 400 invalid query", w.Code, errorText(w))
	}

	req = httptest.NewRequest(http.MethodGet, "/metrics/query", nil)
	req.URL.RawQuery = "q=" + url.QueryEscape("SELECT 1") + "&q=" + url.QueryEscape("SELECT 2")
	w = httptest.NewRecorder()
	s.HandleQuery(w, req)
	if w.Code != http.StatusBadRequest || errorText(w) != "duplicate q" {
		t.Fatalf("repeated q: status=%d error=%q, want 400 duplicate q", w.Code, errorText(w))
	}
}

// TestReadPoolIsReadOnly pins the defense-in-depth invariant: the dashboard
// read pool must reject writes at the DB layer (mode=ro), so a mutation that
// somehow passed validateQuery still fails. Regression test for the modernc
// driver ignoring "path?mode=ro" without the "file:" URI scheme.
func TestReadPoolIsReadOnly(t *testing.T) {
	path := testDatabase(t)
	s, err := Open(path, testOpts)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if _, err := s.rdb.Exec("DELETE FROM requests"); err == nil {
		t.Error("read pool allowed a DELETE; want mode=ro to reject writes")
	}
}

// TestValidateQueryDeniesAttach pins the fail-closed choke point: ATTACH (which
// SQLite honors even on a mode=ro connection, opening the attached DB writable)
// and other side-effecting keywords are rejected at the query boundary.
func TestValidateQueryDeniesAttach(t *testing.T) {
	for _, q := range []string{
		"SELECT 1; ATTACH DATABASE '/tmp/x.db' AS aux",
		"SELECT * FROM requests WHERE id='x' ATTACH DATABASE '/tmp/x.db' AS aux",
		"SELECT load_extension('/tmp/evil')",
		"SELECT * FROM requests; DROP TABLE requests",
		"PRAGMA writable_schema=ON",
		"ATTACH DATABASE '/tmp/x.db' AS aux",
	} {
		if _, err := validateQuery(q); err == nil {
			t.Errorf("validateQuery(%q) = nil, want rejection", q)
		}
	}
	// A legitimate SELECT still passes; a column named "attachment" is not a
	// false positive for the ATTACH keyword, and the underscore freeze rows
	// pin the word-continuation boundary the containsWord doc states: '_'
	// continues a word, so "attach_x" and "x_attach" pass the same
	// whole-word grammar.
	for _, q := range []string{
		"SELECT provider, COUNT(*) FROM requests GROUP BY provider",
		"SELECT attachment FROM requests",
		"SELECT attach_x FROM requests",
		"SELECT x_attach FROM requests",
	} {
		if _, err := validateQuery(q); err != nil {
			t.Errorf("validateQuery(%q) = %v, want nil", q, err)
		}
	}
}

// TestValidateQueryDeniesReadOnlyCapabilityFunctions pins the second half of
// the query contract: SQLite exposes raw pages and the whole result-bearing
// PRAGMA family as ordinary table-valued functions, so a SELECT-only,
// keyword-filtered statement can still read bytes a purge removed
// (sqlite_dbpage), page statistics (dbstat) or the absolute database path
// (pragma_database_list). Measured against modernc.org/sqlite v1.62.0, which
// registers sqlite_dbpage, dbstat and the pragma_* modules as builtins.
func TestValidateQueryDeniesReadOnlyCapabilityFunctions(t *testing.T) {
	for _, q := range []string{
		"SELECT data FROM sqlite_dbpage WHERE pgno = 2",
		"SELECT pgno, data FROM sqlite_dbpage",
		"SELECT count(*) FROM dbstat",
		"SELECT * FROM pragma_table_info('requests')",
		"SELECT name, file FROM pragma_database_list",
		"SELECT * FROM pragma_compile_options",
		"SELECT * FROM pragma_function_list",
		"SELECT * FROM pragma_module_list",
		"SELECT readfile('/etc/passwd')",
		"SELECT writefile('/tmp/x', 'y')",
	} {
		if _, err := validateQuery(q); err == nil {
			t.Errorf("validateQuery(%q) = nil, want rejection", q)
		}
	}
	// The recipe surface stays open: ordinary tables, aggregates and the
	// documented column set are unaffected.
	for _, q := range []string{
		"SELECT started_at, model FROM requests LIMIT 10",
		"SELECT COUNT(*) AS n, SUM(cost) AS total FROM requests WHERE started_at > 0",
		"SELECT conversation_id, COUNT(*) FROM requests GROUP BY conversation_id",
	} {
		if _, err := validateQuery(q); err != nil {
			t.Errorf("validateQuery(%q) = %v, want nil", q, err)
		}
	}
}

// TestValidateQueryDeniesRequestDebug pins the audit-class data ceiling: capture
// bodies live in request_debug, and the records-class query route must refuse
// any statement that names the table, for every caller. The one body path is the
// capture endpoint (audit-scoped). The denial is the pre-execution gate, so a
// refused statement never reaches the engine or returns a row.
func TestValidateQueryDeniesRequestDebug(t *testing.T) {
	for _, q := range []string{
		"SELECT payload FROM request_debug",
		"SELECT * FROM request_debug WHERE id = 'x'",
		"SELECT d.payload FROM request_debug AS d",
		"SELECT id FROM requests WHERE id IN (SELECT id FROM request_debug)",
		"SELECT payload FROM main.request_debug",
		`SELECT payload FROM "request_debug"`,
		"select payload from request_debug",
	} {
		if _, err := validateQuery(q); err == nil {
			t.Errorf("validateQuery(%q) = nil, want the request_debug denial", q)
		}
	}
	// Ordinary record tables and the requests.debug FLAG column stay readable:
	// the denial is the request_debug table, not the debug column or a
	// superstring spelling.
	for _, q := range []string{
		"SELECT id, debug, debug_session_id FROM requests WHERE debug = 1",
		"SELECT COUNT(*) AS n FROM requests WHERE debug = 1",
		"SELECT started_at, model FROM requests LIMIT 10",
	} {
		if _, err := validateQuery(q); err != nil {
			t.Errorf("validateQuery(%q) = %v, want nil", q, err)
		}
	}
}

// TestHandleQueryExecutesExactlyTheValidatedStatement pins the trim/execute
// boundary for both arms: validateQuery validates the edge-trimmed statement
// and HandleQuery executes exactly it, so the validated string and the
// executed string are one fact. Unicode edge whitespace is the reproduced
// hazard: TrimSpace strips U+00A0/U+2003/U+3000, but the SQLite tokenizer
// treats their bytes as identifier characters, so executing the raw input
// turned an allowlisted pragma into an unknown one the engine silently
// ignored (200 [] instead of the row or an explicit refusal). Every
// edge-whitespace variant must answer exactly what the canonical statement
// answers - never a silent divergence.
func TestHandleQueryExecutesExactlyTheValidatedStatement(t *testing.T) {
	path := testDatabase(t)
	s, err := Open(path, testOpts)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()

	wire := func(q string) (int, string) {
		req := httptest.NewRequest("GET", "/metrics/query?q="+url.QueryEscape(q), nil)
		w := httptest.NewRecorder()
		s.HandleQuery(w, req)
		return w.Code, w.Body.String()
	}

	// Both statement kinds: the no-arg single-value reads whose silent-ignore
	// arm is the hazard, a name-arg row set, and SELECT forms.
	for _, base := range []string{
		"PRAGMA journal_mode",
		"PRAGMA user_version",
		"PRAGMA table_info(requests)",
		"SELECT 1",
		"SELECT COUNT(*) AS n FROM requests",
	} {
		wantCode, wantBody := wire(base)
		if wantCode != http.StatusOK {
			t.Fatalf("canonical %q: status = %d, want 200 (body: %s)", base, wantCode, wantBody)
		}
		for _, edge := range []string{"\u00a0", "\u2003", "\u3000", " ", "\t\n"} {
			for _, q := range []string{base + edge, edge + base, edge + base + edge} {
				code, body := wire(q)
				if code != wantCode || body != wantBody {
					t.Errorf("q=%q: status=%d body=%s, want the canonical %q answer status=%d body=%s", q, code, body, base, wantCode, wantBody)
				}
			}
		}
	}

	// The hazard's exact wire shape: a single-value read with trailing
	// Unicode whitespace answers its row, never an empty success.
	for _, cp := range []string{"\u00a0", "\u2003", "\u3000"} {
		code, body := wire("PRAGMA journal_mode" + cp)
		if code != http.StatusOK || body != `[{"journal_mode":"wal"}]` {
			t.Errorf("PRAGMA journal_mode + %q: status=%d body=%s, want 200 %s", cp, code, body, `[{"journal_mode":"wal"}]`)
		}
	}

	// Interior non-ASCII is not edge whitespace: no trim hides it, and the
	// PRAGMA arm's ASCII guard still refuses explicitly.
	code, body := wire("PRAGMA journal\u00a0mode")
	if code != http.StatusBadRequest {
		t.Fatalf("interior NBSP pragma: status = %d, want 400 (body: %s)", code, body)
	}
	var refusal struct {
		Error string `json:"error"`
	}
	if err := json.Unmarshal([]byte(body), &refusal); err != nil {
		t.Fatalf("interior NBSP pragma: body is not the flat error shape: %v (%s)", err, body)
	}
	if refusal.Error != errNotReadOnlyPragma.Error() {
		t.Errorf("interior NBSP pragma: error = %q, want %q", refusal.Error, errNotReadOnlyPragma.Error())
	}
}

// TestQueryGateRefusalNamesTheFullSurface is the SQ1-R1 regression: the
// SELECT-arm refusal names the whole accepted surface (a single SELECT or
// read-only PRAGMA), matching the widened gate and the MCP mirror, instead of
// SELECT alone. The two sentinels remain distinct refusal classes, so the
// errors.Is identity tests are unaffected.
func TestQueryGateRefusalNamesTheFullSurface(t *testing.T) {
	if !strings.Contains(errNotSelect.Error(), "SELECT") || !strings.Contains(errNotSelect.Error(), "read-only PRAGMA") {
		t.Fatalf("errNotSelect must name the full surface: %q", errNotSelect.Error())
	}
	if !strings.Contains(errNotReadOnlyPragma.Error(), "allowlisted read-only PRAGMA") {
		t.Fatalf("errNotReadOnlyPragma class text drifted: %q", errNotReadOnlyPragma.Error())
	}
	path := testDatabase(t)
	s, err := Open(path, testOpts)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	req := httptest.NewRequest("GET", "/metrics/query?q="+url.QueryEscape("DROP TABLE requests"), nil)
	w := httptest.NewRecorder()
	s.HandleQuery(w, req)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("DROP statement status = %d, want 400: %s", w.Code, w.Body.String())
	}
	var refusal struct {
		Error string `json:"error"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &refusal); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(refusal.Error, "read-only PRAGMA") {
		t.Fatalf("wire refusal under-describes the surface: %q", refusal.Error)
	}
}

// TestValidateQueryReturnsTheCanonicalStatement pins the single-owner
// contract: the validator returns the exact edge-trimmed statement execution
// must run, for both arms, and returns no statement on refusal. The
// Kelvin/long-s rows keep the ASCII guard's lookalike refusals under the same
// empty-canonical invariant.
func TestValidateQueryReturnsTheCanonicalStatement(t *testing.T) {
	for _, tc := range []struct{ in, want string }{
		{"SELECT 1", "SELECT 1"},
		{"SELECT 1\u00a0", "SELECT 1"},
		{"\u2003SELECT 1", "SELECT 1"},
		{" \tSELECT 1\u3000\n", "SELECT 1"},
		{"PRAGMA journal_mode", "PRAGMA journal_mode"},
		{"PRAGMA journal_mode\u00a0", "PRAGMA journal_mode"},
		{"\u2003PRAGMA journal_mode\u3000", "PRAGMA journal_mode"},
		{"PRAGMA table_info(requests)\u00a0", "PRAGMA table_info(requests)"},
	} {
		got, err := validateQuery(tc.in)
		if err != nil {
			t.Errorf("validateQuery(%q) = %v, want acceptance", tc.in, err)
			continue
		}
		if got != tc.want {
			t.Errorf("validateQuery(%q) = %q, want the canonical %q", tc.in, got, tc.want)
		}
	}
	for _, tc := range []struct {
		in   string
		want error
	}{
		{"", errNotSelect},
		{"\u00a0", errNotSelect},
		{"DROP TABLE requests", errNotSelect},
		{"PRAGMA journal\u00a0mode", errNotReadOnlyPragma},
		{"PRAGMA loc\u212Aing_mode", errNotReadOnlyPragma},
		{"PRAGMA index_li\u017Ft(requests)", errNotReadOnlyPragma},
	} {
		got, err := validateQuery(tc.in)
		if !errors.Is(err, tc.want) {
			t.Errorf("validateQuery(%q) = %v, want %v", tc.in, err, tc.want)
		}
		if got != "" {
			t.Errorf("validateQuery(%q) returned statement %q on refusal, want none", tc.in, got)
		}
	}
}
