# Changelog

All notable changes to Cerberus are recorded here.

The format follows [Keep a Changelog](https://keepachangelog.com/en/1.1.0/), and this project uses [Semantic Versioning](https://semver.org/spec/v2.0.0.html). Cerberus is pre-1.0 beta software: minor bumps carry additive surface and may carry breaking changes, and there are no compatibility guarantees yet.

This file is backfilled from the git log on a good-faith basis, not exhaustively. It starts from the `v0.4.0-beta.1` release; the history before it (the service-manager TUI and first MCP server in March 2026, the v2 domain model and connectors, the daemon and hot-reload work) lives in the git log.

## [Unreleased]

### Added

- **Fleet SSH** (proposed v0.6.0-beta.1, 2027-01-02, CW-20270102-0008). Preview and synchronize private SSH access from the host registry plus a private companion `fleet-ssh.yaml` (`hosts.yaml` is unchanged) and verify access between pairs through the CLI, API and MCP.

### Fixed

- **`resource reload` no longer starts stopped/held services.** Systemd, launchd and dev-session reload now refuse when the target resource is not active (requiring an explicit `resource apply`), and a refused reload on a dev session preserves its `pause_state`.
- **Same-port cutovers no longer blocked by stopped `auto_start: false` peers.** Static port-conflict validation (`registry.PortConflicts`) skips resources explicitly marked `auto_start: false`; runtime activation still checks live peers via `registry.AllPortConflicts` and refuses whenever a peer is running, has unknown status, or does not explicitly opt out of auto-start.
- **`resource remove` clears `applied_definitions`.** Removing a local process resource deletes its applied digest row so stale hashes do not linger after cleanup.
- **Clean VCS build stamping (`vcs.modified=false`).** Restored tracked `internal/webui/dist/.gitkeep` so `npm run build` no longer leaves an untracked file before `go build`.

### Added

- **OpenTelemetry: traces, `hollis.*` metrics and Go runtime metrics** through the shared bootstrap (`hotel`, `libs/core/util/otel`). Opt-in like every hollis-labs app: `CERBERUS_OTEL_ENABLED=1` (or `HOLLIS_OTEL_ENABLED`, which wins when set); off by default. One server span and one `hollis.http.request.*` point per request, named and labeled by the route pattern (never the raw path); one `hollis.tool.call.*` point per gated operation outcome (`tool_name` `<connector>.<operation>`, `result` the outcome code). Logs stay on stderr. See `docs/telemetry.md`.

### Changed

- Scope the scratch-home guard to the Cerberus Go module, stopping at nested go.mod boundaries while retaining core package coverage.

- Move Outpost and fleet-install source here from tools with filtered history, retaining independent modules, binaries and deployment cycles. Existing module identities and downstream pins remain pending the portfolio adoption pass.

- Route MCP HTTP authentication through the shared go-mcp provider seam while preserving OAuth validation, discovery and scope enforcement (CW-20261119-0141).

- Bump `libs/security/auth` from v0.1.0 to v0.3.1 (Warden P0 hygiene). v0.2.0+ adds the `Refresher`/`HTTPMinter`, verifier reload and canonical auth-mode spellings; no Cerberus code change was needed.

### Added

- **Deploy outcomes are posted to Ops with ops, workstream and task ids** (CW-20261121-0155). `cerberus resource deploy|reload|apply` (and `ensure-fresh`) take `--ops-id`, `--workstream` and `--task`, resolved flag, then `OPS_ID` / `TETHER_WORKSTREAM_ID` / `TETHER_TASK_ID`, then the `ops.map` mapping for the resource and its project in `events.yaml`. The ids are recorded on the audit record and carried flat on `deploy.state_changed`. An Ops sink posts one `ops_status_post` per outcome (`deployed` to `done`, `deploy_failed` to `blocked`, `rolled_back` to `note`), always, including deploys with no id, with a stable `cerberus-deploy-<operation id>-<kind>` idempotency key; it is best effort and off unless `ops.enabled`. New `cerberus deploy record` reports deploys made outside `resource deploy`. See `docs/ops-deploy-sink.md`.

- **`cerberus fleet audit`: provenance findings across the fleet, reporting only what is new** (CW-20261120-0059). Takes a fresh inventory and reports dirty and unstamped production builds, processes running a replaced binary, builds far behind their default branch, drift across hosts, resources built from a different module than their source dir, `*.cerberus.yaml` copies the registry does not load, and auto_start resources that are not running. Finding IDs are stable, the last run is kept in `~/.cerberus/fleet-audit`, and `--notify-command` runs only when something is new, so a daily timer stays quiet while nothing changes. Installed binaries named as backup copies (`tool.cutover-old`) are no longer reported.

- **`cerberus fleet inventory` and the `cerberus_fleet_inventory` MCP tool: what runs where across the fleet** (CW-20261120-0058). Probes every host in hosts.yaml (the local host in process, others over reach.ssh with a fixed command running a staged probe) and reports each service, container and installed binary with its build and flags, how many commits it is behind its repository's default branch with the merged pull requests it lacks (from local checkouts under `CERBERUS_FLEET_REPO_ROOTS`), and executables that differ across hosts. Served by the daemon at `GET /v1/fleet/inventory`; cached for a minute. `cerberus fleet stage-probe --ack` copies this build to hosts as their probe (an audited write; skips other platforms and hosts already current). A host's `fleet.bin_dirs` label names the binary directories reported there.

- **`cerberus fleet probe`: what runs on a host and what it was built from** (CW-20261120-0057). Reports every running systemd service and container and the installed binaries in `~/.local/bin` (or `--bin-dir`, `CERBERUS_FLEET_BIN_DIRS`) with their build provenance: Go module, VCS revision and time, and whether the tree was dirty; the script and git state for interpreted services; image reference and digests for containers. It flags a process whose executable was replaced on disk after it started (a pending restart), lists distinct child executables such as spawned MCP servers, attributes services to Cerberus resources and GETs their declared health URL. Read-only, never reads environments or config values, and needs no registry, so it runs on any fleet host. JSON schema `cerberus.fleet.probe.v1` in `docs/fleet.md`.

- **Standby mode, the fence for handing Cerberus over to its successor.** While `~/.cerberus/standby` exists (checked at start and every second), the daemon stops its plugins and its loops (resource monitor, host monitor and janitor, approval sweeper, event export, snapshot recorder), stops every running dev session without pausing it, and lists those sessions once in `~/.cerberus/standby.d/sessions.json`. The socket then serves reads, marked with a `Cerberus-Standby` header and `"standby": true` in JSON objects, plus status, apply, stop and reload of the one resource the flag file names. The first line of the file is that resource's id. Everything else is refused, before any handler runs, with guidance naming the new CLI. Those four verbs need `--ack` and are refused for the daemon itself as always, but no policy, approval or brake is consulted. They write neither `paused.<id>` nor `runtime/applied.json`, and are recorded in a separate audit chain, `~/.cerberus/standby.d/audit/`, with its own genesis and digest key. Every other audit record written in standby goes there too: audited reads such as host lists and the portfolio projection are served, and recorded in the standby chain. Other processes have no fence to divert their sink, so while the flag exists a CLI command that runs in its own process (`secrets set`, `portfolio health --config`, `cerberus web`) writes no audit record: gated operations are refused with the same guidance, and reads are logged rather than recorded. The main chain, its anchor, `approvals/events.jsonl` and `main.db` are not written. Removing the flag starts the listed sessions, the plugins and the loops again, without a restart. `cerberus daemon status` reports `standby: <id>`. A resource's logs (gated and recorded) are refused in standby, and a daemon that starts in standby does not serve its in-process stdio MCP (`cerberus mcp` goes through the fenced socket).

## [0.5.0-beta.2] - 2026-11-11

The first release since `0.5.0-beta.1` that carries plugin protocol 2: plugins import their SDK from `libs/mcp/plugin-mcp` and no longer from the retired `plugin-sdk` module, so a plugin can pin this version in its `go.mod` without a `replace`.

### Security

- Go toolchain 1.26.11 (`go` directive and CI pin) for GO-2026-6859 (net/http), after 1.26.10 for GO-2026-6809 (crypto/x509); no behavior change.

### Added

- **Hosts record their hardware.** `hosts.yaml` takes a `hardware:` block (vendor, model, serial, asset tag, board, BIOS, CPU and socket, memory type/size/slots/modules, disks, NICs, notes, `recorded_at`), validated and shown by `host get`. A probe never writes it; serials and the memory layout need root and are recorded by the operator. Probes also report what a non-root user can read: DMI vendor, model, version, board and BIOS, each whole disk (size, rotational, transport, model) and each physical NIC with its MAC on Linux, and `hw.model` on macOS. New text from the machine is marked untrusted. Outpost-transport hosts report the new probe facts once their `cerberus-outpost` plugin is updated; an older plugin simply leaves them empty.
- **A relay from the event outbox to the event hub, off by default.** With `export.hub.enabled: true` in `~/.cerberus/events.yaml` (and `export.enabled`), the daemon ships the outbox to the hub through `mesh/eventbus` v0.2.0: it needs `HOLLIS_EVENTS_URL` and the app's token file in its environment, and does nothing without a URL. The relay reads the durable outbox, moves its cursor only over events the hub settled or the client durably quarantined, and resumes after a restart; a down hub or a missing credential holds events back, it loses none. The actor, record time and cursor are not sent (the hub owns them). The cursor and the client's spool are under `~/.cerberus/events/hub`.
- **Resource lifecycle events (`resource.state_changed`, `deploy.state_changed`).** The event exporter now derives them from the audit chain: a `stop`, `apply`, `reload`, `remove` or `deploy` that ran produces the state change it caused (a deploy also produces `started` and `succeeded` or `failed`, tied by the operation id; a failed operation exports no resource state, since it does not say what is running). Nothing new is recorded or hooked; refused operations, dry runs, `sync` and reads export nothing. Crashes, failing health checks and reboots are not seen yet. Export is still off by default and nothing is published.
- **Exported events use the shared `runtimeevents` envelope.** `internal/eventexport` now aliases `harness/core` `runtimeevents.Event` (v1.1) instead of a private copy, and every outbox line carries `app: cerberus` and the schema version. Existing outbox lines stay valid (the hash chain covers raw line bytes). Export is still gated by `export.enabled` in `~/.cerberus/events.yaml` (default off); nothing is sent anywhere yet.
- **`os_service` runs on Linux as a systemd user unit.** `supervisor: auto` (and `systemd_user`) now apply, reload, stop, remove, status, inspect and doctor through `systemctl --user`, with the launchd backend's guarantees: idempotent unit writes, restart only when something changed, and startup confirmed by a stable main PID. `resource doctor` warns when the user does not linger.
- **`cerberus install` / `uninstall` on Linux** write and remove the systemd user unit `com.hollis-labs.cerberus.service`, retiring a hand-written `cerberus.service` first. `cerberus daemon status` reports `origin: systemd`, and `daemon start|stop|restart` go through `systemctl --user` for a systemd-managed daemon. `--override-supervisor` is the new name for `--override-launchd`, which still works.
- **A relative `dir:` in a registered descriptor resolves against the descriptor's own directory**, so `dir: .` names the repo wherever it is checked out.

### Changed

- Use `libs/security/webauthn` v0.1.0 for passkey protocol verification and
  synthetic authenticator tests. Cerberus retains its approval policy, v2 proof
  format, registry, audit and enrollment controls. Building requires Go 1.26.9.
- Adopt the published `libs/util`, `libs/ui-go` and `libs/plugin-mcp` modules; building now requires Go 1.26.8.
- Require protocol-2 plugin Init with a fresh host-issued incarnation, explicit no-reverse-authority grant set and separate writable data/cache roots. Protocol-1 plugins must migrate; Cerberus does not offer reverse host RPC or hooks.

- **A launchd plist or systemd unit whose resource sets no `PATH` gets the serving daemon's PATH** instead of the supervisor's minimal one. On macOS, an `os_service` resource without `PATH` in `env` reloads once on its next apply to pick it up.
- A resource build or install's `make` no longer inherits `MAKEFLAGS`/`MAKELEVEL` from an enclosing make, which added `Entering directory` lines to captured output.

- **The `github` connector is a plugin now** (breaking). The core is exactly `local`, `ssh` and `docker`; no provider SDK remains in the host binary.
- **Vercel deployments are the `vercel` plugin now** (breaking). The console's deploy-profile runner (`internal/infra`), its `/api/infra` and `/api/deployments` routes, the Deployments page and the `profile_save`/`profile_delete` console writes are removed. Profiles move to a file the plugin reads (`profiles_file` in `connector-config.yaml`); `vercel/token` and `vercel/scope` keep their names.
- **The console's credential editor lists what connectors declare.** `/api/credentials` and a Credentials page replace the hardcoded provider catalog; `provider_save` writes only a declared secret of an installed connector and refuses any other id, key or setting.

### Fixed

- A plugin secret declared without a description came back over the socket with its name redacted; a declared secret's `name`, `kind` and `env` are now names by schema.

## [0.5.0-beta.1] - 2026-09-30

A security-hardening release: the live-systems security model (policy, approvals, audit, redaction, plugin isolation) landed together with the extraction of provider connectors into plugins.

### Added

- **Policy engine** with postures, scoped enforcement, rate limits as a rule obligation, egress rules (pass, cap, mask or refuse labeled output, shadow mode first), and a policy report for the switch-on decision. `cerberus posture show|set|reset`.
- **Approvals.** Plan hashes and consume-by-approval-id; resource, pipeline and deploy actions bind to a plan (`resource plan`, `pipeline plan`, `connectors plan`); confirm on your own terminal or in the console; out-of-band approval with a passkey; grants (session and window approvals) and break glass; the agent's side of approvals over MCP, including URL elicitation.
- **Emergency brakes.** Lockdown and freeze, and a circuit breaker that suspends agent sessions.
- **Audit log** (append-only, hash-chained) covering the admin lane, runtime, pipelines, deploy profiles, the monitor and plugin lifecycle, with an `audit` CLI.
- **Request principals.** Every request carries a principal and the socket verifies its peer.
- **`cerberus-presence`**, a helper that requires the person at the Mac before a passkey enrollment, shipped in the release and reported in `cerberus status`.
- **`cerberus status`**, the operator's state at a glance, and target labels (`env`, `owner`, `admin`, `tags`).
- **`mcp-http` as an OAuth 2.1 resource server** with a built-in operator-issued token issuer (`mcp-http token issue|list|revoke`); the console signs in with a one-time link.
- **Secrets.** Vault references routed to secret-backend plugins, per-target credential bindings, `run-secrets` resolving vault references, and request-scoped value redaction so a resolved credential never reaches any output surface.
- **Plugins.** `cerberus connectors exec` runs any operation with typed arguments; plugin operations reach MCP as generated, default-deny tools; `connector-config.yaml`; capabilities a plugin declares instead of ambient access (`ssh_agent`, `docker_socket`); deadlines, output caps and process limits; output labels (`untrusted`, `personal`) carried into MCP results; install is an in-process TTY review and the bundle digest is checked on every load.
- Recursive SSH directory transfer.

### Changed

- **Provider connectors are plugins** (breaking): `cloudflare`, `digitalocean`, `namecheap` and `forge` moved out of the host, taking the stripped build from 62.8MB to 21.7MB.
- **The launchd label is now `com.hollis-labs.cerberus`**, with a migration from the earlier label on `cerberus install`.
- `--listen` takes `localhost` or a literal loopback IP only; `web` and `mcp-http` refuse non-loopback binds and DNS rebinding.
- Unmarked callers are treated as remote, so local writes need `--ack`; dry runs never execute and the acknowledgment gate fails closed.
- `mcp-http` requires authentication by default; `--no-auth` is allowed only on a single-account machine.

### Fixed

- Approvals show the command that will run, bind scope, expiry, channel and target, and a deploy builds the tree it was approved on.
- The audit log fails closed on a broken chain and survives an oversized line.
- Redaction no longer eats Cerberus's own guidance, connector and plugin ids, or protocol fields such as WebAuthn `allowCredentials`.
- The Docker connector's `stop` runs `compose stop`, not `compose down`; ad-hoc docker targets run only in the operator's shell.
- Plugins cannot claim a built-in connector id, and only the host's own apply records are trusted.
- Live port conflicts are checked before a launchd start.

## [0.4.0-beta.2] - 2026-09-16

### Added

- Infra admin control-plane lane: SSH file transfer, Docker fixes, and the plugin lane (#28).
- Host-side resolution of a plugin's declared secrets.
- `project.id` formalized as the portfolio slug, with `capabilities` and `links` in the registry; project props served from the runtime service.

### Changed

- Secret references resolve in the service's own process rather than being written into the launchd plist.

### Fixed

- Launchd recovery: startup-timeout evidence is preserved, removed jobs drain before bootstrap, bootstrap retries back off, and an unconfirmed artifact activation no longer triggers an automatic restart.
- Artifacts are replaced atomically and launchd startup is verified; builds lock the source tree through activation and honor pinned toolchains.
- The serving daemon refuses mutations targeting itself; dev sessions require launch ownership before stopping.
- Credentials are redacted across operator output boundaries; connector credential references resolve per operation.
- Duplicate local port assignments are rejected before activation; unknown config keys are surfaced at author time and tolerated at runtime.

## [0.4.0-beta.1] - 2026-05-25

### Added

- Beta readiness and the install pattern: Homebrew tap, checksummed release tarballs, `docs/install.md` and the beta release process.
- Opt-in resource registry: per-app `*.cerberus.yaml` descriptors with a resolver.
- Plugin host and daemon robustness; DigitalOcean droplets through the shared connector flow.
- Deploy surfaces build output and persists `build.log`; `install_after_build` chains `make install` after `make build`.
- MCP list-tool responses are budgeted.
- Web console moved to sysop-ui panel primitives and DataTable.

### Changed

- `cerberus.db` moved onto XDG path resolution.
- Artifact staleness is driven by source-binary content hash only.

[Unreleased]: https://github.com/hollis-labs/cerberus/compare/v0.5.0-beta.1...HEAD
[0.5.0-beta.1]: https://github.com/hollis-labs/cerberus/compare/v0.4.0-beta.2...v0.5.0-beta.1
[0.4.0-beta.2]: https://github.com/hollis-labs/cerberus/compare/v0.4.0-beta.1...v0.4.0-beta.2
[0.4.0-beta.1]: https://github.com/hollis-labs/cerberus/releases/tag/v0.4.0-beta.1
