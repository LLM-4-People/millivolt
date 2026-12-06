# MCP server

The proxy's own `/mcp` endpoint exposes millivolt's operator and
observability API to an LLM, using the official
[Model Context Protocol Go SDK](https://github.com/modelcontextprotocol/go-sdk).
It is a client of a running proxy: it never starts, stops or restarts the proxy
process. Its operator tools can reconfigure a running proxy, but only through
the same credential and the same routes the dashboard uses.

The endpoint serves 25 tools from one implementation. It is operator-gated
and Bearer-only, enabled by default: `mcp_enabled: false` removes it from the
process (the route stays reserved, answering 404 and never inference; restart
to apply), and the limits are config fields in the `mcp` category. It
forwards the caller's own `Authorization: Bearer` credential on its internal
calls, so the dashboard session cookie is refused there.

The token length band matches the proxy's own boot check (16 to 512
bytes). A credential the proxy would refuse to arm with is not a
credential this server can use.

Redirects are refused outright. No operator route redirects, and `net/http` strips
`Authorization` only when the hostname changes, so a same-host different-port or
subdomain `307`/`308` would replay both the credential and the full request body
to the redirect target.

## URL placement

A URL-capable client (an editor agent, a hosted connector, an MCP-capable CLI)
needs no binary and no environment: it points at the proxy's `/mcp` endpoint
and presents the operator credential in an `Authorization` header, the same
credential the dashboard uses.

```json
{
  "mcpServers": {
    "millivolt": {
      "url": "http://127.0.0.1:8080/mcp",
      "headers": {
        "Authorization": "Bearer the same value the proxy was started with"
      }
    }
  }
}
```

A remote client uses the reverse-proxied HTTPS origin from
[the reverse-proxy guide](reverse-proxy.md), with `/mcp` appended:

```json
{
  "mcpServers": {
    "millivolt": {
      "url": "https://your-hostname/mcp",
      "headers": {
        "Authorization": "Bearer the same value the proxy was started with"
      }
    }
  }
}
```

The header is the whole setup: the endpoint reads no environment, starts no
process, and no session cookie or per-request state outlives the request. Every
request is independently authenticated, so a missing or wrong Bearer is denied
before any tool runs, and a request presenting only the dashboard session
cookie is refused with 403, because the caller's own credential is what the
internal calls carry.

`/mcp/` look-alikes are reserved: an unregistered path
answers 404 and is never forwarded to inference. The published Compose port is
loopback-only, so it is not a remote origin; remote clients terminate TLS at
the ingress as in the [reverse-proxy guide](reverse-proxy.md).

The transport is stateless and request/response only, and its limits are part
of choosing a client:

- `GET` and `DELETE` answer `405` with `Allow: POST`. There is no standalone
  SSE stream and no session to delete.
- There is no session id: the endpoint never sends `Mcp-Session-Id`, and no
  per-request state outlives the request. No session cookie is minted here
  either, unlike `/admin`, `/session`, `/metrics` and `/dash`, so an MCP client's
  cookie jar gains no dashboard credential; a client must not expect or send a
  session id. The admitted credential does key an in-process cache of the SDK
  server object, so repeated calls do not rebuild all 25 tool registrations;
  admitting a different credential replaces it. The credential is only the
  in-memory cache key: it is never logged or persisted.
- SSE resumption is not offered: no event store exists, so `Last-Event-ID`
  replay is not available.
- The server never sends requests to the client: there is no sampling and no
  elicitation, so a client that waits for a server-initiated request waits
  forever.
- Every request must accept both types, for example
  `Accept: application/json, text/event-stream`. A wildcard that covers both
  (`*/*`, `application/*, text/*`) is accepted too; an `Accept` missing either
  type, or one absent altogether, answers `400`.
- The accepted protocol versions are the bundled SDK's full set, newest first:
  `2026-07-28`, `2025-11-25`, `2025-06-18`, `2025-03-26` and `2024-11-05`.
  This build does not narrow them. A classic `initialize` is answered with the
  requested version when it is one of the legacy versions (`2025-11-25` and
  older, verified live) and with `2025-11-25` for any other requested version;
  `2026-07-28` is served only through the SDK's per-request metadata form:
  the request carries `Mcp-Protocol-Version: 2026-07-28`, matching `_meta` keys
  `io.modelcontextprotocol/protocolVersion` and
  `io.modelcontextprotocol/clientCapabilities`
  (`io.modelcontextprotocol/clientInfo` is optional), and the `Mcp-Method`
  header. `tools/call` additionally requires an `Mcp-Name` header equal to
  `params.name`; a form missing any required piece answers `400`.
- The SDK's localhost DNS-rebinding check is deliberately off. It rejects a
  loopback connection whose `Host` is not loopback, and the documented
  reverse-proxied placement preserves the external `Host` while dialing the
  proxy over loopback, so leaving it on would reject that placement. The
  endpoint is Bearer-only and the operator gate re-validates the credential on
  every request, which is the stronger check for an authenticated endpoint.

## Tools

`describe` is the one to call first for this instance's live schema; without
it, correct SQL is guesswork. `docs_list` is the one to call first for how
millivolt itself works: it indexes the same Markdown as the published site and
needs no proxy request.

The three docs tools read `internal/docs/docs.json`, which is generated from the
same Markdown as the published site by `scripts/build_site.py`. Refresh the
embedded copy with `python3 scripts/build_site.py --output site --write-manifest`
after any page, title or navigation change. The tools never call the proxy,
read storage, or use the operator credential. A full page is capped at 256 KiB
by `internal/mcp/tools_docs.go`.

| Tool | Required capabilities | Purpose |
| --- | --- | --- |
| `describe` | `read:audit`, `read:metrics`, `read:records` | Live SQLite schema, the complete `requests`/`request_debug`/`meta` column reference, the exact health predicates, a value vocabulary for every filter dimension, the live known client/provider/model and tool names, the indexes, the complete result-limit set (the query row default and explicit `max_rows` ceiling, query bytes, log page band, default page size, explorer group and chart bucket caps, Prometheus line cap and capture byte budget), and the working SQL idioms for this build. |
| `docs_list` | local | Every published documentation page in navigation order, with its path, title, description, public URL, Markdown URL and section count. Starts the docs flow; local only. |
| `docs_search` | local | Ranked section search across titles, headings and body text, with path, anchor, heading context and a snippet. Every query word must match; the result reports its total and truncation. Local only. |
| `docs_read` | local | One page by path, or one anchored section by heading id. Full-page Markdown is capped at 256 KiB with an explicit marker. This is the canonical explanation of millivolt's routes, configuration, protocol and operator behavior. Local only. |
| `query` | `read:records` | One bounded `SELECT` or allowlisted read-only `PRAGMA`, clamped on both rows and encoded size, truncating with an explicit marker. The only tool that can express a time range. PRAGMA assignments, side-effecting and unknown pragmas are refused by the server allowlist. `request_debug` is denied: capture bodies are audit-class and read only through `audit_capture_get`. |
| `values` | `read:metrics`, `read:records` | The distinct values one dimension has in durable history, most frequent first, so a filter value is discovered rather than guessed. |
| `explore` | `read:metrics` | Faceted breakdown over all matching history by one dimension, with at most 24 groups. No time window. The `key` facet is a records-class elevation: it needs `read:records` and is refused at call time without it. |
| `chart` | `read:metrics` | Server-authoritative time series, at most 31 clock-aligned buckets. Cannot group. |
| `records` | `read:metrics`, `read:records` | One durable newest-first log page, with the paired `before_ms`/`before_id` cursor and the page's `model_canon` map. |
| `snapshot` | `read:metrics`, `read:records` | The dashboard's live snapshot: sequence, feed, counters, storage signal, recent records. With durable storage enabled, a full snapshot is capped at `2 * dash_log_rows`; with storage off the ring is the only history and the snapshot is not capped. |
| `prometheus` | `read:metrics` | The text exposition, which covers the ring rather than durable since-inception totals. |
| `audit_status` | `read:audit`, `read:metrics` | Capture sessions, their scope and live capture counts, the scope vocabularies, and the storage prerequisite. |
| `audit_start` | `control:audit`, `read:audit`, `read:metrics` | Start or edit one capture session. Requires `confirm: "start capture"` and refuses when durable storage is off. |
| `audit_stop` | `control:audit` | Stop one session by id, or every session with `stop_all: "stop every capture session"`. |
| `audit_captures_list` | `read:metrics`, `read:records` | Page the requests a capture session matched, through a bounded `SELECT` over `requests WHERE debug = 1`. It does not probe the `request_debug` sidecar, so a listed id's document may be absent or expired and `audit_capture_get` answers 404 for it. Ids are canonical: empty and whitespace-padded record ids are excluded because `audit_capture_get` could not read them back. |
| `audit_capture_get` | `read:audit` | Read one capture document by request record id. The one path to captured request/response bodies. |
| `operator_state` | `admin:config`, `control:pause` | Pause, limits, quota/storm and restart status in one call. |
| `set_pause` | `control:pause` | Create, edit or resume pause holds. |
| `set_throttle` | `control:pause`, `read:audit` | Set, merge or clear one provider's caps, including the optional anti-burst pair. |
| `resume_quota` | `control:pause` | Close one provider's open retry-mode quota gate. |
| `set_config` | `admin:config`, `read:config` | Revision-checked partial configuration patch. Pack-owned keys present in the patch are left unchanged and named in `pack_keys_skipped`. |
| `config_get` | `read:config` | The live configuration document: values, running overrides (the keys the process pins outside the file, which `set_config` strips), the merged rule packs (whose keys `set_config` skips), the canonical usage and model metadata field names, defaults, per-key schema, restart-required set and the revision a patch must echo. Credential-class provider headers and last-reload error text are redacted; use the operator CLI with `--reveal` for the raw bytes. |
| `reload_config` | `admin:config` | Re-read the configuration file. |
| `purge_preview` | `admin:history` | Count what a filter would delete, without deleting. |
| `purge` | `admin:history` | Delete matching history permanently. A filter that reaches a captured request deletes its stored capture document too. |

The routes are a closed set owned beside the HTTP client, so no tool can name
an arbitrary path: nothing reaches the proxy's transparent inference
catch-all, and no restore-adjacent route is exposed. The HTTP endpoint
dispatches those same calls in process to the proxy's own gated handler, so
they never leave the process and the gate re-validates the forwarded Bearer.

`set_throttle` takes `provider` and any of `concurrency`,
`requests`/`request_window`, `tokens`/`token_window`, `anti_burst` and
`ramp_duration`; omitted dimensions keep their value.

A count needs its own
window only when the policy stores none for that dimension, a count of `0`
clears the dimension with its window, and a window without a count is refused
unless a count is already stored. `clear: true` drops the whole policy and
cannot be combined with a dimension. The proxy owns
the duration grammar and band and refuses an explicit on-ramp without an
active limit.

This tool addresses one provider and has no selector or schedule
fields. Scoped selectors and recurring schedules are available through the HTTP
API (`/admin/throttle`) and the dashboard console, not through MCP.

`set_pause` refuses a resume that carries a scope, and refuses `all` combined
with `new`, `clients` or `providers`. `config_get` and the `set_config` echo
redact credential-class provider headers and last-reload error text; the CLI's
`--reveal` flag is the explicit operator opt-in. A redacted document posted
back through `set_config` keeps the loaded secret: the marker is restored at the
write owner, so a read-then-repost round trip cannot erase a credential.

### Filters

`explore`, `chart`, `records` and the explorer facets share one grammar, owned in
one place. Filters are `dim:id`, repeated, split on the FIRST colon, AND-ed
across dimensions and OR-ed within one dimension. `dim` is one of `client`,
`provider`, `model`, `conversation`, `key`, `status`, `time`, `tool`, `error`.
`key` is the SHA-256 hash of the client key.

`status` is a single selector: the status the dashboard presents (the derived
`in_band_status` when a committed success hid a failure, otherwise an exact HTTP status code (`0` to `9999`)), or a live in-flight class (`streaming`, `paused`, `throttled`, `pending`). It is not the explorer's
status-class vocabulary, which travels as `status:2xx`.

Two bounds apply to `f=` itself: at most 64 filters, and each `dim:id` value at
most 2048 bytes. The list is refused whole when either is exceeded; no filter
is silently dropped.

An unknown dimension, malformed filter or unknown status is refused before the
request is sent.

`explore`'s `error_total` uses two units. With `dim: error` it is the union of
distinct affected requests represented by the error cards, including recovered
quality failures whose final status is 200; for every other dimension it is the
canonical error count. A card share is `N / error_total` and cannot exceed 100%.
Do not compare it across the two cases as one metric.

### Pagination

`records` and `audit_captures_list` page newest-first with a paired
`(before_ms, before_id)` cursor. Both fields or neither.

The proxy scans a bounded number of rows per call, so a page can be short or
empty while its `more` flag is still true. `exhausted` is true when a page that
was given a cursor returns that same cursor, and also when `more` is false:
treat it as "stop paging".

A first page has no cursor to repeat, so any returned
cursor counts as progress, including `(0, "")`. A non-advancing cursor means the
scan budget cannot reach the next row, and treating it as "keep going" is an
endless loop; an empty page with an advanced cursor is instead the normal shape
of "the budget ran out before a match", so page again.

Deep history needs this rather than `OFFSET`, which degrades on every page.

### Volume

A model cannot read ten thousand rows. Every listing defaults to a small page,
and every tool truncates with an explicit marker (`truncation.marker`) naming
what was withheld and the way to continue for that tool, because only some of
them have a cursor.

What is *not* claimed: the explorer caps groups at 24 and the chart caps buckets
at 31 SERVER-SIDE, so those drops happen inside the proxy and those tools'
`truncation.truncated` is `false` when groups were dropped. A model that trusts
that flag alone will read a short breakdown as a complete one.

### What each tool cannot do

These are the limits that otherwise send a model down the wrong path. They are
also in the tool descriptions, which is where a model reads them.

- `describe` first. Without the live schema, the column meanings, the health
  predicates and the value vocabularies, correct SQL is guesswork.
- **`explore` has no time window.** It always folds all history. It is also
  single-dimension: it cannot cross-tabulate provider by model. For either, use
  `query` with a `WHERE` on `started_at` and a `GROUP BY`.
- **`chart` is the only windowed tool, and it cannot group.** A window broken
  down by a dimension is a `query`.
- **`query` is the only tool that can express a time range.** There is no
  `unixnow()` in this SQLite build, so a relative window is
  `strftime('%s','now')*1000`, for example
  `WHERE started_at >= strftime('%s','now')*1000 - 3600000` for the last hour.
  Ready-to-run analysis SQL for exactly these time-ranged questions is
  collected in the [operator recipes](routes.md#operator-recipes).
- An **unknown filter value is an empty result, not an error.** A misspelled
  client, provider, model, tool, conversation or key produces a confident zero.
  Call `values` before filtering on one of those. Model filters take the
  **canonical** name the proxy folds from `model_rules` (which is what the
  `values` tool returns), never a raw stored spelling.
- **`values(model)` is paged and folded.** The tool reads raw spellings in
  bounded keyset pages, so a vocabulary larger than the proxy's
  `storage_query_max_rows` no longer fails with 413, then folds and merges the
  pages through `model_rules`. Past its documented raw-spelling,
  canonical-name, or total page-query bound it fails explicitly rather than
  returning a partial vocabulary. The ordinary `limit` still reports its own
  explicit truncation marker.
- `time` is a **daypart bucket**, not a duration: `time:24h` matches nothing. The
  buckets are `night`, `work`, `evening` and `weekend`.
- `status` takes the proxy's **status classes**, not HTTP shorthand: `2xx`,
  `cancel` (499), `4xx`, `5xx` and `err` (anything outside those, including
  3xx and below 200). There is no `3xx` class of its own.

## Audit semantics

Audit is the proxy's debug-capture subsystem.

**Capture requires durable storage.** With `db_path` empty, `audit_start` is
refused by the proxy with 503 `durable storage is disabled` and creates no
session; every capture read-back is a 404 because no capture document can
exist. `audit_start` and `audit_captures_list` therefore check the storage
signal first and refuse with that explanation, and `audit_status` reports it.
Starting a session that can never capture would be a silent no-op, which is
worse than a refusal.

**Scope is explicit.** An empty dimension matches anything; non-empty dimensions
are AND-ed and names within one dimension are OR-ed. There is no unrestricted
all-traffic scope, and there is no conversation dimension. Model names use the
proxy's native model normalization, so use the `known_models` values rather than
guessing spellings. A scope overlapping a live session is rejected (`409`)
rather than silently replacing it.

**Edits change only named dimensions.** With a session id, an omitted
`clients`, `providers` or `models` field preserves that dimension and an
explicitly empty array clears it. An omitted `duration` preserves the deadline
and an explicit empty string clears it.

A create response also carries
`created_id`, the id its own request installed, so concurrent starts resolve
their own sessions. `set_pause` follows the same presence rules for scope and
duration when `hold_id` targets an edit; without `hold_id`, an omitted create
scope is the documented global hold.

**Starting requires a confirmation.** `audit_start` takes
`confirm: "start capture"` because capture stores full request and response
bodies.

**Stopping does not delete, but a purge does.** Stopping a session, or all of
them, ends future captures only: a stopped session's documents stay readable by
record id until `debug_capture_ttl` expires. There is no capture-specific delete
endpoint, but a `purge` deletes the stored capture document of every request it
matches, in the same transaction as the request row. A filter that reaches a
captured request takes its evidence with it. Only a backup taken beforehand
restores it.

**A scope name must be known when the vocabulary is.** `audit_start` checks
every client, provider and model against the vocabulary `audit_status` reports.
When that vocabulary is non-empty, an unknown name is refused with the known
values offered, because a session scoped to a name that matches nothing would
report `enabled: true` and capture nothing.

An empty vocabulary is the
exception: a proxy that has seen nothing knows no names, so refusing every name
would make the tool unusable rather than safer and the check is skipped. A
vocabulary that cannot be read is not a skip: the start is refused, because the
guard cannot be applied at all.

**Read-back is by record id.** `audit_capture_get` takes the REQUEST RECORD id
(`requests.id`), not the session id. There is no listing endpoint, so
`audit_captures_list` discovers those ids by querying `requests WHERE debug = 1`
and reports that it does so. The listing is sidecar-free: it does not probe
`request_debug` (the query route denies that table), so a listed id's document
may be absent after a failed save or expired past `debug_capture_ttl`, and
`audit_capture_get` answers 404 for it.

The listing also excludes an id that is empty or padded with whitespace: the
capture route trims the id before lookup while the sidecar key is stored
verbatim, so such an id could be advertised but never fetched.

**Bodies are audit-class.** `audit_capture_get` is the one path to captured
request/response bodies and requires `read:audit`. The `query` tool denies
`request_debug`, so a `read:records` credential cannot read bodies through
ad-hoc SQL. Captured documents are sensitive: credentials are redacted from
headers, but body content is not sanitized.

**Sessions survive a restart.** The proxy restores them from its own state, so a
start list may already contain sessions this server did not create.

## The destructive call

`purge` permanently deletes matching request history. The proxy has NO
server-side confirmation, NO confirm flag and NO two-step protocol. The operator
credential and this tool's own guards are the entire gate.

Three guards apply together, and each alone would be insufficient:

1. **The filter must constrain at least one field.** The bodyless request that
   deletes ALL history is never sent by this tool; an empty filter is refused
   before any request.
2. **The confirmation must be an exact phrase.**
   `confirmation: "permanently delete the matching millivolt history"`. It is
   also a required tool argument, so a call that omits it is rejected by the
   schema before the handler runs.
3. **`preview_token` must be the token `purge_preview` issued for THIS filter.**
   It is an opaque HMAC-bound token over the canonicalized filter, the count it
   authorized and an expiry, so it cannot be forged, cannot be reused for another
   filter, and expires **15 minutes after issue**. A bare count could not do this: it is only a number, so
   two different filters matching the same number of rows authorized each other,
   and a count obtained from anywhere - a `query`, a guess, a preview of a
   different filter - satisfied the comparison. That was a live bypass, not a
   theoretical one.

Always run `purge_preview` first and pass its `preview_token` back verbatim.

### What the guard does not prevent

Stated plainly, because an operator needs to know the size of the remaining
window:

- **The count compares a population, not row identities.** The count is
  re-checked immediately before deleting, and the reviewed count travels with
  the delete, where the proxy counts it again inside the delete transaction and
  refuses with 409 when it moved. Nothing un-previewed is deleted by a refused
  call, but two different populations with the same row count are
  indistinguishable, and a refusal means previewing again.
- **A filter that reaches a captured request deletes its capture document too.**
  The preview and the deletion both say so in their output.

Deleted history cannot be recovered from this API. The deletion preserves newer
completions and in-flight work and does not reset live error-storm protection.

`set_config` is the other consequential call, and it is a revision-checked
partial patch: `values` carries only the keys to change, the whole result is
validated before the file is written, CLI-overridden keys are stripped, and the
response names the keys that need a restart.

A supplied list or map replaces
that whole field, so call `config_get` first for structured keys such as
`providers` or `model_rules`, and echo the revision it returns.

A failed reload is reported as a save, not as an error. The proxy writes the file
and only then answers 500 with the reload failure in the body, so that response
is decoded as the committed document it is: `saved` is `true` and `error` carries
the reload message. Reporting it as a tool error would tell a model that a
mutation that succeeded had failed, and its retry would then fail with 409.

`reload_config` re-reads the configuration file. It is the one state-changing
route the dashboard never calls. The operator token itself is process-bound and
is not re-read.

## Errors

Every failure is a tool result the model can read and correct, carrying the
proxy's own `.error` text and the status: `401` (credential wrong or missing),
`403` (the proxy's operator plane is unarmed, or the request carried only the
dashboard session cookie), `404`, `409` (overlap or stale
revision), `413` (a result limit), and `429` with its `Retry-After`.

An
unreachable proxy, a timeout, and a body that is not the expected document are
reported the same way. The `.error` field is read regardless of `Content-Type`,
because the operator routes are inconsistent and some answer `text/plain` with
a JSON body.

The returned text is scrubbed of the operator credential first, because a
reflecting endpoint could otherwise put the `Authorization` value into its own
failure message and hand it to the model.

The scrub removes the literal token,
any contiguous 8-byte fragment of it (so a credential split across two JSON
string fields leaks no usable piece), percent escapes in any hex case
(including full-byte nested forms), the query `+` form of a space, and
JSON-escaped forms, including backslash-doubled text and surrogate pairs.

Each
form is decoded to a fixed point before matching: an encoding is either fully
seen or the excerpt fails closed. Text that still decodes after three escape
applications is not published partly decoded: the whole excerpt is replaced by
`[redacted]` instead.

That bound applies regardless of whether the credential
appears in the body: a heavily re-encoded failure with no credential in it
still loses its diagnostics, because a credential could be hidden past the
bound. The scan is bounded to the region that can still reach the excerpt, and
the raw bytes it reads are capped; a body whose whitespace collapse does not
reach the excerpt target inside that cap fails closed to `[redacted]` too, for
the same reason.

The excerpt itself is whitespace-collapsed and truncated to
4 KiB before the ` [truncated]` marker is appended, so the model-visible text
runs up to the 12-byte marker past 4 KiB. Redaction runs before the truncation,
so a credential straddling the boundary cannot survive as a fragment.

## Try it against a disposable instance

Run the endpoint locally against a disposable instance with the repository's
lifecycle owner, never the main instance on `:8080`, and drive it with one
stateless POST:

```sh
(
  set -e
  trap 'scripts/dev.sh stop' EXIT
  export MILLIVOLT_OPERATOR_TOKEN='dev-instance-credential'
  scripts/dev.sh
  curl -fsS -X POST http://127.0.0.1:8081/mcp \
    -H "Authorization: Bearer $MILLIVOLT_OPERATOR_TOKEN" \
    -H 'Accept: application/json, text/event-stream' \
    -H 'Content-Type: application/json' \
    -d '{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"probe","version":"0"}}}'
)
```

The answer carries the server identity. A full client session is the client
configuration above pointed at `http://127.0.0.1:8081/mcp`; a request without
the Bearer credential answers 401 from the operator gate.

## Security

The endpoint is driven with an operator credential, which is the whole
dashboard plane: pause, limits, configuration, restart, purge. Treat the client
configuration that carries it as sensitive and keep it out of shared
repositories. See [Security](../SECURITY.md).

## Scoped plugin credentials

The endpoint also admits a scoped plugin credential: a narrowing of the operator
token for an MCP client, not a user account or a second identity. The full
operator token remains the superset. The credential file
(`plugin_credentials_file`) stores SHA-256 digests and capability scopes, never
raw tokens, so a settings backup cannot export a usable credential. It is loaded
once at boot (restart to apply), holds at most 64 entries, and any malformed
entry fails the whole load.

The file is one bounded JSON document (at most 64 KiB):

```json
{"credentials": [{"id": "analyzer", "hash": "<64 lowercase hex>", "scopes": ["read:metrics", "read:records"]}]}
```

`id` is a non-empty label of at most 128 bytes without whitespace, unique
within the file; `hash` is the SHA-256 of the raw token, and duplicate hashes
are refused; `scopes` is a non-empty list from the closed vocabulary below.
Provision an entry with the producer instead of hashing by hand:

```sh
printf '%s' "$PLUGIN_TOKEN" | go run ./cmd/pluginpkg -credential analyzer -scopes read:metrics,read:records
```

The token is read from stdin as raw bytes (one trailing newline is stripped so
`echo` pipelines hash the token the client will present) and must fit the
operator credential band, 16 to 512 bytes. The producer emits the single
`{id,hash,scopes}` entry on stdout only after the boot credential loader has
accepted it and looked the token up, so an emitted entry always authenticates
its token. Merge the entry into the file's `credentials` array; the raw token
never enters the file, a log line or the summary.

The credential file stores only a digest, so the boot loader cannot enforce
this presentation band. A scoped token shorter than the minimum is refused at
admission on `/mcp`, so a hand-provisioned short entry never authenticates.

The producer strips one trailing LF and an immediately preceding CR. With
multiple trailing newlines, only one LF is removed and the remaining bytes stay
covered by the hash; that residual cannot authenticate the intended token.

Rotation and revocation are file edits plus a restart. Rotate by replacing an
entry's `hash` with the new token's digest (the id may stay or change); revoke
by removing the entry. The store loads once at boot, so a changed file never
alters the running admit set until restart. An empty `plugin_credentials_file`
disables scoped admission entirely; a configured path that cannot load fails
boot closed.

The scope vocabulary is closed and owned by the MCP capability owner:
`read:metrics`, `read:records`, `read:audit`, `read:config`, `control:pause`,
`control:audit`, `admin:config`, `admin:history`. An unknown capability is a load
error. `read:config` here is the MCP operator permission, distinct from the
plugin guest capability vocabulary, which has no config access at all.

One capability is one data class. The route table is keyed by the full call
shape: the method, the route, and the closed selector that changes the class
(`fields` on bootstrap, `dim` on explorer). A credential is granted the class a
shape actually returns, not a flat per-route label:

| Capability | Data class | What it grants |
| --- | --- | --- |
| `read:metrics` | aggregates | counts, cost, tokens, percentiles, the time series, the storage and `model_canon` probes, and every explorer facet except `key`. No record rows and no client identity fields; the exception is explorer `dim=conversation`, which returns `conversation_id` labels, not `client_ip`. |
| `read:records` | record rows | the durable log and ad-hoc `SELECT` over the record tables, including `key_hash` and `client_ip`, the explorer `key` facet, and allowlisted read-only `PRAGMA` metadata reads. Not capture bodies. |
| `read:audit` | capture bodies | the stored request/response documents through `audit_capture_get`, and the capture session state. |
| `read:config` | configuration | the live configuration document. |
| `control:pause` | operator controls | pause holds, provider limits and quota gates. |
| `control:audit` | capture control | starting and stopping capture sessions. |
| `admin:config` | configuration writes | config patches, reload, restart, backup and restore. |
| `admin:history` | destructive history | `purge_preview` and `purge`, which delete matching records and their stored capture documents. |

The selector-shaped calls are re-checked at call time by the same gate: a
`read:metrics` credential keeps `explore` but is refused on `dim=key`, and
`dim=conversation` stays metrics-class while returning `conversation_id` labels,
not `client_ip`. `snapshot` (which returns the recent record rows) needs
`read:records` too. `query` denies `request_debug` for every caller, so capture
bodies have one path: `audit_capture_get`. An unknown route, method or selector
is 403.

A scoped credential is accepted as a Bearer only on `/mcp` and on the transport's
unforgeable context-marked internal calls. It never mints a session cookie and
never reaches the dashboard plane: a scoped Bearer on any other gated route is
403. Unmapped routes or methods and missing capabilities are 403, and spoofed
internal headers are ignored because the mark is a context value, not a header.

The registered tool surface is derived from the granted capabilities plus the
three local docs registrations, which need no capability. The full operator
surface remains 25 tools. Each tool's required set is the union of its declared
internal call shapes' requirements, computed from one route table, so admission,
registration and the gate's internal-call enforcement cannot drift; the per-tool
sets are the capability column of the tools table above. Derivations worth
knowing: `snapshot` needs `read:records` because it returns the recent record
rows, `set_throttle` needs `read:audit` for its provider vocabulary guard, and
`values` needs `read:records` plus `read:metrics`.

Scoped admission is lockout-neutral: it neither clears nor burns the operator
brute-force budget. A locked-out IP is denied the operator plane while scoped
`/mcp` keeps working; only a correct operator credential or session clears the
history. The single-entry server cache keys on the credential plus its scope set,
so alternating callers rebuild it on each switch; correctness holds under any
alternation, and the rebuild cost is the accepted trade for not adding an LRU.

Plugin management itself stays operator-only through the dashboard and the
plugin admin routes; no scoped capability grants it. See
[Security](../SECURITY.md#plugin-platform) and the
[plugin ecosystem](plugin-ecosystem.md).

## Verification

The unit suite uses a fake proxy that pins the exact method, path, query and
`Authorization` header of every tool, maps canned responses onto typed output,
and covers the error shapes, setup validation, truncation markers, the pagination
rule and the purge guards.

`tests/_go/internal/docs` checks the embedded copy against every source hash.
`tests/python/site.py` checks the published Markdown twins, `llms.txt`,
`llms-full.txt` and `docs.json` against the same page model. The paging rule has one owner shared with
`audit_captures_list`, so the two listings cannot disagree. One of its tests
runs outside that harness on purpose:

- the redirect test stands up a second listener as the redirect target and
  asserts it received nothing, so "we refused the redirect" is an observation
  rather than an assertion about an error string.
- the capture listing test executes the generated `SELECT` against a real
  SQLite schema. It asserts the listing is sidecar-free (it never names
  `request_debug`), that empty, space-padded, tab-padded and NBSP-padded ids are
  excluded, and that a matched row is listed even when its sidecar is expired or
  missing, with `audit_capture_get` the one place that answers 404 for it.

This page is mechanically pinned by `tests/python/mcp_docs.py`: the tool table
must match the `addTool` registrations, every "<n> tools" mention must match
that count, every route the client owns must appear in the
[routes and debugging route table](routes.md#operator-and-data-routes), and this page
may name no operator path the client does not own. The tools table's capability
column is pinned to the derived `ToolRequirements()` by a Go contract test, so a
route-table change forces the column to follow.

The live integration test starts a private instance through
[scripts/dev.sh](../scripts/dev.sh) on a port and scratch database of its own, so
concurrent runs do not share a port or database, drives the tools through a real MCP session,
and runs a full capture cycle against neutral loopback traffic:

```sh
MILLIVOLT_MCP_INTEGRATION=1 scripts/check.sh go test -count=1 ./internal/mcp/...
```

It runs in CI as part of the isolated browser-fixtures step, which already has a
dev instance and an operator token; it is not part of the core source-and-unit
job, because that job should not have to start a second proxy.

It drives every registered tool against its own disposable instance.

The
state-changing tools are `set_pause`, `set_throttle`, `resume_quota`,
`set_config`, `reload_config`, `audit_start`, `audit_stop` and `purge`.

The
run exercises `set_pause` (a hold scoped to the fixture client, resumed at
once), `set_throttle` (a limit set and then cleared), `resume_quota`,
`set_config` and `reload_config` against the scratch config copy, a full
capture cycle (`audit_start` and `audit_stop`), and the purge path: the
missing confirmation, the wrong phrase, an unauthorized token and a token
issued for a different filter each refuse with the row count unchanged, and
then an authorized purge deletes the fixture rows.

The read-only tools are
`describe`, `docs_list`, `docs_search`, `docs_read`, `query`, `explore`,
`chart`, `records`, `snapshot`, `prometheus`, `audit_status`,
`audit_captures_list`, `audit_capture_get`, `operator_state`, `config_get`,
`values` and `purge_preview`; the run drives each of them.

A
successful purge and the config write are safe here because the instance, its
database and its config copy all belong to the test and are discarded.

The same run drives the proxy's own `/mcp` endpoint with a real streamable
HTTP client: `initialize`, `tools/list` (25 tools), and `describe` and
`records` returning the same documents the in-process session returns, plus the
auth boundary (401 without a credential, 401 for a wrong Bearer from the shared
gate, 403 for a cookie-only request or a wrong Bearer beside an admitted
cookie) and the reserved `/mcp/` look-alike answering 404, never inference.
