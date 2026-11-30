#!/usr/bin/env bash
# The slice 10c migration rehearsal (docs/substrate-port-plan.md, sections 5, 7.1, 7.2 D, 8 and 9),
# end to end, in the Linux lab container. One command:
#
#   REHEARSAL_OWNER_PASSWORD=... test/rehearsal/run.sh [--new <ref>] [--legacy <ref>] [phase...]
#
# Needs a running lab container (test/lab/up.sh from the lab PR; LAB_CONTAINER names it, default
# cerberus-lab-rehearsal). Nothing from this machine is mounted: run.sh copies a git bundle of the
# two refs and this directory in, runs lab/main.sh as the container's operator, and copies the
# evidence back to test/rehearsal/out/ (gitignored): report.json, summary.md, steps.jsonl, logs/.
#
# What runs, in order (phases; name some to run only those):
#   build        OLD from --legacy (default origin/main) and NEW from --new (default
#                origin/substrate-port), in the container.
#   demo         OLD installed as the operator's systemd user daemon (`cerberus install`), with
#                representative, made-up state, driven through the old CLI and daemon.
#   steps        plan section 5, rehearsal steps 1 to 7, on copies, with a scratch HOME, XDG dirs
#                and keyring, and a before/after manifest of both live roots.
#   cd           phase C (the shadow under old) and phase D on the demo itself, old live: D1 to
#                D8 and a subset of section 9.
#   rollback-de  section 8 "D step 7 to the end of E", steps 0 to 8, with its checks; runbook
#                item 15 (export-legacy killed mid-append on a copy: fails closed; R-X recovery).
#   forward-f    a second window (D2 to D7), then F1 to F3 (F3's re-home simulated with a drop-in).
#   rollback-f   section 8 "after F", a to f, including d2 and the pre-written sessions.json.
#   report       report.json and summary.md.
#
# The owner password for the scratch identity comes from REHEARSAL_OWNER_PASSWORD (a random one is
# generated for the run when it is unset); it is passed to the container in the environment and
# never written to a file.
set -euo pipefail
here="$(cd "$(dirname "$0")" && pwd)"
repo="$(cd "$here/../.." && pwd)"
container="${LAB_CONTAINER:-cerberus-lab-rehearsal}"
new_ref=origin/substrate-port
legacy_ref=origin/main
phases=()
while [ $# -gt 0 ]; do
  case $1 in
    --new) new_ref=$2; shift 2 ;;
    --legacy) legacy_ref=$2; shift 2 ;;
    -h|--help) sed -n '2,32p' "$0"; exit 0 ;;
    *) phases+=("$1"); shift ;;
  esac
done

docker exec "$container" true 2>/dev/null || { echo "the lab container $container is not running (test/lab/up.sh)" >&2; exit 1; }

pw="${REHEARSAL_OWNER_PASSWORD:-}"
if [ -z "$pw" ]; then pw="$(head -c 18 /dev/urandom | base64 | tr -d '/+=')"; fi

# Packages the harness needs beyond the lab image.
docker exec -u root "$container" bash -c 'command -v jq >/dev/null && command -v rsync >/dev/null && command -v fuser >/dev/null ||
  { apt-get update -qq && DEBIAN_FRONTEND=noninteractive apt-get install -y -qq jq rsync psmisc >/dev/null; }'
docker exec -u root "$container" install -d -o operator -g operator -m 0755 /opt/rehearsal /opt/rehearsal/in

needs_bundle=0
if [ ${#phases[@]} -eq 0 ]; then needs_bundle=1; fi
for p in "${phases[@]+"${phases[@]}"}"; do [ "$p" = build ] && needs_bundle=1; done
if [ $needs_bundle = 1 ]; then
  tmp="$(mktemp -d)"
  trap 'rm -rf "$tmp"' EXIT
  git -C "$repo" update-ref refs/rehearsal/new "$(git -C "$repo" rev-parse "$new_ref^{commit}")"
  git -C "$repo" update-ref refs/rehearsal/legacy "$(git -C "$repo" rev-parse "$legacy_ref^{commit}")"
  git -C "$repo" bundle create -q "$tmp/src.bundle" refs/rehearsal/new refs/rehearsal/legacy
  git -C "$repo" update-ref -d refs/rehearsal/new
  git -C "$repo" update-ref -d refs/rehearsal/legacy
  docker cp "$tmp/src.bundle" "$container:/opt/rehearsal/in/src.bundle"
fi
docker exec -u root "$container" rm -rf /opt/rehearsal/harness
docker cp "$here/." "$container:/opt/rehearsal/harness"
docker exec -u root "$container" bash -c 'rm -rf /opt/rehearsal/harness/out; chown -R operator:operator /opt/rehearsal'

set +e
docker exec -u operator -w /home/operator -e REHEARSAL_OWNER_PASSWORD="$pw" "$container" \
  bash /opt/rehearsal/harness/lab/main.sh "${phases[@]+"${phases[@]}"}"
rc=$?
set -e

mkdir -p "$here/out"
rm -rf "$here/out/latest"
docker cp "$container:/opt/rehearsal/out" "$here/out/latest"
echo "evidence: $here/out/latest (summary.md, report.json)"
exit $rc
