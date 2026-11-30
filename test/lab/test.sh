#!/usr/bin/env bash
# Copy this repository's source into the lab and run the CI gates there, as the operator,
# under a scratch HOME / XDG_* / CERBERUS_DATA_DIR. Nothing runs on the host but git and docker.
#
# Usage: test/lab/test.sh [step...]
#   steps (default: all, in CI order): web fmt tidy vet sqllint pins race rohome lint scan
#   env:  LAB_BASE_REF  base for lint's --new-from-merge-base (default origin/substrate-port)
#         LAB_LOG       also write the full log to this host file
#
# The source is copied, never mounted: a git bundle (HEAD plus the base ref, so the lint and
# scan steps see history) and a tar of the working tree (tracked and untracked, not ignored),
# so uncommitted edits are tested too. Files deleted in the working tree but still in HEAD
# remain in the copy.
set -euo pipefail
here="$(cd "$(dirname "$0")" && pwd)"
# shellcheck source=lab.env
. "$here/lab.env"

repo="$(git -C "$here" rev-parse --show-toplevel)"
base_ref="${LAB_BASE_REF:-origin/substrate-port}"

if ! docker exec "$LAB_CONTAINER" true 2>/dev/null; then
  echo "lab container $LAB_CONTAINER is not running; start it with test/lab/up.sh" >&2
  exit 2
fi

tmp="$(mktemp -d)"
trap 'rm -rf "$tmp"' EXIT

head_sha="$(git -C "$repo" rev-parse HEAD)"
refs=(HEAD)
base_sha=""
if base_sha="$(git -C "$repo" rev-parse --verify --quiet "$base_ref^{commit}")"; then
  refs+=("$base_ref")
else
  echo "note: base ref $base_ref not found; lint will run without --new-from-merge-base" >&2
  base_sha=""
fi
git -C "$repo" bundle create "$tmp/src.bundle" "${refs[@]}" 2>/dev/null
(cd "$repo" && git ls-files -co --exclude-standard -z \
  | while IFS= read -r -d '' f; do [ -e "$f" ] && printf '%s\0' "$f"; done \
  | tar --null -T - -cf "$tmp/tree.tar")

run_id="$(date -u +%Y%m%dT%H%M%SZ)"
dest="/home/$LAB_USER/lab-run/$run_id"
docker exec -u "$LAB_USER" "$LAB_CONTAINER" mkdir -p "$dest/in"
docker cp -q "$tmp/src.bundle" "$LAB_CONTAINER:$dest/in/src.bundle"
docker cp -q "$tmp/tree.tar" "$LAB_CONTAINER:$dest/in/tree.tar"
docker exec "$LAB_CONTAINER" chown -R "$LAB_USER:$LAB_USER" "$dest"

cmd=(docker exec -u "$LAB_USER" -w "/home/$LAB_USER"
  -e LAB_RUN_DIR="$dest" -e LAB_HEAD_SHA="$head_sha" -e LAB_BASE_SHA="$base_sha"
  "$LAB_CONTAINER" /usr/local/lib/cerberus-lab/in-container-test.sh "$@")
if [ -n "${LAB_LOG:-}" ]; then
  mkdir -p "$(dirname "$LAB_LOG")"
  set +e
  "${cmd[@]}" 2>&1 | tee "$LAB_LOG"
  rc=${PIPESTATUS[0]}
  set -e
  exit "$rc"
fi
exec "${cmd[@]}"
