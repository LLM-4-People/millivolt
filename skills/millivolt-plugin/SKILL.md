---
name: millivolt-plugin
description: Author, review, install, update, or debug millivolt ABI v1 plugins and plugin packages; use for .mvplugin archives, WASM analyzer guests, plugin manifests, rule packs, GitHub release installs, plugin descriptors, and the dashboard Plugins view or Settings Plugins category.
---

# millivolt plugin workflow

Use this skill for millivolt plugin work. It covers rule packs, WASM analyzer
guests, signed `.mvplugin` packages, the operator management routes, and
core-rendered descriptor output. It does not authorize external writes or
publishing by itself; preserve the user's scope.

The canonical documentation lives in the repository: the
[plugin ecosystem](../../docs/plugin-ecosystem.md),
[plugin system](../../docs/plugin-system.md),
[package contract](../../docs/plugin-package.md) and
[authoring guide](../../docs/plugin-authoring.md). The factual references beside
this file are generated from their canonical owners and byte-checked by the
gate; treat them as routing aids, not as a second source of truth.

## Essential constraints

- ABI is v1. Guests observe after a request is recorded; they never mutate
  traffic or read request or response bodies.
- Capabilities are closed: `log`, `emit_metric`, `read:records`, `declare_tool`,
  `declare_ui_panel`, `http:fetch`. There is no config-view capability.
- Guests never supply HTML, CSS, JavaScript or event handlers. UI data is
  bounded, escaped text rendered by core; a fetch URL is guest-chosen only within
  the operator allowlist.
- Remote installs require `plugin_downloads_enabled`, a `plugin_trust_file`, a
  signed manifest, and a GitHub semantic-version release asset.
- Install, update and rollback are boot-bound: always restart and re-check
  `GET /admin/plugins`.
- Go WASI builds must use `-buildmode=c-shared`. A command-mode build exports
  `_start`, runs main and exits the module before `mv_init`.
- The SDK is the in-repo module `github.com/LLM-4-People/millivolt/sdk` under
  `sdk/`; there is no separate SDK repository to clone.

## Route by task

- Authoring a guest: read [references/build-and-publish.md](references/build-and-publish.md)
  and the [authoring guide](../../docs/plugin-authoring.md); copy the closest
  demo under [demo-plugins](../../demo-plugins/README.md). Run the SDK tests and
  the shared conformance suite.
- ABI or import questions: read [references/abi.md](references/abi.md); treat
  `sdk/abi/v1/messages.go` and `sdk/abi/v1/contract.md` as the source of truth.
- UI or descriptor questions: read [references/ui-descriptors.md](references/ui-descriptors.md).
  Do not propose guest HTML or custom CSS.
- Install, update or debug in a running proxy: read
  [references/operator-flow.md](references/operator-flow.md) and the
  [operations guide](../../docs/operations.md#plugin-operations); verify with
  `GET /admin/plugins` and the bootstrap after restart.
- Scoped MCP credentials: read the [MCP guide](../../docs/mcp.md) and
  [Security](../../SECURITY.md#plugin-platform). They narrow the operator token
  for `/mcp` only; they are not user accounts and grant no plugin management.

## Completion criteria

A plugin task is done only when:

1. the capability set is minimal and correct;
2. response caps and secret boundaries hold;
3. the manifest digest and package entries are valid (producer output);
4. tests assert observable behavior, not wiring echoes;
5. a local install or update was staged, restarted and inspected;
6. distributed plugins have a signed release and a verified trust key;
7. docs and demo READMEs reflect any new behavior.

If a task needs UI restyling, request-path mutation, config views, ABI v2,
sidecars, or arbitrary registries, state that it is outside v1 and stop for a
design decision.