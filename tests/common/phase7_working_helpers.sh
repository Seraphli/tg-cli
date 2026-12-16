#!/bin/bash
# Offline regression tests for Working receipt and pane helpers.
set -euo pipefail
SCRIPT_DIR="$(cd "$(dirname "$0")" && pwd)"
umask 077
AGY_EVIDENCE="$(mktemp -d /tmp/tg-cli-working-helpers.XXXXXXXX)"
mkdir -p "$AGY_EVIDENCE/panes"
TEST_CONFIG_DIR="$AGY_EVIDENCE/config"
TEST_CLAUDE_CONFIG_DIR="$TEST_CONFIG_DIR/claude-config"
TMUX_SERVER_NAME="working-helpers-${AGY_EVIDENCE##*.}"
TEST_PORT=1
if [ "${E2E_ORCHESTRATED:-}" = 1 ]; then
  : "${E2E_RESULTS_FILE:?The E2E driver must provide a shared results file}"
else
  E2E_RESULTS_FILE="$AGY_EVIDENCE/results.txt"
  > "$E2E_RESULTS_FILE"
fi
results_before="$(wc -l < "$E2E_RESULTS_FILE")"
mkdir -p "$TEST_CONFIG_DIR"
# Keep the shared harness from copying the Bot credentials into the helper sandbox.
printf '{}\n' > "$TEST_CONFIG_DIR/credentials.json"
source "$SCRIPT_DIR/../e2e_common.sh"
source "$SCRIPT_DIR/../agy/agy_common.sh"
> "$LOG_FILE"
> "$AGY_EVIDENCE/posts.txt"
unset TMUX TMUX_PANE

helper_cleanup() {
  local status=$?
  $TMUX_TEST kill-server 2>/dev/null || true
  printf 'Helper evidence: %s (exit=%s)\n' "$AGY_EVIDENCE" "$status"
  return "$status"
}
trap helper_cleanup EXIT
trap 'exit 130' INT
trap 'exit 143' TERM

# An earlier response with the same ID is outside the watermarked window. Other IDs arriving inside
# that window must not make the current click appear answered, either before or after its response.
callback_receipt() {
  printf '[2026-12-06 00:00:00] [PID=123] [DEBUG] TG API: %s\n' \
    "$(jq -nc --arg id "$1" --arg text "$2" \
      '{method:"answerCallbackQuery",error:"QUERY_ID_INVALID",ok:false,request:{callback_query_id:$id,text:$text}}')" \
    >> "$LOG_FILE"
}
callback_receipt 102 'before window'
begin="$(wc -l < "$LOG_FILE")"
callback_receipt 101 Submitted
printf '%s\n' '[2026-12-06 00:00:00] [PID=123] [INFO] Unrelated application log' >> "$LOG_FILE"
if agy_callback_responded "$begin" 102; then
  fail "Another callback or a response before the window counted as the current response"
fi
[ -z "$(agy_callback_feedback "$begin" 102)" ] || fail "Unanswered callback returned feedback"
callback_receipt 102 'Escape sent'
agy_callback_responded "$begin" 102 || fail "Current callback response was not found"
[ "$(agy_callback_feedback "$begin" 102)" = 'Escape sent' ] || fail "Wrong current callback feedback"
callback_receipt 101 'Late Submitted'
[ "$(agy_callback_feedback "$begin" 102)" = 'Escape sent' ] || fail "Later unrelated feedback replaced the current response"
pass "Callback feedback requires both the current query ID and the response window"

# This is a real ordinary shell in a private tmux server, not a substituted agent CLI.
$TMUX_TEST new-session -d -s capture-helper -x 120 -y 30 /bin/sh
valid_pane="$($TMUX_TEST list-panes -t capture-helper -F '#{pane_id}')"
AGY_PANE="$valid_pane"
$TMUX_TEST send-keys -t "$AGY_PANE" "printf '%s\\n' 'WORKING_CAPTURE_MARKER'" Enter
shell_output_ready() {
  $TMUX_TEST capture-pane -p -t "$AGY_PANE" | rg -qx WORKING_CAPTURE_MARKER
}
agy_wait 5 "ordinary shell output" shell_output_ready || fail "Shell did not produce its marker"
agy_capture valid || fail "Valid pane capture failed"
captures=("$AGY_EVIDENCE"/panes/valid.*)
[ "${#captures[@]}" -eq 1 ] && rg -qx WORKING_CAPTURE_MARKER "${captures[0]}" ||
  fail "Capture did not contain the actual shell output"
pass "Valid pane capture contains actual shell output"
if agy_capture invalid '%999999'; then
  fail "Invalid pane capture returned success"
fi
pass "Invalid pane capture returns failure and preserves its diagnostic file"

# Only the HTTP boundary is stubbed in these unit tests. Exercise agy_click itself against an actual
# pane and deterministic dispatch-log fixtures, including conditional callers where errexit is off.
AGY_CHAT=-100
AGY_TOPIC=3
DEFAULT_CHAT_ID=1
callback_row='{"result":{"message_id":42,"text":"Working","reply_markup":{"inline_keyboard":[[{"text":"⏹ Interrupt","callback_data":"\fbusy_interrupt"}]]}}}'
post_mode=valid
agy_post() {
  [ "$1" = test/raw-callback ] || return 1
  printf '%s\n' "$post_mode" >> "$AGY_EVIDENCE/posts.txt"
  [ "$post_mode" != post_failure ] || return 17
  printf '%s\n' \
    '[INFO] Test raw-callback: synth_id=900 unique=another data= chat=-100 msg_id=42 sender=1 has_reply_to=false' \
    '[INFO] Test raw-callback: synth_id=901 unique=busy_interrupt data= chat=-100 msg_id=43 sender=1 has_reply_to=false' \
    '[INFO] Test raw-callback: synth_id=904 unique=busy_interrupt data= chat=-101 msg_id=42 sender=1 has_reply_to=false' \
    '[INFO] Test raw-callback: synth_id=905 unique=busy_interrupt data= chat=-100 msg_id=42 sender=2 has_reply_to=false' \
    >> "$LOG_FILE"
  [ "$post_mode" != missing ] || return 0
  printf '%s\n' '[INFO] Test raw-callback: synth_id=902 unique=busy_interrupt data= chat=-100 msg_id=42 sender=1 has_reply_to=false' >> "$LOG_FILE"
  if [ "$post_mode" = ambiguous ]; then
    printf '%s\n' '[INFO] Test raw-callback: synth_id=903 unique=busy_interrupt data= chat=-100 msg_id=42 sender=1 has_reply_to=false' >> "$LOG_FILE"
  fi
  if [ "$post_mode" = after_capture_failure ]; then
    AGY_PANE='%999999'
  fi
  return 0
}
printf '%s\n' '[INFO] Test raw-callback: synth_id=899 unique=busy_interrupt data= chat=-100 msg_id=42 sender=1 has_reply_to=false' >> "$LOG_FILE"
agy_click "$callback_row" Interrupt || fail "Valid click could not identify its dispatch ID"
[ "$AGY_CALLBACK_ID" = 902 ] || fail "Click selected the wrong dispatch ID"
agy_click "$callback_row" Interrupt || fail "Earlier matching dispatch polluted the new click window"
[ "$AGY_CALLBACK_ID" = 902 ] || fail "New click did not use its own log window"
pass "Click extracts the matching dispatch ID only from its POST log window"

for post_mode in missing ambiguous; do
  if agy_click "$callback_row" Interrupt 2> "$AGY_EVIDENCE/$post_mode.err"; then
    fail "$post_mode dispatch ID was accepted"
  fi
  [ -z "$AGY_CALLBACK_ID" ] || fail "$post_mode click retained a previous callback ID"
done
pass "Missing and ambiguous dispatch IDs fail without reusing an old ID"

post_mode=valid
AGY_PANE='%999999'
posts_before="$(wc -l < "$AGY_EVIDENCE/posts.txt")"
if agy_click "$callback_row" Interrupt; then
  fail "Click ignored its failing before capture"
fi
[ "$(wc -l < "$AGY_EVIDENCE/posts.txt")" = "$posts_before" ] || fail "POST ran after a failed before capture"
[ -z "$AGY_CALLBACK_ID" ] || fail "Failed before capture retained an old callback ID"
pass "Failed before capture stops a conditional click before POST"

for post_mode in post_failure after_capture_failure; do
  AGY_PANE="$valid_pane"
  if agy_click "$callback_row" Interrupt; then
    fail "Click ignored $post_mode"
  fi
  [ -z "$AGY_CALLBACK_ID" ] || fail "$post_mode click retained an old callback ID"
done
pass "POST and after-capture failures propagate through conditional click callers"
awk -F'|' -v before="$results_before" '
  NR > before && $1 == "PASS" { passes++ }
  NR > before && $1 == "FAIL" { failures++ }
  END { printf "Helper result: %d PASS / %d FAIL\n", passes, failures; exit (failures > 0) }
' "$E2E_RESULTS_FILE"
