# Phases C and D on the demo itself, old live, with the runbook's commands where the lab allows
# (docs/substrate-port/cutover-runbook.md, C1 to D9; fleet-install is simulated by placing the
# release and flipping the $NEW link by hand). Then a second window and F1 to F3 for the
# after-F rollback.
# shellcheck shell=bash

RB="$RH_WORK/rb"      # the rollback directory of window 1
SNAP="$RH_WORK/snap"  # the D3 snapshot of window 1

LEG() { live "$LEGACY" "$@"; }
NEWC() { live "$NEW" "$@"; }
LEGTTY() { live python3 "$RH_HARNESS/lab/ttyrun.py" -- "$LEGACY" "$@"; }

# unit_log UNIT: what a unit printed. A Cerberus-written unit appends its output to files in the
# install dir (StandardOutput=append:...), so the journal has only systemd's own lines; the runbook's
# `journalctl --user -u <unit>` shows nothing of new's log. Both are read.
unit_log() {
  live journalctl --user -u "$1" -n 200 --no-pager 2>&1 || true
  case $1 in
    "$SHADOW_UNIT") tail -n 200 "$OLD_TREE/apps/cerberus/cerberus-substrate/logs/stderr.log" 2>/dev/null || true ;;
    "$DAEMON_UNIT") tail -n 200 "$OLD_TREE/logs/systemd-stderr.log" 2>/dev/null || true ;;
  esac
}

# old_daemon_path: the PATH old's daemon unit runs with (runbook A4 captures it before phase B).
old_daemon_path() {
  local p
  p="$(live systemctl --user show -p Environment --value "$DAEMON_UNIT" | tr ' ' '\n' | sed -n 's/^PATH=//p')"
  [ -n "$p" ] || p="$(tr '\0' '\n' < "/proc/$(live systemctl --user show -p MainPID --value "$DAEMON_UNIT")/environ" | sed -n 's/^PATH=//p')"
  echo "${p:-/usr/local/bin:/usr/bin:/bin}"
}

wait_health() { local i; for i in $(seq 1 ${1:-60}); do curl -fsS "$API/healthz" >/dev/null 2>&1 && return 0; sleep 1; done; return 1; }

old_standby_state() { LEG daemon status 2>/dev/null | jq -r '.standby // empty' 2>/dev/null; }

# --- phase C ------------------------------------------------------------------------------------

c1_shadow() {
  mkdir -p "$RB" "$LIVE_HOME/.config/cerberus"; chmod 0700 "$RB"
  unit_starts > "$RB/units-before-c.txt"
  check "nothing listens on 4786" fails sh -c "ss -ltn 'sport = :4786' | grep -q 4786"
  # fleet-install (simulated): the release under its install root, then the $NEW link flipped.
  local rel; rel="$LIVE_HOME/.local/share/fleet/releases/cerberus-substrate/$(sha256sum "$RH_BIN/cerberus-new" | cut -c1-12)"
  mkdir -p "$rel" "$NEW_LINK_DIR"
  install -m 0755 "$RH_BIN/cerberus-new" "$rel/cerberus"
  ln -sfn "$rel/cerberus" "$NEW_LINK_DIR/.cerberus.next" && mv -T "$NEW_LINK_DIR/.cerberus.next" "$NEW"
  local desc="$LIVE_HOME/.config/cerberus/cerberus-substrate.cerberus.yaml"
  # A4/C1: the registered copy carries old's daemon PATH from before phase B (O8).
  old_daemon_path > "$RB/a4-old-daemon-path.txt"
  sed "s#<OLD_DAEMON_PATH>#$(cat "$RB/a4-old-daemon-path.txt")#" "$RH_HARNESS/fixtures/deploy/cerberus-substrate.cerberus.yaml" > "$desc"
  check "C1: no placeholder left in the registered descriptor" fails grep -q '<OLD_DAEMON_PATH>' "$desc"
  # New's validate refuses the unfilled descriptor (a PATH entry that is not absolute); old's
  # register does not check it, so the runbook runs both guards before it.
  check "C1: new's validate refuses the descriptor with the placeholder left" fails NEWC validate "$RH_HARNESS/fixtures/deploy/cerberus-substrate.cerberus.yaml"
  NEWC validate "$desc" && _rc=0 || _rc=$?
  check "C1: new's validate accepts the filled descriptor" test $_rc -eq 0
  umask 077
  printf 'cerberus:\n  mode: observe\n  self_resource_id: cerberus-substrate\n' > "$OVERRIDE"
  chmod 0600 "$OVERRIDE"
  LEG registry list -o json > "$RB/c1-registry.json"
  check "no registry owner cerberus-substrate before" fails grep -q '"cerberus-substrate"' "$RB/c1-registry.json"
  LEG validate "$desc"
  LEG register "$desc"
  # Runbook C1: the shadow's read key (C3) needs an owner in the observe data dir: a throwaway
  # owner with a random password nobody keeps, before the apply (moved aside with the dir at D4).
  head -c 24 /dev/urandom | base64 | NEWC identity setup --username shadow-owner && _rc=0 || _rc=$?
  check "C1: a throwaway owner in the observe data dir" test $_rc -eq 0
  NEWC identity key create --name shadow-read --scope cerberus.read --out "$RB/shadow-read.key" && _rc=0 || _rc=$?
  check "C1: the shadow read key" test $_rc -eq 0
  # The owner at a terminal (an unlabeled target is production; as a person it is shadow).
  LEGTTY resource apply cerberus-substrate --ack
  check "new answers health on 4786" wait_health 60
  curl -fsS "$API/healthz"; echo
  unit_log "$SHADOW_UNIT" > "$RB/c2-journal.txt"
  grep 'cerberus supervision' "$RB/c2-journal.txt" || true
  check "new runs in observe mode as cerberus-substrate in its unit" \
    grep -q "mode=observe.*self=cerberus-substrate.*unit=$SHADOW_UNIT" "$RB/c2-journal.txt"
}

c3_soak() {
  local key; key="$(cat "$RB/shadow-read.key" 2>/dev/null)"
  check "the shadow read key exists" test -n "$key"
  curl -fsS -H "Authorization: Bearer $key" "$API/api/resources" > "$RB/c3-new-resources.json"
  LEG resource list -o json > "$RB/c3-old-resources.json"
  diff <(jq -S '[.[] | select(.mode != "dev_session") | {id,status}] | sort_by(.id)' "$RB/c3-old-resources.json") \
       <(jq -S '[.[] | select(.mode != "dev_session") | {id,status}] | sort_by(.id)' "$RB/c3-new-resources.json") > "$RB/c3-diff.txt" || true
  cat "$RB/c3-diff.txt"
  check "C3: new's ids and statuses equal old's (dev sessions learned at D7)" test ! -s "$RB/c3-diff.txt"
  local pid; pid="$(live systemctl --user show -p MainPID --value "$SHADOW_UNIT")"
  # Runbook C3's line: the unit's own stdout.log and stderr.log (fds 1 and 2) are filtered out.
  lsof -p "$pid" 2>/dev/null | grep -E '\.cerberus|cerberus/workspaces' | grep -v -E '/apps/cerberus/cerberus-substrate/logs/std(out|err)\.log$' > "$RB/c3-lsof.txt" || true
  cat "$RB/c3-lsof.txt"
  check "C3: new holds no old file open for writing" fails grep -E ' [0-9]+[uw] ' "$RB/c3-lsof.txt"
  check "C3: no child process of new" test -z "$(ps --ppid "$pid" -o pid= 2>/dev/null)"
}

# --- phase D ------------------------------------------------------------------------------------

d1_freeze() {
  unit_starts > "$RB/units-before-d.txt"
  check "old's database exists" test -f "$OLD_DB"
  sqlite3 "file:$OLD_DB?mode=ro" "select 'projects', count(*) from projects union all select 'resources', count(*) from resources" | tee "$RB/d1-tables.txt"
  check "D1: projects and resources are empty" test "$(awk -F'|' '{s+=$2} END{print s+0}' "$RB/d1-tables.txt")" = 0
  local t n=0
  for t in $(sqlite3 "file:$OLD_DB?mode=ro" "select name from sqlite_master where type='table' and (name like 'cerberus_schedule_%' or name like 'gosched_%')"); do
    n=$((n + $(sqlite3 "file:$OLD_DB?mode=ro" "select count(*) from $t")))
  done
  check "D1: every schedule table is empty" test "$n" = 0
  sqlite3 "file:$OLD_DB?mode=ro" "select version from schema_migrations order by 1" | tr '\n' ' ' | tee "$RB/d1-schema.txt"; echo
  check "D1: schema set {1,2,3,5,...,10}" test "$(cat "$RB/d1-schema.txt")" = "1 2 3 5 6 7 8 9 10 "
  ls -d "$OLD_TREE/brakes" "$OLD_TREE/oauth" "$OLD_TREE/events" 2>&1 || true
  LEG resource list -o json > "$RB/d1-resource-list.json"
  jq -r '.[] | select(.type=="process" and ((.mode // "dev_session")=="dev_session") and .status!="running" and (.operator_stopped|not)) | .id' \
    "$RB/d1-resource-list.json" > "$RB/d1-down-candidates.txt"
  : > "$RB/d1-down-autorestart.txt"
  local id
  while read -r id; do
    LEG resource show "$id" | grep -qiE 'auto_restart:? *true' && echo "$id" >> "$RB/d1-down-autorestart.txt"
  done < "$RB/d1-down-candidates.txt"
  echo "D1b candidates: $(tr '\n' ' ' < "$RB/d1-down-candidates.txt"); auto_restart: $(tr '\n' ' ' < "$RB/d1-down-autorestart.txt")"
  sort "$RB/d1-down-autorestart.txt" > "$RB/d1-reviewed-unpaused.txt"
}

d2_standby() {
  live systemctl --user stop "$CONSOLE_UNIT"
  echo cerberus-substrate > "$OLD_TREE/standby"
  local i
  for i in $(seq 1 30); do LEG daemon status 2>/dev/null | grep -q standby && break; sleep 1; done
  LEG daemon status | tee "$RB/d2-daemon-status.json"
  check "D2: old reports standby for cerberus-substrate" grep -q 'cerberus-substrate' "$RB/d2-daemon-status.json"
  check "D2: sessions.json exists" test -f "$OLD_TREE/standby.d/sessions.json"
  jq . "$OLD_TREE/standby.d/sessions.json" || true
  local pid; pid="$(live systemctl --user show -p MainPID --value "$DAEMON_UNIT")"
  ps --ppid "$pid" -o pid,cmd | tee "$RB/d2-children.txt"
  check "D2: old's daemon has no plugin child left" fails grep -qE 'boxwatch|tidepool' "$RB/d2-children.txt"
}

d2b_debris() {
  install -d -m 0700 "$RB/debris"
  local f id
  for f in "$OLD_TREE"/paused.*; do
    id="${f##*/paused.}"
    if ! jq -e --arg id "$id" 'any(.[]; .id == $id)' "$RB/d1-resource-list.json" >/dev/null; then
      mv "$f" "$RB/debris/"; echo "moved debris marker paused.$id"
    fi
  done
  find "$OLD_TREE/plugin-data" "$OLD_TREE/plugin-cache" -mindepth 1 -maxdepth 1 -type d -empty > "$RB/debris/empty-plugin-dirs.txt" 2>/dev/null || true
  jq -r '.. | strings' "$OLD_TREE/plugin-connectors.json" > "$RB/debris/plugin-connectors-strings.txt"
  grep -v -F -f <(sed 's#.*/##' "$RB/debris/plugin-connectors-strings.txt") "$RB/debris/empty-plugin-dirs.txt" > "$RB/debris/rmdir.txt" || true
  xargs -r -d '\n' rmdir < "$RB/debris/rmdir.txt"
  check "D2b: two debris markers moved" test "$(ls "$RB/debris" | grep -c '^paused\.')" = 2
}

# d3_snapshot SNAPDIR
d3_snapshot() {
  local snap=${1:-$SNAP}
  install -d -m 0700 "$snap"
  check "old's database exists" test -f "$OLD_DB"
  ro_backup "$OLD_DB" "$snap/main.db"
  check "D3: integrity ok" test "$(sqlite3 "$snap/main.db" 'pragma integrity_check')" = ok
  rsync -a --exclude=/apps/ --exclude=/plugins/ --exclude=/plugin-data/ --exclude=/plugin-cache/ --exclude=/outpost-tokens/ \
    --exclude=/events-tokens/ --exclude=/secrets/ --exclude=/credential-issuance/secrets/ --exclude=/transfers/ \
    --exclude=/standby.d/ --exclude=/cerberus.sock "$OLD_TREE/" "$snap/cerberus-home/"
  NEWC manifest write --old-home "$OLD_TREE" --old-db "$OLD_DB" --out "$snap/d3-manifest.json"
  sha256sum "$snap/d3-manifest.json" | tee "$snap/d3-manifest.sha256"
  NEWC manifest check --manifest "$snap/d3-manifest.json" --old-home "$OLD_TREE" --old-db "$OLD_DB" && _rc=0 || _rc=$?
  check "D3b: the live tree matches the manifest" test $_rc -eq 0
  metric "d3.manifest_files" "$(jq '.files|length' "$snap/d3-manifest.json")"
}

d3c_rederive() {
  (cd "$SNAP/cerberus-home" && ls) | sed -n 's/^paused\.//p' | sort > "$RB/d3-paused.txt"
  jq -r '.sessions[]' "$OLD_TREE/standby.d/sessions.json" | sort > "$RB/d3-sessions.txt"
  sort "$RB/d1-down-autorestart.txt" | comm -23 - "$RB/d3-paused.txt" | comm -23 - "$RB/d3-sessions.txt" > "$RB/d3-down-autorestart.txt"
  diff "$RB/d1-reviewed-unpaused.txt" "$RB/d3-down-autorestart.txt" && _rc=0 || _rc=$?
  check "D3c: the D1 list re-derives from the snapshot" test $_rc -eq 0
}

d4_stop_shadow() { # data-aside-name
  LEG resource stop cerberus-substrate --ack
  LEG resource status cerberus-substrate | tee "$RB/d4-status.txt"
  check "D4: new is stopped" grep -Eq '^Status: +stopped' "$RB/d4-status.txt"
  if [ -e "$DATA" ]; then mv "$DATA" "$RB/${1:-observe-data}"; fi
  check "D4: \$DATA no longer exists" test ! -e "$DATA"
  check "D4: the stop went to the standby chain" grep -q cerberus-substrate <<< "$(cat "$OLD_TREE"/standby.d/audit/*.jsonl 2>/dev/null)"
}

d5_migrate() { # snapdir [extra migrate-from flags]
  local snap=${1:-$SNAP} t0 t1 rc
  shift || true
  t0=$(date +%s.%N)
  NEWC migrate-from --old-home "$snap/cerberus-home" --old-db "$snap/main.db" --manifest "$snap/d3-manifest.json" "$@" -o json > "$RB/d5-migrate-report.json" && _rc=0 || _rc=$?
  rc=$_rc; t1=$(date +%s.%N)
  metric d5.migrate_seconds "$(awk -v a="$t0" -v b="$t1" 'BEGIN{printf "%.2f", b-a}')"
  jq '{result, source_unchanged, refusals, warnings}' "$RB/d5-migrate-report.json"
  check "D5a: migrate-from migrated" test $rc -eq 0 -a "$(jq -r .result "$RB/d5-migrate-report.json")" = migrated
  check "D5a: source_unchanged" test "$(jq -r .source_unchanged "$RB/d5-migrate-report.json")" = true
  check "D5a: counts before and after equal" \
    test "$(jq '[.stores[] | select(.count_before != null and .count_after != null and .count_before != .count_after)] | length' "$RB/d5-migrate-report.json")" = 0
  sha256sum "$snap/cerberus-home/audit/.digest_key" "$DATA/audit/.digest_key"
  check "D5b: the digest key in new's data dir is the snapshot's" \
    test "$(sha256sum < "$snap/cerberus-home/audit/.digest_key")" = "$(sha256sum < "$DATA/audit/.digest_key")"
  NEWC audit verify && _rc=0 || _rc=$?
  check "D5b: new's audit verify on the migrated chain" test $_rc -eq 0
  cat "$DATA/migration/config-fragment.yaml" 2>/dev/null || echo "(no config fragment)"
  NEWC config > "$RB/d5c-config.txt" 2>&1 && _rc=0 || _rc=$?
  check "D5c: new's resolved config loads" test $_rc -eq 0
}

d6_identity() {
  printf '%s\n' "$REHEARSAL_OWNER_PASSWORD" | NEWC identity setup --username owner && _rc=0 || _rc=$?
  check "D6: owner created" test $_rc -eq 0
  NEWC identity key create --name cerberus-cli --scope cerberus.read,cerberus.operate,cerberus.admin --out "$LIVE_HOME/.config/cerberus/cli.key"
  NEWC identity key create --name cerberus-mcp --scope cerberus.read,cerberus.operate,cerberus.admin --out "$LIVE_HOME/.config/cerberus/mcp.key"
  NEWC identity key create --name tachyon --scope cerberus.read,cerberus.operate,cerberus.admin --out "$RB/tachyon.key"
  NEWC identity key create --name tether-sysop --scope cerberus.read,cerberus.operate --out "$RB/sysop.key"
  NEWC identity key create --name hadron --scope cerberus.read --out "$RB/hadron.key"
  stat -c '%a %U %n' "$LIVE_HOME/.config/cerberus/cli.key" "$LIVE_HOME/.config/cerberus/mcp.key" "$RB"/tachyon.key "$RB"/sysop.key "$RB"/hadron.key | tee "$RB/d6-keys.txt"
  check "D6: every key file is 600 and the operator's" test "$(grep -c '^600 operator ' "$RB/d6-keys.txt")" = 5
  # Authority is grants (plan rev 12): the operator may grant cerberus.approve to a key.
  check "D6: a key can be granted cerberus.approve" NEWC identity key create --name "approver-$RANDOM" --scope cerberus.approve --out "$RB/approver.key"
}

d7_handover() {
  sed -i 's/mode: observe/mode: supervise/' "$OVERRIDE"
  LEG resource apply cerberus-substrate --ack
  LEG resource status cerberus-substrate
  check "D7: new answers health" wait_health 60
  unit_log "$SHADOW_UNIT" > "$RB/d7-journal.txt"
  grep -E 'cerberus supervision|plugin|host monitor|refus' "$RB/d7-journal.txt" | tail -20 || true
  check "D7: new runs in supervise mode as cerberus-substrate" grep -q "mode=supervise.*self=cerberus-substrate" "$RB/d7-journal.txt"
  # Runbook D7: new's first monitor pass starts the auto_restart sessions itself; apply only the
  # listed sessions not running yet, then check the state (not the apply's answer).
  local id
  jq -r '.sessions[]' "$OLD_TREE/standby.d/sessions.json" | sort > "$RB/d7-sessions.txt"
  NEWC resource list -o json > "$RB/d7-before-apply.json"
  jq -r '.[] | select(.status=="running") | .id' "$RB/d7-before-apply.json" | sort | comm -23 "$RB/d7-sessions.txt" - > "$RB/d7-to-apply.txt"
  echo "D7: listed $(tr '\n' ' ' < "$RB/d7-sessions.txt"); to apply: $(tr '\n' ' ' < "$RB/d7-to-apply.txt")"
  while read -r id; do NEWC resource apply "$id" --ack || true; done < "$RB/d7-to-apply.txt"
  local i missing
  for i in $(seq 1 30); do
    NEWC resource list -o json > "$RB/d7-resource-list.json"
    missing="$(jq -r '.[] | select(.status=="running") | .id' "$RB/d7-resource-list.json" | sort | comm -23 <(cat "$RB/d7-sessions.txt" "$RB/d1-reviewed-unpaused.txt" 2>/dev/null | sort -u) -)"
    [ -z "$missing" ] && break
    sleep 1
  done
  echo "D7: not running after ${i}s: [${missing}]"
  check "D7: every session in sessions.json and every D1b session left unpaused runs under new" test -z "$missing"
}

d8_cli() {
  ln -sfn "$NEW" "$LIVE_HOME/.local/bin/.cerberus.next"
  mv -T "$LIVE_HOME/.local/bin/.cerberus.next" "$CLI_ON_PATH"
  readlink -f "$(live bash -c 'command -v cerberus')"
  check "D8: cerberus on PATH is \$NEW" test "$(readlink -f "$CLI_ON_PATH")" = "$(readlink -f "$NEW")"
  NEWC whoami | tee "$RB/d8-whoami.txt"
  check "D8: whoami is the cerberus-cli key via cli" grep -qi 'cli' "$RB/d8-whoami.txt"
}

v_checks() {
  local cli sysop mcp code jar="$RB/owner.jar" out apr
  cli="$(cat "$LIVE_HOME/.config/cerberus/cli.key")"; sysop="$(cat "$RB/sysop.key")"; mcp="$(cat "$LIVE_HOME/.config/cerberus/mcp.key")"
  check "V1: /healthz 200" test "$(curl -s -o /dev/null -w '%{http_code}' "$API/healthz")" = 200
  curl -s "$API/api/setup" | tee "$RB/v1-setup.json"; echo
  check "V1: setup_required false" test "$(jq -r .setup_required "$RB/v1-setup.json")" = false
  check "V1: POST /api/setup 403" test "$(curl -s -o /dev/null -w '%{http_code}' -X POST -H 'Content-Type: application/json' -d '{}' "$API/api/setup")" = 403
  check "V2: no credential 401" test "$(curl -s -o /dev/null -w '%{http_code}' "$API/api/resources")" = 401
  check "V2: sysop key without admin on remove 403" \
    test "$(curl -s -o /dev/null -w '%{http_code}' -X POST -H "Authorization: Bearer $sysop" "$API/api/resources/amber-api/remove")" = 403
  code="$(curl -s -o "$RB/v2-host.txt" -w '%{http_code}' -H 'Host: unknown.invalid' -H "Authorization: Bearer $cli" "$API/api/resources")"
  echo "unknown Host: $code $(head -c 200 "$RB/v2-host.txt")"
  check "V2: unknown Host 403" test "$code" = 403
  check "V2: the refusal is host_not_allowed" grep -q host_not_allowed "$RB/v2-host.txt"
  check "V2: cerberus-cli key on decide 403" \
    test "$(curl -s -o /dev/null -w '%{http_code}' -X POST -H "Authorization: Bearer $cli" "$API/api/approvals/apr_000000000000/decide")" = 403
  check "V2: cerberus-mcp key on decide 403" \
    test "$(curl -s -o /dev/null -w '%{http_code}' -X POST -H "Authorization: Bearer $mcp" "$API/api/approvals/apr_000000000000/decide")" = 403
  out="$(curl -s --unix-socket "$OLD_TREE/cerberus.sock" -X POST http://localhost/resources/amber-api/reload)"
  echo "old socket: $out"
  check "V2: old's socket answers the standby refusal" grep -qi standby <<< "$out"
  NEWC resource list -o json > "$RB/v3-resource-list.json"
  diff <(jq -S '[.[] | select(.mode != "dev_session") | {id,status}] | sort_by(.id)' "$RB/d1-resource-list.json") \
       <(jq -S '[.[] | select(.mode != "dev_session") | {id,status}] | sort_by(.id)' "$RB/v3-resource-list.json") > "$RB/v3-diff.txt" || true
  cat "$RB/v3-diff.txt"
  check "V3: ids and statuses equal the D1 list (os_services and handles)" test ! -s "$RB/v3-diff.txt"
  check "V3: the pause set is the D1 pause set" test "$(jq -r '[.[] | select(.operator_stopped==true) | .id] | sort | join(" ")' "$RB/v3-resource-list.json")" = \
    "$(jq -r '[.[] | select(.operator_stopped==true) | .id] | sort | join(" ")' "$RB/d1-resource-list.json")"
  # V4: one owner-chosen write (pause and resume a dev session), audit verify, old chain unchanged.
  NEWC resource stop umber-dev --ack && NEWC resource apply umber-dev --ack && _rc=0 || _rc=$?
  check "V4: pause and resume recorded" test $_rc -eq 0
  NEWC audit verify && _rc=0 || _rc=$?
  check "V4: new's audit verify across the old head" test $_rc -eq 0
  NEWC manifest check --manifest "$SNAP/d3-manifest.json" --old-home "$OLD_TREE" --old-db "$OLD_DB" && _rc=0 || _rc=$?
  check "V4: the old tree still matches the D3 manifest" test $_rc -eq 0
  # V5: a gated plan approved from the owner's session; the CLI key asked for it.
  out="$(NEWC resource reload cinder-api --ack 2>&1)"; echo "$out"
  apr="$(grep -o 'apr_[0-9a-f]*' <<< "$out" | head -1)"
  check "V5: the gated reload asks for an approval" test -n "$apr"
  code="$(curl -s -o /dev/null -w '%{http_code}' -X POST -H "Authorization: Bearer $cli" -H 'Content-Type: application/json' -d '{"approve":true}' "$API/api/approvals/$apr/decide")"
  check "V5: the CLI key cannot approve it (403)" test "$code" = 403
  code="$(curl -s -c "$jar" -o /dev/null -w '%{http_code}' -X POST -H 'Content-Type: application/json' -H "Origin: $API" -H 'X-Requested-With: XMLHttpRequest' \
    -d "$(jq -cn --arg p "$REHEARSAL_OWNER_PASSWORD" '{username:"owner", password:$p}')" "$API/api/login")"
  check "V5: the owner signs in" test "$code" = 200
  code="$(curl -s -b "$jar" -o "$RB/v5-decide.json" -w '%{http_code}' -X POST -H 'Content-Type: application/json' -H "Origin: $API" -H 'X-Requested-With: XMLHttpRequest' \
    -d '{"approve":true,"reason":"rehearsal V5"}' "$API/api/approvals/$apr/decide")"
  cat "$RB/v5-decide.json"; echo
  check "V5: the owner's session approves" test "$code" = 200
  NEWC resource reload cinder-api --ack --approval "$apr" && _rc=0 || _rc=$?
  check "V5: the retry with the approval runs" test $_rc -eq 0
  # V9: plugins under new, none under old; the listed sessions run under new.
  local npid opid
  npid="$(live systemctl --user show -p MainPID --value "$SHADOW_UNIT")"; opid="$(live systemctl --user show -p MainPID --value "$DAEMON_UNIT")"
  ps --ppid "$npid" -o pid,cmd | tee "$RB/v9-new-children.txt"
  ps --ppid "$opid" -o pid,cmd | tee "$RB/v9-old-children.txt"
  check "V9: the loaded plugin runs under new" grep -q boxwatch "$RB/v9-new-children.txt"
  check "V9: no plugin under old" fails grep -qE 'boxwatch|tidepool' "$RB/v9-old-children.txt"
  # V10: SIGTERM to new through old, and back; no workload unit restarted.
  unit_starts > "$RB/v10-units-before.txt"
  LEG resource stop cerberus-substrate --ack
  LEG resource apply cerberus-substrate --ack
  check "V10: new back and healthy" wait_health 60
  unit_starts > "$RB/v10-units-after.txt"
  diff "$RB/v10-units-before.txt" "$RB/v10-units-after.txt" && _rc=0 || _rc=$?
  check "V10: no workload unit restarted" test $_rc -eq 0
}

# A phase stops at the first step whose failure leaves the host in a state the next steps cannot
# start from, and returns non-zero; main.sh then runs no later phase but the report.
run_phase_cd() {
  _phase_cd || return 1
  return 0
}

_phase_cd() {
  crit step cd C1-shadow "C1/C2: register cerberus-substrate under old, place \$NEW, new in observe mode" c1_shadow || return 1
  step cd C3-soak "C3: new's resources and statuses equal old's; no write handle, no child" c3_soak
  step cd D1-freeze "D1: tables empty, schema set, D1b list" d1_freeze
  crit step cd D2-standby "D2: console stopped, old into standby, sessions listed, plugins stopped" d2_standby || return 1
  step cd D2b-debris "D2b: test debris moved aside" d2b_debris
  crit step cd D3-snapshot "D3a/b: read-only backup, rsync, manifest written and checked" d3_snapshot || return 1
  step cd D3c-rederive "D3c: the D1 list re-derived from the snapshot" d3c_rederive
  crit step cd D4-stop "D4: stop new through old (standby chain), move observe data aside" d4_stop_shadow || return 1
  crit step cd D5-migrate "D5: migrate-from, digest key check, audit verify, config" d5_migrate || return 1
  crit step cd D6-identity "D6: owner (password from the environment) and keys" d6_identity || return 1
  crit step cd D7-handover "D7: supervise; old applies cerberus-substrate; sessions from sessions.json" d7_handover || return 1
  step cd D8-cli "D8: the CLI on PATH is \$NEW" d8_cli
  step cd V-checks "section 9 subset: V1-V5, V9, V10" v_checks
  return 0
}

# --- a second window, then F -----------------------------------------------------------------------

RB2="$RH_WORK/rb2"
SNAP2="$RH_WORK/snap2"

f_window2() {
  install -d -m 0700 "$RB2"
  # The data dir of window 1 stays intact after its rollback; it goes aside before a new window.
  [ -e "$DATA" ] && mv "$DATA" "$RB2/data-window1"
  [ -e "$LIVE_HOME/.config/cerberus/policy" ] && mv "$LIVE_HOME/.config/cerberus/policy" "$RB2/config-policy-window1"
  [ -e "$LIVE_HOME/.config/cerberus/connector-secrets.yaml" ] && mv "$LIVE_HOME/.config/cerberus/connector-secrets.yaml" "$RB2/"
  mv "$LIVE_HOME/.config/cerberus/cli.key" "$LIVE_HOME/.config/cerberus/mcp.key" "$RB2/" 2>/dev/null || true
  live systemctl --user stop "$CONSOLE_UNIT"
  # standby.d stays: old cleared sessions.json when it left standby, and its standby chain
  # continues (a running old keeps writing to that directory even if it is moved).
  echo cerberus-substrate > "$OLD_TREE/standby"
  local i; for i in $(seq 1 30); do LEG daemon status 2>/dev/null | grep -q standby && break; sleep 1; done
  check "W2: old in standby" grep -q cerberus-substrate <<< "$(LEG daemon status)"
  # Runbook R-A: the window-1 data dir's audit anchor item is still in the keyring under
  # $DATA/audit (moving the dir does not move it); migrate-from replaces exactly that item when
  # --replace-stale-anchor names it, and refuses it without the option.
  live secret-tool lookup service cerberus-audit-anchor username "$DATA/audit" > "$RB2/window1-new-anchor.json" 2>/dev/null || true
  check "R-A: window 1's anchor item is still under \$DATA/audit" test -s "$RB2/window1-new-anchor.json"
  d3_snapshot "$SNAP2"
  LEG resource status cerberus-substrate | grep -qw running && LEG resource stop cerberus-substrate --ack
  local RB_SAVE=$RB; RB=$RB2
  NEWC migrate-from --old-home "$SNAP2/cerberus-home" --old-db "$SNAP2/main.db" --manifest "$SNAP2/d3-manifest.json" -o json > "$RB2/ra-without-option.json" && _rc=0 || _rc=$?
  check "R-A: without the option, migrate-from refuses the stale anchor and names the option" \
    test $_rc -ne 0 -a "$(jq -r '.refusals | join(" ") | test("--replace-stale-anchor")' "$RB2/ra-without-option.json")" = true
  check "R-A: the refused run left no data dir" test ! -e "$DATA"
  d5_migrate "$SNAP2" --replace-stale-anchor "$DATA/audit"
  jq '.audit.replaced_stale_anchor' "$RB2/d5-migrate-report.json"
  check "R-A: the report names the replaced stale anchor" \
    test "$(jq -r '.audit.replaced_stale_anchor.seq' "$RB2/d5-migrate-report.json")" = "$(jq -r .seq "$RB2/window1-new-anchor.json")"
  d6_identity
  d7_handover
  d8_cli
  RB=$RB_SAVE
}

f1_retire() {
  live systemctl --user disable --now "$DAEMON_UNIT" "$CONSOLE_UNIT"
  check "F1: new still active" test "$(live systemctl --user is-active "$SHADOW_UNIT")" = active
  check "F1: old's daemon inactive" test "$(live systemctl --user is-active "$DAEMON_UNIT")" != active
}

f2_archive() {
  mkdir -p "$RB2/old-tree-archive"
  check "F2: old's daemon is inactive before the move" test "$(live systemctl --user is-active "$DAEMON_UNIT")" != active
  mv "$OLD_TREE/standby.d" "$RB2/old-tree-archive/standby.d"
  NEWC import-standby --from "$RB2/old-tree-archive/standby.d" -o json > "$RB2/f2-import-standby.json" && _rc=0 || _rc=$?
  check "F2: import-standby" test $_rc -eq 0
  jq '{result, chain, sessions}' "$RB2/f2-import-standby.json" 2>/dev/null || head -c 2000 "$RB2/f2-import-standby.json"
}

f3_rehome() {
  NEWC resource list -o json > "$RB2/f3-resource-list.json"
  live systemctl --user stop "$SHADOW_UNIT"
  NEWC deregister cerberus-substrate
  local desc="$LIVE_HOME/.config/cerberus/cerberus-daemon.cerberus.yaml"
  sed "s#<OLD_DAEMON_PATH>#$(cat "$RB/a4-old-daemon-path.txt")#" "$RH_HARNESS/fixtures/deploy/cerberus-daemon.cerberus.yaml" > "$desc"
  NEWC validate "$desc" || true
  NEWC register "$desc"
  sed -i 's/self_resource_id: cerberus-substrate/self_resource_id: cerberus-daemon/' "$OVERRIDE"
  # fleet-install deploy --target linux-canonical (simulated): its drop-in, reload, restart.
  local dd="$LIVE_HOME/.config/systemd/user/$DAEMON_UNIT.d"
  mkdir -p "$dd"
  cat > "$dd/zz-cerberus-substrate.conf" <<'EOF'
# Written by fleet-install (deploy.yaml, target linux-canonical): Cerberus runs the
# Substrate port. Remove this file and run `systemctl --user daemon-reload` to return
# the unit to the legacy binary (cutover runbook, rollback "after F").
[Service]
ExecStart=
ExecStart=%h/.local/libexec/cerberus-substrate/cerberus serve
Environment=SUBSTRATE_CONFIG=%h/.config/cerberus/substrate.yaml
Environment=CERBERUS_DATA_DIR=%h/.local/share/cerberus-substrate
EOF
  live systemctl --user daemon-reload
  live systemctl --user enable "$DAEMON_UNIT"
  live systemctl --user restart "$DAEMON_UNIT"
  check "F3: new answers health on the canonical unit" wait_health 60
  live systemctl --user show -p ExecStart "$DAEMON_UNIT" | tee "$RB2/f3-execstart.txt"
  check "F3: ExecStart is \$NEW serve" grep -q 'cerberus-substrate/cerberus serve' "$RB2/f3-execstart.txt"
  unit_log "$DAEMON_UNIT" > "$RB2/f3-journal.txt"
  check "F3: self=cerberus-daemon on com.hollis-labs.cerberus.service" grep -q "self=cerberus-daemon.*unit=$DAEMON_UNIT" "$RB2/f3-journal.txt"
  live systemctl --user disable "$SHADOW_UNIT" || true
  mv "$LIVE_HOME/.config/systemd/user/$SHADOW_UNIT" "$RB2/" 2>/dev/null || true
  live systemctl --user daemon-reload
  sleep 5
  NEWC resource list -o json > "$RB2/f3-after.json"
  check "F3: umber-dev runs again under new" test "$(jq -r '.[] | select(.id=="umber-dev") | .status' "$RB2/f3-after.json")" = running
}

run_forward_f() { _forward_f || return 1; return 0; }

_forward_f() {
  crit step forward-f W2-window "a second window: D2, D3, D5, D6, D7, D8" f_window2 || return 1
  crit step forward-f F1-retire "F1: stop and disable old's daemon and console" f1_retire || return 1
  step forward-f F2-archive "F2: archive standby.d, import-standby" f2_archive
  step forward-f F3-rehome "F3: re-home new on the canonical unit (fleet-install drop-in, simulated)" f3_rehome
  return 0
}
