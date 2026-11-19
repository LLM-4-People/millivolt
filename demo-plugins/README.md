# Demo plugins

Two working ABI v1 plugins built on the in-repo SDK (`sdk/`). They are real
guests with real tests; the repository ships their source, and the one
producer (`cmd/pluginpkg`) builds, signs and packages them on demand. No
compiled binaries are committed.

| Plugin | Purpose | README |
| --- | --- | --- |
| `opencode-usage-limits` | All six v1 capabilities; real OpenCode Go quota through the host-owned request credential; provider filtering. | [README](opencode-usage-limits/README.md) |
| `dashboard-focus` | Bounded visual descriptors; generic composition; multi-plugin coexistence. | [README](dashboard-focus/README.md) |

Each folder contains:

- guest source and native behavior tests (`*_test.go`, run by the gate);
- the thin WASI adapter under `cmd/` (the SDK owns the host imports);
- `plugin.json`, the tracked install declaration the producer reads;
- an author/operator README.

## Build, sign, package

From the repository root:

```sh
go run ./cmd/pluginpkg -dir demo-plugins/dashboard-focus -out /tmp/packages
```

The producer builds the guest (`GOOS=wasip1 GOARCH=wasm`,
`-buildmode=c-shared`, `-trimpath`), stamps `min_millivolt` from the
repository VERSION, signs with ed25519 (a scratch dev key unless `-key`
names an operator key file), packages `manifest.json` + `module.wasm`, and
verifies the package through the real core host in both trust arms before
writing `<id>.mvplugin`. The stdout summary carries the public key for the
operator trust file. See each demo README for the install flow.

## Gates

```sh
scripts/check.sh demos
```

runs the SDK generation byte-check, build/vet/tests for the SDK and every
demo module, the core ABI mirror parity test, and a reproducibility proof:
each demo is produced twice under one key and the archive and module digests
must match. The CI unit job runs this gate after the core suite.

Do not commit private signing keys; trust files carry public keys only.
Generated `*.wasm` and `*.mvplugin` files are gitignored producer output.
