#!/bin/bash
set -euo pipefail
source "$(dirname "$0")/../e2e_common.sh"
source "$(dirname "$0")/agy_common.sh"

agy_launch queue "$AGY_EVIDENCE/queue"
working_pattern='sendMessage.*\[queue\] Working'
sleep 4
agy_tg_window > "$AGY_EVIDENCE/tc5-idle-bind.jsonl"
if agy_tg_seen "$working_pattern"; then
  fail "TC5: binding an idle Antigravity session sent Working"
fi

touch "$AGY_EVIDENCE/hold-model"
agy_mark
agy_update "Reply with exactly AGY_QUEUE_INTERRUPTED. Do not use tools."
agy_expect_tg "$working_pattern"
agy_wait 5 "native working spinner" agy_view_has '^[[:space:]]*[⠁-⣿][[:space:]]+[^[:space:]].*(\.\.\.|…)[[:space:]]*$' &&
  agy_view_has '^[[:space:]]*esc to cancel([[:space:]]|$)' ||
  fail "TC5: native working spinner or cancel footer did not appear"
agy_capture native-working
agy_wait 5 "Working inline button" agy_working_has_button queue
old_working="$(agy_working_message queue)"
printf '%s\n' "$old_working" > "$AGY_EVIDENCE/tc5-working-original.json"
agy_update "/m"
agy_expect_tg 'Collecting \(0 messages\)'
agy_update 'AGY_QUEUE_FIRST: combine these lines into one instruction.'
agy_expect_tg 'Collecting \(1 messages\)'
agy_update 'AGY_QUEUE_SECOND: reply with exactly AGY_QUEUE_RESUMED. Do not use tools.'
agy_expect_tg 'Collecting \(2 messages\)'
agy_click "$(agy_tg 'Collecting \(2 messages\)')" Submit
agy_expect_tg 'Queued.*AGY_QUEUE_FIRST'
id="$(agy_conversation)"
stops="$(agy_hook_count "$id" Stop)"
agy_wait 15 "Working re-float retains button" agy_working_replaced queue "$(jq -r '.result.message_id' <<< "$old_working")"
callback_begin="$(wc -l < "$AGY_EVIDENCE/telegram.jsonl")"
agy_click "$old_working" Interrupt
agy_wait 10 "expired Working feedback" agy_callback_responded "$callback_begin" "$AGY_CALLBACK_ID"
[ "$(agy_callback_feedback "$callback_begin" "$AGY_CALLBACK_ID")" = 'This Working message has expired.' ] ||
  fail "TC5: replaced Working message did not expire"
[ "$(check_session_idle "$AGY_PANE")" = busy ] &&
  agy_view_has '^[[:space:]]*esc to cancel([[:space:]]|$)' ||
  fail "TC5: stale Working button interrupted the native session"
agy_capture stale-working-did-not-interrupt
agy_interrupt_working queue > "$AGY_EVIDENCE/tc5-working-interrupted.json" ||
  fail "TC5: current Working button did not send the interrupt"
rm -f "$AGY_EVIDENCE/hold-model"
agy_expect_tg 'Task Completed.*AGY_QUEUE_RESUMED'
agy_idle
transcript="$(agy_transcript)"
[ "$(agy_text_count USER_INPUT AGY_QUEUE_INTERRUPTED "$transcript")" -eq 1 ] ||
  fail "TC5: interrupted prompt was not submitted exactly once"
agy_wait 15 "delete all Telegram Working messages" agy_working_deleted queue ||
  fail "TC5: Telegram did not send and delete all Working messages"
agy_tg_window > "$AGY_EVIDENCE/tc5-working.jsonl"
jq -se '([.[]|select(.type=="USER_INPUT" and (.content|test("AGY_QUEUE_FIRST[\\s\\S]*AGY_QUEUE_SECOND")))]|length)==1' "$transcript" >/dev/null ||
  fail "TC5: merge did not preserve order in one input"
[ "$(agy_hook_count "$id" Stop)" -eq "$((stops + 1))" ] ||
  fail "TC5: interrupt was not exercised without a native Stop"
agy_mark
agy_update "/stop"
agy_expect_tg 'Agent is idle, nothing sent'
agy_mark
agy_update "/bot_escape"
agy_expect_tg 'Escape sent'
agy_idle

$TMUX_TEST send-keys -t "$AGY_PANE" -l 'AGY_DRAFT_STAYS'
agy_wait 5 "native draft" agy_view_has '^[[:space:]]*>[[:space:]]+AGY_DRAFT_STAYS[[:space:]]*$'
[ "$(check_session_idle "$AGY_PANE")" = busy ] || fail "TC5: idle API reported ready with a native draft"
agy_mark
agy_update "Reply with exactly AGY_DRAFT_RELEASED. Do not use any tools."
agy_expect_tg 'Queued.*AGY_DRAFT_RELEASED'
sleep 4
agy_capture draft-blocks-queue
agy_view_has '^[[:space:]]*>[[:space:]]+AGY_DRAFT_STAYS[[:space:]]*$' ||
  fail "TC5: queued Telegram message changed the native draft"
if agy_tg_seen "$working_pattern"; then
  fail "TC5: draft-blocked queue sent Working"
fi
[ "$(agy_text_count USER_INPUT AGY_DRAFT_RELEASED "$transcript")" -eq 0 ] ||
  fail "TC5: queued Telegram message was submitted while the native draft was present"

$TMUX_TEST send-keys -t "$AGY_PANE" C-u
agy_expect_tg 'Task Completed.*AGY_DRAFT_RELEASED'
agy_idle
[ "$(agy_conversation)" = "$id" ] || fail "TC5: draft release changed the native conversation"
[ "$(agy_text_count USER_INPUT AGY_DRAFT_RELEASED "$transcript")" -eq 1 ] ||
  fail "TC5: queued Telegram message was not submitted exactly once after clearing the native draft"
agy_tg_window > "$AGY_EVIDENCE/tc5-draft.jsonl"
pass "TC5: quiet idle binding, native spinner, Working button re-float and stale rejection, button interrupt and queue recovery without Stop, deleted Working messages, idle versus raw Escape, and draft-blocked queue recovery"
agy_close
