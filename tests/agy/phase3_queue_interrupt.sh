#!/bin/bash
set -euo pipefail
source "$(dirname "$0")/../e2e_common.sh"
source "$(dirname "$0")/agy_common.sh"

agy_launch queue "$AGY_EVIDENCE/queue"
touch "$AGY_EVIDENCE/hold-model"
agy_mark
agy_update "Reply with exactly AGY_QUEUE_INTERRUPTED. Do not use tools."
agy_expect_tg 'Working'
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
pass "TC5: busy status, ordered merge, interrupt and queue recovery without Stop, idle versus raw Escape"
agy_close
