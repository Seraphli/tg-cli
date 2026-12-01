#!/bin/bash
set -euo pipefail
source "$(dirname "$0")/../e2e_common.sh"
source "$(dirname "$0")/agy_common.sh"

work="$AGY_EVIDENCE/approval"
if [ "${E2E_AGY_CASE:-}" != TC7 ]; then
agy_launch approval "$work"
printf '%s\n' 'AGY_TOOL_SUCCESS_881B' > "$work/success.txt"
bot_log_start="$(wc -l < "$LOG_FILE")"
touch "$AGY_EVIDENCE/flood-tool-once"
agy_turn "Use read_file on $work/success.txt exactly once. After reading it, reply with its exact content." AGY_TOOL_SUCCESS_881B
agy_expect_tg 'editMessage.*(Result|Done)'
tool_evidence="$AGY_EVIDENCE/tc6-telegram.jsonl"
tail -n "+$((AGY_BEGIN + 1))" "$AGY_EVIDENCE/telegram.jsonl" > "$tool_evidence"
python3 - "$tool_evidence" "$AGY_TOPIC" <<'PY' || fail "TC6: Telegram tool retry did not preserve one ordered notification"
import json
import sys

topic = int(sys.argv[2])
floods, sends, edits, replies = [], [], [], []
with open(sys.argv[1], encoding="utf-8") as evidence:
    for index, line in enumerate(evidence, 1):
        row = json.loads(line)
        request = row["request"] or {}
        result = row.get("result")
        if not isinstance(result, dict):
            result = {}
        if (result.get("message_thread_id") or request.get("message_thread_id")) != topic:
            continue
        method = row["method"]
        html = request.get("rich_message", {}).get("html", "")
        read = "🔧 [approval] Read" in html and "/approval/success.txt" in html
        if method == "sendRichMessage" and read:
            if row.get("injected_429") and row["http"] == 429:
                floods.append(index)
            if row["ok"]:
                sends.append((index, result["message_id"]))
        elif method == "editMessageText" and read and "Result" in html and row["ok"]:
            edits.append((index, result["message_id"]))
        elif method == "sendRichMessage" and row["ok"] and "Task Completed" in html and "AGY_TOOL_SUCCESS_881B" in html:
            replies.append(index)

assert len(floods) == len(sends) == len(edits) == len(replies) == 1, (
    f"Expected one injected 429, Read send, result edit and final reply. "
    f"Observed {len(floods)}, {len(sends)}, {len(edits)}, {len(replies)}"
)
(sent_at, sent_id), (edited_at, edited_id) = sends[0], edits[0]
assert sent_id == edited_id, "The result edit targeted a different message"
assert floods[0] < sent_at < edited_at < replies[0], "The acknowledgement order did not match the tool flow"
PY
tail -n "+$((bot_log_start + 1))" "$LOG_FILE" | grep -F 'FloodError on sendRichMessage' >/dev/null ||
  fail "TC6: the bot did not observe the injected Telegram flood response"
id="$(agy_conversation)"
[ "$(agy_hook_count "$id" PreToolUse)" = 1 ] && [ "$(agy_hook_count "$id" PostToolUse)" = 1 ] ||
  fail "TC6: expected one native PreToolUse and PostToolUse"
[ "$(agy_text_count PLANNER_RESPONSE AGY_TOOL_SUCCESS_881B)" = 1 ] ||
  fail "TC6: ordinary answer appeared more than once"

agy_mark
agy_update "Use read_file exactly once on $work/missing.txt. Do not retry. Then reply AGY_TOOL_FAILED."
agy_expect_tg 'Task Completed.*AGY_TOOL_FAILED'
agy_expect_tg 'editMessage.*(missing|[Ee]rror|not found)'
agy_idle
touch "$AGY_EVIDENCE/fail-model"
agy_mark
agy_update "Reply with AGY_INVALID_MODEL_TURN."
agy_expect_tg 'Run Error.*AGY_E2E_MODEL_FAILURE'
rm -f "$AGY_EVIDENCE/fail-model"
agy_idle
pass "TC6: native read events, Telegram result edit and final reply, tool failure, and model error"
agy_close
fi

jq '.toolPermission="strict"' "$AGY_CONFIG/settings.json" > "$AGY_CONFIG/settings.json.next"
mv "$AGY_CONFIG/settings.json.next" "$AGY_CONFIG/settings.json"
agy_launch permissions "$work"
agy_turn "Reply with exactly AGY_PERMISSION_READY. Do not use any tools." AGY_PERMISSION_READY
sid="$(agy_conversation)"
pid="$(agy_pid)"
target="$AGY_PANE"
test -n "$sid" && test -n "$pid" || fail "TC7: native session ID and foreground process are required"
cp "$AGY_CONFIG/settings.json" "$AGY_EVIDENCE/settings-before-permission-mode.json"

agy_mode() {
  local mode="$1" footer="$2"
  agy_mark
  agy_update "/bot_perm_status"
  agy_expect_tg "Current mode: $mode"
  agy_view_has "$footer" || fail "TC7: native pane did not show mode $mode"
  [ "$(agy_pid)" = "$pid" ] && [ "$(agy_conversation)" = "$sid" ] && [ "$AGY_PANE" = "$target" ] ||
    fail "TC7: mode switched to a different foreground process, pane, or conversation"
  cmp "$AGY_CONFIG/settings.json" "$AGY_EVIDENCE/settings-before-permission-mode.json" ||
    fail "TC7: switching Agent Mode edited global settings"
}

agy_mark
agy_update "/bot_settings"
agy_expect_tg 'settings\|perm'
agy_click "$(agy_tg 'settings\|perm')" 'Permission'
agy_expect_tg 'Accept edits.*settings_perm|settings_perm.*Accept edits'
agy_click "$(agy_tg 'Accept edits.*settings_perm|settings_perm.*Accept edits')" 'Accept edits'
agy_expect_tg 'Current: acceptEdits'
agy_mode acceptEdits 'accept-edits ·'
agy_mark
agy_update "/bot_perm_plan"
agy_expect_tg 'Switched to plan mode'
agy_mode plan 'plan ·'
agy_mark
agy_update "/bot_perm_default"
agy_expect_tg 'Switched to default mode'
agy_mode default '\? for shortcuts'
! agy_view_has 'accept-edits ·|plan ·' || fail "TC7: selected mode did not return to Default"

agy_approval() {
  local choice="$1" marker="$2"
  printf '%s\n' "$marker" > "$work/$choice.txt"
  agy_idle
  agy_mark
  agy_update "Use read_file exactly once on $work/$choice.txt. If denied, reply AGY_DENIED_OK without retries. If allowed, reply with the file's exact text."
  agy_wait 25 "native $choice approval" agy_view_has "File access"
  agy_expect_tg "Antigravity approval.*$choice.txt"
  agy_capture "approval-$choice"
}

agy_approval allow AGY_TOOL_ALLOWED_6E4B
allow="$(agy_tg 'Antigravity approval.*allow.txt')"
agy_click "$allow" Allow
agy_expect_tg 'Task Completed.*AGY_TOOL_ALLOWED_6E4B'
agy_idle

agy_approval deny AGY_TOOL_DENIED_53A8
deny="$(agy_tg 'Antigravity approval.*deny.txt')"
agy_click "$deny" Deny
agy_expect_tg 'editMessage.*Denied'
agy_idle
[ "$(agy_text_count PLANNER_RESPONSE AGY_TOOL_DENIED_53A8)" = 0 ] ||
  fail "TC7: a denied tool read the file"

agy_approval interrupt AGY_TOOL_INTERRUPTED_48AB
interrupted="$(agy_tg 'Antigravity approval.*interrupt.txt')"
agy_update "/bot_perm_plan"
agy_expect_tg 'Switch failed.*resolve any open approval'
agy_view_has 'interrupt.txt' && ! agy_view_has 'plan ·' ||
  fail "TC7: permission-mode request changed the active approval or mode"
agy_update "/t"
agy_expect_tg 'Escape sent'
agy_idle
agy_click "$interrupted" Allow
agy_wait 20 "stale approval rejected" rg -q 'Antigravity approval has expired' "$AGY_EVIDENCE/telegram.jsonl"
agy_idle
[ "$(agy_text_count PLANNER_RESPONSE AGY_TOOL_INTERRUPTED_48AB)" = 0 ] ||
  fail "TC7: replaying the stale approval resumed the cancelled tool"
agy_mode default '\? for shortcuts'
agy_turn "Reply with exactly AGY_APPROVAL_RECOVERED. Do not use any tools." AGY_APPROVAL_RECOVERED
pass "TC7: native modes changed in place, approval blocked switching, allow/deny/interrupt and stale replay checked"
agy_close
jq '.toolPermission="always-proceed"' "$AGY_CONFIG/settings.json" > "$AGY_CONFIG/settings.json.next"
mv "$AGY_CONFIG/settings.json.next" "$AGY_CONFIG/settings.json"
