#!/usr/bin/env bash
# Run a command in the lab as the operator, in a login shell with the user manager's
# XDG_RUNTIME_DIR and session bus, so `systemctl --user` works.
# Usage: test/lab/exec.sh                 interactive shell
#        test/lab/exec.sh <command...>    run a command
#        test/lab/exec.sh --root [...]    as root instead
set -euo pipefail
here="$(cd "$(dirname "$0")" && pwd)"
# shellcheck source=lab.env
. "$here/lab.env"

user="$LAB_USER"; workdir="/home/$LAB_USER"
if [ "${1:-}" = "--root" ]; then user=root; workdir=/root; shift; fi
tty=(-i); [ -t 0 ] && [ -t 1 ] && tty=(-it)

if [ $# -eq 0 ]; then
  exec docker exec "${tty[@]}" -u "$user" -w "$workdir" "$LAB_CONTAINER" bash -l
fi
exec docker exec "${tty[@]}" -u "$user" -w "$workdir" "$LAB_CONTAINER" bash -lc "$(printf '%q ' "$@")"
