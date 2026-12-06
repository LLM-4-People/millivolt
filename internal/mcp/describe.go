package mcp

import (
	"context"
	"slices"
	"strconv"
	"strings"

	"github.com/LLM-4-People/millivolt/internal/config"
	"github.com/LLM-4-People/millivolt/internal/metrics"
)

// sortedSet renders a name set in a stable order, so describe output does not
// depend on map iteration.
func sortedSet(names map[string]bool) []string {
	out := make([]string, 0, len(names))
	for name := range names {
		out = append(out, name)
	}
	slices.Sort(out)
	return out
}

// DescribeOutput is the reference an LLM needs before it can write good SQL or
// call any other tool. It is deliberately self-contained: schema, column
// semantics, the health predicates, the filter vocabularies, the live known-*
// sets and the server's own result limits.
type DescribeOutput struct {
	// Schema is the live SQLite schema exactly as the running database holds
	// it, read through the same bounded SELECT and read-only PRAGMA reader
	// every query uses.
	Schema []SchemaObject `json:"schema" jsonschema:"live sqlite_schema contents for the running database"`
	// Storage reports whether durable storage is on. With it off, query,
	// captures and the durable log page cannot work.
	Storage StorageInfo `json:"storage"`
	// Tables documents the columns an analysis actually uses.
	Tables []TableDoc `json:"tables"`
	// Predicates are the exact SQL health predicates, so a model never has to
	// guess what "is an error" means.
	Predicates PredicateDoc `json:"predicates"`
	// Vocabularies are the accepted values of every filter dimension and of the
	// live status selector. A dimension listed with an empty Values is free text
	// and points at the values tool.
	Vocabularies []VocabularyDoc `json:"vocabularies"`
	// KnownClients/Providers/Models are the live capture-scope vocabularies.
	KnownClients   []string `json:"known_clients"`
	KnownProviders []string `json:"known_providers"`
	KnownModels    []string `json:"known_models"`
	// KnownTools are the tool names the most recent live records actually
	// carried. They are from the ring, not from all history.
	KnownTools []string `json:"known_tools"`
	// Indexes lists the indexes a query planner can use, including the absence
	// of one on status_code.
	Indexes []string `json:"indexes"`
	// Limits are this server's result limits, so a model can size a query
	// instead of discovering the ceiling by being cut off.
	Limits LimitDoc `json:"limits"`
	// Notes carries the few rules that are not expressible as a table.
	Notes []string `json:"notes"`
}

// VocabularyDoc bounds one dimension's value space. A dimension whose values are
// a closed set lists them; a free-text dimension says so and points at the
// values tool, because an unknown value on those is an empty SUCCESS and not an
// error, which is the single most damaging gap in an otherwise silent surface.
type VocabularyDoc struct {
	Dimension string   `json:"dimension" jsonschema:"the filter dimension, or live_statuses for the s= selector"`
	Values    []string `json:"values" jsonschema:"the accepted values, or an empty array when the dimension is free text"`
	Note      string   `json:"note" jsonschema:"how this value space is bounded, and what a wrong value does"`
}

// SchemaObject is one row of sqlite_schema.
type SchemaObject struct {
	Type  string `json:"type" jsonschema:"object type: table, index, view or trigger"`
	Name  string `json:"name" jsonschema:"object name"`
	Table string `json:"tbl_name" jsonschema:"owning table for an index or trigger"`
	SQL   string `json:"sql,omitempty" jsonschema:"exact DDL as the running database stores it"`
}

// StorageInfo reports durable-storage availability.
type StorageInfo struct {
	Enabled        bool   `json:"enabled" jsonschema:"false means query, capture and durable paging are unavailable"`
	Dropped        uint64 `json:"dropped" jsonschema:"records dropped by write-channel overflow since boot"`
	TotalsDegraded bool   `json:"totals_degraded" jsonschema:"true when since-inception totals exclude a failed boot scan"`
}

// TableDoc documents one table's columns.
type TableDoc struct {
	Table   string      `json:"table" jsonschema:"table name"`
	Summary string      `json:"summary" jsonschema:"what the table holds"`
	Columns []ColumnDoc `json:"columns" jsonschema:"the columns an analysis uses, with their units and meaning"`
	Notes   []string    `json:"notes,omitempty" jsonschema:"table-specific rules a query author must know"`
}

// ColumnDoc documents one column.
type ColumnDoc struct {
	Name    string `json:"name" jsonschema:"exact column name"`
	Type    string `json:"type" jsonschema:"storage type"`
	Unit    string `json:"unit,omitempty" jsonschema:"unit of the stored value"`
	Meaning string `json:"meaning" jsonschema:"what the column means and how to use it"`
}

// PredicateDoc carries the health predicates as ready-to-use SQL.
type PredicateDoc struct {
	IsError     string `json:"is_error" jsonschema:"exact SQL for the canonical error predicate"`
	RateLimited string `json:"rate_limited" jsonschema:"exact SQL for a request that hit a rate-limit class - a 429, the effective in-band status, a provider rate-limit type or code, or such an attempt - on the final response or any absorbed or in-band attempt"`
	Note        string `json:"note" jsonschema:"why 429 alone is not an error"`
}

// LimitDoc reports the server's result limits.
type LimitDoc struct {
	QueryMaxRows        int    `json:"query_max_rows" jsonschema:"default row limit when max_rows is omitted; an explicit max_rows may raise it up to query_max_rows_ceiling"`
	QueryMaxRowsCeiling int    `json:"query_max_rows_ceiling" jsonschema:"hard client-side ceiling for an explicit query max_rows argument"`
	QueryMaxBytes       int    `json:"query_max_bytes" jsonschema:"this server's client-side cap on the encoded size of one query result"`
	LogPageMin          int    `json:"log_page_min" jsonschema:"smallest durable log page the proxy accepts"`
	LogPageMax          int    `json:"log_page_max" jsonschema:"largest durable log page the proxy accepts"`
	DefaultPageSize     int    `json:"default_page_size" jsonschema:"default page size for records, values and capture listings"`
	ExplorerGroups      int    `json:"explorer_max_groups" jsonschema:"maximum groups an explorer response carries"`
	ChartMaxBuckets     int    `json:"chart_max_buckets" jsonschema:"maximum chart buckets in a response"`
	PrometheusMaxLines  int    `json:"prometheus_max_lines" jsonschema:"exposition lines this server returns before truncation"`
	CaptureMaxBytes     int    `json:"capture_max_bytes" jsonschema:"capture document size above which the document is withheld whole"`
	MaxScopeFilters     int    `json:"max_scope_filters" jsonschema:"maximum repeated filters in one scope"`
	ServerQueryRowLimit string `json:"server_query_row_limit" jsonschema:"the proxy's own storage_query_max_rows, enforced with HTTP 413"`
}

// Describe assembles the reference. The schema probe goes through the same
// bounded reader as every other query; if durable storage is off the proxy
// answers 503 and that is reported as data, not as a tool failure, because the
// rest of the reference is still true.
func (s *Service) describe(ctx context.Context, _ DescribeInput) (*DescribeOutput, error) {
	out := &DescribeOutput{
		Schema:         []SchemaObject{},
		Vocabularies:   vocabularies,
		KnownClients:   []string{},
		KnownProviders: []string{},
		KnownModels:    []string{},
		KnownTools:     []string{},
		Limits: LimitDoc{
			QueryMaxRows:        s.limits.QueryMaxRows,
			QueryMaxRowsCeiling: config.MCPQueryMaxRowsMax,
			QueryMaxBytes:       s.limits.QueryMaxBytes,
			LogPageMin:          logPageMin,
			LogPageMax:          logPageMax,
			DefaultPageSize:     s.limits.PageSize,
			ExplorerGroups:      explorerMaxGroups,
			ChartMaxBuckets:     chartMaxBuckets,
			PrometheusMaxLines:  prometheusMaxLines,
			CaptureMaxBytes:     s.limits.CaptureBytes,
			MaxScopeFilters:     maxScopeFilters,
			ServerQueryRowLimit: serverQueryRowLimitNote,
		},
		Indexes:    RequestIndexes,
		Tables:     tableDocs,
		Predicates: definePredicates(),
		Notes: []string{
			"Timestamps are Unix MILLISECONDS, not seconds: started_at, first_token_at, last_token_at, first_answer_at, first_reasoning_at and final_attempt_at.",
			"ttft_ms, duration_ms, processing_ms, queue_wait_ms, retry_after_ms, upstream_connect_ms, upstream_tls_ms and upstream_ttfb_ms are integer milliseconds.",
			"cost is USD. gen_tps is the single TPS metric, in tokens per second.",
			"attempts and tool_names are JSON TEXT columns holding an array, or 'null' when there is no value: use json_each(attempts) or json_extract(attempts, '$[0].status_code').",
			"There is NO unixnow() function in this SQLite build. For a relative window use strftime('%s','now')*1000, " +
				"for example WHERE started_at >= strftime('%s','now')*1000 - 3600000 for the last hour.",
			"Use keyset pagination (WHERE (started_at, id) < (?, ?)) rather than OFFSET for deep history; OFFSET degrades on every page.",
			"For history older than the snapshot window, use the records tool with its paired before_ms/before_id cursor. " + snapshotCapRule,
			"dashboard_version is a frontend asset fingerprint, not an API version. There is no API versioning and no published stability contract.",
			"Filters in the export and purge grammars match raw stored values, never canonicalized model names. " +
				"The explore, chart and records scope filters are the opposite: they match the CANONICAL model spelling the proxy derives " +
				"from its model_rules, which is what the values tool on dim 'model' enumerates.",
			"Structural limits worth knowing before you plan a query: explore has NO time window and breaks history down by ONE dimension, " +
				"so it cannot cross-tabulate; chart is the only windowed tool and cannot group; query is the only tool that can express a time range in SQL. " +
				"The explorer caps groups at " + strconv.Itoa(explorerMaxGroups) + " and the chart caps buckets at " + strconv.Itoa(chartMaxBuckets) + " SERVER-SIDE, " +
				"so those drops happen in the proxy and the tools' own truncated flag is false when groups were dropped.",
		},
	}

	snapshot, err := s.client.bootstrapFields(ctx, "live")
	if err != nil {
		return nil, err
	}
	out.Storage = StorageInfo{
		Enabled:        snapshot.Storage.Enabled,
		Dropped:        snapshot.Storage.Dropped,
		TotalsDegraded: snapshot.Storage.TotalsDegraded,
	}
	out.KnownTools = observedToolNames(snapshot.Records)

	status, err := s.client.debug(ctx)
	if err != nil {
		// The capture vocabulary is a convenience; losing it must not hide the
		// schema and the predicates.
		out.Notes = append(out.Notes, "known_clients/providers/models could not be read: "+err.Error())
	} else {
		out.KnownClients = list(status.KnownClients)
		out.KnownProviders = list(status.KnownProviders)
		out.KnownModels = list(status.KnownModels)
	}

	schemaRows, err := s.client.querySQL(ctx, schemaStatement)
	if err != nil {
		if !snapshot.Storage.Enabled {
			out.Notes = append(out.Notes,
				"the live schema probe needs durable storage (storage.enabled is false), so only the static reference below is available")
			return out, nil
		}
		return nil, err
	}
	out.Schema = make([]SchemaObject, 0, len(schemaRows))
	for _, row := range schemaRows {
		out.Schema = append(out.Schema, SchemaObject{
			Type:  rowString(row, "type"),
			Name:  rowString(row, "name"),
			Table: rowString(row, "tbl_name"),
			SQL:   rowString(row, "sql"),
		})
	}
	return out, nil
}

// DescribeInput takes no arguments: the reference is a property of the running
// proxy, not of a request.
type DescribeInput struct{}

// StatusClasses are the explorer's status facet values, exactly as the proxy
// derives them (internal/web statusClass). They are NOT the HTTP class
// shorthand a reader would guess: there is no 3xx class at all - anything
// outside 2xx/4xx/5xx, including every 3xx and any status below 200, falls
// into "err" - and a 499 is its own "cancel" class rather than a 4xx. Listing
// a 3xx here would make `f=status:3xx` a silently empty filter, and omitting
// cancel would hide the class every client abort falls into.
var StatusClasses = []string{"2xx", "cancel", "4xx", "5xx", "err"}

// TimeBuckets are the values of the `time` dimension: a server-local daypart,
// NOT a duration. The proxy computes them from the record's start time
// (internal/metrics TimeBucket), so `f=time:24h` is a valid-looking filter that
// matches nothing, and the only way to select a recent window is the chart
// window or a started_at range in SQL.
var TimeBuckets = []string{"night", "work", "evening", "weekend"}

// ErrorFilterKeys are the three fields an `error` filter value is built from. The
// proxy joins them with '|' in that order (internal/web errorKey), and fills the
// derived parts where it can: a missing type becomes http_<status> and a missing
// code becomes the status. It cannot always fill them (an attempt with no status,
// or an error with no message), so a part CAN be empty: a real key is
// "server_error|500|". The parts are the stored error_type, error_code and
// error_msg.
var ErrorFilterKeys = []string{"type", "code", "message"}

// ErrorKeyExamples are real error filter keys the proxy's errorKey grammar
// produces, one per shape the vocabulary note calls out. Each is checked
// against the owner, internal/web errorEntries plus errorKey, by the web
// package's TestMCPErrorKeyExamplesAreProducedByTheOwner; a key nothing
// produces (the old note showed "other||") fails that test.
var ErrorKeyExamples = []string{"server_error|500|", `a\|b|c|d`}

// RequestIndexes is the published planner reference: the durable indexes a
// query can use, plus the explicit statement that nothing else is indexed -
// error_type and cost are the named exemplars, and any column the listed
// indexes do not cover is unindexed too. The durable schema in
// internal/storage is the owner, and the storage-side
// TestRequestIndexReferenceMatchesTheDurableSchema test compares this list
// against the DDL itself in both directions, so an index added, removed or
// renamed on either side cannot drift.
var RequestIndexes = []string{
	"idx_requests_log(started_at, id): the only request-log index and the keyset order the durable log page and deep history use. The log page pushes provider, client, key_hash, conversation_id and the canonical numeric displayed status (in_band_status when present, otherwise status_code) into SQL and rechecks them per scanned row; model, status classes, tools, errors and time buckets stay Go-owned. The ordered export and purge use the separate filter surface (provider, model, client, conversation_id, error_type, status_code, has_error, debug and time bounds; no key_hash) and an equality-only count or purge scans the table. Its leading started_at also serves a started_at-only range",
	"idx_request_debug_expires(expires_at): the capture TTL sweep",
	"idx_request_debug_session(session_id): captures by session",
	"there is NO index on provider, model, client, key_hash, conversation_id, status_code, error_type or cost - nor on any column idx_requests_log does not cover; an exact log-page predicate is rechecked on the ordered scan, and any other filter scans the table",
}

// vocabularies is the one owner of every filter dimension's value space. A
// dimension with no closed set says so and points at the values tool, which is
// how a model discovers the names before filtering on them.
var vocabularies = []VocabularyDoc{
	{
		Dimension: "status",
		Values:    StatusClasses,
		Note: "the proxy's own status classes, not HTTP shorthand: there is no 3xx class (anything outside 2xx/4xx/5xx, including 3xx and below 200, is 'err'), " +
			"499 is 'cancel' and not a 4xx. " +
			"The s= selector is a DIFFERENT vocabulary: an exact code or a live class",
	},
	{
		Dimension: "live_statuses",
		Values:    LiveStatusClasses,
		Note:      "what the s= selector accepts beside the displayed status; it is not the status dimension",
	},
	{
		Dimension: "time",
		Values:    TimeBuckets,
		Note: "a server-local daypart bucket, NOT a duration: 'time:24h' matches nothing. " +
			"weekend is Saturday or Sunday, night is before 08:00, work is 08:00 to 16:00, evening is from 16:00, in the server's local time",
	},
	{
		Dimension: "error",
		Values:    ErrorFilterKeys,
		Note: "a filter value is type|code|message joined with '|', in that order, from the stored error_type, error_code and error_msg. " +
			"A backslash escapes a backslash or the '|' separator inside a part, so a type containing '|' is written a\\|b; ordinary parts " +
			"need no escaping. The proxy fills a missing type with http_<status> and a missing code with the status where it can, but a part " +
			"CAN be empty (real keys are " + strings.Join(ErrorKeyExamples, " or ") + "), so a value is three parts even when one is blank. " +
			"Use the values tool on error_type, error_code and error_message to discover them",
	},
	{
		Dimension: "tool",
		Values:    []string{},
		Note: "the tool names carried by the request's tool_names array; free text. known_tools lists what the most recent live records carried, " +
			"and the values tool on dim 'tool' enumerates them across durable history",
	},
	{
		Dimension: "client",
		Values:    []string{},
		Note:      "free text: the proxy's client classification. Use the values tool on dim 'client'. An unknown value is an EMPTY result, not an error",
	},
	{
		Dimension: "provider",
		Values:    []string{},
		Note:      "free text: the upstream provider label. Use the values tool on dim 'provider'. An unknown value is an EMPTY result, not an error",
	},
	{
		Dimension: "model",
		Values:    []string{},
		Note: "the CANONICAL spelling the explore, chart and records filters match, folded through the proxy's configured model_rules; " +
			"the values tool on dim 'model' enumerates those canonical names. A raw stored spelling matches nothing. An unknown value is an EMPTY result, not an error",
	},
	{
		Dimension: "conversation",
		Values:    []string{},
		Note: "the conversation_id grouping key. The values tool lists the most frequent ones, but this dimension is not enumerable exhaustively " +
			"because history holds many conversations",
	},
	{
		Dimension: "key",
		Values:    []string{},
		Note:      "the key_hash (a SHA-256 prefix digest of the upstream key, never the key). The values tool enumerates the digests in use",
	},
}

// observedToolNames reads the tool names the live snapshot's recent records
// actually carried. It costs no extra request because the snapshot is already
// fetched, and it is labelled as live-ring evidence in the field's meaning
// rather than as a history-wide vocabulary, which is what the values tool is for.
func observedToolNames(records []map[string]any) []string {
	seen := map[string]bool{}
	for _, record := range records {
		names, ok := record["tool_names"].([]any)
		if !ok {
			continue
		}
		for _, name := range names {
			if text, ok := name.(string); ok && text != "" {
				seen[text] = true
			}
		}
	}
	return sortedSet(seen)
}

// schemaLimits documents the proxy's own bounds. They are constants here
// because they describe the API this server speaks, and describe must state
// them even before any query runs; the config-driven storage_query_max_rows is
// quoted as prose because it is per-deployment.
//
// The log page band is derived from the MCP config band rather than restated,
// so a band change cannot leave a stale number in the reference. The
// explorer/chart caps have no exported owner (internal/web xpNodeCap and
// chartMaxBuckets+1), so they remain literals pinned by a contract test.
const (
	logPageMin              = config.MCPPageSizeMin
	logPageMax              = config.MCPPageSizeMax
	explorerMaxGroups       = 24
	chartMaxBuckets         = 31
	serverQueryRowLimitNote = "storage_query_max_rows (per-deployment, 413 past it); storage_query_max_bytes bounds the encoded result"
)

// snapshotCapRule is the one statement of the full-snapshot bound, shared by
// the snapshot tool description and this reference. The multiplier matches
// internal/web BootRingCapMul: cmd/proxy applies it only when durable storage
// backs the ring and leaves the limit at 0 otherwise, so the storage-off
// branch is part of the contract rather than an omission. The value is a
// literal here because importing internal/web from this package would create a
// cycle through its MCP mirror tests; the drift test owns the comparison.
const snapshotCapRule = "A full snapshot is capped at 2 * dash_log_rows records when durable storage is enabled; with storage off the ring is the only history and the snapshot is not capped."

// tableDocs is the column reference. It documents the columns an analysis
// actually uses rather than restating DDL, which the live schema probe above
// already returns exactly.
var tableDocs = []TableDoc{
	{
		Table:   "requests",
		Summary: "one finalized request per row; the whole history, and the only table most analysis needs",
		Columns: []ColumnDoc{
			{Name: "id", Type: "TEXT", Meaning: "primary key; also the id the debug capture endpoint takes"},
			{Name: "provider", Type: "TEXT", Meaning: "upstream provider label"},
			{Name: "model", Type: "TEXT", Meaning: "requested model, raw spelling (never canonicalized)"},
			{Name: "provider_model", Type: "TEXT", Meaning: "model the upstream echoed back, when it differs"},
			{Name: "client", Type: "TEXT", Meaning: "recorded client identity: the X-Proxy-Client label or the inferred user-agent identity (for example desktop-client)"},
			{Name: "key_hash", Type: "TEXT", Meaning: "SHA-256 of the upstream key; never the key"},
			{Name: "user_agent", Type: "TEXT", Meaning: "raw client user agent"},
			{Name: "client_ip", Type: "TEXT", Meaning: "client address as observed; may be a proxy address, so treat it as a hint, not an identity"},
			{Name: "client_lang", Type: "TEXT", Meaning: "client-declared language, when the client sent one"},
			{Name: "method", Type: "TEXT", Meaning: "inbound HTTP method"},
			{Name: "status_code", Type: "INTEGER", Meaning: "final HTTP status returned to the client"},
			{Name: "in_band_status", Type: "INTEGER", Meaning: "effective status of a committed 2xx in-band failure; the exact upstream status when observed, class-derived otherwise; 0 when status_code is the whole truth"},
			{Name: "started_at", Type: "INTEGER", Unit: "unix milliseconds", Meaning: "request start; the ordering key for keyset pagination"},
			{Name: "first_token_at", Type: "INTEGER", Unit: "unix milliseconds", Meaning: "absolute time of the first content-bearing streamed chunk (content, reasoning, or tool call); 0 when nothing streamed or the response was not streamed"},
			{Name: "last_token_at", Type: "INTEGER", Unit: "unix milliseconds", Meaning: "absolute time of the last content-bearing streamed token"},
			{Name: "chunks", Type: "INTEGER", Meaning: "count of content-bearing SSE chunks the generic relay's stream analyzer observed (content, reasoning and tool-call deltas); the cursor bridge synthesizes its frames itself and never populates this, so streamed cursor rows keep 0 - as do non-streamed requests"},
			{Name: "first_answer_at", Type: "INTEGER", Unit: "unix milliseconds", Meaning: "absolute time of the first non-empty assistant content, when any; 0 for a tool-call-only answer"},
			{Name: "first_reasoning_at", Type: "INTEGER", Unit: "unix milliseconds", Meaning: "absolute time of the first reasoning-bearing chunk of the analyzed stream - for example a reasoning content delta, a Responses reasoning or reasoning-summary text delta, a Gemini thought marker, or a thinking-block start; not literally a token; 0 when the stream carried no reasoning block, and always 0 on the cursor surface whose bridge synthesizes frames itself and never stamps it"},
			{Name: "duration_ms", Type: "INTEGER", Unit: "milliseconds", Meaning: "end to end client-visible duration"},
			{Name: "ttft_ms", Type: "INTEGER", Unit: "milliseconds", Meaning: "time from the adopted upstream attempt's send start to the first content token; every retry has its own TTFT, so the value excludes proxy scheduler queueing, request parsing and retry backoff; it does span the upstream transport window from request handoff (dial, TLS, connection-pool wait, header wait). 0 when no token arrived, when the request never sent an upstream attempt (a parked cursor resume) or when the response was not streamed"},
			{Name: "processing_ms", Type: "INTEGER", Unit: "milliseconds", Meaning: "provider-reported server processing time"},
			{Name: "queue_wait_ms", Type: "INTEGER", Unit: "milliseconds", Meaning: "time parked waiting to send: the admission queue (concurrency cap, pacing window, provider cap, operator hold) plus error-storm gate waits; send-gate waits (retry pacing, Retry-After, backoff, probe serialization) are not included"},
			{Name: "retry_after_ms", Type: "INTEGER", Unit: "milliseconds", Meaning: "upstream Retry-After hint on a 429"},
			{Name: "request_bytes", Type: "INTEGER", Unit: "bytes", Meaning: "size of the client's inbound request body, before any proxy rewrite or format translation"},
			{Name: "response_bytes", Type: "INTEGER", Unit: "bytes", Meaning: "delivered response body bytes: relayed upstream body bytes (error bodies included) count; proxy-synthesized error signaling - status-line envelopes and the in-band SSE rejection pairs emitted in place of a response - and pacer keepalives do not; the degenerate terminal-region substitution counts because it replaces content the client would otherwise receive; the cursor bridge synthesizes the whole response itself, so it counts every body byte it emits, error bodies included"},
			{Name: "upstream_gzip", Type: "INTEGER", Meaning: "1 when the upstream response arrived gzip-compressed and the transport auto-decompressed it; the only wire-compression fact retained, because auto-decompress strips Content-Encoding and Content-Length from the stored response headers - compression is otherwise invisible"},
			{Name: "upstream_connect_ms", Type: "INTEGER", Unit: "milliseconds", Meaning: "TCP dial time (httptrace ConnectStart to ConnectDone) of the final adopted attempt; 0 when the connection was reused from the pool and no dial happened"},
			{Name: "upstream_tls_ms", Type: "INTEGER", Unit: "milliseconds", Meaning: "TLS handshake time of the final adopted attempt; 0 when the connection was reused or the upstream was plaintext"},
			{Name: "upstream_ttfb_ms", Type: "INTEGER", Unit: "milliseconds", Meaning: "time from the adopted attempt's send start to the first byte of response headers; like ttft_ms it describes the successful attempt, never the absorbed failures before it, and on the generic relay it is the only upstream timing a non-streamed response carries (ttft_ms stays 0 there), while connect, tls and reused stamp the same attempt's transport facts on streamed and non-streamed requests alike; cursor-format requests stamp ttft_ms per synthesized delta, so there it is an additional fact, not the only one"},
			{Name: "upstream_conn_reused", Type: "INTEGER", Meaning: "flag: 1 when the adopted attempt rode a pooled connection (httptrace GotConn Reused), 0 on a fresh dial; the four upstream_* columns describe the adopted attempt's transport on streamed and non-streamed requests alike, and absorbed failed attempts never reach them - they follow final_attempt_at's adopted-attempt semantics, and a hook that never fired legitimately leaves the timing at 0 (not observed), never an error"},
			{Name: "input_tokens", Type: "INTEGER", Meaning: "prompt tokens billed"},
			{Name: "output_tokens", Type: "INTEGER", Meaning: "completion tokens billed"},
			{Name: "total_tokens", Type: "INTEGER", Meaning: "input + output tokens"},
			{Name: "cache_read_tokens", Type: "INTEGER", Meaning: "cached prompt tokens, a subset of input_tokens"},
			{Name: "cache_write_tokens", Type: "INTEGER", Meaning: "prompt tokens written to the upstream cache"},
			{Name: "reasoning_tokens", Type: "INTEGER", Meaning: "reasoning tokens inside output_tokens"},
			{Name: "gen_tokens", Type: "INTEGER", Meaning: "generated tokens used for the generation speed measure"},
			{Name: "answer_tokens", Type: "INTEGER", Meaning: "tokens in actual answer content, excluding tool-call payloads"},
			{Name: "had_answer_content", Type: "INTEGER", Meaning: "1 when the response carried non-empty assistant content rather than only tool calls"},
			{Name: "cost", Type: "REAL", Unit: "USD", Meaning: "reported cost; 0 when the provider reported none"},
			{Name: "gen_tps", Type: "REAL", Unit: "tokens/second", Meaning: "the single TPS metric: (gen_tokens - 1) / (last_token_at - first_token_at), the generation rate from the first token to the last. 0 when fewer than two tokens, the window is not positive, or the response was not streamed"},
			{Name: "turns_user", Type: "INTEGER", Meaning: "user turns in the request"},
			{Name: "turns_assistant", Type: "INTEGER", Meaning: "assistant turns in the request"},
			{Name: "turns_tool", Type: "INTEGER", Meaning: "tool-result turns in the request"},
			{Name: "last_turn_role", Type: "TEXT", Meaning: "role of the final turn in the request"},
			{Name: "chars_system", Type: "INTEGER", Meaning: "system-prompt characters"},
			{Name: "chars_user", Type: "INTEGER", Meaning: "user-message characters"},
			{Name: "chars_assistant", Type: "INTEGER", Meaning: "assistant-message characters in the request history"},
			{Name: "chars_tool", Type: "INTEGER", Meaning: "tool-result characters in the request history"},
			{Name: "images", Type: "INTEGER", Meaning: "images attached to the request"},
			{Name: "attachments", Type: "INTEGER", Meaning: "non-image attachments"},
			{Name: "client_meta", Type: "TEXT", Meaning: "serialized client metadata; its shape is internal, not a stable contract"},
			{Name: "prompt_preview", Type: "TEXT", Meaning: "short preview of the prompt; SENSITIVE, and empty unless content capture is enabled"},
			{Name: "response_preview", Type: "TEXT", Meaning: "short preview of the response; SENSITIVE, and empty unless content capture is enabled"},
			{Name: "response_headers", Type: "TEXT", Meaning: "upstream response headers with credentials redacted; JSON object text"},
			{Name: "stream", Type: "INTEGER", Meaning: "1 when the client asked for a streamed response"},
			{Name: "tool_calls", Type: "INTEGER", Meaning: "count of tool calls in the response"},
			{Name: "tool_names", Type: "TEXT", Meaning: "JSON array of tool names, or 'null' when none; use json_each or json_extract"},
			{Name: "attempts", Type: "TEXT", Meaning: "JSON array of absorbed retries plus at most one in-band 429; each has status_code and at, a retry also has error_type, and in_band marks a 429 a committed 200 hid (health evidence, not a retry)"},
			{Name: "final_attempt_at", Type: "INTEGER", Unit: "unix milliseconds", Meaning: "start of the attempt that produced the returned response"},
			{Name: "error_type", Type: "TEXT", Meaning: "classified error class; empty on success"},
			{Name: "error_code", Type: "TEXT", Meaning: "provider-specific error code"},
			{Name: "error_msg", Type: "TEXT", Meaning: "upstream error text; may be sensitive"},
			{Name: "finish_reason", Type: "TEXT", Meaning: "upstream finish reason"},
			{Name: "retries", Type: "INTEGER", Meaning: "number of transparently absorbed upstream retries"},
			{Name: "rate_limited", Type: "INTEGER", Meaning: "scheduler pacing flag; NOT the 429 predicate"},
			{Name: "rate_limit_remaining", Type: "INTEGER", Meaning: "requests left in the provider's window after this request; -1 when the provider reported no budget"},
			{Name: "rate_limit_limit", Type: "INTEGER", Meaning: "the provider's request budget for the window; -1 when unreported"},
			{Name: "provider_request_id", Type: "TEXT", Meaning: "upstream request id, for correlating with a provider's own logs"},
			{Name: "provider_server", Type: "TEXT", Meaning: "upstream server label, when the provider reported one"},
			{Name: "conversation_id", Type: "TEXT", Meaning: "conversation grouping key; the explorer's conversation facet"},
			{Name: "parent_conversation_id", Type: "TEXT", Meaning: "client-declared parent conversation"},
			{Name: "debug", Type: "INTEGER", Meaning: "1 when a debug capture session matched this request"},
			{Name: "debug_session_id", Type: "TEXT", Meaning: "the capture session that matched"},
			{Name: "client_disconnected", Type: "INTEGER", Meaning: "1 when the client went away first"},
			{Name: "path", Type: "TEXT", Meaning: "inbound request path"},
			{Name: "req_max_tokens", Type: "INTEGER", Meaning: "requested max_tokens; req_param_presence distinguishes unset from an explicit 0"},
			{Name: "req_temperature", Type: "REAL", Meaning: "requested temperature; req_param_presence distinguishes unset from an explicit 0"},
			{Name: "req_top_p", Type: "REAL", Meaning: "requested top_p; req_param_presence distinguishes unset from an explicit 0"},
			{Name: "req_n", Type: "INTEGER", Meaning: "requested number of choices; req_param_presence distinguishes unset from an explicit 0"},
			{Name: "req_stop", Type: "INTEGER", Meaning: "count of stop sequences requested"},
			{Name: "req_seed", Type: "INTEGER", Meaning: "requested seed; req_param_presence distinguishes unset from an explicit 0"},
			{Name: "req_presence_pen", Type: "REAL", Meaning: "requested presence_penalty; req_param_presence distinguishes unset from an explicit 0"},
			{Name: "req_frequency_pen", Type: "REAL", Meaning: "requested frequency_penalty; req_param_presence distinguishes unset from an explicit 0"},
			{Name: "req_tools_count", Type: "INTEGER", Meaning: "how many tool definitions the request offered"},
			{Name: "req_tool_choice", Type: "TEXT", Meaning: "requested tool choice policy"},
			{Name: "req_parallel_tools", Type: "INTEGER", Meaning: "parallel tool call flag; req_param_presence distinguishes unset from an explicit false"},
			{Name: "req_logit_bias", Type: "INTEGER", Meaning: "whether a logit bias was supplied; the values themselves are not stored"},
			{Name: "req_top_logprobs", Type: "INTEGER", Meaning: "requested top_logprobs; req_param_presence distinguishes unset from an explicit 0"},
			{Name: "req_logprobs", Type: "INTEGER", Meaning: "whether logprobs were requested"},
			{Name: "req_response_format", Type: "TEXT", Meaning: "requested response format, for example json_object"},
			{Name: "req_service_tier", Type: "TEXT", Meaning: "client's literal requested service tier when present, otherwise its speed value; pre-translation, so a native body and its record agree"},
			{Name: "req_thinking", Type: "INTEGER", Meaning: "whether a reasoning/thinking budget was requested"},
			{Name: "req_reasoning_effort", Type: "TEXT", Meaning: "requested reasoning effort level"},
			{Name: "req_verbosity", Type: "TEXT", Meaning: "requested verbosity level"},
			{Name: "req_metadata_keys", Type: "INTEGER", Meaning: "count of metadata keys on the upstream request; the values are not stored"},
			{Name: "req_stream_opts", Type: "INTEGER", Meaning: "stream options bitfield as sent by the client"},
			{Name: "req_param_presence", Type: "INTEGER", Meaning: "bitmask over the nine tracked optional parameters where an explicit 0/false is distinguishable from absent; " +
				"a NEGATIVE value marks a pre-tracking row where only nonzero values were known"},
		},
		Notes: []string{
			"idx_requests_log is the only request-log index: a started_at range bounds the ordered scan, while the exact log-page predicates it pushes down (provider, client, key_hash, conversation_id and the canonical numeric displayed status: status_code, or in_band_status when one exists) are rechecked against each scanned row. Model filters are Go-owned because canonical matching trims stored spellings and applies the configured rules. There is no index on error_type or cost.",
			"debug = 1 rows are the requests a capture session matched; the stored document is readable until debug_capture_ttl expires, " +
				"but a failed save leaves no document (audit_capture_get answers 404), and a purge of those rows deletes the capture document with them.",
			"The req_* family records the request PARAMETERS the client asked for, not what the upstream did. Most columns use 0 for an unset value, " +
				"so 0 and absent read the same there. The exception is the nine optional parameters tracked by req_param_presence: " +
				"req_max_tokens, req_temperature, req_top_p, req_n, req_presence_pen, req_frequency_pen, req_seed, req_parallel_tools and req_top_logprobs, " +
				"in bit order from 1 (req_max_tokens) to 256 (req_top_logprobs). Its bit is set when the client sent the parameter, even as an explicit 0 or false; " +
				"a negative mask means the row predates presence tracking, where only nonzero values were known.",
			"prompt_preview and response_preview are captured content and are SENSITIVE; with content capture off they are empty.",
		},
	},
	{
		Table:   "request_debug",
		Summary: "captured request and response documents, one per captured request",
		Columns: []ColumnDoc{
			{Name: "id", Type: "TEXT", Meaning: "the REQUEST RECORD id, not the session id"},
			{Name: "session_id", Type: "TEXT", Meaning: "the debug session that captured it"},
			{Name: "captured_at", Type: "INTEGER", Unit: "unix milliseconds", Meaning: "when the capture was taken"},
			{Name: "expires_at", Type: "INTEGER", Unit: "unix milliseconds", Meaning: "retention deadline (debug_capture_ttl)"},
			{Name: "payload", Type: "TEXT", Meaning: "request and response headers and bodies; SENSITIVE even after credential redaction"},
		},
		Notes: []string{
			"The query route refuses request_debug: its captured bodies are audit-class, and only audit_capture_get returns a decoded payload.",
			"Capture requires durable storage. With db_path empty, creating a capture session is refused with 503 `durable storage is disabled` and creates no session; every read-back is a 404.",
		},
	},
	{
		Table:   "meta",
		Summary: "proxy-owned bookkeeping: durable totals, pause/throttle/debug persistence",
		Columns: []ColumnDoc{
			{Name: "key", Type: "TEXT", Meaning: "bookkeeping key"},
			{Name: "value", Type: "TEXT", Meaning: "serialized value; shape is internal and not a stable contract"},
		},
	},
	{
		Table:   "request_projection_state",
		Summary: "single-row analytical projection bookkeeping (destructive epoch and rowid high-water mark)",
		Columns: []ColumnDoc{
			{Name: "singleton", Type: "INTEGER", Meaning: "always 1; the table holds exactly one row"},
			{Name: "epoch", Type: "INTEGER", Meaning: "incremented on any destructive change; cached aggregates invalidate on it"},
			{Name: "high_rowid", Type: "INTEGER", Meaning: "highest requests rowid covered by the projection"},
		},
	},
	{
		Table:   "sqlite_schema",
		Summary: "the live schema of every table, index and trigger in the database",
		Columns: []ColumnDoc{
			{Name: "type", Type: "TEXT", Meaning: "table, index, view or trigger"},
			{Name: "name", Type: "TEXT", Meaning: "object name"},
			{Name: "tbl_name", Type: "TEXT", Meaning: "owning table"},
			{Name: "sql", Type: "TEXT", Meaning: "exact DDL"},
		},
	},
}

// RequestsColumnNames lists the requests columns the describe reference
// documents, derived from tableDocs so it can never drift from the published
// reference. The durable schema in internal/storage is the owner, and the
// storage-side TestDescribeDocumentsEveryRequestsColumn gate compares this
// list against PRAGMA table_info on a freshly migrated store in both
// directions, so a column added to the schema, or a documented name that
// no longer exists, fails loudly instead of misleading a query author.
func RequestsColumnNames() []string {
	for _, table := range tableDocs {
		if table.Table != "requests" {
			continue
		}
		names := make([]string, 0, len(table.Columns))
		for _, column := range table.Columns {
			names = append(names, column.Name)
		}
		return names
	}
	return nil
}

// definePredicates renders the health predicates, quoted exactly. They
// DELEGATE to metrics, which owns one rendering of each predicate for both this
// published document and the durable purge filter, so a model's SQL and the
// dashboard's counts cannot disagree. It is called per describe document, not
// captured at package init: the effective rate-limit vocabulary includes the
// operator's rate_limit_error_classes extensions, which are installed when the
// proxy's config is built (proxy.New / proxy.Reload) - an init-time capture
// would freeze the built-ins and disagree with the live dashboard after any
// reload.
func definePredicates() PredicateDoc {
	return PredicateDoc{
		IsError:     metrics.IsErrorSQL(),
		RateLimited: metrics.HasRateLimitSQL(),
		Note: "err_final counts distinct requests through is_error; rate_limit_requests counts distinct requests through rate_limited. " +
			"A 429 alone is NOT an error: it is flow control. " +
			"A response whose own type or code names a rate limit counts in rate_limit_requests even when its status is not 429 " +
			"(providers commonly answer a rate limit with a 400 rather than a 429); on a non-429 status a final response that carries a structured error type " +
			"means the request failed and also counts in err_final. " +
			"A durable quota/billing class keeps its own reaction (quota_pause_mode); on a non-429 status it is an error and not a rate-limit event. " +
			"An absorbed 5xx in attempts IS an error even when a retry recovered, including on a rate-limited request. " +
			"A 499 is a client abort unless it carries a structured error_type, which means the upstream had already failed in band. " +
			"An in-band attempt entry records an upstream status a committed 200 could not relay; its own rate-limit class still counts as rate-limited.",
	}
}

// The column reference above is curated rather than generated: it states the
// meaning and unit an analysis needs, which DDL cannot. A new column is a
// deliberate edit here.
