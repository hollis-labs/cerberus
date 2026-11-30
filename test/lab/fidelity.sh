#!/usr/bin/env bash
# Fidelity checks for the lab (run as root inside the container; fidelity-run via
# `test/lab/exec.sh --root /usr/local/lib/cerberus-lab/fidelity.sh`). Each check prints
# PASS or FAIL; the exit status is the number of failures.
set -uo pipefail
user=operator
uid="$(id -u "$user")"
rt="/run/user/$uid"
fails=0
as_op() { runuser -u "$user" -- env HOME="/home/$user" XDG_RUNTIME_DIR="$rt" DBUS_SESSION_BUS_ADDRESS="unix:path=$rt/bus" "$@"; }
check() { if [ "$1" -eq 0 ]; then echo "PASS: $2"; else echo "FAIL: $2"; fails=$((fails+1)); fi; }

echo "== PID 1: $(cat /proc/1/comm); system: $(systemctl is-system-running); cgroup fs: $(stat -fc %T /sys/fs/cgroup)"
echo "== linger: $(loginctl show-user "$user" -p Linger 2>/dev/null)"

echo; echo "== 1. systemctl --user status (as $user)"
as_op systemctl --user status --no-pager | head -15
state="$(as_op systemctl --user is-system-running 2>&1)"
[ "$state" = running ] || [ "$state" = degraded ]; check $? "user manager reachable (state: $state)"

echo; echo "== 2. throwaway user unit starts and stops"
unitdir="/home/$user/.config/systemd/user"
runuser -u "$user" -- mkdir -p "$unitdir"
cat > "$unitdir/lab-probe.service" <<'EOF'
[Unit]
Description=Cerberus lab fidelity probe
[Service]
ExecStart=/bin/sh -c 'cat /proc/self/cgroup > "$XDG_RUNTIME_DIR/lab-probe.cgroup"; exec sleep infinity'
EOF
chown "$user:$user" "$unitdir/lab-probe.service"
as_op systemctl --user daemon-reload
as_op systemctl --user start lab-probe.service
sleep 1
st="$(as_op systemctl --user is-active lab-probe.service)"
[ "$st" = active ]; check $? "lab-probe.service started (is-active: $st)"
as_op systemctl --user status lab-probe.service --no-pager | head -8

echo; echo "== 3. /proc/self/cgroup from inside the user unit"
cg="$(cat "$rt/lab-probe.cgroup" 2>/dev/null)"
echo "   $cg"
echo "   ControlGroup property: $(as_op systemctl --user show -p ControlGroup --value lab-probe.service)"
case "$cg" in *"/user@$uid.service/"*"lab-probe.service"*) true ;; *) false ;; esac
check $? "unit runs in its own cgroup under user@$uid.service"

as_op systemctl --user stop lab-probe.service
st="$(as_op systemctl --user is-active lab-probe.service)"
[ "$st" = inactive ]; check $? "lab-probe.service stopped (is-active: $st)"
rm -f "$unitdir/lab-probe.service" "$rt/lab-probe.cgroup"
as_op systemctl --user daemon-reload

echo; echo "== 4. Secret Service round trip (gnome-keyring + secret-tool) in a scratch HOME"
kh="$(runuser -u "$user" -- mktemp -d)"
out="$(runuser -u "$user" -- env -u DBUS_SESSION_BUS_ADDRESS HOME="$kh" XDG_RUNTIME_DIR="$rt" \
  dbus-run-session -- sh -c '
    echo -n pw | gnome-keyring-daemon --unlock --components=secrets >/dev/null
    echo -n lab-secret-value | secret-tool store --label="cerberus lab probe" service cerberus-lab account probe
    secret-tool lookup service cerberus-lab account probe' 2>&1)"
echo "   lookup returned: $out"
[ "$out" = lab-secret-value ]; check $? "secret stored and looked up"
rm -rf "$kh"

echo; echo "== fidelity: $fails failure(s)"
exit "$fails"
