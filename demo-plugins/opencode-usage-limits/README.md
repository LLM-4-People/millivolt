# Demo plugin: OpenCode Go usage limits

A working ABI v1 analyzer plugin that tracks OpenCode Go requests and reads
the real subscription limits from OpenCode's authenticated usage API. It is
the reference for all six v1 capabilities and the host-owned
request-credential pattern. The product semantics are real; the tests need
no paid service, because they run against the SDK's neutral recording host.

## What it does

- Filters `request.recorded` events to provider `opencode-go` (the label is
  configurable in `usage.go`'s `New`; `*` accepts every provider).
- Aggregates requests, models, input/output tokens, cost, rate limits and
  the last model, with a bounded overflow bucket beyond 64 models.
- Emits bounded numeric observations through `mv_emit_metric` and one log
  line per rate-limited request through `mv_log`.
- Declares the `opencode_usage_summary` tool descriptor and one
  core-rendered panel through `mv_write_output`.
- Uses `http:fetch` with `credential_id: "request"` against
  `https://opencode.ai/zen/go/v1/usage`. The host attaches the API key from
  the tracked inference request, and only to that provider's own host; the
  guest never sees the value.
- Parses the quota windows guest-side (the ABI allows provider parsing in
  the guest; core stays neutral) and publishes structured numeric fields
  (`rolling_percent`, `rolling_left`, ...). The UI renders them as meters;
  no display row repeats the same quota fact.
- Reports `plugin_version` in its panel data; the producer stamps it from
  `plugin.json` through the linker, so updates are observable.
- When no credential is available, the fetch is refused or fails, and the
  panel honestly reports `quota_status: unavailable`.

## Capabilities

`log`, `emit_metric`, `read:records`, `declare_tool`, `declare_ui_panel`,
`http:fetch` - the full six-capability v1 vocabulary, declared in
`plugin.json`. Do not add capabilities without operator confirmation on
update.

## Files

| File | Purpose |
| --- | --- |
| `usage.go` | Guest logic, quota parsing and bounded panel data. |
| `usage_test.go` | Native behavior tests: provider filtering, quota fetch failure modes, window boundaries, overflow and hostile-value bounds, shared conformance. |
| `cmd/usage-wasm/main.go` | Thin WASI adapter; the SDK owns the imports and event loop. |
| `plugin.json` | Tracked install declaration read by the producer. |
| `go.mod` | Nested module with a local `replace ../../sdk`. |

## Build, sign, package

From the repository root:

```sh
go run ./cmd/pluginpkg -dir demo-plugins/opencode-usage-limits -out /tmp/packages
# operator key instead of a scratch dev key:
go run ./cmd/pluginpkg -dir demo-plugins/opencode-usage-limits -out /tmp/packages \
  -key /path/to/operator.key -signer release
```

The producer writes `/tmp/packages/opencode-usage-limits.mvplugin` and
prints a summary including `ed25519_public`. The manifest inside the
package has this shape (digest, signature and floor are producer output;
the zero placeholders below are computed at packaging time):

```json
{
  "id": "opencode-usage-limits",
  "version": "0.7.1",
  "abi": "v1",
  "min_millivolt": "0.4.29",
  "capabilities": [
    "log",
    "emit_metric",
    "read:records",
    "declare_tool",
    "declare_ui_panel",
    "http:fetch"
  ],
  "module": "module.wasm",
  "module_sha256": "0000000000000000000000000000000000000000000000000000000000000000",
  "license": "MIT",
  "signer": "release",
  "signature": "00000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000"
}
```

`min_millivolt` is stamped from the repository VERSION when the package is
built; it is never hand-written.

## Operator config

```yaml
plugins_enabled: true
plugin_dir: "/plugins"
plugin_trust_file: "/config/trust.json"
plugin_lock_file: "/config/plugins.lock.json"
plugin_http_allow_hosts:
  - "opencode.ai"
```

The lock file lives outside `plugin_dir`, beside the trust file. The plugin
directory holds attacker-writable plugin entries, and the lock commit follows
deployment symlinks, so a lock placed inside `plugin_dir` (or `plugin_inbox_dir`)
is a plantable symlink-overwrite channel and is refused at load. Keep the lock
in an operator-trusted directory such as `/config`.

The trust file carries the producer's public key:

```json
{
  "keys": [
    {"id": "release", "ed25519_public": "<ed25519_public from the producer summary>"}
  ]
}
```

Without a trust file the proxy runs in development mode and loads unsigned
or scratch-signed packages; configure trust before production use.

## Install and observe

Upload the produced package through the operator plane (multipart `file`
part, operator Bearer):

```sh
curl -X POST -H "Authorization: Bearer $OPERATOR_TOKEN" \
  -F "file=@/tmp/packages/opencode-usage-limits.mvplugin" \
  http://127.0.0.1:8080/admin/plugins/install
```

Remote installs and updates use the same operator routes
(`/admin/plugins/updates/check`, `/admin/plugins/update`) with
`plugin_downloads_enabled: true` and a GitHub release you publish yourself;
this repository does not host demo releases.

Plugins load at boot: restart the proxy after installing. Then send one
OpenCode Go request through the proxy with its normal Authorization header
and check:

```sh
curl -H "Authorization: Bearer $OPERATOR_TOKEN" \
  http://127.0.0.1:8080/admin/plugins
```

Expected panel data includes `quota_status: ok`, the structured
rolling/weekly/monthly percent and left fields, and `plugin_version: 0.7.1`.
Without an allowlisted credential the panel honestly reports `quota_status:
unavailable`.

## Tests

```sh
cd demo-plugins/opencode-usage-limits
go test ./...
```

or the full ecosystem gate from the repository root:

```sh
scripts/check.sh demos
```

The tests cover improper usage, not just the happy path: fetch capability
denial, transport errors, non-200 responses, malformed JSON, over-cap
bodies, empty usage payloads, window boundaries at and beyond 100 percent,
unknown window statuses, malformed reset timestamps, model overflow, and
hostile label sizes. The shared SDK conformance suite runs against a
neutral all-provider fixture.
