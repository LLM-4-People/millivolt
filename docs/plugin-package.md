# Plugin package contract

A millivolt plugin is distributed as exactly one archive file with a `.mvplugin`
suffix. The archive is the installable unit, the stored active artifact and the
update artifact. Core reads the manifest and module from the archive; it never
extracts a plugin tree into the plugin directory.

The [plugin system](plugin-system.md) owns the runtime contract; this page owns
the package, trust, install, update and rollback rules. The producer
([cmd/pluginpkg](../cmd/pluginpkg/main.go)) is the one tool that builds, signs,
packages and verifies an archive; authors do not hand-assemble ZIP files.

## Archive format

A `.mvplugin` file is a ZIP archive with these exact entries:

```text
manifest.json
module.wasm
LICENSE        optional, informational only
README.md      optional, informational only
```

Rules:

- `manifest.json` and `module.wasm` are required.
- No other entries are accepted; there is no `ui.json` in this contract.
- Entry names are exact and case-sensitive.
- Directories, symlinks, absolute paths, `..`, backslashes and duplicate names
  are refused.
- `LICENSE` and `README.md` are never loaded by the runtime. The reader accepts
  `LICENSE` and `README.md` as informational entries, but `WritePackage` emits
  only `manifest.json` and `module.wasm`; the producer does not copy source-tree
  license or readme files into the archive.
- The producer writes a deterministic archive: fixed entry order, the ZIP epoch
  timestamp and fixed modes, so identical inputs produce identical bytes.

The manifest fields are `id`, `version`, `abi`, `min_millivolt`, `capabilities`,
`module`, `module_sha256`, `license`, and optional `signer` and `signature`. A
manifest with an unknown field, a duplicate key, trailing JSON, an unknown
capability or an ABI other than `v1` is refused. The digest, signature and
`min_millivolt` floor are producer output, never hand-written.

## Bounds

These are internal guardrails, not operator tunables:

| Item | Limit |
| --- | --- |
| Archive file | 32 MiB |
| Uncompressed `module.wasm` | 16 MiB |
| Archive entries | 8 |
| Manifest | 16 KiB |
| Active plugins | 16, shared with legacy `.wasm` pairs |
| Inbox entries | 16; a directory holding more is refused whole |
| Previous archives per plugin | 1 |
| Trust keys | 64 |
| Digest pins | 64 |

The archive reader refuses as soon as a bound is exceeded; it never continues
past a failed limit check, and each entry is size-capped before and during the
read so a lying central directory cannot force an over-cap allocation.

## Names and digests

The active installed filename is `<plugin-id>.mvplugin`. The one retained
rollback artifact is `<plugin-id>.mvplugin.prev`. A distributed archive may carry
a version in its filename; after install the active copy is stored under the
stable plugin id name.

Integrity uses two digests:

1. `manifest.json:module_sha256` covers the bytes of `module.wasm`.
2. The lock file pins the SHA-256 of the whole active `.mvplugin` archive.

The Ed25519 manifest signature covers a fixed payload: `id`, `version`, `abi`,
`min_millivolt`, `module`, `module_sha256`, the comma-joined capabilities and
`license`, newline-separated. It does not cover ZIP metadata or the optional
informational files; the archive pin covers those bytes at rest and at boot.

A rule pack uses a domain-separated sidecar signature instead: the payload is
`millivolt-rulepack:<filename>:<sha256 of the pack bytes>`, stored beside the pack
as `<filename>.sig`. A module signature can never be replayed as a pack
signature, and the filename binds a signature to one exact file.

The producer signs a pack in place, so the payload is never hand-computed:

```sh
go run ./cmd/pluginpkg -rulepack packs/overrides.yaml -key operator.key -signer release
```

`-rulepack` is exclusive with `-dir` and `-credential`. It reads one regular
`.yaml`/`.yml` file under the same 256 KiB cap the boot merge enforces, signs
the shared payload with the same key lifecycle as the package flow (`-key`,
`-save-key`, `-signer`), verifies the sidecar through the real core trust
boundary, then writes it beside the pack and prints a summary carrying
`ed25519_public` for the trust file. The sidecar is bounded JSON:

```json
{"signer": "release", "signature": "<128 lowercase hex>"}
```

The signer id must match a key in the operator trust file; an unknown signer,
a malformed signature or changed pack bytes refuse the merge. Without
`plugin_trust_file`, unsigned packs remain the documented development mode.

## Trust policy

- Local unsigned development installs are allowed only while `plugin_trust_file`
  is empty.
- When `plugin_trust_file` is configured, every archive must carry a valid signer
  and signature, and every rule pack a valid sidecar signature.
- A configured trust file with zero keys is a misconfiguration and fails boot;
  development mode is no trust file at all.
- Remote installs always require `plugin_trust_file`, `plugin_dir` and
  `plugin_lock_file`, and a valid signature. Enabled downloads without any one
  of those dependencies are refused at config load by name.
- A pin changes only through a verified install, update, rollback or explicit pin
  operation.
- An invalid signature, module digest or archive pin refuses the archive before
  instantiation.

The trust file is bounded JSON keyed by signer id:

```json
{"keys": [{"id": "release", "ed25519_public": "<64 lowercase hex>"}]}
```

The producer's stdout summary carries `ed25519_public` for this file. Trust files
carry public keys only; never commit a private signing key.

## Install sources

Installation accepts one source at a time:

1. one `.mvplugin` file uploaded through the operator-gated management route;
2. one `.mvplugin` file placed in the optional inbox directory, then scanned on
   demand;
3. a GitHub release reference.

Accepted GitHub forms:

```text
github:owner/repo@vX.Y.Z
github:owner/repo@latest
https://github.com/owner/repo/releases/download/<tag>/<asset>.mvplugin
```

Refused forms: branch names (including `main` and `master`), raw or blob URLs,
non-GitHub hosts, HTTP URLs, userinfo, query strings and fragments. The GitHub
API and asset CDN hosts are allowlisted; signed CDN redirects with query
parameters are accepted only on those asset hosts, and every redirect hop is
checked against the same host policy. Downloads are bounded by time and size and
never shell out to `git`, `curl` or a package manager. This repository hosts no
demo releases; an operator publishes their own signed release.

## Restart model

Install, update and rollback validate and stage files first; they never swap a
running WASM instance. Every successful mutation reports `restart_required:
true`. The next boot loads the active archive under the normal trust and pin
checks. Plugin changes remain boot-bound.

## Update contract

An update is a verified replacement of one active archive. A candidate must:

- have the same plugin `id` as the installed plugin;
- have a higher semantic version, unless a downgrade is explicitly allowed;
- declare ABI `v1`;
- declare `min_millivolt` no newer than the running millivolt version;
- carry a valid signature under the effective trust policy;
- match its own `module_sha256`;
- pass every archive, manifest and capability check used by install.

Version comparison uses the canonical release owner and normalizes an optional
leading `v` in a release tag. Adding a capability is a privilege change: the
update reports added and removed capabilities and is refused without explicit
operator confirmation when capabilities are added. Removing capabilities is
reported but does not block.

Update and rollback share one write-ahead archive commit protocol. Before either
canonical archive is overwritten, core durably stages the complete old and new
active/previous role pairs plus a pending transaction record. The lock document
is the sole commit point. A returned commit failure restores the old pair and
surfaces every restore failure. If the process stops instead, boot compares the
committed lock with the two recorded states, restores the matching complete pair,
and cleans the bounded staging entries. Recovery is idempotent, never guesses
from unrecorded archive bytes, and fails closed on corrupt or stale pending
state. At most one canonical previous archive is retained.

## Rollback and boot recovery

Rollback restores the recorded `.prev` archive after verifying its digest,
signature and version floor, and verifies the active archive too. The rolled-from
version becomes the new previous archive, so the action stays reversible. A
tampered or untrusted archive on either side refuses the rollback. Rollback and
update consult the managed install record; a legacy `.wasm` pair carries no
install record and is refused honestly as not installed.

A verified active `.mvplugin` archive with no install record - a crash between
an install's archive write and its lock commit, or an operator boot placement -
is adopted at boot. Adoption runs only after the same shared static policy every
boot load, Verify and restore apply (shape, trust, committed pins, version floor,
duplicate id, compile/export shape and recovery eligibility), then
records the archive pin and an install state with source `boot` and an
adoption-time `installed_at`, and saves the lock atomically.

A failed lock save fails boot: an unrecorded archive is never loaded, the
archive bytes are never rewritten, and an existing record is never overwritten.
A record whose digest disagrees with the on-disk archive, with no committed pin
to refuse the load, is therefore left as-is. After adoption, update, rollback
and uninstall find the record like any managed install.

On boot, if the active archive fails validation and a recorded previous archive
exists, core may promote the previous archive only when it passes the same
package, install-state, signature and version-floor checks. The recovery is
logged prominently and surfaced in the plugin status. `plugin_boot_recovery`
defaults on; setting it false fails boot closed so the operator can inspect the
invalid archive. An invalid previous archive is never promoted, and recovery
never bypasses trust.

Boot also sweeps crashed-uninstall staging before it scans the directory. A
`.<id>.mvplugin(.prev)?-uninstall-<n>` entry whose original the committed lock
still records is renamed back when the original is absent (the uninstall never
committed); any other staging entry is removed as post-commit debris. Only
regular files are touched, a staging-named symlink is never followed, the sweep
never writes the lock, a restore failure fails boot, and a delete failure is a
logged warning. More staging entries than the bound (two per active plugin cap)
refuse boot with a named error before anything is deleted.

## Management surface

`GET /admin/plugins` is the status surface; `POST /admin/plugins` accepts the
global `{"action":"verify"}` and `{"action":"pin"}` actions. The distribution
routes are:

```text
POST /admin/plugins/install
POST /admin/plugins/uninstall
GET  /admin/plugins/updates/check?id=<plugin>
POST /admin/plugins/update
POST /admin/plugins/rollback
```

Both `plugin_dir` and `plugin_lock_file` must be configured before any
management mutation; otherwise the route refuses with 400.

Install accepts a multipart file, a JSON `source`, or JSON
`{"action":"install_inbox"}`. The other routes use bounded JSON. Every route
inherits the `/admin/` operator gate, and no route accepts plugin-supplied
HTML, JavaScript or CSS. [Routes](routes.md) documents each method and
confirmation.

The inbox action refuses the whole directory, and stages nothing, when it
holds more than 16 entries of any kind; regular files only are installed and
symlinks are never followed. A committed install consumes its inbox file right
after the ok-audit receipt, so a rescan reports no new work instead of
already-installed failures and the entry cap never accumulates consumed
archives; a failed removal is a logged warning, never a failed install.
Invalid archives stay in place with a per-file failure report.

## Non-goals

This contract does not add plugin-controlled UI components or actions, hot
swapping of WASM modules, automatic background updates, arbitrary package
registries, sidecar guests, ABI `v2`, or extraction of archive contents into
loose files. Those require separate decisions and their own threat models.