# Policy

> **Status: pre-release.** Policy runs in **shadow mode** until you switch
> it on: every decision is recorded, and nothing is refused on its account
> except the built-in protections, which are always enforced, and the scopes
> you enforce with `cerberus policy enforce`. The built-in protections cover an
> agent's write, lifecycle, destructive or exec operation on a target labeled
> `env: prod` or `admin: owner`.

Cerberus authorizes every operation it runs against a policy, on every
surface: the CLI, the daemon socket, the web console and MCP. The decision is
one of these:

| Decision | Meaning once enforced |
|---|---|
| `allow` | Runs. |
| `dry_run_only` | The preview runs; the real run is refused. |
| `approve` | Runs once someone approves it. For a human in a terminal, that is a typed confirmation that shows the plan. |
| `deny` | Refused, with a reason. |

**The most restrictive matching rule wins** (`deny > approve > dry_run_only >
allow`). There is no rule order to get wrong, and every decision can be
explained by listing the rules that matched.

## What Cerberus bounds

**Cerberus bounds an agent that has only its MCP tools. It supervises an agent
that has a shell running as you, and does not bound it.**

- **An MCP-only agent** reaches Cerberus as an agent, and it can't change
  that. Policy, the built-in protections, approvals and the brakes all apply
  to it, and the passkey approvals it asks for are decided by a person.
- **A process with a shell running as you** can do more:
  - claim to be a person at the CLI;
  - pass the terminal checks with a pseudo-terminal;
  - get a console session from `cerberus web open`, or run a console of its
    own;
  - edit the files under `~/.cerberus`;
  - replace the `cerberus` binary itself.

  Cerberus records what it does, and for the one step it guards hardest,
  enrolling a passkey, asks the person at the Mac. What it can't do is
  produce a passkey assertion, so an approval, lift or break glass that needs
  your passkey still needs you.
- **Making the rest a boundary** would need two things:
  - signed binaries with the hardened runtime, and a keychain item gated on
    user presence that only those binaries can read;
  - then daemon-issued console sessions, so a console's "a person here" can't
    be claimed without one.

  That work is on the roadmap after beta (CERB-GAP-944).

## Layers

An operation that reads its target but touches the local filesystem is
authorized as at least a **write**. `ssh get` and `get_dir` download into a
local path. They can overwrite the operator's files, so a rule, baseline or
token scope that allows reads doesn't cover them. The audit log still records
the declared effect.

1. **Baseline**, by effect class and caller kind:

   | effect | human | agent |
   |---|---|---|
   | read | allow | allow |
   | read_sensitive | allow | approve |
   | write | approve | approve |
   | lifecycle | approve | approve |
   | destructive | approve | approve |
   | exec | approve | approve |
   | admin | approve | deny |
   | *no effect declared* | deny | deny |

   A human's `lifecycle` operation on a local resource labelled `env: dev` is
   `allow`, so day-to-day local work does not prompt. Automation is read as an
   agent.

2. **Target defaults**, from each resource's labels (see the setup guide's
   "Label Every Resource For Policy"):
   - `admin: owner` denies write, lifecycle, destructive and exec. The owning
     team administers it. Use a per-kind admin, such as
     `admin: { default: owner, docker: self }`, where you run part of it.
   - `admin: shared` requires approval for destructive and exec.
   - `env: prod` requires approval for write and lifecycle, and out-of-band
     approval for destructive.
   - **Unknown reads strictly.** An undeclared admin is read as `owner`, and
     an undeclared env as `prod`.
   - An **ad hoc** target, one named by connection settings such as
     `--host` rather than by a registered resource, is denied unless the
     caller holds the `adhoc_targets` grant. Humans hold it by default;
     agents do not.

3. **Your policy files**, `~/.cerberus/policy/*.yaml` and
   `~/.cerberus/policy/providers/*.yaml`:

   ```yaml
   version: 1
   providers:
     cloudflare:
       rules:
         - id: zones-by-hand
           ops: [create_zone]
           decision: deny
           reason: Zones are created by hand.
   targets:
     - match: { env: prod, tags: [billing] }
       rules:
         - effect: [write, lifecycle]
           principal: { kind: agent }
           decision: deny
   principals:
     - match: { kind: agent, client: "ci-runner*" }
       grants: [adhoc_targets]
       rules:
         - effect: [read_sensitive]
           decision: approve
   ```

   A target `match` field may be negated with `!` (`owner: "!self"`), and
   `unknown` is a value like any other. Because the most restrictive match
   wins, an `allow` rule never loosens anything. To loosen a baseline cell,
   override it:

   ```yaml
   baseline:
     by_effect:
       write: { human: allow }
   ```

   A plugin's suggested policy is copied into
   `providers/<plugin>.yaml` when you accept its install review. It is a
   working file like any other, and applies only when you run
   `cerberus policy apply`.

## Commands

```bash
cerberus policy explain kubernetes.delete_pod --target dev-cluster --as agent
cerberus policy explain local.deploy --target notes-api            # as this terminal is classified
cerberus policy explain docker.stop --adhoc --as agent --working   # against your unapplied files
cerberus policy apply                                              # interactive
cerberus policy report --since 2026-09-01                          # what would be blocked
cerberus policy report --scope principal=agent,env=prod            # ...within one enforcement scope
```

- **`explain`** prints the decision and every rule that matched. It uses
  the applied snapshot, or the working files with `--working`.
- **Every policy file is read strictly.** An unknown key is an error, and so
  is a value outside its vocabulary: decision, effect, principal kind,
  approval channel and scope, `env` and `admin` in a match, posture, and
  grants. A typo can't silently widen or weaken a rule. A misspelled `ops`
  on an allow rule, read loosely, would allow every operation. `apply` and
  `explain --working` report the problem, and an applied snapshot that fails
  to read falls back to the baseline.
- **`apply`** runs only from an interactive terminal. It samples every
  declared operation, against every registered resource of its connector
  plus an unregistered and an ad hoc target, for a human, an agent and
  automation. It prints the decisions that change and applies when you type
  the confirmation. It writes `applied.yaml` and its hash, `applied.sha256`,
  and records the apply in the audit log. Policy never changes through the
  socket, the web console or MCP.
- **`report`** summarizes the recorded decisions that would be blocked. This
  is the list to work through before enforcement, and the data for choosing
  what to enforce first.
  - Each decision is made again under the policy applied now, and one the
    current policy no longer blocks is counted apart.
  - Decisions are grouped by deciding rule, caller kind and target, and each
    group lists its operations.
  - Each group names the approval it would need and its channel: a
    confirmation on your terminal, or out of band with a passkey. It also
    says whether that channel is ready. Out of band needs the daemon and an
    enrolled passkey outside a cool-down. An agent's terminal approval needs
    the daemon to hold it. A rule asking for two approvers can't be met by the
    old build; the Substrate build enforces it (`approvers: N`, below).
    The report flags every decision that enforcing now would refuse with no
    way to approve.
  - `--scope` narrows the report to what one enforcement scope would cover,
    with comma-separated `key=value` terms: `principal`, `env`, `effect`,
    `connector`, `target` and `rule`.

## The snapshot is checked

Only the applied snapshot decides, never the working files. On every load,
the snapshot is compared with the hash `apply` wrote beside it, and with the
hash the newest apply recorded in the audit log. `applied.sha256` vouches only
for itself, so a snapshot rewritten together with it, or a snapshot that was
deleted, doesn't match the log. A snapshot that doesn't match is not used.
Every decision is then marked `snapshot: mismatch`, and the load is recorded
as `policy_snapshot_changed`. Run `cerberus policy apply` again to restore it.

A mismatch keeps the **last verified snapshot**. Each apply records the
snapshot it wrote on its outcome record, so its deny rules, rates, circuit
breaker and enforcement all stay in force. It doesn't fall back to the
baseline's defaults. An apply recorded before this, which carries only its
enforcement, keeps that enforcement over the baseline. An apply past a break
in the audit chain vouches for nothing, and everything is enforced until the
chain is reanchored (`cerberus audit reanchor`) and the policy applied again.
With no apply recorded at all, as on a fresh install or after the applies were
pruned, the snapshot files are all there is. `cerberus status`, `posture show` and `policy
explain` show what is enforced, as the daemon reads it. On a mismatch they
name it and the snapshot enforced instead. `policy apply` shows its flips
against that snapshot, and `posture set` and `policy enforce` refuse until
the mismatch is resolved.

This makes a change **detectable, not impossible**. A process running as your
user can edit anything under `~/.cerberus`.

## In the audit log

Every recorded operation carries its decision:

```json
"policy": {
  "decision": "approve",
  "matched_rules": [{"rule": "baseline.lifecycle.agent", "decision": "approve", "reason": "…"}],
  "would_block": true,
  "snapshot": "sha256:…",
  "shadow": true
}
```

The error codes `policy_denied`, `approval_required`, `approval_pending`,
`approval_expired` and `plan_stale` are reserved for enforcement. Nothing
returns them yet.

**The console's own writes are operations too.** Each of these is an `admin`
operation on the `console` connector, gated and recorded like any call:

| Write | Operation |
|---|---|
| Saving a connector's declared credentials (the Credentials page) | `provider_save` |
| Registering or deregistering a project config | `registry_register`, `registry_deregister` |
| Restoring a config backup | `config_restore` |

The record names what changed in the clear: the connector's id, the names of
the credentials set or cleared, and the config and backup paths. Everything
else is a keyed digest, and a credential is named, never shown. A
lockdown stops them, and under enforcement for humans they need your approval,
as any admin operation does.

The daemon makes these writes, so the approval lives with its broker, and
the console's confirm dialog handles them the way it handles a resource verb
(see "In the console" below). Each write's plan binds what it would change as
it reads now: the file a registration reads, the backup and the config a
restore swaps. A connector's credentials are bound by keyed digest and travel only to
the daemon, over its socket. The daemon writes only a secret the connector
declares (a built-in's definition, an installed plugin's manifest), under
that connector's id, and refuses any other id or key before anything is
stored. A secret a connector reads per resource (ssh's key, as
`ssh/<resource-id>/key`) is not offered and is refused, with the
`cerberus secrets set` command that does set it. The page reports whether each
secret is stored, stored as a reference, or missing, without resolving any
reference.

Registry, credential and restore writes carry no labels of their own, so
they need out-of-band approval wherever policy asks for one.

**An in-process mutation needs Cerberus's real state.** The brakes, policy,
approvals and audit log live under your account's home, and the CLI finds them
through `$HOME`. So a mutation the CLI runs in its own process is refused when
`HOME` is not your account's home as the system records it (looked up by uid,
never from `$HOME` or `$USER`): `HOME=/tmp/x cerberus --config … ssh exec …`
would otherwise run under a scratch lockdown, a scratch policy and a scratch
audit log. The refusal is `audit_unavailable` and names both directories.
Reads, dry runs and plans still work, and so does anything routed through the
daemon, which reads its own state.

## Switching enforcement on

Until you switch it on, policy runs in **shadow**: every decision is recorded,
and nothing is refused except the built-in protections.

The built-in protections are enforced whatever the mode. They cover an agent's
(or an unknown caller's) write, lifecycle, destructive or exec operation on a
target labeled `env: prod` or `admin: owner`. On a new install, an agent that
sets `acknowledged` itself still can't change a production target or one its
owner administers: it gets policy's decision (`policy_denied` for an
`admin: owner` target, `approval_required` for production). A pipeline counts too: its
stages call the connector directly, so a run is labeled with what its stages
change. An agent's run of a pipeline that deploys, starts or stops a
production or `admin: owner` resource is covered, and so are its stages, which
run as automation acting for that agent. A person's calls, and targets with no
`env` or `admin` label, are in shadow until you enforce them. `cerberus posture show` says exactly which is which.

`cerberus policy report` shows what policy would have blocked, and what
enforcing it would need. When the shadow data says a scope
is ready, enforce it:

```bash
cerberus policy report --since 2026-09-01 --scope principal=agent,env=prod
cerberus policy enforce --scope principal=agent,env=prod --id agents-prod
```

`policy enforce` runs on a terminal. It shows the report for the scope over
`--since` (seven days by default), including the would-blocks that would now
be refused with no channel ready to approve them. It then shows the
enforcement before and after and asks for a typed confirmation. It writes
`enforcement.yaml`, the working file it owns, and applies through the same
snapshot path as `policy apply`:

```yaml
enforcement:
  mode: shadow          # or enforce: everything
  enforce:
    - id: agents-prod
      match: { env: prod }
      principal: agent  # or "!human"
      effect: [destructive, exec]
```

A scope is enforced; everything else stays shadow. `--all` enforces
everything, and `--off` returns a scope, or with `--all` the mode, to shadow.
Every change is recorded (`enforcement_changed`, and the apply record
carries the section), notifies, and shows in `cerberus status`, `posture show`,
`policy explain` and the console header. Changing policy itself is never
enforced: it has its own terminal gate, and enforcing it would lock the way
back to shadow.

If the applied snapshot is a mismatch (see above), enforcement doesn't
silently switch off. Cerberus enforces the last verified snapshot's
enforcement, read from the hash-chained audit log. If that can't be
determined, it enforces everything. Either way it says so loudly, and
`cerberus policy apply` puts it right.

## Egress: what comes back

Results label the text in them. `untrusted` is text Cerberus didn't compose:
logs, command output, and names or descriptions a vendor or anyone with push
access can set. `personal` is personal data. Over MCP, a labeled result says
where that text is, both in `_meta` and in a second content block. By default
everything is delivered, labeled.

An `egress:` section shapes labeled output for a caller and target:

```yaml
egress:
  - id: agent-logs-off-dev
    match: { env: "!dev" }        # a target match, as in targets:
    principal: { kind: agent }
    effect: [read_sensitive]      # optional: only operations of these effects
    label: untrusted              # untrusted | personal
    action: cap                   # pass | cap | mask | refuse
    lines: 200                    # cap only: lines of text, or list entries
    mode: enforce                 # shadow (the default) | enforce
```

- **Shadow first.** A rule without `mode: enforce` changes nothing. Each
  outcome record carries an `egress` entry saying which rule matched, where,
  what it would have done and how much it would have withheld. A shadow rule
  never displaces an enforced one: when both match, the enforced rule applies,
  and a stricter shadow rule is recorded beside it as what it would have done.
- **Enforced.**
  - `cap` keeps the first lines and adds "[cerberus: N more lines withheld
    by egress rule …]".
  - `mask` replaces the text with a note of what was masked and by which
    rule.
  - `refuse` on a read answers `egress_refused`, saying which rule withholds
    which label. On anything that isn't a read, the operation has already
    run, and an agent told it failed would run it again. So there `refuse`
    reports success with the output replaced by a note naming the rule, and
    the outcome records `refuse→withheld`. `policy explain` and
    `policy apply` warn about any refuse rule that can match such an
    operation; `effect: [read, read_sensitive]` limits it to reads.
  - Nothing is dropped silently.
- **Most restrictive wins, among the rules that enforce.** `refuse`, then
  `mask`, then `cap` (the smaller limit when two apply), then `pass`. The
  strongest enforced rule is applied. With none enforced, the strongest
  shadow rule is recorded.
- **Where it applies:** connector and plugin results, resource logs,
  resource deploy/apply/sync results (their build and install output), and
  pipeline runs (their stage and run errors). Plugin output without labels is
  untrusted as a whole. A typed result that a refusal withholds keeps its
  type and its success. Each labeled field reads "output withheld by egress
  rule …", so a caller never reads a success as a failure.
- **`policy report`** ends with an egress summary from the outcome records:
  each rule, label, action, principal and target, how often, how much it
  withheld, and whether it applied or would have (shadow).

Approving before reading is separate from this and already in place:
`read_sensitive` operations need approval for agents under the baseline.

## Approvals

> **Who approves, on the Substrate build: whoever holds the grant.** Deciding
> an approval needs the `cerberus.approve` scope, held by any principal the
> operator grants it to (the owner role holds every scope), on any surface:
> the console's approvals page, `cerberus approvals approve|deny|revoke|ack-break-glass`,
> the API, or the MCP tool `cerberus_approval_decide`. Whether a principal may
> approve its own request is `cerberus.approvals.allow_self_approval` (default
> `true`). A rule's approval with `approvers: N` waits for N distinct approving
> identities, and one deny decides it. Passkeys are not used. The caller's kind
> (person, agent) and surface choose default policy, never who may approve.
> The full model, with recommended defaults, is in `docs/architecture.md`
> (Authority and approvals). The passkey, same-surface and terminal-only rules
> below describe the old build.

Once enforcement is on for an operation, which you switch on scope by scope
with `cerberus policy enforce` (below), an `approve` decision becomes an **approval request**. The
daemon holds requests in `~/.cerberus/approvals/events.jsonl` (mode 0600,
append-only, replayed at start), and each one moves through a lifecycle:

- `pending` → `approved`, `denied`, or `expired`;
- `approved` → `consumed` (used by exactly one call), `expired`, or `revoked`.

Every transition is an audit record: `approval_requested`,
`approval_decided`, `approval_consumed`, `approval_expired` and
`approval_revoked`. The caller gets `approval_pending` with the approval's
id, expiry and the command that decides it.

```bash
cerberus approvals list [--status pending]
cerberus approvals show <id>
```

### Deciding an approval

```bash
cerberus approvals approve <id>
cerberus approvals deny <id>
cerberus approvals revoke <id>     # withdraw an approval before it is used
```

On the old build these run only on an interactive terminal, never from a
script or an agent; on the Substrate build they run with the CLI's key, which
needs `cerberus.approve`. `approve` shows the request in full, and is confirmed by typing the target's
name. The console's Approvals page does the same. The request shows:

- who asked;
- the plan hash;
- **what the call would run**: the plan the approval binds to, and the
  call's arguments.

Cerberus stores those with the approval when it is asked for, as they will
run. Only two things are hidden: a credential value the request resolved, and
a field named for a credential. Neither reaches the approvals store.
Nothing the requester wrote is rewritten. A command the redaction rules would
have hidden is shown verbatim and flagged, so you see the command that runs,
not `[REDACTED]` where it is. A zero-width or direction-changing character is
shown escaped and flagged. The flagged strings are listed with the request:
**look closely** at those. The arguments, and a
preview that echoes them, are marked **written by the requester, not
Cerberus**. An agent wrote them, and a passkey proves you were there, not that
you read them: check what the command, path or input actually is, whatever
the requester said it was in chat. A view over 32 KiB is replaced by a note
rather than cut, and the approval still binds the whole plan by its hash. An
approval asked for before approvals stored their plan says so.

On the old build, the surface a request came from can never approve it: a
request made over MCP is approved on the terminal or the console, and an MCP
client never approves anything. On the Substrate build, self-approval is
compared by identity (the same user or API key), not surface, and is the
operator's setting. Anyone who can decide can deny.

The one exception is the passkey. An out-of-band approval, below, may be
approved on the surface that asked for it, when the approval carries a
passkey assertion that verifies. The passkey is the part an agent driving that
surface can't produce. It's how the console approves an approval it asked for
itself, its own writes among them. It never applies to a confirmation on the
call, and never over MCP. Such a decision is shown as `(passkey, same
surface)` in `cerberus approvals show` and on the console, and recorded with
`decided_same_surface` in the audit log. (Operator decision, 2026-09-30.)

### Out-of-band approval, with a passkey

A request whose target is production or has no env label, has a shared
admin, or is owned by someone other than you is approved **out of band**: on
the console, with a passkey (Touch ID or a security key) enrolled for this
Cerberus. That is proof a person was there, and an agent running as you
cannot produce it. For such a request, `cerberus approvals approve <id>`
prints and opens a one-time link to its page on the console.

Enroll a passkey once, from a terminal:

```bash
cerberus web                         # the console, if it is not running
cerberus approvals enroll [--label "laptop touch id"]
cerberus approvals keys              # what is enrolled
cerberus approvals keys remove <fingerprint>
```

`enroll` prints and opens a console link, good once and for ten minutes,
where the browser creates the passkey. The first key is trusted on first use.
After it, adding a key or removing one has to be confirmed with a key that is
already enrolled.

The daemon checks this as well as the CLI. It allows an enrollment only for
the claim a person at the CLI on an interactive terminal makes. It accepts
the ceremonies that follow only from a person's claim at the console or the
CLI. An agent over MCP, automation, a verified token caller, or a caller that
makes no claim or claims to be an agent is refused with `approval_required`.

The claim alone would not stop a process running as you with a shell. The
claim is self-reported: that process can send a person's claim to the
socket, or run `cerberus approvals enroll` under a pseudo-terminal.

So allowing an enrollment also needs fresh operator authentication. On macOS,
this asks the person at the Mac to allow it,
through a check the daemon raises itself. The daemon runs `cerberus-presence`,
installed next to `cerberus`, which asks through LocalAuthentication: Touch
ID, or your account password. `cerberus approvals enroll` shows the prompt on
your screen, and nothing is allowed until you answer it.

Where the check can't be raised, enrollment is refused, never falling back to
the claim. That covers:

- an unsupported operating system;
- on macOS, no login session at the Mac's screen, as over ssh;
- a missing macOS helper, or missing Linux polkit setup.

On Linux, including SSH, the daemon checks the socket peer's PID, start time
and UID through polkit. The CLI registers `pkttyagent` for its own process;
polkit authenticates the Linux account in that terminal. An administrator
installs the narrowly scoped enrollment action once, with `auth_self` for all
sessions and no cached authorization. Cerberus rejects automatic or retained
grants. Passwords never pass through Cerberus. See [Linux setup](install.md#linux-enrollment-over-ssh).

The prompts are rationed, so nothing can wear you down with them:

- only one enrollment prompt is active at a time;
- after you refuse or cancel one, none is raised for five minutes, and the
  refusal says until when;
- each prompt raised is recorded in the audit log, with its answer.

To recover, run the enrollment from a terminal in the Mac's own login
session. The daemon records the helper's digest the first time it uses it,
and refuses a helper that changed while it was running.

This raises the bar for a process running as you to replacing the daemon or
the helper, which is noisier and is recorded. It is not a boundary against
that process: neither binary is signed yet (see "What Cerberus bounds"
below).

Passkeys work on `localhost` and on the configured public HTTPS console
hostname. `--listen` names a console on another port. For a remote browser,
configure the public URL as described in [installation](install.md); the
browser's hostname determines the passkey relying party.

Every enrollment is recorded in the audit log; macOS also raises a desktop
notification.
`cerberus status` shows it for a day, so you notice an enrollment you did not
make. Until a key is enrolled, `status` and the console header say that
out-of-band approval is not set up.

The key registry is checked against the audit log. If it is changed any other
way, for example by editing the file, out-of-band approvals are refused for 24
hours. `status` and the console show the cool-down and when it ends. Only
enrollment records the audit chain vouches for count. A key added with a
forged record beside it, past a break in the chain, starts the cool-down like
any other outside edit.

With the daemon down, these read the store directly. The in-process CLI
without a daemon can only confirm a call on the terminal itself. A call that
needs out-of-band approval is answered with how to start the daemon.

### Plans, and using an approval

An approval is for one **plan**: what the call would do, hashed. The plan
names the operation, the resolved target with its labels, a keyed digest of
the arguments (never the arguments), the operation's dry-run preview where it
has one, and for a plugin, the digests of the binary and the config that would
run. A plan never contains a credential value.

The plan is computed when the approval is asked for and again when it is
used, by the same function. Once an approval is decided, retry the call with
exactly the same arguments and its id:

```bash
cerberus connectors exec <connector> <operation> --arg … --ack --approval <id>
```

The approval is spent before anything runs, so it runs at most once. The
outcome's audit record carries `approval_id` and `plan_hash`. A retry is
refused, and nothing runs, when:

- the approval has expired: `approval_expired`;
- anything in the plan changed, such as an argument, the target's labels, the
  preview, or the plugin binary: `plan_stale`. Ask again without the id;
- it was already used, denied or revoked: `approval_required`;
- it belongs to another caller: `approval_required`. An approval is the
  requester's. The principal's kind and channel must match, and so must its
  session where the request carried one. For a verified mcp-http caller,
  the token's issuer and subject must match too. The same applies to a
  grant.

To see the plan and its hash without running anything:

```bash
cerberus connectors plan <connector> <operation> --arg …
```

This is recorded like a dry run. It runs the operation's preview, and for a
plugin that means a call to the plugin, so a plan is computed only when you
ask for one or when an approval is asked for or used.

A resource verb's plan is the resource's definition (as a keyed digest, since
its environment can carry values), the build output `apply` and `sync` would
install with its sha256, the checkout's commit and dirty flag for `deploy`,
the launch agent `apply` and `deploy` would write (as a keyed digest), and the
resource's observed state. An approval to stop a service does not stop it
after it has been redefined or restarted as something else.

A call reads its definitions once. A resource verb's target labels, its plan
and its run all come from one read of the config. So do an ssh or docker
operation's labels, plan and run, from one read of the configured resource it
names. A definition edited between the gate and the run therefore doesn't
run: the call runs what it was checked against, and the next call reads the
edit. An ssh or docker plan also binds a keyed digest of the target as it
would run, with the configured resource merged in. An approval doesn't
outlive an edit to the host, key, context or compose file it was for.

The same holds after the call:

- **Deploys.** A deploy reads its checkout once. The plan binds the commit
  and, for a dirty tree, a digest of the uncommitted changes: the diff
  against HEAD and every untracked file that isn't ignored. Under the build
  lock, a tree that changed since the gate read it is refused with nothing
  built.
- **The monitor.** It restarts a workload only with the definition a gated
  `apply`, `deploy`, `reload` or `sync` last started it with, recorded as a
  keyed digest in `~/.cerberus/runtime/applied.json`. A definition edited
  since then isn't restarted until a person applies it. A workload the
  monitor has no record for is taken as it is, and recorded.

```bash
cerberus resource plan <id> deploy|apply|reload|stop|sync|remove
cerberus resource stop <id> --ack --approval <id>
```

A pipeline run's plan is every action of every stage in order (a shell
command with its directory and the names, never the values, of the
environment variables it inherits, or the resource verb), and the pipeline's
definition and each resource it names, as keyed digests. Each action that
changes a resource (build, deploy, start, stop) also carries that verb's own
plan, exactly as `cerberus resource plan` would compute it, so a pipeline that
deploys a resource binds that deploy's checkout, build output and launch
agent. An approved run
executes the definition the plan was checked against, not the config as it
reads a moment later.

```bash
cerberus pipeline plan <id>
cerberus pipeline run <id> --ack --approval <id>
```

A plan is asked for on its own route. A daemon that predates plans refuses
the request rather than running the verb, and the CLI says to restart it.

### Confirming on your own terminal

When policy wants a `tty_confirm` approval and you run the command yourself
in an interactive terminal, you don't need a second command. Cerberus shows
the plan: the effect, the target with its labels and which process computed
the plan in bold, then what would run and the full plan hash. It asks you to
type the target:

```
Type the target (notes-api) to confirm, or anything else to cancel:
```

`y` is not a confirmation. Typing the target sends the call again on its
confirm route with the hash of the plan you were shown. That one call
decides the approval the first attempt asked for, spends it, and runs, so
nothing is left pending. If the plan changed in between, the call is
refused as `plan_stale` and nothing runs.

A confirmation is refused, and the approval is left as it was, when:

- the target is `env: prod`, shared or not yours, or the rule asks for out
  of band. Those are approved with `cerberus approvals approve` and a
  passkey;
- the caller is not a person at the CLI: an agent, an MCP client, or a
  command whose stdin or stdout is not a terminal;
- the approval named belongs to another caller or is no longer pending.

`--ack` is still needed where the operation requires it. A confirmation
doesn't replace it. Without a daemon, a confirmation is recorded in the
audit log (requested, decided and consumed) under an id of its own, since
nothing holds it.

**In the console**, the confirm dialog does the same thing for resource
actions, pipeline runs, deployment-profile runs, connector operations and
the console's own writes.
It shows the effect, target, labels and which process computed the plan in
bold, then what would run and the full plan hash, and it enables **Confirm
and run** only once the target is typed. Only a signed-in console session
can confirm. The console marks its session on the request after checking
the cookie, and a web request without that session is refused. When the
approval has to be met out of band, the console shows it in place instead,
on the page you're on. Type the target and approve with your passkey, and
the call is sent again under the approval. This covers resource actions,
pipeline runs, connector operations, the console's own writes
and a brake lift, so nothing sends you to another page to approve.

`make smoke-confirm` drives the dialog in headless Chrome against a scratch
daemon.

**This is a floor, not a boundary.** "A person at the CLI" is what the
terminal says about itself, so a program driving a pseudo-terminal could
claim it. The same goes for "a console session" as the daemon hears it,
since the console's claim travels over the socket. Confirming on the call protects against an agent that follows
the rules. Out-of-band approval with a passkey is the boundary.

### Grants: approving more than one call

An approve rule can ask for a **grant** instead of a single-use approval:

```yaml
targets:
  - match: { env: dev, owner: self, admin: self }
    rules:
      - { id: dev-restarts, ops: [reload], decision: approve,
          approval: { scope: window, ttl: 30m } }
```

- `once` (the default) is spent by one call and bound to its plan.
- `window` covers every call of the same operation, on the same target, by
  the same requester (the same kind and channel, so an agent's grant never
  covers your own call, or the reverse), for the TTL from when it was
  approved.
- `session` also binds the requester's session. With no session to bind to,
  it is a once approval.

Once approved, a grant needs no approval id: a later call it covers runs
under it, and each use is recorded as `grant_used`. Approving one records
`grant_created`. A grant is re-checked on every use:

- it never widens a `deny`;
- a rule narrowed to `once`, or to out of band where the grant was met on
  a terminal, is not covered by the grant it gave;
- an out-of-band grant's passkey proof is verified again.

Revoke a grant with `cerberus approvals revoke <id>` or from the console's
approvals page (`grant_revoked`). `cerberus status` and the approvals page
list every active grant.

Grants are allowed wherever your policy allows them. On a prod, shared or
not-ours target that is your choice, and it is loud. `policy apply` and
`policy explain` flag any rule that could give one there, `cerberus status`
marks each active one with `!`, and every use carries
`grant_on_protected_target: true`.

### Break glass

When policy asks for an approval you can't get in time, a caller holding
`cerberus.approve` can break glass on its own call:

```bash
cerberus resource stop <id> --ack --break-glass --reason "the incident needs it now"
```

`--break-glass --reason` works on the resource verbs, `resource ensure-fresh`,
`connectors exec` and `pipeline run`. Cerberus shows the plan under a **BREAK
GLASS** banner and, on a terminal, asks you to type the target; with no
terminal (an agent or a script) it uses the target the plan names. The call
goes to its break-glass route (`…/break-glass`, with `break_glass: {reason,
typed}` in the body) and gets past the `approve`, whatever channel or number
of approvers it asked for. It **never gets past a `deny`**.

Break glass requires all of these:

- `cerberus.approve`, on any surface and any principal kind (a caller without
  it is refused, naming the scope);
- a reason;
- the target typed as the plan names it;
- the serving Cerberus, which keeps its record.

On a prod, shared, not-ours or unlabeled target, holding the scope isn't
enough: the call asks for an out-of-band approval, labeled BREAK GLASS on the
console with its reason and plan. A principal holding `cerberus.approve`
approves it, then the same command runs with `--break-glass --approval <id>`.
Breaking glass is self-approval, so with
`cerberus.approvals.allow_self_approval: false` it is completed out of band
like this on every target, approved by another principal.

It is loud:

- a `break_glass` audit record is written before the call's intent;
- the operator gets a desktop notification;
- the console header shows a red badge for a day;
- `cerberus status` lists it until a principal holding `cerberus.approve`
  acknowledges it with `cerberus approvals ack-break-glass <id>` (or
  `POST /api/approvals/{id}/ack-break-glass`, or on the console).

Break glass is limited per target: by default 3 uses per rolling 24h, set in
policy with `break_glass: {per_target: 3, window: 24h}` and changed with
`cerberus policy apply`. `policy explain` and `posture show` print the limit.

### Rate limits

An `allow` or `approve` rule can cap how often it lets a call through:

```yaml
principals:
  - match: { kind: agent }
    rules:
      - { id: agent-deploys, ops: [deploy], decision: approve, rate: 5/h }
```

`rate:` is `N/m`, `N/h` or `N/d`. A rule with a rate needs an `id`. The id
names the rule's counter, so the count survives edits that move the rule
around the file.

**What counts:**

- Calls the rule matched **that ran**, including ones that ran and failed.
- Each caller is counted separately: an agent's MCP session, or a person's
  client and uid. Each effect is counted separately too.
- The window slides: a call leaves it one window after it ran.
- Calls that were refused don't count, and neither do dry runs, plans, or the
  daemon's own automation.
- A plugin's own preview is the exception. It runs the plugin's code with its
  credentials, so it counts, as `read_sensitive`. Past the limit it is denied
  like a call.

**Past the limit, the call is denied.**

- Where enforcement is on, it's refused as `policy_denied`. The refusal names
  the rule and the time the next call is allowed.
- In shadow, the call runs and is recorded as a would-block under the rule
  `rate.<id>`. `policy report` counts it with the other would-blocks.
- An approval doesn't get past a spent rate, and neither does break glass,
  because the limit is a deny.

The counters live in whichever process gates the call. They are seeded from
the audit log the first time a rate matters, so a daemon that restarts counts
what already ran in the last day. `policy explain` marks a matched rule's
rate with `[rate 5/h]`.

### The circuit breaker

The breaker stops an agent that keeps running into policy:

```yaml
circuit_breaker: { denials: 5, window: 10m }
```

After that many **real** policy denials within the window, the agent's
session is suspended. A real denial is a `policy_denied` refusal where
enforcement is on. Shadow would-blocks don't count.

While a session is suspended:

- every call from it except a plain read is refused as `session_suspended`,
  in every enforcement mode;
- the refusal tells the agent to stop, and names the reset command;
- there is no automatic reset.

Each trip shows up in these places:

- a `brake_changed` audit record and a desktop notification;
- a `SUSPENDED` line in the console banner;
- a `!!! BREAKER` line at the top of `cerberus status`, with the count of
  suspended sessions.

To reset a suspension, a person types a phrase:

```bash
cerberus breaker list
cerberus breaker reset <suspension-id>    # on a terminal: type "reset <id>"
```

The console's Reset button asks for the same phrase, and the daemon checks
it, so no surface can skip it. An agent can't reset a suspension.

A caller is counted the way rate limits count one: an agent's kind, via and
session, or its client and uid where it has no session. Only agents trip the
breaker. A person is the one who resets it, and suspending the operator's
own CLI would leave the fix behind the fault. Omit `circuit_breaker` and there
is no breaker. `policy explain` says whether it's on.

### Lockdown and freeze: the emergency brake

When something is going wrong and you want Cerberus to stop acting, engage
the brake:

```bash
cerberus lockdown --reason "an agent is looping"   # everything but plain reads
cerberus freeze --scope env=prod --reason "..."    # only the targets a scope selects
cerberus freeze list
```

A **lockdown** refuses every operation except a plain `read`. It refuses
`read_sensitive` too, so logs and command output stop as well. A **freeze**
does the same only for the targets its `--scope` matches. The scope keys are
`id`, `connector`, `kind`, `env`, `owner`, `admin` and `tag`.

Engaging is meant to be trivially easy:

- **one command, with no confirmation.** It works with the daemon down: the
  CLI writes the brake store itself, and the daemon reads it when it starts.
- **the Lockdown button in the console header**, with an optional reason
  and no typed phrase;
- **the `cerberus_lockdown` MCP tool**, so an agent can stop itself. The tool
  can only engage a lockdown. It is the one tool policy never gates.

The brakes run before policy, in every enforcement mode, shadow included.
A refused call answers `lockdown` or `frozen` (HTTP 423). The refusal says
who engaged the brake, when and why, and how to lift it. Host dry runs and
plans still work, because they run nothing. A **plugin's** dry run is
different: the preview is the plugin's own code, run with its credentials. So
the brakes treat it as the `read_sensitive` call it is. A lockdown or a freeze
on its target stops it, and a suspended session is refused it. It also counts
against the operation's rate (in its own `read_sensitive` bucket), and egress
policy shapes its result, as for any call. With split credentials it runs in
the plugin's read instance. Policy changes, approval decisions and the brakes
themselves are never braked, so the way back stays open.

It is loud:

- a red banner on every console page;
- `!!! LOCKDOWN` and `!!! FREEZE` lines at the top of `cerberus status`;
- a `Brakes:` line in `policy explain`;
- a `brake_changed` audit record and a desktop notification for every change.

Background work under a brake:

- **Auto-restarts.** Under a lockdown the monitor keeps restarting declared
  services, because pausing them would turn an incident into an outage.
  Under a freeze that covers a resource, its restarts pause. Each skipped
  restart is logged.
- **Pipelines** don't run under either kind of brake.

> **On the Substrate build** lifting a brake is an owner operation: a caller
> holding `cerberus.approve` lifts directly, and any other caller gets
> `approval_pending` and lifts with `--approval <id>` once a holder approved
> it. MCP callers follow the same rule. The paragraph below is the old build.

**Lifting is a person's act.** Run `cerberus lockdown --off` or
`cerberus freeze --off <id>` on an interactive terminal, and type the phrase
it asks for. An agent or an MCP client can never lift a brake. If a passkey is
enrolled, the lift is also approved with the passkey: the first `--off`
prints a console link, and you approve it there. Then either click **Lift
now** on the approval, or run the command again with `--approval <id>`. The
console's own Lift button asks for the same approval in place, and lifts
once you approve it with the passkey. With no passkey
enrolled, the terminal and the typed phrase are the floor. That floor applies
only when the passkey registry opens and holds no key. If the registry can't
be read, or it changed outside `cerberus approvals enroll` (it was deleted,
say), the lift is refused until the registry is repaired or the cool-down
ends. It never drops to the floor. Lifting needs the daemon, which is what
checks for an enrolled passkey.

The brake store is `~/.cerberus/brakes/`. It is hash-chained, like the other
stores. The daemon trusts the store only as far as the audit log agrees: if
the store and the log's `brake_changed` records disagree, the more restrictive
of the two applies. Deleting or editing the store therefore doesn't lift a
brake the audit log recorded. The daemon writes such a brake back into the
store, so it can be lifted the usual way.

Neither record lifts a brake on its own say-so:

- **A lift or reset in the store needs its proof.** An event without one is
  reported and not applied, however well it chains. Past a break in the
  store's own chain, events that engage a brake still apply, but lifts don't.
  The next lift a person makes takes the store up again from there.
- **A broken audit chain fails closed.** A brake engaged in any record past
  the break stays engaged, and a lift recorded there isn't applied. Lifting is
  refused with `audit_unavailable` until the chain is trusted again, because
  the lift's record wouldn't count. Look at what `cerberus audit verify`
  reports, then run `cerberus audit reanchor` on a terminal and type
  `reanchor`. That appends a record that acknowledges the problems, without
  rewriting anything, and the log is read as usual from there. `verify` keeps
  reporting the problems, noting that a reanchor acknowledged them.

### When an agent asks

> **On the Substrate build** an agent approves only if its key holds
> `cerberus.approve` (with `cerberus_approval_decide`); `next_step` says so,
> and otherwise asks the operator. Leaving `cerberus.approve` off agent keys is
> the recommended default. The rest of this section is the old build.

An agent working through MCP can't approve anything. There is no MCP tool that
decides an approval, and the daemon refuses a decision from an MCP client
whatever it claims to be. When one of its calls needs approval, the tool
answers with an error the agent can act on:

```json
{
  "success": false,
  "code": "approval_pending",
  "error": "docker stop needs approval (tty_confirm, rule …): approval apr_… is pending until …",
  "approval": {
    "id": "apr_…",
    "expires_at": "…",
    "channel": "tty_confirm",
    "approve_with": "cerberus approvals approve apr_…"
  },
  "next_step": "ask your operator to run `cerberus approvals approve apr_…` in their terminal, …"
}
```

`next_step` says what to ask you for. For an out-of-band approval, that's a
passkey on the console. The agent then calls `cerberus_approval_wait` with the
id, which returns when the approval changes state or after at most a minute.
Once you have approved it, the agent retries the same call with
`approval_id`. The approval is the agent's own: it runs that call once, with
those arguments, for that caller. `expired`, `plan_stale` and
`policy_denied` answers carry a `next_step` too.

For an out-of-band approval, a client that can open links for its user
(URL-mode elicitation, which Claude Code's changelog lists from v2.1.281) gets
something better than `approval_pending`: it's asked to open the console's
page for that approval, if a console is running. You approve there with your
passkey, and the agent's call finishes on its own, run again with the approval
id. If you decline, or don't decide within a minute, the agent gets
`approval_pending` for the same approval, never a new one.

That link travels down the agent's channel, so it is **not a console login**.
It signs its opener in for that one approval only:

- they can see the approval and its plan;
- they can approve it only with a passkey (denying is open to anyone, as
  everywhere);
- everything else answers 403 and names `cerberus web open`. That covers every
  other approval, passkey management, and every other page.

The approval is signed into the link's token, so the link can't be redeemed as
a full sign-in or for another approval. `cerberus approvals approve <id>` in
your terminal still signs you in to the full console.

**The store is not trusted on its own word.** Anything running as your user
can edit it. An out-of-band approval therefore carries proof that a person
was present, and that proof is verified again when the approval is used, so a
forged "approved" line lets nothing through.

**What the proof covers.** The passkey signs the call (operation, arguments
and plan) and also what makes an approval dangerous beyond it:

- the channel it was met on;
- its scope and TTL;
- the latest it may be used;
- who asked for it;
- the target, with its labels.

So an edit that widens a signed-for "once" into a standing grant, extends it,
moves it to a prod target or marks it as met on a terminal stops it
verifying. When the approval is used, Cerberus asks policy again which
channel the call needs. A call that now needs a passkey refuses an approval
that was met only on a terminal. Past a break in the store's chain, only
events that restrict (a consume, a revoke, an expiry, a denial) are applied.
An approval written there does nothing until it is decided again.

Approvals decided before this change carry the older proof. When the daemon
starts, it marks each of them `expired (re-approval required)`, and
`cerberus status` says how many need approving again.
