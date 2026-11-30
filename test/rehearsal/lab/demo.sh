# The demo: OLD (main, with slice 0 standby) installed and running for real as the operator's
# systemd user daemon, with representative state. Every name here is made up. As much as
# possible is produced by driving the old CLI and daemon; rh-gen (the old build's own writers)
# fills only what no verb produces: a past audit month, host-monitor history, issuance receipts.
# shellcheck shell=bash

DEMO_SINGLE=(amber basalt cinder dune ember flint garnet harbor indigo jasper kelp lumen mesa nimbus onyx prairie quartz reed sierra tundra)
DEMO_DEV=(umber vale willow xenon yarrow zephyr aster)
DEMO_STAGING=(cinder garnet lumen quartz)
DEMO_HOSTS=(hx-alpha hx-bravo hx-charlie hx-delta)
APPS="$LIVE_HOME/apps"

demo_descriptor() { # project-id resources-yaml
  local p=$1 body=$2
  mkdir -p "$APPS/$p"
  {
    printf 'kind: cerberus-project/v1\nowner: %s\nnamespace: local\nproject:\n  id: %s\n  name: %s\nresources:\n' "$p" "$p" "${p^}"
    printf '%s\n' "$body"
  } > "$APPS/$p/$p.cerberus.yaml"
}

demo_os_service() { # id project env
  cat <<EOF
  - id: $1
    name: ${1^} service
    type: process
    project: $2
    connector: local
    env: $3
    owner: self
    admin: self
    tags: [demo, os_service]
    config:
      dir: $APPS/$2
      command: ["/bin/sleep", "infinity"]
      mode: os_service
      supervisor: systemd_user
      run_from: workspace
EOF
}

demo_dev_session() { # id project auto_restart
  cat <<EOF
  - id: $1
    name: ${1^} dev session
    type: process
    project: $2
    connector: local
    env: dev
    owner: self
    admin: self
    tags: [demo, dev_session]
    config:
      dir: $APPS/$2
      command: ["/bin/sleep", "infinity"]
      mode: dev_session
      auto_restart: $3
EOF
}

demo_install_old() {
  set -e
  local d
  d="$(dirname "$LEGACY")"
  mkdir -p "$d" "$LIVE_HOME/.local/bin"
  install -m 0755 "$RH_BIN/cerberus-legacy" "$LEGACY"
  ln -sfn "$LEGACY" "$CLI_ON_PATH"
  # The operator's login keyring (gnome-keyring on the user bus), unlocked as a desktop session would.
  printf '%s' "${RH_DEMO_KEYRING_PASSWORD:-demo-keyring}" | live gnome-keyring-daemon --replace --unlock --components=secrets --daemonize >/dev/null
  sleep 1
  live cerberus init
  # A past month of the audit chain, written by the old audit sink with a clock in that month and
  # anchored as the old daemon anchors; the daemon continues the chain from its head.
  live "$RH_BIN/rh-gen" audit-backdated --dir "$OLD_TREE/audit" --month "$(date -u -d "$(date -u +%Y-%m-15) -1 month" +%Y-%m)" --pairs 700
  live cerberus install
  for _ in $(seq 1 30); do live cerberus daemon status 2>/dev/null | grep -q '"socket_ready": true' && break; sleep 1; done
  live cerberus daemon status
  # The old console, as the host runs it (loopback only).
  mkdir -p "$LIVE_HOME/.config/systemd/user"
  cat > "$LIVE_HOME/.config/systemd/user/$CONSOLE_UNIT" <<EOF
[Unit]
Description=Cerberus console (old)

[Service]
ExecStart=$CLI_ON_PATH web --listen 127.0.0.1:4783 --open=false
Restart=always

[Install]
WantedBy=default.target
EOF
  live systemctl --user daemon-reload
  live systemctl --user enable --now "$CONSOLE_UNIT"
}

demo_descriptors() {
  set -e
  local p env body i
  for p in "${DEMO_SINGLE[@]}"; do
    env=dev
    for s in "${DEMO_STAGING[@]}"; do [ "$s" = "$p" ] && env=staging; done
    demo_descriptor "$p" "$(demo_os_service "$p-api" "$p" "$env")"
  done
  # Dev sessions: the first three restart automatically (one runs, two get paused); the others
  # do not.
  local n=0 ar
  for p in "${DEMO_DEV[@]}"; do
    ar=false; [ $n -lt 3 ] && ar=true; n=$((n + 1))
    demo_descriptor "$p" "$(demo_os_service "$p-api" "$p" dev)
$(demo_dev_session "$p-dev" "$p" "$ar")"
  done
  # Native units: hand-written, Restart=always, tracked as resources by their unit name.
  body=""
  for i in $(seq 1 8); do
    cat > "$LIVE_HOME/.config/systemd/user/rh-native-$i.service" <<EOF
[Unit]
Description=Native demo unit $i (hand-written)

[Service]
ExecStart=/bin/sleep infinity
Restart=always

[Install]
WantedBy=default.target
EOF
    body+="$(cat <<EOF
  - id: native-$i
    name: Native unit $i
    type: process
    project: natives
    connector: local
    env: dev
    owner: self
    admin: self
    tags: [demo, native-unit]
    config:
      dir: $LIVE_HOME
      command: ["/bin/sleep", "infinity"]
      mode: os_service
      supervisor: systemd_user
      run_from: workspace
      service_name: rh-native-$i
EOF
)"$'\n'
  done
  demo_descriptor natives "$body"
  live systemctl --user daemon-reload
  for i in $(seq 1 8); do live systemctl --user enable --now "rh-native-$i.service"; done
  # Unsupervised handles: ssh servers and docker containers.
  body=""
  for h in "${DEMO_HOSTS[@]}"; do
    body+="$(cat <<EOF
  - id: $h-ssh
    name: ${h} over ssh
    type: server
    project: fleet
    connector: ssh
    env: dev
    owner: self
    admin: self
    config:
      host: $h.invalid
      user: ops
EOF
)"$'\n'
  done
  demo_descriptor fleet "$body"
  demo_descriptor containers "$(cat <<EOF
  - id: ledger-db
    name: Ledger database
    type: container
    project: containers
    connector: docker
    env: dev
    owner: self
    admin: self
    config:
      container: ledger-db
  - id: queue-stack
    name: Queue stack
    type: container
    project: containers
    connector: docker
    env: dev
    owner: self
    admin: self
    config:
      compose_file: $APPS/containers/compose.yaml
EOF
)"
  printf 'services: {}\n' > "$APPS/containers/compose.yaml"
  for f in "$APPS"/*/*.cerberus.yaml; do live cerberus register "$f"; done
  live cerberus registry list | tail -n 3
}

demo_apply() {
  set -e
  local p
  for p in "${DEMO_SINGLE[@]}"; do
    local staging=0
    for s in "${DEMO_STAGING[@]}"; do [ "$s" = "$p" ] && staging=1; done
    [ $staging = 1 ] && continue
    live cerberus resource apply "$p-api" --ack
  done
  for p in "${DEMO_DEV[@]}"; do live cerberus resource apply "$p-api" --ack; done
  # Dev sessions: one stays running (auto_restart); two are stopped by the operator (paused);
  # the rest were never started.
  live cerberus resource apply "${DEMO_DEV[0]}-dev" --ack
  live cerberus resource apply "${DEMO_DEV[1]}-dev" --ack
  live cerberus resource apply "${DEMO_DEV[2]}-dev" --ack
  live cerberus resource stop "${DEMO_DEV[1]}-dev" --ack
  live cerberus resource stop "${DEMO_DEV[2]}-dev" --ack
}

# demo_policy: the operator's policy, applied and enforced for staging from a terminal; staging
# changes then need a person's typed approval.
demo_policy() {
  set -e
  mkdir -p "$OLD_TREE/policy"
  cat > "$OLD_TREE/policy/local.yaml" <<'EOF'
version: 1
posture: secure
targets:
  - match: { env: staging }
    rules:
      - effect: [write, lifecycle]
        decision: approve
        reason: Staging changes are confirmed by a person.
EOF
  chmod 0600 "$OLD_TREE/policy/local.yaml"
  live bash -c "python3 $RH_HARNESS/lab/ttyrun.py -- cerberus policy apply"
  live bash -c "python3 $RH_HARNESS/lab/ttyrun.py -- cerberus policy enforce --scope env=staging --id staging-gate"
}

# demo_gated OP ID [deny]: an agent's gated call over MCP (approval_pending), a person's typed
# decision on the terminal (another surface, as I5 requires), and the agent's retry.
demo_gated() {
  local op=$1 id=$2 deny=${3:-} out apr
  out="$(live python3 "$RH_HARNESS/lab/mcpcall.py" "cerberus_resource_$op" "{\"resource_id\":\"$id\",\"acknowledged\":true}" -- cerberus mcp 2>&1 || true)"
  apr="$(printf '%s' "$out" | grep -o 'apr_[0-9a-f]*' | head -1)"
  [ -n "$apr" ] || { echo "no approval for $op $id: $out"; return 1; }
  if [ -n "$deny" ]; then
    live python3 "$RH_HARNESS/lab/ttyrun.py" -- cerberus approvals deny "$apr" --reason 'demo: not now'
    return 0
  fi
  live python3 "$RH_HARNESS/lab/ttyrun.py" -- cerberus approvals approve "$apr" --reason 'demo approval'
  live python3 "$RH_HARNESS/lab/mcpcall.py" "cerberus_resource_$op" "{\"resource_id\":\"$id\",\"acknowledged\":true,\"approval_id\":\"$apr\"}" -- cerberus mcp
}

demo_approvals() {
  local p n=0
  for p in "${DEMO_STAGING[@]}"; do demo_gated apply "$p-api" && n=$((n + 1)); done
  for round in 1 2; do
    for p in "${DEMO_STAGING[@]}"; do demo_gated reload "$p-api" && n=$((n + 1)); done
  done
  demo_gated reload "${DEMO_STAGING[0]}-api" deny
  demo_gated reload "${DEMO_STAGING[1]}-api" deny
  echo "gated operations approved and run: $n"
  [ "$n" -ge 12 ]
}

demo_hosts() {
  set -e
  mkdir -p "$OLD_TREE/outpost-tokens"
  umask 077
  head -c 24 /dev/urandom | base64 > "$OLD_TREE/outpost-tokens/hx-bravo.token"
  local h
  for h in "${DEMO_HOSTS[@]}"; do
    live cerberus host set "$h" --create --ack --role worker --owner self --label env=dev \
      --patch "{\"hostname\":\"$h.invalid\",\"reach\":{\"transport\":\"ssh\",\"ssh\":\"$h-ssh\"}}"
  done
  live cerberus host set hx-bravo --ack --patch "{\"reach\":{\"transport\":\"outpost\",\"ssh\":\"hx-bravo-ssh\",\"outpost\":{\"url\":\"https://hx-bravo.invalid:7443\",\"token_file\":\"$OLD_TREE/outpost-tokens/hx-bravo.token\"}}}"
  for i in $(seq 1 6); do
    live cerberus host set hx-alpha --ack --label "rack=r$i"
    live cerberus host set hx-charlie --ack --patch "{\"hardware\":{\"memory\":{\"total\":\"$((8 * i))GiB\"}}}"
  done
  live cerberus host list
}

demo_plugins() {
  set -e
  local id
  for id in boxwatch tidepool; do
    local d="$LIVE_HOME/plugins-src/$id"
    mkdir -p "$d/bin"
    install -m 0755 "$RH_BIN/plugin-$id" "$d/bin/$id"
    sed "s/@ID@/$id/g; s/@UID@/${id^^}/g" "$RH_HARNESS/fixtures/fakeplugin/plugin.yaml.tmpl" > "$d/plugin.yaml"
    live bash -c "python3 $RH_HARNESS/lab/ttyrun.py -- cerberus connectors plugin managed install $d"
  done
  live bash -c "python3 $RH_HARNESS/lab/ttyrun.py -- cerberus connectors plugin managed load boxwatch" || live cerberus connectors plugin managed load boxwatch
  live cerberus connectors plugin managed list
  # Secrets: the plugin's token in the keyring (stored from a terminal, as the operator does),
  # referenced from connector-secrets.yaml.
  local tok
  tok="demo-token-$(head -c 8 /dev/urandom | od -An -tx1 | tr -d ' \n')"
  live bash -c "python3 $RH_HARNESS/lab/ttyrun.py --answer '$tok' -- cerberus secrets set boxwatch/api_token" >/dev/null
  cat > "$OLD_TREE/connector-secrets.yaml" <<'EOF'
boxwatch:
  api_token: "keyring://boxwatch/api_token"
EOF
  chmod 0600 "$OLD_TREE/connector-secrets.yaml"
  live secret-tool lookup service cerberus username boxwatch/api_token >/dev/null
}

demo_debris() {
  set -e
  # Two pause markers that name no resource, and empty plugin dirs nothing maps to.
  : > "$OLD_TREE/paused.ghost-runner"
  : > "$OLD_TREE/paused.old-test-session"
  chmod 0600 "$OLD_TREE"/paused.ghost-runner "$OLD_TREE"/paused.old-test-session
  mkdir -p "$OLD_TREE/plugin-data/test-echo" "$OLD_TREE/plugin-cache/test-echo"
}

demo_reads() {
  # Reads that audit (hosts, portfolio health), as clients poll them.
  local i
  for i in $(seq 1 "${RH_DEMO_READS:-450}"); do
    live cerberus host list >/dev/null 2>&1
    if [ $((i % 3)) = 0 ]; then live cerberus portfolio health >/dev/null 2>&1; fi
  done
  true
}

demo_hostdata() {
  set -e
  # The daemon holds main.db; the old sample store writes it with the daemon stopped, as a
  # restart of old would see it. The issuance receipts go through the old broker.
  live systemctl --user stop "$DAEMON_UNIT"
  live "$RH_BIN/rh-gen" hostdata --db "$OLD_DB" --hosts "$(IFS=,; echo "${DEMO_HOSTS[*]}")" --samples 10000
  live "$RH_BIN/rh-gen" receipts --dir "$OLD_TREE/credential-issuance"
  live systemctl --user start "$DAEMON_UNIT"
  for _ in $(seq 1 30); do live cerberus daemon status 2>/dev/null | grep -q '"socket_ready": true' && break; sleep 1; done
  db_logical "$OLD_DB"
}

demo_summary() {
  local f="$RH_OUT/demo-inventory.txt"
  {
    echo "os_service units written by Cerberus: $(ls "$LIVE_HOME/.config/systemd/user" | grep -c '^com\.hollis-labs\.cerberus\..*\.service$')"
    echo "native units: $(ls "$LIVE_HOME/.config/systemd/user" | grep -c '^rh-native-')"
    echo "registry entries: $(grep -c 'path:' "$OLD_TREE/registry.yaml" || true)"
    echo "resources: $(live cerberus resource list -o json | jq length)"
    echo "dev sessions running: $(live cerberus resource list -o json | jq '[.[]|select(.mode=="dev_session" and .status=="running")]|length')"
    echo "pause markers: $(cd "$OLD_TREE" && ls paused.* 2>/dev/null | tr '\n' ' ')"
    echo "audit month files: $(cd "$OLD_TREE/audit" && ls ./*.jsonl | tr '\n' ' ')"
    echo "audit lines: $(cat "$OLD_TREE"/audit/*.jsonl | wc -l)"
    echo "approvals lines: $(wc -l < "$OLD_TREE/approvals/events.jsonl")"
    echo "hosts.history lines: $(cat "$OLD_TREE"/hosts.history.jsonl* | wc -l)"
    echo "plugin-connectors entries: $(jq '.entries|length' "$OLD_TREE/plugin-connectors.json")"
    echo "receipt files: $(find "$OLD_TREE/credential-issuance" -name '*.json' | wc -l)"
    db_logical "$OLD_DB"
    echo "anchor present: $(live secret-tool lookup service cerberus-audit-anchor username "$OLD_TREE/audit" >/dev/null && echo yes || echo no)"
  } | tee "$f"
  metric demo.resources "$(live cerberus resource list -o json | jq length)"
  metric demo.audit_lines "$(cat "$OLD_TREE"/audit/*.jsonl | wc -l)"
  metric demo.approvals_lines "$(wc -l < "$OLD_TREE/approvals/events.jsonl")"
  metric demo.host_samples "$(sqlite3 "file:$OLD_DB?mode=ro" 'select count(*) from host_samples')"
  live cerberus audit verify
}
