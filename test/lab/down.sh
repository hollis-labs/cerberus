#!/usr/bin/env bash
# Stop and remove the lab container. --purge also removes the cache volumes and the image.
set -euo pipefail
here="$(cd "$(dirname "$0")" && pwd)"
# shellcheck source=lab.env
. "$here/lab.env"

docker rm -f "$LAB_CONTAINER" >/dev/null 2>&1 && echo "removed $LAB_CONTAINER" || echo "$LAB_CONTAINER not running"
if [ "${1:-}" = "--purge" ]; then
  docker volume rm "$LAB_GO_VOLUME" "$LAB_CACHE_VOLUME" >/dev/null 2>&1 || true
  docker image rm "$LAB_IMAGE" >/dev/null 2>&1 || true
  echo "purged volumes and image"
fi
