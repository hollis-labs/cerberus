# Build OLD (main) and NEW (the port) from the bundle run.sh copied in, plus the generator and the
# demo plugins (on a scratch checkout of main, never the one OLD is built from).
# shellcheck shell=bash

build_all() {
  set -e
  export GOFLAGS=-p=2
  local bundle="$RH_ROOT/in/src.bundle"
  mkdir -p "$RH_SRC" "$RH_BIN"
  for d in legacy new; do
    rm -rf "${RH_SRC:?}/$d"
    git init -q "$RH_SRC/$d"
    git -C "$RH_SRC/$d" fetch -q "$bundle" "refs/rehearsal/*:refs/rehearsal/*"
  done
  git -C "$RH_SRC/legacy" checkout -q --detach refs/rehearsal/legacy
  git -C "$RH_SRC/new" checkout -q --detach refs/rehearsal/new
  local lsha nsha
  lsha="$(git -C "$RH_SRC/legacy" rev-parse HEAD)"
  nsha="$(git -C "$RH_SRC/new" rev-parse HEAD)"
  echo "legacy $lsha"; echo "new $nsha"
  metric build.legacy_sha "$lsha"
  metric build.new_sha "$nsha"
  (cd "$RH_SRC/legacy" && go build -ldflags "-X main.version=rehearsal -X main.commit=${lsha:0:7}" -o "$RH_BIN/cerberus-legacy" ./cmd/cerberus)
  (cd "$RH_SRC/new" && go build -o "$RH_BIN/cerberus-new" ./cmd/cerberus)
  # The generator and the plugins, on a scratch worktree of main.
  rm -rf "$RH_SRC/legacy-gen"
  git -C "$RH_SRC/legacy" worktree prune
  git -C "$RH_SRC/legacy" worktree add -q --detach "$RH_SRC/legacy-gen" HEAD
  cp "$RH_HARNESS/fixtures/gen/audit_clock.go.txt" "$RH_SRC/legacy-gen/internal/audit/zz_rehearsal_clock.go"
  mkdir -p "$RH_SRC/legacy-gen/cmd/rh-gen" "$RH_SRC/legacy-gen/cmd/rh-fakeplugin"
  cp "$RH_HARNESS/fixtures/gen/main.go.txt" "$RH_SRC/legacy-gen/cmd/rh-gen/main.go"
  cp "$RH_HARNESS/fixtures/fakeplugin/main.go.txt" "$RH_SRC/legacy-gen/cmd/rh-fakeplugin/main.go"
  (cd "$RH_SRC/legacy-gen" && go build -o "$RH_BIN/rh-gen" ./cmd/rh-gen)
  for id in boxwatch tidepool; do
    (cd "$RH_SRC/legacy-gen" && go build -ldflags "-X main.pluginID=$id" -o "$RH_BIN/plugin-$id" ./cmd/rh-fakeplugin)
  done
  local p
  p="$(sha256sum "$RH_BIN/cerberus-legacy" | cut -c1-12)"
  echo "$LIVE_HOME/.local/libexec/cerberus-legacy/$p/cerberus" > "$RH_ROOT/legacy.path"
  LEGACY="$(cat "$RH_ROOT/legacy.path")"
  metric build.legacy_sha256 "$(sha256sum "$RH_BIN/cerberus-legacy" | cut -d' ' -f1)"
  metric build.new_sha256 "$(sha256sum "$RH_BIN/cerberus-new" | cut -d' ' -f1)"
  ls -la "$RH_BIN"
}

# reset_demo: remove everything a previous run left in the operator's account: units, the old
# trees, new's data and config, the demo's apps and plugins, the keyring items, the binaries.
reset_demo() {
  local u
  for u in $(live systemctl --user list-units --all --type=service --no-legend --plain 2>/dev/null | awk '{print $1}' |
    grep -E '^(com\.hollis-labs\.cerberus|rh-native-|cerberus-console)'); do
    live systemctl --user disable --now "$u" >/dev/null 2>&1 || live systemctl --user stop "$u" >/dev/null 2>&1 || true
  done
  pkill -u operator -f 'cerberus-(legacy|new)|libexec/cerberus|/bin/sleep infinity' 2>/dev/null || true
  rm -rf "$LIVE_HOME/.config/systemd/user/"com.hollis-labs.cerberus* "$LIVE_HOME/.config/systemd/user/"rh-native-* \
    "$LIVE_HOME/.config/systemd/user/$CONSOLE_UNIT" "$LIVE_HOME/.config/systemd/user/"*.wants/com.hollis-labs.cerberus* \
    "$LIVE_HOME/.config/systemd/user/"*.wants/rh-native-* "$LIVE_HOME/.config/systemd/user/"*.wants/"$CONSOLE_UNIT"
  live systemctl --user daemon-reload || true
  live systemctl --user reset-failed || true
  # import-standby leaves its sidecar read-only (files 0400, directories 0500) by design, in $DATA
  # and in the data directories a run moved under $RH_WORK: make them removable first.
  chmod -R u+w "$RH_WORK" "$DATA" "$LIVE_HOME/.local/share/cerberus-substrate"* 2>/dev/null || true
  rm -rf "$OLD_TREE" "$OLD_XDG" "$DATA" "$LIVE_HOME/.config/cerberus" "$LIVE_HOME/apps" "$LIVE_HOME/plugins-src" \
    "$LIVE_HOME/.local/libexec/cerberus-legacy" "$NEW_LINK_DIR" "$CLI_ON_PATH" "$LIVE_HOME/.local/state/cerberus" \
    "$LIVE_HOME/.local/share/keyrings" "$LIVE_HOME/.local/share/cerberus-substrate"*
  pkill -u operator -x gnome-keyring-d 2>/dev/null || true
  rm -rf "${RH_WORK:?}"/* "${RH_OUT:?}"/*
  mkdir -p "$RH_LOGS"
}
