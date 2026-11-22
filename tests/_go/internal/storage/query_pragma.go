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

// TestHandleQueryPragma pins the accepted PRAGMA surface end to end through
// the real endpoint: table_info(requests) returns the requests column set and
// journal_mode returns the WAL mode the store opened with, both as the same
// flat JSON row array a SELECT produces. Execution reuses the one bounded
// queryScan; there is no second pipeline.
func TestHandleQueryPragma(t *testing.T) {
	path := testDatabase(t)
	s, err := Open(path, testOpts)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()

	rows := func(q string) []map[string]any {
		t.Helper()
		req := httptest.NewRequest("GET", "/metrics/query?q="+url.QueryEscape(q), nil)
		w := httptest.NewRecorder()
		s.HandleQuery(w, req)
		if w.Code != http.StatusOK {
			t.Fatalf("q=%q: status = %d, want 200 (body: %s)", q, w.Code, w.Body.String())
		}
		var out []map[string]any
		if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil {
			t.Fatalf("q=%q: body is not a JSON row array: %v (%s)", q, err, w.Body.String())
		}
		return out
	}

	// table_info answers one row per column; the requests.id column is the
	// schema's own TEXT primary key.
	info := rows("PRAGMA table_info(requests)")
	if len(info) == 0 {
		t.Fatal("table_info(requests) returned no columns")
	}
	found := false
	for _, column := range info {
		if column["name"] == "id" {
			found = true
			if column["type"] != "TEXT" {
				t.Errorf("id column type = %v, want TEXT", column["type"])
			}
		}
	}
	if !found {
		t.Fatalf("table_info(requests) is missing the id column: %v", info)
	}
	// Case-insensitive name and the single-quoted literal argument form are
	// the same accepted statement.
	if quoted := rows("pragma TABLE_INFO('requests')"); len(quoted) != len(info) {
		t.Fatalf("quoted/case-insensitive form returned %d columns, want %d", len(quoted), len(info))
	}

	// A single-value read is a one-row result through the same scan.
	mode := rows("PRAGMA journal_mode")
	if len(mode) != 1 || mode[0]["journal_mode"] != "wal" {
		t.Fatalf("journal_mode = %v, want one row reading wal", mode)
	}
}

// TestHandleQueryPragmaRefusals pins the refusal wire shape: every refused
// PRAGMA answers the same flat 400 error document the SELECT arm uses, with
// the PRAGMA sentinel's explicit message (SQLite would silently ignore an
// unknown pragma, so the refusal must say why).
func TestHandleQueryPragmaRefusals(t *testing.T) {
	path := testDatabase(t)
	s, err := Open(path, testOpts)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()

	for _, q := range []string{
		"PRAGMA journal_mode = WAL",
		"PRAGMA wal_checkpoint",
		"PRAGMA database_list",
		"PRAGMA not_a_real_pragma",
	} {
		req := httptest.NewRequest("GET", "/metrics/query?q="+url.QueryEscape(q), nil)
		w := httptest.NewRecorder()
		s.HandleQuery(w, req)
		if w.Code != http.StatusBadRequest {
			t.Errorf("q=%q: status = %d, want 400", q, w.Code)
			continue
		}
		var body struct {
			Error string `json:"error"`
		}
		if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
			t.Errorf("q=%q: body is not the flat error shape: %v (%s)", q, err, w.Body.String())
			continue
		}
		if body.Error != errNotReadOnlyPragma.Error() {
			t.Errorf("q=%q: error = %q, want %q", q, body.Error, errNotReadOnlyPragma.Error())
		}
	}
}

// TestValidateQueryPragmaRejects is the deny-by-default table: assignment
// forms (both spellings), side-effecting and expensive pragmas, unknown
// pragmas, the path-disclosing database_list, malformed arguments, schema
// qualifiers, comment smuggling and terminators all refuse with the PRAGMA
// sentinel before any prepare.
func TestValidateQueryPragmaRejects(t *testing.T) {
	for _, q := range []string{
		// Assignment forms: `= value` and `(value)` are identical semantics.
		"PRAGMA journal_mode = WAL",
		"PRAGMA journal_mode(WAL)",
		"PRAGMA user_version=5",
		"PRAGMA user_version(5)",
		"PRAGMA writable_schema=ON",
		"PRAGMA cache_size=-2000",
		"PRAGMA synchronous = OFF",
		// Side-effecting or expensive even without an assignment.
		"PRAGMA wal_checkpoint",
		"PRAGMA wal_checkpoint(TRUNCATE)",
		"PRAGMA optimize",
		"PRAGMA shrink_memory",
		"PRAGMA incremental_vacuum",
		"PRAGMA integrity_check",
		"PRAGMA quick_check",
		"PRAGMA foreign_key_check",
		// Unknown pragmas: SQLite silently ignores them, the gate must not.
		"PRAGMA not_a_real_pragma",
		"PRAGMA table_info_v2",
		"PRAGMA",
		// Path disclosure: the reason the pragma_ family is denied.
		"PRAGMA database_list",
		"PRAGMA main.database_list",
		// Malformed arguments for both shapes.
		"PRAGMA table_info()",
		"PRAGMA table_info",
		"PRAGMA table_info(requests, extra)",
		"PRAGMA table_info(a b)",
		"PRAGMA journal_mode()",
		"PRAGMA index_list()",
		// Schema qualifiers and alternate quoting are outside the grammar.
		"PRAGMA main.journal_mode",
		"PRAGMA temp.table_info(requests)",
		`PRAGMA "journal_mode"`,
		`PRAGMA table_info("requests")`,
		"PRAGMA [journal_mode]",
		// Comment smuggling, including behind a literal or a newline.
		"PRAGMA journal_mode -- x",
		"PRAGMA journal_mode/*x*/",
		"PRAGMA /*x*/ journal_mode",
		"PRAGMA table_info(requests) -- c",
		"PRAGMA journal_mode\n-- c",
		"PRAGMA journal_mode /*x*/ = WAL",
		"PRAGMA table_info('a--b')",
		// A terminator inside a literal is refused lexically, like the
		// SELECT arm's raw-text stance.
		"PRAGMA table_info('a;b')",
		// Unicode lookalikes of allowlisted names: the case-insensitive
		// class matches the Kelvin sign U+212A and the long s U+017F, and
		// the Kelvin spelling would reach the allowlist through case
		// folding, so the ASCII-only refusal must catch them first.
		"PRAGMA loc\u212Aing_mode",
		"PRAGMA index_li\u017Ft(requests)",
		// A non-ASCII argument literal is the documented refused cost.
		"PRAGMA table_info('café')",
	} {
		if _, err := validateQuery(q); !errors.Is(err, errNotReadOnlyPragma) {
			t.Errorf("validateQuery(%q) = %v, want errNotReadOnlyPragma", q, err)
		}
	}
}

// TestValidateQueryPragmaMultiStatement pins both orders: a PRAGMA-leading
// string with a terminator refuses in the PRAGMA arm, and a SELECT-leading
// string with a trailing PRAGMA still refuses in the unchanged SELECT arm.
func TestValidateQueryPragmaMultiStatement(t *testing.T) {
	for _, q := range []string{
		"PRAGMA journal_mode; SELECT 1",
		"PRAGMA table_info(requests); PRAGMA journal_mode",
		"PRAGMA journal_mode; DROP TABLE requests",
	} {
		if _, err := validateQuery(q); !errors.Is(err, errNotReadOnlyPragma) {
			t.Errorf("validateQuery(%q) = %v, want errNotReadOnlyPragma", q, err)
		}
	}
	if _, err := validateQuery("SELECT 1; PRAGMA journal_mode"); !errors.Is(err, errNotSelect) {
		t.Errorf("SELECT-leading multi-statement must keep the SELECT arm's refusal, got %v", err)
	}
}

// TestValidateQueryPragmaAllowlistForms sweeps the allowlist owner: every
// entry accepts its canonical form (case-insensitively) and refuses the wrong
// argument shape, so a new entry cannot land with a shape the grammar does
// not actually enforce. The semantic classification itself is pinned by the
// refusal table above.
func TestValidateQueryPragmaAllowlistForms(t *testing.T) {
	if len(readOnlyPragmas) == 0 {
		t.Fatal("the allowlist is empty")
	}
	for name, shape := range readOnlyPragmas {
		bare := "PRAGMA " + name
		withArg := bare + "(requests)"
		accepted, refused := bare, withArg
		if shape == pragmaNameArg {
			accepted, refused = withArg, bare
		}
		if _, err := validateQuery(accepted); err != nil {
			t.Errorf("validateQuery(%q) = %v, want acceptance", accepted, err)
		}
		if _, err := validateQuery(strings.ToLower(accepted)); err != nil {
			t.Errorf("lower-case form of %q must be accepted: %v", accepted, err)
		}
		if _, err := validateQuery(refused); !errors.Is(err, errNotReadOnlyPragma) {
			t.Errorf("validateQuery(%q) = %v, want the wrong-shape refusal", refused, err)
		}
	}
}
