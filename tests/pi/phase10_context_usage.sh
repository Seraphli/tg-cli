#!/bin/bash
set -euo pipefail
SCRIPT_DIR="$(cd "$(dirname "$0")" && pwd)"
source "${SCRIPT_DIR}/pi_common.sh"

echo "--- Pi native context and configured compaction reserve ---"
ensure_infrastructure
if [ "${E2E_CONTEXT_CHECK:-}" = 1 ]; then
  source "${SCRIPT_DIR}/../common/context_usage.sh"
  # Retain a short tail so the native compactor can summarize the existing warmup turn.
  mkdir -p "$CC_WORKDIR/.pi" "$PI_CODING_AGENT_DIR"
  printf '{"compaction":{"keepRecentTokens":32}}\n' > "$CC_WORKDIR/.pi/settings.json"
  jq -n --arg path "$CC_WORKDIR" '{($path):true}' > "$PI_CODING_AGENT_DIR/trust.json"
  pushd "$CC_WORKDIR" >/dev/null
  start_pi "e2e-pi-10"
  popd >/dev/null
else
  start_pi "e2e-pi-10"
fi

SESSION=$(curl -fsS "http://127.0.0.1:$TEST_PORT/session/list" |
  jq -er --arg pane "$E2E_PANE" '.sessions[] | select(.target == $pane) | [.id, .transcript_path] | @tsv')
read -r SESSION_ID PI_TRANSCRIPT <<< "$SESSION"
CTX_FILE="${TMPDIR:-/tmp}/tg-cli/context/$SESSION_ID.json"
RESERVE=$(jq -er '.compaction.reserveTokens' "$PI_CODING_AGENT_DIR/settings.json")
WINDOW=$(jq -er --arg provider "$PI_E2E_PROVIDER" --arg model "$PI_E2E_MODEL" '
  .providers[$provider].models[] | select(.id == $model) | .contextWindow' "$PI_CODING_AGENT_DIR/models.json")

pi_usage() {
  jq -er --argjson reserve "$RESERVE" --argjson window "$WINDOW" '
    select(.backend == "pi" and .reserve_tokens == $reserve and .context_window == $window and
      .context_tokens >= 0 and .context_tokens <= ($window - $reserve)) |
    ($window - $reserve) as $total |
    [(.context_tokens * 100 / $total | floor), .context_tokens, $total] | @tsv' "$1"
}

if [ "${E2E_CONTEXT_CHECK:-}" != 1 ]; then
  LOG_BEFORE=$(wc -l < "$LOG_FILE")
  inject_prompt 'Write exactly three short sentences about the color blue. Do not use any tools.'
  wait_for_idle "$TIMEOUT" "$E2E_PANE"
  read -r pct used total < <(pi_usage "$CTX_FILE")
  curl -fsSG --data-urlencode "session_id=$SESSION_ID" --data-urlencode 'name=e2e-pi-ctx' \
    "http://127.0.0.1:$TEST_PORT/session/name" >/dev/null
  ./tg-cli --config-dir "$TEST_CONFIG_DIR" session log --name e2e-pi-ctx --port "$TEST_PORT" --lines 5 --format json |
    python3 -c 'import json, sys
p, u, t = map(int, sys.argv[1:])
d = json.load(sys.stdin)
assert (d["context_pct"], d["context_used"], d["context_total"]) == (p, f"{u / 1000:.1f}k", f"{t / 1000:.1f}k"), d' "$pct" "$used" "$total"
  grep -Fq '📊 Context:' <<< "$(tail -n "+$((LOG_BEFORE + 1))" "$LOG_FILE")" || fail 'No Pi context notification'
  pass "Pi session log uses the configured compaction reserve"
  exit 0
fi

trap 'rc=$?; context_close || true; (exit "$rc") && _pi_phase_cleanup || _pi_phase_cleanup' EXIT
context_route "$SESSION_ID" e2e-pi-ctx
for marker in PI_CONTEXT_BEFORE PI_CONTEXT_AFTER; do
  mark=$(wc -l < "$LOG_FILE")
  prompt="Reply with exactly $marker. Do not use any tools."
  if [ "$marker" = PI_CONTEXT_BEFORE ]; then
    # Give the real compactor enough recent text to leave a prior turn to summarize.
    prompt+=" For the conversation history: the meeting is on Friday, the draft is in the blue folder, and the next review covers the introduction and its examples."
  fi
  inject_prompt "$prompt"
  wait_for_idle "$TIMEOUT" "$E2E_PANE"
  snapshot="$CONTEXT_EVIDENCE/$marker-native.json"
  cp "$CTX_FILE" "$snapshot"
  values=$(pi_usage "$snapshot") || fail "Pi context file differs from native settings after $marker"
  read -r pct used total <<< "$values"
  context_verify "$mark" e2e-pi-ctx "$marker" "$pct" "$used" "$total"
  if [ "$marker" = PI_CONTEXT_BEFORE ]; then
    compact_mark=$(wc -l < "$LOG_FILE")
    context_start_compaction
    deadline=$((SECONDS + 50))
    until jq -ecs '[.[] | select(.type == "compaction" and .tokensBefore > 0 and (.summary | length > 0))] |
      select(length == 1) | first' "$PI_TRANSCRIPT" > "$CONTEXT_EVIDENCE/pi-compaction.json"; do
      (( SECONDS < deadline )) || fail 'Pi did not record native /compact'
      sleep 1
    done
    touch "$CONTEXT_EVIDENCE/pi-compaction.json"
    context_wait_compaction_notice "$compact_mark"
    wait_for_idle "$TIMEOUT" "$E2E_PANE"
    pane_log "After native /compact"
  else
    [[ "$CTX_FILE" -nt "$CONTEXT_EVIDENCE/pi-compaction.json" ]] || fail 'Pi did not refresh usage after /compact'
    context_assert_compaction "$compact_mark" e2e-pi-ctx 1
  fi
done
