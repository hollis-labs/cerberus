# CodeQL triage of 2026-11-30

PR #136 (`substrate-port` into `main`) failed CodeQL with 27 new alerts: 26 `go/path-injection` (high) and one
`go/command-injection` (critical). They are new because the port changed who reaches this code. On `main` the
admin lane's callers were same-user processes on the unix socket, and CodeQL does not treat a socket as a source.
On the port the same lane is the loopback HTTP API (`internal/api/admin.go`), where CodeQL sees the request body as
a source. The callers are API-key holders with `cerberus.admin` (plan 4.3; plan D6 gives the tachyon key that
scope), the console owner, the CLI's own key, and MCP clients.

This record was made by running the CodeQL CLI 2.27.6 in the Linux lab (`codeql/go-queries`,
`go-code-scanning.qls`, the suite code scanning runs) against `substrate-port` e825485. The run reproduced all 27
alerts and showed their sources. The 27th alert, missing from the annotations, is a second alert on
`transfer.go:128`: `os.Rename` takes both paths. The fix was then run through the same suite. **23 alerts clear,
and 4 remain.** Each of the 4 is a value the operation exists to take, and is listed below with its reason.

## Sources

| Source | Route | Scope | Reaches |
|---|---|---|---|
| `internal/api/admin.go:165` | `POST /api/connectors/{id}/operations/{op}[/plan\|/confirm]`, and MCP `cerberus_ssh_*` through the same `admin.Service.Execute` | `cerberus.admin` | the ssh connector: `command`, `local_path`; and a plugin operation's `issuance_id` |
| `internal/api/admin.go:376` | `POST /api/plugins/connectors/{id}/operations/{op}` | `cerberus.admin` | a plugin operation's `issuance_id` |
| `internal/api/admin.go:413` | `POST /api/plugins/connectors/install`, `.../{id}/upgrade` (each `[/plan\|/confirm]`) | `cerberus.admin` | `plugin_dir` |

The ssh key table (`CheckInputs`) applies to every caller of the lane. It accepts only `id`, `command`,
`local_path` and `remote_path`. Connection settings such as `host`, `key_file` and `known_hosts_file` come from
the configured resource and are never taken from the caller.

## Verdicts

Counts: **6 real or latent problems fixed**. **17 false positives** had a working guard that CodeQL could not see,
and were restructured so the guard is visible. **4 remain by design.**

### Widenings versus main (real, fixed)

1. **A plan read an unconfined local path.** The local path was confined after `gate.Begin`. But when policy
   answers *approve*, `Begin` computes the plan that the approval binds to. For `put` or `put_dir`, that plan's
   preview ran `os.Stat` on the raw `local_path`, or walked the whole tree. So a key or MCP caller could have
   Cerberus stat or walk any directory the daemon can read. The file sizes, file counts and the names of
   symlinks found there went into a pending approval, and the owner was shown a path that differed from the one
   the call would use. **Fix:** the path is confined before `Begin`. The plan reads only the confined path, which
   is passed as its own value. If the path cannot be confined, the plan is refused with that error, so no preview
   touches the path and no approval is opened. Alerts: `connectors.go:367` and `preview.go:43, 66, 79, 87`.
2. **Plugin install staged any directory for any key.** Install and upgrade were terminal-only on main. On the
   port, a key's install stages `plugin_dir` before the owner accepts anything: it is read, digested and copied
   into the store, up to 512 MiB, and its `plugin.yaml` is parsed and its errors returned. That let a key probe
   and copy any directory the daemon can read. Running the plugin still needs the owner. **Fix:**
   `Plugins.pluginSource` holds `plugin_dir` to the transfer root (`ConfineToRoot`, which also refuses symlinks
   that lead out) for every caller except the console owner and the CLI's own key. Those two keep main's
   any-directory install. (Since plan revision 12, 2026-11-30, the exception is the CLI's own key and any caller
   holding `cerberus.approve`, not the console owner as such.) A refusal is a `redact.Guidance` input error that names the transfer root. Alerts:
   `installer.go:122, 141, 172` (they remain; see "By design").

### Latent bugs (fixed)

3. **`Store.Discard` could delete a directory outside the store.** It removed any staged directory whose base
   name began with `.staging-`. A development install's staged directory is the operator's own source directory,
   so a source named like that would have been deleted. **Fix:** `isStaging` requires the directory to sit
   directly under the store root, and both `Discard` and `Commit` use it. `Commit` also checks the id
   (`storeID`) and the digest (`^sha256:[a-f0-9]{64}$`) right where they are joined into the path. Alerts:
   `bundle.go:212, 221, 230`.
4. **`copyBundle` did not check `rel`.** It now refuses a `rel` that is not `filepath.IsLocal`. The walk never
   produces one, so this costs nothing. Alerts: `bundle.go:264, 287`.
5. **The issuance id was checked in only one place.** It names the directory
   `<issuance>/<id>/<state>.json`. `Prepare` checked it, but the exported `FileRecorder` did not. **Fix:** the
   id is checked on its own in `Prepare`, and only the checked value goes into paths. `FileRecorder.dir` checks
   it again, and the receipt file name comes from a fixed list of states. On the port the id comes from the
   caller (`issuance_id` in the plugin operation's config). Alerts: `broker.go:97, 116, 245`.
6. **`ConfineToRoot` now says outright that the relative path is local.** It refuses a `rel` that is not
   `filepath.IsLocal` before walking it, which states the `within` check in a form CodeQL recognises. Alert:
   `targets.go:226`.

### False positives with a working guard (restructured, not suppressed)

- **`local_path` transfers** (`transfer.go:35, 113, 121, 125, 128` twice, `129`). Every caller of the lane was
  already confined to `<adopt_root>/transfers` (B3, CERB-GAP-850). CodeQL could not see this: it does not
  recognise the guard, and it tracks taint through the config map as a whole rather than per key. **Change:**
  `executeSSH` takes the confined path as its own argument and never reads it back from the caller's config. The
  exemption for "a person at their own terminal" has been removed. That caller never reaches this lane, and no
  code built that principal.
- **`key_file` and `known_hosts_file`** (`api_backend.go:29`, `trust.go:42`). The key table refuses these fields
  from callers, so the values are server-side resource config. CodeQL saw them through the merged map.
  **Change:** `resolveSSHTarget` returns the resource's config on its own, and the connector connects with only
  that. A test checks that a caller's `key_file` or `known_hosts_file` is refused and that the connection uses
  the resource's key.

### By design (4 remain; to dismiss in code scanning as "won't fix", with this reason)

- **`api_backend.go:149` `go/command-injection` (the critical alert).** This is `ssh exec`. Running the caller's
  command on the configured host is the whole operation, so the value can't be sanitized. It is not an
  injection: Cerberus never builds a command out of the caller's input. The string is sent exactly as given, as
  the single SSH exec request, and the remote login shell interprets it, as `ssh host 'cmd'` does. The host
  comes only from the configured resource, and `status` and `stop` accept no command. The call is gated as
  exec: it needs acknowledgment, policy decides, and on production for agents it needs an approval bound to a
  plan that shows the command. That is the same as main's MCP `cerberus_ssh_exec`. The port's new reach is an
  API key with `cerberus.admin`, which plan D6 decided and the same gate covers. A test sends a command
  containing `;`, `$(...)`, `&&` and quotes, and checks that the transport receives exactly that one command.
- **`installer.go:122, 141, 172` (`plugin_dir`).** These alerts flow only through the CLI's installs and those of a
  caller holding `cerberus.approve` (since #139's grant model; before it, the console owner's), which keep main's ability to install from any directory the operator names. Every other caller
  is now held to the transfer root (item 2). For the owner and the CLI there is no root to check against: the
  directory is the operator's own choice, as on main. Accepting the install still needs the owner. CodeQL cannot
  tell the callers apart, because the branch that decides is on the principal.

## Tests

- `internal/admin/confine_test.go`:
  - `put`, `get`, `put_dir` and `get_dir` refuse a local path written as `../`, as an absolute path, as a climb
    inside a relative path, through a symlink out of the root, or as the bare symlink; none of them reaches the
    transport.
  - A path inside the root is resolved and passed on.
  - Neither a dry run, nor a plan, nor a key's call under an approve policy previews an outside tree or opens an
    approval.
  - A caller's `key_file` or `known_hosts_file` is refused.
  - An exec command is sent as given, and `status` and `stop` refuse a command.
  - A key's `plugin_dir` outside the root, through a symlink, or as a climb is refused and nothing is staged;
    the CLI and a key inside the root both reach the owner's approval.
- `internal/pluginhost/bundle_test.go`: `Discard` and `Commit` leave a development source named `.staging-*`
  alone, and `Commit` refuses an id or digest that climbs, an absolute digest, or a staging look-alike.
- `internal/credentialbroker/broker_test.go`: issuance ids written as `../`, absolute, nested or malformed are
  refused by `Prepare`, `Reserve` and `Record`, nothing is written outside the root, and an unknown receipt
  state is refused.
- The existing key-install tests now stage their bundle under the transfer root.
