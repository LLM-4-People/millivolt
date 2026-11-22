package mcp

import (
	"context"
	"database/sql"
	"encoding/json"
	"net/http"
	"slices"
	"strings"
	"testing"
	"unicode"

	_ "modernc.org/sqlite"
)

// liveDebugStatus has one session already live, so a create has a prior set to
// resolve its new id against, and a vocabulary for audit_start to validate.
const liveDebugStatus = `{"ok":true,"enabled":true,"sessions":[{"id":"s0","ran_ms":1,"captures":0}],` +
	`"known_clients":["dev"],"known_providers":["local"],"known_models":["demo"],"ttl":"168h","max_bytes":"1MiB"}`

const storageOffBootstrap = `{"seq":1,"feed_id":"f","counters":{},"storage":{"enabled":false},"records":[]}`

// TestAuditStatusReportsStorageAndVocabularies pins the two facts a caller must
// have before starting a capture: durable storage is on, and the valid scope
// names.
func TestAuditStatusReportsStorageAndVocabularies(t *testing.T) {
	proxy := newFakeProxy(t)
	proxy.json(http.MethodGet, bootstrapPath, minimalBootstrap)
	proxy.json(http.MethodGet, debugPath, `{"ok":true,"enabled":true,"sessions":[{"id":"s1","clients":["dev"],"providers":null,`+
		`"models":["demo"],"duration":"15m","until":"2026-01-01T00:00:00Z","ran_ms":900,"captures":7}],`+
		`"known_clients":["dev","cli"],"known_providers":["local"],"known_models":["demo"],"ttl":"168h","max_bytes":"1MiB",`+
		`"warning":"State applied in memory, but could not be saved for restart."}`)

	service := newTestService(t, proxy, Limits{})
	out, err := service.auditStatus(context.Background(), AuditStatusInput{})
	if err != nil {
		t.Fatal(err)
	}
	if !out.Enabled || len(out.Sessions) != 1 {
		t.Fatalf("sessions = %+v", out.Sessions)
	}
	session := out.Sessions[0]
	if session.ID != "s1" || session.Captures != 7 || session.Duration != "15m" || session.RanMs != 900 {
		t.Fatalf("session mapping = %+v", session)
	}
	// A JSON null scope stays nil, which is how an empty dimension (matching
	// anything) is represented.
	if session.Clients[0] != "dev" || session.Providers != nil || session.Models[0] != "demo" {
		t.Fatalf("session scope mapping = %+v", session)
	}
	if !out.Storage.Enabled || out.TTL == "" || out.MaxBytes == "" {
		t.Fatalf("capture budget mapping = %+v", out)
	}
	if !strings.Contains(out.Retention, "does NOT delete") {
		t.Fatalf("retention note = %q", out.Retention)
	}
	if !strings.Contains(out.Warning, "could not be saved") {
		t.Fatalf("persistence warning must survive: %q", out.Warning)
	}
	// The read is two GETs, both authenticated, and it never writes.
	for _, path := range []string{debugPath, bootstrapPath} {
		calls := proxy.requestsFor(http.MethodGet, path)
		if len(calls) != 1 {
			t.Fatalf("expected exactly one GET %s, got %d", path, len(calls))
		}
		assertAuth(t, calls[0])
	}
	if len(proxy.requestsFor(http.MethodPost, debugPath)) != 0 {
		t.Fatal("audit_status must never mutate the session state")
	}
}

// TestAuditStartRefusesWithoutDurableStorage is the prerequisite: a session
// would start, report success, and capture nothing.
func TestAuditStartRefusesWithoutDurableStorage(t *testing.T) {
	proxy := newFakeProxy(t)
	proxy.json(http.MethodGet, debugPath, emptyDebugStatus)
	proxy.json(http.MethodGet, bootstrapPath, storageOffBootstrap)
	service := newTestService(t, proxy, Limits{})
	_, err := service.auditStart(context.Background(), AuditStartInput{
		Clients: []string{"dev-traffic"}, Duration: stringPtr("15m"), Confirm: auditConfirmStart,
	})
	if err == nil {
		t.Fatal("starting a capture without durable storage must be refused")
	}
	for _, needle := range []string{"durable storage is disabled", "db_path", "nothing could ever be captured"} {
		if !strings.Contains(err.Error(), needle) {
			t.Fatalf("error %q must mention %q", err, needle)
		}
	}
	if len(proxy.requestsFor(http.MethodPost, debugPath)) != 0 {
		t.Fatal("no session may be started when nothing could be captured")
	}
}

// TestAuditStartGuards pins the confirmation, the scope requirement and the
// duration allowlist, none of which may reach the proxy when violated.
func TestAuditStartGuards(t *testing.T) {
	proxy := newFakeProxy(t)
	proxy.json(http.MethodGet, debugPath, emptyDebugStatus)
	proxy.json(http.MethodGet, bootstrapPath, minimalBootstrap)
	service := newTestService(t, proxy, Limits{})
	ctx := context.Background()
	for _, tc := range []struct {
		name string
		in   AuditStartInput
		want string
	}{
		{"no confirmation", AuditStartInput{Clients: []string{"dev-traffic"}}, "confirm must be"},
		{"wrong confirmation", AuditStartInput{Clients: []string{"dev-traffic"}, Confirm: "yes"}, "confirm must be"},
		{"no scope", AuditStartInput{Confirm: auditConfirmStart}, "at least one of clients, providers or models"},
		{"bad duration", AuditStartInput{Clients: []string{"dev-traffic"}, Confirm: auditConfirmStart, Duration: stringPtr("30m")}, "15m, 1h, 6h, 12h, 24h"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := service.auditStart(ctx, tc.in); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("error = %v, want one mentioning %q", err, tc.want)
			}
		})
	}
	if len(proxy.requestsFor(http.MethodPost, debugPath)) != 0 {
		t.Fatal("a refused start must not reach the proxy")
	}
}

// TestAuditStartBodyShape pins that only a named dimension is sent: an omitted
// scope is preserved on an edit and rejected on a create, so the tool must not
// substitute an empty array for it.
func TestAuditStartBodyShape(t *testing.T) {
	proxy := newFakeProxy(t)
	proxy.json(http.MethodGet, debugPath, emptyDebugStatus)
	proxy.json(http.MethodGet, bootstrapPath, minimalBootstrap)
	proxy.json(http.MethodPost, debugPath, `{"ok":true,"enabled":true,"sessions":[{"id":"s1","clients":["dev"],"ran_ms":1,"captures":0}],`+
		`"known_clients":["dev"],"known_providers":[],"known_models":[],"ttl":"168h","max_bytes":"1MiB"}`)
	service := newTestService(t, proxy, Limits{})
	ctx := context.Background()

	if _, err := service.auditStart(ctx, AuditStartInput{Clients: []string{"dev-traffic"}, Duration: stringPtr("15m"), Confirm: auditConfirmStart}); err != nil {
		t.Fatal(err)
	}
	body := decodeBody(t, proxy.requestsFor(http.MethodPost, debugPath)[0])
	assertAuth(t, proxy.requestsFor(http.MethodPost, debugPath)[0])
	if body["enabled"] != true {
		t.Fatalf("enabled = %v, want true", body["enabled"])
	}
	for _, absent := range []string{"id", "providers", "models"} {
		if _, present := body[absent]; present {
			t.Fatalf("an unnamed dimension must be omitted, but %q was sent: %v", absent, body)
		}
	}
	if body["duration"] != "15m" {
		t.Fatalf("duration = %v", body["duration"])
	}
	if _, present := body["confirm"]; present {
		t.Fatal("the confirmation is a tool-level guard and must never reach the proxy")
	}

	if _, err := service.auditStart(ctx, AuditStartInput{
		SessionID: "s1", Confirm: auditConfirmStart,
	}); err != nil {
		t.Fatal(err)
	}
	edit := decodeBody(t, proxy.requestsFor(http.MethodPost, debugPath)[1])
	if edit["id"] != "s1" {
		t.Fatalf("edit must target the session: %v", edit)
	}
	if _, present := edit["duration"]; present {
		t.Fatalf("an omitted duration must be preserved by omission, not sent as empty: %v", edit)
	}
}

// TestAuditStartSurfacesOverlapConflict pins that a 409 reaches the model as a
// readable conflict rather than a silent success.
func TestAuditStartSurfacesOverlapConflict(t *testing.T) {
	proxy := newFakeProxy(t)
	proxy.json(http.MethodGet, debugPath, emptyDebugStatus)
	proxy.json(http.MethodGet, bootstrapPath, minimalBootstrap)
	proxy.fail(http.MethodPost, debugPath, http.StatusConflict, "debug session overlaps existing session", "")
	service := newTestService(t, proxy, Limits{})
	_, err := service.auditStart(context.Background(), AuditStartInput{
		Providers: []string{"local"}, Confirm: auditConfirmStart,
	})
	if err == nil || !strings.Contains(err.Error(), "409") || !strings.Contains(err.Error(), "overlaps") {
		t.Fatalf("error = %v, want the proxy's 409 message", err)
	}
}

// TestAuditStopGuards pins that stopping one session requires its id, that
// stopping everything requires the exact token, and that an id and stop-all
// together are ambiguous and refused.
func TestAuditStopGuards(t *testing.T) {
	proxy := newFakeProxy(t)
	proxy.json(http.MethodPost, debugPath, `{"ok":true,"enabled":false,"sessions":[],"known_clients":[],`+
		`"known_providers":[],"known_models":[],"ttl":"168h","max_bytes":"1MiB"}`)
	service := newTestService(t, proxy, Limits{})
	ctx := context.Background()
	for _, tc := range []struct {
		name string
		in   AuditStopInput
		want string
	}{
		{"nothing", AuditStopInput{}, "session_id is required"},
		{"wrong stop-all token", AuditStopInput{StopAll: "yes"}, "stop_all must be"},
		{"both", AuditStopInput{SessionID: "s1", StopAll: auditConfirmStopAll}, "not both"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := service.auditStop(ctx, tc.in); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("error = %v, want one mentioning %q", err, tc.want)
			}
		})
	}
	if len(proxy.requestsFor(http.MethodPost, debugPath)) != 0 {
		t.Fatal("a refused stop must not reach the proxy")
	}

	out, err := service.auditStop(ctx, AuditStopInput{SessionID: "s1"})
	if err != nil {
		t.Fatal(err)
	}
	if out.Stopped != "s1" {
		t.Fatalf("stopped = %q", out.Stopped)
	}
	body := decodeBody(t, proxy.requestsFor(http.MethodPost, debugPath)[0])
	if body["enabled"] != false || body["id"] != "s1" {
		t.Fatalf("stop body = %v", body)
	}

	if _, err := service.auditStop(ctx, AuditStopInput{StopAll: auditConfirmStopAll}); err != nil {
		t.Fatal(err)
	}
	all := decodeBody(t, proxy.requestsFor(http.MethodPost, debugPath)[1])
	if all["enabled"] != false {
		t.Fatalf("stop-all body = %v", all)
	}
	if _, present := all["id"]; present {
		t.Fatalf("stop-all must not carry an id: %v", all)
	}
	// The retention note must be true: stopping deletes nothing, and a purge is
	// the one thing that does.
	if !strings.Contains(out.Retention, "does NOT delete") {
		t.Fatalf("the retention note must be in the output: %q", out.Retention)
	}
	if !strings.Contains(out.Retention, "a purge does remove the stored capture") {
		t.Fatalf("the retention note must not claim captures are undeletable: %q", out.Retention)
	}
}

// TestAuditCapturesListPagesThroughSQL pins the mechanism, the page and the
// exhaustion signal. There is no listing endpoint, so the tool is a bounded
// SELECT over requests WHERE debug = 1.
func TestAuditCapturesListPagesThroughSQL(t *testing.T) {
	proxy := newFakeProxy(t)
	proxy.json(http.MethodGet, bootstrapPath, minimalBootstrap)
	proxy.json(http.MethodGet, schemaPath,
		`[{"id":"c2","started_at":1700,"status_code":200,"provider":"local","model":"demo","client":"dev","debug_session_id":"s1","cost":0.1},`+
			`{"id":"c1","started_at":1600,"status_code":500,"provider":"local","model":"demo","client":"dev","debug_session_id":"s1","cost":0}]`)
	// Keep the page small with the explicit argument: the configured PageSize
	// has a floor of MCPPageSizeMin.
	service := newTestService(t, proxy, Limits{})

	out, err := service.auditCapturesList(context.Background(), AuditCapturesListInput{SessionID: "s1", Limit: 2})
	if err != nil {
		t.Fatal(err)
	}
	if out.Returned != 2 || !out.More {
		t.Fatalf("a full page means more may exist: %+v", out)
	}
	if out.NextBeforeID == nil || *out.NextBeforeID != "c1" || out.NextBeforeMs == nil || *out.NextBeforeMs != 1600 {
		t.Fatalf("cursor = %+v", out)
	}
	if !strings.Contains(out.Note, "no capture listing endpoint") ||
		!strings.Contains(out.Note, "does not probe the request_debug sidecar") {
		t.Fatalf("the mechanism must be stated truthfully: %q", out.Note)
	}

	probe := proxy.requestsFor(http.MethodGet, schemaPath)[0]
	assertAuth(t, probe)
	statement := probe.Query.Get("q")
	for _, needle := range []string{
		"FROM requests", "WHERE debug = 1", "id != ''", "id = trim(id, CAST(X'",
		"debug_session_id = CAST(X'7331' AS TEXT)",
		"ORDER BY started_at DESC, id DESC", "LIMIT 2",
	} {
		if !strings.Contains(statement, needle) {
			t.Fatalf("capture listing statement %q must contain %q", statement, needle)
		}
	}
	// The listing is sidecar-free: the query route denies request_debug, so the
	// listing SQL must not name it.
	if strings.Contains(statement, "request_debug") {
		t.Fatalf("capture listing must not probe request_debug: %q", statement)
	}

	// A session id with a quote is a hex TEXT expression, never a raw literal.
	if _, err := service.auditCapturesList(context.Background(), AuditCapturesListInput{SessionID: "s'1"}); err != nil {
		t.Fatal(err)
	}
	quoted := proxy.requestsFor(http.MethodGet, schemaPath)[1].Query.Get("q")
	if !strings.Contains(quoted, "debug_session_id = CAST(X'732731' AS TEXT)") || strings.Contains(quoted, "s'1") {
		t.Fatalf("a quoted session id must be hex encoded as exact text: %q", quoted)
	}

	// The cursor pages keyset-style; the id is exact text, not SQL source.
	if _, err := service.auditCapturesList(context.Background(), AuditCapturesListInput{
		BeforeMs: cursorMs(1600), BeforeID: cursorID("c1"), Limit: 2,
	}); err != nil {
		t.Fatal(err)
	}
	paged := proxy.requestsFor(http.MethodGet, schemaPath)[2].Query.Get("q")
	if !strings.Contains(paged, "(started_at, id) < (1600, CAST(X'6331' AS TEXT))") {
		t.Fatalf("paged statement = %q", paged)
	}
}

// TestAuditCapturesListCursorPresence pins the boundaries a value sentinel
// cannot express: a request record id may be empty and a cursor timestamp may
// be zero, so absence is a nil pointer and nothing else. The old value-based
// check refused both, and a page whose oldest id was empty published neither
// next_before field while claiming both more and exhaustion.
func TestAuditCapturesListCursorPresence(t *testing.T) {
	proxy := newFakeProxy(t)
	proxy.json(http.MethodGet, bootstrapPath, minimalBootstrap)
	proxy.json(http.MethodGet, schemaPath, `[{"id":"c2","started_at":2000},{"id":"","started_at":1000}]`)
	service := newTestService(t, proxy, Limits{})
	ctx := context.Background()

	first, err := service.auditCapturesList(ctx, AuditCapturesListInput{Limit: 2})
	if err != nil {
		t.Fatal(err)
	}
	if first.Exhausted {
		t.Fatalf("a page whose cursor advanced to an empty id must not be exhausted: %+v", first)
	}
	if first.NextBeforeMs == nil || *first.NextBeforeMs != 1000 ||
		first.NextBeforeID == nil || *first.NextBeforeID != "" {
		t.Fatalf("empty-id cursor = %+v, want ms 1000 and an explicit empty id", first)
	}
	encoded, err := json.Marshal(first)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(encoded), `"next_before_ms":1000`) ||
		!strings.Contains(string(encoded), `"next_before_id":""`) {
		t.Fatalf("the empty-id cursor must be published, not omitted: %s", encoded)
	}

	proxy.json(http.MethodGet, schemaPath, `[{"id":"c1","started_at":500}]`)
	second, err := service.auditCapturesList(ctx, AuditCapturesListInput{
		BeforeMs: first.NextBeforeMs, BeforeID: first.NextBeforeID, Limit: 2,
	})
	if err != nil {
		t.Fatalf("the empty-id cursor must be resumable: %v", err)
	}
	if second.Returned != 1 {
		t.Fatalf("continuation = %+v, want the older row", second)
	}
	continuation := proxy.last(t).Query.Get("q")
	if !strings.Contains(continuation, "(started_at, id) < (1000, CAST(X'' AS TEXT))") {
		t.Fatalf("the empty id must stay an exact keyset value: %q", continuation)
	}

	// A zero timestamp is a cursor value too, both when it is published and
	// when it is sent back.
	proxy.json(http.MethodGet, schemaPath, `[{"id":"c1","started_at":0}]`)
	zeroPage, err := service.auditCapturesList(ctx, AuditCapturesListInput{Limit: 1})
	if err != nil {
		t.Fatal(err)
	}
	if zeroPage.NextBeforeMs == nil || *zeroPage.NextBeforeMs != 0 ||
		zeroPage.NextBeforeID == nil || *zeroPage.NextBeforeID != "c1" {
		t.Fatalf("zero-ms cursor = %+v, want ms 0 and c1", zeroPage)
	}
	encoded, err = json.Marshal(zeroPage)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(encoded), `"next_before_ms":0`) {
		t.Fatalf("the zero-ms cursor must be published, not omitted: %s", encoded)
	}
	proxy.json(http.MethodGet, schemaPath, `[]`)
	if _, err := service.auditCapturesList(ctx, AuditCapturesListInput{
		BeforeMs: cursorMs(0), BeforeID: cursorID("c1"), Limit: 2,
	}); err != nil {
		t.Fatalf("a zero-ms cursor must be accepted: %v", err)
	}
	zero := proxy.last(t).Query.Get("q")
	if !strings.Contains(zero, "(started_at, id) < (0, CAST(X'6331' AS TEXT))") {
		t.Fatalf("zero-ms cursor statement = %q", zero)
	}

	// Presence, not truthiness, is the pairing rule.
	before := len(proxy.requests())
	for _, in := range []AuditCapturesListInput{
		{BeforeMs: cursorMs(100)},
		{BeforeID: cursorID("c1")},
	} {
		if _, err := service.auditCapturesList(ctx, in); err == nil {
			t.Fatalf("an unpaired cursor must be refused: %+v", in)
		}
	}
	if got := len(proxy.requests()); got != before {
		t.Fatalf("an unpaired cursor must not reach the proxy, got %d extra requests", got-before)
	}
}

// TestCaptureListingStatementIsSidecarFree executes the generated statement
// against a real SQLite schema. It pins the sidecar-free contract: the listing
// is requests WHERE debug = 1 with a canonical id, and it does NOT probe
// request_debug (the query route denies that table). A matched request is listed
// even when its document is expired or was never saved; audit_capture_get is the
// one place that answers 404 for it. It also proves the hex-encoded session and
// cursor values compare exactly while carrying no ';' or statement-gate keyword
// in the SQL source.
func TestCaptureListingStatementIsSidecarFree(t *testing.T) {
	db, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(`
		CREATE TABLE requests (
			id TEXT PRIMARY KEY,
			started_at INTEGER NOT NULL,
			status_code INTEGER NOT NULL,
			provider TEXT NOT NULL,
			model TEXT NOT NULL,
			client TEXT NOT NULL,
			debug INTEGER NOT NULL,
			debug_session_id TEXT NOT NULL,
			cost REAL NOT NULL
		);
		CREATE TABLE request_debug (
			id TEXT PRIMARY KEY,
			session_id TEXT NOT NULL,
			captured_at INTEGER NOT NULL,
			expires_at INTEGER NOT NULL,
			payload TEXT NOT NULL
		);
	`); err != nil {
		t.Fatal(err)
	}
	type capture struct {
		id        string
		startedAt int64
		session   string
		expiresAt int64
		sidecar   bool
	}
	for _, c := range []capture{
		{id: "r-new", startedAt: 3000, session: "s", expiresAt: 2000, sidecar: true},
		// An empty id and ids padded with whitespace can have a sidecar, but
		// audit_capture_get rejects the empty one and the capture route trims
		// every lookup while the sidecar key is stored verbatim, so none of
		// them can be read back. The listing must not advertise them.
		{id: "", startedAt: 2900, session: "s", expiresAt: 2000, sidecar: true},
		{id: " r-padded ", startedAt: 2800, session: "s", expiresAt: 2000, sidecar: true},
		{id: "\tr-tab\t", startedAt: 2700, session: "s", expiresAt: 2000, sidecar: true},
		{id: "\u00a0r-nbsp\u00a0", startedAt: 2600, session: "s", expiresAt: 2000, sidecar: true},
		// An expired sidecar and a missing sidecar no longer hide the row: the
		// listing is sidecar-free, so both are listed and audit_capture_get is
		// the one place that answers 404 for them.
		{id: "r-expired", startedAt: 2500, session: "s", expiresAt: 500, sidecar: true},
		{id: "r-missing", startedAt: 2400, session: "s"},
		{id: "r-old", startedAt: 1000, session: "s", expiresAt: 2000, sidecar: true},
		{id: "r-semi", startedAt: 900, session: "a;b", expiresAt: 2000, sidecar: true},
		{id: "r-attach", startedAt: 800, session: "attach", expiresAt: 2000, sidecar: true},
		{id: "r-zero", startedAt: 0, session: "s", expiresAt: 0, sidecar: true},
	} {
		if _, err := db.Exec(`INSERT INTO requests
			(id, started_at, status_code, provider, model, client, debug, debug_session_id, cost)
			VALUES (?, ?, 200, 'local', 'demo', 'dev', 1, ?, 0.1)`,
			c.id, c.startedAt, c.session); err != nil {
			t.Fatalf("insert request %q: %v", c.id, err)
		}
		if !c.sidecar {
			continue
		}
		if _, err := db.Exec(`INSERT INTO request_debug
			(id, session_id, captured_at, expires_at, payload)
			VALUES (?, ?, ?, ?, '{}')`, c.id, c.session, c.startedAt, c.expiresAt); err != nil {
			t.Fatalf("insert sidecar %q: %v", c.id, err)
		}
	}
	query := func(statement string) []string {
		t.Helper()
		result, err := db.Query(statement)
		if err != nil {
			t.Fatalf("execute %q: %v", statement, err)
		}
		defer result.Close()
		var ids []string
		for result.Next() {
			var id, provider, model, client, session string
			var startedAt int64
			var status int
			var cost float64
			if err := result.Scan(&id, &startedAt, &status, &provider, &model, &client, &session, &cost); err != nil {
				t.Fatal(err)
			}
			ids = append(ids, id)
		}
		if err := result.Err(); err != nil {
			t.Fatal(err)
		}
		return ids
	}

	all := captureListingStatement("", nil, 10)
	ids := query(all)
	if !slices.Equal(ids, []string{"r-new", "r-expired", "r-missing", "r-old", "r-semi", "r-attach", "r-zero"}) {
		t.Fatalf("matched requests = %q, want every debug=1 row with a fetchable id, newest first, regardless of sidecar", ids)
	}
	for _, id := range ids {
		if id == "" || strings.TrimSpace(id) != id {
			t.Fatalf("listed id %q is not the canonical spelling audit_capture_get can fetch", id)
		}
	}
	// The statement never names request_debug and carries no statement-gate
	// spelling, so it passes the query route's audit-class denial.
	if strings.Contains(all, "request_debug") || strings.Contains(all, ";") || strings.Contains(strings.ToUpper(all), "ATTACH") {
		t.Fatalf("the statement must be sidecar-free and carry no statement-gate spelling: %q", all)
	}

	// The keyset predicate accepts an empty id as an exact boundary.
	older := captureListingStatement("", &pageCursor{StartMs: 2000, ID: ""}, 10)
	if ids := query(older); !slices.Equal(ids, []string{"r-old", "r-semi", "r-attach", "r-zero"}) {
		t.Fatalf("empty-id continuation = %q, want every older matched row", ids)
	}
	// A zero timestamp is a real key as well.
	zeroCursor := captureListingStatement("", &pageCursor{StartMs: 0, ID: "r-zero"}, 10)
	if ids := query(zeroCursor); len(ids) != 0 {
		t.Fatalf("zero-ms continuation = %q, want no row older than the zero key", ids)
	}

	// Schema-valid session spellings compare exactly without tripping the gate.
	for _, tc := range []struct{ session, want string }{
		{"a;b", "r-semi"},
		{"attach", "r-attach"},
	} {
		statement := captureListingStatement(tc.session, nil, 10)
		if strings.Contains(statement, tc.session) || strings.Contains(strings.ToUpper(statement), "ATTACH") {
			t.Fatalf("session %q must be hex encoded, not raw SQL source: %q", tc.session, statement)
		}
		if ids := query(statement); !slices.Equal(ids, []string{tc.want}) {
			t.Fatalf("session %q statement returned %q, want exactly %q", tc.session, ids, tc.want)
		}
	}
}

// TestCaptureIDTrimSpaceMatchesStrings pins the SQLite trim() character set to
// the Go rule the capture route and audit_capture_get apply. If the sets drift,
// a padded id could pass the listing filter and still be unreadable.
func TestCaptureIDTrimSpaceMatchesStrings(t *testing.T) {
	for r := rune(0); r <= unicode.MaxRune; r++ {
		contains := strings.ContainsRune(captureIDTrimSpace, r)
		if space := unicode.IsSpace(r); contains != space {
			t.Fatalf("trim set mismatch at %U: contains=%v IsSpace=%v", r, contains, space)
		}
	}
}

// TestAuditCapturesListExhaustion pins the non-advancing-cursor rule for the
// capture listing: a page that cannot advance, or that is short, ends the walk.
func TestAuditCapturesListExhaustion(t *testing.T) {
	proxy := newFakeProxy(t)
	proxy.json(http.MethodGet, bootstrapPath, minimalBootstrap)
	service := newTestService(t, proxy, Limits{})
	ctx := context.Background()

	// A short page is the end of the list, not an invitation to keep paging.
	proxy.json(http.MethodGet, schemaPath, `[{"id":"c1","started_at":10}]`)
	short, err := service.auditCapturesList(ctx, AuditCapturesListInput{Limit: 5})
	if err != nil {
		t.Fatal(err)
	}
	if short.More || !short.Exhausted {
		t.Fatalf("a short page must be exhaustion: %+v", short)
	}

	// A full page whose oldest row repeats the cursor that was sent cannot
	// advance: the next call would return the same rows forever.
	proxy.json(http.MethodGet, schemaPath, `[{"id":"c2","started_at":10},{"id":"c1","started_at":10}]`)
	stuck, err := service.auditCapturesList(ctx, AuditCapturesListInput{BeforeMs: cursorMs(10), BeforeID: cursorID("c1"), Limit: 2})
	if err != nil {
		t.Fatal(err)
	}
	if !stuck.Exhausted {
		t.Fatalf("a non-advancing cursor must be exhaustion: %+v", stuck)
	}

	// No captures at all is exhaustion too.
	proxy.json(http.MethodGet, schemaPath, `[]`)
	none, err := service.auditCapturesList(ctx, AuditCapturesListInput{Limit: 2})
	if err != nil {
		t.Fatal(err)
	}
	if !none.Exhausted || none.Returned != 0 {
		t.Fatalf("an empty list must be exhaustion: %+v", none)
	}
}

// TestAuditCapturesListFirstPageZeroCursorCountsAsProgress pins the first-page
// half of the capture listing's paging rule. A full first page can end at
// (0, ""), the zero timestamp with an empty record id; there is no sent cursor
// to compare against, so the returned pair is progress and the older row must
// remain reachable. The value check used to call that pair non-advancing and
// report exhaustion on the first page.
func TestAuditCapturesListFirstPageZeroCursorCountsAsProgress(t *testing.T) {
	proxy := newFakeProxy(t)
	proxy.json(http.MethodGet, bootstrapPath, minimalBootstrap)
	proxy.json(http.MethodGet, schemaPath, `[{"id":"c1","started_at":10},{"id":"","started_at":0}]`)
	service := newTestService(t, proxy, Limits{})

	first, err := service.auditCapturesList(context.Background(), AuditCapturesListInput{Limit: 2})
	if err != nil {
		t.Fatal(err)
	}
	if first.Exhausted {
		t.Fatalf("a first-page cursor at (0, \"\") must count as progress: %+v", first)
	}
	if !first.More || first.Returned != 2 {
		t.Fatalf("first page = %+v, want two records with more true", first)
	}
	if first.NextBeforeMs == nil || *first.NextBeforeMs != 0 ||
		first.NextBeforeID == nil || *first.NextBeforeID != "" {
		t.Fatalf("zero cursor = %+v, want ms 0 and an explicit empty id", first)
	}

	proxy.json(http.MethodGet, schemaPath, `[]`)
	second, err := service.auditCapturesList(context.Background(), AuditCapturesListInput{
		BeforeMs: first.NextBeforeMs, BeforeID: first.NextBeforeID, Limit: 2,
	})
	if err != nil {
		t.Fatalf("the zero cursor must be resumable: %v", err)
	}
	if !second.Exhausted || second.Returned != 0 {
		t.Fatalf("an empty continuation must be exhaustion: %+v", second)
	}
	continuation := proxy.last(t).Query.Get("q")
	if !strings.Contains(continuation, "(started_at, id) < (0, CAST(X'' AS TEXT))") {
		t.Fatalf("the zero/empty cursor must stay an exact keyset value: %q", continuation)
	}
}

// TestAuditCapturesListRefusesWithoutStorage pins the same prerequisite as the
// start path.
func TestAuditCapturesListRefusesWithoutStorage(t *testing.T) {
	proxy := newFakeProxy(t)
	proxy.json(http.MethodGet, bootstrapPath, storageOffBootstrap)
	service := newTestService(t, proxy, Limits{})
	if _, err := service.auditCapturesList(context.Background(), AuditCapturesListInput{}); err == nil ||
		!strings.Contains(err.Error(), "durable storage is disabled") {
		t.Fatalf("error = %v, want the storage prerequisite", err)
	}
	if len(proxy.requestsFor(http.MethodGet, schemaPath)) != 0 {
		t.Fatal("no listing may run without durable storage")
	}
}

// TestAuditCaptureGetPinsRecordIDAndSensitivity pins that the id is the request
// record id, that the document is returned as stored, and that the sensitivity
// warning travels with it.
func TestAuditCaptureGetPinsRecordIDAndSensitivity(t *testing.T) {
	document := `{"captured_at":"2026-01-01T00:00:00Z","request":{"body":{"messages":[{"content":"secret prompt"}]}},` +
		`"response":{"status_code":200,"body":{"choices":[]}}}`
	proxy := newFakeProxy(t)
	proxy.json(http.MethodGet, capturePath, document)
	service := newTestService(t, proxy, Limits{})

	out, err := service.auditCaptureGet(context.Background(), AuditCaptureGetInput{RecordID: "  rec-1\t"})
	if err != nil {
		t.Fatal(err)
	}
	if out.RecordID != "rec-1" || out.StoredBytes != len(document) {
		t.Fatalf("capture output = %+v, want the trimmed record id", out)
	}
	if got := proxy.requests()[0].Query.Get("id"); got != "rec-1" {
		t.Fatalf("lookup id = %q, want the trimmed record id", got)
	}
	decoded, ok := out.Document.(map[string]any)
	if !ok {
		t.Fatalf("the document must be returned as stored JSON: %T", out.Document)
	}
	if decoded["captured_at"] != "2026-01-01T00:00:00Z" {
		t.Fatalf("document mapping = %+v", decoded)
	}
	if !strings.Contains(out.Sensitive, "BODIES") {
		t.Fatalf("sensitivity warning = %q", out.Sensitive)
	}

	request := proxy.requestsFor(http.MethodGet, capturePath)[0]
	assertAuth(t, request)
	assertQuery(t, request, "id", "rec-1")
	assertNoQuery(t, request, "download")

	// An oversized document is withheld whole, never truncated into broken
	// JSON: the model raises max_bytes instead of reading a fragment.
	truncated, err := service.auditCaptureGet(context.Background(), AuditCaptureGetInput{RecordID: "rec-1", MaxBytes: 40})
	if err != nil {
		t.Fatal(err)
	}
	if !truncated.Truncation.Truncated || truncated.Document != nil || truncated.StoredBytes != len(document) {
		t.Fatalf("bounded capture = %+v", truncated)
	}
	if !strings.Contains(truncated.Truncation.Marker, "max_bytes") {
		t.Fatalf("marker must name the way to continue: %q", truncated.Truncation.Marker)
	}
}

// TestAuditCaptureGetErrors pins the missing-id and expired-document paths.
func TestAuditCaptureGetErrors(t *testing.T) {
	proxy := newFakeProxy(t)
	proxy.fail(http.MethodGet, capturePath, http.StatusNotFound, "debug capture not found", "")
	service := newTestService(t, proxy, Limits{})
	if _, err := service.auditCaptureGet(context.Background(), AuditCaptureGetInput{RecordID: "  "}); err == nil ||
		!strings.Contains(err.Error(), "record_id is required") {
		t.Fatalf("error = %v, want the missing-id message", err)
	}
	_, err := service.auditCaptureGet(context.Background(), AuditCaptureGetInput{RecordID: "gone"})
	if err == nil || !strings.Contains(err.Error(), "404") || !strings.Contains(err.Error(), "debug capture not found") {
		t.Fatalf("error = %v, want the proxy's 404", err)
	}
}

// TestAuditStartNamesTheSessionItActedOn is the two-session regression. The proxy
// edits a session IN PLACE, so taking the last session of the returned list
// reported a DIFFERENT session whenever the edited one was not the newest - and
// a model that then called audit_stop(session_id: started.id) stopped the wrong
// capture. With one session live the wrong answer is indistinguishable from the
// right one, which is why the old test never caught it.
func TestAuditStartNamesTheSessionItActedOn(t *testing.T) {
	// A create: one session already live, the new one appears alongside it.
	create := newFakeProxy(t)
	create.json(http.MethodGet, debugPath, liveDebugStatus)
	create.json(http.MethodGet, bootstrapPath, minimalBootstrap)
	create.json(http.MethodPost, debugPath, `{"ok":true,"enabled":true,"sessions":[`+
		`{"id":"s0","ran_ms":1,"captures":0},{"id":"s1","clients":["dev"],"ran_ms":2,"captures":0}],`+
		`"known_clients":["dev"],"known_providers":["local"],"known_models":["demo"],"ttl":"168h","max_bytes":"1MiB"}`)
	created, err := newTestService(t, create, Limits{}).auditStart(context.Background(), AuditStartInput{
		Clients: []string{"dev"}, Confirm: auditConfirmStart,
	})
	if err != nil {
		t.Fatal(err)
	}
	if created.Edited || created.Started.ID != "s1" {
		t.Fatalf("a create must report the id that appeared: %+v", created)
	}
	if created.Started.RanMs != 2 || len(created.Started.Clients) != 1 || created.Started.Clients[0] != "dev" {
		t.Fatalf("started must be the whole session in force, not an id: %+v", created.Started)
	}
	if len(created.Sessions) != 2 {
		t.Fatalf("both live sessions must be reported: %+v", created.Sessions)
	}

	// An edit of the OLDER session, while a newer one is live. The list is
	// unchanged apart from s0's fields, so "the last one" is the wrong answer.
	edit := newFakeProxy(t)
	edit.json(http.MethodGet, debugPath, `{"ok":true,"enabled":true,"sessions":[`+
		`{"id":"s0","ran_ms":1,"captures":0},{"id":"s1","clients":["dev"],"ran_ms":2,"captures":0}],`+
		`"known_clients":["dev"],"known_providers":["local"],"known_models":["demo"],"ttl":"168h","max_bytes":"1MiB"}`)
	edit.json(http.MethodGet, bootstrapPath, minimalBootstrap)
	edit.json(http.MethodPost, debugPath, `{"ok":true,"enabled":true,"sessions":[`+
		`{"id":"s0","clients":["dev"],"ran_ms":3,"captures":0},{"id":"s1","clients":["dev"],"ran_ms":2,"captures":0}],`+
		`"known_clients":["dev"],"known_providers":["local"],"known_models":["demo"],"ttl":"168h","max_bytes":"1MiB"}`)
	edited, err := newTestService(t, edit, Limits{}).auditStart(context.Background(), AuditStartInput{
		SessionID: "s0", Clients: []string{"dev"}, Confirm: auditConfirmStart,
	})
	if err != nil {
		t.Fatal(err)
	}
	if !edited.Edited || edited.Started.ID != "s0" {
		t.Fatalf("an edit must report the REQUESTED id, not the newest: %+v", edited)
	}
	if edited.Started.RanMs != 3 || len(edited.Started.Clients) != 1 || edited.Started.Clients[0] != "dev" {
		t.Fatalf("started must carry the edited session's own fields: %+v", edited.Started)
	}
	// And the id it reports is one audit_stop can actually stop.
	if _, err := newTestService(t, newFakeProxyWithDebugStop(t), Limits{}).auditStop(context.Background(),
		AuditStopInput{SessionID: edited.Started.ID}); err != nil {
		t.Fatal(err)
	}
}

// newFakeProxyWithDebugStop answers the one stop this test needs.
func newFakeProxyWithDebugStop(t *testing.T) *fakeProxy {
	t.Helper()
	proxy := newFakeProxy(t)
	proxy.json(http.MethodPost, debugPath, `{"ok":true,"enabled":true,"sessions":[{"id":"s1","ran_ms":1,"captures":0}],`+
		`"known_clients":["dev"],"known_providers":["local"],"known_models":["demo"],"ttl":"168h","max_bytes":"1MiB"}`)
	return proxy
}

// TestAuditStartDescriptionStatesTheVocabularyException pins the model-facing
// vocabulary rule in the registered description: names are checked only when
// the vocabulary is non-empty, and a vocabulary that cannot be read refuses the
// start instead of skipping the check. It checks the description only; the
// refusal limb itself is driven by
// TestAuditStartRefusesWhenTheCaptureStateCannotBeRead. The description used to
// state the unconditional rule, so a model on a proxy with an empty vocabulary
// would believe its names were always refused.
func TestAuditStartDescriptionStatesTheVocabularyException(t *testing.T) {
	session := connect(t, newTestService(t, newFakeProxy(t), Limits{}))
	listed, err := session.ListTools(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	description := ""
	for _, tool := range listed.Tools {
		if tool.Name == "audit_start" {
			description = tool.Description
		}
	}
	if description == "" {
		t.Fatal("audit_start is not registered")
	}
	for _, needle := range []string{"empty vocabulary", "skipped", "cannot be read", "refused"} {
		if !strings.Contains(description, needle) {
			t.Fatalf("the audit_start description must state the vocabulary boundary (%q): %q", needle, description)
		}
	}
	if strings.Contains(description, "must ALREADY be in the vocabulary") {
		t.Fatalf("the unconditional vocabulary rule must be gone: %q", description)
	}
}

// TestAuditStartRefusesAScopeThatMatchesNothing pins the vocabulary guard. A
// session scoped to a name the proxy has never seen would start, report
// enabled:true, and capture nothing - a silent no-op presented as success.
func TestAuditStartRefusesAScopeThatMatchesNothing(t *testing.T) {
	proxy := newFakeProxy(t)
	proxy.json(http.MethodGet, debugPath, liveDebugStatus)
	proxy.json(http.MethodGet, bootstrapPath, minimalBootstrap)
	service := newTestService(t, proxy, Limits{})
	ctx := context.Background()
	for _, tc := range []struct {
		name      string
		in        AuditStartInput
		want      string
		wantKnown string
	}{
		{"unknown client", AuditStartInput{Clients: []string{"devi"}, Confirm: auditConfirmStart},
			`clients "devi" is not a known capture scope`, "Known clients: dev"},
		{"unknown provider", AuditStartInput{Providers: []string{"locla"}, Confirm: auditConfirmStart},
			`providers "locla" is not a known capture scope`, "Known providers: local"},
		{"unknown model", AuditStartInput{Models: []string{"gpt-nope"}, Confirm: auditConfirmStart},
			`models "gpt-nope" is not a known capture scope`, "Known models: demo"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := service.auditStart(ctx, tc.in)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("error = %v, want one mentioning %q", err, tc.want)
			}
			// The refusal must offer the vocabulary that would have worked.
			if !strings.Contains(err.Error(), tc.wantKnown) {
				t.Fatalf("the refusal must list the known values (%q), got %q", tc.wantKnown, err)
			}
		})
	}
	if len(proxy.requestsFor(http.MethodPost, debugPath)) != 0 {
		t.Fatal("a refused scope must not start a session")
	}
	// A known name on an edit is accepted, and one known name among several
	// unknowns is still refused: the check is per name.
	if _, err := service.auditStart(ctx, AuditStartInput{SessionID: "s0", Clients: []string{"cli"}, Confirm: auditConfirmStart}); err == nil ||
		!strings.Contains(err.Error(), "not a known capture scope") {
		t.Fatalf("an unknown name on an edit must be refused too, got %v", err)
	}
	// An empty vocabulary is not a reason to refuse every name: a proxy that has
	// seen nothing would make the tool unusable, not safer.
	proxy.json(http.MethodGet, debugPath, `{"ok":true,"enabled":false,"sessions":null,`+
		`"known_clients":null,"known_providers":null,"known_models":null,"ttl":"168h","max_bytes":"1MiB"}`)
	proxy.json(http.MethodPost, debugPath, `{"ok":true,"enabled":true,"sessions":[{"id":"s9","clients":["brand-new"],"ran_ms":1,"captures":0}],`+
		`"known_clients":null,"known_providers":null,"known_models":null,"ttl":"168h","max_bytes":"1MiB"}`)
	if _, err := service.auditStart(ctx, AuditStartInput{Clients: []string{"brand-new"}, Confirm: auditConfirmStart}); err != nil {
		t.Fatalf("an empty vocabulary must not refuse every name: %v", err)
	}
}

// TestAuditStartRefusesWhenTheCaptureStateCannotBeRead pins the other limb of
// the vocabulary rule: the check is skipped only for an EMPTY vocabulary, never
// for a read failure. A debug read that fails must refuse the start, because a
// session whose names were never checked could capture nothing while reporting
// success.
func TestAuditStartRefusesWhenTheCaptureStateCannotBeRead(t *testing.T) {
	proxy := newFakeProxy(t)
	proxy.fail(http.MethodGet, debugPath, http.StatusInternalServerError, "capture state unavailable", "")
	service := newTestService(t, proxy, Limits{})
	_, err := service.auditStart(context.Background(), AuditStartInput{
		Clients: []string{"dev-traffic"}, Confirm: auditConfirmStart,
	})
	if err == nil {
		t.Fatal("a start whose scope vocabulary cannot be read must be refused")
	}
	for _, needle := range []string{"read the capture session state before starting", "capture state unavailable"} {
		if !strings.Contains(err.Error(), needle) {
			t.Fatalf("error %q must mention %q", err, needle)
		}
	}
	if len(proxy.requestsFor(http.MethodPost, debugPath)) != 0 {
		t.Fatal("a refused start must not create a session")
	}
}

// TestRetentionNoteIsTrueAboutPurge pins the claim the audit surface used to
// make and did not deserve: "there is no delete endpoint". There is no
// capture-specific one, but a purge deletes the stored capture document of every
// request it matches, and an operator who believes otherwise loses their
// evidence.
func TestRetentionNoteIsTrueAboutPurge(t *testing.T) {
	if strings.Contains(retentionNote, "no delete endpoint") {
		t.Fatalf("the retention note must not claim captures are undeletable: %q", retentionNote)
	}
	for _, needle := range []string{
		"does NOT delete",
		"no capture-specific delete endpoint",
		"a purge does remove the stored capture document of every request it matches",
	} {
		if !strings.Contains(retentionNote, needle) {
			t.Fatalf("the retention note must say %q, got %q", needle, retentionNote)
		}
	}
	if strings.Contains(purgeNote, "debug capture") {
		t.Fatalf("the purge note must not claim captures survive: %q", purgeNote)
	}
}
