# Managed HTTP routes

A local process can declare a guarded HTTP route beside its `config`:

```yaml
resources:
  - id: demo
    type: process
    connector: local
    project: demo
    route: {host: demo.example.test, port: 8080, tailnet_only: true}
    config:
      command: ["./demo"]
      mode: os_service
```

`cerberus register <project-file>` validates the route. With the serving
runtime upgraded and in supervise mode, `cerberus resource apply demo --ack`
reconciles all declared routes into one Caddy snippet and applies the workload.
`cerberus resource remove demo --ack` removes its route and workload. Removal
is remembered in the snippet's first comment, so applying another resource
does not republish a removed route. Applying `demo` again restores it. Deleting
a route declaration and applying reconciles it away without removing the workload.
Stopping or reloading a workload leaves its route alone.

Only lowercase DNS hosts one label beneath the operator's wildcard domain,
ports 1–65535, local processes, and `tailnet_only: true` are accepted. Duplicate
hosts are rejected. The guard covers every path, including health endpoints.

## Operator setup

Paths and commands belong only in the global configuration, never a registered
project. Provision an empty snippet in a directory writable by the Cerberus
operator and readable by Caddy. Add exactly one absolute-path import inside
the existing wildcard site, after its shared application import. Back up the
Caddyfile before this one-time edit; validate and reload it. Cerberus does not
rewrite the Caddyfile or any other application's blocks.

**Where the block goes.** The Substrate build (`cerberus serve`) never reads the old
global `config.yaml`: it takes the same block as `cerberus.routes` in its operator
override (`SUBSTRATE_CONFIG`), with the same keys. Without it, applying a resource
that declares a route is refused with "operator routes configuration is missing".
The pre-port build reads the top-level `routes:` key of its global `config.yaml`.

Example global configuration (replace paths, site, domain and commands for the
installation):

```yaml
routes:
  caddyfile: /etc/caddy/Caddyfile
  snippet: /etc/caddy/managed/routes.caddy
  site: "*.example.test {"
  domain: example.test
  guard: tailnet_member
  backup_dir: /var/backups/cerberus
  validate: [sudo, -n, sh, -c, 'set -a; . /etc/caddy/dns.env; exec caddy validate --config /etc/caddy/Caddyfile --adapter caddyfile']
  reload: [sudo, -n, systemctl, reload, caddy]
```

```caddyfile
*.example.test {
    import shared_apps
    import /etc/caddy/managed/routes.caddy
}
```

The operator defines `tailnet_member` to authenticate tailnet membership; the
route renderer imports it and never embeds identities or credentials. Load DNS
credentials inside the privileged validation shell, from a protected file.
Command arrays are trusted operator configuration and execute without an
implicit shell. Use absolute executable paths if the daemon has a minimal PATH.

## Transactions and recovery

A persistent adjacent lock serializes cooperating Cerberus processes; contention
fails with a retry instruction. Each change backs up the previous snippet in a
unique timestamped directory, writes the new snippet atomically, validates the
**full Caddy configuration**, and reloads Caddy. Validation failure restores the
file without reloading. Reload or workload failure restores the old file and
reloads the previous configuration using a separate recovery timeout, even if
the caller canceled. Recovery errors are reported explicitly with the backup
path. The workload's existing apply/remove behavior is not itself transactional.

Do not use another route writer concurrently. The lock does not serialize manual
Caddy edits. Keep the first metadata comment when restoring a snippet. After a
process crash between replacement and reload, restore the latest backup,
validate the full config, and reload before retrying. Backups are never pruned.

A manual rollback is to copy the saved `routes.caddy` over the configured
snippet, then run the configured validation and reload commands. Restore the
project declaration too when rolling back a route change. Plans bind the route
configuration, resource definitions, Caddyfile and snippet digests. A daemon
predating route support must be upgraded before registering/applying routes;
replacing only a CLI that calls an older daemon cannot enable this capability.
