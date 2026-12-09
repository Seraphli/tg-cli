#!/bin/bash
set -euo pipefail
SCRIPT_DIR="$(cd "$(dirname "$0")" && pwd)"
source "${SCRIPT_DIR}/codex_common.sh"

echo ""
echo "--- Codex bot notification test ---"

ensure_infrastructure

codex_context_start() {
  start_codex "$1" false config
  local session
  session=$(curl -fsS "http://127.0.0.1:$TEST_PORT/session/list" | jq -er --arg pane "$E2E_PANE" '
    .sessions[] | select(.target == $pane) | [.id, .transcript_path] | @tsv') || fail 'Codex session is missing'
  read -r CODEX_CONTEXT_ID CODEX_ROLLOUT <<< "$session"
  [[ "$CODEX_ROLLOUT" == "$CODEX_HOME/sessions/"*"$CODEX_CONTEXT_ID.jsonl" ]] || fail 'Codex rollout is outside the test profile'
  context_route "$CODEX_CONTEXT_ID" "$1"
}

codex_context_native_usage() {
  jq -ces --arg id "$CODEX_CONTEXT_ID" --arg reply "$1" \
    --arg provider "$CODEX_CONTEXT_PROVIDER" --arg model "$CODEX_MODEL" '
    select(.[0] | .type == "session_meta" and .payload.id == $id and
      .payload.model_provider == $provider) |
    .[(map(.type) | rindex("turn_context")):] |
    select(.[0].payload.model == $model and any(.[]; .type == "event_msg" and
      .payload.type == "task_complete" and (.payload.last_agent_message // "" | contains($reply)))) |
    map(select(.type == "event_msg" and .payload.type == "token_count" and .payload.info != null)) | last |
    select(.payload.info.last_token_usage.total_tokens > 0 and .payload.info.model_context_window > 0)' "$CODEX_ROLLOUT"
}

codex_context_reply() {
  local reply="$1" mark deadline used window cumulative percentage
  local native="$CONTEXT_EVIDENCE/$reply-native.json"
  mark=$(wc -l < "$LOG_FILE")
  inject_prompt "Reply with exactly $reply. Do not use any tools."
  deadline=$((SECONDS + 35))
  until codex_context_native_usage "$reply" > "$native" 2>/dev/null &&
    e2e_tg_receipts_since "$mark" | jq -es --arg reply "$reply" --argjson topic "$CONTEXT_TOPIC" '
      any(.[]; .http == 200 and .ok and .result.message_thread_id == $topic and
        (.request.rich_message.html // "" | contains($reply)))' >/dev/null; do
    (( SECONDS < deadline )) || fail "Codex reply $reply is missing native usage or a Telegram receipt"
    sleep 1
  done
  read -r used window cumulative < <(jq -r '.payload.info |
    [.last_token_usage.total_tokens, .model_context_window, (.total_token_usage.total_tokens // 0)] | @tsv' "$native")
  percentage=$((used * 100 / window))
  (( cumulative > used && cumulative * 100 / window != percentage )) ||
    fail 'Codex warmup must make the cumulative and latest request percentages distinct'
  context_verify "$mark" "$E2E_SESSION" "$reply" "$percentage" "$used" "$window"
}

if [ "${E2E_CONTEXT_CHECK:-}" = 1 ]; then
  source "${SCRIPT_DIR}/../common/context_usage.sh"
  [[ -n "${CODEX_BASE_URL:-}" && -n "${CODEX_API_KEY:-}" && -n "${CODEX_MODEL:-}" ]] ||
    fail 'Set CODEX_BASE_URL, CODEX_API_KEY, and CODEX_MODEL for the Codex context check'
  export CODEX_HOME
  CODEX_HOME=$(mktemp -d "$TEST_CONFIG_DIR/codex-context.XXXXXX")
  cp "$TEST_CONFIG_DIR/codex-home/hooks.json" "$CODEX_HOME/hooks.json"
  CODEX_CONTEXT_PROVIDER=e2e_responses
  codex_context_url=$(jq -n --arg url "$CODEX_BASE_URL" '$url')
  codex_context_model=$(jq -n --arg model "$CODEX_MODEL" '$model')
  cat > "$CODEX_HOME/config.toml" <<EOF
model = $codex_context_model
model_provider = "$CODEX_CONTEXT_PROVIDER"
model_context_window = 65536

[model_providers.$CODEX_CONTEXT_PROVIDER]
name = "E2E Responses"
base_url = $codex_context_url
env_key = "CODEX_API_KEY"
wire_api = "responses"
EOF
  trap 'rc=$?; context_close || true; _codex_phase_cleanup "$rc"' EXIT

  codex_context_start e2e-codex-ctx
  codex_context_reply CODEX_CONTEXT_LATEST_REQUEST
  compact_mark=$(wc -l < "$LOG_FILE")
  compact_before=$(jq -sc '[.[] | select(.type == "compacted")] | length' "$CODEX_ROLLOUT")
  context_start_compaction
  context_wait_compaction_notice "$compact_mark"
  wait_for_idle "$TIMEOUT" "$E2E_PANE"
  pane_log "After native /compact"
  jq -es --argjson before "$compact_before" '
    [.[] | select(.type == "compacted")] | length == $before + 1' "$CODEX_ROLLOUT" >/dev/null ||
    fail 'Codex did not record one native compaction'
  codex_context_reply CODEX_CONTEXT_AFTER_COMPACTION
  context_assert_compaction "$compact_mark" "$E2E_SESSION" 1
  exit 0
fi

LOG_BEFORE=$(wc -l < "$LOG_FILE")
start_codex "e2e-codex-1"

# Check SessionStart notification fired during startup
LOG_AFTER_START=$(wc -l < "$LOG_FILE")
if [ "$LOG_AFTER_START" -gt "$LOG_BEFORE" ]; then
  if tail -n +"$((LOG_BEFORE + 1))" "$LOG_FILE" | grep "SessionStart" > /dev/null 2>&1; then
    pass "Codex SessionStart hook triggered and logged"
  else
    fail "Codex SessionStart hook not found in bot log"
  fi
else
  fail "No new log entries after Codex start"
fi

# Wait for Codex to be fully idle before injecting
echo "Waiting for Codex to be idle..."
wait_for_idle

# Inject a simple prompt and wait for Stop notification
LOG_BEFORE_HELLO=$(wc -l < "$LOG_FILE")
pane_log "[codex/bot_hook] BEFORE 'say hello' prompt"
inject_prompt "Reply with exactly one word: hello"
echo "Command sent, waiting for Stop hook to trigger..."

ELAPSED=0
FOUND=false
while [ $ELAPSED -lt $TIMEOUT ]; do
  LOG_NOW=$(wc -l < "$LOG_FILE")
  if [ "$LOG_NOW" -gt "$LOG_BEFORE_HELLO" ]; then
    if tail -n +"$((LOG_BEFORE_HELLO + 1))" "$LOG_FILE" | grep "Notification sent" > /dev/null 2>&1; then
      FOUND=true
      break
    fi
  fi
  sleep 2
  ELAPSED=$((ELAPSED + 2))
  echo "  Waiting... ${ELAPSED}s / ${TIMEOUT}s"
done

pane_log "[codex/bot_hook] AFTER hook triggered"

if [ "$FOUND" = true ]; then
  pass "Codex TG notification sent (hook -> bot -> TG)"
else
  fail "Codex TG notification not received within ${TIMEOUT}s"
fi

# Verify hook HTTP POST received by bot
NEW_LOGS=$(tail -n +"$((LOG_BEFORE_HELLO + 1))" "$LOG_FILE")
if echo "$NEW_LOGS" | grep "Raw hook payload" > /dev/null 2>&1; then
  pass "Codex hook HTTP POST received by bot"
else
  fail "Codex hook HTTP POST not found in bot log"
fi

# Verify backend=codex is recorded in session (JSON format in raw payload)
if tail -n +"$((LOG_BEFORE + 1))" "$LOG_FILE" | grep '"backend":"codex"\|backend.*codex' > /dev/null 2>&1; then
  pass "Session registered with backend=codex"
else
  fail "Session backend=codex not found in bot log"
fi
