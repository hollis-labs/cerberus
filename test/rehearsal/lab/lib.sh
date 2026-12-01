# Shared helpers for the rehearsal phases. Sourced; runs inside the lab container as operator.
# shellcheck shell=bash

set -uo pipefail

: "${RH_ROOT:=/opt/rehearsal}"
: "${RH_HARNESS:=$RH_ROOT/harness}"
: "${RH_OUT:=$RH_ROOT/out}"
: "${RH_WORK:=$RH_ROOT/work}"
RH_BIN="$RH_ROOT/bin"
RH_SRC="$RH_ROOT/src"
RH_LOGS="$RH_OUT/logs"
mkdir -p "$RH_OUT" "$RH_LOGS" "$RH_WORK"
chmod 0700 "$RH_WORK"

# The live demo host: the operator's own session.
LIVE_HOME=/home/operator # the lab container's operator user (test/lab)
LIVE_UID=1000
LIVE_RT=/run/user/$LIVE_UID
LIVE_BUS="unix:path=$LIVE_RT/bus"
OLD_TREE="$LIVE_HOME/.cerberus"
OLD_XDG="$LIVE_HOME/.local/share/cerberus"
OLD_DB="$OLD_XDG/workspaces/default/main.db"
NEW_LINK_DIR="$LIVE_HOME/.local/libexec/cerberus-substrate"
NEW="$NEW_LINK_DIR/cerberus"
DATA="$LIVE_HOME/.local/share/cerberus-substrate"
OVERRIDE="$LIVE_HOME/.config/cerberus/substrate.yaml"
CLI_ON_PATH="$LIVE_HOME/.local/bin/cerberus"
API=http://127.0.0.1:4786
DAEMON_UNIT=com.hollis-labs.cerberus.service
CONSOLE_UNIT=cerberus-console.service
SHADOW_UNIT=com.hollis-labs.cerberus.cerberus.cerberus-substrate.service
# LEGACY is set by the build phase (its directory carries the binary's sha256 prefix).
if [ -f "$RH_ROOT/legacy.path" ]; then LEGACY="$(cat "$RH_ROOT/legacy.path")"; else LEGACY=/nonexistent/legacy; fi

STEPS="$RH_OUT/steps.jsonl"
METRICS="$RH_OUT/metrics.jsonl"

now() { date -u +%Y-%m-%dT%H:%M:%SZ; }

# live: run a command in the operator's live session (the demo's "host" environment).
live() {
  env -i HOME="$LIVE_HOME" USER=operator LOGNAME=operator SHELL=/bin/bash LANG=C.UTF-8 \
    PATH="$LIVE_HOME/.local/bin:/usr/local/go/bin:/usr/local/bin:/usr/bin:/bin" \
    XDG_RUNTIME_DIR="$LIVE_RT" DBUS_SESSION_BUS_ADDRESS="$LIVE_BUS" "$@"
}

# tty: run a command on a pseudo-terminal, typing the confirmation its prompt asks for.
tty() { python3 "$RH_HARNESS/lab/ttyrun.py" "$@"; }

# metric KEY VALUE: one number or string for the report.
metric() { jq -cn --arg k "$1" --arg v "$2" '{key:$k, value:$v}' >> "$METRICS"; }

# rec PHASE STEP STATUS DETAIL [LOG]: one step's result.
rec() {
  local phase=$1 step=$2 status=$3 detail=$4 log=${5:-}
  local first=""
  if [ "$status" != pass ] && [ -n "$log" ] && [ -f "$log" ]; then
    first="$(grep -m4 -iE 'error|fail|refus|mismatch|denied|not ok|unexpected|panic|CHECK-FAIL' "$log" | cut -c1-400 || true)"
    [ -n "$first" ] || first="$(tail -n 4 "$log" | cut -c1-400)"
  fi
  jq -cn --arg p "$phase" --arg s "$step" --arg st "$status" --arg d "$detail" --arg f "$first" \
    --arg l "${log#"$RH_OUT"/}" --arg t "$(now)" \
    '{phase:$p, step:$s, status:$st, detail:$d, first_error:$f, log:$l, at:$t}' >> "$STEPS"
  printf '[%s] %-10s %-28s %s %s\n' "$(now)" "$phase" "$step" "$status" "$detail" >&2
}

# check DESC CMD...: one expectation inside a step; output goes to the step log, and a failed
# check fails the step (the step's function keeps going).
CHECKFILE="$RH_WORK/.checkfail"
check() {
  local desc=$1; shift
  if "$@"; then
    echo "CHECK-OK   $desc"
  else
    echo "CHECK-FAIL $desc"
    echo "$desc" >> "$CHECKFILE"
  fi
  return 0
}

# step PHASE ID TITLE FUNC: run FUNC in a subshell (set -e) with its output in a log, and record
# pass or fail with the first error lines.
step() {
  local _ph=$1 _id=$2 _title=$3 _fn=$4
  local _log="$RH_LOGS/$_ph-$_id.log"
  : > "$CHECKFILE"
  local _t0 _t1 _rc _secs _nf
  _t0=$(date +%s.%N)
  {
    echo "== $_ph $_id: $_title ($(now))"
    ( set -e; "$_fn" )
  } > "$_log" 2>&1
  _rc=$?
  _t1=$(date +%s.%N)
  _secs=$(awk -v a="$_t0" -v b="$_t1" 'BEGIN{printf "%.1f", b-a}')
  _nf=$(wc -l < "$CHECKFILE")
  if [ -f "$RH_ROOT/legacy.path" ]; then LEGACY="$(cat "$RH_ROOT/legacy.path")"; fi
  if [ "$_rc" -eq 0 ] && [ "$_nf" -eq 0 ]; then
    rec "$_ph" "$_id" pass "$_title (${_secs}s)" "$_log"
    return 0
  fi
  rec "$_ph" "$_id" fail "$_title (${_secs}s; rc=$_rc, failed checks=$_nf)" "$_log"
  [ "$_rc" -eq 0 ] && return 2
  return 1
}

# crit STEP...: a step the next ones depend on: it fails the phase only when it stopped (a command
# failed), not when it ran through with failed checks.
crit() { "$@"; local r=$?; [ $r -eq 0 ] || [ $r -eq 2 ]; }

# sha_tree DIR: "sha256  relpath" for every regular file under DIR, sorted (symlinks listed as
# "link -> target"); sockets and fifos are listed by type.
sha_tree() {
  local dir=$1
  [ -d "$dir" ] || return 0
  (cd "$dir" && find . -mindepth 1 \( -type f -o -type l -o -type s -o -type p -o -type d \) -printf '%y %p\n' | LC_ALL=C sort |
    while read -r t p; do
      case $t in
        f) printf '%s  %s %s\n' "$(sha256sum "$p" | cut -d' ' -f1)" "$(stat -c %s "$p")" "$p" ;;
        l) printf 'link  0 %s -> %s\n' "$p" "$(readlink "$p")" ;;
        d) printf 'dir  0 %s\n' "$p" ;;
        *) printf '%s  0 %s\n' "$t" "$p" ;;
      esac
    done)
}

# ro_backup SRC DST: the only way this harness copies a live SQLite file: test -f, then a
# read-only URI backup, then integrity_check on the copy.
ro_backup() {
  local src=$1 dst=$2
  case $src in /*) ;; *) echo "ro_backup: $src is not absolute" >&2; return 1 ;; esac
  test -f "$src" || { echo "ro_backup: $src does not exist; refusing (a plain open would create it)" >&2; return 1; }
  sqlite3 "file:$src?mode=ro" ".backup '$dst'" || return 1
  [ "$(sqlite3 "$dst" 'pragma integrity_check')" = ok ]
}

# db_logical DB: per host table, count, max time column, and the digest of its ordered rows.
db_logical() {
  local db=$1 uri
  case $db in /*) ;; *) return 1 ;; esac
  test -f "$db" || return 1
  uri="file:$db?mode=ro"
  for spec in host_samples:ts host_sample_rollups:bucket_ts host_rollup_state:watermark host_status:last_attempt host_events:ts; do
    local t=${spec%%:*} c=${spec#*:}
    printf '%s count=%s max=%s sha=%s\n' "$t" \
      "$(sqlite3 "$uri" "select count(*) from $t")" \
      "$(sqlite3 "$uri" "select coalesce(max($c),'') from $t")" \
      "$(sqlite3 "$uri" ".mode list" "select * from $t order by 1,2,3" | sha256sum | cut -c1-16)"
  done
  printf 'sqlite_sequence %s\n' "$(sqlite3 "$uri" "select group_concat(name||'='||seq) from sqlite_sequence")"
  printf 'schema_migrations %s\n' "$(sqlite3 "$uri" "select group_concat(version) from (select version from schema_migrations order by 1)")"
}

# unit_starts: ActiveEnterTimestamp of every Cerberus-written or tracked workload unit.
unit_starts() {
  live systemctl --user list-units --all --type=service --no-legend --plain 2>/dev/null | awk '{print $1}' |
    grep -E '^(com\.hollis-labs\.cerberus\.|rh-native-)' | grep -v -E 'cerberus-substrate|^com\.hollis-labs\.cerberus\.service$' | LC_ALL=C sort |
    while read -r u; do printf '%s %s\n' "$u" "$(live systemctl --user show -p ActiveEnterTimestampMonotonic --value "$u")"; done
}

json_get() { jq -r "$2" "$1" 2>/dev/null; }

# fails CMD...: succeeds when CMD fails (its output still goes to the log).
fails() { ! "$@"; }
