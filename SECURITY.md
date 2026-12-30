# Security

## Deployment boundary

millivolt is a trusted-operator tool, not a multi-user security boundary. It
has no per-user authorization roles or tenant isolation; the eight scoped
plugin capabilities narrow the one operator credential for MCP clients, not
user roles.

The whole dashboard is gated by the shared
`MILLIVOLT_OPERATOR_TOKEN` environment credential and denied
while it is unset (see [operator access](docs/routes.md#operator-access)):
there is one operator identity, no per-user accounts and no audit trail of
who acted. Only the `GET /healthz` liveness and `GET /readyz` readiness probes,
the `POST /session` login handshake, origin-root brand/PWA assets and transparent
inference stay open at the application gate; the canonical open-path list is
[operator access](docs/routes.md#operator-access). The upstream API key is
forwarded for inference; it does not secure the dashboard or administration.

The supplied listen address binds all interfaces. Prefer an explicit loopback
listen for local use. Before network exposure, restrict access with network
controls and an appropriately authenticated ingress. Protect the entire operator
surface, including dashboard/bootstrap/live records, SQL, Debug, exports,
Settings, Pause, Limits, purge and restart. Inference clients can also change
provider-wide limits through request headers.

For Docker, publish on host loopback, for example `-p 127.0.0.1:8080:8080`.
A non-root container and a public image do not authenticate callers or make a
publicly reachable operator listener safe. Protect persistent config/data
volumes as sensitive state, including backups and debug captures.

Browser same-origin mutation checks and framing denial are defense in depth
behind the operator credential, not a substitute for it. The live metrics feed
does not opt into cross-origin
browser sharing; the dashboard uses a same-origin EventSource authenticated
by the HttpOnly session cookie. This does not
prevent direct non-browser reads or secure a publicly reachable listener.
Explicit non-browser calls remain supported; gated endpoints need the
`Authorization: Bearer` credential or a session cookie minted through
`POST /session`. The `/mcp` endpoint is the exception: it requires the
operator credential as a Bearer header and refuses a session cookie alone with
`403`, because the caller's credential is forwarded on its internal calls.

## Upstream destinations and credentials

`X-Proxy-Base-URL` selects an HTTP(S) destination. By default the proxy rejects
loopback, private, link-local, multicast, unspecified and other non-public
targets, including hostnames that resolve to them. The dialer validates every
resolved address and pins the connection to a vetted literal address, so a DNS
answer cannot rebind a request into local space after routing validation.

`allowed_base_urls` constrains accepted upstream targets: an entry admits the
same scheme, host and port (with the scheme's default port filled in) and that
entry's path and its children, and also admits its own private targets. A
port-less entry therefore admits the default port only, not every port on that
host. `allow_private_base_urls: true` disables the private-destination refusal
for a trusted single-operator deployment. Public destinations remain reachable
by an unrestricted caller, so use trusted destinations and appropriate egress
controls. The proxy does not follow upstream redirects.

Ordinary metrics group credentials by SHA256 rather than retaining the raw key.
Known secret and configured authentication headers are redacted in retained
metadata/captures without changing forwarded headers. This does not sanitize
arbitrary text: request/response bodies, URLs, error messages, model names or
user-supplied labels can contain sensitive data. Preview capture and Debug
capture are opt-in, but enabling them can persist that data.

## Plugin platform

The optional plugin platform keeps the one operator identity. It adds sandboxed
observation and a narrowing of the operator credential for MCP clients, not a
second identity or per-user accounts. The platform is deny by default and
boot-bound; see the [plugin ecosystem](docs/plugin-ecosystem.md) and
[operations](docs/operations.md).

While `plugins_enabled` is false, boot opens no plugin document: the trust,
credentials and lock files and the rule packs are not read, so a malformed or
missing plugin file cannot fail a disabled boot. The scoped credential store
stays nil, so the operator gate admits no scoped credential on `/mcp` or
anywhere else; the full operator token and MCP remain enabled. Every plugin
management mutation answers one 403 disabled refusal before any storage or
body check, and `GET /admin/plugins` still reports the off state. Config path
validity still runs at load while disabled; a mistyped path stays silent until
the status path string shows it.

### Scoped plugin credentials

A scoped plugin credential is a narrowing of the operator token for an MCP
client, not a user account. The credential file stores SHA-256 digests and
capability scopes, never raw tokens, so a settings backup cannot export a usable
credential. It is loaded once at boot (restart to apply), holds at most 64
entries, and admits only the closed capability vocabulary: `read:metrics`,
`read:records`, `read:audit`, `read:config`, `control:pause`, `control:audit`,
`admin:config`, `admin:history`. An unknown capability is a load error, never a
silently ignored string.

One capability is one data class: `read:metrics` is aggregates only,
`read:records` is record rows including `key_hash` and `client_ip`, and
`read:audit` is captured request/response bodies. The route table is keyed by
the call shape (method, route and the closed selector: bootstrap `fields`,
explorer `dim`), and the gate enforces the class a shape returns at call time.
`snapshot` returns record rows, so it needs `read:records`; the explorer `key`
facet needs `read:records`; `query` denies `request_debug` for every caller, so
capture bodies are read only through `audit_capture_get` (`read:audit`).
`admin:history` reaches the destructive `purge`, which deletes matching records
and their stored capture documents. The [MCP guide](docs/mcp.md#scoped-plugin-credentials)
publishes the per-tool capability table and the data-class boundary.

A scoped credential is accepted as a Bearer only on `/mcp` and on the transport's
unforgeable context-marked internal calls. It never mints a session cookie and
never reaches the dashboard plane (403). Unmapped routes or methods and missing
capabilities are 403; spoofed internal headers are ignored. The tool surface is
the derived granted tools plus the three local docs registrations; the full
operator surface stays 25 tools.

Scoped admission is lockout-neutral: it neither clears nor burns the operator
brute-force budget. A locked-out IP is denied the operator plane while scoped
`/mcp` keeps working; only a correct operator credential or session clears the
history. The single-entry server cache keys on the credential plus its scope set,
so alternating callers rebuild it; correctness holds under any alternation.

### Plugin trust and packages

Plugin manifests and rule packs are signed with Ed25519. With a configured
`plugin_trust_file`, every manifest needs a valid signer and signature and every
rule pack a valid sidecar signature bound to its exact bytes; remote installs
always require trust. With no trust file, unsigned development manifests and
packs load: this is local experimentation mode, not a production boundary.
Digest pins (`plugin_lock_file`) bind the active archive bytes at rest and at
boot. A bad manifest, signature, pin, digest, export or version floor fails the
whole boot rather than loading a partial set.

The `github:` installer checks its allow-list by hostname and does not refuse
private addresses or pin DNS. It relies on the host's resolver and on the
transport's certificate checks, so use egress controls when the host's resolver
is not trusted.

### Fetch boundary

The generic `http:fetch` capability is deny by default. The host enforces HTTPS
only, an exact `host[:port]` operator allowlist (`plugin_http_allow_hosts`), no
redirects, GET only, bounded timeouts and response caps, and static error classes
that never echo the expanded URL or a credential value. A fetch URL may expand
`${env:NAME}` placeholders only for the operator credential family
`MILLIVOLT_PLUGIN_HTTP_CREDENTIAL_<ID>`; every other name, including the operator
token, is refused before any lookup.

The credential family is host-wide: any guest with `http:fetch` can name any
`MILLIVOLT_PLUGIN_HTTP_CREDENTIAL_<ID>` and attach it to any operator-allowlisted
host. The manifest has no per-plugin credential allowlist. The reserved
`request` credential remains bound to the tracked request's exact provider host.

The host does not copy the value into guest memory when it attaches the header.
That host-side attachment guarantee is not end-to-end secrecy: an allowlisted
destination can reflect the forwarded header in its response body, which the
guest can read. Values still do not enter logs or descriptors through the
attachment path.

### WASM sandbox

Guests run in an embedded wazero runtime with no filesystem, network, environment
or arguments; the ABI host imports are the only I/O. Linear memory is capped at
8 MiB per guest, calls are serialized per instance and bounded by a context
deadline, and shutdown is drain-aware. Record delivery is a bounded nonblocking
queue off the request path: a full queue drops and counts events instead of
blocking inference. Guest output is bounded escaped data rendered by core; a
guest never supplies HTML, CSS or JavaScript.

### Honest residuals

- An allowlisted host sees the credential a fetch forwards to it. The allowlist
  is a reachability control, not a credential guarantee; list only hosts a plugin
  should reach.
- A credential embedded in a fetch URL through the environment family lands in
  the destination host's own logs. That is the operator's explicit choice when
  declaring the value and the URL shape.
- The request credential is captured when the event is enqueued. An OAuth token
  rotated mid-request is not reflected in the carrier: the host forwards the
  captured value to the request's own provider host with no freshness check, and
  a stale key is rejected by the provider. The guest sees the provider's status
  and body, or a static transport error class only when the request failed before
  an HTTP response was received, never a refreshed credential.
- Boot fail-closed couples availability to plugin bytes: an invalid active
  archive with no verified previous archive fails boot. `plugin_boot_recovery`
  (default on) is the operator's recovery toggle; setting it false fails boot
  closed so the invalid archive can be inspected.
- The pinned wazero v1.12.0 binary decoder has a known unreleased vector-size
  amplification hardening (upstream PR #2567, merged after the release): a
  crafted module can declare a vector count larger than the remaining input
  and trigger a large host-heap allocation at compile time. The signature and
  digest-pin trust gate ahead of compilation mitigates this by restricting
  decoder input to trusted plugins; development mode loads unsigned modules,
  so `plugin_dir` must be operator-trusted. The guest memory limit bounds
  guest linear memory, not this host allocation. Upgrade when a stable wazero
  release carries the fix.
- Declared table sizes are capped before instantiation. wazero v1.12.0's
  decoder refuses a table minimum above `1<<27` (1 GiB of 8-byte references on
  a 64-bit host) but does not decoder-cap Max. Min in `(1<<20,1<<27]` and any
  declared Max above `1<<20` therefore pass decode, but the local
  `capTableSizes` preflight rejects both before host allocation. The real
  residuals are absent-Max tables, whose nil-Max growth can approach
  `MaxUint32` because the local walker caps only Min in that form, and a
  per-table cap with no aggregate multi-table ceiling. The 8 MiB-class entry
  cap remains required at the same choke point boot load and Verify share;
  wazero exposes no public pre-instantiate table-limit API. The compile-time
  vector-count amplification above is a separate decoder vector this cap does
  not cover.

## Client identity is a claim, not an authentication

`X-Proxy-Client` (and the classified client derived from SDK and user-agent
headers when it is absent) is chosen by the caller. Nothing verifies it: a
request that sends another client's label is treated as that client by every
feature that scopes on client - `request_overrides` (so it inherits that
client's header and token-ceiling rules), `sub_conversations` (so it gets that
client's field mapping and strip list), Debug capture sessions, pause holds
including the "new clients" comparison, and the Cursor parked-run scope. The
recorded client, and therefore dashboard grouping and the `client` filter, also
follow the claim.

The recorded client address is likewise a hint. `client_ip` records the first
`X-Forwarded-For` element when that header is present and the socket peer
otherwise; the value is diagnostic, never verified, and a directly reachable
caller can set it. Do not treat `client_ip` as a verified source for
rate limiting, allowlisting or attribution outside the proxy.

The operator gate's brute-force limiter is a separate key: by default it uses
the socket address and never reads `X-Forwarded-For`, so a directly reachable
caller cannot pick its own bucket. Behind ingress hops listed in
`operator_trusted_proxies` it resolves the client address from the merged
header, walking right to left, skipping trusted addresses and stopping at an
unparseable element. The residual is honest: trusting a hop that passes a
client-supplied header through without appending is spoofable, so the trust
list must match the deployment's real chain (see
[reverse proxy](docs/reverse-proxy.md)). The diagnostic `client_ip` stays an
unverified hint either way.

The example ingress trusts exactly one loopback hop (`set_real_ip_from
127.0.0.1`, [deploy/nginx.conf](deploy/nginx.conf)) and its `allow` lists
evaluate that rewritten address. A caller that can already reach the loopback
listener therefore chooses the address the lists see: they separate remote
networks from each other and from local callers, not local callers from each
other. Treat a location allowlist as reachability control for a network, not as
identity.

Treat client scoping as a way to separate your own tools and traffic, not as a
security boundary between mutually untrusted parties. A proxy reachable by
someone who should not act as another client needs that separation enforced
outside these labels: distinct `allowed_base_urls`, distinct upstream
credentials per caller, or a separate proxy instance. Credential-class header
names are refused in `request_overrides` and redacted in retained data, so a
claimed label cannot by itself move an upstream secret; the exposure it does
create is the policy attached to the label, not the credential behind it.

Token-refresh handback responses contain credentials in the error body for the client to adopt.
Do not publish them, browser exports, databases, backups, local config,
login-script output or screenshots containing private history.

Provider favicons can make browser requests to Google's favicon service, exposing
the provider hostname and the browser's network address to that service.
`referrerpolicy="no-referrer"` omits the dashboard referrer, not the requested
hostname. Hostname syntax checks do not establish that every qualified provider
label is public. The documentation capture workflow blocks all external browser
requests; that isolation is not the ordinary dashboard's network policy.

## Administrative data and resource limits

SQL is restricted to read-only queries with execution/output limits, not a
sandbox for adversarial resource consumption. Debug has bounded capture sizes
and retention, but captured bodies remain sensitive. Exports and backups can
outlive those retention settings.

Metrics storage is asynchronous and best-effort. Queue overflow/write failures
can lose records; this is not a tamper-proof, complete compliance audit log.
Do not rely on the dashboard as the sole security or billing record. See
[operations and limitations](docs/operations.md#storage-and-accounting).

## Code scanning

GitHub code scanning (CodeQL) reports on pull requests and the default branch.
Alerts are triaged against the [deployment boundary](#deployment-boundary), not
dismissed for convenience. True positives are fixed and covered by regression
tests; accepted false positives record their rationale in the alert instead of
being hidden by a broad path exclusion. The current categories and their
trust-boundary evidence:

- Operator-only read-only SQL (`internal/storage/query_admin.go`,
  `internal/storage/query_pragma.go`). The query console sits behind the
  operator gate, accepts one SELECT or one allowlisted read-only PRAGMA, and
  enforces execution time, row, column and result-byte limits. The operator
  is already trusted with the database, so this is not an unauthenticated SQL
  surface.
- JSON, SSE and gzip response writers. The operator surfaces behind the gate
  encode the proxy's own output, and framing and compression state are bounded
  by the response-size guard. Two writers are intentionally reachable without
  the operator gate: the `/healthz` and `/readyz` probe JSON and the transparent
  inference SSE relay, which streams the upstream response to a client that
  supplied its own provider credentials. Neither exposes operator data (the
  readiness reason names queue depth and flush failures only), so this category
  is not an authentication bypass.
- Bounded allocations (`cmd/proxy/mcp.go`, `internal/sse/frames.go`). The MCP
  recorder cap is the fixed `mcp.MaxResponseBytes` read budget (64 MiB) plus one
  byte, not a configurable limit. The SSE frame's requested size is the
  marshaled payload length plus the fixed framing overhead; `slices.Concat` may
  round the capacity up to the allocator's size class. The payload is bounded by
  the relay's scanner and encoder frame caps and the response-size guard. Input
  is rejected at those bounds before the sized allocation, so neither is an
  attacker-controlled unbounded size.- Plugin source fetch (`internal/plugins/source.go`). The `github:` installer sends
  its requests only to four fixed hosts (`api.github.com`, `github.com`,
  `objects.githubusercontent.com` and `release-assets.githubusercontent.com`). Before
  a request is built, the URL must be HTTPS with no user info, query or fragment, and
  its host must be one of the four. Every redirect hop is checked the same way, with
  at most five hops. The operator who names a source therefore selects a path on an
  approved host, never a destination, and the operator gate is already trusted to
  install plugins. The request-forgery report on this code does not see that guard.
  The remaining limit is the one recorded above: the host check is by name and does
  not refuse a private address or pin DNS.

The operator-cookie and integer-conversion findings were true positives and are
fixed. The operator session cookie now sets `Secure` when the request arrived
over TLS or through an https-forwarding ingress. The jsonnum, config and
throttle paths now parse or bound at the target width, with regression tests.

The allocation findings are closed by construction, using overflow-safe capacity
owners. The operator SQL console is an accepted boundary, and the transparent
response-writer wrappers are false positives from interface fan-out; their
alerts are dismissed with a recorded reason. Dismissing or resolving a
code-scanning alert is a maintainer action in the GitHub security UI; this note
records triage rationale and does not dismiss any alert automatically.

## Scope

In scope: the proxy, dashboard, MCP server, the optional plugin platform (host,
SDK and producer), container image, and repository automation. Out of scope:
findings that require a compromised host, an operator who already holds the
credential, a misconfigured ingress, or a third-party provider. A report that
depends on the documented trusted-operator boundary must show how that boundary
is crossed.

## Safe harbor

The maintainers will not pursue or support legal action for good-faith research
that stays within this scope, avoids privacy violations, service disruption, and
data destruction, and allows reasonable time to fix the issue before disclosure.

## Reporting a vulnerability

Do not publish credentials, private request content, or actionable exploit
details in a public issue.

Use the repository's enabled
[private vulnerability reporting](https://github.com/LLM-4-People/millivolt/security/advisories/new)
channel.

Include the affected revision, deployment assumptions, impact, and a minimal
reproduction using neutral local fixtures. Test only systems you own or are
explicitly authorized to assess.

## Supported versions

Security fixes target the latest published release. The `0.x` series is in
active development; older releases are not backported.

| Version | Supported |
| --- | --- |
| Latest published 0.x release | Yes |
| Older releases | No |

## Disclosure process

Reports are acknowledged on a best-effort basis; no response-time SLA is
promised. Maintainers will validate the report, prepare a fix, publish a GitHub
security advisory, and credit the reporter unless they prefer otherwise. Please
allow time for a coordinated fix before public disclosure.

Dependency review and a scheduled Go vulnerability scan run in CI. A clean scan
is not a security guarantee, and neither replaces a private report.

GitHub documents [private vulnerability reporting](https://docs.github.com/en/code-security/how-tos/report-and-fix-vulnerabilities/configure-vulnerability-reporting/configure-for-a-repository).
