# Section 8 rollbacks on the demo: "D step 7 to the end of E" (R-DE, steps 0 to 8) with runbook
# item 15 (export-legacy killed mid-append, on a copy: fails closed; R-X recovery), and "after F"
# (R-F, a to f).
# shellcheck shell=bash

XW="$RH_WORK/crash"

rde0_parse() {
  LEG host list && _rc=0 || _rc=$?
  check "R-DE 0: old parses hosts.yaml" test $_rc -eq 0
  LEG host history hx-alpha > /dev/null && _rc=0 || _rc=$?
  check "R-DE 0: old parses hosts.history.jsonl" test $_rc -eq 0
  NEWC export-legacy --check-legacy-files --d3-copy "$SNAP" > "$RB/rde0-check-files.txt" && _rc=0 || _rc=$?
  cat "$RB/rde0-check-files.txt"
  check "R-DE 0: plugin-connectors.json checks with old's decoder" test $_rc -eq 0
}

rde12_stop() {
  unit_starts > "$RB/units-before-rde.txt"
  LEG resource stop cerberus-substrate --ack && _rc=0 || _rc=$?
  check "R-DE 1: new stopped through old" test $_rc -eq 0
  live systemctl --user stop "$DAEMON_UNIT"
  check "R-DE 2: old's daemon stopped" test "$(live systemctl --user is-active "$DAEMON_UNIT")" != active
}

# Runbook item 15 on a copy of the stopped old tree and new's data dir: a real kill mid-append
# (RLIMIT_FSIZE: the write that crosses the limit is cut short and the next one gets SIGXFSZ), then
# a plain re-run (must fail closed), then the R-X recovery and a clean re-run.
x_crash() {
  rm -rf "$XW"; install -d -m 0700 "$XW" "$XW/home" "$XW/home/.local/share/cerberus/workspaces/default"
  cp -a "$OLD_TREE" "$XW/home/.cerberus"; find "$XW/home/.cerberus" -type s -delete
  ro_backup "$OLD_DB" "$XW/home/.local/share/cerberus/workspaces/default/main.db"
  cp -a "$DATA" "$XW/data"
  local xt="$XW/home/.cerberus" xdb="$XW/home/.local/share/cerberus/workspaces/default/main.db"
  # The copy's anchors under the copy's own accounts (the live items are never moved here).
  live secret-tool lookup service cerberus-audit-anchor username "$OLD_TREE/audit" |
    live secret-tool store --label=anchor service cerberus-audit-anchor username "$xt/audit"
  live secret-tool lookup service cerberus-audit-anchor username "$DATA/audit" |
    live secret-tool store --label=anchor service cerberus-audit-anchor username "$XW/data/audit"
  local month; month="$(ls "$xt/audit" | grep -E '^[0-9]{4}-[0-9]{2}\.jsonl$' | sort | tail -1)"
  local size; size="$(stat -c %s "$xt/audit/$month")"
  local lim=$(( (size + 1536) / 1024 ))
  echo "newest audit month $month is $size bytes; RLIMIT_FSIZE ${lim} KiB"
  local xc=(env CERBERUS_DATA_DIR="$XW/data" "$NEW" export-legacy --since "$SNAP/d3-manifest.json" --old-home "$xt" --old-db "$xdb" --old-anchor-account "$xt/audit" -o json)
  live bash -c "ulimit -f $lim; exec $(printf '%q ' "${xc[@]}")" > "$RB/x-crash-report.json" 2> "$RB/x-crash-stderr.txt" && _rc=0 || _rc=$?
  local rc=$_rc
  echo "crashed run: rc=$rc (SIGXFSZ is 153)"; cat "$RB/x-crash-stderr.txt" | tail -3
  check "X: export-legacy was killed mid-run" test $rc -ne 0
  echo "audit month after the crash: $(stat -c %s "$xt/audit/$month") bytes"
  tail -c 200 "$xt/audit/$month" | od -c | tail -3
  cat "$XW/data/migration/export-state.json" 2>/dev/null | jq '{steps: (.steps|map_values(.status))}' || true
  live "${xc[@]}" > "$RB/x-rerun-report.json" 2>&1 && _rc=0 || _rc=$?
  rc=$_rc
  echo "plain re-run: rc=$rc"; jq '{result, refusals, error}' "$RB/x-rerun-report.json" 2>/dev/null || tail -5 "$RB/x-rerun-report.json"
  check "X: a re-run after the crash fails closed (refuses, writes nothing)" test $rc -ne 0
  # R-X: put the old files back as D3 copied them, move the progress file aside, check, re-run.
  rsync -a --exclude=.lock "$SNAP/cerberus-home/audit/" "$xt/audit/"
  local m
  for m in $(ls "$xt/audit" | grep -E '^[0-9]{4}-[0-9]{2}\.jsonl$'); do
    [ -e "$SNAP/cerberus-home/audit/$m" ] || mv "$xt/audit/$m" "$RB/x-rollover-$m"
  done
  rsync -a "$SNAP/cerberus-home/approvals/events.jsonl" "$xt/approvals/events.jsonl"
  rsync -a "$SNAP/cerberus-home/runtime/applied.json" "$xt/runtime/applied.json"
  rsync -a "$SNAP/cerberus-home/state/" "$xt/state/"
  [ -f "$SNAP/cerberus-home/brakes/events.jsonl" ] && rsync -a "$SNAP/cerberus-home/brakes/events.jsonl" "$xt/brakes/events.jsonl"
  mv "$XW/data/migration/export-state.json" "$RB/x-export-state.json.crashed" 2>/dev/null || true
  live env CERBERUS_DATA_DIR="$XW/data" "$NEW" manifest check --manifest "$SNAP/d3-manifest.json" --old-home "$xt" --old-db "$xdb" --anchor-account "$xt/audit" && _rc=0 || _rc=$?
  check "X: after R-X the copy matches the D3 manifest" test $_rc -eq 0
  live "${xc[@]}" > "$RB/x-recovered-report.json" && _rc=0 || _rc=$?
  rc=$_rc
  echo "re-run after R-X: rc=$rc result=$(jq -r .result "$RB/x-recovered-report.json")"
  check "X: the export completes after R-X (0 or 3)" test $rc -eq 0 -o $rc -eq 3
  live env HOME="$XW/home" XDG_DATA_HOME="$XW/home/.local/share" XDG_CONFIG_HOME="$XW/home/.config" "$LEGACY" audit verify && _rc=0 || _rc=$?
  check "X: OLD's audit verify on the recovered copy" test $_rc -eq 0
  live secret-tool clear service cerberus-audit-anchor username "$xt/audit" || true
  live secret-tool clear service cerberus-audit-anchor username "$XW/data/audit" || true
}

rde3_export() {
  NEWC export-legacy --since "$SNAP/d3-manifest.json" -o json > "$RB/rde-export-report.json" && _rc=0 || _rc=$?
  local rc=$_rc
  jq '{result, old_daemon_lock, steps, refusals, warnings}' "$RB/rde-export-report.json" 2>/dev/null || tail -20 "$RB/rde-export-report.json"
  check "R-DE 3: export-legacy exit 0" test $rc -eq 0
  check "R-DE 3: the lock line says absent (runbook item 16)" test "$(jq -r .old_daemon_lock "$RB/rde-export-report.json")" = absent
  check "R-DE 3: export-legacy never creates daemon.lock" test "$(jq -r .old_daemon_lock "$RB/rde-export-report.json")" != absent -o ! -e "$OLD_TREE/daemon.lock"
}

rde4_verify() {
  live systemctl --user start "$DAEMON_UNIT"
  # Runbook R-DE 4: wait for standby itself; it shows a moment after the socket answers.
  local i; for i in $(seq 1 30); do LEG daemon status 2>/dev/null | grep -q standby && break; sleep 1; done
  LEG daemon status | tee "$RB/rde4-status.json"
  check "R-DE 4: old starts in standby" grep -q standby "$RB/rde4-status.json"
  LEG audit verify && _rc=0 || _rc=$?
  check "R-DE 4: OLD's audit verify passes" test $_rc -eq 0
  python3 "$RH_HARNESS/lab/chaincheck.py" approvals "$SNAP/cerberus-home/approvals/events.jsonl" "$OLD_TREE/approvals/events.jsonl" > "$RB/rde4-approvals.txt" && _rc=0 || _rc=$?
  cat "$RB/rde4-approvals.txt"
  check "R-DE 4: the approvals chain continues from the snapshot head" test $_rc -eq 0
  local head; head="$(tail -n 1 "$OLD_TREE/approvals/events.jsonl")"
  echo "last approvals record: $(jq -c '{seq, hash}' <<< "$head" 2>/dev/null)"
  echo "report's exported head: $(jq -c '.. | objects | select(has("approvals_head") or has("exported_head")) ' "$RB/rde-export-report.json" 2>/dev/null | head -3)"
  check "R-DE 4: the last approvals hash appears in the export report" grep -q "$(jq -r '.hash // empty' <<< "$head")" "$RB/rde-export-report.json"
  local sum; sum="$(sha256sum < "$OLD_TREE/runtime/applied.json" | cut -d' ' -f1)"
  echo "applied.json sha256 $sum"
  check "R-DE 4: applied.json's sha256 is the report's" grep -q "$sum" "$RB/rde-export-report.json"
}

rde58_back() {
  rm -f "$OLD_TREE/standby"
  local i; for i in $(seq 1 30); do LEG daemon status 2>/dev/null | grep -q '"standby"' || break; sleep 1; done
  check "R-DE 5: old left standby" fails grep -q '"standby"' <<< "$(LEG daemon status)"
  ln -sfn "$LEGACY" "$LIVE_HOME/.local/bin/.cerberus.next" && mv -T "$LIVE_HOME/.local/bin/.cerberus.next" "$CLI_ON_PATH"
  check "R-DE 6: the CLI on PATH is \$LEGACY" test "$(readlink -f "$CLI_ON_PATH")" = "$(readlink -f "$LEGACY")"
  live systemctl --user start "$CONSOLE_UNIT"
  sleep 3
  LEG resource list -o json > "$RB/rde-resource-list.json"
  local id
  for id in $(jq -r '.sessions[]' "$OLD_TREE/standby.d/sessions.json" 2>/dev/null); do
    check "R-DE 5: old started session $id again" test "$(jq -r --arg id "$id" '.[] | select(.id==$id) | .status' "$RB/rde-resource-list.json")" = running
  done
  unit_starts > "$RB/units-after-rde.txt"
  # V5's owner-approved reload of cinder-api restarted that one unit on purpose.
  diff <(grep -v cinder-api "$RB/units-before-d.txt") <(grep -v cinder-api "$RB/units-after-rde.txt") && _rc=0 || _rc=$?
  check "R-DE 8: no os_service unit restarted from D1 to the end of the rollback (ActiveEnterTimestamp)" test $_rc -eq 0
  check "R-DE 8: the pause set is as at D1" test "$(jq -r '[.[] | select(.operator_stopped==true) | .id] | sort | join(" ")' "$RB/rde-resource-list.json")" = \
    "$(jq -r '[.[] | select(.operator_stopped==true) | .id] | sort | join(" ")' "$RB/d1-resource-list.json")"
}

run_rollback_de() { _rollback_de || return 1; return 0; }

_rollback_de() {
  step rollback-de R0-parse "R-DE 0: old parses the in-place files; --check-legacy-files" rde0_parse
  crit step rollback-de R12-stop "R-DE 1-2: stop new through old; stop old's daemon" rde12_stop || return 1
  step rollback-de X-crash "item 15: export-legacy killed mid-append on a copy; fails closed; R-X recovery" x_crash
  step rollback-de R3-export "R-DE 3: export-legacy" rde3_export
  step rollback-de R4-verify "R-DE 4: old in standby; audit verify, approvals head, applied.json" rde4_verify
  step rollback-de R58-back "R-DE 5-8: leave standby, CLI back, console; no os_service restarted" rde58_back
  return 0
}

# --- after F ------------------------------------------------------------------------------------

rf_ab() {
  unit_starts > "$RB2/units-before-rf.txt"
  NEWC resource list -o json > "$RB2/rf-resource-list.json"
  jq -r '[.[] | select(((.mode // "dev_session")=="dev_session") and .status=="running") | .id]' "$RB2/rf-resource-list.json" > "$RB2/rf-sessions.json"
  cat "$RB2/rf-sessions.json"
  check "R-F a: new's running dev sessions recorded" test "$(jq length "$RB2/rf-sessions.json")" -ge 1
  LEG host list > /dev/null && _rc=0 || _rc=$?
  check "R-F b: old parses hosts.yaml" test $_rc -eq 0
  LEG host history hx-alpha > /dev/null && _rc=0 || _rc=$?
  check "R-F b: old parses host history" test $_rc -eq 0
  NEWC export-legacy --check-legacy-files --d3-copy "$SNAP2" && _rc=0 || _rc=$?
  check "R-F b: --check-legacy-files" test $_rc -eq 0
}

rf_cd() {
  live systemctl --user stop "$DAEMON_UNIT"
  check "R-F c: the canonical unit stopped" test "$(live systemctl --user is-active "$DAEMON_UNIT")" != active
  mv "$LIVE_HOME/.config/systemd/user/$DAEMON_UNIT.d/zz-cerberus-substrate.conf" "$RB2/"
  live systemctl --user daemon-reload
  live systemctl --user show -p ExecStart "$DAEMON_UNIT" | tee "$RB2/rf-execstart.txt"
  check "R-F d: ExecStart is \$LEGACY again" grep -q "cerberus-legacy" "$RB2/rf-execstart.txt"
  local held=""
  held="$(fuser -v "$DATA"/*.open.lock 2>&1; lsof "$DATA"/*.open.lock 2>/dev/null)"
  ls "$DATA"/*.open.lock 2>&1 || true
  echo "holders: ${held:-none}"
  check "R-F d2: a database open lock exists to check" compgen -G "$DATA/*.open.lock"
  check "R-F d2: no process holds new's data dir lock" test -z "$(lsof -t "$DATA"/*.open.lock 2>/dev/null)"
}

rf_e() {
  install -d -m 0700 "$OLD_TREE/standby.d"
  jq -n --arg t "$(date -u +%Y-%m-%dT%H:%M:%SZ)" --slurpfile s "$RB2/rf-sessions.json" '{written_at:$t, sessions:$s[0]}' > "$OLD_TREE/standby.d/sessions.json"
  chmod 0600 "$OLD_TREE/standby.d/sessions.json"
  jq -e '(.written_at|type=="string") and (.sessions|type=="array")' "$OLD_TREE/standby.d/sessions.json" && _rc=0 || _rc=$?
  check "R-F e: sessions.json valid" test $_rc -eq 0
  cp "$OLD_TREE/standby.d/sessions.json" "$RB2/rf-prewritten-sessions.json"
  echo cerberus-substrate > "$OLD_TREE/standby"
}

rf_f() {
  NEWC export-legacy --since "$SNAP2/d3-manifest.json" -o json > "$RB2/rf-export-report.json" && _rc=0 || _rc=$?
  local rc=$_rc
  jq '{result, old_daemon_lock, refusals, warnings}' "$RB2/rf-export-report.json" 2>/dev/null || tail -20 "$RB2/rf-export-report.json"
  check "R-F f: export-legacy exit 0" test $rc -eq 0
  live systemctl --user enable --now "$DAEMON_UNIT"
  local i; for i in $(seq 1 30); do LEG daemon status 2>/dev/null | grep -q standby && break; sleep 1; done
  LEG daemon status | tee "$RB2/rf-status.json"
  check "R-F f: old starts in standby (reads only: the flagged resource is gone)" grep -q standby "$RB2/rf-status.json"
  check "R-F f: the pre-written sessions.json was kept" cmp -s "$RB2/rf-prewritten-sessions.json" "$OLD_TREE/standby.d/sessions.json"
  LEG audit verify && _rc=0 || _rc=$?
  check "R-F f: OLD's audit verify" test $_rc -eq 0
  python3 "$RH_HARNESS/lab/chaincheck.py" approvals "$SNAP2/cerberus-home/approvals/events.jsonl" "$OLD_TREE/approvals/events.jsonl" && _rc=0 || _rc=$?
  check "R-F f: approvals continue from the snapshot head" test $_rc -eq 0
  check "R-F f: applied.json's sha256 is the report's" grep -q "$(sha256sum < "$OLD_TREE/runtime/applied.json" | cut -d' ' -f1)" "$RB2/rf-export-report.json"
  rm -f "$OLD_TREE/standby"
  for i in $(seq 1 30); do LEG daemon status 2>/dev/null | grep -q '"standby"' || break; sleep 1; done
  ln -sfn "$LEGACY" "$LIVE_HOME/.local/bin/.cerberus.next" && mv -T "$LIVE_HOME/.local/bin/.cerberus.next" "$CLI_ON_PATH"
  live systemctl --user enable --now "$CONSOLE_UNIT"
  sleep 3
  LEG resource list -o json > "$RB2/rf-old-resource-list.json"
  local id
  for id in $(jq -r '.[]' "$RB2/rf-sessions.json"); do
    check "R-F f: old started session $id from the pre-written list" \
      test "$(jq -r --arg id "$id" '.[] | select(.id==$id) | .status' "$RB2/rf-old-resource-list.json")" = running
  done
  unit_starts > "$RB2/units-after-rf.txt"
  diff "$RB2/units-before-rf.txt" "$RB2/units-after-rf.txt" && _rc=0 || _rc=$?
  check "R-F: no os_service unit restarted" test $_rc -eq 0
}

run_rollback_f() { _rollback_f || return 1; return 0; }

_rollback_f() {
  step rollback-f RFa-b "R-F a-b: record new's sessions; parse checks" rf_ab
  crit step rollback-f RFc-d2 "R-F c-d2: stop the canonical unit, remove the drop-in, no lock holder" rf_cd || return 1
  crit step rollback-f RFe "R-F e: fresh standby.d, pre-written sessions.json, flag" rf_e || return 1
  step rollback-f RFf "R-F f: export-legacy, old in standby, checks, leave standby, console" rf_f
  return 0
}
