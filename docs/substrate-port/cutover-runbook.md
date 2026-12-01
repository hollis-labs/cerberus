# Cutover runbook: Cerberus to the Substrate port

Slice 12 of the port (Torque CW-20261115-0070). It turns `docs/substrate-port-plan.md` (revision 12) sections 5,
7, 8 and 9 into numbered steps. **The plan decides; this runbook executes.** Where they disagree, the runbook is wrong
and gets fixed.

- **Who runs it.** The Cerberus Lead runs phases B, D, E and F with the owner, Chrispian. Phase C is the Cerberus
  Lead's. Phase A is the cell's and changes no host. No other agent runs a phase.
- **Public repository.** No host name, live path, unit name from the operator host, count or port that is not already
  public in the plan appears here. Live facts (the old console unit, the backup job, the token renewal job, the console
  proxy, counts) are in the Tesseract live-facts item named in the plan, and are written into the placeholders below
  at rehearsal and in the window. Never commit a filled-in copy.
- **Checked.** `make runbook-check` resolves every `$NEW …` command in the `sh` blocks against the port's cobra tree,
  every `$LEGACY …` command against main's tree (`cmd/cerberus/testdata/clitree/main.tree`), and fails any live
  `sqlite3` read without `mode=ro` (section 1.4).

Contents: 1 Conventions · 2 Open items before D · 3 Collected items · 4 Phase A · 5 Phase B · 6 Phase C · 7 Phase D ·
8 Phase E · 9 Phase F · 10 Rollback · 11 Live verification.

## 1. Conventions

### 1.1 Step format

Every step has its commands in a fenced `sh` block, then:
- **Expect**: what the commands print or leave behind when the step went right;
- **Stop if**: the condition that stops the phase (nothing after it runs until the Cerberus Lead and the owner
  decide);
- **Rollback**: the section 10 procedure that undoes everything up to and including this step.

Run commands one line at a time. A line never continues onto the next (no trailing `\`), so each is checked and
copied whole.

### 1.2 Variables and placeholders

Set these in the shell the window runs in. A `<placeholder>` is filled from the live-facts item or from an earlier
step; it never goes back into this file.

```sh
export LEGACY=~/.local/libexec/cerberus-legacy/<sha256-prefix>/cerberus
export NEW=~/.local/libexec/cerberus-substrate/cerberus
export OLD_DB=<XDG_DATA_HOME>/cerberus/workspaces/default/main.db
export DATA=~/.local/share/cerberus-substrate
export OVERRIDE=~/.config/cerberus/substrate.yaml
export SNAP=<snapshot-dir>
export RB=<rollback-dir>
export API=http://127.0.0.1:4786
export DAEMON_UNIT=com.hollis-labs.cerberus.service
export CONSOLE_UNIT=<console-unit>
export SHADOW_UNIT=com.hollis-labs.cerberus.cerberus.cerberus-substrate.service
```

| Name | Meaning |
|---|---|
| `$LEGACY` | The pinned old binary, the slice 0 build of pre-port `main` (18028ba, the first parent of the #136 merge; phase B). Every command "through old" uses it, never `cerberus` on `PATH`, because from D8 that is new (plan 7). |
| `$NEW` | The `fleet-install` link to new (`deploy.yaml`, both targets). |
| `$OLD_DB` | Old's workspace database. It is **not** under `~/.cerberus` (plan rev 11). |
| `$DATA`, `$OVERRIDE` | New's data directory and operator override file (plan 3). |
| `$SNAP` | The D3 snapshot directory: private, mode 0700, outside both old roots and outside `$DATA`. |
| `$RB` | The rollback directory: private, mode 0700; rollback copies, lists and reports taken during the window. |
| `$DAEMON_UNIT` | Old's daemon unit; new's canonical unit after F3. |
| `$CONSOLE_UNIT` | Old's console unit (name in the live-facts item). |
| `$SHADOW_UNIT` | The unit `deploy/cerberus-substrate.cerberus.yaml` renders (tested). |
| `<host>`, `<owner>`, `<public-name>`, `<cli-on-path>` | The operator host, the owner's username, the console's public hostname, the `cerberus` the owner's shell resolves. |
| `<run-id>` | The green `build.yml` run of `main` that the window installs (A2). The port is on `main` since #136 merged (4e8cbd3, 2026-12-01). |

### 1.3 Standing rules

- **S1. Supervise mode only in this procedure** (item 13). The port's binary runs in supervise mode on the host only
  as these steps start it: under `$SHADOW_UNIT` from D7, under `$DAEMON_UNIT` from F3. Never by hand, never from a
  checkout. (A hand-run `serve` with `self_resource_id` set refuses supervise mode outside its unit.)
- **S2. Old CLI from D2 to D9** (item 7). Nobody runs the old CLI except these `$LEGACY` verbs: `resource
  status|apply|stop|reload` on `cerberus-substrate`, `daemon status`, `audit verify`, `host list`, `host history`.
  Every legacy `stop`, `apply` and `reload` carries `--ack` (standby refuses them without it). The check enforces this
  for the D2 to D9 and E steps, and `--ack` everywhere.
- **S3. Brakes and break glass** (item 9; slices 6 and 7b; plan decision 0.1, revision 12). New lifts a brake, resets
  a suspension or completes a gated write for a caller that holds `cerberus.approve` (on any surface), or with
  `--approval <id>` naming an approval that a holder of `cerberus.approve` decided (console, `cerberus approvals
  approve`, or MCP `cerberus_approval_decide`). The CLI's `--break-glass --reason` breaks glass for a key holding
  `cerberus.approve` (past an approve, never a deny; out of band on a protected target or with self-approval off).
  Which keys hold `cerberus.approve` is the operator's choice at D6.
- **S4. Client keys and slice 6** (item 6). No client API key goes to a running new build before slice 6 is merged.
  **Satisfied:** slice 6 is merged on `substrate-port` (5da1ca41). D6 is the first time any key is minted for a
  client.
- **S5. Every live SQLite read is read-only** (item 17). Old's database is opened only as
  `sqlite3 "file:<absolute path>?mode=ro"`, after `test -f` on that path, and never copied with `cp`. A wrong plain
  path would create an empty database. `make runbook-check` fails any `sqlite3` line in this file that opens a live
  path without `mode=ro`, and any that no `test -f` precedes in its block. Copies in `$SNAP` are exempt.
- **S6. Nothing is deleted.** What is cleaned up is moved under `$RB`, except empty directories (D2b).

### 1.4 What `make runbook-check` checks

`cmd/cerberus/runbook_check_test.go`, over every fenced `sh` block of this file:
1. A command starting at `$NEW` resolves, word by word, to a command of this build's cobra tree (the full tree, the
   offline `identity` commands included) that runs (not a group, not a `pending (slice …)` stub), and each of its
   flags exists there.
2. A command starting at `$LEGACY` resolves to a path in `main.tree` with each flag on that path or an ancestor.
3. In the D2 to D9 and E steps, a `$LEGACY` command is one of the S2 verbs. Everywhere, a `$LEGACY resource
   stop|apply|reload|deploy|sync|remove` carries `--ack`.
4. No command starts at a bare `cerberus`.
5. Every `sqlite3` line opens a live database only as `file:…?mode=ro`, after a `test -f` in the same block.
6. Every `register` of a descriptor follows, in the same block, a `! grep -q '<OLD_DAEMON_PATH>' <that file>` and a
   `$NEW validate <that file>`: a copy still carrying the placeholder would serve new with a broken `PATH` (O8). New's
   `register` and `validate` refuse a `PATH` entry that is not absolute; old's `register` does not check it.

## 2. Open items before D

The window (D) does not start until each is closed or deferred. **Deferred (2026-11-30):** the client-owner rows O1, O2,
O3, O4 and O7 move to CW-20261201-0008: those apps are on hold, to be rebuilt, and their changes are applied there,
not in this window. **Chrispian and the Cerberus Lead decide** each one and write the
owner's name here (in the live notes, not in this file, where a name is private).

| # | Item | Owner | Decided by | Needed by |
|---|---|---|---|---|
| O1 | **Deferred to CW-20261201-0008.** **tachyon client change** (CW-20261114-0144): `CERBERUS_ADDR=http://127.0.0.1:4786/api`, `CERBERUS_TOKEN_FILE=<tachyon-key-file>` (configuration only, `legacy-routes.md` 1). | tachyon's team | Chrispian and the Cerberus Lead | ready before D, applied at D9 |
| O2 | **Deferred to CW-20261201-0008.** **tether sysop client change** (CW-20261114-0145, tether#571): a configurable base URL and key file sent as `Authorization: Bearer` (code change). | photon-tether (plan 6) | Chrispian and the Cerberus Lead | merged and deployable before D, applied at D9 |
| O3 | **Deferred to CW-20261201-0008.** **Backup job owner.** The outside backup job's path list gains `$DATA` and the config dir (`~/.config/cerberus/`); old paths stay until F (plan 6). | to be named | Chrispian and the Cerberus Lead | before D, applied at D9 |
| O4 | **Deferred to CW-20261201-0008.** **Console proxy owner.** The proxy entry for `<public-name>` is repointed from the old console's port to 4786 (plan 1, 6). | to be named | Chrispian and the Cerberus Lead | before D, applied at D9 |
| O5 | **Old schema set may include migrations 9 and 10.** `main` added `009_host_snapshot_metrics` and `010_host_probe_version`. The sync of 2026-11-30 (#132) makes `migrate-from` accept {1,2,3,5,6,7,8}, {…,8,9} and {…,8,9,10} (`internal/legacyimport/maindb.go`); any further migration on `main` needs the same change first. The D1 re-check prints the live set; the window goes on only if the `migrate-from` placed at C accepts exactly that set (A3's rehearsal against a fresh backup shows it). | the Cerberus Lead | the Cerberus Lead | before A3's rehearsal is final |
| O6 | **Slice 8b CLI verbs. Resolved by the integration of 2026-11-30.** `host set|remove|inventory|history|act|plan|capacity`, `component …`, `pipeline …` and `portfolio …` are clients of their routes, `schedule …` answers main's refusal naming `cerberus.scheduler.enabled` (the scheduler is off), `connectors describe` reads `GET /api/connectors/live`, and `resource ensure-fresh` with no advice answers main's "no built-binary drift detected". No CLI verb answers `pending`: `TestNoServedVerbIsPending` fails for a pending stub of a main path (its allowlist is empty) and for a served verb that answers `pending (slice …)` itself. A1 re-checks it. The runbook uses only `$LEGACY host history` of these, which is unaffected. | slice 8b | the Cerberus Lead | phase A |
| O7 | **Deferred to CW-20261201-0008.** **hadron's key scopes** and the list of other machine callers (plan 6, `inventory-clients.md`). | the Cerberus Lead | Chrispian and the Cerberus Lead | D6 |
| O8 | **The PATH in workload units: `cerberus.unit_path`.** The renderer writes a PATH into every workload unit that sets none. Without the key that is the serving process's own PATH (`serve.go` used to leave the systemd backend to `os.Getenv("PATH")`), so new serving with any PATH other than old's pre-B daemon PATH would rewrite every such unit on its first apply and restart it. **Fixed in the product:** `cerberus.unit_path` (`internal/settings`; `serve.go` hands it to the renderer; unset keeps the old behaviour; conversion-notes, Settings). A4 captures old's pre-B daemon PATH as `$RB/old-daemon-path`; D5c sets the key to it in `$OVERRIDE` (old's `config.yaml` has no PATH, so `migrate-from` cannot carry it). New's own PATH is then free: the descriptors and F3's private drop-in put `$NEW`'s directory first, then old's pre-B PATH (toolchain directories for the plugins and dev sessions, which inherit it); the descriptors carry `<OLD_DAEMON_PATH>` and C1/F3 fill the registered copies (the check refuses a `register` without the placeholder test). `cerberus` spawned by new resolves to `$NEW` from its first start, so there is no D7 to D8 window. Tested: `TestUnitPathKeyKeepsUnitsWhateverTheProcessPath` (the lane, with the process PATH `$NEW`-first), `TestDeployDescriptorKeepsWorkloadUnitsAsOldRenderedThem` (all main parity fixtures byte-identical), `TestUnitPath` (the key). | the Cerberus Lead | the Cerberus Lead | A4, D5 |
| O9 | **Resolved: decided 2026-11-30, B3 keeps the `ExecStart=` pin and drops the PATH line** (plan revision 12). The record: **Phase B's PATH changes old's own renders.** Plan B3 (revision 11) added `Environment=PATH=<legacy-dir>:…` to old's daemon unit, and old writes its daemon PATH into every unit it renders, so a workload old applies between B and D7 (or after a rollback) would get a different unit and restart. With the line dropped there is no B-to-D7 apply ban. Why the decision holds: (1) With old's original PATH, a `cerberus` old's children run resolves to `<cli-on-path>`: the original installed build until D8, which talks to the same socket API as `$LEGACY`, so nothing changes for them. (2) From D2 old is in standby and its plugins and sessions are stopped, so it spawns nothing that runs `cerberus` after D8, when `<cli-on-path>` becomes `$NEW`. (3) After a rollback, R-DE step 6 points `<cli-on-path>` back to `$LEGACY` before old leaves standby. (4) The pin only matters if a child of old needs a verb that exists only in the slice 0 build, and none does. (5) Dropping it keeps every unit old renders identical to the live one from B onwards. | the Cerberus Lead | Chrispian and the Cerberus Lead | before B |

## 3. Collected items

Each item is tagged where it is carried out (`[item N]`).

| # | Item | Source | Where |
|---|---|---|---|
| 1 | Real-unit parity fixtures for `CERBERUS_PARITY_FIXTURES` are taken from the host by the Cerberus Lead and kept out of the repo. | CW-20261114-0147 | A4 |
| 2 | The `cerberus-substrate` descriptor renders the unit `cerberus.self_resource_id` expects; F3 updates `self_resource_id` in the same step. | CW-20261114-0147 | C1, F3; test `TestDeployDescriptorRendersTheSelfUnit`, `TestDeployDescriptorReHomesAtF3` |
| 3 | D1: review down, unpaused, `auto_restart` dev sessions not in `sessions.json`; pause what must stay down; after D3 re-derive from the snapshot and compare. | plan rev 5 | D1b, D3c |
| 4 | D5: digest key sha256 before the first supervise start; merge `config-fragment.yaml`; check `web.public_url` against the override's public name. | plan revs 5 and 9 | D5b, D5c |
| 5 | D6: mint `cerberus-cli`, `cerberus-mcp` (to `~/.config/cerberus/mcp.key`), and the other keys with exact names; scopes are the operator's choice (approve on agent keys not recommended); the tachyon, sysop and hadron keys are deferred (CW-20261201-0008). | plan revs 8 and 12 | D6 |
| 6 | No client API key to a running new build before slice 6; slice 6 is merged (5da1ca41): satisfied, recorded. | plan 11 | S4, D6 |
| 7 | D2 to D9: no old CLI use except the listed `$LEGACY` verbs; every legacy stop and apply uses `--ack`. | plan 7.1, 7.2 D | S2; enforced by the check |
| 8 | Before any rollback, check the old binary parses `hosts.yaml`, `hosts.history.jsonl*`, `plugin-connectors.json`. | plan rev 9 (director's condition) | R-DE step 0, R-F b |
| 9 | Brake and break-glass recovery: a caller holding `cerberus.approve`, or `--approval <id>` after an approval a holder of it decided. | slices 6 and 7b | S3, R-S |
| 10 | At the D snapshot, clean the test debris in the live tree: two `paused.*` files with no resource, and the empty plugin dirs. | CW-20261114-0143 (the Cerberus Lead's ruling) | D2b, D5a |
| 11 | **Deferred to CW-20261201-0008** (except the Tether hub reload). D9: tachyon (CW-20261114-0144) and tether sysop (CW-20261114-0145, tether#571) on base `http://127.0.0.1:4786/api` with their keys; the owner reloads the Tether hub, not a gateway restart. | plan 6, 7.2 D9 | D9 |
| 12 | Phase A preconditions: slices 7, 7b, 7c, 8b merged; slice 9's pending-tool list empty; CLI parity shows no unowned row. | plan 11 | A1 |
| 13 | Standing rule: the port's binary runs in supervise mode on the host only in this procedure. | the Cerberus Lead | S1 |
| 14 | Rollback with old's daemon stopped around `export-legacy`: start old in standby after it; check `audit verify`, the approvals sequence from the exported head, `applied.json` against the report; after F, the written-out row including d2 (no process holds new's data dir lock). | plan rev 10 | R-DE steps 2 to 4, R-F |
| 15 | If `export-legacy` crashes mid-append it fails closed; manual recovery restores the old files from the D3 copies and re-runs from the beginning (`export-state.json`). | slice 10b | R-X |
| 16 | `daemon.lock`: `export-legacy` never creates it; the report says `absent` when old's daemon is stopped. | slice 10b | R-DE step 3 |
| 17 | Every live SQLite read opens old's DB only as `sqlite3 'file:<absolute path>?mode=ro'` after `test -f`; the DB is `<XDG_DATA_HOME>/cerberus/workspaces/default/main.db`; `make runbook-check` fails a live `sqlite3` line without `mode=ro`. | plan rev 11 (#117) | S5; D1a, D3a, E1, A3; the check |

## 4. Phase A: prepare (cell, no host change)

### A1. Preconditions [item 12]

Run in the Linux lab (`test/lab`), never on the operator host.

```sh
gh pr list --repo hollis-labs/cerberus --base substrate-port --state merged --limit 200
go test -count=1 -run 'TestEveryOldVerbIsHereOrDecided|TestNewVerbsArePresent|TestNoServedVerbIsPending' ./cmd/cerberus
go test -count=1 -v -run TestServedCatalogIsMain ./internal/mcp
go test -count=1 -v -run 'TestCutoverRunbook' ./cmd/cerberus
```

- **Expect:** slices 7, 7b, 7c and 8b in the merged list; the parity tests pass (no unowned row, no pending
  verb); the catalog test's output lists no pending tool; the runbook check passes.
- **Stop if:** any slice is missing, a pending tool or pending CLI verb remains (O6), or a test fails.
- **Rollback:** none (no host change).

### A2. CI builds new on `main`

```sh
gh workflow run build.yml --repo hollis-labs/cerberus --ref main
gh run list --repo hollis-labs/cerberus --workflow build.yml --branch main --status success --limit 1
gh run download <run-id> --repo hollis-labs/cerberus --dir <scratch-dir>
tar -tzf <scratch-dir>/cerberus-<sha12>/cerberus_<version>_linux_amd64.tar.gz
```

- **Expect:** a green run; the tarball lists `cerberus`, `deploy.yaml` and `build-info.json`.
- **Stop if:** no green run, or `deploy.yaml` is missing from the tarball.
- **Rollback:** none.

### A3. Rehearsal (plan 5, all seven steps) [item 17]

In a scratch directory, never the live tree. The two live reads are read-only.

```sh
find ~/.cerberus <XDG_DATA_HOME>/cerberus -type f -print0 | sort -z | xargs -0 sha256sum > <scratch-dir>/live-before.sha256
test -f "$OLD_DB"
sqlite3 "file:$OLD_DB?mode=ro" ".backup <scratch-dir>/main.db"
cp -a ~/.cerberus <scratch-dir>/cerberus-home
HOME=<scratch-dir>/h XDG_DATA_HOME=<scratch-dir>/h/.local/share XDG_CONFIG_HOME=<scratch-dir>/h/.config CERBERUS_DATA_DIR=<scratch-dir>/data dbus-run-session -- $NEW migrate-from --old-home <scratch-dir>/cerberus-home --old-db <scratch-dir>/main.db -o json
find ~/.cerberus <XDG_DATA_HOME>/cerberus -type f -print0 | sort -z | xargs -0 sha256sum > <scratch-dir>/live-after.sha256
```

Then plan 5 steps 3 to 7 on the copies (three `migrate-from` runs, observe mode with a fake supervisor backend, one
approval by a `cerberus.approve` holder, `export-legacy` onto a second copy and old's `audit verify` there, old's standby on a third copy);
the cell's rehearsal script carries them.

**Real data (decided 2026-11-30, the owner's decision):** the rehearsal on a read-only copy of the live data is done by
the Cerberus agent during the migration. It is not a precondition of phase A here; the lab rehearsal
(`test/rehearsal/run.sh`, representative state) is phase A's evidence.

- **Expect:** each `migrate-from` report has `source_unchanged: true`, equal counts and digests, both chain checks
  pass; the schema set it reports is the live set (O5); the live sha256 lists differ only in files old itself wrote
  while running normally (its logs, the main audit month, `hosts.history.jsonl`), never in a file the rehearsal could
  have written.
- **Stop if:** any refusal, count mismatch, chain failure or unexplained live change.
- **Rollback:** none (scratch only).

### A4. Real-unit renderer parity [item 1]

The Cerberus Lead takes the fixtures from the host into a private directory (`testdata/parity/README.md` gives the
layout) and never into the repository. The test runs in the lab with that directory copied in.

**`<OLD_DAEMON_PATH>`** (O8). Old wrote its daemon's `PATH` into every workload unit that sets none; new writes
`cerberus.unit_path` there, so the key must be exactly that `PATH`: the daemon unit's `Environment` `PATH` **before
phase B** (B3 changes it). Capture it here, into the private rollback directory; it also goes after `$NEW`'s
directory in new's own `PATH` (C1, F3) and is the fixtures' `env.yaml` `path`. It is a live value: it never goes into
the repository.

```sh
install -d -m 0700 $RB
systemctl --user show -p Environment --value $DAEMON_UNIT | tr ' ' '\n' | sed -n 's/^PATH=//p' > $RB/old-daemon-path
cat $RB/old-daemon-path
grep -h '^Environment="PATH=' ~/.config/systemd/user/<workload-unit>
install -d -m 0700 <fixtures-dir>
CERBERUS_PARITY_FIXTURES=<fixtures-dir> go test -count=1 -v -run TestRendererMatchesRealUnits ./internal/connector/local
```

- **Expect:** one absolute, colon-separated `PATH`; a Cerberus-written workload unit's `PATH` is that value followed
  by the system directories it lacked (`launchenv.Path`), for every workload unit that sets no `PATH` of its own;
  every fixture case passes, byte for byte, with `env.yaml` `path` equal to `$RB/old-daemon-path`; none is skipped.
- **Stop if:** the daemon unit sets no `PATH`, workload units disagree on it, or any unit differs (the first apply
  after the handoff would restart that workload).
- **Rollback:** delete the lab copy of the fixtures; the private copy stays with the Cerberus Lead.

### A5. The rest of phase A

- Slice 0 (standby) is merged to `main` through @substrate-manager.
- This runbook is merged, and the Cerberus Lead has read it before the rehearsal.
- Section 2's open items are closed or deferred (O1 to O4 and O7: CW-20261201-0008).

## 5. Phase B: pin old and give it standby (the Cerberus Lead with the owner)

Old restarts once. Plugins and dev sessions restart; no workload unit does.

### B1. Rollback copies

```sh
install -d -m 0700 $RB
cp -p <cli-on-path> <console-binary> $RB/
sha256sum <cli-on-path> <console-binary> $RB/* > $RB/b1-binaries.sha256
systemctl --user cat $DAEMON_UNIT $CONSOLE_UNIT > $RB/b1-units.txt
```

- **Expect:** each copy's sha256 equals its source's.
- **Stop if:** any mismatch.
- **Rollback:** none yet.

### B2. Place `$LEGACY`

Install the slice 0 build of pre-port `main` (18028ba, the first parent of the #136 merge; its `build.yml` artifact is
`cerberus-18028ba27edb`), not a build of today's `main`, which is the port. The console binary is the same file under
the old console's name.

```sh
sha256sum <scratch-dir>/cerberus
install -D -m 0755 <scratch-dir>/cerberus ~/.local/libexec/cerberus-legacy/<sha256-prefix>/cerberus
install -m 0755 <scratch-dir>/cerberus ~/.local/libexec/cerberus-legacy/<sha256-prefix>/<console-binary-name>
$LEGACY resource list -o json > $RB/b2-resource-list.json
$LEGACY connectors plugin managed list > $RB/b2-plugins.txt
```

- **Expect:** `$LEGACY` talks to the running daemon (not yet pinned) and lists the resources and plugins.
- **Stop if:** `$LEGACY` cannot read the running daemon.
- **Rollback:** remove `~/.local/libexec/cerberus-legacy/` (nothing uses it yet).

### B3. Drop-ins on old's units

Write `~/.config/systemd/user/$DAEMON_UNIT.d/legacy-pin.conf` (and the same for `$CONSOLE_UNIT`, with its own
arguments from `$RB/b1-units.txt`). The name must sort after the unit's existing drop-ins.

```text
[Service]
ExecStart=
ExecStart=<legacy-dir>/cerberus daemon --foreground
```

No `Environment=PATH=` line: O9, decided 2026-11-30. Old keeps the PATH it runs with now, so every unit it renders
stays identical to the live one.

```sh
systemctl --user daemon-reload
systemctl --user show -p ExecStart -p Environment $DAEMON_UNIT $CONSOLE_UNIT
```

- **Expect:** both units' effective `ExecStart` is on `<legacy-dir>`; `Environment` is as before B3 (no new `PATH`).
- **Stop if:** either is not.
- **Rollback:** R-B.

### B4. Restart old

```sh
systemctl --user restart $DAEMON_UNIT $CONSOLE_UNIT
```

### B5. Check

```sh
$LEGACY daemon status
$LEGACY resource list -o json > $RB/b5-resource-list.json
diff <(jq -S 'map({id,status})' $RB/b2-resource-list.json) <(jq -S 'map({id,status})' $RB/b5-resource-list.json)
$LEGACY connectors plugin managed list
```

- **Expect:** `origin: systemd`, no standby; the resource list unchanged; plugins loaded; dev sessions back within
  30 s.
- **Stop if:** a workload changed state, a plugin is missing, or a session is not back after 30 s.
- **Rollback:** R-B.

## 6. Phase C: shadow (the Cerberus Lead; no pause)

### C1. Descriptor, override and the first install [item 2]

The descriptor comes from the deployed commit, into a file outside any checkout (a registered path must not
disappear with a branch). Its `env: PATH` is `$NEW`'s directory, then the placeholder `<OLD_DAEMON_PATH>`; the
registered copy carries the value A4 captured (O8), and is refused while the placeholder is left.

```sh
ss -ltn 'sport = :4786'
$LEGACY registry list -o json
gh api 'repos/hollis-labs/cerberus/contents/deploy/cerberus-substrate.cerberus.yaml?ref=<sha>' -H 'Accept: application/vnd.github.raw' > $RB/cerberus-substrate.cerberus.yaml.in
sed "s|<OLD_DAEMON_PATH>|$(cat $RB/old-daemon-path)|" $RB/cerberus-substrate.cerberus.yaml.in > ~/.config/cerberus/cerberus-substrate.cerberus.yaml
! grep -q '<OLD_DAEMON_PATH>' ~/.config/cerberus/cerberus-substrate.cerberus.yaml
$LEGACY validate ~/.config/cerberus/cerberus-substrate.cerberus.yaml
```

Write `$OVERRIDE` (mode 0600):

```text
cerberus:
  mode: observe
  self_resource_id: cerberus-substrate
```

```sh
chmod 0600 $OVERRIDE
fleet-install deploy cerberus-substrate --run <run-id> --repo hollis-labs/cerberus --build-app cerberus --artifact-name 'cerberus-{sha12}' --target linux-shadow --dry-run
fleet-install deploy cerberus-substrate --run <run-id> --repo hollis-labs/cerberus --build-app cerberus --artifact-name 'cerberus-{sha12}' --target linux-shadow
! grep -q '<OLD_DAEMON_PATH>' ~/.config/cerberus/cerberus-substrate.cerberus.yaml
$NEW validate ~/.config/cerberus/cerberus-substrate.cerberus.yaml
$LEGACY register ~/.config/cerberus/cerberus-substrate.cerberus.yaml
head -c 24 /dev/urandom | base64 | $NEW identity setup --username shadow-owner
$NEW identity key create --name shadow-read --scope cerberus.read --out $RB/shadow-read.key
$LEGACY resource apply cerberus-substrate --ack
fleet-install deploy cerberus-substrate --run <run-id> --repo hollis-labs/cerberus --build-app cerberus --artifact-name 'cerberus-{sha12}' --target linux-shadow --restart-done
systemctl --user cat $SHADOW_UNIT
systemctl --user show -p Environment --value $SHADOW_UNIT | tr ' ' '\n' | sed -n 's/^PATH=//p' | diff - <(echo "$(dirname "$NEW"):$(cat $RB/old-daemon-path)")
```

`--build-app cerberus`: the artifact is the `cerberus` app's build (its `build-info.json` names `cerberus`), installed
as `cerberus-substrate`; without it fleet-install refuses the build-info app (found at the first live C1, 2026-12-01; the
lab rehearsal places `$NEW` by hand).

- **Expect:** nothing listens on 4786 before; no registry owner `cerberus-substrate` before; `validate` reports one
  warning (the resource's project `cerberus` is not the file's); the dry run lists the install and the restart
  request; the real deploy installs, flips `$NEW` and **exits 10**, printing `cerberus resource reload
  cerberus-substrate --ack` (do not run that line: it is the old command through `PATH`; the two `$LEGACY` lines
  replace it); `$NEW validate` prints `OK` (new refuses a `PATH` entry that is not absolute, so an unfilled
  `<OLD_DAEMON_PATH>` fails here; `$LEGACY register` does not check it, which is why both guards precede it);
  `identity setup` creates a throwaway owner in the observe data directory, with a random password nobody keeps (C3's
  read key needs an owner; the directory, owner and key are moved aside at D4 and die with it); `apply` creates and
  starts `$SHADOW_UNIT`; `--restart-done` passes the health check. The unit's
  `ExecStart` is `$NEW serve` with `SUBSTRATE_CONFIG` and `CERBERUS_DATA_DIR`; its `PATH` is `$NEW`'s
  directory followed by `$RB/old-daemon-path` (the `diff` prints nothing), never the phase B `PATH` with `$LEGACY`'s
  directory (O8).
- **Stop if:** 4786 is taken, the registry owner `cerberus-substrate` already exists, the placeholder is left or
  `$NEW validate` refuses, the unit's `PATH` is not `$NEW`'s
  directory followed by `$RB/old-daemon-path`, a validation error, the apply asks an approval the owner does not give, or health fails.
- **Rollback:** R-C.

### C2. New in observe mode

A unit Cerberus writes sends the process's output to files under `~/.cerberus/apps/<project>/<id>/logs/`
(`StandardOutput=append:` and `StandardError=append:`), so `journalctl -u` shows only systemd's own lines. New logs
to standard error.

```sh
curl -fsS $API/healthz
systemctl --user cat $SHADOW_UNIT | grep -E '^Standard(Output|Error)='
tail -n 100 ~/.cerberus/apps/cerberus/cerberus-substrate/logs/stderr.log
```

- **Expect:** `{"status":"ok",…}`; the unit appends to `stdout.log` and `stderr.log` in that directory; the log line
  `cerberus supervision` with `mode=observe`,
  `self=cerberus-substrate` and `unit=com.hollis-labs.cerberus.cerberus.cerberus-substrate.service`.
- **Stop if:** health fails, or the log names another mode, self id or unit.
- **Rollback:** R-C.

### C3. Soak (at least 24 h)

New has no client key before D6 (S4). For the diff, C1 minted one read key, `$RB/shadow-read.key`, into the observe
data directory before its apply: `identity key create` needs an owner, so C1 first creates a throwaway one there
(`shadow-owner`, a random password nobody keeps). Both are moved aside with that directory at D4 and die with it; the
real owner is created at D6, on the migrated data directory.

```sh
curl -fsS -H "Authorization: Bearer $(cat $RB/shadow-read.key)" $API/api/resources > $RB/c3-new-resources.json
$LEGACY resource list -o json > $RB/c3-old-resources.json
diff <(jq -S '[.[] | select(.mode != "dev_session") | {id,status}] | sort_by(.id)' $RB/c3-old-resources.json) <(jq -S '[.[] | select(.mode != "dev_session") | {id,status}] | sort_by(.id)' $RB/c3-new-resources.json)
lsof -p "$(systemctl --user show -p MainPID --value $SHADOW_UNIT)" | grep -E '\.cerberus|cerberus/workspaces' | grep -v -E '/apps/cerberus/cerberus-substrate/logs/std(out|err)\.log$'
ps --ppid "$(systemctl --user show -p MainPID --value $SHADOW_UNIT)" -o pid,cmd
```

- **Expect:** no difference in ids and statuses, dev sessions excepted: new never reads old's `pids/` (plan 3), so a
  dev session old is running reads `stopped` under new until D7 starts it there (the lab's C3 compares the same way;
  found at the first live C3, 2026-12-01); new holds no file under `~/.cerberus` or old's database open for
  writing (`lsof` mode `r` only). The unit's own `stdout.log` and `stderr.log` (C2), which systemd opened for append as
  fds 1 and 2, are filtered out: they are new's output, not old's state; no child process of new; A4's parity holds (new renders workload units under `cerberus.unit_path`, set at
  D5c; in observe mode it renders none); observe mode reports no resource as
  changed.
- **Stop if:** any difference, any write handle, any plugin under new.
- **Rollback:** R-C.

## 7. Phase D: handoff window (the Cerberus Lead with the owner; a write pause of minutes)

Preconditions: section 2 is closed or deferred (the client rows to CW-20261201-0008, so tachyon's acceptance is not
a precondition here); no other app cutover or Cerberus-driven deploy runs until
the end of E (plan 7).

### D1. Freeze and re-check

#### D1a. Tables, stores and schema set [item 17]

```sh
test -f "$OLD_DB"
sqlite3 "file:$OLD_DB?mode=ro" "select 'projects', count(*) from projects union all select 'resources', count(*) from resources"
sqlite3 "file:$OLD_DB?mode=ro" "select name from sqlite_master where type='table' and (name like 'cerberus_schedule_%' or name like 'gosched_%')"
sqlite3 "file:$OLD_DB?mode=ro" "select version from schema_migrations order by 1"
ls -d ~/.cerberus/brakes ~/.cerberus/oauth ~/.cerberus/events
$LEGACY resource list -o json > $RB/d1-resource-list.json
```

For each schedule table the second line prints, count its rows the same way (`select count(*) from <table>`).

- **Expect:** 0 rows in `projects`, `resources` and every schedule table. The schema set is the one the installed
  `migrate-from` accepts (O5): {1,2,3,5,6,7,8}, or with `main`'s migrations 9, or 9 and 10, if they have reached
  the live build. Which of `brakes/`, `oauth/`, `events/` exist is
  recorded.
- **Stop if:** any of those tables has rows (it becomes a transform first, plan 5), or the live schema set is not
  the accepted one. Any surprise stops the window.
- **Rollback:** none needed (nothing changed); lift the freeze.

#### D1b. Down, unpaused, `auto_restart` dev sessions [item 3]

They are not in `sessions.json` (that lists only running sessions), and new's first monitor pass at D7 starts them,
as old does on any restart.

```sh
jq -r '.[] | select(.type=="process" and ((.mode // "dev_session")=="dev_session") and .status!="running" and (.operator_stopped|not)) | .id' $RB/d1-resource-list.json > $RB/d1-down-candidates.txt
$LEGACY resource show <id>
$LEGACY resource stop <id> --ack
```

Run `show` for each candidate and keep those with `auto_restart: true` in `$RB/d1-down-autorestart.txt`. The Cerberus
Lead reviews that list, asks the owner only if one looks like the owner's own, and pauses with `stop --ack` anything
that must stay down (old writes `paused.<id>`, which is migrated). The reviewed list less the sessions paused here is
saved as `$RB/d1-reviewed-unpaused.txt` (one id per line, sorted), for D3c.

- **Expect:** a reviewed list; each pause shows `stopped`.
- **Stop if:** an entry nobody can explain.
- **Rollback:** `$LEGACY resource apply <id> --ack` for a pause taken here by mistake (before D2 only).

### D2. Old into standby

```sh
systemctl --user stop $CONSOLE_UNIT
echo cerberus-substrate > ~/.cerberus/standby
until $LEGACY daemon status | grep -q 'standby'; do sleep 1; done
$LEGACY daemon status
jq . ~/.cerberus/standby.d/sessions.json
ps --ppid "$(systemctl --user show -p MainPID --value $DAEMON_UNIT)" -o pid,cmd
```

- **Expect:** `standby: cerberus-substrate` with a `standby_since`; `sessions.json` lists the dev sessions that were
  running; old's daemon has no plugin child left.
- **Stop if:** standby is `(none: …)`, a plugin is still running, or `sessions.json` is missing.
- **Rollback:** R-D.

#### D2b. Test debris [item 10]

The Cerberus Lead's ruling (CW-20261114-0143): the two `paused.*` files that name no resource, and the empty
`plugin-data/` and `plugin-cache/` directories no installed plugin instance maps to, are debris. They go before the
snapshot so the manifest and `migrate-from` never see them.

```sh
install -d -m 0700 $RB/debris
ls ~/.cerberus/paused.*
mv ~/.cerberus/paused.<debris-id> $RB/debris/
find ~/.cerberus/plugin-data ~/.cerberus/plugin-cache -mindepth 1 -maxdepth 1 -type d -empty > $RB/debris/empty-plugin-dirs.txt
jq -r '.. | strings' ~/.cerberus/plugin-connectors.json > $RB/debris/plugin-connectors-strings.txt
xargs -r -d '\n' rmdir < $RB/debris/empty-plugin-dirs.txt
```

Before the `rmdir`, remove from `empty-plugin-dirs.txt` any directory whose name appears in
`plugin-connectors-strings.txt`.

- **Expect:** only the two debris markers moved (their ids match no resource in `$RB/d1-resource-list.json`); only
  empty, unmapped directories removed.
- **Stop if:** a marker names a real resource, or a directory is not empty.
- **Rollback:** move the markers back; `install -d` the listed directories.

### D3. Snapshot [item 17]

#### D3a. Database, tree and manifest

```sh
install -d -m 0700 $SNAP
test -f "$OLD_DB"
sqlite3 "file:$OLD_DB?mode=ro" ".backup $SNAP/main.db"
sqlite3 "$SNAP/main.db" "pragma integrity_check"
rsync -a --exclude=/apps/ --exclude=/plugins/ --exclude=/plugin-data/ --exclude=/plugin-cache/ --exclude=/outpost-tokens/ --exclude=/events-tokens/ --exclude=/secrets/ --exclude=/credential-issuance/secrets/ --exclude=/transfers/ --exclude=/standby.d/ --exclude=/cerberus.sock ~/.cerberus/ $SNAP/cerberus-home/
$NEW manifest write --old-home ~/.cerberus --old-db "$OLD_DB" --out $SNAP/d3-manifest.json
sha256sum $SNAP/d3-manifest.json
```

- **Expect:** `integrity_check` prints `ok`; the copy holds the state files and no adopted-root directory; `manifest
  written: … anchor absent false …`. Record the manifest's sha256: it is `<handoff>` for any rollback.
- **Stop if:** integrity is not `ok`, `rsync` reports an error, or the manifest refuses.
- **Rollback:** R-D.

#### D3b. Re-check the manifest against the live tree

```sh
$NEW manifest check --manifest $SNAP/d3-manifest.json --old-home ~/.cerberus --old-db "$OLD_DB"
```

- **Expect:** `the old tree matches the manifest`.
- **Stop if:** any mismatch.
- **Rollback:** R-D.

#### D3c. Re-derive the D1 list from the snapshot [item 3]

The D1 candidates (`$RB/d1-down-autorestart.txt`), minus the snapshot's pause set and minus `sessions.json`, must be
exactly the D1 list less what D1 paused.

```sh
ls $SNAP/cerberus-home | sed -n 's/^paused\.//p' | sort > $RB/d3-paused.txt
jq -r '.sessions[]' ~/.cerberus/standby.d/sessions.json | sort > $RB/d3-sessions.txt
sort $RB/d1-down-autorestart.txt | comm -23 - $RB/d3-paused.txt | comm -23 - $RB/d3-sessions.txt > $RB/d3-down-autorestart.txt
diff $RB/d1-reviewed-unpaused.txt $RB/d3-down-autorestart.txt
```

`$RB/d1-reviewed-unpaused.txt` is the D1 list less the sessions paused at D1.

- **Expect:** no difference.
- **Stop if:** any difference (plan rev 5).
- **Rollback:** R-D.

### D4. Stop new; move its observe data aside

```sh
$LEGACY resource stop cerberus-substrate --ack
$LEGACY resource status cerberus-substrate
mv $DATA $RB/observe-data
```

- **Expect:** `stopped`; the stop recorded in the standby chain only (`~/.cerberus/standby.d/audit/`), the main
  chain unchanged; `$DATA` no longer exists.
- **Stop if:** new is still running.
- **Rollback:** R-D.

### D5. Migrate

#### D5a. `migrate-from` [item 10]

```sh
$NEW migrate-from --old-home $SNAP/cerberus-home --old-db $SNAP/main.db --manifest $SNAP/d3-manifest.json -o json > $RB/d5-migrate-report.json
$NEW migrate-from --old-home $SNAP/cerberus-home --old-db $SNAP/main.db --manifest $SNAP/d3-manifest.json
```

The second run is the human-readable report of the same refusal or a refusal of a non-empty data directory: read the
JSON one.

- **Expect:** every store with its treatment, counts before and after equal, chain verification passing,
  `source_unchanged: true`, the accepted schema set (O5), no pause target naming no resource (D2b removed the
  debris), `reservations_without_receipt` reviewed, `config.yaml` with no `resources:` or `projects:`.
- **Stop if:** any refusal or difference. A refusal leaves the data directory absent: fix the cause, then run again.
  On a second attempt after a rollback, a refusal that the keychain already holds a different anchor item for
  `$DATA/audit` is the first attempt's: R-A.
- **Rollback:** R-D.

#### D5b. Digest key, before the first supervise start [item 4]

```sh
sha256sum $SNAP/cerberus-home/audit/.digest_key $DATA/audit/.digest_key
$NEW audit verify
```

- **Expect:** the two sha256 values are equal; `audit verify` passes on the migrated chain against the new anchor.
- **Stop if:** the hashes differ (every resource would look changed; new also refuses supervise mode with migrated
  digests under another key), or the chain fails.
- **Rollback:** R-D.

#### D5c. Config fragment and public name [item 4]

Merge `$DATA/migration/config-fragment.yaml` (old `config.yaml`, `events.yaml` and `connector-config.yaml` as config
keys) into `$OVERRIDE` by hand, and set `cerberus.unit_path` to the A4 capture (O8): old's `config.yaml` has no
PATH, so the fragment does not carry it. The fragment carries `web.public_url` as a comment: put that origin in
`identity.allowed_origins` and set `identity.trusted_proxy: true`.

New always refuses a request whose `Host` is not allowed (403 `host_not_allowed`, plan 9.2; `httphost`'s Host check,
on by default). The allowed names are the loopback names and addresses, the host of each `identity.allowed_origins`
entry (so the public name is allowed by the origin alone), and any extra name in `httphost.allowed_hosts`. Nothing
else is needed for the console's public name; `httphost.check_host: false` is refused at start.

```text
cerberus:
  unit_path: <the A4 capture, $RB/old-daemon-path>
identity:
  allowed_origins: ["https://<public-name>"]
  trusted_proxy: true
```

```sh
cat $DATA/migration/config-fragment.yaml
cat $RB/old-daemon-path
$NEW config
$NEW config validate
```

- **Expect:** the resolved config shows the old values under `cerberus.*` (host monitor, build, connectors, event
  export off), `mode: observe` still, `self_resource_id: cerberus-substrate`, `unit_path` equal to
  `$RB/old-daemon-path`, and the public origin equal to the old
  `web.public_url`. At D7 new's log line `cerberus host check` lists `<public-name>` in `allowed_hosts`.
- **Stop if:** an unknown key, `unit_path` unset or different from `$RB/old-daemon-path`, a value that differs from the old one, or a public name that is not `<public-name>`.
- **Rollback:** R-D.

### D6. Offline identity and keys [items 5, 6]

New is stopped. The owner types the password at a terminal; nothing else does. Key names set the audit channel:
`cerberus-cli` records as `cli`, `cerberus-mcp` as `mcp_stdio`, any other name as `api`. Use these names exactly. No
key's scopes are refused: scopes are the operator's choice (plan decision 0.1, revision 12). **Recommended, not
required:** do not grant `cerberus.approve` to agent keys (`cerberus-mcp`, and any key an agent can read, `cerberus-cli`
included when agents run the CLI) unless the
operator wants agents to approve; a key holding it can decide approvals and meet owner operations' approval step on
any surface. `cerberus.approvals.allow_self_approval` (default `true`) decides whether such a key may approve what it
asked for itself; set it `false` to require a second principal. S4: slice 6 is merged, so client keys may be minted
now. The tachyon, tether-sysop and hadron lines are deferred with O1, O2 and O7 to CW-20261201-0008: skip them in
this window.

```sh
$NEW identity setup --username <owner>
$NEW identity key create --name cerberus-cli --scope cerberus.read,cerberus.operate,cerberus.admin --out ~/.config/cerberus/cli.key
$NEW identity key create --name cerberus-mcp --scope cerberus.read,cerberus.operate,cerberus.admin --out ~/.config/cerberus/mcp.key
# Deferred to CW-20261201-0008 (O1, O2, O7): the tachyon, tether-sysop and hadron keys are not minted in this window.
stat -c '%a %U %n' ~/.config/cerberus/cli.key ~/.config/cerberus/mcp.key
```

One more `key create` per other machine caller in plan 6 (O7; deferred to CW-20261201-0008).

- **Expect:** the owner created; each key file mode `600`, owned by the operator.
- **Stop if:** any refusal; a key file with another mode.
- **Rollback:** R-D.

### D7. Hand over

Edit `$OVERRIDE`: `mode: supervise`.

New's first monitor pass runs as it starts, before any scripted apply: it starts the down, unpaused `auto_restart`
sessions D1b reviewed, and any session in `sessions.json` that is also `auto_restart` (parity: old does the same on
any restart). An apply of a session that is already running answers `already running` and changes nothing. So the
step applies only the listed sessions that are not running yet, and then checks the state, not the apply's answer.

```sh
$LEGACY resource apply cerberus-substrate --ack
$LEGACY resource status cerberus-substrate
curl -fsS $API/healthz
tail -n 100 ~/.cerberus/apps/cerberus/cerberus-substrate/logs/stderr.log
jq -r '.sessions[]' ~/.cerberus/standby.d/sessions.json | sort > $RB/d7-sessions.txt
$NEW resource list -o json > $RB/d7-before-apply.json
jq -r '.[] | select(.status=="running") | .id' $RB/d7-before-apply.json | sort | comm -23 $RB/d7-sessions.txt - > $RB/d7-to-apply.txt
while read -r id; do $NEW resource apply "$id" --ack; done < $RB/d7-to-apply.txt
sleep 30
$NEW resource list -o json > $RB/d7-resource-list.json
jq -r '.[] | select(.status=="running") | .id' $RB/d7-resource-list.json | sort | comm -23 $RB/d7-sessions.txt -
jq -r '.[] | select(.status=="running") | .id' $RB/d7-resource-list.json | sort | comm -23 $RB/d1-reviewed-unpaused.txt -
```

- **Expect:** `running`; health ok; the log shows `mode=supervise`, the self check passing on `$SHADOW_UNIT`,
  plugins loaded and the host monitor started; `d7-to-apply.txt` holds the listed sessions the monitor did not
  start, each applied (an `already running` answer is the monitor getting there first, not a failure); after one
  monitor interval (30 s) the two `comm` lines print nothing: every session in `sessions.json` and every session D1b
  left unpaused runs under new.
- **Stop if:** new refuses supervise mode (a digest key fingerprint mismatch, a self check failure), a plugin fails to
  load, or either `comm` line prints a session.
- **Rollback:** from here on, R-DE.

### D8. The CLI on `PATH`

```sh
ln -s "$NEW" <cli-dir>/.cerberus.next
mv -T <cli-dir>/.cerberus.next <cli-on-path>
readlink -f "$(command -v cerberus)"
$NEW whoami
```

- **Expect:** the resolved path is `$NEW`'s target; `whoami` shows the `cerberus-cli` key as an agent via `cli`.
- **Stop if:** either differs.
- **Rollback:** R-DE (step 6 restores the old CLI from `$RB`).

### D9. Clients, then verification [item 11]

Steps 1 to 4 are deferred to CW-20261201-0008 (O1 to O4); skip them in this window.

1. tachyon (O1): `CERBERUS_ADDR=http://127.0.0.1:4786/api` and `CERBERUS_TOKEN_FILE=<tachyon-key-file>`, applied by
   its owner.
2. tether sysop (O2, tether#571): base URL `http://127.0.0.1:4786/api` and `<sysop-key-file>`, deployed by its owner.
3. The console proxy (O4): `<public-name>` to `127.0.0.1:4786`. The override already carries the public name in the
   allowed hosts and `identity.trusted_proxy: true` (D5c).
4. The backup job (O3): its path list gains `$DATA` and `~/.config/cerberus/`.
5. **The owner reloads the Tether hub.** Not a gateway restart: restarting the gateway's cerberus entries can leave a
   hub-facing origin marked failed with no retry.
6. Section 11, all ten checks.
7. Lift the freeze.

Old stays running in standby: it owns `$SHADOW_UNIT` and can stop, start or roll back new. Its only writes go to the
standby chain.

- **Stop if:** any section 11 check fails.
- **Rollback:** R-DE.

## 8. Phase E: soak (at least 7 days)

New supervises. Every day:

### E1. Daily checks [item 17]

```sh
$NEW audit verify
$LEGACY audit verify
$NEW manifest check --manifest $SNAP/d3-manifest.json --old-home ~/.cerberus --old-db "$OLD_DB"
$NEW resource list -o json > $RB/e-resource-list-<date>.json
jq -r '.[] | select(.operator_stopped) | .id' $RB/e-resource-list-<date>.json
systemctl --user show -p Id -p ActiveEnterTimestamp <workload-unit>
test -f "$OLD_DB"
sqlite3 "file:$OLD_DB?mode=ro" "select count(*), max(ts) from host_samples"
test -f "$DATA/cerberus.db"
sqlite3 "file:$DATA/cerberus.db?mode=ro" "select count(*), max(ts) from host_samples"
```

`ActiveEnterTimestamp` for every workload unit, compared with the list taken at D9; `$SHADOW_UNIT` and units the owner
restarted are excluded.

- **Expect:** both chains verify; the old tree still matches the manifest; the pause set is as expected; no
  unexpected restart; host rows grow on new only (old's count and newest `ts` unchanged since D3).
- **Stop if:** any of these fails. The Cerberus Lead and the owner decide between a fix and R-DE.
- **Rollback:** R-DE.

## 9. Phase F: retire old and re-home new (the Cerberus Lead)

### F1. Stop and disable old

```sh
systemctl --user disable --now $DAEMON_UNIT $CONSOLE_UNIT
systemctl --user is-active $SHADOW_UNIT
```

Unit files and `$LEGACY` are kept.

- **Expect:** old's daemon and console inactive and disabled; new still `active`.
- **Stop if:** new is not active.
- **Rollback:** `systemctl --user enable --now $DAEMON_UNIT` (old starts in standby) and the console; R-DE stays
  available.

### F2. Archive `standby.d` and import it

Old must be stopped first (F1): a running old keeps its `standby.d` files open and goes on appending to them after
the move, into the archive.

```sh
systemctl --user is-active $DAEMON_UNIT
mv ~/.cerberus/standby.d <old-tree-archive>/standby.d
$NEW import-standby --from <old-tree-archive>/standby.d -o json > $RB/f2-import-standby.json
```

- **Expect:** `is-active` prints `inactive`; the sidecar under `$DATA/sidecar/standby/`; the chain verifies; each standby verb record reports
  `main`, `standby` or `both`; `sessions.json` parses.
- **Stop if:** old's daemon is active, or the import refuses (`import-standby refused; nothing was imported`, with
  the reason in the report).
- **Rollback:** move `standby.d` back (the sidecar is read-only and harmless).

### F3. Re-home on the canonical unit [item 2]

`self_resource_id` and the registration change in this one step: a new start under `$DAEMON_UNIT` with the old id,
or before `cerberus-daemon` is registered, refuses (tested).

```sh
$NEW resource list -o json > $RB/f3-resource-list.json
jq -r '.[] | select(.id!="cerberus-daemon") | select(.id|test("^cerberus")) | .id' $RB/f3-resource-list.json
systemctl --user stop $SHADOW_UNIT
$NEW deregister cerberus-substrate
gh api 'repos/hollis-labs/cerberus/contents/deploy/cerberus-daemon.cerberus.yaml?ref=<sha>' -H 'Accept: application/vnd.github.raw' > $RB/cerberus-daemon.cerberus.yaml.in
sed "s|<OLD_DAEMON_PATH>|$(cat $RB/old-daemon-path)|" $RB/cerberus-daemon.cerberus.yaml.in > ~/.config/cerberus/cerberus-daemon.cerberus.yaml
! grep -q '<OLD_DAEMON_PATH>' ~/.config/cerberus/cerberus-daemon.cerberus.yaml
$NEW validate ~/.config/cerberus/cerberus-daemon.cerberus.yaml
$NEW register ~/.config/cerberus/cerberus-daemon.cerberus.yaml
```

Edit `$OVERRIDE`: `self_resource_id: cerberus-daemon`.

New's own `PATH` on the canonical unit is `$NEW`'s directory, then `$RB/old-daemon-path`, as on the shadow unit (O8;
workload units keep getting `cerberus.unit_path`). The public drop-in from `deploy.yaml` sets none, and the phase B
drop-in may carry `$LEGACY`'s directory first, so write a private drop-in that sorts after the B one:
`~/.config/systemd/user/$DAEMON_UNIT.d/zz-cerberus-substrate-path.conf`.

```text
[Service]
Environment=PATH=%h/.local/libexec/cerberus-substrate:<OLD_DAEMON_PATH>
```

```sh
printf '[Service]\nEnvironment=PATH=%s:%s\n' "$(dirname "$NEW")" "$(cat $RB/old-daemon-path)" > ~/.config/systemd/user/$DAEMON_UNIT.d/zz-cerberus-substrate-path.conf
fleet-install deploy cerberus-substrate --run <run-id> --repo hollis-labs/cerberus --build-app cerberus --target linux-canonical --dry-run
fleet-install deploy cerberus-substrate --run <run-id> --repo hollis-labs/cerberus --build-app cerberus --target linux-canonical
systemctl --user enable $DAEMON_UNIT
systemctl --user show -p ExecStart -p Environment $DAEMON_UNIT
systemctl --user show -p Environment --value $DAEMON_UNIT | tr ' ' '\n' | sed -n 's/^PATH=//p' | diff - <(echo "$(dirname "$NEW"):$(cat $RB/old-daemon-path)")
systemctl --user cat $DAEMON_UNIT | grep -E '^Standard(Output|Error)='
tail -n 100 ~/.cerberus/logs/systemd-stderr.log
systemctl --user disable $SHADOW_UNIT
mv ~/.config/systemd/user/$SHADOW_UNIT $RB/
systemctl --user daemon-reload
```

- **Expect:** the `jq` line lists no other resource that installs as `$DAEMON_UNIT` (the repository's
  `cerberus-daemon-service`, if registered, does: deregister its owner first, with the owner's agreement); the deploy
  backs up `cerberus.db`, writes `zz-cerberus-substrate.conf`, reloads the user manager, restarts `$DAEMON_UNIT` and
  passes health; `ExecStart` is `$NEW serve`; the unit's `PATH` is `$NEW`'s directory followed by `$RB/old-daemon-path`
  (the `diff` prints nothing; the B drop-in's `PATH` is overridden, and that drop-in stays for the rollback, O8); the unit
  `cerberus install` wrote appends its output to `~/.cerberus/logs/systemd-stdout.log` and `systemd-stderr.log` (the
  `cat` line names them; read the one it names if it differs), and that log shows `self=cerberus-daemon` and
  `unit=com.hollis-labs.cerberus.service`; plugins and dev sessions back within 30 s.
- **Stop if:** the self check refuses, health fails, the unit's `PATH` is not `$NEW`'s directory followed by
  `$RB/old-daemon-path`, or a plugin or session does not come back.
- **Rollback:** R-F.

From here on Cerberus is upgraded by `fleet-install` (`--target linux-canonical`), never by itself, and the
self-guard stays.

### F4. Merge

**Done early.** #136 merged `substrate-port` into `main` on 2026-12-01 (4e8cbd3), before phase B; #139 followed
(1450b8c). Nothing deploys from `main` on its own, so the live host was unaffected. What this step also says still
holds:

`substrate-port` is merged into `main` through @substrate-manager. `~/.cerberus` stays as the adopted root. Moving
its directories out is follow-up work, one unit at a time. Old's files, `$LEGACY`, `$SNAP` and `$RB` are kept until
acceptance plus 30 days; the owner decides when to delete them.

Then run section 11 again (after-F form).

## 10. Rollback (plan 8)

Each row of plan 8 as steps. A rollback is a decision of the Cerberus Lead with the owner.

### R-B. From phase B

```sh
rm ~/.config/systemd/user/$DAEMON_UNIT.d/legacy-pin.conf ~/.config/systemd/user/$CONSOLE_UNIT.d/legacy-pin.conf
systemctl --user daemon-reload
systemctl --user restart $DAEMON_UNIT $CONSOLE_UNIT
systemctl --user show -p ExecStart $DAEMON_UNIT
```

- **Expect:** old runs the untouched installed binary again (`ExecStart` as in `$RB/b1-units.txt`).

### R-C. From phase C

```sh
$LEGACY resource stop cerberus-substrate --ack
$LEGACY deregister cerberus-substrate
mv $DATA $RB/observe-data-rolled-back
```

- **Expect:** `$SHADOW_UNIT` inactive; `cerberus-substrate` gone from `$LEGACY registry list`; old untouched.

### R-D. From D, before step 7

```sh
rm ~/.cerberus/standby
until ! $LEGACY daemon status | grep -q 'standby'; do sleep 1; done
systemctl --user start $CONSOLE_UNIT
$LEGACY daemon status
```

- **Expect:** old restarts its loops and plugins and starts the sessions in `sessions.json`; its state is as at D2.
  New stays stopped; whatever `migrate-from` or D6 wrote in `$DATA` is left for the decision (a second attempt moves
  it aside: R-A).

### R-DE. From D step 7 to the end of E [items 8, 14, 16]

0. **Parse checks** [item 8]. Each in-place file new may have edited must still parse with the old binary.

   ```sh
   $LEGACY host list
   $LEGACY host history <name>
   $NEW export-legacy --check-legacy-files --d3-copy $SNAP
   ```

   `host history` for each host new edited (`hosts.history.jsonl*`). `plugin-connectors.json` is held in old's memory
   from before D, so no `$LEGACY` verb parses it: `--check-legacy-files` compares it with the D3 copy and, if it
   changed, parses it with old's decoder outside any daemon. **Any parse error stops the rollback for a decision.**
1. Stop new through old (the standby chain records it; new stops its plugins and dev sessions).

   ```sh
   $LEGACY resource stop cerberus-substrate --ack
   ```

2. Stop old's daemon [item 14]. Workloads keep running (every resource unit is independent of the daemon). Old loads
   the approvals chain, `applied.json` and the overview state once at start, so it must not outlive the export.

   ```sh
   systemctl --user stop $DAEMON_UNIT
   ```

3. Export [item 16]. It refuses while old's daemon lock is held, and fails closed on any D3 manifest mismatch. It
   opens `daemon.lock` read-only and never creates it.

   ```sh
   $NEW export-legacy --since $SNAP/d3-manifest.json -o json > $RB/rde-export-report.json
   ```

   - **Expect:** exit 0; the report's lock line says `absent` (old's daemon is stopped); it states the exported
     approvals head (seq and hash) and the sha256 of `runtime/applied.json`. Exit 3 means only the class B step is
     pending: finish it later with `--only telemetry` (old runs without those rows meanwhile).
   - **Stop if:** exit 1 (a refusal names the first mismatch). A crash mid-append: R-X.
4. Start old (the flag is still present, so it starts in standby) and check [item 14].

   Old answers on its socket a moment (0.2 to 0.4 s seen) before `daemon status` reports standby, so wait for it.

   ```sh
   systemctl --user start $DAEMON_UNIT
   until $LEGACY daemon status | grep -q 'standby'; do sleep 1; done
   $LEGACY daemon status
   $LEGACY audit verify
   tail -n 1 ~/.cerberus/approvals/events.jsonl
   sha256sum ~/.cerberus/runtime/applied.json
   ```

   - **Expect:** standby; `audit verify` passes; the last approvals record's seq and hash are the report's exported
     head (the chain continues from it); `applied.json`'s sha256 is the report's.
   - **Stop if:** any mismatch: stop the rollback for a decision.
5. Leave standby: old restarts its loops and plugins and starts exactly the sessions in `sessions.json`.

   ```sh
   rm ~/.cerberus/standby
   until ! $LEGACY daemon status | grep -q 'standby'; do sleep 1; done
   ```

6. Repoint the CLI on `PATH` to the legacy binary (the B1 copy is the rollback copy; `$LEGACY` is the pinned one).

   ```sh
   ln -s "$LEGACY" <cli-dir>/.cerberus.next
   mv -T <cli-dir>/.cerberus.next <cli-on-path>
   ```

7. Revert the section 6 client changes: tachyon, tether sysop, the proxy entry (their owners, O1, O2, O4); the backup
   job keeps the extra paths.
8. Start the old console.

   ```sh
   systemctl --user start $CONSOLE_UNIT
   $LEGACY resource list -o json > $RB/rde-resource-list.json
   ```

   - **Expect:** no `os_service` workload restarted (`ActiveEnterTimestamp` unchanged); old supervises.

Approvals new decided (its grant proof, or the older owner-session proof) are not honoured by old (it expects its passkey proof): an
operation approved under new is approved again under old. This fails closed.

### R-F. After F [items 8, 14]

New runs on `$DAEMON_UNIT` through the `fleet-install` drop-in, so the order matters.

a. Record new's running dev sessions.

   ```sh
   $NEW resource list -o json > $RB/rf-resource-list.json
   jq -r '[.[] | select(((.mode // "dev_session")=="dev_session") and .status=="running") | .id]' $RB/rf-resource-list.json > $RB/rf-sessions.json
   ```

b. R-DE step 0, the parse checks of the three in-place files.

   ```sh
   $LEGACY host list
   $LEGACY host history <name>
   $NEW export-legacy --check-legacy-files --d3-copy $SNAP
   ```

c. Stop the canonical unit (new stops its plugins and dev sessions in the plan 4.4 order; `os_service` workloads keep
   running).

   ```sh
   systemctl --user stop $DAEMON_UNIT
   ```

d. Remove the `fleet-install` drop-in and F3's private `PATH` drop-in, so `$DAEMON_UNIT`'s `ExecStart` is `$LEGACY` again (the B drop-in). Do not
   start it yet.

   ```sh
   mv ~/.config/systemd/user/$DAEMON_UNIT.d/zz-cerberus-substrate.conf $RB/
   mv ~/.config/systemd/user/$DAEMON_UNIT.d/zz-cerberus-substrate-path.conf $RB/
   systemctl --user daemon-reload
   systemctl --user show -p ExecStart $DAEMON_UNIT
   ```

d2. Confirm no process holds new's data dir lock (the database open lock), so no stray new process runs alongside
   old. If one does, stop it before going on.

   ```sh
   fuser -v $DATA/*.open.lock
   lsof $DATA/*.open.lock
   ```

   - **Expect:** both print nothing.

e. Prepare standby for old. `standby.d/` was archived at F2, so create it fresh; write `sessions.json` from (a) in old's
   format, mode 0600, and validate it (old's `WriteSessionsOnce` is `O_EXCL`, so it keeps a pre-written file and starts
   exactly those sessions at `rm standby`; a malformed file starts none). Write the flag naming `cerberus-substrate`
   (old accepts any id-shaped first line without a registry lookup; with that resource gone, standby allows reads
   only).

   ```sh
   install -d -m 0700 ~/.cerberus/standby.d
   jq -n --arg t "$(date -u +%Y-%m-%dT%H:%M:%SZ)" --slurpfile s $RB/rf-sessions.json '{written_at:$t, sessions:$s[0]}' > ~/.cerberus/standby.d/sessions.json
   chmod 0600 ~/.cerberus/standby.d/sessions.json
   jq -e '(.written_at|type=="string") and (.sessions|type=="array")' ~/.cerberus/standby.d/sessions.json
   echo cerberus-substrate > ~/.cerberus/standby
   ```

f. Then R-DE steps 3 to 8: export-legacy, start old's daemon (it starts in standby and rereads state) with the step 4
   checks, `rm ~/.cerberus/standby`, repoint the CLI, revert the client changes, and re-enable and start old's console
   unit (disabled at F1). With `cerberus-substrate` deregistered at F3, the flag names an absent resource: old
   still enters standby (reads only), but `daemon status` reports it only a moment after the socket answers, hence
   the `until` line.

   ```sh
   $NEW export-legacy --since $SNAP/d3-manifest.json -o json > $RB/rf-export-report.json
   systemctl --user enable --now $DAEMON_UNIT
   until $LEGACY daemon status | grep -q 'standby'; do sleep 1; done
   $LEGACY daemon status
   $LEGACY audit verify
   rm ~/.cerberus/standby
   systemctl --user enable --now $CONSOLE_UNIT
   ```

### R-A. A second attempt after a rollback

After R-D or R-DE the window can be run again from D2. The first attempt's data directory is moved aside (D4, or here
if new is already stopped), but the keychain still holds the first attempt's audit anchor item for `$DATA/audit`
(service `cerberus-audit-anchor`): moving a directory does not move a keychain item. `migrate-from` refuses a
different item there by default. On the retry, name that one item with `--replace-stale-anchor`: it is replaced only
when the account is exactly the run's `$DATA/audit` and `$DATA` is absent or empty, so no chain still anchored there
can be orphaned; the report records the replaced head (`audit.replaced_stale_anchor`, seq and hash), and a failed run
puts the item back. Nothing else in the keychain is touched (old's anchor, under `~/.cerberus/audit`, is read only).

```sh
test ! -e $DATA
$NEW migrate-from --old-home $SNAP/cerberus-home --old-db $SNAP/main.db --manifest $SNAP/d3-manifest.json --replace-stale-anchor $DATA/audit -o json > $RB/d5-migrate-report.json
jq '.audit.replaced_stale_anchor, .result' $RB/d5-migrate-report.json
```

`$SNAP` is the second window's own snapshot (D3 again), and `$RB` its own rollback directory.

- **Expect:** `test` succeeds (D4 moved the first attempt's data aside); the report shows the replaced head and
  `migrated`; then D5b onwards as in the first attempt (D6 creates the owner again on the new data directory).
- **Stop if:** any other refusal, or the replaced account is not `$DATA/audit`.

### R-X. `export-legacy` crashed mid-append [item 15]

`export-legacy` fails closed: a store it interrupted may have each of its files in either state, and anything else
refuses. Recovery is manual and simple: put the old files back as D3 copied them, then run the export again from the
beginning. Old's daemon stays stopped throughout.

```sh
systemctl --user is-active $DAEMON_UNIT
rsync -a --exclude=.lock $SNAP/cerberus-home/audit/ ~/.cerberus/audit/
rsync -a $SNAP/cerberus-home/approvals/events.jsonl ~/.cerberus/approvals/events.jsonl
rsync -a $SNAP/cerberus-home/runtime/applied.json ~/.cerberus/runtime/applied.json
rsync -a $SNAP/cerberus-home/state/ ~/.cerberus/state/
mv $DATA/migration/export-state.json $RB/export-state.json.crashed
$NEW manifest check --manifest $SNAP/d3-manifest.json --old-home ~/.cerberus --old-db "$OLD_DB"
$NEW export-legacy --since $SNAP/d3-manifest.json -o json > $RB/rx-export-report.json
```

Also restore, the same way, `brakes/events.jsonl`, the `paused*` markers and the `credential-issuance/<id>/` receipt
files if the report or the crash names them. A month file of `audit/` that D3 did not copy (a rollover the export
created) is moved to `$RB`.

- **Expect:** `is-active` prints `inactive`; the manifest check matches; the export completes (exit 0 or 3).
- **Stop if:** the manifest still mismatches. If the audit anchor had already moved, the check names it: that is an
  owner decision (the anchor is moved back only by an owner-approved `audit reanchor`), never a manual keyring edit.

### R-S. Brakes and break glass during the window [item 9]

New's brakes are lifted and suspensions reset by a caller holding `cerberus.approve` (on any surface), or by the CLI
with an approval that a holder of `cerberus.approve` decided.

```sh
$NEW lockdown --off
$NEW lockdown --off --approval <approval-id>
$NEW breaker reset <suspension-id> --approval <approval-id>
```

- **Expect:** with a CLI key that does not hold `cerberus.approve` (the D6 default), without `--approval`,
  `approval_pending` naming the approval and the console link; after a holder of `cerberus.approve` approves it (the
  console, `cerberus approvals approve`, or MCP), the `--approval` form completes.

## 11. Live verification (plan 9; D9, and again after F)

After F, read `$SHADOW_UNIT` as `$DAEMON_UNIT`, drop the old-socket check in V2, and do V10 with `systemctl`.

### V1. Health, setup, session cookie

```sh
curl -s -o /dev/null -w '%{http_code}\n' $API/healthz
curl -s -o /dev/null -w '%{http_code}\n' https://<public-name>/healthz
curl -s https://<public-name>/api/setup
curl -s -o /dev/null -w '%{http_code}\n' -X POST -H 'Content-Type: application/json' -d '{}' https://<public-name>/api/setup
```

Then sign in at `https://<public-name>/` in a browser and read the session cookie's flags.

- **Expect:** 200, 200; `setup_required: false`; 403 `setup_offline` (a POST with no JSON body is 400
  `invalid_request` since the Substrate pin of 2026-11-30, so the check sends `{}`); the cookie is `HttpOnly`, `Secure` and `SameSite`, set through the
  public name (never loopback alone).

### V2. Refusals

```sh
curl -s -o /dev/null -w '%{http_code}\n' $API/api/resources
curl -s -o /dev/null -w '%{http_code}\n' -X POST -H "Authorization: Bearer $(cat <sysop-key-file>)" $API/api/resources/<non-critical-id>/remove
curl -s -o /dev/null -w '%{http_code}\n' -H 'Host: unknown.invalid' -H "Authorization: Bearer $(cat ~/.config/cerberus/cli.key)" $API/api/resources
curl -s -o /dev/null -w '%{http_code}\n' -X POST -H "Authorization: Bearer $(cat ~/.config/cerberus/cli.key)" $API/api/approvals/<approval-id>/decide
curl -s -o /dev/null -w '%{http_code}\n' -X POST -H "Authorization: Bearer $(cat ~/.config/cerberus/mcp.key)" $API/api/approvals/<approval-id>/decide
$NEW audit tail -n 20
curl -s --unix-socket ~/.cerberus/cerberus.sock -X POST http://localhost/resources/<non-critical-id>/reload
```

Before `audit tail`, make one read through a `cerberus mcp` stdio child (any MCP host's `cerberus_resource_list`).

- **Expect:** 401; 403 (the sysop key lacks `cerberus.admin`; skip the line while O2 is deferred); 403
  `host_not_allowed` (the Host check, D5c); 403; 403 (neither key holds `cerberus.approve` as minted at D6; if the
  operator granted it to one, skip that line, which would decide the approval); the stdio read recorded with channel
  `mcp_stdio`; old's socket answers the standby error naming the new CLI.

### V3. Same resources, same pause set, nothing changed

```sh
$NEW resource list -o json > $RB/v3-resource-list.json
diff <(jq -S 'map({id,status,operator_stopped})' $RB/d1-resource-list.json) <(jq -S 'map({id,status,operator_stopped})' $RB/v3-resource-list.json)
```

- **Expect:** equal to the D1 list (less the D1 pauses, which show `operator_stopped`: new reports the pause marks as
  old does, `legacy-routes.md` 6.3); no resource reported as changed;
  no unit rewritten, no restart.

### V4. One owner-chosen write

```sh
$NEW resource stop <non-critical-id> --ack
$NEW resource apply <non-critical-id> --ack
$NEW audit verify
$NEW manifest check --manifest $SNAP/d3-manifest.json --old-home ~/.cerberus --old-db "$OLD_DB"
```

- **Expect:** both recorded in new's audit; `audit verify` passes across the old head into new's records against the
  new anchor; the old main chain unchanged.

### V5. One approval through the console's public name

The owner picks a gated plan. The first run answers `approval_pending`; the owner approves it at
`https://<public-name>/approvals?id=<approval-id>` (while O4 is deferred, at the console's loopback address); the second
run completes. The V2 key attempts on the decide route were refused for keys without `cerberus.approve`.

```sh
$NEW resource deploy <gated-id> --ack
$NEW approvals show <approval-id>
$NEW resource deploy <gated-id> --ack --approval <approval-id>
```

### V6. Tether gateway

After the hub reload: the MCP tool `tether_gateway_status` shows the hub's origins connected; one MCP tool call through
the restarted gateway entry succeeds; `cerberus_approval_decide` is refused unless the `cerberus-mcp` key holds
`cerberus.approve`.

### V7. tachyon and tether sysop

Deferred to CW-20261201-0008 (O1, O2): skip in this window.

```sh
curl -s -o /dev/null -w '%{http_code}\n' -H "Authorization: Bearer $(cat <tachyon-key-file>)" $API/api/hosts
curl -s -o /dev/null -w '%{http_code}\n' -H "Authorization: Bearer $(cat <sysop-key-file>)" $API/api/resources/<non-critical-id>/status
```

- **Expect:** 200 and 200; then tachyon's machine sync and one sysop resource action succeed, run by their owners.

### V8. Outpost and a credentialed connector

```sh
$NEW host probe <outpost-host>
$NEW connectors plugin managed health <plugin-id>
```

- **Expect:** the probe succeeds through the outbound client (token file read in place); the credentialed health op
  succeeds (keyring in place).

### V9. Plugins and sessions under new

```sh
ps --ppid "$(systemctl --user show -p MainPID --value $SHADOW_UNIT)" -o pid,cmd
ps --ppid "$(systemctl --user show -p MainPID --value $DAEMON_UNIT)" -o pid,cmd
$NEW resource list -o json > $RB/v9-resource-list.json
```

- **Expect:** every plugin is a child of new and none of old; the sessions in `sessions.json` are running under new.

### V10. SIGTERM to new

```sh
$LEGACY resource stop cerberus-substrate --ack
tail -n 50 ~/.cerberus/apps/cerberus/cerberus-substrate/logs/stderr.log
$LEGACY resource apply cerberus-substrate --ack
```

After F: `systemctl --user restart $DAEMON_UNIT`, and read `~/.cerberus/logs/systemd-stderr.log` (F3).

- **Expect:** new stops within its grace in the plan 4.4 order; no workload unit restarted (`ActiveEnterTimestamp`
  unchanged); new back and healthy.
