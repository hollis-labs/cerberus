# Cerberus by Hollis Labs

Cerberus is a single-binary Go control plane for local infrastructure. It
builds, deploys, supervises, and inspects the daemons, dev servers, and
background services you run — over one runtime service
that the CLI, daemon socket, HTTP API, web console, and MCP adapter all share.
It owns execution and derived operational state, not the definitions a
project writes about itself, the data it holds, or the credentials it needs.

> **Pre-release.** Cerberus ships real beta builds — a Homebrew tap, tagged
> GitHub releases, checksummed tarballs — and is in daily use by its
> maintainers as the control plane that deploys and supervises their own
> services, MCP surface included. It has no outside users yet, no compatibility
> guarantees, and no support channel. Built in the open: interfaces and
> behavior can still change without notice.

## Companion programs

This repository also owns [Outpost](outpost/), the per-machine host for trusted subprocess plugins, and [fleet-install](fleet-install/), the release installer. They remain separate Go modules and binaries with independent configuration and deployment cycles. Cerberus core does not import or bundle either program.

Build from each module directory: `cd outpost && make build`, or `cd fleet-install && GOWORK=off go build .`. Their source history was imported from `hollis-labs/tools`. Existing Go module identities and released dependency pins stay unchanged until the portfolio reorganization's adoption pass; do not publish new module tags here before that pass. Companion artifact builds use their own CI versions rather than Cerberus core release tags. Moving source does not update live binaries or registered service paths.

## What it is today

- **One resource model, four thin surfaces.** CLI, daemon/socket API, web
  console, and MCP adapter all route through the same resource runtime
  service (`internal/cerbapi/resource_runtime_service.go`) — none of them own
  separate execution logic.
- **Local process lifecycle.** `dev_session` for repo-local dev processes,
  `os_service` for launchd-supervised background services, with artifact
  staleness detection so a deploy can't silently ship a rebuild that never
  reinstalled.
- **DNS and domain operations.** Cloudflare zone/DNS management (through the
  `cloudflare` plugin) and Namecheap domain/nameserver operations, with per-record edits deliberately disabled
  where the provider's API can hide existing records and turn a read-modify-
  write into silent data loss.
- **An MCP server.** `cerberus mcp` (stdio) and `cerberus mcp-http` expose the
  same resource, DNS, and droplet operations as tool calls — this is how
  agents drive infrastructure without a human at a terminal.
- **Early remote execution.** DigitalOcean droplets can already be provisioned
  (through the `digitalocean` plugin) with SSH-based bootstrap, credential
  delivery, and destroy guardrails.

## Where it sits in the stack

```
   agents / operators     Claude Code and other MCP clients, a human at the CLI
         │
    ┌───────────┐
    │ Cerberus  │   build → deploy → supervise → inspect, one runtime service
    └───────────┘
         │
   what it drives         launchd services, dev processes, Docker, DigitalOcean
                           droplets, Cloudflare/Namecheap DNS
```

Cerberus is the ops layer underneath the services it runs: they are
Cerberus-supervised resources, but Cerberus doesn't know or care what they
do — it only knows how to build, install, start, stop, and report on them.

## Examples

**Daily driver.** An operator ships changes to any service with
`cerberus resource deploy <id> --ack`, checks for build/install drift with
`resource status`, and manages domain cutovers with
`cerberus connectors exec cloudflare|namecheap …` — one CLI for every service, local or
remote.

**Agent-driven ops.** This session's `cerberus_resource_*` tools and the
generated plugin tools such as `cerberus_cloudflare_*` and `cerberus_namecheap_*` are Cerberus's MCP surface — an agent can
deploy a fix, check whether a service is actually running the code it thinks
it is, or cut a DNS record over, in the same tool-call vocabulary it uses for
everything else.

**Off-laptop execution.** A Claude Code or Codex session can run on a
Cerberus-provisioned DigitalOcean droplet instead of the local machine —
Cerberus handles provisioning, credential delivery over SSH, and teardown;
session lifecycle stays the agent host's concern.

## Roadmap

- **Multi-provider remote infrastructure.** Provisioning via OpenTofu
  (DigitalOcean now, Hetzner next) and configuration via Ansible, covering
  containerized and plain hosts alike, with every operation verifying its own
  effect instead of trusting a 2xx.
- **Retiring the Forge dependency.** Moving deploy orchestration for
  non-containerized apps fully onto the OpenTofu/Ansible path.
- **Remote agent execution, past MVP.** Private networking (Tailscale/
  WireGuard) and snapshot-based hibernate as fast-follows to the current
  destroy-only DigitalOcean lane.

## License

Cerberus is available under the [MIT License](./LICENSE).

## Install

Cerberus is a macOS-first unsigned beta. Pick whichever install path fits your
setup — `cerberus install` (the launchd bootstrap) reads the path of the
running binary, so it works no matter which path you used.

### Option 1: Homebrew

```sh
brew install hollis-labs/tap/cerberus
```

### Option 2: Download a release tarball

```sh
curl -L -o cerberus.tar.gz \
  https://github.com/hollis-labs/cerberus/releases/download/v0.5.0-beta.1/cerberus_0.5.0-beta.1_darwin_arm64.tar.gz
tar -xzf cerberus.tar.gz
install -d "$HOME/.local/bin"
install -m 0755 cerberus cerberus-presence "$HOME/.local/bin/"
export PATH="$HOME/.local/bin:$PATH"
```

`cerberus-presence` must sit next to `cerberus`: the daemon asks the person at
the Mac through it (Touch ID or the account password) before allowing a passkey
enrollment, and refuses without it. `cerberus status` reports whether it is
installed. On Linux, SSH enrollment uses polkit and a one-time administrator
installation of its action; see [Linux enrollment setup](docs/install.md#linux-enrollment-over-ssh).

Released checksums sit next to each tarball as `<archive>.tar.gz.sha256`
plus a combined `checksums.txt` for the whole release.

### Option 3: Build from source

```sh
git clone git@github.com:hollis-labs/cerberus.git
cd cerberus
make build
export PATH="$PWD/bin:$PATH"
```

Or install into a prefix:

```sh
make homebrew-install PREFIX="$HOME/.local"
export PATH="$HOME/.local/bin:$PATH"
```

### Option 4: Install with `go install`

```sh
go install github.com/hollis-labs/cerberus/cmd/cerberus@latest
```

### First-time setup

```sh
cerberus init      # write a starter ~/.cerberus/config.yaml
cerberus install   # bootstrap the macOS launch agent (uses the current binary path)
```

**What is enforced on a new install:** policy starts in shadow mode, so most
decisions are recorded, not applied. The exception is the built-in protections,
which always apply: an agent can't write to, restart, destroy or run commands on
a target labeled `env: prod` or `admin: owner`, even when it sets `acknowledged`
itself. Label your production and owner-administered resources. Everything else
an agent does runs, and is recorded, until you enforce more with
`cerberus policy enforce` ([docs/policy.md](docs/policy.md)).
`cerberus posture show` lists what is enforced and what is shadow.

See [docs/install.md](docs/install.md) for prerequisites, paths, first-run
walkthrough, and release artifact details. Release packaging steps live in
[docs/release/beta-release-process.md](docs/release/beta-release-process.md).
For Cerberus releasing Cerberus, see
[docs/release/self-release-via-pipeline.md](docs/release/self-release-via-pipeline.md).

## Usage

```bash
cerberus              # show help
cerberus init         # create default config and exit
cerberus install      # bootstrap the macOS launch agent for the daemon
cerberus mcp          # stdio MCP server for local agent clients
cerberus mcp-http     # HTTP MCP endpoint at http://127.0.0.1:4785/mcp; needs auth (docs/mcp-http.md). For a local client, use cerberus mcp
cerberus status       # at a glance: daemon, posture, who you are, plugin review, audit chain, web console, passkeys
cerberus posture show # the posture (secure by default) and what it relaxes; `posture set` changes it, in a terminal
cerberus whoami       # how Cerberus classifies this caller: human, agent or automation
cerberus approvals list|show|approve|deny|revoke  # approval requests; decided by any principal holding cerberus.approve (CLI, console or MCP)
cerberus approvals enroll|keys                    # passkeys for out-of-band approval, created on the console
cerberus --config /path/to/config.yaml  # use alternate config
```

Every request carries a principal: human, agent or automation, plus the
channel it came through, a client name and a uid. A CLI call is human only
from an interactive terminal with no `CERBERUS_PRINCIPAL=agent` in its
environment, and agent launchers should set that. MCP calls are agents. The
daemon socket refuses a connection from any user but its own, checked through
the kernel's peer credentials. The classification picks default policy and is
never approval; `cerberus whoami` shows it and why.

`cerberus web` needs a sign-in. On start it prints and opens a one-time
sign-in URL, good for two minutes and for one use. Visiting it gives the browser
two things:

- an `HttpOnly`, `SameSite=Strict` session cookie named for the console's port
  (`cerberus_session_4783`);
- a session key, handed to the page in the address fragment, which no server
  sees.

The page keeps the key in `localStorage` and sends it with every request. A
browser sends every `localhost` cookie to every port, so the cookie alone reaches
any other local server; the key is scoped to the console's own origin, port
included, and without it the cookie is not a session.

The session ends after 30 minutes without use (`--session-idle`), after twelve
hours in any case, on **Sign out**, and whenever `cerberus web` exits.
`cerberus web open` prints and opens another link for the running console. It
mints the link from a key that console keeps under `~/.cerberus/web/`, readable
only by you. Without a session, every API route answers 401.

The console listens on **both** `127.0.0.1` and `[::1]`, on one port. By default, every
link it hands out says `localhost`, which a browser may try on `::1` first. If
another process already holds `[::1]` on that port, `cerberus web` refuses to
start and says how to find it, rather than let it receive your sign-in and
approval links. A machine with no IPv6 loopback is served on `127.0.0.1` alone.

For a browser on another machine, set the console's HTTPS origin in the
operator's `~/.cerberus/config.yaml` (or the file selected by `--config`):

```yaml
web:
  public_url: https://cerberus.example.com
```

Restart `cerberus web` after changing this setting. The listener remains on
loopback; an HTTPS reverse proxy forwards to `http://127.0.0.1:4783`. The
proxy must preserve the browser's `Origin` and may preserve `Host` or rewrite
it to the loopback upstream. Cerberus explicitly allows the configured public
host and exact HTTPS origin, and sets Secure session cookies. It does not infer
its public address or allowed origins from forwarded headers.

On the Cerberus server, run `cerberus web open --browser=false`, then open the
printed link in your browser. Startup links, new sign-in links and approval
links all use the configured origin. With no setting, links use localhost.
The URL must be an HTTPS DNS origin at `/`; a nondefault HTTPS port is
supported, while IP addresses, credentials, subpaths, queries and fragments
are refused. App-owned project descriptors cannot set this operator setting.

Passkeys are bound to the console hostname. A localhost passkey cannot be
used on the public domain. If keys are already enrolled, use the existing
localhost console to remove them through `cerberus approvals keys remove`
before switching, then enroll a new key for the public domain. Subsequent
keys still need authorization by an enrolled key; changing the URL does not
bypass that requirement.

`~/.cerberus` is made `0700` and the config file `0600` on every start. If
either was readable by other accounts, the command says so once, as it fixes it.

`cerberus web` and, until you configure auth, `cerberus mcp-http` are
loopback-only. For both, `--listen` must name `localhost` or a literal loopback
IP (`127.0.0.1`, `[::1]`), on any port, and either command refuses to start
otherwise. Other hostnames are refused even when they resolve to
loopback. Both check request Host and Origin against explicit allow-lists, which
defeat DNS rebinding. The console can allow a configured HTTPS reverse proxy
origin with `web.public_url` (above). For browser-based MCP clients,
`mcp-http --allow-origin` adds exact origins to the loopback set.

`mcp-http` can also be an OAuth 2.1 resource server: with
`~/.cerberus/mcp-http.yaml` configured, every call needs a bearer token bound to
its resource URL, and off loopback it needs TLS as well. Tokens come from
Cerberus's own minimal issuer (`cerberus mcp-http token issue`) or from an
external authorization server. See [docs/mcp-http.md](docs/mcp-http.md).

Under the permissive posture only, `mcp-http --insecure-listen` accepts a
non-loopback `--listen`, and `--allow-host` names the host names and
addresses that clients reach it by. It has no authentication, so anyone who can
reach the address can call every tool. It warns at start and is recorded in the
audit log before it listens. The web console stays loopback-only in every
posture; remote browsers reach it through an HTTPS reverse proxy.
`cerberus posture show` lists everything the posture changes.

## Runtime Models

Cerberus now has one local runtime lane:

- `resource` commands: v2 resource workflow backed by `resources:` config entries. Local `process` resources can run as:
  - `dev_session`: repo-local development processes
  - `os_service`: native supervisor-managed background services

Use the `resource` lane for all active local process management across CLI, daemon, socket API, and MCP.

Under the hood, v2 resource operations now route through a shared resource runtime service. CLI, daemon/socket API, and MCP are intended to stay thin wrappers over that one execution layer rather than each owning separate runtime logic.

The daemon health surface reports v2 resource state, and the daemon monitor supervises `dev_session` resources that opt into `auto_restart`. The monitor restarts a resource only with the definition it was last started with through `resource apply`, `deploy`, `reload` or `sync`. After you edit a resource's definition, run `cerberus resource apply <id>`; until then the monitor leaves it down and says so.

## CLI Quick Reference

For local v2 `process` resources, the key commands are:

```bash
cerberus resource list
cerberus resource show <resource-id>
cerberus resource status <resource-id>
cerberus resource inspect <resource-id>
cerberus resource doctor <resource-id>
cerberus resource logs <resource-id>
cerberus resource deploy <resource-id> --ack
cerberus resource apply <resource-id> --ack
cerberus resource reload <resource-id> --ack
cerberus resource sync <resource-id> --ack
cerberus resource stop <resource-id> --ack
cerberus resource remove <resource-id> --ack
```

For external infra/domain operations, the current Namecheap and Cloudflare
surfaces include the following. Both are plugins (`hollis-labs/cerberus-plugins`),
so their operations run through the generic `connectors exec` verb once they are
installed with `cerberus connectors plugin managed install <dir>`. Install is an
interactive review in your terminal; see [docs/plugins.md](docs/plugins.md):

```bash
cerberus connectors exec cloudflare list_zones
cerberus connectors exec cloudflare create_zone --arg account_id=<account-id> --arg name=<domain> --arg type=full --ack
cerberus connectors exec cloudflare list_dns_records --arg zone_id=<zone-id>
cerberus connectors exec cloudflare create_dns_record --arg zone_id=<zone-id> --arg type=CNAME --arg name=www --arg content=example.vercel-dns.com --ack
cerberus connectors exec namecheap list_domains
cerberus connectors exec namecheap get_domain_status --arg domain=<domain>
cerberus connectors exec namecheap set_custom_nameservers --arg domain=<domain> --arg nameservers=<ns1> --arg nameservers=<ns2> --ack
cerberus connectors exec namecheap get_dns_record_set --arg domain=<domain>
```

Vercel deployments are the `vercel` plugin. You name a profile, and the
profile, kept in a file the plugin reads (`profiles_file` in
`connector-config.yaml`), decides what runs. The dry run shows every step
before anything runs; see the plugin's README:

```bash
cerberus connectors exec vercel list_profiles
cerberus connectors exec vercel deploy --arg profile=<profile-id> --dry-run --ack
cerberus connectors exec vercel deploy --arg profile=<profile-id> --ack
```

A connector's declared credentials can also be set on the console's
Credentials page, which lists exactly the secrets each installed connector
declares.

Vault references (`op://`, `keeper://`) resolve through secret-backend plugins.
A backend's own credential goes in the OS credential store with an interactive
`secrets set`; see [docs/secrets.md](docs/secrets.md) for the setup:

```bash
cerberus connectors plugin managed install <dir>/dist/keeper
cerberus secrets set keeper/ksm_config
cerberus connectors plugin managed load keeper
cerberus connectors exec keeper status
```

Docker operations run against the daemon's own Docker by default, or against
another Docker host with `--host` (a `DOCKER_HOST` value) or `--context`
(a name from `docker context ls`). The two are mutually exclusive, and the
selection is per command — nothing is left pointing at a remote host
afterwards:

```bash
cerberus docker ps
cerberus docker ps --host ssh://user@host
cerberus docker ps --context azure-dev
cerberus docker logs <container> --host ssh://user@host --lines 100
cerberus docker up <container> --host tcp://10.0.0.4:2376 --ack
cerberus docker down <container> --host ssh://user@host --ack
```

`ssh://` needs key auth to the host and an account that can reach the Docker
socket there; an account outside the remote `docker` group gets an error naming
the host and that recovery.

The ad-hoc `--host`, `--context` and `-f` flags run in your shell, not through
the daemon, and are not available to agents or the web console. A compose file
chooses images, commands and bind mounts, so it is code execution on whichever
daemon runs it. Over the socket, the console and MCP, a docker operation names
a declared resource (below) or a container on the local daemon. A request
carrying `host`, `context` or `compose_file` is refused by name. To let an
agent operate a remote daemon or a stack, declare it as a resource; its
`host`/`context` and `compose_file` then come from the declaration.

`docker up`/`down`/`logs` resolve their argument through the registry, the way
`cerberus ssh` does, so a declared container resource is operated by id — from
the CLI, and from MCP as `resource_id` on `cerberus_docker_up`/`_down`:

```yaml
- id: web-monitor
  type: container
  connector: docker
  config:
    compose_file: ~/Projects/web-monitor/docker-compose.yml
```

```bash
cerberus docker up web-monitor --ack     # no -f needed
cerberus docker down web-monitor --ack   # compose stop: stopped, not removed
cerberus docker destroy web-monitor --ack  # compose down: containers and networks removed
cerberus docker logs some-container  # undeclared containers still work
```

`docker down` stops a container or stack (`docker stop`, `docker compose stop`)
and removes nothing. Removal — `docker rm`, or `docker compose down` for a
stack — is `cerberus docker destroy <id> --ack` (MCP: `cerberus_docker_destroy`).

Every connector operation declares an effect class — `read`, `read_sensitive`,
`write`, `lifecycle`, `destructive`, `exec` or `admin` — and every class except
the two reads needs acknowledgment: `--ack` on the CLI, `acknowledged: true`
over MCP and the API. Starting and stopping are `lifecycle`, so `docker up`,
`docker down`, `server start` and `server stop` all take `--ack`. An operation
that writes to the local filesystem needs it whatever its effect, so
`ssh get` and `ssh get-dir` take `--ack` too: a download overwrites the local
path you name.
`cerberus connectors describe <id>` shows each operation's effect.

Hosts are machines Cerberus keeps a record of (`~/.cerberus/hosts.yaml`, see
`docs/hosts.md`). The four host commands are reads, and Cerberus reports facts
only: it does not rank hosts, reserve them or choose where work goes.

`cerberus fleet probe` reports what runs on this host and what it was built from: each service's executable, its VCS revision and whether it came from a dirty tree, and whether a process still runs a binary since replaced on disk. See `docs/fleet.md`.

Fleet health is available through [`cerberus_fleet_snapshot`](docs/fleet-snapshot.md),
a bounded read of monitor samples with latest metrics and one hour of five-minute points.

```bash
cerberus host list [--role worker] [--provider homelab] [--state online] [--label zone=a]
cerberus host get <name>
cerberus host probe <name>                 # measure over ssh and record the facts
cerberus host capacity --min-memory 4GiB --min-cpu 2 --tool docker --explain
```

All four take `--json` (or `-o json`). `capacity` filters on recorded facts and
lists a host it cannot judge (never probed, probed longer ago than `--max-age`,
or a fact the probe did not report) as unknown with the reason, never as a
match. Over MCP they are `cerberus_host_list`, `cerberus_host_get`,
`cerberus_host_probe` and `cerberus_host_capacity`; on the daemon socket and
the console API, `GET /hosts`, `GET /hosts/{name}`, `POST /hosts/{name}/probe`
and `POST /hosts/capacity` (under `/api/hosts` in the console).

A `container` or `server` resource is a named handle for connector operations,
not a supervised workload: `resource status` reports it as `unsupervised` and
names the commands that do operate it, and `resource list` shows the same in its
STATUS column. The supervision verbs (`deploy`, `apply`, `reload`, …) do not
apply to it and say so.

SSH runs entirely in-process over `golang.org/x/crypto/ssh` — nothing shells out
to `ssh`, `scp` or `rsync`, so there is one transport, one auth path and no
remote dependency:

```bash
cerberus ssh status <resource-id>
cerberus ssh exec <resource-id> -- 'systemctl status nginx' --ack
cerberus ssh put <resource-id> ./app.env /opt/app/.env --ack
cerberus ssh get <resource-id> /etc/nginx/nginx.conf ./nginx.conf --ack
cerberus ssh put-dir <resource-id> ./deploy /opt/app/deploy --dry-run
cerberus ssh put-dir <resource-id> ./deploy /opt/app/deploy --ack
cerberus ssh get-dir <resource-id> /opt/app/conf ./conf --ack
```

The local path is yours to name only at your own terminal. Any other caller
(an MCP client, the HTTP API, the console, or an agent at the CLI) reads and
writes local files only under the transfer root, with symlinks resolved. A
relative path is taken from the root, and a path that leads out of it is
refused. The root is `~/.cerberus/transfers` unless your global config names
another:

```yaml
transfers:
  root: ~/cerberus-transfers
```

Only `~/.cerberus/config.yaml` can set it. A registered project config can't,
and neither can a call.

Every `ssh` verb names its target by resource id and nothing else: host, port,
user, key and host-key settings live on the resource. Whoever runs the
operation — the daemon, or the CLI itself when no daemon is running or
`--config` is given — resolves the id against its config. Over the socket, the
web console and MCP, a request that carries `host`, `key_file`,
`allow_insecure_host_key` or any other connection field is refused.

`put-dir`/`get-dir` transfer a tree over SFTP. Permission bits are carried, so
an uploaded script stays executable; each file lands on a temporary name and is
renamed into place, so an interrupted sync leaves the previous file intact; and
a symlink pointing outside the tree is refused rather than followed. `--dry-run`
reports file count and total bytes without connecting.

There is no delta transfer — every byte is copied every time. That fits compose
files, env files, config directories and agent definitions, and is wrong for a
large build tree; tar and ship a single blob for that.

Mental model:

- build source, sync the artifact, and activate it: `cerberus resource deploy <id> --ack`
- start or converge an already-built resource: `cerberus resource apply <id> --ack`
- restart the current installed service without building or syncing: `cerberus resource reload <id> --ack`
- inspect live runtime state: `cerberus resource status <id>`
- inspect full runtime/install details: `cerberus resource inspect <id>`
- diagnose a resource: `cerberus resource doctor <id>`
- tail recent logs: `cerberus resource logs <id>`
- sync artifact only: `cerberus resource sync <id> --ack`
- stop without deleting install state: `cerberus resource stop <id> --ack`
- uninstall runtime state: `cerberus resource remove <id> --ack`

`stop` is the non-destructive pause/stop path. `remove` is destructive for
local `os_service` resources: it unloads the launch agent and removes the
installed artifact tree.

Every resource mutation and pipeline run needs acknowledgment: `--ack` on the
CLI, `acknowledged: true` over MCP and the API, and a confirm step in the web
console. `deploy`, `apply`, `reload` and `stop` are `lifecycle`, `sync` is a
`write`, `remove` is `destructive`, and `pipeline run` is `exec` because a
stage can run shell commands. The daemon's own supervision — `auto_restart`
and health-driven restarts — is not an operation request and needs none.

On macOS, `os_service` resources currently use `launchd`. Their runtime artifacts are installed under `~/.cerberus/apps/<project>/<resource>/...` before the launch agent is applied. `resource status` and `resource list` now surface artifact drift plus a recommended next action (`deploy`, `sync`, or `apply`) for artifact-backed services.

`resource list` and `project list` also print a trailing notice on stderr when
registry resolution dropped a registered config or resolved one with warnings:

```
2 config(s) skipped, 1 with warnings
  skipped: app-a, app-b; warnings: futureapp
  run 'cerberus registry health' for detail
```

A skipped config contributes nothing to the list, so without the notice a short
list is indistinguishable from a complete one. The notice is absent from
`--output json`, whose contract stays a bare array; machine readers can ask the
daemon directly at `/registry/diagnostics`. The console shows the same thing as
a banner on its Resources and Projects pages.

Recommended project pattern:

- `dev`: repo-local iteration paths like Vite, `go run`, and watcher-driven backends should stay on `dev_session` with dev-only ports.
- `uat`: the shared background service you want agents and operators to test against should be `os_service` plus `run_from: artifact`.
- `release`: promoted binaries can use the same `os_service` lane but install from a user-owned or system-owned release location instead of a dev server process.

For artifact-backed services with a declared `build_strategy:` contract, Cerberus now records repo state at sync time and can warn when the installed release/UAT artifact is older than the current Git commit or worktree, even if the workspace binary itself was never rebuilt.

The Cerberus daemon itself now follows this same model as `cerberus-daemon-service`, a v2 local process resource using the canonical launchd label `com.hollis-labs.cerberus`.

For the repo-side rules a project should satisfy before it is added to the v2 lane, see [docs/guides/setting-up-a-project-for-cerberus-v2.md](docs/guides/setting-up-a-project-for-cerberus-v2.md). For recovery help, see [docs/guides/local-runtime-troubleshooting.md](docs/guides/local-runtime-troubleshooting.md).

## Ports

Give each resource that listens its own `port:`, unique across everything
Cerberus supervises, so two services never race for one. Omit `port` for a
process that doesn't listen, and never set `port: 0`.

## Configuration

Config lives at `~/.cerberus/config.yaml` and must use `version: 2`.

## V2 Resource Example

For the modern local-process path, define a v2 resource:

```yaml
version: 2

projects:
  - id: app-a
    name: App A

resources:
  - id: app-a-api
    name: App A API
    type: process
    project: app-a
    connector: local
    config:
      dir: ~/src/app-a
      command: ["./app-a-api", "serve"]
      build_strategy:
        kind: go_standard
        source:
          root: .
        rules:
          output: app-a-api
          target: ./cmd/app-a-api
      mode: os_service
      supervisor: launchd
      run_from: artifact
```

Notes:

- `mode: dev_session` keeps the process in the repo-local development lane.
- `mode: os_service` uses the native OS supervisor.
- `run_from: artifact` installs a user-area runtime artifact before applying the service.
- For artifact mode, `command[0]` must be a filesystem path, not a bare PATH lookup.
- `~` is expanded by Cerberus for local-process resource paths and env values before launchd sees them.

## V2 Resource Workflow

Typical `os_service` flow on macOS:

```bash
cerberus resource list
cerberus resource status app-a-api
cerberus resource deploy app-a-api --ack
cerberus resource logs app-a-api --stream stderr --lines 100
cerberus resource reload app-a-api --ack
cerberus resource stop app-a-api --ack
cerberus resource remove app-a-api --ack
```

Guidance:

- Use `resource deploy` when your goal is "make the running service match the current source tree".
- Use `resource sync` when the installed artifact is stale and you intentionally do not want to touch the running service yet.
- Use `resource apply` when the correct workspace artifact already exists and the service should be loaded, reloaded, or restarted through `launchd`.
- Use `resource reload` when the installed service definition and artifact are already correct and you only need launchd to restart/kickstart the process.
- Use `resource stop` when you want to stop or pause runtime execution without deleting installed artifact state.
- If status says the repo state changed since the artifact was last synced, prefer `resource deploy` over `apply` or `sync`.
- Use `resource remove` only when you mean "uninstall this runtime instance": unload the launch agent and remove the installed artifact tree.

For registrar and DNS operations:

- `cerberus connectors exec cloudflare create_zone` (the cloudflare plugin)
  creates the Cloudflare zone that will own DNS for a domain.
- The namecheap plugin's `set_custom_nameservers` switches a domain to a custom
  nameserver set such as Cloudflare's assigned nameservers.
- Its `list_dns_records` and `get_dns_record_set` inspect the current
  Namecheap-hosted host records before or after a delegation cutover.
- Namecheap per-record create/delete do not exist, including as a dry run. The
  API can hide existing records, making read-modify-write silently destructive,
  so the plugin does not declare them and refuses them by name.
- The namecheap plugin's `get_dns_record_set` operation includes domain
  `email_type`. Its `set_dns_record_set` operation explicitly replaces all
  hosts and the email mode; it requires acknowledgment, `domain`, `email_type`,
  and a complete `records` array. Use it through connector execution in the
  API, CLI (`cerberus connectors exec namecheap set_dns_record_set --input set.json`),
  MCP (`cerberus_namecheap_get_dns_record_set` /
  `cerberus_namecheap_set_dns_record_set`, once exposed) or console. Its dry run
  diffs the proposed set against the records it reads first. `FWD` rejects MX/MXE records;
  changing to custom MX is an explicit email-routing change.
  [Namecheap setHosts](https://www.namecheap.com/support/api/methods/domains-dns/set-hosts/)
  deletes omitted records. The API can hide existing records, so its read-back
  is not an authoritative zone backup.

## Cerberus Daemon

Cerberus now has a canonical v2 daemon resource:

```yaml
  - id: cerberus-daemon-service
    name: "Cerberus Daemon Service"
    project: cerberus
    type: process
    connector: local
    config:
      dir: ~/src/cerberus
      command: ["./cerberus", "daemon", "--foreground"]
      build_strategy:
        kind: go_standard
        source:
          root: .
        rules:
          output: cerberus
          target: ./cmd/cerberus
      mode: os_service
      supervisor: launchd
      run_from: artifact
      service_name: com.hollis-labs.cerberus
```

For normal lifecycle management, use the resource lane:

```bash
cerberus resource status cerberus-daemon-service
cerberus resource apply cerberus-daemon-service --ack
cerberus resource reload cerberus-daemon-service --ack
cerberus resource remove cerberus-daemon-service --ack
```

`cerberus install` and `cerberus uninstall` remain as bootstrap and recovery helpers for the daemon launch agent when the socket-backed daemon is not available yet.

## Architecture Direction

The accepted direction is:

- `resources:` is the only future local workload model
- local workloads should be `type: process`
- runtime policy should be `mode: dev_session | os_service`
- legacy `services:` are frozen rather than evolved further
- v2 runtime execution lives behind one shared service layer so CLI, API, MCP, and the web console are thin clients

See:

- [docs/adr/0001-local-runtime-backends.md](docs/adr/0001-local-runtime-backends.md)
- [docs/adr/0002-resource-only-local-workload-model.md](docs/adr/0002-resource-only-local-workload-model.md)

## Legacy Status Detection

Uses PID file as primary detection (written on start, validated with signal 0). Falls back to `lsof -ti :<port>` only for services with a port configured. Polls every 2 seconds. Shows PID, uptime, and color-coded status (green=running, red=stopped, yellow=starting/building). If a process crashes on start, the last line of its log is shown as the error.

## Legacy Logs

Service stdout/stderr goes to `$TMPDIR/cerberus-<service-id>.log`.

## Notes

- A Wails app run with `wails dev` opens a native desktop window on start — this is inherent to Wails and can't be deferred to click-to-open.
- Services with `url` set can be opened in browser; services without (Wails apps) show no `[open]` action.

## Published Go dependencies

Cerberus uses `github.com/hollis-labs/libs/core/util` v0.4.0,
`github.com/hollis-labs/libs/ui/ui-go` v0.1.0,
`github.com/hollis-labs/libs/mcp/plugin-mcp` v0.3.0 and
`github.com/hollis-labs/libs/security/webauthn` v0.1.0. Building requires Go 1.26.9 or
newer. Plugin authors import the SDK from
`github.com/hollis-labs/libs/mcp/plugin-mcp/plugin-sdk`.

The subprocess host now requires protocol 2 and capability contract 1; a
protocol-1 plugin must migrate before it can load. Cerberus remains a
forward-only host: it offers neither reverse host RPC nor hooks, and sends an
explicit empty SDK grant set. Cerberus's declared environment capabilities and
credential delivery remain governed by its existing policy, independently of
SDK reverse authority. Writable plugin data/cache directories are host-owned
siblings of the managed state or connector-config file, outside the verified
plugin bundle. Init must acknowledge the exact protocol/contract and installed
plugin identity before Load.

Scheduled-job metadata is available through `cerberus schedule`, the
`cerberus_schedule_*` tools and versioned HTTP routes on one shared service.
The engine remains inactive and production run-now refuses without per-fire
authority. See [scheduled jobs](docs/scheduling.md) for the contract and limits.
