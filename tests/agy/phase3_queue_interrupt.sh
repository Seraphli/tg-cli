#!/bin/bash
set -euo pipefail
source "$(dirname "$0")/../e2e_common.sh"
source "$(dirname "$0")/agy_common.sh"

agy_working_deleted() {
  agy_tg_window |
    jq -es --arg chat "$AGY_CHAT" --arg topic "$AGY_TOPIC" '
      map(select(.ok == true)) as $receipts
      | [$receipts[]
        | select(.method == "sendMessage"
            and ((.result.chat.id // .request.chat_id) | tostring) == $chat
            and ((.result.message_thread_id // .request.message_thread_id) | tostring) == $topic
            and ((.result.text // .request.text // "") | contains("[queue] Working")))
        | .result.message_id] as $working
      | ($working | length) > 0 and all($working[]; . as $id
          | $id != null and any($receipts[]; .method == "deleteMessage" and .result == true
              and (.request.chat_id | tostring) == $chat
              and (.request.message_id | tostring) == ($id | tostring)))' >/dev/null
}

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
agy_update "/t"
agy_expect_tg 'Escape sent'
rm -f "$AGY_EVIDENCE/hold-model"
agy_expect_tg 'Task Completed.*AGY_QUEUE_RESUMED'
agy_idle
transcript="$(agy_transcript)"
[ "$(agy_text_count USER_INPUT AGY_QUEUE_INTERRUPTED "$transcript")" -eq 1 ] ||
  fail "TC5: interrupted prompt was not submitted exactly once"
agy_wait 15 "delete all Telegram Working messages" agy_working_deleted ||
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
pass "TC5: quiet idle binding, native spinner and deleted Working messages, ordered merge, interrupt and queue recovery without Stop, idle versus raw Escape, and draft-blocked queue recovery"
agy_close
