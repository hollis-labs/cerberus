#!/usr/bin/env bash
# Runs inside the lab as the operator (called by test.sh). Mirrors the `test` job of
# .github/workflows/ci.yml: every gate runs even when an earlier one fails, and a summary
# lists each gate's result at the end.
set -uo pipefail

: "${LAB_RUN_DIR:?set by test.sh}"
in="$LAB_RUN_DIR/in"
src="$LAB_RUN_DIR/src"
# The scratch roots sit under a short /tmp path: tests put unix sockets under TMPDIR and HOME,
# and a socket path is limited to 108 bytes (a long run directory here broke gnome-keyring's
# control socket in TestRunSecretsProcessReadsTheCredentialStore).
r="$(mktemp -d /tmp/lab.XXXX)"
ln -sfn "$r" "$LAB_RUN_DIR/scratch"
mkdir -p "$r/home" "$r/config" "$r/data" "$r/cache" "$r/state" "$r/tmp" "$r/cerberus-data"

# Toolchain and caches are pinned to the lab's persistent cache volumes, not the scratch HOME,
# so reruns do not refetch every module (CI's runner keeps them outside HOME too, via setup-go).
export PATH="/usr/local/go/bin:/usr/local/bin:/usr/bin:/bin"
export GOWORK=off GOMAXPROCS=4 GOFLAGS=-p=2 GOTOOLCHAIN=local GOTELEMETRY=off
op_home="$HOME"   # the operator's own home in the container, before HOME moves to scratch
export GOPATH="$op_home/go" GOMODCACHE="$op_home/go/pkg/mod" GOCACHE="$op_home/.cache/go-build"
export GOLANGCI_LINT_CACHE="$op_home/.cache/golangci-lint"
export npm_config_cache="$op_home/.cache/npm" npm_config_update_notifier=false
export SUBSTRATE_TEST_POSTGRES_DSN="postgres://cerberus@127.0.0.1:5432/cerberus_test?sslmode=disable"
# The scratch application roots (CI's "private application roots").
scratch_env=(HOME="$r/home" XDG_CONFIG_HOME="$r/config" XDG_DATA_HOME="$r/data" XDG_CACHE_HOME="$r/cache"
  XDG_STATE_HOME="$r/state" TMPDIR="$r/tmp" CERBERUS_DATA_DIR="$r/cerberus-data")
# Every gate runs under them (rohome overrides HOME with its read-only dir), so nothing lands
# in the operator's own home.
export "${scratch_env[@]}"

echo "== lab run $(basename "$LAB_RUN_DIR") on $(uname -srm)"
echo "== $(go version); node $(node --version); npm $(npm --version); $(golangci-lint version --short 2>/dev/null | sed 's/^/golangci-lint /')"

# Source: the bundle's history, then the working tree on top.
git init -q "$src"
git -C "$src" config core.hooksPath /dev/null
git -C "$src" fetch -q "$in/src.bundle" '+refs/*:refs/lab/*' || { echo "bundle fetch failed"; exit 2; }
git -C "$src" -c advice.detachedHead=false checkout -q "$LAB_HEAD_SHA"
tar -C "$src" -xf "$in/tree.tar"
echo "== source HEAD $LAB_HEAD_SHA base ${LAB_BASE_SHA:-none}; working-tree changes vs HEAD:"
git -C "$src" status --short | sed 's/^/   /' | head -50

steps=("$@")
[ ${#steps[@]} -eq 0 ] && steps=(web fmt tidy vet sqllint pins race rohome lint scan)
declare -a summary

gate() { # gate <name> <command...>: run, record, never abort
  local name="$1"; shift
  echo
  echo "================ gate: $name ================"
  local start=$SECONDS
  ( cd "$src" && "$@" )
  local rc=$?
  local res=PASS; [ $rc -ne 0 ] && res="FAIL(rc=$rc)"
  echo "---------------- gate $name: $res in $((SECONDS-start))s"
  summary+=("$(printf '%-8s %-12s %ss' "$name" "$res" "$((SECONDS-start))")")
}

g_web() {
  cd web && bash -c 'set -e; npm ci --no-audit --no-fund; npm run typecheck; npm run lint; npm test; npm run build'
}
g_fmt() { local out; out="$(gofmt -l .)"; [ -z "$out" ] || { echo "unformatted:"; echo "$out"; return 1; }; }
g_tidy() { go mod tidy -diff; }
g_vet() { go build ./... && go vet ./...; }
g_sqllint() { go run github.com/hollis-labs/libs/core/store/cmd/gostore-lint ./...; }
g_pins() { go run github.com/hollis-labs/substrate/cmd/substrate pins check --app .; }
g_race() { go test -race -count=1 -timeout=15m ./... ; }
g_rohome() {
  local ro="$LAB_RUN_DIR/read-only-home"
  mkdir -p "$ro" && chmod 555 "$ro"
  env -u XDG_CONFIG_HOME -u XDG_DATA_HOME -u XDG_STATE_HOME -u XDG_CACHE_HOME -u CERBERUS_DATA_DIR -u TMPDIR HOME="$ro" \
    go test -count=1 -timeout=10m ./...
  local rc=$?
  if [ -n "$(find "$ro" -mindepth 1 -print -quit)" ]; then
    echo "the suite wrote under HOME:"; find "$ro" -mindepth 1; return 1
  fi
  echo "read-only HOME $ro is still empty"
  return $rc
}
g_lint() {
  if [ -n "${LAB_BASE_SHA:-}" ]; then
    golangci-lint run --new-from-merge-base="$LAB_BASE_SHA"
  else
    golangci-lint run
  fi
}
# Not a CI gate: the whole tree, not only what changed since the base (a baseline's view).
g_lintall() { golangci-lint run --max-issues-per-linter=0 --max-same-issues=0; }
g_scan() { go run github.com/hollis-labs/substrate/cmd/substrate scan-public --tree; }

for s in "${steps[@]}"; do
  case "$s" in
    web|fmt|tidy|vet|sqllint|pins|race|rohome|lint|lintall|scan) gate "$s" "g_$s" ;;
    *) echo "unknown step: $s"; summary+=("$s unknown") ;;
  esac
done

# Nothing may land in the operator's own home outside the lab-run tree and the caches.
echo
echo "== operator HOME entries changed during this run (excluding caches and lab-run):"
find "$op_home" -mindepth 1 -maxdepth 2 -newer "$in/tree.tar" \
  -not -path "$op_home/lab-run*" -not -path "$op_home/go*" -not -path "$op_home/.cache*" -print | sed 's/^/   /'
echo
echo "================ summary ================"
printf '%s\n' "${summary[@]}"
for line in "${summary[@]}"; do case "$line" in *FAIL*|*unknown*) exit 1 ;; esac; done
exit 0
