# Reverse proxy and remote access

Use a protected ingress when accessing millivolt beyond a trusted local machine.
The whole dashboard is gated by the shared `MILLIVOLT_OPERATOR_TOKEN`
credential; there is no tenant isolation and no per-user identity.

At the application gate, only the unauthenticated `/healthz` and `/readyz`
probes, the `POST /session` login handshake, origin-root brand/PWA files and
transparent inference stay open, so a load balancer can health-check the
service without holding the credential and a browser can reach the login
handshake. The canonical open-path list is in
[operator access](routes.md#operator-access); this guide only adds the ingress
boundary. Read [Security](../SECURITY.md) first.

![Reverse proxy topology: the API client and dashboard browser reach NGINX over TLS, NGINX forwards over loopback to millivolt, and millivolt sends requests to the selected upstream](images/diagrams/reverse-proxy.svg)

The diagram is a text-equivalent summary of the example below: NGINX terminates
TLS and enforces access; millivolt owns routing, the operator session, and the
history; the upstream receives the selected credentials.

## NGINX setup

[deploy/nginx.conf](../deploy/nginx.conf) is the canonical example. It serves
millivolt at the origin root, with NGINX on the same host as the loopback-published
Compose service. Use a maintained NGINX release with the `http2 on` directive
(introduced in 1.25.1), not the deprecated `listen ... http2` syntax.

The sample splits two prefix locations because they do not share an access
model:

- `location /v1` is the OpenAI-compatible inference base: preserve provider
  `Authorization` and routing headers, and allowlist API clients.
- `location /` covers everything else, including the dashboard and operator
  plane (`/dash/`, `/metrics/`, `/admin/`) plus the application-open
  `POST /session`, `/healthz`, `/readyz` and brand/PWA paths: allowlist
  operators, and keep `Host` plus the session cookie so Settings origin checks
  and the live feed work; the comparison is case-insensitive, so a
  case-preserving ingress is fine.

The `/session` handshake is open at millivolt so login works, but this location
still allowlists it at the edge. A URL-capable MCP client uses this location
with `/mcp` appended and the operator Bearer header: the application's MCP
endpoint is Bearer-only and refuses the session cookie.

Shared streaming proxy settings live on the `server` so both SSE paths stay
unbuffered. Prefix `/v1` wins over `/` for `/v1/chat/completions` and
`/v1/models`; `GET /models` without that prefix follows `location /` unless you
add an exact `/models` block with the inference rules.

1. Start the normal [Compose deployment](../README.md#docker-compose), retaining
   its loopback-only host port.
2. Copy the example into your NGINX HTTP configuration. Replace its example
   hostname, certificate paths and the two TEST-NET allowlists. The supplied
   address is a placeholder; unmatched clients are denied. The lists may differ
   when operators and API clients are not the same sources.
   Set `proxy_pass` to the chosen host port if `MILLIVOLT_PORT` is not 8080.
3. Validate with `nginx -t` before reloading your existing NGINX service. Confirm
   a trusted client and a denied client on both `/` and `/v1`.
4. Use `https://your-hostname/` for the dashboard and
   `https://your-hostname/v1` as the client API base. Keep sending the actual
   upstream base/key as described in the [client setup](../README.md#connect-a-client).

The sample is a `server` block, included under NGINX's existing `http` context,
not a replacement for the entire installation configuration. It does not issue
certificates or configure your firewall. Do not expose the original proxy port
alongside the protected HTTPS endpoint.

### Streaming and request handling

The example disables response/request buffering and proxy retries so the edge
does not batch SSE events or independently replay inference. It leaves HTTP
statuses intact, disables edge compression/caching, and ignores special upstream
`X-Accel-*` controls for buffering, redirects, rate limits, caching and charset.
Millivolt uses SSE, not a WebSocket endpoint; no `Upgrade` block is needed.

It preserves the external `Host`, including a nondefault port, so browser-origin
checks on Settings and other mutations keep working.

It also overwrites `X-Forwarded-Proto` with this server's `$scheme`, so a TLS
presentation reaches millivolt as `https` and the session cookie carries
`Secure`; a client-supplied value cannot spoof it. Overwriting is the
recommended form. If your ingress appends its scheme instead
(`$http_x_forwarded_proto,$scheme`), the application still marks the request
secure when any token does, so a client-supplied `http` in first position
cannot downgrade the cookie.

The sample also resolves the client address with `real_ip`:

```nginx
set_real_ip_from 127.0.0.1;
real_ip_header X-Forwarded-For;
```

`set_real_ip_from` lists the addresses allowed to send a replacement address:
this host's own loopback. `real_ip` walks `X-Forwarded-For` from the right and
keeps the last untrusted address, so a client that prepends a forged entry
cannot displace the real one; NGINX's default `$proxy_add_x_forwarded_for`
then appends the resolved address on the way inbound.

The millivolt side needs its own matching trust setting:
`operator_trusted_proxies` in `proxy.yaml` (or Settings). By default the
operator gate's brute-force throttle trusts no proxy at all: it keys on the
socket peer and never reads `X-Forwarded-For`. Behind this example the socket
peer is NGINX's loopback address, so configure:

```yaml
operator_trusted_proxies:
  - "127.0.0.1/32"
  - "::1/128"
```

With the hop listed, the gate merges every `X-Forwarded-For` line, walks right
to left skipping trusted addresses, and keys the throttle on the first
untrusted one - the real client behind a correctly appending ingress. An
unparseable element stops the walk (the key is the last valid address to its
right, else the socket peer); an all-trusted chain keys on the socket peer, a
deliberate conservative deviation from nginx's leftmost fallback. The list
hot-reloads; no restart is required.

> [!WARNING]
> Migration: a proxy deployment that does not configure
> `operator_trusted_proxies` keys ALL clients on the proxy's address - one
> shared lockout bucket, so a single wrong guess can lock out every operator.
> List every ingress hop that correctly appends the client address. Direct
> exposure needs no configuration and is secure by default: the header is
> never read without a configured trust list.

If another load balancer, tunnel or proxy fronts NGINX, add its address range
to `set_real_ip_from` and set `real_ip_recursive on` once every hop in the
chain is listed, and list the same hops in `operator_trusted_proxies`: the
gate skips only the addresses it is configured to trust, so every hop whose
appended address should be skipped must be listed on both sides.

Trust must match reality on both sides: a listed hop that forwards a
client-supplied `X-Forwarded-For` without appending or overwriting lets the
caller choose its throttle key. The safest edge form overwrites the header
with the resolved peer instead of appending to whatever the client sent:

```nginx
proxy_set_header X-Forwarded-For $remote_addr;
```

The record field is separate: `client_ip` records the first `X-Forwarded-For`
element when that header is present and the socket peer otherwise; the value is
diagnostic, never verified, and a directly reachable caller can set it.

The resolved address is a throttle key, not an identity: keep the location
allowlists in force. Those lists evaluate the resolved address, so a caller
that already reaches this host's loopback chooses what they see: they separate
remote networks from each other and from loopback callers, not loopback callers
from each other.

NGINX's body-size gate is
disabled in the sample: millivolt's existing `max_request_bytes` remains the
application limit, rather than an accidentally smaller duplicate at ingress.
Choose edge idle timeouts for your deployment. `proxy_read_timeout` limits the
gap between upstream reads, not the total lifetime of a stream.

These behaviors follow the official [proxy module](https://nginx.org/en/docs/http/ngx_http_proxy_module.html),
[HTTP core module](https://nginx.org/en/docs/http/ngx_http_core_module.html),
[HTTP/2 module](https://nginx.org/en/docs/http/ngx_http_v2_module.html) and
[realip module](https://nginx.org/en/docs/http/ngx_http_realip_module.html).

## Credentials and access control

The sample uses a trusted IP/VPN allowlist on each location, preserving
provider `Authorization` on `/v1` and the operator Bearer or session cookie on
`/`. Replace each placeholder with the addresses you intend to trust for that
plane.

If another load balancer is in front of NGINX, list its addresses in
`set_real_ip_from` and switch `real_ip_recursive` on, so the trusted chain
matches reality; a hop that appends to `X-Forwarded-For` without being listed
is ignored on the left of the real client. Mirror the same chain in
millivolt's `operator_trusted_proxies`, which owns the application-side walk.

TLS encrypts traffic but does not authorize callers. A secure presentation also
makes millivolt answer `Strict-Transport-Security: max-age=15552000` (180 days,
no `includeSubDomains`) so a browser pins the scheme; NGINX's own `add_header`
is not needed for it, and adding a second HSTS header at the edge would send
two values. See NGINX's
[access module](https://nginx.org/en/docs/http/ngx_http_access_module.html)
and [TLS configuration](https://nginx.org/en/docs/http/ngx_http_ssl_module.html).

If you instead add HTTP Basic authentication on `/v1`, `Authorization` contains
the ingress credential and cannot simultaneously contain the provider bearer
key. Supply the provider key through `X-Proxy-Key`, and clear the consumed
ingress header before forwarding with `proxy_set_header Authorization "";`.

The same conflict applies on `/`: a browser behind Basic auth cannot also
present the dashboard's Bearer credential in the same header, so gated actions
fail. Prefer an address/VPN allowlist as in the sample, or an ingress that
adds its own credential through a different mechanism and forwards
`Authorization` untouched.

Do not put Basic auth on `/v1` to "protect inference" while leaving `/` on
Bearer: that still overwrites the provider key. The same separation applies to
other ingress-only credentials: do not forward them to an LLM provider. Clients
must support your ingress authentication and the proxy's custom routing
headers.

The session handshake lives at `/session`, outside the admin plane, which
supports one specific pattern: an external authentication layer may front
`/admin/*` alone, because millivolt's own login stays reachable and the
mutation and settings routes become double-gated, the external layer plus
millivolt's credential.

Operators fronting `/admin` this way must still pass the session cookie and
`Host` through to the proxy, since the dashboard's fetch-based mutations rely
on both.

## Container networking and other ingress servers

When NGINX itself is a container, `127.0.0.1` points back to NGINX, not millivolt.
Attach it to the same private Docker network and use `http://millivolt:8080` as
its upstream instead. Only the edge needs a publicly reachable port. Do not bind
millivolt to loopback inside its container, which would prevent peer access.
`MILLIVOLT_PORT` changes host publication, not this internal service port.

For another ingress implementation, preserve these same boundaries: protect the
origin, keep inference and the operator plane as separate access rules, forward
the original authority and required custom headers, allow streaming without
response buffering, avoid automatic inference retries, and choose upload/idle
limits deliberately. Subpath hosting is not the supplied deployment: dashboard
assets and routes expect the origin root.
