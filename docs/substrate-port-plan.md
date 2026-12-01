# Substrate port plan: Cerberus

Status: **approved (revision 3, #73); revision 4 folds in the framework sign-off notes and the client tasks; revision 5 adds the digest-key check at D5 and the D1 review of auto-restart dev sessions (director rulings, 2026-11-15); revision 6 corrects the outpost entry: outbound client only, no inbound mount or `cerberus.outpost` scope; revision 7 adds slice 8b for the lanes slice 9's tool-parity survey found unowned; revision 8 adds the `cerberus-mcp` key at D6 and fixes the key names that set the audit channel; revision 9 keeps `hosts.yaml`, host history and `plugin-connectors.json` in place, adds the config-fragment merge at D5, and adds slices 7b and 7c; revision 10 stops old's daemon around `export-legacy` in the rollback and corrects the standby chain's digest key; revision 11 names old's database path and makes every live backup read-only; revision 12 (2026-11-30) replaces the approver rule of decision 0.1 with grant-based authority (the portfolio rule) and folds in the deltas collected in #136 (section 0.2).** It has been amended from two reviews of #73 and from the four inventories
under `docs/substrate-port/`. No port code merges before the program director approves this plan. Torque:
CW-20261112-0099 (wave 3). Follows `hollis-labs/substrate` `docs/adopting-substrate.md` (section 11 is the cutover)
and the shape of a finished port (`hollis-labs/station` `docs/cutover-plan.md`).

This repository is public. The plan therefore describes the operator host by role and keeps code-derived facts and
contracts only. **Live observations** (counts, unit and drop-in names, paths, ports, outside jobs) are in the Tesseract
workspace item `01M7DX516HNDA31YMYKJ1Q06NP` (`project/substrate-migration/workspace/cerberus`, key `cerberus-plan-live-facts`),
referred to below as **the live-facts item**. They are re-taken at rehearsal and in the window.

The inventories (`inventory-runtime.md`, `inventory-data.md`, `inventory-clients.md`, `inventory-gui.md`) carry the
code references. Where this plan and an inventory disagree, the plan is wrong and gets fixed.

Rule for the whole port: **code is a clean break, data is not.** Every record reaches the new build, verified.
Nothing is deleted. Anything left in place or archived is named here.

**The hard part is that Cerberus deploys and supervises everything, itself included.** The answer here (section 7)
has four parts:
- **Cerberus never deploys itself.** `fleet-install` places the new binary.
- **Old supervises new as an ordinary resource** until old is retired.
- **There is never more than one writer.** At the handoff, old enters a **standby mode**. In standby it does not
  write to its state; it serves the verbs that stop, start and inspect new, and records them in a separate chain.
- **Supervision of `os_service` workloads moves without restarting any of them.**

## 0. Decisions answered first

| Question (guide section 0) | Answer |
|---|---|
| Migrated data or fresh start? | **Migrated.** Live state has three parts: the workspace SQLite database `<XDG_DATA_HOME>/cerberus/workspaces/default/main.db` (`internal/config/layout.go`), the file tree under `~/.cerberus/`, and three OS keyring entries. Only the host-monitoring tables hold rows; the project, resource and schedule tables are empty (the live-facts item has the counts). |
| Variant | `app-host`. One process serves the API, the console, MCP over HTTP and the supervision loops. Today's daemon (unix socket) and console process (`cerberus web`) become one. |
| Identity | Cerberus's own (`identity` module), with the owner created offline. Machine callers hold API keys with scopes. |
| Routes | Every `/api/` route has a scope (section 4.3). There is no inbound outpost route: Cerberus is only an outbound client of the outpost protocol (`pkg/outpost`), as today. |
| Background work | Resource monitor, host monitor and janitor, approval-expiry sweeper, overview snapshot recorder, plugin supervision, MCP plugin tool sync, event export (off live). App code owns them; the stop order is in section 4.4. The scheduling core is wired but has never been started; it is ported and stays off until it is turned on separately. |
| UI | app-shell plus BOM-pinned kits; the app's nav goes in `ui/app.json`. Sign-in, sign-out, session-expired, keys and sessions use **kit-identity** (in the BOM). The approval page is app UI. |
| Pins, Substrate gaps, identity questions | Through @substrate-manager. This cell does not edit `bom/bom.yaml` or Substrate. `libs/mesh/eventbus` is pinned (substrate 035e0d33). `libs/security/webauthn` is not needed (decision 0.1: no passkeys). |
| Where the port lives | **This repository, long-lived branch `substrate-port`** (from `main` at `493a9f0`). Port PRs target it. Merges go through @substrate-manager. `main` stays the live app's source until phase F (section 10). |
| Live-app change needed | **Yes, one: the standby mode on `main` (section 7.1).** The director approves it with this plan. |
| Owner decision | **0.1: authority is grants; passkeys stay dropped** (revision 12, 2026-11-30; it supersedes the approver rule of the 2026-11-14 decision). |
| Changes in other apps | **Two socket clients must move to the new API before the handoff** (section 6). Their owners and scheduling are the director's. |

### 0.1 Decision: authority is grants; passkeys stay dropped (revision 12)

History: the 2026-11-14 decision 0.1 (Chrispian, through @archie) dropped passkey approvals for the port and made
the owner's console session the only approver (no key could hold `cerberus.approve`, MCP never approved). Its
approver rule was **superseded 2026-11-30 by the portfolio rule: apps do not hard-code security policy; authority is
grants.** Its passkey half stands.

**The rule (the product owner, portfolio-wide).** Any principal (a signed-in user, an API key, a token minted from
either, an MCP client) holding the right grant can do the action, on any surface: console, CLI, API or MCP. Several
owner and admin users are normal. Cerberus provides the mechanisms (scopes, settings, enforcement), defaults and
documented best practice; the operator decides the policy, foot-guns included.

- **Approving is a scope.** `cerberus.approve` is grantable like any other scope. Deciding an approval (approve or
  deny), revoking one and acknowledging a break glass need it, from any principal kind on any surface: the console's
  approvals page, `cerberus approvals approve|deny|revoke|ack-break-glass`, the API
  (`POST /api/approvals/{id}/decide|revoke|ack-break-glass`) and the MCP tool `cerberus_approval_decide`.
- **Owner operations** (brake lift, breaker reset, `secrets set`, audit prune and reanchor, policy apply, enforce
  and posture, plugin install, upgrade and review accept) keep their route scope (`cerberus.admin`). Their extra
  approval step is met directly by a caller that holds `cerberus.approve`, or else by an out-of-band approval that a
  holder of it decided (`409 approval_pending`, then the same call again with the approval id).
- **Self-approval is a setting:** `cerberus.approvals.allow_self_approval`, default `true`, so a single-owner install
  keeps working. "Self" is the same identity (the same user id, or the same API key id), never the same surface.
  With it off, an approve and an owner operation's approval step must come from another principal holding
  `cerberus.approve`. Deny and revoke are never restricted.
- **Multi-approver:** a policy approval with `approvers: N` stays pending until N distinct identities have approved
  (the requester is not counted when self-approval is off); one deny decides it denied.
- **Principal kind (human, agent) is a policy label.** It feeds policy matching and never decides authority.
- **Decisions are sealed and recorded.** An approve made now carries the marker `grant:` and a digest of the
  decider's identity, with a version 2 seal (an HMAC under the audit digest key that also covers the decider and the
  scope used). Version 1 `owner-session:` decisions made before revision 12 keep verifying and stay consumable.
- **Defaults are recommendations, not rules.** The owner role holds `*`; keys are minted with exactly the scopes
  asked for. The runbook (D6) recommends not granting `cerberus.approve` to agent keys unless the operator wants
  agents to approve.
- **Passkeys stay dropped** (the 2026-11-14 decision, after the adoption guide's section 5, item 8: strict-mode proofs
  are not part of a port, as Tachyon did). Data: the passkey registry (`approvals/passkeys/`) is **kept in place, not
  migrated, and unused**; the approvals chain (`approvals/events.jsonl`) is still migrated, because it is approval
  history. Code: `internal/presence`, the WebAuthn ceremony and the cool-down are not ported. No webauthn BOM pin.
- **What is weaker than old:** a console sign-in's password is its only factor, and any principal the operator
  grants `cerberus.approve` can approve. A per-app passkey (or Substrate strict-mode) path is a follow-up, filed with
  @substrate-manager.

### 0.2 Revision 12 deltas (collected in #136, folded in here)

These came out of the 2026-11-30 round and are marked "(rev 12)" where they land:
- **Section 5:** the import accepts the old `schema_migrations` sets {..8}, {..9} and {..10} with matching columns;
  host columns an old database lacks import as empty; `export-legacy` reports what it did not carry (`not_carried`).
- **Sections 3 and 4:** `cerberus.unit_path` sets the PATH new writes into the units it renders, so it no longer
  depends on new's own process PATH (otherwise new's first apply would rewrite and restart every workload unit).
- **Section 4.1 (the Host check):** the Host allowlist is adopted: a request whose `Host` is not allowed gets 403 `host_not_allowed`.
- **Phase B3:** runbook item O9 is decided (2026-11-30): B3 keeps the `ExecStart` pin and drops the `PATH` line.
- **Phase D7:** auto-restart sessions are already started by new's first monitor pass.

Also decided 2026-11-30 (not in #136): the client rows of section 6 and the backup job, console proxy and hadron key
items are deferred to CW-20261201-0008 (those apps are on hold, to be rebuilt); the rehearsal on a read-only copy of
the real data is done by the Cerberus agent during the migration (the owner's decision), not a phase A precondition.

## 1. What changes for the owner

- **One password, typed once**, at the offline `cerberus identity setup` in the window.
- **The CLI uses an API key.** It calls the loopback HTTP API with a key read from a 0600 file instead of the unix
  socket. The verbs, flags and output that skills and agents use stay the same.
- **Approving is a grant** (decision 0.1): whoever holds `cerberus.approve` approves, on the console, the CLI, the
  API or MCP. The owner holds it; whether any key does is the operator's choice. There is no passkey.
- **The console moves to `127.0.0.1:4786`.** The old console's default is 4783, and the old build's `mcp-http`
  default is 4785, so both are avoided. The console keeps its public hostname: the proxy is repointed to 4786 in the
  window, and the override carries that name in the allowed hosts with `identity.trusted_proxy: true`.
- **Restarts the owner will see:**
  - `os_service` units (Cerberus-written and native) are never restarted.
  - Plugin processes and running dev sessions live in the daemon's cgroup. They restart at phase B, at the handoff
    and at the re-home in F, each taking 30 s or less.

## 2. What runs today (by role)

| Thing | Today (code reference in `inventory-runtime.md`) |
|---|---|
| Daemon | User unit `com.hollis-labs.cerberus.service` written by `cerberus install`, running `cerberus daemon --foreground`, `Restart=always`, default `KillMode=control-group`. Unix socket `~/.cerberus/cerberus.sock`, `daemon.lock`, pid file. Its cgroup holds the plugin processes and the dev-session trees. |
| Console | A separate `cerberus web` process on loopback, from a copy of the same binary under another name. |
| Workloads | `os_service` resources (own units, `Restart=always`, independent of the daemon), native units tracked as resources, `dev_session` resources (children of the daemon), unsupervised handles (ssh, docker). Definitions come from `registry.yaml` plus `config.yaml`. |
| Self-deploy | By hand: `mv` the new binary over the installed path, then restart the unit from outside. Kept `.prev-<date>-<sha>` copies are the rollback. The self-guard refuses a deploy over the daemon's own socket. |
| Outside jobs that read Cerberus state | An outside backup job reads Cerberus state, and its path list must follow the new layout. A token renewal job writes into `events-tokens/`. Details are in the live-facts item. |

## 3. Target layout

```
cmd/cerberus/            main.go, substrate.yaml, substrate_wiring.go (generated, committed)
internal/settings/       decodes the cerberus: block; refuses bad values naming the key
internal/datadir/        CERBERUS_DATA_DIR (default ~/.local/share/cerberus-substrate), AfterConfig hook
internal/legacyimport/   migrate-from, export-legacy, verify
internal/supervise/      monitor, mode (observe|supervise), pause state, self identity
internal/connector/      local (systemd, launchd, artifact, dev session), ssh, docker
internal/registry/       descriptors (cerberus-project/v1, unchanged), registry index
internal/admin/          external connector service: dry-run, ack, redaction, generated tools
internal/approval/, audit/, policy/, egress/, redact/, brake/
internal/hosts/, scheduling/, outpost/, eventexport/, credentialbroker/, pluginhost/
internal/api/            HTTP handlers; every route has a scope; the legacy-route set (section 6)
internal/mcp/            typed tools; names unchanged
internal/webui/          embeds all:dist (dist/.gitkeep kept)
pkg/                     connector, plugin, resource, secret, outpost: public contracts, unchanged
web/, ui/app.json        the console on app-shell
```

**Two roots.**
- **The data dir** `~/.local/share/cerberus-substrate/` (0700) holds what new owns and writes:
  - SQLite (host monitoring, pause state, applied digests, credential-issuance receipts);
  - the hash-chained logs (audit, approvals, host history), kept as JSONL in their current format;
  - state snapshots;
  - the signing key.
- **The adopted root** `~/.cerberus` (config key `cerberus.adopt_root`) holds what new reads and writes **in place**,
  because live units, other tools or recorded absolute paths point into it:
  - `apps/`, the install root of the live units;
  - `plugins/`, `plugin-data/`, `plugin-cache/`, `plugin-connectors.json` (bundle digest paths are recorded);
  - `outpost-tokens/` (named by absolute path in `hosts.yaml`);
  - `events-tokens/` (written by the renewal job);
  - `secrets/` and `credential-issuance/secrets/issued/`;
  - `transfers/`;
  - `registry.yaml`, the descriptor index. tether sysop reads it directly (`inventory-clients.md`), so it stays in the same
    path and format.

  New never reads `~/.cerberus/paused*`, `standby`, `standby.d/`, `pids/`, `locks/`, `daemon.lock` or the socket (a test asserts
  this).

Config: the operator override is `~/.config/cerberus/substrate.yaml` (`SUBSTRATE_CONFIG`).

## 4. Module mapping

### 4.1 Substrate replaces (deleted from the app)

| Old | New |
|---|---|
| global config load, env reads, `CERBERUS_DB_PATH`/`CERBERUS_WORKSPACE` | `config` module + `internal/settings`; env table in `docs/conversion-notes.md` |
| ad hoc logging, unrotated `cerberus.log` | `logging` |
| socket server, `cerberus web` server, host check | `httphost` on loopback, Host check, `Stopping(r)` for streams |
| `internal/store/sqlite` | `database` module, goose set, `Reader()`/`WriteTx` discipline |
| web login keys and sessions | `identity` + `auth` (`enforce`) |
| `internal/mcp` transport | `mcp` module: HTTP `/mcp`; stdio with `LocalTrust` and narrowed `LocalScopes` |
| CLI root | `cli` module root; the app adds its verbs |
| `daemon.lock`, pid file, stray sweep, `procident` | unit plus the database open lock (`<db>.open.lock`, substrate #18); supervision identifies itself by unit (4.2). The lock guards one database file only; "one writer across old and new" rests on the standby mode (7.1), not on it. |

`pluginhost`, `scheduler`, `secrets`, `policy`, `events`: each is evaluated in its slice. The rule: **a published
contract does not change to fit a module.** Today the plugin contract and the keyring service and account names
are published contracts. If a module cannot carry one, the app keeps its own code and the gap is filed in project
Substrate through @substrate-manager. `modules/pluginhost` is changing for the Outpost port (CW-20261114-0100, -0101,
-0102: config-driven inventory, optional plugins with per-plugin health, a 503 gate, a health monitor). Slice 7 reads
those first and tells @substrate-manager where Cerberus's plugin contract conflicts, so the framework changes once.

### 4.2 Stays app code (moved, tests ported)

The supervision lane, the local connector, the unit renderer, the ssh and docker connectors, the admin lane,
registry, approvals (the grant approver, `cerberus.approve`), audit, policy, egress, brakes, hosts and probes, scheduling core, outpost
controller, event export, credential broker, plugin host semantics.

Hard requirements carried into the slices:
- **Unit renderer parity.** For every live descriptor, the new renderer writes a unit byte-identical to the file on
  disk. The fixtures are taken from the host at rehearsal, kept out of the repository, and the test reads them from
  a path given by an environment variable. Otherwise the first apply after cutover restarts workloads.
- **Self identity.** New knows which resource it is from config (`cerberus.self_resource_id`), checked at start
  against its own systemd unit (`/proc/self/cgroup`). It refuses deploy, apply, sync, reload, stop or remove on
  that resource through its own API. A test covers the Linux case.
- **Hash-chained log formats unchanged.** Audit and approvals records are written in the existing format, continuing
  the existing chain, so old can verify across them (rollback, section 8).
- **Mode.** `observe` reads descriptors, unit states and resource status and serves reads. It starts no plugin, no
  host probe, no sweeper, no scheduler and no export, and refuses every mutation with an error naming observe mode.
  `supervise` is the full app.

### 4.3 Scopes

| Scope | Covers |
|---|---|
| `cerberus.read` | reads |
| `cerberus.operate` | start, stop, reload, apply, deploy |
| `cerberus.admin` | connector writes, plugins, hosts, policy |
| `cerberus.use` | what Substrate identity's admin and member roles grant; Cerberus treats it as `cerberus.operate` |
| `cerberus.approve` | deciding approvals and meeting an owner operation's approval step: any principal granted it, on any surface (decision 0.1) |
| `public` | `/healthz` |

MCP stdio (`cerberus mcp`) runs with `LocalTrust: true` and local scopes that only let a tool call through: every call
goes to the serving Cerberus with the `cerberus-mcp` key, and that key's own scopes decide, `cerberus.approve`
included (rev 12). Tests assert that every route has a scope and that approve is reached only with the scope.

This means every process of the owner's OS user holds `cerberus.admin` over stdio. That is **parity with today's
socket**, which trusts any process of that user. The safety property is unchanged: admin-lane writes that policy
gates still stop at the approval gate. A test asserts that a local-trust principal with `cerberus.admin` cannot
complete a gated write without an approval.

### 4.4 Stop order

1. Stop accepting HTTP.
2. Stop the scheduler (if on).
3. Stop the host monitor and janitor, the sweeper, the snapshot recorder and event export, flushing each.
4. Stop the resource monitor. It never stops an `os_service` workload on exit.
5. Stop plugin processes.
6. Stop the modules.

This is proved with a real process and SIGTERM.

## 5. Data migration

`cerberus migrate-from --old-home <snapshot-of-~/.cerberus> --old-db <backup-of-main.db>`:
- writes the data dir in one run and refuses a non-empty target;
- reads only the snapshot and the backup, never the live tree;
- prints a report: per store, source sha256 (logical state for `main.db`), record counts before and after,
  digests, chain verification, and `source_unchanged: true`.

The snapshot is taken with old in standby (D3). `main.db` (old's workspace database, `<XDG_DATA_HOME>/cerberus/workspaces/default/main.db`, not under `~/.cerberus`) is copied only through a read-only URI, `sqlite3 'file:<absolute path>?mode=ro' ".backup <copy>"`, after `test -f` shows the file exists. A plain path would create an empty file if it were wrong (it is in
WAL mode), never `cp`.

Treatments, using the vocabulary of `inventory-data.md`. Every row of that inventory falls into one of these lines.

| Store | Treatment | Verified by |
|---|---|---|
| `main.db`: `host_samples`, `host_status`, `host_sample_rollups`, `host_rollup_state`, `host_events` (+ the `sqlite_sequence` value) | **transform** into the new schema, every row, ids kept | `integrity_check`; per-table counts; `EXCEPT` both ways 0 on the copy |
| `main.db`: `projects`, `resources`, every `cerberus_schedule_*` and `gosched_*` table | **assert 0 rows**, then regenerate. If any has rows on the day, the window stops: it becomes a transform first. | counts printed |
| `main.db`: `schema_migrations` | regenerate (goose); the import accepts the old version sets {..8}, {..9} and {..10} (rev 12; {1,2,3,5,6,7,8} and its extensions by 9 and 10) with matching columns and refuses any other; host columns an old database lacks import as empty | report |
| `audit/*.jsonl` + `audit/.digest_key` (secret, 0600) | **copy** byte for byte into the data dir; new continues the chain from its head in the same format | `audit verify` on the copy before and after; sha256 of the key |
| keyring `cerberus-audit-anchor` (account = audit dir path) | **transform**: write the same head under the new dir's path; the old entry stays | `audit verify` against both anchors |
| `approvals/events.jsonl` | **copy** byte for byte; new continues the chain | chain verify; line count |
| `approvals/passkeys/keys.json`, `key-counters.json` | **in place, not migrated, unused** (decision 0.1); archived with the old tree at F | listed in the report |
| `hosts.history.jsonl` (+ rotations) | **in place** (adopted root); new appends in the same format; excluded from the D3 manifest | line count; old reads it |
| `state/hosts.json`, `state/overview_snapshots.json` | **copy** | sha256 |
| `runtime/applied.json` | **transform** into SQLite, digest for digest | per-resource digest equal; observe mode reports no resource as changed |
| `paused`, `paused.<id>` | **transform** into pause state (operator intent) | set equal |
| `credential-issuance/<id>/*.json` | **transform** (receipts). A reservation dir with no receipt (reserved, then crashed) is reported as `reservations_without_receipt` and left in place | counts |
| `policy/` (`applied.yaml`, `applied.sha256`, `posture.yaml`, `enforcement.yaml`, `providers/*`) | **copy** into the config dir; `applied.sha256` is checked against `applied.yaml` before and after | sha256; `policy show` equal on both |
| `config.yaml`, `events.yaml`, `connector-config.yaml` | **transform** to config keys (table in conversion-notes; unknown key = error). Event export stays off. | `cerberus config` reviewed against the old values |
| `registry.yaml` | **in place** (adopted root, same v1 format); the descriptors it lists stay in place too (they belong to their apps). Excluded from the D3 manifest: rollback keeps any registration new made, because old reads the same format. Register from one build at a time during the transition, since concurrent registers can lose one. | entry and resource counts equal (observe mode); a compat test that old's `LoadIndex` reads a file new wrote |
| `hosts.yaml` | **in place** (adopted root, same format; new's editor is byte-compatible with old's, slice 8b); `token_file` paths unchanged; excluded from the D3 manifest | `hosts list` equal; old reads it |
| `connector-secrets.yaml` (secret refs) | **copy** at 0600 | sha256 |
| keyring `cerberus` service: connector and plugin credentials, `cerberus-oauth/issuer-ed25519` | **in place**: same service and account names (a contract) | one credentialed health op succeeds |
| the adopted root (section 3) | **in place**. Exactly one daemon runs plugins at any time. | plugins load with the same digests |
| `pids/<id>.{pid,meta}` | not copied. The dev sessions old was running are listed by standby (7.1) and started under new at D7. | session status after D7 |
| `standby.d/` (old's standby chain and session list, 7.1) | **not copied at D**. It is old's own record of the window. At F it is archived beside the old tree, and new imports it read-only as a sidecar log. | chain verify at F |
| `brakes/`, `oauth/tokens.jsonl`, `events/`, `alerts/` | absent live; the window re-checks. **copy** if present (`oauth/` and `alerts/` are carried inert to `data/oauth`, `data/alerts`). | listed in the report |
| `web/login-*.key` | not migrated: replaced by identity sessions | — |
| `cerberus.log`, `logs/`, `backups/`, `*.bak*`, operator runbook directories under `<XDG_DATA_HOME>/cerberus/` (names in the live-facts item), the 0-byte `cerberus.db` | **archive**: left where they are and never deleted; the owner decides | listed in the report |
| `<XDG_STATE_HOME>/cerberus/` (backup passphrases, database passwords) | **in place**; not Cerberus state, but must never be lost | listed |
| socket, `cerberus.pid`, `daemon.lock`, `locks/`, `*.lock` | runtime; not migrated | — |

**The D3 manifest** records:
- for each old file that `export-legacy` could touch, its sha256;
- for `main.db`, **logical state, not bytes**: per table, the row count, the maximum of its primary-key time column
  (`ts` or `bucket_ts`; `watermark` for `host_rollup_state`, `last_attempt` for `host_status`; three host tables are `WITHOUT ROWID`, so there is no `rowid`) and a digest of the ordered
  `.dump` of the five host tables. A WAL checkpoint or a restart of old changes the bytes without a logical write.

Excluded from the manifest: `standby.d/` (the standby chain and the session list), `registry.yaml`, `hosts.yaml`,
`hosts.history.jsonl*` and `plugin-connectors.json` (in place; rollback keeps new's edits, which old reads in the
same format), and the
`cerberus-substrate` unit file, which old's allowed verbs may rewrite.

`migrate-from` also reports:
- pause targets that name no resource (today two are test debris; the owner decides, and they are not carried
  silently);
- a `config.yaml` that still lists `resources:` or `projects:` (it must be empty, as it is live).

**Rehearsal (cell, scratch directory, never the live tree).**
1. Take a read-only `.backup` of `<XDG_DATA_HOME>/cerberus/workspaces/default/main.db` (as above: `test -f`, then `file:...?mode=ro`), a `cp -a` of `~/.cerberus`, and a sha256 manifest of both live roots before and after the rehearsal to prove nothing was written (old running normally; the rehearsal does not need
   standby).
2. Point `HOME`, `XDG_*` and `CERBERUS_DATA_DIR` at the scratch directory. Use a scratch keyring (`dbus-run-session`
   with its own gnome-keyring), because the anchor lives in the keyring.
3. Run `migrate-from` three times. Record counts, digests, both chain checks and timing.
4. Start new in `observe` mode on the copy with a fake supervisor backend. It must list the same resources and pause
   set as the copy, and no "changed" resource.
5. Approve one gated plan from the owner's identity session on the copy; refused for a key that does not hold
   `cerberus.approve`.
6. Run `export-legacy` back onto a second copy, then run the old binary's `audit verify` there.
7. Run old with the slice 0 build on a third copy: standby entry, the allowed verbs, exit. The main chain, its anchor
   and the manifest-logical state of `main.db` must be unchanged.

**Reverse path (rollback).** `cerberus export-legacy --since <handoff>`:
- refuses unless every file in the D3 manifest still matches (sha256 for files, logical state for `main.db`). It
  fails closed and reports the first mismatch.
- appends the audit and approvals records written after the handoff to the old files (the same format and chain,
  continuing from the head the snapshot recorded) and moves the anchor back;
- copies host history, the pause set, applied digests and host-monitor rows newer than the snapshot back into
  `main.db` and the old files;
- leaves the new data dir intact.

Class B (section 5.1) stays on SQLite through D, E and F; it moves to Postgres only after acceptance. So, until then,
`export-legacy` reads B rows from new's SQLite file, like A. A rollback run after B has moved (the "after F" row in
section 8) reads B through the same named database handle that the running instance uses.
If Postgres is down then, it completes the A and file steps, records the B step as pending and refuses to report
success, and `export-legacy --since <handoff> --only telemetry` finishes it once Postgres is back. Old runs
without those rows meanwhile, because they are history and supervision does not read them. No B row is dropped.

### 5.1 Database dialects and table classes (Postgres direction, 2026-11-14)

The port is **dialect-ready, and the cutover stays on SQLite.** The Postgres switch for any table class is a
separate, reversible step taken after new is accepted (end of E). It is not part of phases B to F.

**Dialect-ready means:**
- every store access goes through `database.From(app)`;
- one goose migration set per dialect (`migrations/sqlite`, `migrations/postgres`), with SQL through
  `Dialect().Rebind`;
- CI runs the store tests on SQLite and on Postgres (`SUBSTRATE_TEST_POSTGRES_DSN`, the cell's scratch database
  when it exists). Slice 2 carries this, and every later slice that adds a table keeps both green.

**Table classes.**

| Class | Tables / stores | Where | Why |
|---|---|---|---|
| **A**: local SQLite, always boots | pause state; applied digests; credential-issuance receipts; identity (owner, keys, sessions); standby state. Files: config, policy, `registry.yaml` and descriptors, `hosts.yaml` | SQLite in the data dir, always | Supervision needs these to run, and Cerberus supervises the shared Postgres itself (a docker resource). Cerberus must boot and act when Postgres is down. |
| **B**: events, logs, telemetry (Postgres first) | `host_samples`, `host_sample_rollups`, `host_rollup_state`, `host_events`, `host_status`; the scheduler's run logs (`cerberus_schedule_logs`, `_outcomes`, `_episodes`, `_observations`, `_outbox`; empty) | SQLite at cutover; Postgres after acceptance | Telemetry and history; losing them for a while does not stop supervision. `host_rollup_state` moves with the rollups so watermarks stay consistent. |
| **C**: domain data (Postgres later) | schedule definitions and runs (`cerberus_schedule_desired`, `_registrations`, `_creates`, `_generations`, `_manual`, `_receipts`, `gosched_*`; empty, scheduler off) | SQLite until the scheduler is turned on and a later step moves it | Domain state with no data today. |
| (files) | audit and approvals chains, host history, overview snapshots | JSONL files in the data dir, as today | Hash-chained formats are a contract (section 4.2). Moving them to a database is a separate decision. |

**When Postgres is down**, with B or C on Postgres:
- new still boots on its A store;
- `/healthz` reports `database unavailable` for the affected class;
- the console shows a banner;
- C endpoints answer 503 (`database_unavailable`) and their writes are refused;
- B producers (host probes) batch in memory with a bound, drop the oldest when full, and expose the drop counter in
  health, so the gap is visible.

There is **no durable write spool**. **A writes are never refused**: supervision, pause, start, stop, approvals and
credential issuance keep working, because Cerberus is what restarts Postgres. No control-plane path (supervision,
approvals, credential issuance, standby) ever waits on a Postgres call. A data is never kept in the shared cluster that
Cerberus supervises. (Confirmed by the Postgres coordinator, 2026-11-14.)

**Two stores.** A stays on the default `database` store. B uses a named store, `database.Named(app, "data")`, with
`required: false`, `schema_mode: verify` (migrations run from a deploy step, not by the app), the `database.Gate`
middleware for the 503, and `database.Statuses` for the banner. This is hollis-labs/substrate PR #44
(CW-20261114-0151), not yet merged or pinned. Until it lands, the B store code sits behind a small interface, served
by the default store, so the later switch is one wiring change. The cutover itself is all-SQLite.

## 6. Clients

From `inventory-clients.md` (by role). What changes for each:

| Caller | Interface | Change |
|---|---|---|
| Agents and skills (`deploy`, `service-start`, `service-stop`, ad hoc) | `cerberus` CLI on `PATH` | The verbs, flags and output they use stay the same; the CLI reads its key file. At D8 the CLI on `PATH` becomes new. |
| Long-lived `cerberus mcp` stdio children and the Tether gateway's cerberus entries | stdio MCP, `cerberus_*` tool names | Tool names and shapes stay the same. Children started before D8 dial old's socket; in standby, old refuses writes with an error naming the new CLI, and marks reads `standby: true`. **D9 restarts the gateway's entries**; harnesses respawn the rest. The MCP server id stays `cerberus`: renaming it disables the gateway's authority gate for it. |
| **tachyon** (machine sync, cerbcontrol) | old socket API through its Cerberus address setting: `/health`, `/resources`, `/hosts`, verb POSTs | **Named change, owned by tachyon's team (CW-20261114-0144)**: set its Cerberus address to new's HTTP URL and its token file to a key from D6. New serves the **legacy-route set** (these paths and shapes, under scope) on its HTTP API, so the change is configuration only. It must be ready before D and is applied at D9. |
| **tether sysop** | old socket at a hard-coded path, `POST /resources/{id}/{action}` | **Named change, owned by @photon-tether (CW-20261114-0145)**: a code change to take a configurable address and token, pointed at new's HTTP API (legacy-route set). It must be merged and deployable before D and is applied at D9. |
| Browser | console | New port 4786; sign-in through identity (kit-identity); approvals by any principal holding `cerberus.approve`; the proxy entry is repointed in D9 and the public hostname is kept. |
| Outposts | outpost protocol, outbound only (`POST <outpost>/api/plugins/cerberus/execute`); bearer token files named in `hosts.yaml`, in the adopted root | Unchanged. New calls outposts exactly as old does, with the token files read in place. The `cerberus-outpost` plugin binary and plugin id are unchanged. |
| Hadron (`cerberus_op`) and other API or MCP machine callers in the inventory | MCP / API | Each gets an API key with its scopes in D6. |
| `cerberus-plugins` and third-party plugins | `pkg/plugin`, `plugin.yaml`, capabilities | Unchanged (contract). |
| Go importers of `github.com/hollis-labs/cerberus/pkg/...` | module path | Unchanged (contract). |
| Every repo's `*.cerberus.yaml` | `cerberus-project/v1` | Unchanged (contract). |
| `fleet-install` | drop-ins in Cerberus-written units | Unchanged; renderer parity keeps them valid. |
| The outside backup job | reads Cerberus state (list in the live-facts item) | Its path list gains the new data and config dirs (D, by its owner). The old paths stay until F. |
| The events token renewal job | writes `events-tokens/` | Unchanged (adopted root). Export stays off; turning it on later is a separate change with Tether's owner. |
| Processes old spawns that call `cerberus` through `PATH` | CLI | Old's unit `PATH` is pinned in phase B to put the legacy binary first. |

**What tachyon and tether sysop see during the shadow and soak** if their change is not applied: before D2 nothing
changes. From D2 until their change, writes are refused with the standby error and reads return old's frozen state,
marked `standby: true`. **The window does not start until both changes are ready**, so this gap is minutes, between
D2 and D9.

**Contracts with other apps.** The legacy-route set is a contract new keeps. Its list is derived from the two
callers' code in slice 4. No other contract changes. Changing any would need the director.

## 7. Cutover: self-deploy sequencing

Old means the running build, new the port. Phases are separate decisions. Phases B, D and F change the live host
and are run by the director with the owner, never by this cell. The exact commands and expected outputs are in
`cutover-runbook.md` (slice 12); host-specific paths and counts come from the live-facts item.

**Ordering.** Tachyon cuts over first, through old. Cerberus's phase D starts only when all of these hold:
- Tachyon is accepted;
- tachyon's and tether sysop's client changes are ready (section 6);
- no other app cutover or Cerberus-driven deploy runs from D until new is accepted at the end of E.

**Paths.**
- `$LEGACY`: `~/.local/libexec/cerberus-legacy/<sha256-prefix>/cerberus`, the pinned old binary (phase B).
- `$NEW`: the `fleet-install` link for new.

**Every "through old" command uses `$LEGACY` explicitly**, never `cerberus` on `PATH`, because from D8 onwards that
is new.

### 7.1 The standby mode (a live-app change on `main`, slice 0)

When the flag file `~/.cerberus/standby` exists, at start or when it appears (polled each second), old does the
following.

On entry:
- **stops plugin processes** and does not start them;
- **stops the loops**: host monitor and janitor, approval-expiry sweeper, snapshot recorder, resource monitor, event
  export;
- **stops every running `dev_session`** without writing `paused.<id>`. It records their ids in
  `~/.cerberus/standby.d/sessions.json`, outside the pause set. The file is written once, at the first entry; a later
  entry while it exists leaves it unchanged, so a restart of old in standby cannot shrink the list.

While in standby:
- **The socket** refuses every request except reads and `resource status|apply|stop|reload` on the one resource
  named in the flag file. The old CLI starts a stopped resource with `apply --ack` and stops one with `stop --ack`; both verbs
  refuse without `--ack`. The refusal is guidance naming the
  new CLI. Reads carry `standby: true`, and reads that audit today (hosts, components, portfolio health) write to the
  standby chain, never the main one.
- **The allowed verbs on the flagged resource** do not write `paused.<id>` or `runtime/applied.json`. They need no
  approval: policy is asserted to gate nothing on that resource, with a test.
- **Audit records for those verbs** go to a **separate chain**, `~/.cerberus/standby.d/audit/YYYY-MM.jsonl`, with
  its own genesis, not the main chain. As built on `main` (slice 0), the standby chain has its **own** digest key
  (`standby.d/audit/.digest_key`) and is not anchored. The F2 sidecar import verifies its hash chain and reports, per
  record, which key its argument digest matches (the standby key or the main key); it accepts either and refuses
  neither. The live code stays as it is (director, 2026-11-15). Nothing else under `~/.cerberus` or in `main.db` is
  written: the main audit chain, its anchor and `approvals/events.jsonl` stay byte-identical.
- **Approvals after a rollback.** Approvals that new decided (its grant proof) are not honoured by old (old
  expects its passkey proof). An operation approved under new must be re-approved under old. This fails closed.

Removing the flag returns old to normal: loops and plugins start again, and the sessions in `sessions.json` are
started again.

Tests in slice 0:
- each loop stops and restarts;
- plugins stop;
- dev sessions stop and are listed, with no pause flag written;
- the allowed set is exact (table-driven over every socket route);
- the main chain file, its anchor (fake keyring) and `main.db`'s logical state are unchanged across entry, a
  stop/start/reload of the flagged resource and exit.

### 7.2 Phases

**A. Prepare (cell, no host change).**
- CI builds new on `substrate-port`.
- The section 5 rehearsal passes, including step 7, on representative state in a lab. (rev 12: the rehearsal on a
  read-only copy of the real data is done by the Cerberus agent during the migration, the owner's decision; it is not
  a phase A precondition.)
- The renderer parity fixtures pass.
- Slice 0 is merged to `main` through @substrate-manager.
- The runbook exists.
- The section 6 client changes are ready (director, with their cells). (rev 12: deferred to CW-20261201-0008.)

**B. Pin old and give it standby (director).** Old restarts once. Plugins and dev sessions restart; no unit does.
1. Copy the running CLI and console binaries byte for byte as rollback copies, with sha256.
2. Build the slice 0 release from `main` and place it at `$LEGACY` (and the console binary beside it).
3. Add a drop-in to old's daemon and console units with:
   - `ExecStart=` on `$LEGACY`.

   No `Environment=PATH=` line (rev 12, runbook O9 decided 2026-11-30): it would change old's own unit renders, so a
   workload apply by old between B and D7 would restart that workload.
4. `systemctl --user daemon-reload` and restart both.
5. Check: `$LEGACY daemon status` (origin systemd, no standby), `$LEGACY resource list` equal to before, plugins
   loaded, dev sessions back within 30 s.

**Rollback:** remove the drop-ins and restart; old runs the untouched installed binary again.

**C. Shadow (director; no pause).**
1. Register a descriptor in old's registry for the resource `cerberus-substrate`, project `cerberus`:
   - `os_service`, systemd user;
   - **no build strategy and not `run_from: artifact`**: `command: [$NEW, serve]`;
   - env `SUBSTRATE_CONFIG`, `CERBERUS_DATA_DIR`;
   - health `/healthz` on 4786.

   `fleet-install` alone places and links the binary (dry run first). Old never builds or deploys this resource; it
   only applies, starts, stops and reports on it.
2. New starts with an empty data dir in `mode: observe`, `cerberus.self_resource_id: cerberus-substrate`.

Soak for at least 24 h. Checks:
- new's resource list and statuses equal old's (diffed);
- renderer parity against the live unit files;
- nothing under `~/.cerberus` or in `main.db` written by new (mtime and inode check);
- no plugin process with new as its parent.

**D. Handoff window (director with owner; a write pause of minutes).**
From D2 to D9, nobody runs the `cerberus` CLI against old except the `$LEGACY` verbs this section lists.

1. Announce a freeze on Cerberus mutations. Re-check:
   - the schedule, project and resource tables are still empty;
   - which of `brakes/`, `oauth/` and `events/` exist.

   **Director step:** list the dev sessions that are down, unpaused and `auto_restart`. They will not be in `sessions.json`,
   which records only running sessions. New's first monitor pass at D7 starts them, as old does on any restart (parity).
   The director reviews the list and pauses, with the old CLI, anything that must stay down, asking the owner only if
   one looks like the owner's own. The pause is migrated with the rest of the pause set. After D3, the runbook re-derives the same
   list from the snapshot and compares it with the D1 list; a difference stops the window.

   Any surprise stops the window.
2. Stop the old console unit. `echo cerberus-substrate > ~/.cerberus/standby`. Wait until `$LEGACY daemon status`
   reports standby, plugins stopped and the sessions listed.
3. **Snapshot.**
   - `test -f <XDG_DATA_HOME>/cerberus/workspaces/default/main.db`, then `sqlite3 'file:<that absolute path>?mode=ro' ".backup <dir>/main.db"`, then `integrity_check` on the copy.
   - `cp -a ~/.cerberus <dir>/cerberus-home`, excluding the adopted root's directories and `standby.d/`.
   - Write the D3 manifest (section 5).
   - All of it goes into a private 0700 directory.
4. `$LEGACY resource stop cerberus-substrate --ack` (recorded in the standby chain only). Move new's observe-mode data dir
   aside.
5. `$NEW migrate-from --old-home <dir>/cerberus-home --old-db <dir>/main.db`. It refuses a non-empty data dir and any
   existing destination (the config dir's `policy/` and `connector-secrets.yaml`, the new anchor account). Read the
   report. Merge `data/migration/config-fragment.yaml` (old `config.yaml`, `events.yaml`, `connector-config.yaml`
   mapped to config keys) into the override file, and confirm `web.public_url` against the override's public name.
   It copies
   `audit/.digest_key` into new's data dir with the audit chain (section 5). **Before the first supervise start**,
   check that the sha256 of the key in new's data dir equals the snapshot's. Applied digests are keyed with it; a
   fresh key would make every resource look changed. As a backstop, `migrate-from` records a fingerprint of
   the migrated key beside the applied digests, and new refuses supervise mode when migrated applied digests exist
   but its key's fingerprint differs (slice 5, tested with a fresh key next to migrated digests).
6. Offline identity (the CLI uses identity's Go API; list, revoke and owner-exists come from CW-20261114-0131 /
   substrate #34; the app never reads identity's tables):
   - The owner runs `$NEW identity setup --username <owner>` at a terminal.
   - Then create keys with `--out` (0600):
     - `cerberus-cli` (read, operate, admin), the key file the CLI on `PATH` reads;
     - `cerberus-mcp` (read, operate, admin) to `~/.config/cerberus/mcp.key` (`cerberus.mcp_key_file`), the key the
       `cerberus mcp` stdio forwarder uses;
     - one for tachyon (read, operate, admin) and one for tether sysop (read, operate), as `legacy-routes.md` sets;
     - `hadron`, and one per other machine caller in section 6.

     The key **name** sets the audit channel: `cerberus-cli` records as `cli`, `cerberus-mcp` as `mcp_stdio`, and any
     other name as `api`. Use these names exactly. Scopes are the operator's choice (decision 0.1); the runbook
     recommends leaving `cerberus.approve` off agent keys unless the operator wants agents to approve.
7. Hand over.
   - Set `mode: supervise` in the override file, then `$LEGACY resource apply cerberus-substrate --ack` (the old CLI has no `start`) and
     `$LEGACY resource status cerberus-substrate`.
   - New loads the plugins and starts the host monitor.
   - New's first monitor pass, as it starts, starts the down, unpaused `auto_restart` sessions reviewed at D1, and any
     session in `sessions.json` that is also `auto_restart`, as old would.
   - `$NEW resource apply <id> --ack` for the ids in `~/.cerberus/standby.d/sessions.json` that are not running by
     then (an apply of a running session answers `already running` and changes nothing). The step then checks the
     state: after one monitor interval every listed session, and every D1 session left unpaused, is running
     (rehearsal finding, 2026-11-30).
8. Point the CLI on `PATH` at `$NEW` (atomic rename). Old is unaffected: it runs from `$LEGACY`.
9. Apply the tachyon (CW-20261114-0144) and tether sysop (CW-20261114-0145) changes, the proxy entry and the backup
   job's path list. The override already carries the public name in the allowed hosts and `identity.trusted_proxy:
   true`. The owner reloads the Tether hub, because restarting the gateway's cerberus entries can leave a hub-facing
   origin marked failed with no retry. Run the section 9 checks. Then lift the freeze.

Old stays running in standby. It owns the `cerberus-substrate` unit and can stop, start or roll back new. Its only
writes go to the standby chain.

**E. Soak (at least 7 days).** New supervises. Daily checks:
- both audit chains verify;
- the old main chain and `main.db`'s logical state still match the D3 manifest;
- pause state is as expected;
- no unexpected restarts (`ActiveEnterTimestamp` of every workload unit unchanged, excluding `cerberus-substrate`
  itself and any unit the owner restarted);
- host monitoring rows grow on new only.

**F. Retire old and re-home new (director).**
1. Stop and disable old's daemon and console units (unit files and `$LEGACY` kept).
2. Archive `~/.cerberus/standby.d/` beside the old tree; new imports its chain read-only as a sidecar log.
3. Re-home new on the canonical unit `com.hollis-labs.cerberus.service`: a `fleet-install` drop-in with `ExecStart` on
   `$NEW`, `cerberus.self_resource_id` set to the daemon. Remove the transitional `cerberus-substrate` unit and its
   descriptor.

   This restarts new only; its plugins and dev sessions come back within 30 s. From here on, **Cerberus is upgraded
   by `fleet-install`, never by itself**, and the self-guard stays.
4. Merge `substrate-port` into `main` (director, through @substrate-manager).

`~/.cerberus` stays as the adopted root. Moving its directories out is follow-up work, one unit at a time.

## 8. Rollback

| From | Rollback |
|---|---|
| B | Remove old's drop-ins and restart: back on the untouched installed binary. |
| C | `$LEGACY resource stop cerberus-substrate --ack`, remove the descriptor; move new's data dir aside. |
| D, before step 7 | `rm ~/.cerberus/standby` (old restarts its loops, plugins and the listed sessions); start the old console. Old's state is as at D2. |
| D step 7 to the end of E | 0. Check that the old binary parses each in-place file new may have edited: `$LEGACY host list` (`hosts.yaml`) and `$LEGACY host history <name>` for each host new edited (`hosts.history.jsonl*`); these two read their files. `plugin-connectors.json` is held in old's memory from before D, so no `$LEGACY` socket verb parses it: `$NEW export-legacy --check-legacy-files` (slice 10b) compares it to the D3 copy and, if it changed, parses it with old's decoder (`readPluginConnectorState` from `internal/cerbapi/plugin_connector_state.go`) outside any daemon. Any parse error stops the rollback for a decision. 1. `$LEGACY resource stop cerberus-substrate --ack` (new stops its plugins and dev sessions; the standby chain records the stop). 2. Stop old's daemon unit. Workloads keep running: every resource unit is independent of the daemon. Old's daemon loads the approvals chain, `applied.json` and the overview state once at start, so it must not outlive the export. 3. `$NEW export-legacy --since <handoff>`. It refuses while old's daemon lock is held, and fails closed on any D3 manifest mismatch. 4. Start old's daemon (the standby flag is still present, so it starts in standby) and check: `$LEGACY audit verify` passes; the approvals chain verifies and its sequence continues from the head the export wrote; `applied.json` matches the export's report. Any mismatch stops the rollback for a decision. 5. `rm ~/.cerberus/standby`: old restarts its loops and plugins and starts exactly the sessions in `sessions.json`. 6. Repoint the CLI on `PATH` to the legacy binary. 7. Revert the section 6 client changes (tachyon, tether sysop, proxy). 8. Start the old console. No `os_service` workload restarts. |
| after F | New runs on the canonical unit through the `fleet-install` drop-in, so the order matters. a. Record new's running dev sessions: `$NEW resource list -o json`, filtered to running `dev_session` resources, saved beside the rollback copies. b. Step 0 above (the parse checks of the three in-place files). c. Stop the canonical unit (new stops its plugins and dev sessions in the 4.4 order; `os_service` workloads keep running). d. Remove the `fleet-install` drop-in and run `systemctl --user daemon-reload`, so the canonical unit's `ExecStart` is `$LEGACY` again. Do not start it yet. d2. Confirm no process holds new's data dir lock (`<data>/*.open.lock`, the database open lock; for example `fuser` or `lsof` on it returns nothing), so no stray new process can run alongside old; if one does, stop it before going on. e. Prepare standby for old: `standby.d/` was archived at F2, so create it fresh; write `standby.d/sessions.json` from the list in (a), mode 0600, in old's format `{"written_at":"<RFC3339>","sessions":["<id>",...]}`, and validate it with `jq` before going on (old's `WriteSessionsOnce` is `O_EXCL`, so it keeps a pre-written file and starts exactly those sessions at `rm standby`; a malformed file starts none); write `~/.cerberus/standby` naming `cerberus-substrate` (old's `standby.Read` accepts any id-shaped first line without a registry lookup, so with the resource gone, standby allows reads only). f. Then steps 3 to 8 above: export-legacy, start old's daemon (it starts in standby and rereads state) and run the step 4 checks, `rm ~/.cerberus/standby`, repoint the CLI, revert the client changes, and re-enable and start old's console unit (disabled at F1). |

Old's files, `$LEGACY` and the rollback copies are kept until acceptance plus 30 days; the owner decides when to
delete them.

## 9. Live verification (D9, and again after F)

1. `/healthz` is 200 on 4786 **and through the public name**. `GET /api/setup` answers `setup_required: false`;
   `POST /api/setup` answers 403. Sign-in through the public name sets a session cookie that is `HttpOnly`, `Secure`
   and `SameSite`; the check uses the public name, never loopback alone.
2. Refusals:
   - no credential: 401;
   - a key without the scope: 403;
   - an unknown `Host`: 403;
   - the `cerberus-cli` key, and the `cerberus-mcp` key, on an approve route: 403;
   - one read through a `cerberus mcp` stdio child is recorded in new's audit with channel `mcp_stdio`;
   - a call to old's socket from a pre-D8 MCP child: the standby error naming the new CLI.
3. New's resource list and statuses equal the D3 snapshot; pause set equal; no resource reported as changed (no unit
   rewritten, no restart).
4. One write the owner chooses (pause and resume a non-critical resource). It is recorded in new's audit, and `audit
   verify` passes across the old head into new's records against the new anchor. The old main chain is unchanged.
5. One approval of a gated plan through the console **at its public hostname** from the owner's session; the same
   approval attempted with a key that does not hold `cerberus.approve` is refused.
6. `tether_gateway_status` shows the hub's origins connected after the reload. One MCP tool call through the
   restarted gateway entry succeeds; `cerberus_approval_decide` is refused unless the `cerberus-mcp` key holds `cerberus.approve`.
7. tachyon's machine sync and tether sysop's resource action both succeed against new with their keys.
8. One outpost probe succeeds through the outbound client; one credentialed connector health op succeeds (keyring in place).
9. Plugins are all parented by new and none by old; the sessions from `sessions.json` run under new.
10. SIGTERM to new (through old): new stops within its grace; no workload unit restarted.

## 10. Branch policy

- Port PRs target `substrate-port`. Docs-only PRs about the port and slice 0 (a live fix) target `main`.
- Merges go through @substrate-manager after reviewer approval at the head SHA and green CI. The lead sends the PR
  URL and the reviewed SHA.
- **Every docs PR passes the public-repo check:** no host names, no live-machine map.
- **Keeping in step with `main`.** The lead opens a `sync/main-<date>` PR merging `main` into `substrate-port`:
  - weekly, and within a day of any `main` merge that changes live behaviour;
  - reviewed like any PR;
  - where a fix touches code the port replaced, the merge takes the port's side and the lead files a task to carry
    the fix into the new code. The PR lists each one.

## 11. Slices (Torque tasks; each one PR)

| # | Base | Slice |
|---|---|---|
| 0 | `main` | Standby mode in old (section 7.1), with tests. |
| — | `main` | scan-public tree triage (allowlist and real fixes), so the port's CI gate is green. |
| 1 | `substrate-port` | Skeleton: manifest, wiring, entry point, settings, data dir, startup guard, CI. |
| 2 | `substrate-port` | Store schema (goose, one set per dialect, CI on SQLite and Postgres) and registry (v1 descriptors, `registry.yaml` index). |
| 3 | `substrate-port` | Supervision in observe mode: local connector, renderer with byte-parity fixtures (from an env path), status, self identity. |
| 4 | `substrate-port` | Identity, scopes, read API, the legacy-route set, CLI over HTTP with a key file; scope-coverage test. |
| 5 | `substrate-port` | Supervise mode: apply, deploy, start, stop, reload, artifacts, pause state, dev sessions, self-guard. |
| 6 | `substrate-port` | Audit (same format, anchor), approvals with the owner-session approver (no presence/WebAuthn; the grant approver since rev 12), policy, redaction, egress, brakes. |
| 7 | `substrate-port` | Admin lane: ssh, docker, external connector service, plugin host (`pkg/plugin` unchanged, adopted roots), secrets (keyring names unchanged), credential broker. |
| 8 | `substrate-port` | Hosts and probes, janitor, scheduling core (off, `cerberus.scheduler.enabled`), outbound outpost client, event export (off, `cerberus.event_export.*`), snapshot recorder. |
| 7b | `substrate-port` | `run-secrets`, owner-only `secrets set`, the resource mutation and read verbs, `register`; the CLI parity test against main's command tree. One-shot plugin exec recorded obsolete. Break glass was recorded obsolete here too; since rev 12 `--break-glass --reason` is served again on main's verbs over `…/break-glass` routes, for a caller holding `cerberus.approve`. |
| 7c | `substrate-port` | The remaining old CLI verbs (approvals, audit, host, component, pipeline, policy, posture, schedule, ssh, docker and others) as clients over served lanes. |
| 8b | `substrate-port` | Host writes (revision, update, inventory, remove, history), components, outpost host actions (units, logs, start, stop, restart, plan; outbound and gated), host capacity, portfolio health, pipelines, `ensure_fresh`. Found by slice 9's tool-parity survey: these lanes had no slice. |
| 9 | `substrate-port` | MCP: HTTP and stdio, tool-name parity test, local scopes (the key's own scopes decide approve since rev 12). Every old tool keeps its name and schema; the pending list is empty before phase A. |
| 10 | `substrate-port` | `migrate-from`, `export-legacy`, verify, the standby-sidecar import, and the rehearsal (section 5, all seven steps). |
| 11a and b | `substrate-port` | Console on app-shell: (a) contract and scaffold, (b) pages including the approval page (any `cerberus.approve` holder since rev 12). Sign-in is kit-identity; there is no ceremony slice. |
| 12 | `substrate-port` | Deploy: `cerberus-substrate` descriptor, `fleet-install` descriptor, `cutover-runbook.md`. |

Until slice 6 lands, the logs route (L6, `legacy-routes.md`) is redacted, but it is not gated, approved, audited
or egress-checked the way old's `read_sensitive` path is. So no client API key is issued to a running new build
before slice 6 is merged; D6 comes after it in any case. Slice 6's acceptance restores `read_sensitive` on L6 (policy
gate, approval where policy asks, audit record, egress check), with a parity test against old's behaviour.

Dependencies:
- the triage and slice 1 before every `substrate-port` merge;
- 2 before 3;
- 3 and 4 before 5;
- 4 before 9 and 11b;
- slice 6 needs no webauthn pin (decision 0.1: no passkeys);
- 5 to 9 and 8b before 10;
- 6 before 7b; 8b before 7c;
- the in-place files (`hosts.yaml`, `hosts.history.jsonl*`, `plugin-connectors.json`): slice 8b's acceptance and slice 10b's round-trip test show the old binary reads what new wrote, for all three (director's condition, rev 9);
- 7b and 7c before phase A: every old CLI command path exists (the parity test in 7b shows no unowned row);
- 6 and 7 before 8b (its writes are gated, and host actions use the admin lane);
- 0 and 10 before 12.

## 12. Open points

- Can Substrate `pluginhost`, `scheduler` and `secrets` carry Cerberus's contracts unchanged? Answered in slices 7
  and 8; gaps go to project Substrate through @substrate-manager.
- The client changes for tachyon and tether sysop (section 6), and the backup job, console proxy and hadron key
  rows, are deferred to CW-20261201-0008 (those apps are on hold, to be rebuilt).
- The history findings of `scan-public` (old commits) go to the program-wide history pass, through @substrate-manager.
- `transfers/` (operator payloads) is adopted in place. Whether to move it later is the owner's call.

## 13. Inventories

| Task | Output |
|---|---|
| CW-20261114-0088 | `docs/substrate-port/inventory-runtime.md` (#74) |
| CW-20261114-0086 | `docs/substrate-port/inventory-data.md` (#77) |
| CW-20261114-0090 | `docs/substrate-port/inventory-clients.md` (#75) |
| CW-20261114-0091 | `docs/substrate-port/inventory-gui.md` (#76) |
