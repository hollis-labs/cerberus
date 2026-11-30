#!/usr/bin/env bash
# Shows the HOME-isolation guard (internal/testhome + internal/hygiene, CW-20261114-0143)
# at work, inside the lab only. Run after test.sh has copied the source in:
#   test/lab/exec.sh /usr/local/lib/cerberus-lab/home-guard-probe.sh
# It works on a throwaway copy of the latest lab-run source and adds two temporary packages:
#   1. a guarded test that writes ~/.cerberus/probe: the write must land in the scratch home,
#      not in the HOME the suite was started with (redirected);
#   2. an unguarded test package: the hygiene test must fail and name it (refused).
set -uo pipefail
export PATH="/usr/local/go/bin:/usr/local/bin:/usr/bin:/bin"
export GOWORK=off GOTOOLCHAIN=local GOTELEMETRY=off GOFLAGS=-p=2
op_home="$HOME"   # run as the operator: its own home in the container
export GOPATH="$op_home/go" GOMODCACHE="$op_home/go/pkg/mod" GOCACHE="$op_home/.cache/go-build"

run="$(ls -1d "$op_home"/lab-run/*/src 2>/dev/null | tail -1)"
[ -n "$run" ] || { echo "no lab-run source; run test/lab/test.sh first"; exit 2; }
work="$(mktemp -d "$op_home/lab-run/guard-probe.XXXXXX")"
trap 'rm -rf "$work"' EXIT
# Keep .git: the hygiene walk finds the repository root with git and skips outside a checkout.
tar -C "$run" --exclude=./web/node_modules -cf - . | tar -C "$work" -xf -
cd "$work"
mod="$(go list -m)"
fails=0

echo "== 1. a guarded test writes ~/.cerberus/probe"
sentinel="$work/started-home"   # stands in for the operator's real HOME
mkdir -p "$sentinel" internal/zzlabprobe
# Empty, and writable, so a write that escaped the guard would succeed and show up.
export GOTELEMETRY=off GOENV=off
cat > internal/zzlabprobe/probe_test.go <<EOF
package zzlabprobe

import (
	"os"
	"path/filepath"
	"testing"

	"$mod/internal/testhome"
)

func TestMain(m *testing.M) { testhome.Main(m) }

func TestWritesHome(t *testing.T) {
	h, err := os.UserHomeDir()
	if err != nil {
		t.Fatal(err)
	}
	p := filepath.Join(h, ".cerberus", "probe")
	if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte("probe"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Logf("HOME inside the test = %s; wrote %s; XDG_DATA_HOME=%s; DBUS_SESSION_BUS_ADDRESS=%s",
		h, p, os.Getenv("XDG_DATA_HOME"), os.Getenv("DBUS_SESSION_BUS_ADDRESS"))
}
EOF
echo "   suite started with HOME=$sentinel"
HOME="$sentinel" go test -count=1 -v ./internal/zzlabprobe 2>&1 | sed 's/^/   /'
if [ -e "$sentinel/.cerberus" ]; then
  echo "FAIL: the write reached the starting HOME:"; find "$sentinel" -mindepth 1 | sed 's/^/   /'; fails=$((fails+1))
else
  echo "PASS: redirected; no .cerberus under the starting HOME. Its entries (the go command's own, if any):"
  find "$sentinel" -mindepth 1 -maxdepth 3 | sed 's/^/   /'
  [ -n "$(find "$sentinel" -mindepth 1 -print -quit)" ] || echo "   (none: still empty)"
fi

echo
echo "== 2. an unguarded test package is refused by internal/hygiene"
mkdir -p internal/zzunguarded
cat > internal/zzunguarded/x_test.go <<'EOF'
package zzunguarded

import "testing"

func TestNothing(t *testing.T) {}
EOF
out="$(go test -count=1 -v -run TestEveryTestPackageRunsUnderAScratchHome ./internal/hygiene 2>&1)"; rc=$?
echo "$out" | sed 's/^/   /'
if [ $rc -ne 0 ] && echo "$out" | grep -q 'internal/zzunguarded'; then
  echo "PASS: hygiene refused the unguarded package by name"
else
  echo "FAIL: hygiene did not refuse internal/zzunguarded (rc=$rc)"; fails=$((fails+1))
fi
rm -rf internal/zzunguarded
out="$(go test -count=1 -run TestEveryTestPackageRunsUnderAScratchHome ./internal/hygiene 2>&1)"; rc=$?
echo "   without it: $(echo "$out" | tail -1)"
[ $rc -eq 0 ] || fails=$((fails+1))

echo
echo "== home-guard probe: $fails failure(s)"
exit "$fails"
