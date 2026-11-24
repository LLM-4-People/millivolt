# Author a plugin

This guide walks from an idea to a signed, installable ABI v1 plugin. Read the
[ecosystem map](plugin-ecosystem.md) first for the security model and component
map, and the generated [ABI contract](../sdk/abi/v1/contract.md) for the exact
wire shapes and bounds.

## Choose the plugin class

Use a **rule pack** if you only need to contribute config fragments: model rules,
provider aliases, provider mappings, request overrides or sub-conversation
tracking. Rule packs are data-only YAML and need no WASM; see
[configuration](configuration.md) and the [package contract](plugin-package.md).

Use an **analyzer guest** if you need to observe requests, compute bounded
observations, declare tool descriptors, publish dashboard panel data, or make an
operator-allowlisted outbound fetch. This guide covers analyzer guests.

A v1 guest cannot rewrite traffic, read bodies, access the filesystem, use the
operator token, read config, or render its own UI.

## Set up the SDK

The SDK is an in-repo Go module; there is nothing to clone separately:

```sh
cd sdk
go test ./...
```

Important paths:

| Path | Use |
| --- | --- |
| [abi/v1/schema.json](../sdk/abi/v1/schema.json) | The canonical ABI owner. Edit this to change the contract. |
| [abi/v1/messages.go](../sdk/abi/v1/messages.go) | Generated wire types and bounds. Never edit by hand. |
| [abi/v1/contract.md](../sdk/abi/v1/contract.md) | Generated export/import names and wire rules. |
| [guest/go/api.go](../sdk/guest/go/api.go) | The `Host`, `Guest`, `Run` and output-validation surface. |
| [guest/go/wasm.go](../sdk/guest/go/wasm.go) | The WASI adapter binding the six host imports (wasip1/wasm only). |
| [mock/host.go](../sdk/mock/host.go) | A neutral recording host for native tests. |
| [conformance/conformance.go](../sdk/conformance/conformance.go) | The shared behavior suite a guest adapter runs. |

After editing the schema, regenerate and re-check from the `sdk` directory:

```sh
go run ./cmd/gen
go run ./cmd/gen -check
```

## Implement the guest

A guest implements three lifecycle methods. `Handle` receives one event and
returns declarations only; logs and metrics flow through the injected host during
`Handle`, never in the output document.

```go
type Guest interface {
    Init() error
    Handle(v1.Event) (*v1.Output, error)
    Shutdown() error
}
```

`Handle` receives exactly one event type, `request.recorded`, with a redacted
`Record` (provider, model, client, status, duration, tokens, cost, rate-limit
remaining and error type). Tolerate unknown event types and absent records.

Return a `v1.Output` carrying only the declarations you need, and emit
observations through the host:

```go
func (p *Plugin) Handle(event v1.Event) (*v1.Output, error) {
    out := &v1.Output{}
    if event.Type != v1.EventRequestRecorded || event.Record == nil {
        return out, nil
    }
    p.host.EmitMetric("my_plugin_requests", 1)
    out.Panels = append(out.Panels, v1.UIPanel{
        ID:    "my-plugin",
        Title: "My plugin",
        Data:  map[string]string{"requests": "1"},
    })
    return out, nil
}
```

The host methods return false when a capability was not granted or a payload was
out of bounds; tolerate denial rather than failing the event. Output bounds are
strict: an over-cap document is refused whole, never truncated. The generated
[contract](../sdk/abi/v1/contract.md) lists every limit; `guest.ValidateOutput`
preflights the same bounds guest-side.

### Fetch credentials

The reserved `request` credential remains bound to the tracked request's exact
provider host. If you declare `http:fetch`, the host can attach it to the request
that produced the event:

```go
resp, ok := p.host.HTTPFetch(v1.HTTPFetchRequest{
    URL:          "https://opencode.ai/zen/go/v1/usage",
    CredentialID: "request",
})
```

The host does not copy the value into guest memory when it attaches the
header. This is a host-side attachment guarantee, not end-to-end secrecy: an
allowlisted destination can reflect the forwarded header in its response body,
which the guest can read.

The credential family is host-wide: any guest with `http:fetch` can name any
`MILLIVOLT_PLUGIN_HTTP_CREDENTIAL_<ID>` and attach it to any operator-allowlisted
host. The manifest has no per-plugin credential allowlist.

URL `${env:NAME}` placeholders are expanded by the host from the closed
credential family only. The destination must be HTTPS and operator-allowlisted,
the method is GET, and redirects are never followed. Fetch errors are static
class strings, never the expanded URL or a credential value.

## Declare the plugin source

A demo ships a tracked `plugin.json` declaration that the producer reads. It owns
identity, version, license, capabilities and the guest main package; the producer
derives the digest, signature and version floor:

```json
{
  "id": "my-plugin",
  "version": "0.1.0",
  "license": "MIT",
  "capabilities": ["log", "emit_metric", "read:records", "declare_ui_panel"],
  "main": "./cmd/my-plugin-wasm"
}
```

Rules:

- `id` is a lowercase identifier of at most 64 characters.
- `version` follows the canonical release grammar (no leading `v`).
- `capabilities` uses only the closed six-capability vocabulary.
- `main` is a relative package path under the module.
- Declare only the capabilities the guest actually needs; extra capabilities are
  a security and review cost.

The optional `verify_provider` field
([cmd/pluginpkg/package.go:20-29](../cmd/pluginpkg/package.go#L20-L29)) names the
provider label the producer's verification event carries, so a guest that filters
on a provider exercises that filter path during packaging; when it is absent the
producer publishes the neutral `example.test`.

The producer stamps `min_millivolt` from the repository `VERSION` at packaging
time; authors never hand-write a floor. The ABI is `v1` and the module entry is
`module.wasm`, both set by the producer.

## Test before packaging

Use the mock host to prove behavior natively, then run the shared conformance
suite with your adapter. This excerpt is the compiled
`TestPassesSharedConformance` function from the
[dashboard-focus demo](../demo-plugins/dashboard-focus/focus_test.go); a
repository check pins these bytes to that source:

```go
func TestPassesSharedConformance(t *testing.T) {
	failures := conformance.Run(func(h guest.Host) guest.Guest {
		p := New()
		p.SetHost(h)
		return p
	})
	for _, failure := range failures {
		t.Errorf("%s: %s", failure.Case, failure.Detail)
	}
}
```

A plausible bug must fail a test: secret exposure, a wrong provider filter, a
wrong cap, wrong panel data, failed denial handling or bad version reporting are
good tests. Mock echoes and source-text assertions are not. The demos under
[demo-plugins](../demo-plugins/README.md) are working references.

## Build, sign and package

The producer is the one tool that builds the WASI guest, signs, packages and
verifies the result through the real core host before writing anything. From the
repository root:

```sh
go run ./cmd/pluginpkg -dir demo-plugins/my-plugin -out /tmp/packages
# operator key instead of a scratch dev key:
go run ./cmd/pluginpkg -dir demo-plugins/my-plugin -out /tmp/packages \
  -key /path/to/operator.key -signer release
```

The producer compiles the guest with `GOOS=wasip1 GOARCH=wasm`,
`-buildmode=c-shared`, `-trimpath` and `-buildvcs=false`, stamps the guest version
from `plugin.json` through the linker, signs the manifest with Ed25519, packages
`manifest.json` and `module.wasm`, and verifies the archive in both trust arms.
Without `-key` it generates a scratch development key; `-save-key` persists the
seed so a second run reproduces the exact archive. The stdout summary carries
`ed25519_public` for the operator trust file.

A Go guest must build `-buildmode=c-shared` so the runtime initializes through
`_initialize` without exiting the module. A command-mode build exports `_start`,
runs `main` and exits before `mv_init`; the core's `_start` support serves non-Go
guests only. The thin WASI adapter under each demo's `cmd/` wires the lifecycle
exports; the SDK owns the imports and event loop.

## Install locally

The Plugins view supports local upload, inbox scan and a GitHub source. Both
`plugin_dir` and `plugin_lock_file` must be configured before any management
mutation; otherwise the route refuses with 400. The API equivalent is:

```sh
curl -X POST http://127.0.0.1:8080/admin/plugins/install \
  -H "Authorization: Bearer $MILLIVOLT_OPERATOR_TOKEN" \
  -F "file=@/tmp/packages/my-plugin.mvplugin"
```

Restart millivolt, then inspect:

```sh
curl -H "Authorization: Bearer $MILLIVOLT_OPERATOR_TOKEN" \
  http://127.0.0.1:8080/admin/plugins
```

Look for `failures: 0`, the expected capabilities, and the panel and tool
descriptors. Send a request that emits the event and check the Plugins view. The
[operations guide](operations.md) owns the full install, update, rollback, pin and
verify procedures.

## Publish on GitHub

Create a public repository and a semantic-versioned release with the `.mvplugin`
asset, then install with `github:owner/repo@v0.1.0` or `github:owner/repo@latest`.
Requirements: `plugin_downloads_enabled: true`, a configured `plugin_trust_file`,
`plugin_dir` and `plugin_lock_file`, a signed manifest whose signer is in that
trust file, an asset filename matching
`^[a-z0-9][a-z0-9._-]{0,127}\.mvplugin$` (lowercase ASCII letters, digits, dot,
underscore or hyphen only), and a release tag equal to a semantic version. This
repository hosts no demo releases; publishing is the release operator's step.

After publishing a newer release, check and stage the update, then restart to
load it; use rollback if the new module fails. See the
[package contract](plugin-package.md#update-contract).

## UI descriptor contract

Panels carry bounded string data. Use them as data, not markup:

```go
v1.UIPanel{
    ID:    "my-plugin",
    Title: "My plugin",
    Data: map[string]string{
        "requests": "12",
        "note":     "▰ REQ 12 · ▰ ERR 0",
    },
}
```

Core renders structured numeric quota keys (`quota_status`, `rolling_percent`,
`rolling_left`, and the weekly and monthly equivalents) as bounded meters with an
honest unavailable state. The formatter vocabulary renders through core-owned
formatters instead of plain text:

- `cost`: money, through the shared money formatter.
- `last_model`: one model name, canonicalized by the server dictionary.
- `model_list`: a comma-separated model list, canonicalized the same way.

Every other key renders as escaped key/value text. Unicode meters are plain
text and render safely. Bidi and zero-width format controls (Unicode Cf) are
stripped from descriptor strings at render time, so a label cannot visually
reorder or hide itself. A guest never supplies HTML, CSS, JavaScript, colors,
spacing, chart types or widget placement; those are core-owned. A `view` hint
is rendered as text, not as a custom layout.

## Author checklist

- Least capability set.
- No secrets, bodies, credential-bearing URLs or operator token in output.
- Output bounds respected; denied host calls handled gracefully.
- Conformance suite passes.
- Manifest digest matches the module bytes (producer output).
- Package contains only allowed entries.
- Signature verified by the trust file for distribution.
- Local install and restart tested.
- GitHub tag install and `@latest` update tested if distributed.
- README explains operator config and expected dashboard output.

## Where to look next

- [Ecosystem map](plugin-ecosystem.md): architecture and limits.
- [Plugin system](plugin-system.md): the runtime contract.
- [Package contract](plugin-package.md): package, update and rollback rules.
- [Demos](../demo-plugins/README.md): two working examples.
- [SDK README](../sdk/README.md): the contract and guest toolkit.