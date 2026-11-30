#!/usr/bin/env bash
# The rehearsal, inside the lab container, as operator. run.sh (on the host) copies the harness
# and a source bundle in and calls this; see run.sh for what each phase does.
#
#   main.sh [phase...]     default: every phase in order
#
# Phases: build demo steps cd rollback-de forward-f rollback-f report
set -uo pipefail
here="$(cd "$(dirname "$0")" && pwd)"
export RH_HARNESS="${RH_HARNESS:-$(dirname "$here")}"
# shellcheck source=lib.sh
. "$here/lib.sh"
# shellcheck source=build.sh
. "$here/build.sh"
# shellcheck source=demo.sh
. "$here/demo.sh"
# shellcheck source=steps.sh
. "$here/steps.sh"
# shellcheck source=phase_d.sh
. "$here/phase_d.sh"
# shellcheck source=rollback.sh
. "$here/rollback.sh"
# shellcheck source=report.sh
. "$here/report.sh"

phases=("$@")
[ ${#phases[@]} -gt 0 ] || phases=(build demo steps cd rollback-de forward-f rollback-f report)

stopped=""
for ph in "${phases[@]}"; do
  if [ -n "$stopped" ] && [ "$ph" != report ]; then
    rec "$ph" "-" skipped "not run: phase $stopped stopped at a step the rest depends on"
    continue
  fi
  case $ph in
    build)
      reset_demo
      step build sources "build OLD from main and NEW from the port, plus the generator and plugins" build_all || exit 1
      ;;
    demo)
      step demo install "install OLD as the operator's systemd user daemon" demo_install_old || exit 1
      step demo descriptors "write and register 30 descriptors (27 os_service, 8 native, 7 dev_session, handles)" demo_descriptors
      step demo apply "apply the os_services and dev sessions; pause two sessions" demo_apply
      step demo policy "apply and enforce the operator's policy from a terminal" demo_policy
      step demo approvals "gated staging operations: agent asks, person approves or denies, agent retries" demo_approvals
      step demo hosts "hosts.yaml with an outpost token file, host edits (history)" demo_hosts
      step demo plugins "two managed plugins installed from a terminal; a keyring secret" demo_plugins
      step demo reads "client reads that audit (hosts, portfolio)" demo_reads
      step demo hostdata "host monitor history, receipts (old writers)" demo_hostdata
      step demo debris "test debris: two pause markers, empty plugin dirs" demo_debris
      step demo summary "demo inventory; old's audit verify" demo_summary
      ;;
    steps) run_steps ;;
    steps-inner) NEWBIN="$RH_BIN/cerberus-new"; steps_inner ;;
    cd) run_phase_cd || stopped=cd ;;
    rollback-de) run_rollback_de || stopped=rollback-de ;;
    forward-f) run_forward_f || stopped=forward-f ;;
    rollback-f) run_rollback_f || stopped=rollback-f ;;
    report) write_report ;;
    *) echo "unknown phase $ph" >&2; exit 2 ;;
  esac
done
