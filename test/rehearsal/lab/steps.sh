# Plan section 5, rehearsal steps 1 to 7, on copies of the live demo tree, with old running
# normally. Steps 2 to 7 run inside `dbus-run-session` with their own gnome-keyring (the scratch
# keyring), under a scratch HOME and XDG directories, with a systemctl shim as the fake
# supervisor backend: reads go to the user manager, every write is recorded and not done.
# shellcheck shell=bash

SW="$RH_WORK/steps"
SH="$SW/scratch/home"
SRUN="$SW/scratch/run"
SHIM="$SW/scratch/shim"
SHIMLOG="$SW/scratch/systemctl-writes.log"
LIVE_ACCOUNT="$OLD_TREE/audit"
SPORT=4796
SAPI="http://127.0.0.1:$SPORT"

copy_home() { echo "$SW/copy$1/home"; }
copy_tree() { echo "$SW/copy$1/home/.cerberus"; }
copy_db() { echo "$SW/copy$1/home/.local/share/cerberus/workspaces/default/main.db"; }

# scratch: a command under the scratch HOME, XDG dirs, keyring session and systemctl shim.
scratch() {
  env -i HOME="$SH" USER=operator LOGNAME=operator LANG=C.UTF-8 \
    XDG_CONFIG_HOME="$SH/.config" XDG_DATA_HOME="$SH/.local/share" XDG_STATE_HOME="$SH/.local/state" \
    XDG_CACHE_HOME="$SH/.cache" XDG_RUNTIME_DIR="$SRUN" DBUS_SESSION_BUS_ADDRESS="${DBUS_SESSION_BUS_ADDRESS:-}" \
    PATH="$SHIM:/usr/local/bin:/usr/bin:/bin" SHIMLOG="$SHIMLOG" "$@"
}

# on_copy N: a command whose HOME is copy N (the old binary reads ~/.cerberus there).
on_copy() {
  local h n=$1; shift
  h="$(copy_home "$n")"
  env -i HOME="$h" USER=operator LOGNAME=operator LANG=C.UTF-8 \
    XDG_CONFIG_HOME="$h/.config" XDG_DATA_HOME="$h/.local/share" XDG_STATE_HOME="$h/.local/state" \
    XDG_CACHE_HOME="$h/.cache" XDG_RUNTIME_DIR="$SRUN" DBUS_SESSION_BUS_ADDRESS="${DBUS_SESSION_BUS_ADDRESS:-}" \
    PATH="$SHIM:/usr/local/bin:/usr/bin:/bin" SHIMLOG="$SHIMLOG" "$@"
}

write_shim() {
  mkdir -p "$SHIM"
  cat > "$SHIM/systemctl" <<EOF
#!/bin/sh
# The rehearsal's fake supervisor backend: reads go to the operator's user manager, any other
# verb is recorded in \$SHIMLOG and not done.
for a in "\$@"; do
  case \$a in
    show|status|is-active|is-enabled|is-failed|list-units|list-unit-files|cat)
      exec env XDG_RUNTIME_DIR=$LIVE_RT DBUS_SESSION_BUS_ADDRESS=$LIVE_BUS /usr/bin/systemctl "\$@" ;;
  esac
done
echo "\$(date -u +%FT%TZ) systemctl \$*" >> "\${SHIMLOG:-/dev/null}"
exit 0
EOF
  chmod 0755 "$SHIM/systemctl"
}

# --- step 1: read-only copies and the before manifest -----------------------------------------

live_manifest() { # out-prefix
  sha_tree "$OLD_TREE" > "$1-tree.txt"
  sha_tree "$OLD_XDG" > "$1-xdg.txt"
  db_logical "$OLD_DB" > "$1-db.txt"
  ro_backup "$OLD_DB" "$1-main.db"
}

# Processes a previous run of these steps may have left: new serving a copy, old on a copy.
steps_cleanup() {
  pkill -f "^$RH_BIN/cerberus-new serve" 2>/dev/null || true
  pkill -f "^$RH_BIN/cerberus-legacy daemon" 2>/dev/null || true
  [ ! -f "$SW/decoys.txt" ] || xargs -r kill < "$SW/decoys.txt" 2>/dev/null || true
  local i
  for i in $(seq 1 40); do pgrep -f "^$RH_BIN/cerberus-(new serve|legacy daemon)" >/dev/null || break; sleep 0.25; done
  true
}

s1_copy() {
  steps_cleanup
  rm -rf "$SW"; mkdir -p "$SW"; chmod 0700 "$SW"
  live_manifest "$SW/live-before"
  local n
  for n in 1 2 3; do
    mkdir -p "$(dirname "$(copy_db "$n")")"
    chmod -R go-rwx "$SW/copy$n"
  done
  # The only reads of the live tree: test -f and a mode=ro backup of main.db, and cp -a.
  check "live main.db exists" test -f "$OLD_DB"
  ro_backup "$OLD_DB" "$(copy_db 1)"
  cp -a "$OLD_TREE" "$(copy_tree 1)"
  find "$(copy_tree 1)" -type s -delete
  for n in 2 3; do
    rsync -a "$(copy_tree 1)/" "$(copy_tree "$n")/"
    cp -a "$(copy_db 1)" "$(copy_db "$n")"
  done
  # The live anchor's value, read (never written) from the live keyring, for the scratch keyring.
  live secret-tool lookup service cerberus-audit-anchor username "$LIVE_ACCOUNT" > "$SW/anchor.json"
  chmod 0600 "$SW/anchor.json"
  check "the live anchor was read" test -s "$SW/anchor.json"
  check "copy 1 integrity ok" test "$(sqlite3 "$(copy_db 1)" 'pragma integrity_check')" = ok
  metric s1.copy_files "$(find "$(copy_tree 1)" -type f | wc -l)"
}

# s1_after: the live roots after steps 1 to 7, read with the reviewer's rules: append-only files
# only grow (the before content is a prefix), the files old rewrites in normal operation are
# listed, main.db is compared logically, every other file is byte-identical, and no new path
# exists under either root.
s1_after() {
  live_manifest "$SW/live-after"
  python3 "$RH_HARNESS/lab/livecmp.py" "$OLD_TREE" "$SW/live-before-tree.txt" "$SW/live-after-tree.txt" \
    "$OLD_XDG" "$SW/live-before-xdg.txt" "$SW/live-after-xdg.txt" > "$RH_OUT/live-manifest-compare.txt" && _rc=0 || _rc=$?
  local rc=$_rc
  cat "$RH_OUT/live-manifest-compare.txt"
  check "live roots: no new path, append-only prefixes, allowed rewrites only" test $rc -eq 0
  # main.db: every host row of the before backup is still there (old's monitor adds rows while
  # it runs; host_status and host_rollup_state are rewritten in normal operation).
  local t miss
  for t in host_samples host_sample_rollups host_events; do
    miss="$(sqlite3 "$SW/live-before-main.db" "attach '$SW/live-after-main.db' as a; select count(*) from (select * from main.$t except select * from a.$t)")"
    echo "$t rows of before missing after: $miss"
    check "main.db $t: no row of the before state lost" test "$miss" = 0
  done
  diff "$SW/live-before-db.txt" "$SW/live-after-db.txt" || true
  cp "$SW/live-before-tree.txt" "$RH_OUT/live-before-tree.sha256"
  cp "$SW/live-after-tree.txt" "$RH_OUT/live-after-tree.sha256"
  cp "$SW/live-before-xdg.txt" "$RH_OUT/live-before-xdg.sha256"
  cp "$SW/live-after-xdg.txt" "$RH_OUT/live-after-xdg.sha256"
}

# --- step 2: scratch HOME, XDG and keyring ------------------------------------------------------

s2_scratch() {
  mkdir -p "$SH" "$SRUN"; chmod 0700 "$SH" "$SRUN"
  write_shim
  printf '%s' scratch-keyring | scratch gnome-keyring-daemon --unlock --components=secrets --daemonize >/dev/null
  sleep 1
  check "the scratch keyring does not hold the live anchor before seeding" \
    fails scratch secret-tool lookup service cerberus-audit-anchor username "$LIVE_ACCOUNT"
  local n
  # The old anchor under the live account (migrate-from reads it there), and under each copy's own
  # account (old's binary run on a copy anchors under that copy's audit dir).
  scratch secret-tool store --label=anchor service cerberus-audit-anchor username "$LIVE_ACCOUNT" < "$SW/anchor.json"
  for n in 1 2 3; do
    scratch secret-tool store --label=anchor service cerberus-audit-anchor username "$(copy_tree "$n")/audit" < "$SW/anchor.json"
  done
  check "the scratch keyring holds the anchor" test "$(scratch secret-tool lookup service cerberus-audit-anchor username "$LIVE_ACCOUNT")" = "$(cat "$SW/anchor.json")"
  echo "scratch HOME $SH; bus $DBUS_SESSION_BUS_ADDRESS"
  check "scratch HOME is empty of cerberus state" test ! -e "$SH/.cerberus"
}

# --- step 3: migrate-from three times -----------------------------------------------------------

s3_migrate() {
  scratch "$NEWBIN" manifest write --old-home "$(copy_tree 1)" --old-db "$(copy_db 1)" --anchor-account "$LIVE_ACCOUNT" --out "$SW/d3-copy1.json"
  check "manifest of copy 1 written" test -s "$SW/d3-copy1.json"
  local k t0 t1 rep
  for k in 1 2 3; do
    rep="$RH_OUT/migrate-run-$k.json"
    t0=$(date +%s.%N)
    scratch env CERBERUS_DATA_DIR="$SW/data-$k" XDG_CONFIG_HOME="$SW/scratch/cfg-$k" \
      "$NEWBIN" migrate-from --old-home "$(copy_tree 1)" --old-db "$(copy_db 1)" --manifest "$SW/d3-copy1.json" \
      --old-anchor-account "$LIVE_ACCOUNT" -o json > "$rep" && _rc=0 || _rc=$?
    local rc=$_rc
    t1=$(date +%s.%N)
    metric "s3.run$k.seconds" "$(awk -v a="$t0" -v b="$t1" 'BEGIN{printf "%.2f", b-a}')"
    echo "run $k: rc=$rc result=$(jq -r .result "$rep") source_unchanged=$(jq -r '.source_unchanged // .SourceUnchanged // empty' "$rep")"
    check "run $k: migrated" test "$(jq -r .result "$rep")" = migrated
    check "run $k: source_unchanged true" test "$(jq -r '.source_unchanged' "$rep")" = true
    check "run $k: no refusal" test "$(jq '.refusals|length' "$rep")" = 0
    # Per store: counts before and after equal where both are given.
    jq -r '.stores[] | [.row, .store, .treatment, (.count_before|tostring), (.count_after|tostring), .verify] | @tsv' "$rep" > "$RH_OUT/migrate-run-$k.stores.tsv" 2>/dev/null || true
    check "run $k: every store's before and after counts are equal" \
      test "$(jq '[.stores[] | select(.count_before != null and .count_after != null and .count_before != .count_after)] | length' "$rep")" = 0
    check "run $k: digest key copied byte for byte" \
      test "$(sha256sum < "$(copy_tree 1)/audit/.digest_key")" = "$(sha256sum < "$SW/data-$k/audit/.digest_key")"
    scratch env CERBERUS_DATA_DIR="$SW/data-$k" XDG_CONFIG_HOME="$SW/scratch/cfg-$k" "$NEWBIN" audit verify > "$SW/verify-$k.txt" 2>&1 && _rc=0 || _rc=$?
    check "run $k: new's audit verify passes on the migrated chain" test $_rc -eq 0
    cat "$SW/verify-$k.txt"
  done
  # The three runs agree on every store's counts and digests (times and paths aside).
  local norm='.stores | map(del(.dest)) | tostring'
  check "three runs: identical store rows" test "$(jq -r "$norm" "$RH_OUT/migrate-run-1.json" | sha256sum)" = "$(jq -r "$norm" "$RH_OUT/migrate-run-2.json" | sha256sum)"
  check "three runs: identical store rows (3)" test "$(jq -r "$norm" "$RH_OUT/migrate-run-1.json" | sha256sum)" = "$(jq -r "$norm" "$RH_OUT/migrate-run-3.json" | sha256sum)"
  check "a fourth run into a non-empty data dir refuses" \
    fails scratch env CERBERUS_DATA_DIR="$SW/data-1" XDG_CONFIG_HOME="$SW/scratch/cfg-1" "$NEWBIN" migrate-from --old-home "$(copy_tree 1)" --old-db "$(copy_db 1)" --old-anchor-account "$LIVE_ACCOUNT"
  jq '{result, source_unchanged, source_digest_before, warnings, stores: [.stores[] | {row, store, treatment, count_before, count_after, verify}]}' "$RH_OUT/migrate-run-1.json" > "$RH_OUT/migrate-summary.json" || true
}

# --- steps 4 and 5: new on the copy ---------------------------------------------------------------

new_serve() { # mode
  local mode=$1 cfg="$SW/scratch/override-$1.yaml"
  new_stop
  cat > "$cfg" <<EOF
httphost: { addr: "127.0.0.1:$SPORT" }
cerberus:
  mode: $mode
  adopt_root: $(copy_tree 1)
  install_root: $(copy_tree 1)/apps
  cli_key_file: $SW/scratch/cli.key
  mcp_key_file: $SW/scratch/mcp.key
EOF
  chmod 0600 "$cfg"
  scratch env CERBERUS_DATA_DIR="$SW/data-1" XDG_CONFIG_HOME="$SW/scratch/cfg-1" SUBSTRATE_CONFIG="$cfg" \
    "$NEWBIN" serve > "$RH_LOGS/steps-new-$mode.serve.log" 2>&1 &
  echo $! > "$SW/serve.pid"
  local i
  for i in $(seq 1 60); do
    curl -fsS "$SAPI/healthz" >/dev/null 2>&1 && return 0
    kill -0 "$(cat "$SW/serve.pid")" 2>/dev/null || break
    sleep 0.5
  done
  echo "new did not come up in $mode mode:"; tail -20 "$RH_LOGS/steps-new-$mode.serve.log"
  return 1
}

new_stop() {
  [ -f "$SW/serve.pid" ] || return 0
  kill "$(cat "$SW/serve.pid")" 2>/dev/null || true
  local i
  for i in $(seq 1 40); do kill -0 "$(cat "$SW/serve.pid")" 2>/dev/null || break; sleep 0.25; done
  rm -f "$SW/serve.pid"
  pkill -f "^$NEWBIN serve" 2>/dev/null || true
  for i in $(seq 1 20); do pgrep -f "^$NEWBIN serve" >/dev/null || break; sleep 0.25; done
  # Any dev session new started from the copy (supervise mode) is the rehearsal's own process.
  local p
  for p in "$SW"/data-1/pids/*.pid; do [ -f "$p" ] && { kill "$(cat "$p")" 2>/dev/null || true; }; done
  true
}

newcli() { scratch env CERBERUS_DATA_DIR="$SW/data-1" XDG_CONFIG_HOME="$SW/scratch/cfg-1" "$NEWBIN" "$@"; }

s4_observe() {
  trap new_stop EXIT
  printf '%s\n' "$REHEARSAL_OWNER_PASSWORD" | newcli identity setup --username owner
  newcli identity key create --name rehearsal-read --scope cerberus.read --out "$SW/scratch/read.key"
  new_serve observe
  local key; key="$(cat "$SW/scratch/read.key")"
  curl -fsS -H "Authorization: Bearer $key" "$SAPI/api/resources" > "$RH_OUT/s4-new-resources.json"
  live cerberus resource list -o json > "$RH_OUT/s4-old-resources.json"
  new_stop
  local old_ids new_ids
  old_ids="$(jq -r '.[].id' "$RH_OUT/s4-old-resources.json" | sort)"
  new_ids="$(jq -r '.[] | .id' "$RH_OUT/s4-new-resources.json" | sort)"
  echo "old: $(echo "$old_ids" | wc -l) resources; new: $(echo "$new_ids" | wc -l)"
  diff <(echo "$old_ids") <(echo "$new_ids") || true
  check "observe: same resource ids" test "$old_ids" = "$new_ids"
  # os_service statuses come from the same user manager; dev sessions are learned only at D7.
  local diffs
  diffs="$(jq -n --slurpfile o "$RH_OUT/s4-old-resources.json" --slurpfile n "$RH_OUT/s4-new-resources.json" '
    ($o[0] | map({key:.id, value:.}) | from_entries) as $old |
    [$n[0][] | select(.mode != "dev_session") | select($old[.id] != null) |
     select(.status != $old[.id].status) | {id, new:.status, old:$old[.id].status}]')"
  echo "os_service and handle status differences: $diffs"
  check "observe: same statuses for every non-dev-session resource" test "$(echo "$diffs" | jq length)" = 0
  local oldpause newpause
  oldpause="$(cd "$(copy_tree 1)" && ls paused.* 2>/dev/null | sed 's/^paused\.//' | sort | tr '\n' ' ')"
  newpause="$(jq -r '.[] | select(.operator_stopped == true or .paused == true) | .id' "$RH_OUT/s4-new-resources.json" | sort | tr '\n' ' ')"
  echo "pause set: copy [$oldpause] new [$newpause]"
  check "observe: the pause set is the copy's, less the markers that name no resource" \
    test "$newpause" = "$(for p in $oldpause; do echo "$old_ids" | grep -qx "$p" && echo "$p"; done | sort | tr '\n' ' ')"
  local changed
  changed="$(jq '[.[] | select(.changed == true or .definition_changed == true or .drift == true or (.applied_state? // "") == "changed")] | length' "$RH_OUT/s4-new-resources.json")"
  check "observe: no resource reported as changed" test "$changed" = 0
  check "observe: the shim recorded no systemctl write" test ! -s "$SHIMLOG"
}

s5_approval() {
  trap new_stop EXIT
  newcli identity key create --name rehearsal-operator --scope cerberus.read,cerberus.operate,cerberus.admin --out "$SW/scratch/op.key"
  newcli identity key create --name cerberus-mcp --scope cerberus.read,cerberus.operate,cerberus.admin --out "$SW/scratch/mcp.key"
  # Authority is grants (plan rev 12): any key may be granted cerberus.approve.
  newcli identity key create --name rehearsal-approver --scope cerberus.read,cerberus.approve --out "$SW/scratch/approver.key" && _rc=0 || _rc=$?
  check "a key can be granted cerberus.approve" test $_rc -eq 0
  new_serve supervise
  local op mcp approver jar="$SW/scratch/owner.jar" out code apr
  op="$(cat "$SW/scratch/op.key")"; mcp="$(cat "$SW/scratch/mcp.key")"; approver="$(cat "$SW/scratch/approver.key")"
  # The gated plan: a key asks to reload a staging resource; policy asks for an approval.
  out="$(curl -sS -w '\n%{http_code}' -X POST -H "Authorization: Bearer $op" -H 'Content-Type: application/json' \
    -d '{"acknowledged":true}' "$SAPI/api/resources/cinder-api/reload")"
  echo "key reload: $out"
  apr="$(echo "$out" | grep -o 'apr_[0-9a-f]*' | head -1)"
  check "the gated reload answers approval_pending with an approval" test -n "$apr"
  # Refused for a key without cerberus.approve, and with no credential.
  code="$(curl -s -o "$SW/scratch/key-decide.json" -w '%{http_code}' -X POST -H "Authorization: Bearer $op" \
    -H 'Content-Type: application/json' -d '{"approve":true}' "$SAPI/api/approvals/$apr/decide")"
  echo "decide with a key without cerberus.approve: $code $(cat "$SW/scratch/key-decide.json")"
  check "decide with a key without cerberus.approve is refused (403)" test "$code" = 403
  code="$(curl -s -o "$SW/scratch/mcp-decide.json" -w '%{http_code}' -X POST -H "Authorization: Bearer $mcp" \
    -H 'Content-Type: application/json' -d '{"approve":true}' "$SAPI/api/approvals/$apr/decide")"
  echo "decide with the cerberus-mcp key (no cerberus.approve): $code $(cat "$SW/scratch/mcp-decide.json")"
  check "decide with the cerberus-mcp key, not granted approve, is refused (403)" test "$code" = 403
  code="$(curl -s -o "$SW/scratch/anon-decide.json" -w '%{http_code}' -X POST -H 'Content-Type: application/json' \
    -d '{"approve":true}' "$SAPI/api/approvals/$apr/decide")"
  echo "decide with no credential: $code"
  check "decide with no credential is refused (401)" test "$code" = 401
  timeout 30 python3 "$RH_HARNESS/lab/mcpcall.py" --list -- env -i HOME="$SH" PATH=/usr/bin:/bin XDG_CONFIG_HOME="$SH/.config" \
    SUBSTRATE_CONFIG="$SW/scratch/override-supervise.yaml" CERBERUS_DATA_DIR="$SW/data-1" "$NEWBIN" mcp > "$SW/scratch/mcp-tools.json" 2> "$SW/scratch/mcp-stderr.txt" || true
  local tools
  tools="$(jq -r '.[]' "$SW/scratch/mcp-tools.json" 2>/dev/null | tr '\n' ' ' || true)"
  echo "MCP tools: $(echo "$tools" | wc -w)"
  check "local trust: the MCP tool list is served" test -n "$tools"
  check "MCP serves the decide tool (cerberus_approval_decide)" grep -q -w cerberus_approval_decide <<< "$tools"
  # The owner still signs in to the console.
  code="$(curl -s -c "$jar" -o "$SW/scratch/login.json" -w '%{http_code}' -X POST -H 'Content-Type: application/json' -H "Origin: $SAPI" -H 'X-Requested-With: XMLHttpRequest' \
    -d "$(jq -cn --arg p "$REHEARSAL_OWNER_PASSWORD" '{username:"owner", password:$p}')" "$SAPI/api/login")"
  echo "owner sign-in: $code"
  check "the owner signs in" test "$code" = 200
  # A key granted cerberus.approve approves.
  code="$(curl -s -o "$SW/scratch/approver-decide.json" -w '%{http_code}' -X POST -H "Authorization: Bearer $approver" \
    -H 'Content-Type: application/json' -d '{"approve":true,"reason":"rehearsal"}' "$SAPI/api/approvals/$apr/decide")"
  echo "decide with the key granted cerberus.approve: $code $(cat "$SW/scratch/approver-decide.json")"
  check "a key granted cerberus.approve approves (200)" test "$code" = 200
  out="$(curl -sS -w '\n%{http_code}' -X POST -H "Authorization: Bearer $op" -H 'Content-Type: application/json' \
    -d "{\"acknowledged\":true,\"approval_id\":\"$apr\"}" "$SAPI/api/resources/cinder-api/reload")"
  echo "key retry with the approval: $out"
  check "the key's retry with the approval runs" test "$(echo "$out" | tail -1)" = 200
  newcli approvals show "$apr" || true
  new_stop
  echo "systemctl writes the fake backend absorbed:"; cat "$SHIMLOG" 2>/dev/null || true
  newcli audit verify && _rc=0 || _rc=$?
  check "new's audit verify passes after the approval (grant seal)" test $_rc -eq 0
}

# --- step 6: export-legacy onto copy 2, then old's audit verify ----------------------------------

s6_export() {
  local rep="$RH_OUT/s6-export.json"
  newcli export-legacy --since "$SW/d3-copy1.json" --old-home "$(copy_tree 2)" --old-db "$(copy_db 2)" \
    --old-anchor-account "$(copy_tree 2)/audit" -o json > "$rep" && _rc=0 || _rc=$?
  local rc=$_rc
  echo "export-legacy rc=$rc result=$(jq -r .result "$rep")"
  jq '{result, old_daemon_lock, steps, refusals, warnings}' "$rep" 2>/dev/null || cat "$rep"
  check "export-legacy onto copy 2 exits 0" test $rc -eq 0
  check "export-legacy reports the old daemon lock absent or acquired" grep -Eq 'absent|acquired' <<< "$(jq -r '.old_daemon_lock // .OldDaemonLock' "$rep")"
  check "export-legacy left daemon.lock as the copy had it" test -e "$(copy_tree 1)/daemon.lock" -o ! -e "$(copy_tree 2)/daemon.lock"
  on_copy 2 "$RH_BIN/cerberus-legacy" audit verify && _rc=0 || _rc=$?
  check "OLD's audit verify passes on copy 2" test $_rc -eq 0
  # The approvals chain continues from the exported head.
  python3 "$RH_HARNESS/lab/chaincheck.py" approvals "$(copy_tree 1)/approvals/events.jsonl" "$(copy_tree 2)/approvals/events.jsonl" && _rc=0 || _rc=$?
  check "copy 2's approvals chain continues copy 1's (prefix, seq and prev hash)" test $_rc -eq 0
  local before after
  before="$(cat "$(copy_tree 1)"/audit/*.jsonl | wc -l)"; after="$(cat "$(copy_tree 2)"/audit/*.jsonl | wc -l)"
  echo "audit lines: copy1 $before, copy2 after export $after"
  metric s6.audit_lines_appended "$((after - before))"
  check "export appended audit records" test "$after" -gt "$before"
  newcli export-legacy --since "$SW/d3-copy1.json" --old-home "$(copy_tree 2)" --old-db "$(copy_db 2)" \
    --old-anchor-account "$(copy_tree 2)/audit" -o json > "$RH_OUT/s6-export-again.json" && _rc=0 || _rc=$?
  check "a second export is a no-op that succeeds" test $_rc -eq 0
}

# --- step 7: old's slice 0 standby on copy 3 ------------------------------------------------------

# decoy_sessions N: copy N's pid files name the live demo's dev sessions; before old runs on the
# copy, point them at decoy processes of the rehearsal's own, so stopping them stops nothing live.
decoy_sessions() {
  local n=$1 f id pid start
  for f in "$(copy_tree "$n")"/pids/*.pid; do
    [ -f "$f" ] || continue
    id="$(basename "$f" .pid)"
    setsid sleep infinity >/dev/null 2>&1 < /dev/null &
    pid=$!
    start="$(ps -p "$pid" -o lstart= | sed 's/^ *//')"
    printf '%s\n' "$pid" > "$f"
    jq --argjson p "$pid" --arg s "$start" '.pid=$p | .process_start=$s' "$(copy_tree "$n")/pids/$id.meta" > "$f.tmp" && mv "$f.tmp" "$(copy_tree "$n")/pids/$id.meta"
    echo "$pid" >> "$SW/decoys.txt"
  done
}

old_on_copy_start() { # n
  local n=$1
  on_copy "$n" "$RH_BIN/cerberus-legacy" daemon --foreground > "$RH_LOGS/steps-old-copy$n.daemon.log" 2>&1 &
  echo $! > "$SW/old-copy$n.pid"
  local i
  for i in $(seq 1 60); do
    on_copy "$n" "$RH_BIN/cerberus-legacy" daemon status 2>/dev/null | grep -q '"socket_ready": true' && return 0
    sleep 0.5
  done
  tail -20 "$RH_LOGS/steps-old-copy$n.daemon.log"; return 1
}

old_on_copy_stop() {
  local n=$1
  [ -f "$SW/old-copy$n.pid" ] || return 0
  kill "$(cat "$SW/old-copy$n.pid")" 2>/dev/null || true
  local i
  for i in $(seq 1 60); do kill -0 "$(cat "$SW/old-copy$n.pid")" 2>/dev/null || break; sleep 0.5; done
  rm -f "$SW/old-copy$n.pid"
}

# standby_wait N TAG: how long after its socket is ready old's status first shows standby (the
# flag was there before it started).
standby_wait() {
  local i
  for i in $(seq 0 50); do
    on_copy "$1" "$RH_BIN/cerberus-legacy" daemon status 2>/dev/null | grep -q '"standby"' && break
    sleep 0.2
  done
  echo "standby visible after $i status polls (0.2s apart) once the socket was ready"
  metric "s7.$2.standby_polls_after_socket_ready" "$i"
}

copy_state() { # n out: the main chain, the anchor and main.db's logical state
  local n=$1
  {
    (cd "$(copy_tree "$n")/audit" && sha256sum ./*.jsonl .digest_key)
    sha256sum < "$(copy_tree "$n")/approvals/events.jsonl"
    echo "anchor $(scratch secret-tool lookup service cerberus-audit-anchor username "$(copy_tree "$n")/audit")"
    db_logical "$(copy_db "$n")"
  } > "$2"
}

s7_standby() {
  trap steps_cleanup EXIT
  local L="$RH_BIN/cerberus-legacy" n=3 res=amber-api
  decoy_sessions 3
  copy_state 3 "$SW/c3-before.txt"
  echo "$res" > "$(copy_tree 3)/standby"
  old_on_copy_start 3
  standby_wait 3 c3
  on_copy 3 "$L" daemon status | tee "$SW/c3-status.json"
  check "old on copy 3 is in standby for $res" grep -q "$res" "$SW/c3-status.json"
  check "sessions.json lists the running dev sessions" test -s "$(copy_tree 3)/standby.d/sessions.json"
  cat "$(copy_tree 3)/standby.d/sessions.json" || true
  local v
  for v in status "stop --ack" "apply --ack" "reload --ack"; do
    # shellcheck disable=SC2086
    on_copy 3 "$L" resource $v "$res" && _rc=0 || _rc=$?
    check "allowed verb on the flagged resource: resource $v" test $_rc -eq 0
  done
  local rc=0; out="$(on_copy 3 "$L" resource stop basalt-api --ack 2>&1)" || rc=$?
  echo "a verb on another resource: rc=$rc $out"
  check "standby refuses a verb on another resource" test $rc -ne 0
  check "the refusal is the standby guidance" grep -qiE 'standby|substrate|new' <<< "$out"
  check "a verb without --ack is refused" fails on_copy 3 "$L" resource stop "$res"
  ls -la "$(copy_tree 3)/standby.d/audit/" || true
  check "the verbs went to the standby chain" grep -q "$res" <<< "$(cat "$(copy_tree 3)"/standby.d/audit/*.jsonl 2>/dev/null)"
  copy_state 3 "$SW/c3-during.txt"
  diff "$SW/c3-before.txt" "$SW/c3-during.txt" || true
  check "standby: the main chain, its anchor and main.db's logical state are unchanged" cmp -s "$SW/c3-before.txt" "$SW/c3-during.txt"
  # Exit: old leaves standby and starts the listed sessions again.
  rm -f "$(copy_tree 3)/standby"
  local i
  for i in $(seq 1 30); do on_copy 3 "$L" daemon status 2>/dev/null | grep -q standby || break; sleep 1; done
  on_copy 3 "$L" daemon status | tee "$SW/c3-status-after.json"
  check "old left standby" fails grep -q '"standby"' "$SW/c3-status-after.json"
  old_on_copy_stop 3
  # A flag naming an absent resource: read-only standby; a pre-written sessions.json is kept.
  printf '{"written_at":"%s","sessions":["umber-dev"]}\n' "$(now)" > "$SW/prewritten-sessions.json"
  mkdir -p "$(copy_tree 3)/standby.d"; chmod 0700 "$(copy_tree 3)/standby.d"
  rm -f "$(copy_tree 3)/standby.d/sessions.json"
  install -m 0600 "$SW/prewritten-sessions.json" "$(copy_tree 3)/standby.d/sessions.json"
  echo no-such-resource > "$(copy_tree 3)/standby"
  copy_state 3 "$SW/c3b-before.txt"
  old_on_copy_start 3
  standby_wait 3 c3b
  on_copy 3 "$L" daemon status | tee "$SW/c3b-status.json"
  check "standby with a flag naming an absent resource" grep -q no-such-resource "$SW/c3b-status.json"
  on_copy 3 "$L" resource list > /dev/null && _rc=0 || _rc=$?
  check "reads are served" test $_rc -eq 0
  check "every verb is refused" fails on_copy 3 "$L" resource stop "$res" --ack
  check "the pre-written sessions.json is kept" cmp -s "$SW/prewritten-sessions.json" "$(copy_tree 3)/standby.d/sessions.json"
  copy_state 3 "$SW/c3b-during.txt"
  check "read-only standby: the main chain, anchor and main.db unchanged" cmp -s "$SW/c3b-before.txt" "$SW/c3b-during.txt"
  old_on_copy_stop 3
  xargs -r kill < "$SW/decoys.txt" 2>/dev/null || true
  # A session process may already have exited; a failed kill must not fail the step under set -e.
  for p in "$(copy_tree 3)"/pids/*.pid; do [ -f "$p" ] && { kill "$(cat "$p")" 2>/dev/null || true; }; done
  true
}

steps_inner() {
  crit step steps s2-scratch "step 2: scratch HOME, XDG dirs and keyring (dbus-run-session)" s2_scratch || return 1
  step steps s3-migrate "step 3: migrate-from three times (counts, digests, chains, timing)" s3_migrate
  [ -f "$SW/data-1/migration/report.json" ] || { rec steps s4-s7 fail "skipped: migrate-from run 1 left no data dir"; return 1; }
  step steps s4-observe "step 4: new in observe mode on the copy: same resources and pause set, nothing changed" s4_observe
  step steps s5-approval "step 5: a key granted cerberus.approve approves; keys without it and no credential are refused; MCP serves the decide tool" s5_approval
  step steps s6-export "step 6: export-legacy onto copy 2, then OLD's audit verify" s6_export
  step steps s7-standby "step 7: OLD's slice 0 standby on copy 3 (entry, verbs, exit; absent-resource flag)" s7_standby
}

run_steps() {
  NEWBIN="$RH_BIN/cerberus-new"
  export NEWBIN
  crit step steps s1-copy "step 1: read-only backup, cp -a, the live manifest before" s1_copy || return 1
  mkdir -p "$SRUN"; chmod 0700 "$SRUN"
  env -i HOME="$SH" PATH=/usr/local/bin:/usr/bin:/bin XDG_RUNTIME_DIR="$SRUN" RH_ROOT="$RH_ROOT" RH_HARNESS="$RH_HARNESS" \
    REHEARSAL_OWNER_PASSWORD="$REHEARSAL_OWNER_PASSWORD" dbus-run-session -- bash "$RH_HARNESS/lab/main.sh" steps-inner
  step steps s1-after "step 1: the live roots after steps 1 to 7 (nothing written)" s1_after
}
