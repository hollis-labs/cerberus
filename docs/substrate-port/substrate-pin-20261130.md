# Substrate pin of 2026-11-30

The port moves from Substrate `035e0d335dee` (2026-11-14) to Substrate main `147f32dc0b5f` (2026-11-30), and takes
the libs versions the BOM at that commit lists. Substrate has no tag after v0.1.0, so the target is main. The two
commits after `786189ce2e4c` (the main the research named) touch only the separate `folio` module: the root module,
its BOM and the generated wiring are the same.

## Versions

| Module | From | To |
|---|---|---|
| `hollis-labs/substrate` | `v0.1.1-0.20261114213855-035e0d335dee` | `v0.1.1-0.20261130200758-147f32dc0b5f` |
| `libs/core/util` | v0.6.0 | v0.11.1 |
| `libs/mcp/plugin-mcp` | v0.6.0 | v0.10.0 |
| `libs/security/auth` | v0.3.1 | v0.4.0 |
| `libs/harness/core` | v0.16.0 | `v0.17.1-0.20261119210534-e787671699c2` |
| `libs/mesh/core` (indirect) | v0.10.0 | v0.11.0 |
| `libs/ui/ui-go` (indirect) | v0.4.0 | v0.5.0 |
| `libs/core/store`, `security/secrets`, `mesh/eventbus`, `app/app-host`, `core/panics` | unchanged | unchanged |

New indirect requirements arrive with the identity module (go-webauthn, rsc.io/qr, OpenTelemetry API packages and
`libs/security/redact`). No new direct module. The BOM now lists `libs/mesh/eventbus`, which closes that gap in
`docs/conversion-notes.md`.

Steps, with the CLI at the pinned version (`go run github.com/hollis-labs/substrate/cmd/substrate@<pin>`, as CI's
pins gate runs it): `go get`, `pins sync --app .`, `go mod tidy`, `pins check --app .` (passes),
`validate -f cmd/cerberus/substrate.yaml` and `generate -f cmd/cerberus/substrate.yaml`. The regenerated
`substrate_wiring.go` is byte for byte the old one: same modules, config and start order.

## What changed, per module the port starts

- **mcp** (with plugin-mcp v0.10.0): `/mcp` accepts only a loopback `Host` and a same-origin or absent `Origin`
  (403 otherwise), unless `mcp.allowed_hosts` / `mcp.allowed_origins` are set. Stdio with local trust refuses to
  start in enforce mode when the local scopes do not cover `mcp.scope`. New: `UseServerOptions`.
- **identity**: tables created by goose migrations 0001 to 0006 (version table `identity_schema`); 0001 is the old
  schema as `IF NOT EXISTS`, so an existing database upgrades in place. Every user has a role in the `default` space
  (owner adds `*`). A key a person made stops when they are disabled and holds no more than they do. New routes:
  self-service keys, TOTP, invites, recovery, passkeys (off without a secure `identity.public_url`); new offline
  verbs `identity setup-link` and `identity recover`. `DELETE /api/identity/keys/{id}` answers 204 for a key already
  revoked (was 404). Cookie-authenticated WebSocket upgrades need this app's `Origin`. `trusted_proxy` believes
  `X-Forwarded-Proto` only from a loopback peer.
- **httphost**: a wrong method on a known path answers 405 with `Allow`. Optional hardening (`Harden`,
  `httphost.allowed_hosts`, `check_host`) is off unless configured. Cerberus turns on the Host check (below).
  - Also met by the cutover: identity's `POST /api/setup` decodes its body before the offline check, so a POST with
    no JSON body is 400 `invalid_request`; `{}` is 403 `setup_offline` (the runbook's V1 sends `{}`).
- **config**: an override map with a non-string key is refused at start.
- **boot, module, apierr, auth, database, health, logging, cli**: no change the port meets.

## What the port adapted

- **Posture instructions** (CW-20261115-0043): `cerberus serve` and `cerberus mcp` pass main's instructions text
  (`internal/mcp.Instructions`, from main) through `mcp.UseServerOptions` before boot. The posture is read once at
  start from the policy files, vouched for by the audit chain under the data directory, as main read it.
- **The Host check is on** (rehearsal fixes, 2026-11-30; plan 4.1 and 9.2): `cerberus serve` sets
  `httphost.check_host: true` and `httphost.allowed_hosts` (the operator's list plus the host of each
  `identity.allowed_origins` entry) before `httphost.Handler`, which then applies `Harden` from config alone: the Host
  check (403 `host_not_allowed`; loopback always passes; a unix-socket request is never checked) with its
  forwarding-header rule, and nothing else. `check_host: false` is refused at start. Tested end to end in
  `TestAuthEnforcedEndToEnd` and in `TestRequireHostCheck`.
- **`/mcp` stays loopback only.** The console is served under its public name by the proxy (plan section 1); MCP
  over HTTP from that name is not a stated requirement, so `mcp.allowed_hosts` is not set. The MCP test now checks
  that a public `Host` and a cross-site `Origin` are refused.
- **Self-service keys** (`POST /api/identity/me/keys`) are added to `api.KeyGuard`'s mint routes. At this pin that
  kept any key made there from holding `*`, `cerberus.*` or `cerberus.approve` (decision 0.1). *Superseded
  2026-11-30 (plan revision 12, authority is grants):* KeyGuard no longer refuses any scope; it keeps the reserved
  key names (`cerberus-cli`, `cerberus-mcp`) to one live key each on all three mint routes.
- **`identity setup-link` and `identity recover`** are data commands (`needsData`), like `setup`: identity's
  `setup_offline` refusal names `setup-link`, so it has to work.
- **No change needed:** the stdio scope check (Cerberus passes read, operate and admin with `mcp.scope:
  cerberus.read`); no port test pins the exact identity route set, the 404 on a revoked key or the SPA on a wrong
  method; the CLI parity tests allow extra verbs; the console's WebSocket-free API is unaffected.

## Identity upgrade in place

Checked in the lab, with both binaries built from this branch (old pin and new) on one scratch data directory:

- The old build made the owner (`identity setup`), a key (`identity key create`) and a key the owner made on the
  console. The database had the identity tables and no `identity_schema`.
- The new build started on it: migrations 0001 to 0006 recorded in `identity_schema`, the new tables created, the
  owner given the `owner` role in `default`. The owner signs in with the old password, and both keys answer
  `/api/whoami` with their scopes. A restart is a no-op.
- Also seen on the new build: `POST /api/identity/me/keys` with `cerberus.approve` is 403 `scope_not_grantable`
  (KeyGuard under decision 0.1; since revision 12 it is granted to a caller that holds it); a
  second delete of a revoked key is 204; `PUT /healthz` is 405; `/mcp` with a public `Host` is 403.
- The old build started again on the migrated directory and still signs in and accepts the key, so a rollback
  across this pin does not need the database restored for identity.

## Deferred (post-adoption improvements in `docs/conversion-notes.md`)

- The rest of `httphost.Harden` (panic guard, body limit, access log, Origin check). Its Host check is adopted
  (above).
- Passkeys and a second-factor policy (`identity.passkeys`, `identity.require_second_factor`, TOTP).
- `identity.Service.WatchKeys` into Cerberus's audit chain.
- MCP over HTTP under the public name (`mcp.allowed_hosts`).
