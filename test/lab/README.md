# Cerberus rehearsal lab

A local Linux host in a container, for running the test suite and rehearsing Cerberus on
Linux without a remote test machine and without touching the workstation's own Cerberus.

- Debian 13 (trixie), native arch (arm64 on Apple Silicon), **systemd as PID 1**.
- A non-root user `operator` (uid 1000) with **lingering**, so its systemd **user manager**
  runs from boot and `systemctl --user` works.
- The CI toolchain (`.github/workflows/ci.yml`): Go from `go.mod` (1.26.11), Node 22,
  golangci-lint v2.11.4, plus git, make, gcc (for `-race`), sqlite3, and what an
  `ubuntu-latest` runner has that the code shells out to: lsof (port-conflict detection),
  python3 (`scan-public`), ps, ss.
- dbus, dbus-user-session, gnome-keyring and libsecret-tools, for the Secret Service.
- PostgreSQL 17 in place of CI's `postgres:17` service: role `cerberus`, database
  `cerberus_test`, trust auth on loopback only.

## Safety

Nothing from the host is mounted into the container. The source goes in by `docker cp` of a
git bundle and a tar of the working tree; caches live in Docker named volumes. Every
Cerberus test, build and binary runs inside the container, under scratch directories in the
operator's own home inside the container. Do not add bind mounts of a host home or a live
`~/.cerberus` to these scripts.

## Use

```sh
test/lab/up.sh                 # build the image, start the container, wait for systemd
test/lab/exec.sh               # login shell as operator (systemctl --user works)
test/lab/exec.sh go version    # one command as operator
test/lab/exec.sh --root ...    # as root
test/lab/test.sh               # copy the source in and run every CI gate
test/lab/test.sh race lint     # only some gates
LAB_LOG=/some/file test/lab/test.sh   # also keep the full log on the host
test/lab/down.sh               # remove the container (--purge: also caches and image)
```

`up.sh` runs the container `--privileged --cgroupns=private` with tmpfs `/run`, which is
what systemd needs on Docker Desktop's cgroup v2.

### Gates (`test.sh`)

Mirrors the `test` job of `ci.yml`, in order; every gate runs even if an earlier one fails,
and a summary closes the log.

| gate      | command |
|-----------|---------|
| `web`     | `npm ci`, `typecheck`, `lint`, `test`, `build` in `web/` |
| `fmt`     | `test -z "$(gofmt -l .)"` |
| `tidy`    | `go mod tidy -diff` |
| `vet`     | `go build ./...` and `go vet ./...` |
| `sqllint` | `gostore-lint ./...` (libs core/store) |
| `pins`    | `substrate pins check --app .` |
| `race`    | `go test -race -count=1 -timeout=15m ./...` with HOME, XDG_*, TMPDIR and CERBERUS_DATA_DIR in a scratch dir, and the Postgres DSN |
| `rohome`  | the suite with HOME a read-only empty dir, which must stay empty |
| `lint`    | `golangci-lint run --new-from-merge-base=<base>` (base: `LAB_BASE_REF`, default `origin/substrate-port`) |
| `scan`    | `substrate scan-public --tree` |
| `lintall` | not in CI and not run by default: `golangci-lint run` over the whole tree |

Every gate runs with HOME, XDG_*, TMPDIR and `CERBERUS_DATA_DIR` in a scratch dir under
`/tmp/lab.XXXX` (short, because tests bind unix sockets there and a socket path is limited
to 108 bytes); `rohome` instead uses its read-only HOME as CI does. Differences from CI:
GOPATH, GOMODCACHE, GOCACHE and the npm cache point at the persistent cache volumes rather
than following the scratch HOME, so reruns do not refetch. The copied source of each run is
kept under `~/lab-run/<UTC timestamp>/` in the operator's home in the container.

### Fidelity and guard checks

```sh
test/lab/exec.sh --root /usr/local/lib/cerberus-lab/fidelity.sh
test/lab/exec.sh /usr/local/lib/cerberus-lab/home-guard-probe.sh   # after a test.sh run
```

`fidelity.sh` checks the user manager, starts and stops a throwaway user unit, reads
`/proc/self/cgroup` from inside it, and round-trips a secret through gnome-keyring with
`secret-tool`. `home-guard-probe.sh` shows the HOME-isolation guard (`internal/testhome`,
`internal/hygiene`) redirecting a test's `~/.cerberus` write into its scratch home and
refusing a test package that does not use it.
