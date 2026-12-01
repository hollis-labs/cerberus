# report.json and summary.md from steps.jsonl and metrics.jsonl.
# shellcheck shell=bash

write_report() {
  local r="$RH_OUT/report.json" m="$RH_OUT/summary.md"
  jq -s '.' "$STEPS" > "$RH_OUT/.steps.json" 2>/dev/null || echo '[]' > "$RH_OUT/.steps.json"
  jq -s 'map({(.key): .value}) | add // {}' "$METRICS" > "$RH_OUT/.metrics.json" 2>/dev/null || echo '{}' > "$RH_OUT/.metrics.json"
  jq -n --slurpfile s "$RH_OUT/.steps.json" --slurpfile mt "$RH_OUT/.metrics.json" --arg at "$(now)" '
    {generated_at: $at, metrics: $mt[0],
     totals: {steps: ($s[0]|length), pass: ([$s[0][]|select(.status=="pass")]|length), fail: ([$s[0][]|select(.status!="pass")]|length)},
     steps: $s[0]}' > "$r"
  {
    echo "# Slice 10c migration rehearsal"
    echo
    echo "Generated $(now). OLD $(jq -r '.metrics["build.legacy_sha"] // "?"' "$r" | cut -c1-12), NEW $(jq -r '.metrics["build.new_sha"] // "?"' "$r" | cut -c1-12)."
    echo
    echo "Steps: $(jq -r '.totals.pass' "$r") pass, $(jq -r '.totals.fail' "$r") fail."
    echo
    echo "| phase | step | result | detail |"
    echo "|---|---|---|---|"
    jq -r '.steps[] | "| \(.phase) | \(.step) | \(.status) | \(.detail | gsub("\\|"; "/")) |"' "$r"
    echo
    echo "## First error lines of failed steps"
    echo
    jq -r '.steps[] | select(.status != "pass") | "### \(.phase) \(.step)\n\n```\n\(.first_error)\n```\n"' "$r"
    echo "## Runbook gaps the run worked around"
    echo
    grep -a -h 'RUNBOOK-GAP' "$RH_LOGS"/*.log 2>/dev/null | sort -u | sed 's/^/- /' || true
    echo
    echo "## Metrics"
    echo
    jq -r '.metrics | to_entries[] | "- \(.key): \(.value)"' "$r"
    [ -f "$RH_OUT/demo-inventory.txt" ] && { echo; echo "## Demo inventory"; echo; echo '```'; cat "$RH_OUT/demo-inventory.txt"; echo '```'; }
    [ -f "$RH_OUT/live-manifest-compare.txt" ] && { echo; echo "## Live roots, before and after steps 1-7"; echo; echo '```'; tail -n 30 "$RH_OUT/live-manifest-compare.txt"; echo '```'; }
  } > "$m"
  rm -f "$RH_OUT/.steps.json" "$RH_OUT/.metrics.json"
  cat "$m"
}
