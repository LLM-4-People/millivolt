# Plugin system

The plugin platform is implemented in millivolt core. The ABI contract and Go
guest toolkit live in the in-repo [SDK module](../sdk/README.md)
(`github.com/LLM-4-People/millivolt/sdk`); there is no separate SDK repository.
This page records the runtime contract and the decisions the shipped pieces
honor. The [ecosystem map](plugin-ecosystem.md) is the operator overview.

## Context

The constraints come from the existing service, not from preference:

- The image is a CGO-free static binary on a nonroot distroless base
  ([Dockerfile](../Dockerfile)). Go `.so` plugins are not a viable target.
- Configuration has one registry that the dashboard, the YAML writer,
  `GET /admin/config` and Settings all read
  ([internal/config](../internal/config/schema.go)), with validation and caps at
  the load boundary and credential-owned header protection.
- The operator plane is one shared credential with no per-user accounts
  ([security](../SECURITY.md)). Scoped plugin credentials narrow that credential
  for MCP clients; they are not a second identity.
- Operator namespaces are reserved so look-alikes cannot fall through to the
  inference catch-all ([internal/web/namespaces.go](../internal/web/namespaces.go)).
  `/plugins` is reserved alongside `/admin`, `/metrics` and `/mcp`; management
  lives on the gated `/admin/plugins` routes.
- The request path owns bounded body reads, overrides, translation and admission
  ([internal/proxy](../internal/proxy/proxy.go)). A synchronous plugin call there
  would add latency and allocation to every inference request.

## Plugin classes

Version 1 supports two classes:

1. **Rule pack.** A declarative fragment contributed to the existing config
   schema. Allowed keys: `model_rules`, `provider_aliases`, `providers`,
   `request_overrides` and `sub_conversations`. No code execution. These keys can
   affect traffic, so a pack is reviewed like any other config change and passes
   the same trust policy as a module.
2. **Analyzer.** A read-only WASM guest that consumes a `request.recorded` event
   after a request is finalized. It may emit logs, numeric observations and
   descriptors; it may not alter a request or response.

Deferred: guest HTML, request-path mutation, config views, and sidecar guests
that need a filesystem or network. Those are separate decisions with their own
threat models.

## Runtime

Core embeds [wazero](https://github.com/tetratelabs/wazero), a pure-Go,
CGO-free WebAssembly runtime that fits the static build. One read-only static
plugin-set verifier is shared by boot, Verify and Settings restore. It checks
archive and manifest shape, trust signatures, committed pins, the version floor,
duplicate ids, compile/export shape, pending transaction state and recovery
eligibility without instantiating a guest.

Boot reuses its compiled modules,
then instantiates them and runs lifecycle functions; Verify and restore close
the compiler resources without executing guest code. Modules are verified by
digest and pre-instantiated at boot. The bounds are a hard memory ceiling
(8 MiB of linear memory per guest) and a context-bound call deadline; there is no
fuel meter. Host functions are named imports; there is no blanket WASI
filesystem or network grant. Guests get no filesystem, network, environment or
arguments, and the ABI host imports remain the only I/O.

Version 1 uses core WebAssembly with an explicit, versioned host ABI, not the
Component Model. wazero's maintainers have
[declined WASI Preview 2 and Component Model support](https://github.com/tetratelabs/wazero/issues/2289)
until the standard reaches W3C recommendation. Component Model support would be
a second host adapter, not a change to the public SDK API.

Docker's WASM workload mode is explicitly not a foundation: it is beta and
deprecated on that platform. The
[runwasi precompiled-layer advisory](https://github.com/containerd/runwasi/security/advisories/GHSA-cc25-vq59-rcjx)
is a further reason to verify raw module bytes and never trust precompiled
artifacts from plugin images.

## Contract and SDK

The canonical owner is [sdk/abi/v1/schema.json](../sdk/abi/v1/schema.json). The
generated [wire types](../sdk/abi/v1/messages.go) and
[contract document](../sdk/abi/v1/contract.md) are produced from it by
`sdk/cmd/gen` and byte-checked by the gate. The contract defines:

- lifecycle exports `mv_init`, `mv_handle` and `mv_shutdown`, each `() -> i32`;
- one event, `request.recorded`, carrying a redacted `Record`;
- six bounded host imports: `mv_read_input`, `mv_write_output`, `mv_log`,
  `mv_emit_metric`, `mv_http_fetch_request` and `mv_http_fetch_response`;
- a closed vocabulary of six capabilities gating those imports.

The install manifest never crosses the guest wire: it is a host-owned install
declaration in `internal/plugins/manifest.go`, pinned by a host contract test
to the field list in the [package contract](plugin-package.md). Only the
capability vocabulary is shared with the schema.

Every host import checks the guest's granted capability and message size on each
call. A refused call returns the denial sentinel; a guest tolerates denial
rather than failing the event. The SDK ships a neutral recording mock host so
authors test without a proxy, plus a shared conformance suite the demos run. The
core host mirror is pinned to the schema by a contract test in the root module.

## Security boundary

Guests are untrusted. Before a plugin client can call an operator API through
MCP, a scoped credential narrows the operator token to a closed capability set;
the full operator token remains the superset. The capability set filters the
registered MCP tools, and the per-credential server cache key includes the scope.
Scoped credentials are stored as SHA-256 digests outside `proxy.yaml`, so backup
and restore do not export a usable credential. They are boot-bound, lockout
neutral, and accepted only on `/mcp` and the transport's marked internal calls.

A guest never receives the operator token or raw request and response bodies.
The one credential a fetch may carry is the tracked request's own provider
credential, attached only to that request's own provider host, or an
operator-declared environment credential from the closed family. The host does
not copy the value into guest memory when it attaches the header. That
host-side attachment guarantee is not end-to-end secrecy: an allowlisted
destination can reflect the forwarded header in its response body, which the
guest can read. Values still do not enter logs or descriptors through the
attachment path. See [security](../SECURITY.md) for the full trust, fetch and
sandbox model and its honest residuals.

## Host surface

- Rule packs merge through the existing validation path and inherit all its caps
  and protected-header rules. They cannot change boot-bound fields such as
  `listen`, `db_path` or storage settings. A pack-contributed key is kept out of
  the persisted file on a Settings save, so a later merge cannot duplicate it.
- Analyzer events are enqueued after the record is finalized, inside the deferred
  finalizer that registers before the begin event. The enqueue is nonblocking; a
  dispatcher goroutine owns the guest fan-out off the request path. There is no
  synchronous guest hook in the inference path.
- Plugin settings live in the single config schema registry as boot-bound keys.
  The version floor `min_millivolt` is stamped from the repository `VERSION` by
  the producer and enforced by one comparison owner at every load, install and
  update boundary.

## Consequences

- A new dependency (wazero) enters the core build; the static, CGO-free build
  stays intact.
- The host imports are the attack surface. WebAssembly sandboxes execution, not
  the functions the host exposes.
- ABI versioning is a permanent maintenance obligation. A module declaring an
  unknown ABI version is refused with a clear error.
- Event delivery stays off the inference hot path: a bounded queue drops and
  counts events under overload instead of blocking a request.

## Alternatives rejected

- **Go `.so` plugins** require CGO, matching toolchain build IDs and shared
  libraries; incompatible with the static distroless image.
- **Docker WASM containers** are beta and deprecated on that platform, with a
  shim supply-chain history.
- **Component Model now** is unsupported by the chosen runtime and still moving
  between preview releases.
- **Synchronous webhooks in the request path** couple inference availability to
  plugin latency and break the existing allocation discipline.

## Implemented surface

- Rule packs contribute only allowlisted config fields and pass the normal
  validation boundary, with trust parity against module manifests.
- Scoped plugin credentials are Bearer-only on `/mcp`; every MCP tool and
  internal operator route is capability-checked against one derived route table.
- The embedded wazero host enforces module size, memory, call-time, digest and
  export bounds. Host imports are capability-checked and never expose bodies,
  keys or filesystem; `http:fetch` is deny by default and restricted to exact
  operator-allowlisted hosts.
- `GET /admin/plugins` reports loaded modules, descriptors, delivery and
  recoveries; `POST /admin/plugins` accepts the global `verify` and `pin`
  actions. Install, uninstall, update check, update and rollback are separate
  gated routes.
- `plugin_trust_file` supplies Ed25519 verifiers; `plugin_lock_file` pins module
  and archive filenames to digests, enforced at the next boot.
- The Plugins view owns install, verify, pin, update, rollback and uninstall
  controls and renders only escaped, core-controlled text from guest descriptors.
- The SDK ships ABI v1 types, a mock host, conformance checks and the generator;
  the producer builds, signs, packages and verifies each demo through the real
  core host in both trust arms.

Distribution, install, update, rollback and boot recovery are implemented as
specified in the [package contract](plugin-package.md). Publishing a signed
release remains a release-operator step; see the [ecosystem map](plugin-ecosystem.md)
and the working [demos](../demo-plugins/README.md).

## Not included

- Custom views that need more than core-rendered descriptor data.
- Registry distribution beyond a GitHub release asset.
- Non-Go guest bindings and sidecar guests.
- Request-path mutation, config views and ABI v2.