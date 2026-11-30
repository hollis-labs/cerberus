# Posting deploy outcomes to Ops

Cerberus posts the outcome of a deploy to the Ops service, so Ops can show it on the item it belongs to and pass its deploy gate. The contract is design `caster://ops/design.system-of-record-v2@2`, sections 5.2 and 5.3. The sink is **off unless `cerberus.ops.enabled` is set**. It does not depend on event export (`cerberus.event_export`): it observes the audit records the operation gate writes, so it posts only in supervise mode.

## What is posted

One `ops_status_post` per deploy **outcome**, never per intermediate state:

| Outcome (`kind`) | `state` | When |
|---|---|---|
| `deployed` | `done` | `resource deploy` succeeded, or `deploy record --outcome deployed` |
| `deploy_failed` | `blocked` | `resource deploy` failed, or `deploy record --outcome deploy_failed` |
| `rolled_back` | `note` | `deploy record --outcome rolled_back` |

The arguments are flat and top-level. `ops_id`, `workstream_id` and `task` are each left out when unknown:

```json
{
  "ops_id": "ops-system-of-record",
  "workstream_id": "workstream:01M7Z8Q1TYGJRP0X85Z7Z88N90",
  "task": "CW-20261121-0155",
  "state": "done",
  "kind": "deployed",
  "summary": "tether-hub 263eff6a1b2c deployed, health http://127.0.0.1:8991/healthz 200",
  "evidence": [
    {"kind": "cerberus.deploy", "ref": "<operation id>"},
    {"kind": "commit", "ref": "263eff6a1b2c"},
    {"kind": "health", "ref": "http://127.0.0.1:8991/healthz 200"}
  ],
  "idempotency_key": "cerberus-deploy-<operation id>-deployed"
}
```

- The evidence `kind` is `commit` when the revision looks like a commit hash, otherwise `revision`.
- A deploy with no known id **is still posted**; Ops files it as unlinked. Cerberus never skips a post for a missing id and never refuses a deploy for one.
- Cerberus writes no Torque comment itself. Ops mirrors the post to the task.
- For `resource deploy`, the revision is the checkout's short commit and `health` is `<health url> ok|failed` when the resource declares `health_check.url`, else plain `ok|failed`. `deploy record` carries whatever `--revision` and `--health` say.

The same fields (`ops_id`, `workstream_id`, `task`) are carried flat on the exported `deploy.state_changed` event, and on the audit record (new fields `ops_id`, `workstream_id`, `task`, `revision`, `health`, `deploy_outcome`).

## Naming the item

`cerberus resource deploy|reload|apply|ensure-fresh` and `cerberus deploy record` take `--ops-id`, `--workstream` and `--task`. The CLI resolves the first two steps below and sends the result as `ops_id`, `workstream_id` and `task`; the serving Cerberus applies the mapping. These fields only annotate the records and the post: an older server that ignores them runs the same operation, and its outcome is posted as unlinked. Each is resolved on its own, first match wins:

1. the flag;
2. the caller's environment: `OPS_ID` (ops id), `TETHER_WORKSTREAM_ID` (workstream), `TETHER_TASK_ID` (task);
3. the serving Cerberus's mapping (`cerberus.ops.map`): the resource's entry, then its project's (ops id and workstream only; a task has no mapping);
4. empty.

## `cerberus deploy record`

For a deploy Cerberus did not run, such as the release scripts for the Tether hub, outposts and Surface:

```
cerberus deploy record --resource tether-hub --revision v1.4.2 \
  --outcome deployed --health "http://127.0.0.1:8991/healthz 200" \
  [--ops-id ...] [--workstream ...] [--task ...]
```

It is a client of `POST /api/deploys/record` (`cerberus.operate`). The serving Cerberus writes the audit record on its chain (the exporter turns it into one terminal `deploy.state_changed`: `succeeded`, `failed` or `rolled_back`) and posts the outcome in the background, after the command returns. There is no policy decision: nothing runs. Nothing is deployed or restarted. In observe mode the route answers 409 `observe_mode`.

## Configuration

The `ops` block of the `cerberus` config, in the `SUBSTRATE_CONFIG` override file (the old `ops:` section of `events.yaml`, same keys; `cerberus migrate-from` carries it). It is read when `cerberus serve` starts, so an edit takes a restart.

```yaml
cerberus:
  ops:
    enabled: true                       # default false
    endpoint: http://127.0.0.1:8994/mcp # Ops MCP endpoint
    token_file: ~/.config/ops/operator.token
    actor: msg://agent/<agent>          # X-Actor
    tool: status_post                   # the tools/call name
    timeout: 5                          # seconds per attempt
    retries: 2                          # attempts after the first (0 to 10)
    map:
      resources:
        tether-hub: {ops_id: tether, workstream_id: "workstream:01..."}
      projects:
        surface: {ops_id: surface-ops}
```

An unknown key refuses the start, naming the block. The request is a JSON-RPC `tools/call` over HTTP POST with `Authorization: Bearer <token file contents>`, `X-Actor`, and `X-Task-Id` when a task is known. The token is read from the file on each attempt and never logged.

When `cerberus serve` stops, it waits up to 30 seconds for the posts in flight, after the background loops and before the approvals sweeper (plan section 4.4, step 3).

## Failure behavior

Posting is best effort and runs off the deploy's path. It never fails or delays a deploy or a `deploy record`. A transport error, timeout, HTTP 5xx or 429 is retried (bounded by `retries`, same idempotency key); a refusal from Ops (a JSON-RPC error or a tool error) is final. Failures are logged as `ops_sink.post_failed` with Ops's error code. Refusals are expected until the Ops service accepts the extended `ops_status_post` arguments.
