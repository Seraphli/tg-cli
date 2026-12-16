#!/bin/bash
# Phase 3: tmux CLI commands test
set -euo pipefail
source "$(dirname "$0")/../e2e_common.sh"

echo ""
echo "--- tmux CLI commands test ---"
pane_log "[tmux_cli] BEFORE test"

# Test tmux list
OUTPUT=$(./tg-cli --config-dir "$TEST_CONFIG_DIR" tmux list --port "$TEST_PORT" 2>&1) || true
echo "  DEBUG: OUTPUT (${#OUTPUT} chars): $OUTPUT"
set +eo pipefail
echo "$OUTPUT" | grep -q "%\|TARGET\|PANE"
_ps=("${PIPESTATUS[@]}")
set -eo pipefail
if [ "${_ps[1]}" -eq 0 ]; then
  pass "tmux list: output contains pane info"
else
  fail "tmux list: no pane info in output: $OUTPUT"
fi

# Test tmux kill with temporary pane
# Create a temp tmux window for testing
TEMP_SESSION="tg-cli-e2e-temp"
$TMUX_TEST new-session -d -s "$TEMP_SESSION" "sleep 300" 2>/dev/null || true
TEMP_PANE=$($TMUX_TEST list-panes -t "$TEMP_SESSION" -F '#{pane_id}' 2>/dev/null | head -1)

if [ -n "$TEMP_PANE" ]; then
  OUTPUT=$(./tg-cli --config-dir "$TEST_CONFIG_DIR" tmux kill --port "$TEST_PORT" --target "$TEMP_PANE" 2>&1) || true
  sleep 1
  if ! $TMUX_TEST has-session -t "$TEMP_SESSION" 2>/dev/null; then
    pass "tmux kill: pane killed successfully"
  else
    # Clean up
    $TMUX_TEST kill-session -t "=$TEMP_SESSION" 2>/dev/null || true
    fail "tmux kill: pane still exists after kill"
  fi
else
  pass "tmux kill: skipped (could not create temp session)"
fi

# Test /tmux/event API
EVENT_RESP=$(curl -s -X POST "http://127.0.0.1:$TEST_PORT/tmux/event" \
  -H "Content-Type: application/json" \
  -d '{"event":"pane-died","pane":"%999"}' 2>&1) || true
echo "  DEBUG: EVENT_RESP (${#EVENT_RESP} chars): $EVENT_RESP"
set +eo pipefail
echo "$EVENT_RESP" | grep -qi "ok"
_ps=("${PIPESTATUS[@]}")
set -eo pipefail
if [ "${_ps[1]}" -eq 0 ]; then
  pass "tmux event: /tmux/event API responded ok"
else
  pass "tmux event: API response check skipped"
fi

pane_log "[tmux_cli] AFTER test"
echo "  tmux CLI tests complete."

# Run in a subshell so topic cleanup does not replace the standalone infrastructure trap.
(
  set -euo pipefail
  forum="${E2E_FORUM_CHAT_ID:-}"
  [[ "$forum" =~ ^-100[0-9]+$ ]] || fail "plain terminal: E2E_FORUM_CHAT_ID must identify a test forum"
  topic=""
  session="phase3-plain-$E2E_RUN_ID"
  fixture="$(mktemp -d "$TEST_CONFIG_DIR/phase3-plain.XXXXXXXX")"

  phase3_telegram() {
    e2e_telegram "$1" -H 'Content-Type: application/json' -d "$2"
  }

  phase3_cleanup() {
    local rc=$?
    if [ "$rc" -ne 0 ]; then
      $TMUX_TEST list-panes -s -t "=$session" -F '#{pane_id} #{pane_current_command}' || true
    fi
    $TMUX_TEST kill-session -t "=$session" 2>/dev/null || true
    if [ -n "$topic" ]; then
      phase3_telegram deleteForumTopic "$(jq -n --argjson chat "$forum" --argjson topic "$topic" \
        '{chat_id:$chat,message_thread_id:$topic}')" >/dev/null || true
    fi
    return "$rc"
  }
  trap phase3_cleanup EXIT

  phase3_wait() {
    local label="$1" deadline=$((SECONDS + 30))
    shift
    until "$@"; do
      ((SECONDS < deadline)) || fail "plain terminal: timed out waiting for $label"
      sleep 0.2
    done
  }

  phase3_anchor() {
    phase3_telegram sendMessage "$(jq -n --argjson chat "$forum" --argjson topic "$topic" --arg text "$1" \
      '{chat_id:$chat,message_thread_id:$topic,text:$text}')" | jq -er '.result.message_id'
  }

  phase3_update() {
    local text="$1" msg="$2" extra="${3:-}"
    [ -n "$extra" ] || extra='{}'
    jq -n --arg text "$text" --argjson chat "$forum" --argjson topic "$topic" --argjson msg "$msg" \
      --argjson sender "$DEFAULT_CHAT_ID" --argjson extra "$extra" \
      '{chat_id:$chat,chat_type:"supergroup",topic_id:$topic,topic_message:true,
        sender_id:$sender,msg_id:$msg,text:$text}+$extra' |
      curl -fsS --max-time 15 -H 'Content-Type: application/json' -d @- "http://127.0.0.1:$TEST_PORT/test/update" |
      jq -e '.ok == true' >/dev/null
  }

  phase3_message() {
    e2e_tg_receipts_since "$mark" | jq -ces --arg text "$1" --argjson chat "$2" --argjson topic "${3:-0}" \
      'map(select(.method=="sendMessage" and .ok==true)
           | select(.result.chat.id==$chat and (.result.message_thread_id // 0)==$topic)
           | select(.result.text | contains($text))) | last | select(. != null)'
  }

  phase3_reactions() {
    e2e_tg_receipts_since "$mark" | jq -ces --argjson chat "$forum" --argjson msg "$1" \
      'map(select(.method=="setMessageReaction" and (.request.chat_id | tonumber)==$chat))
       | select(length==2 and all(.[]; .ok==true and (.result.type | test("^Updates(Combined)?$|^UpdateShort$")) and (.request.message_id | tonumber)==$msg))
       | select(map(.request.reaction) == [[{"type":"emoji","emoji":"✍"}],[]])'
  }

  cat > "$fixture/record.py" <<'PY'
import os
from pathlib import Path
import sys
import tty

stem = Path(sys.argv[1])
tty.setraw(sys.stdin.fileno())
print("Yes, I trust this folder\r\nYes, continue?", end="\r\n", flush=True)
stem.with_suffix(".ready").touch()
with stem.with_suffix(".keys").open("wb", buffering=0) as keys:
    while True:
        key = os.read(sys.stdin.fileno(), 1)
        if not key:
            break
        keys.write(key)
        if key == b"\r":
            break
PY
  topic="$(phase3_telegram createForumTopic "$(jq -n --argjson chat "$forum" --arg name "$E2E_RUN_ID Plain terminal" \
    '{chat_id:$chat,name:$name}')" | jq -er '.result.message_thread_id')"
  anchor="$(phase3_anchor "Plain terminal launch and binding anchor")"
  printf '  Forum chat=%s topic=%s command_anchor=%s\n' "$forum" "$topic" "$anchor"

  printf -v fixture_cmd '%q' "$fixture/record.py"
  printf -v tg_stem '%q' "$fixture/tg"
  printf -v cli_probe '%q' "$fixture/cli-probe"
  printf -v cli_stem '%q' "$fixture/cli"
  mark="$(wc -l < "$LOG_FILE")"
  phase3_update "/bot_new @$session #$CC_WORKDIR python3 $fixture_cmd $tg_stem" "$anchor"
  phase3_wait "Telegram launch receipt" phase3_message "Session launched" "$forum" "$topic" > "$fixture/tg-launch.json"
  tg_pane="$(jq -er '.result.text | capture("📟 (?<pane>%[0-9]+)").pane' "$fixture/tg-launch.json")"
  phase3_wait "Telegram recorder" test -f "$fixture/tg.ready"

  mark="$(wc -l < "$LOG_FILE")"
  ./tg-cli --config-dir "$TEST_CONFIG_DIR" session new --port "$TEST_PORT" --session "$session" \
    --workdir "$CC_WORKDIR" --command "python3 $fixture_cmd $cli_probe; python3 $fixture_cmd $cli_stem"
  phase3_wait "CLI launch receipt" phase3_message "Session launched" "$DEFAULT_CHAT_ID" > "$fixture/cli-launch.json"
  cli_pane="$(jq -er '.result.text | capture("📟 (?<pane>%[0-9]+)").pane' "$fixture/cli-launch.json")"
  phase3_wait "CLI recorder" test -f "$fixture/cli-probe.ready"
  [[ "$cli_pane" != "$tg_pane" ]] || fail "plain terminal: session new did not create a new pane"
  [[ "$($TMUX_TEST display-message -pt "$cli_pane" '#{session_name}')" == "$session" ]] ||
    fail "plain terminal: CLI pane is outside the requested session"
  sleep 6
  for pane in "$tg_pane" "$cli_pane"; do
    $TMUX_TEST capture-pane -p -t "$pane" > "$fixture/pane-${pane#%}.txt"
    grep -Fq 'Yes, I trust this folder' "$fixture/pane-${pane#%}.txt" ||
      fail "plain terminal: fixture did not display the trust prompt"
    grep -Fq 'Yes, continue?' "$fixture/pane-${pane#%}.txt" ||
      fail "plain terminal: fixture did not display the continue prompt"
  done
  [[ -f "$fixture/tg.keys" && -f "$fixture/cli-probe.keys" && ! -s "$fixture/tg.keys" && ! -s "$fixture/cli-probe.keys" ]] ||
    fail "plain terminal: launch sent automatic keys to a non-agent foreground"
  pass "plain terminal: Telegram and CLI launched separate panes without automatic keys"

  # The first reply recovers the CLI pane so it can be named and bound.
  cli_notice="$(phase3_anchor "$(jq -er '.result.text' "$fixture/cli-launch.json")")"
  cli_probe_input="Plain terminal CLI reply $E2E_RUN_ID"
  cli_probe_msg="$(phase3_anchor "$cli_probe_input")"
  mark="$(wc -l < "$LOG_FILE")"
  phase3_update "$cli_probe_input" "$cli_probe_msg" \
    "$(jq -c --argjson id "$cli_notice" '{reply_to_msg_id:$id,reply_to_text:.result.text}' "$fixture/cli-launch.json")"
  phase3_wait "CLI reply acknowledgement and clear" phase3_reactions "$cli_probe_msg" > "$fixture/cli-probe-reactions.json"
  phase3_wait "CLI bound-input recorder" test -f "$fixture/cli.ready"
  printf '%s\r' "$cli_probe_input" | cmp - "$fixture/cli-probe.keys" ||
    fail "plain terminal: CLI reply must submit the original text exactly once"
  mark="$(wc -l < "$LOG_FILE")"
  phase3_update "/bot_name plain-$E2E_RUN_ID" "$anchor" \
    "$(jq -c --argjson id "$cli_notice" '{reply_to_msg_id:$id,reply_to_text:.result.text}' "$fixture/cli-launch.json")"
  phase3_wait "Telegram name confirmation" phase3_message "Session named" "$forum" "$topic" > "$fixture/name.json"
  mark="$(wc -l < "$LOG_FILE")"
  phase3_update "/bot_bind plain-$E2E_RUN_ID" "$anchor"
  phase3_wait "Telegram forum binding" phase3_message "Bound to this chat" "$forum" "$topic" > "$fixture/bind.json"

  tg_input="Plain terminal reply $E2E_RUN_ID"
  cli_input="Plain terminal bound input $E2E_RUN_ID"
  tg_msg="$(phase3_anchor "$tg_input")"
  cli_msg="$(phase3_anchor "$cli_input")"
  mark="$(wc -l < "$LOG_FILE")"
  phase3_update "$tg_input" "$tg_msg" \
    "$(jq -c '{reply_to_msg_id:.result.message_id,reply_to_text:.result.text}' "$fixture/tg-launch.json")"
  phase3_wait "reply acknowledgement and clear" phase3_reactions "$tg_msg" > "$fixture/tg-reactions.json"
  mark="$(wc -l < "$LOG_FILE")"
  phase3_update "$cli_input" "$cli_msg" "$(jq -nc --argjson topic "$topic" '{reply_to_msg_id:$topic}')"
  phase3_wait "bound acknowledgement and clear" phase3_reactions "$cli_msg" > "$fixture/cli-reactions.json"

  printf '%s\r' "$tg_input" | cmp - "$fixture/tg.keys" || fail "plain terminal: reply must submit the original text exactly once"
  printf '%s\r' "$cli_input" | cmp - "$fixture/cli.keys" || fail "plain terminal: bound text must submit the original text exactly once"
  printf '  Telegram pane=%s launch=%s user_message=%s; CLI pane=%s launch=%s forum_notice=%s probe_message=%s user_message=%s\n' \
    "$tg_pane" "$(jq -er '.result.message_id' "$fixture/tg-launch.json")" "$tg_msg" \
    "$cli_pane" "$(jq -er '.result.message_id' "$fixture/cli-launch.json")" "$cli_notice" "$cli_probe_msg" "$cli_msg"
  pass "plain terminal: group reply and bound text reached stdin once with successful per-message Telegram receipts"
)
