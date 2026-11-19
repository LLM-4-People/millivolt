# millivolt plugin SDK

The in-repo owner of the millivolt plugin ABI v1 contract and the Go guest
toolkit. This module lives here, in the millivolt repository; there is no
separate SDK repository to clone.

Module path: `github.com/LLM-4-People/millivolt/sdk`. Standard library only.

## Layout

| Path | Role |
| --- | --- |
| `abi/v1/schema.json` | The canonical machine-readable ABI owner. Edit this file to change the contract. |
| `abi/v1/messages.go` | Generated wire types and bounds. Never edit by hand. |
| `abi/v1/contract.md` | Generated contract document. Never edit by hand. |
| `cmd/gen` | The one generator: `go run ./cmd/gen` regenerates, `go run ./cmd/gen -check` fails on drift. `-skill` generates or checks the millivolt-plugin skill references. |
| `internal/gen` | The renderer shared by the generator and the package tests, including the skill-reference renderers. |
| `guest/go` | The Go guest API: `Host`, `Guest`, `Run`, output validation, and the WASI adapter (`wasm.go`, wasip1/wasm only). |
| `mock` | A neutral recording host that enforces the ABI gates and bounds for tests. |
| `conformance` | The shared behavior suite demo guests import. |

The core host mirror in `internal/plugins` is pinned to `schema.json` by a
contract test in the root module, so the host and the SDK cannot drift apart
silently.

## Working on the contract

```sh
cd sdk
# edit abi/v1/schema.json, then:
go run ./cmd/gen
go test ./...
```

The generation gate (`scripts/check.sh demos` from the repository root, and
the CI unit job) compares both generated files byte-for-byte against the
schema and fails on any drift.

## Writing a guest

Implement `guest.Guest` (`Init`, `Handle`, `Shutdown`). `Handle` receives one
`v1.Event` and returns a `v1.Output` carrying only tool and panel
declarations; emit logs and metrics through the injected `guest.Host` during
`Handle`. Drive events with `guest.Run`, which validates the output against
the ABI bounds before writing it.

Test natively against `mock.New(capabilities...)` and run the shared suite:

```go
failures := conformance.Run(func(h guest.Host) guest.Guest {
    p := myplugin.New()
    p.SetHost(h)
    return p
})
```

Build the WASM module with the repository producer, `cmd/pluginpkg`, which
compiles the demo's `cmd/*-wasm` adapter with `-buildmode=c-shared`
(`GOOS=wasip1 GOARCH=wasm`), signs, packages and verifies the result against
the real core host. See the demo READMEs under `demo-plugins/`.

## Gates

From the repository root:

```sh
scripts/check.sh demos
```

runs the generation byte-check, the generated skill-reference byte-check, then
build, vet and tests for this module and every demo module, then the producer
reproducibility check.

## Skill references

The `millivolt-plugin` skill's factual references under
`skills/millivolt-plugin/references/` are generated from their canonical owners
by `go run ./cmd/gen -skill` (run from this module root): the ABI schema, the
plugin admin rows in `docs/routes.md`, the producer flags in
`cmd/pluginpkg/main.go`, and the descriptor bounds and quota vocabulary in
`internal/plugins/status.go` and `internal/web/static/js/plugins.js`. Each file
carries a generated-by header with its owner's SHA-256, and
`go run ./cmd/gen -skill -check` fails on any drift. The skill prose (`SKILL.md`)
is hand-written; every duplicated fact is generated or contract-pinned, so it
cannot drift.
