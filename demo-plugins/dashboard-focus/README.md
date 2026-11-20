# Demo plugin: dashboard focus

A working ABI v1 analyzer plugin that demonstrates multi-plugin coexistence
and pushes the dashboard's text-descriptor UI as far as plugin-only rules
allow. It publishes a focus layout descriptor and seven bounded visual rows
with unicode meters and traffic summaries. Composition is generic: the
focus demo never names another plugin; composing installed plugin panels
is core-owned, and this guest only supplies bounded data.

## What it does

- Aggregates request count, errors, rate limits, tokens, cost, providers,
  clients and models from `request.recorded` events.
- Publishes eight core-rendered panels: the focus layout plus traffic,
  health, tokens, models, clients, rate and quota-composition rows.
- Emits one bounded observation (`dashboard_focus_panels`) per event and
  one log line when a new provider/model pair appears.
- Uses unicode meters and sparkline characters as escaped text. It supplies
  no HTML, CSS, JavaScript, colors or DOM instructions.
- Tolerates absent records, unknown events and denied capabilities; every
  value stays inside the descriptor bounds regardless of label sizes.

## Capabilities

`log`, `emit_metric`, `read:records`, `declare_ui_panel`, declared in
`plugin.json`. No `http:fetch` and no `declare_tool`: this plugin only
observes local events and declares panels.

## Files

| File | Purpose |
| --- | --- |
| `focus.go` | Guest logic, meters, compact lists, layout descriptor. |
| `focus_test.go` | Native behavior tests: control deck, generic composition, improper usage, bounds, shared conformance. |
| `cmd/focus-wasm/main.go` | Thin WASI adapter; the SDK owns the imports and event loop. |
| `plugin.json` | Tracked install declaration read by the producer. |
| `go.mod` | Nested module with a local `replace ../../sdk`. |

## Build, sign, package

From the repository root:

```sh
go run ./cmd/pluginpkg -dir demo-plugins/dashboard-focus -out /tmp/packages
```

The producer writes `/tmp/packages/dashboard-focus.mvplugin` and prints a
summary including `ed25519_public` for the operator trust file. The
manifest inside the package has this shape (digest, signature and floor are
producer output; the zero placeholders below are computed at packaging
time):

```json
{
  "id": "dashboard-focus",
  "version": "0.2.0",
  "abi": "v1",
  "min_millivolt": "0.4.26",
  "capabilities": [
    "log",
    "emit_metric",
    "read:records",
    "declare_ui_panel"
  ],
  "module": "module.wasm",
  "module_sha256": "0000000000000000000000000000000000000000000000000000000000000000",
  "license": "MIT",
  "signer": "dev",
  "signature": "00000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000"
}
```

`min_millivolt` is stamped from the repository VERSION when the package is
built; it is never hand-written.

## Install and observe

Upload the produced package through the operator plane (multipart `file`
part, operator Bearer):

```sh
curl -X POST -H "Authorization: Bearer $OPERATOR_TOKEN" \
  -F "file=@/tmp/packages/dashboard-focus.mvplugin" \
  http://127.0.0.1:8080/admin/plugins/install
```

Plugins load at boot: restart the proxy after installing, then check:

```sh
curl -H "Authorization: Bearer $OPERATOR_TOKEN" \
  http://127.0.0.1:8080/admin/plugins
```

Expected result with both demos installed:

- two loaded modules with `failures: 0`;
- a `dashboard-focus` descriptor with eight panels;
- the layout panel carries `view: focus` and the bounded traffic summary;
- the quota row describes generic core composition, not a named plugin.

## UI boundary

This demo proves what is possible with plugins only:

- escaped text values;
- unicode progress meters (`▰`, `▱`) and sparkline steps (`▁`...`█`);
- bounded panel titles and data maps;
- core-owned composition of installed plugin panels; the guest supplies
  only data, never layout instructions.

It cannot:

- change CSS variables, colors, spacing or widget order by itself;
- inject markup, URLs or event handlers;
- name or modify another guest;
- hot-reload a new WASM module without restart.

## Tests

```sh
cd demo-plugins/dashboard-focus
go test ./...
```

or the full ecosystem gate from the repository root:

```sh
scripts/check.sh demos
```

The tests cover improper usage: absent records, unknown events, a fully
denying host, hostile label sizes, 100-record bound stability, and the
shared SDK conformance suite.
