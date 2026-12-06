#!/bin/bash
set -euo pipefail
source "$(dirname "$0")/../e2e_common.sh"
source "$(dirname "$0")/agy_common.sh"

agy_launch rewind "$AGY_EVIDENCE/rewind"
agy_turn "Reply with exactly AGY_REWIND_ORIGINAL." AGY_REWIND_ORIGINAL

agy_rewind_row() {
  local row="$1"
  agy_mark
  agy_update "/rewind"
  agy_expect_tg 'rw_pick'
  agy_click "$(agy_tg 'rw_pick')" "$row"
  agy_expect_tg 'Rewind conversation to here'
}

agy_restore() {
  agy_rewind_row "$1"
  agy_click "$(agy_tg 'Rewind conversation to here')" 'Rewind conversation to here'
  agy_expect_tg 'Send restored prompt'
}

agy_restore '1. '
agy_click "$(agy_tg 'Send restored prompt')" 'Send restored prompt'
agy_expect_tg 'Restored prompt sent'
agy_expect_tg 'Task Completed.*AGY_REWIND_ORIGINAL'
agy_idle
[ "$(agy_text_count USER_INPUT AGY_REWIND_ORIGINAL)" = 1 ] ||
  fail "TC8: restored prompt was not submitted exactly once"

agy_restore '1. '
draft="$(agy_tg 'Send restored prompt')"
agy_update "Reply with exactly AGY_REWIND_EDITED." "$(agy_reply_target "$draft")"
agy_expect_tg 'Restored prompt sent'
agy_expect_tg 'Task Completed.*AGY_REWIND_EDITED'
agy_idle
[ "$(agy_text_count USER_INPUT AGY_REWIND_EDITED)" = 1 ] ||
  fail "TC8: edited restored prompt was not submitted exactly once"

agy_restore '1. '
draft="$(agy_tg 'Send restored prompt')"
agy_mark
agy_update "/rewind"
agy_expect_tg 'already has a draft'
id="$(agy_conversation)"
calls="$(agy_hook_count "$id" PreInvocation)"
agy_click "$draft" 'Discard draft'
agy_expect_tg 'Restored draft discarded'
agy_idle
[ "$(agy_hook_count "$id" PreInvocation)" = "$calls" ] ||
  fail "TC8: discarding the draft invoked the model"

agy_turn "Reply with exactly AGY_REWIND_NEXT." AGY_REWIND_NEXT
agy_rewind_row '1. '
stale="$(agy_tg 'Rewind conversation to here')"
agy_turn "Reply with exactly AGY_REWIND_CHANGED." AGY_REWIND_CHANGED
agy_click "$stale" 'Rewind conversation to here'
agy_expect_tg 'conversation changed'
agy_idle

id="$(agy_conversation)"
agy_mark
agy_start_foreground "$AGY_EVIDENCE/rewind/foreground" AGY_REWIND_BUSY
agy_expect_tg '\[rewind\] Working'
agy_update "/rewind"
agy_expect_tg 'agent is busy'
agy_wait 20 "same native foreground task after rewind refusal" agy_foreground_busy rewind-refused
[ "$(agy_conversation)" = "$id" ] && [ ! -e "$AGY_FOREGROUND_DIR/prince-arrived" ] ||
  fail "TC8: busy rewind altered the running fixture"
agy_release_foreground
agy_expect_tg 'Task Completed.*AGY_REWIND_BUSY'
agy_idle
agy_assert_foreground_turn true
pass "TC8: original, edited, discarded and stale rewind drafts, and busy refusal"
agy_close
