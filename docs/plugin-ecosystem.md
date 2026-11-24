# Plugin ecosystem

millivolt stays a relay at its core. The optional plugin platform adds bounded,
sandboxed observation without changing that contract: operator-installed WASM
guests read redacted request events after recording, emit bounded observations
and declarative dashboard panels, and may fetch only operator-allowlisted HTTPS
hosts. Plugins observe; they never rewrite traffic.

This page is the operator and author map. It explains what exists, what a guest
may do, how packages are verified and installed, and where the working demos
live. The [plugin system](plugin-system.md) owns the runtime contract, the
[package contract](plugin-package.md) owns distribution, and
[authoring](plugin-authoring.md) walks from an idea to a signed package.

> [!NOTE]
> The platform is deny by default. `plugins_enabled` is false, every plugin path
> is empty, remote downloads are off and the fetch allowlist is empty until an
> operator configures them. While the switch is false, boot opens no plugin
> document and admits no scoped credential, and every management mutation
> answers one disabled refusal. See the generated [settings reference](settings.md)
> for each field's default and reload behavior.

## What the platform adds

- **Rule packs** contribute declarative config fragments with no code execution.
  They are the traffic-affecting exception: their allowlisted keys include
  request overrides, provider mappings, aliases, model rules and sub-conversation
  tracking, admitted under the same signature trust policy as modules.
- **Analyzer guests** are WASM modules that receive a redacted `request.recorded`
  event after a request is finalized. They emit logs, numeric observations, and
  tool and panel descriptors through capability-gated host imports.
- **Host-owned capabilities** gate every import. A guest never receives bodies,
  the operator token, arbitrary filesystem or network access, or config.
- **Signed packages** make distribution auditable. Remote installs require a
  trust file; digest pins bind the active archive bytes at rest and at boot.

The system is deliberately asymmetric: core owns all rendering and control;
guests supply only bounded data.

## Component map

| Component | Location | Responsibility |
| --- | --- | --- |
| Core runtime | [internal/plugins](../internal/plugins/runtime.go) | wazero host, capability gates, event fan-out, descriptors, fetch boundary |
| Trust and packages | [internal/plugins](../internal/plugins/trust.go) | signatures, digest pins, archive format, install/update/rollback, GitHub source |
| Rule packs | [internal/config/rulepacks.go](../internal/config/rulepacks.go) | allowlisted data keys merged through the normal validation boundary |
| Request credential carrier | [internal/plugincred](../internal/plugincred/context.go) | request-scoped provider credential bound to its own provider host |
| Operator API | [cmd/proxy/plugins.go](../cmd/proxy/plugins.go) | the gated `/admin/plugins` management routes |
| Async delivery | [cmd/proxy/plugin_delivery.go](../cmd/proxy/plugin_delivery.go) | bounded nonblocking record fan-out off the request path |
| Config surface | [internal/config](../internal/config/config_types.go) | the boot-bound plugin settings and the Plugins category |
| Dashboard | [internal/web/static/js/plugins.js](../internal/web/static/js/plugins.js) | the Plugins view: modules, delivery, descriptors, management actions |
| ABI contract | [sdk/abi/v1](../sdk/abi/v1/schema.json) | the canonical schema, generated wire types and contract document |
| SDK toolkit | [sdk](../sdk/README.md) | Go guest API, mock host, conformance suite, generator |
| Producer | [cmd/pluginpkg](../cmd/pluginpkg/main.go) | builds, signs, packages and verifies one installable archive; signs rule-pack sidecars and provisions scoped credential entries |
| Demos | [demo-plugins](../demo-plugins/README.md) | two working guests with source, tests and READMEs |

The SDK is an in-repo Go module, `github.com/LLM-4-People/millivolt/sdk`. There
is no separate SDK repository to clone. Core never imports it: the capability
vocabulary and guest message shapes are mirrored in `internal/plugins` and
pinned to `sdk/abi/v1/schema.json` by the ABI contract test, so the two cannot
drift silently. The install manifest is host-owned
(`internal/plugins/manifest.go`) and pinned by its own contract test; it never
crosses the guest wire.

## Runtime lifecycle

1. **Boot.** While `plugins_enabled` is true, core loads the credential file,
   the trust store and the lock document, merges rule packs, then verifies and
   pre-instantiates every active module. A bad manifest, signature, pin, digest,
   export or version floor fails the whole boot rather than loading a partial
   set. While the switch is false, no plugin document is opened and no scoped
   credential is admitted; config path validity still runs at load, so a
   mistyped path stays silent until the status path string shows it.
2. **Event.** After a request is finalized and recorded, the proxy enqueues one
   redacted `request.recorded` event. The enqueue is nonblocking; a dispatcher
   goroutine fans it out to the guests off the request path.
3. **Handle.** The guest exports `mv_init`, `mv_handle` and `mv_shutdown`. It
   reads the event with `mv_read_input`, emits observations through the gated
   imports, and writes declarations with `mv_write_output`.
4. **Render.** The dashboard renders only escaped, core-owned fields from the
   descriptors. A guest cannot supply HTML, CSS, JavaScript or event handlers.

Unknown ABI versions, unknown capabilities, malformed or oversized documents and
failed capability checks are refused. Memory is capped at 8 MiB per guest and
every call is bounded by a context deadline; there is no fuel meter.

## Capabilities

The closed v1 vocabulary has six capabilities. Each names a real gated effect;
there is no config-view capability.

| Capability | Host import | Effect |
| --- | --- | --- |
| `log` | `mv_log` | One bounded raw UTF-8 log line. |
| `emit_metric` | `mv_emit_metric` | One bounded numeric observation. |
| `read:records` | `mv_read_input` | Read the redacted request event. |
| `declare_tool` | `mv_write_output` | Declare tool descriptors in the output document. |
| `declare_ui_panel` | `mv_write_output` | Declare core-rendered panels in the output document. |
| `http:fetch` | `mv_http_fetch_request`, `mv_http_fetch_response` | One bounded allowlisted HTTPS GET. |

`mv_write_output` needs either declaration capability; tools and panels are
gated individually. The full import and bound tables live in the generated
[ABI contract](../sdk/abi/v1/contract.md).

Fetch is deny by default and only reaches HTTPS hosts in
`plugin_http_allow_hosts`. A fetch URL may expand `${env:NAME}` placeholders
only for the operator credential family
`MILLIVOLT_PLUGIN_HTTP_CREDENTIAL_<ID>`.

The credential family is host-wide: any guest with `http:fetch` can name any
`MILLIVOLT_PLUGIN_HTTP_CREDENTIAL_<ID>` and attach it to any operator-allowlisted
host. The manifest has no per-plugin credential allowlist. The reserved
`request` credential remains bound to the tracked request's exact provider host.

The host does not copy the secret into guest memory at attachment time. This
host-side attachment guarantee is not end-to-end secrecy: an allowlisted
destination can reflect the forwarded header in its response body, which the
guest can read. See [security](../SECURITY.md) for the trust and fetch boundary.

## Trust, install and update

With no `plugin_trust_file`, unsigned development manifests and rule packs load;
this is local experimentation mode. With a trust file configured, every manifest
and every rule pack must carry a valid signer and signature, and remote installs
always require trust plus `plugin_dir` and `plugin_lock_file`. Enabled downloads
without any one of those dependencies are refused at config load by name. A
configured trust file with zero keys is a
misconfiguration and fails boot.

Install accepts one multipart `.mvplugin` upload, one GitHub release source, or
an inbox scan. Update, rollback and uninstall stage verified files and report
`restart_required: true`; the running module set is never hot-swapped. The next
boot loads the active archives under the normal trust and pin checks.

The [package contract](plugin-package.md) owns the archive format, sources,
update and rollback rules. The [operations guide](operations.md) owns the
operator procedures, and [routes](routes.md) documents each management route.

## Dashboard surfaces

The Plugins view is a top-level tab beside Traffic. It lists loaded modules with
their capabilities, failure and denial counts and latest observations; the
delivery queue and boot recoveries; global verify and pin actions; an install and
update card; and a Plugin panels card rendering guest descriptors. Destructive
actions confirm through the shared dialog. See the [dashboard guide](dashboard.md).

The Settings sheet's Plugins category holds the nine boot-bound configuration
fields. It is configuration, not the management surface; management lives in the
Plugins view and the `/admin/plugins` routes.

Panel data is bounded escaped text. Structured numeric quota keys render as
core-owned meters with an honest unavailable state; formatter-vocabulary keys
render through the shared money and model formatters, and every other key
renders as key/value text. There is no guest markup and no core-composed custom
view: a guest may publish a `view` hint as text, but core renders it as data,
not layout.

## Demos

| Demo | Capabilities | What it proves |
| --- | --- | --- |
| [opencode-usage-limits](../demo-plugins/opencode-usage-limits/README.md) | all six | request-credential reuse, real quota fetch, provider filtering, structured quota meters |
| [dashboard-focus](../demo-plugins/dashboard-focus/README.md) | log, emit_metric, read:records, declare_ui_panel | bounded visual descriptors, multi-plugin coexistence |

Both demos ship source, native behavior tests and a README. The producer builds,
signs and packages them on demand; no compiled binaries are committed.

## Verification

Author checks run through the SDK and the shared gate:

```sh
scripts/check.sh demos
```

That gate byte-checks the generated ABI files, builds and tests the SDK and every
demo module, pins the core host mirror to the schema, and proves producer
reproducibility. Core behavior is covered by `scripts/check.sh go test` against
`internal/plugins`, `internal/plugincred` and `cmd/proxy`.

Runtime diagnostics: `GET /admin/plugins` reports modules (each with its
boot-captured `managed` install fact), descriptors, delivery and recoveries,
plus the committed install set (`installs`) with the server-authoritative
`restart_pending` and the live rule-pack origins (`config.rule_packs`); the
bootstrap carries the same document; `POST /admin/plugins`
with `{"action":"verify"}` re-reads and verifies the committed files; host logs
record capability denials, fetch refusals and guest failures.

## Non-goals

ABI v1 does not include request or response bodies, request-path mutation,
guest-supplied UI components, config views, sidecars, automatic background
updates, registries beyond GitHub releases, or ABI v2. Those need explicit design
decisions and their own threat models.