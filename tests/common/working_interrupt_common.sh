#!/bin/bash
# Real Working-button E2E for one native backend, shared by the backend phases.
# Standalone: bash tests/common/working_interrupt_common.sh cc|codex|pi
set -euo pipefail
WORKING_TESTS_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
export E2E_BACKEND="${1:-}"
case "$E2E_BACKEND" in
  cc|codex|pi) ;;
  *) echo "Usage: tests/common/working_interrupt_common.sh cc|codex|pi" >&2; exit 2 ;;
esac
: "${E2E_FORUM_CHAT_ID:?Set the existing Telegram test forum ID}"
unset TMUX TMUX_PANE
source "$WORKING_TESTS_DIR/e2e_common.sh"
source "$WORKING_TESTS_DIR/$E2E_BACKEND/${E2E_BACKEND}_common.sh"
source "$WORKING_TESTS_DIR/agy/agy_common.sh"

orchestrated="${E2E_ORCHESTRATED:-0}"
umask 077
export AGY_EVIDENCE="${WORKING_INTERRUPT_EVIDENCE:-$(mktemp -d /tmp/tg-cli-working-e2e.XXXXXXXX)}"
mkdir -p "$AGY_EVIDENCE/panes"
exec > >(tee "$AGY_EVIDENCE/run.log") 2>&1
echo "Working interrupt evidence: $AGY_EVIDENCE"
echo "Working interrupt config: $TEST_CONFIG_DIR"
echo "Working interrupt backend: $E2E_BACKEND"
if [ "$orchestrated" = 1 ]; then
  [ -f "$E2E_RESULTS_FILE" ] || fail "Working phase requires the driver results file"
else
  export E2E_RESULTS_FILE="$AGY_EVIDENCE/results.txt"
  > "$E2E_RESULTS_FILE"
  if $TMUX_TEST list-sessions >/dev/null 2>&1; then
    fail "Standalone Working test requires an unused tmux server"
  fi
fi
results_before="$(wc -l < "$E2E_RESULTS_FILE")"
unset AGY_TOPIC AGY_ANCHOR AGY_PANE E2E_PANE
working_session=""
fixture_dir=""

working_cleanup() {
  local status=$? transcript
  set +e
  trap - ERR
  [ -z "$fixture_dir" ] || touch "$fixture_dir/prince-arrived"
  if [ -n "${E2E_PANE:-}" ]; then
    agy_capture cleanup "${E2E_PANE%@*}" || true
    agy_api session/list > "$AGY_EVIDENCE/sessions-final.json"
    transcript="$(jq -r --arg target "$E2E_PANE" \
      '.sessions[] | select(.target == $target) | .transcript_path // empty' "$AGY_EVIDENCE/sessions-final.json")"
    [ -z "$transcript" ] || cp "$transcript" "$AGY_EVIDENCE/native-transcript.jsonl"
  fi
  if [ -n "$working_session" ]; then
    $TMUX_TEST kill-session -t "=$working_session" 2>/dev/null || true
    if $TMUX_TEST has-session -t "=$working_session" 2>/dev/null; then
      record_fail "Working phase left its tmux session $working_session"
      status=1
    fi
  fi
  if [ -n "${AGY_TOPIC:-}" ]; then
    if ! agy_telegram closeForumTopic "$(jq -n --argjson chat "$AGY_CHAT" --argjson topic "$AGY_TOPIC" \
      '{chat_id:$chat,message_thread_id:$topic}')" > "$AGY_EVIDENCE/close-topic.json"; then
      record_fail "Working phase could not close its Telegram topic"
      status=1
    fi
  fi
  cp "$LOG_FILE" "$AGY_EVIDENCE/bot.log" 2>/dev/null || true
  if [ "$orchestrated" != 1 ]; then
    $TMUX_TEST kill-server 2>/dev/null || true
    rm -f "$CREDENTIALS" "$CREDENTIALS.pre-routes" \
      "$TEST_CLAUDE_CONFIG_DIR/.credentials.json" "$TEST_CONFIG_DIR/codex-home/auth.json"
  fi
  awk -F'|' -v before="$results_before" \
    'NR>before && $1=="PASS"{p++} NR>before && $1=="FAIL"{f++}
     END {printf "Working interrupt result: %d PASS / %d FAIL\n",p,f; exit f>0}' "$E2E_RESULTS_FILE" || status=1
  echo "Working interrupt evidence: $AGY_EVIDENCE (exit=$status)"
  exit "$status"
}
trap working_cleanup EXIT
trap 'exit 130' INT
trap 'exit 143' TERM

if [ "$orchestrated" != 1 ]; then
  source "$WORKING_TESTS_DIR/pinned_tools.sh"
  ensure_credentials
  export DISABLE_AUTOUPDATER=1
  ensure_pinned_tools
  export PATH="$PINNED_PREFIX/bin:$PATH"
  export PI_BIN="$PINNED_PREFIX/bin/pi"
  [ "$(command -v claude)" = "$PINNED_PREFIX/bin/claude" ] || fail "Pinned CLI PATH gate failed"
  build_test_binary
  start_bot
  setup_hooks
  export PHASE_LOG_BEFORE="$(wc -l < "$LOG_FILE")"
fi
E2E_ORCHESTRATED=1 ensure_infrastructure

export AGY_CHAT="$E2E_FORUM_CHAT_ID"
export AGY_TOPIC
AGY_TOPIC="$(agy_telegram createForumTopic "$(jq -n --argjson chat "$AGY_CHAT" \
  --arg name "Working $E2E_BACKEND E2E $E2E_RUN_ID" '{chat_id:$chat,name:$name}')" | jq -er '.result.message_thread_id')"
export AGY_ANCHOR
AGY_ANCHOR="$(agy_telegram sendMessage "$(jq -n --argjson chat "$AGY_CHAT" --argjson topic "$AGY_TOPIC" \
  '{chat_id:$chat,message_thread_id:$topic,text:"Working interrupt E2E input anchor"}')" | jq -er '.result.message_id')"

session_name="working-$E2E_BACKEND-$E2E_RUN_ID-$$"
if $TMUX_TEST has-session -t "=$session_name" 2>/dev/null; then
  fail "Working phase tmux session already exists: $session_name"
fi
working_session="$session_name"
case "$E2E_BACKEND" in
  cc) start_claude "$working_session" --dangerously-skip-permissions false ;;
  codex)
    if declare -F working_prepare_codex_catalog >/dev/null; then working_prepare_codex_catalog; fi
    start_codex "$working_session" false ;;
  pi) start_pi "$working_session" false ;;
esac
export AGY_PANE="${E2E_PANE%@*}"
wait_for_idle "$TIMEOUT" "$E2E_PANE"
agy_capture native-ready

working_session_id() {
  agy_api session/list | jq -er --arg target "$E2E_PANE" \
    '.sessions[] | select(.target == $target) | .id'
}
agy_wait 10 "native session registration" working_session_id >/dev/null
SESSION_ID="$(working_session_id)"
AGENT_NAME="working-$E2E_BACKEND"
curl -fsS --max-time 15 --get --data-urlencode "session_id=$SESSION_ID" --data-urlencode "name=$AGENT_NAME" \
  "http://127.0.0.1:$TEST_PORT/session/name" >/dev/null
agy_mark
agy_update "/bot_bind $AGENT_NAME"
agy_expect_tg 'Bound to this chat'
fixture_dir="$(mktemp -d "$AGY_EVIDENCE/fixture.XXXXXXXX")"
cp "$WORKING_TESTS_DIR/cc/sleeping_beauty.sh" "$fixture_dir/sleeping_beauty.sh"

working_fixture_running() {
  # A real process carrying the fixture path proves that a tool actually started, beyond busy=true.
  ps -eo pid=,args= | awk -v command="bash $fixture_dir/sleeping_beauty.sh" \
    'index($0, command) && $0 !~ /awk -v command=/ {print; found=1} END {exit !found}' \
    > "$AGY_EVIDENCE/fixture-processes.txt"
}
working_is_busy() { [ "$(check_session_idle "$E2E_PANE")" = busy ]; }
working_is_idle() { [ "$(check_session_idle "$E2E_PANE")" = idle ]; }

agy_mark
agy_update "${working_prompt_prefix:-}First say that you are starting the foreground sleep fixture. Then use your shell tool to run exactly: bash $(printf '%q' "$fixture_dir/sleeping_beauty.sh"). Keep it in the foreground and wait for it; do not background it, change the script, or create the prince-arrived file. This fixture is intentionally waiting to be interrupted from Telegram."
agy_wait 90 "real foreground fixture process" working_fixture_running || fail "Fixture tool never started"
if declare -F working_check_native_question >/dev/null; then working_check_native_question; fi
agy_wait 10 "native busy" working_is_busy || fail "Native CLI never became busy"
agy_wait 20 "Working inline button" agy_working_has_button "$AGENT_NAME" || fail "Working has no Interrupt button"
agy_capture native-working
old_working="$(agy_working_message "$AGENT_NAME")"
printf '%s\n' "$old_working" > "$AGY_EVIDENCE/working-original.json"
pass "$E2E_BACKEND: real foreground tool and Telegram Working inline button"

# A real incoming capture command moves Working below its response. The old message's button must
# not be usable once the new message is the current owner of this route.
agy_update /p
agy_wait 25 "Working re-float" agy_working_replaced "$AGENT_NAME" "$(jq -r '.result.message_id' <<< "$old_working")" ||
  fail "Working did not re-float with its button"
agy_working_message "$AGENT_NAME" > "$AGY_EVIDENCE/working-refloated.json"
callback_begin="$(wc -l < "$LOG_FILE")"
agy_click "$old_working" Interrupt
agy_wait 10 "expired Working feedback" agy_callback_responded "$callback_begin" "$AGY_CALLBACK_ID"
[ "$(agy_callback_feedback "$callback_begin" "$AGY_CALLBACK_ID")" = 'This Working message has expired.' ] ||
  fail "Replaced Working button was not rejected as expired"
working_is_busy && working_fixture_running || fail "Stale Working button interrupted the foreground run"
agy_capture stale-working-did-not-interrupt
pass "$E2E_BACKEND: re-floated Working retains its button and the old button cannot interrupt"

agy_wait 45 "Working timer edit retains button" agy_working_edited "$AGENT_NAME" ||
  fail "Working timer edit did not retain its button"
agy_working_message "$AGENT_NAME" > "$AGY_EVIDENCE/working-edited.json"
working_is_busy && working_fixture_running || fail "Foreground fixture ended before the current button click"
[ ! -e "$fixture_dir/prince-arrived" ] || fail "Fixture was released before the button click"
agy_interrupt_working "$AGENT_NAME" > "$AGY_EVIDENCE/working-interrupted.json" ||
  fail "Current Working button did not send an interrupt"
agy_wait 35 "native idle after button interrupt" working_is_idle || fail "Native CLI did not become idle after the button"
agy_capture native-interrupted
agy_wait 20 "delete all Working messages" agy_working_deleted "$AGENT_NAME" ||
  fail "Working messages were not deleted after the interrupt"
[ "$(working_session_id)" = "$SESSION_ID" ] || fail "Button changed the native session"
agy_tg_window > "$AGY_EVIDENCE/working-lifecycle.jsonl"
pass "$E2E_BACKEND: timer edit retains button, click interrupts the same native session, Working is deleted"

# A consumed button is immediately stale too; an idle click must not send another raw Escape.
callback_begin="$(wc -l < "$LOG_FILE")"
agy_click "$(cat "$AGY_EVIDENCE/working-interrupted.json")" Interrupt
agy_wait 10 "consumed Working feedback" agy_callback_responded "$callback_begin" "$AGY_CALLBACK_ID"
[ "$(agy_callback_feedback "$callback_begin" "$AGY_CALLBACK_ID")" = 'This Working message has expired.' ] ||
  fail "Consumed Working button was not rejected as expired"
working_is_idle || fail "Consumed Working button changed idle state"
agy_capture duplicate-working-rejected

RESUMED="WORKING_${E2E_BACKEND^^}_RESUMED"
agy_mark
agy_update "The previous task is cancelled. Do not resume it or use tools. Reply with exactly $RESUMED${working_resumed_suffix:-.}"
agy_expect_tg "Task Completed.*$RESUMED" 100 || fail "Session did not answer a new Telegram message after the interrupt"
agy_wait 20 "native idle after resumed reply" working_is_idle
if declare -F working_check_codex_history >/dev/null; then working_check_codex_history; fi
agy_capture native-resumed
[ "$(working_session_id)" = "$SESSION_ID" ] || fail "Follow-up reply changed the native session"
agy_tg_window > "$AGY_EVIDENCE/resumed.jsonl"
pass "$E2E_BACKEND: consumed button is stale and the same session replies normally afterward"
if declare -F working_check_native_action_reset >/dev/null; then working_check_native_action_reset; fi

validate_phase_inline "$E2E_PANE"
if [ "$orchestrated" != 1 ]; then
  verify_main_untouched
fi
