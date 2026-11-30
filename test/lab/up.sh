#!/usr/bin/env bash
# Build the lab image and start the lab container with systemd as PID 1.
# Usage: test/lab/up.sh [--no-build]
set -euo pipefail
here="$(cd "$(dirname "$0")" && pwd)"
# shellcheck source=lab.env
. "$here/lab.env"

if [ "${1:-}" != "--no-build" ]; then
  docker build -t "$LAB_IMAGE" "$here"
fi

docker rm -f "$LAB_CONTAINER" >/dev/null 2>&1 || true

# systemd needs a writable cgroup tree and tmpfs /run. On Docker Desktop (cgroup v2) that is
# --privileged with a private cgroup namespace. No host directory is mounted: only Docker
# named volumes for caches.
docker run -d \
  --name "$LAB_CONTAINER" \
  --hostname "$LAB_HOSTNAME" \
  --privileged \
  --cgroupns=private \
  --tmpfs /run:exec,mode=0755 \
  --tmpfs /run/lock \
  -v "$LAB_GO_VOLUME:/home/$LAB_USER/go" \
  -v "$LAB_CACHE_VOLUME:/home/$LAB_USER/.cache" \
  "$LAB_IMAGE" >/dev/null

echo "waiting for systemd to come up..."
for _ in $(seq 1 60); do
  state="$(docker exec "$LAB_CONTAINER" systemctl is-system-running 2>/dev/null || true)"
  case "$state" in running|degraded) break ;; esac
  sleep 1
done
echo "system state: ${state:-unknown}"
if [ "$state" = degraded ]; then
  docker exec "$LAB_CONTAINER" systemctl --failed --no-legend || true
fi

for _ in $(seq 1 30); do
  if docker exec "$LAB_CONTAINER" systemctl is-active --quiet "user@$LAB_UID.service"; then break; fi
  sleep 1
done
echo "user manager for $LAB_USER: $(docker exec "$LAB_CONTAINER" systemctl is-active "user@$LAB_UID.service" || true)"
echo "postgresql: $(docker exec "$LAB_CONTAINER" systemctl is-active postgresql.service || true)"
echo "lab is up: test/lab/exec.sh for a shell, test/lab/test.sh to run the CI gates"
