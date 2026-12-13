#!/bin/bash
set -euo pipefail
source "$(dirname "$0")/../e2e_common.sh"
source "$(dirname "$0")/agy_common.sh"

work="$AGY_EVIDENCE/approval"
case "${E2E_AGY_CASE:-}" in
  ""|TC6|TC7|TC7_COMMANDS|TC7_MANUAL|TC7_NO_CONNECTION) ;;
  *) fail "Unknown Antigravity approval case: $E2E_AGY_CASE" ;;
esac

agy_permission_card() {
  agy_tg_window | jq -sc --arg marker "$1" '
    first(.[] | select(.method == "sendRichMessage" and .http == 200 and .ok == true)
      | select(.request.rich_message.html | contains("Permission Request") and contains($marker))) // empty'
}

agy_permission_card_ready() { [ -n "$(agy_permission_card "$1")" ]; }

agy_permission_frozen() {
  local message
  message="$(jq -er '.result.message_id' <<< "$1")"
  agy_tg_window | jq -es --argjson message "$message" '
    any(.[]; .method == "editMessageText" and .http == 200 and .ok == true
      and .result.message_id == $message)' >/dev/null
}

# Match the synthetic query ID from this dispatch to its real Telegram HTTP response.
# Telegram returns HTTP 400 for these test query IDs even when the handler runs.
agy_permission_click() {
  local card="$1" button="$2" expected="$3" evidence="$4"
  local offset message data unique query
  message="$(jq -er '.result.message_id' <<< "$card")"
  data="$(jq -er --arg label "$button" '
    [.result.reply_markup.inline_keyboard[][] | select(.text == $label)]
    | select(length == 1) | .[0].callback_data' <<< "$card")"
  data="${data#$'\f'}"
  unique="${data%%|*}"
  data="${data#*|}"
  offset="$(wc -l < "$LOG_FILE")"
  agy_click "$card" "$button"
  query="$(tail -n "+$((offset + 1))" "$LOG_FILE" |
    awk -v key="unique=$unique data=$data chat=$AGY_CHAT msg_id=$message " '
      index($0, "Test raw-callback: synth_id=") && index($0, key) {
        split($0, parts, "Test raw-callback: synth_id="); split(parts[2], fields, " "); print fields[1]
      }')"
  [[ "$query" =~ ^[0-9]+$ ]] || fail "Missing unique raw callback dispatch for $button on message $message"
  agy_wait "$TIMEOUT" "Telegram callback $query for $button" agy_permission_callback_seen "$offset" "$query"
  e2e_tg_receipts_since "$offset" > "$evidence"
  jq -es --arg query "$query" --arg expected "$expected" '
    [.[] | select(.method == "answerCallbackQuery" and .request.callback_query_id == $query)]
    | length == 1 and (.[0] | .request.text == $expected and .http == 400 and .ok == false
      and .error_code == 400 and (.description | contains("query is too old and response timeout expired or query ID is invalid")))
  ' "$evidence" >/dev/null || fail "Unexpected Telegram callback feedback for $button on message $message"
}

agy_permission_callback_seen() {
  e2e_tg_receipts_since "$1" | jq -es --arg query "$2" '
    any(.[]; .method == "answerCallbackQuery" and .request.callback_query_id == $query)' >/dev/null
}

agy_permission_replays() {
  local card="$1" evidence="$2" message frozen offset button buttons index=0
  message="$(jq -er '.result.message_id' <<< "$card")"
  frozen="$(agy_tg_window | jq -sc --argjson message "$message" '
    first(.[] | select(.method == "editMessageText" and .ok == true and .result.message_id == $message))')"
  offset="$(wc -l < "$LOG_FILE")"
  for buttons in "$card" "$frozen"; do
    while IFS= read -r button; do
      index=$((index + 1))
      agy_permission_click "$buttons" "$button" Expired "$evidence-replay-$index.jsonl"
    done < <(jq -r '.result.reply_markup.inline_keyboard[][] | .text' <<< "$buttons")
  done
  agy_permission_no_edit_since "$offset" "$message"
}

agy_permission_no_edit_since() {
  e2e_tg_receipts_since "$1" | jq -es --argjson message "$2" --argjson chat "$AGY_CHAT" '
    all(.[]; ((.method | startswith("edit")) and (.request.message_id | tonumber? // -1) == $message
      and (.request.chat_id | tonumber) == $chat) | not)' >/dev/null ||
    fail "An expired callback attempted to edit message $2"
}

# Validate both the request and Telegram's returned message and keyboard.
agy_permission_receipts() {
  local evidence="$1" original="$2" expected="$3" needle="$4" tool="$5" agent="$6"
  if [ "$expected" != automatic ]; then
    agy_wait "$TIMEOUT" "Telegram froze $needle" agy_permission_frozen "$original"
  fi
  agy_tg_window > "$evidence"
  python3 - "$evidence" "$original" "$expected" "$needle" "$tool" "$agent" "$AGY_CHAT" "$AGY_TOPIC" "$AGY_PANE" <<'PY'
import html
import json
from pathlib import Path
import sys

evidence, original, expected, needle, tool, agent, chat, topic, pane = sys.argv[1:]
rows = [json.loads(line) for line in Path(evidence).read_text().splitlines()]

def rich_html(row):
    return (row.get("request") or {}).get("rich_message", {}).get("html", "")

def button(label, decision):
    return {"text": label, "callback_data": "\fperm|" + decision}

def keyboard_rows(markup):
    if isinstance(markup, str):
        markup = json.loads(markup)
    return [[{key: button[key] for key in ("text", "callback_data")} for button in row]
            for row in markup["inline_keyboard"]]

def verify_message(row, keyboard):
    request, result = row["request"], row["result"]
    assert row["http"] == 200 and row["ok"] is True, row
    assert int(request["chat_id"]) == int(chat) == result["chat"]["id"], "Wrong approval chat"
    assert result["message_thread_id"] == int(topic), "Wrong approval topic"
    assert result["message_id"] > 0 and request["rich_message"]["skip_entity_detection"] is True
    assert keyboard_rows(request["reply_markup"]) == keyboard, "Wrong requested approval buttons"
    assert keyboard_rows(result["reply_markup"]) == keyboard, "Wrong returned approval buttons"

def verify_attempts(attempts, method):
    assert attempts, f"Missing {method} receipt"
    index, success = attempts[-1]
    assert success["method"] == method and success["http"] == 200 and success["ok"] is True, success
    for _, retry in attempts[:-1]:
        retry_after = (retry.get("parameters") or {}).get("retry_after")
        assert (
            retry["method"] == method and retry["http"] == 429 and retry["ok"] is False
            and retry.get("error_code") == 429 and type(retry_after) is int and retry_after > 0
            and retry["request"] == success["request"]
        ), retry
    return index, success

cards = [
    (index, row) for index, row in enumerate(rows) if row["method"].startswith("send")
    and "Permission Request" in (rich_html(row) or (row.get("request") or {}).get("text", ""))
    and needle in html.unescape(rich_html(row) or (row.get("request") or {}).get("text", ""))
    and str((row.get("request") or {}).get("chat_id")) == chat
]
if expected == "automatic":
    assert not cards, "A native exact grant produced a Telegram approval"
    print(json.dumps({"approval_cards": 0}))
    sys.exit(0)

sent_at, card = verify_attempts(cards, "sendRichMessage")
assert card == json.loads(original), "Clicked card differs from the receipt"
assert int(card["request"]["message_thread_id"]) == int(topic)
active = [[button("Allow", "allow"), button("Deny", "deny")], [button("❌ Cancel", "cancel")]]
verify_message(card, active)
body = html.unescape(rich_html(card))
for field in (f"🔐 [{agent}] Permission Request", "📂 ", f"📟 {pane}", "🖥 agy", f"🔧 Tool: {tool}"):
    assert field in body, f"Missing permission field: {field}"
folder = body.split("📂 ", 1)[1].split("<br>", 1)[0]
work = Path(needle.rsplit(" ", 1)[-1]).parent.name
assert work in folder, "Permission header does not identify the current workspace"
if tool == "Bash":
    for field in (f"command: {needle}", "BypassSandbox: true", "Action: unsandboxed"):
        assert field in body, f"Missing Bash permission field: {field}"

message = card["result"]["message_id"]
edits = [
    (index, row) for index, row in enumerate(rows) if row["method"].startswith("edit")
    and str((row.get("request") or {}).get("message_id")) == str(message)
    and str(row["request"].get("chat_id")) == chat
]
_, edit = verify_attempts(edits, "editMessageText")
assert sent_at < edits[0][0], "Freeze edit attempted before approval send succeeded"
assert edit["result"]["message_id"] == message
assert rich_html(edit) == rich_html(card), "Freeze changed the approval HTML"
assert edit["result"]["rich_message"] == card["result"]["rich_message"], "Telegram rendered a different page"
frozen = [[button("✅ Allow" if expected == "allow" else "Allow", "allow"),
           button("✅ Deny" if expected == "deny" else "Deny", "deny")]]
if expected == "cancel":
    frozen = [[button("❌ Cancelled", "noop")]]
else:
    assert expected in ("allow", "deny", "closed"), f"Unknown freeze expectation: {expected}"
verify_message(edit, frozen)
print(json.dumps({"message_id": message, "chat_id": int(chat), "topic_id": int(topic),
                  "send_http": card["http"], "edit_http": edit["http"],
                  "send_429_retries": len(cards) - 1, "edit_429_retries": len(edits) - 1,
                  "frozen_buttons": frozen}))
PY
}

if [ -z "${E2E_AGY_CASE:-}" ] || [ "$E2E_AGY_CASE" = TC6 ]; then
agy_launch approval "$work"
printf '%s\n' 'AGY_TOOL_SUCCESS_881B' > "$work/success.txt"
agy_turn "Use read_file on $work/success.txt exactly once. After reading it, reply with its exact content." AGY_TOOL_SUCCESS_881B
agy_expect_tg 'editMessage.*(Result|Done)'
tool_evidence="$AGY_EVIDENCE/tc6-telegram.jsonl"
agy_tg_window > "$tool_evidence"
python3 - "$tool_evidence" "$AGY_TOPIC" <<'PY' || fail "TC6: Telegram receipts did not preserve one ordered tool notification"
import json
import sys

topic = sys.argv[2]
sends, edits, replies = [], [], []
with open(sys.argv[1], encoding="utf-8") as evidence:
    for index, line in enumerate(evidence, 1):
        row = json.loads(line)
        request = row["request"] or {}
        result = row.get("result")
        if not isinstance(result, dict):
            result = {}
        if str(result.get("message_thread_id") or request.get("message_thread_id")) != topic:
            continue
        method = row["method"]
        html = request.get("rich_message", {}).get("html", "")
        read = "🔧 [approval] Read" in html and "/approval/success.txt" in html
        if not row.get("ok"):
            continue
        if method == "sendRichMessage" and read:
            sends.append((index, result["message_id"]))
        elif method == "editMessageText" and read and "Result" in html:
            edits.append((index, result["message_id"]))
        elif method == "sendRichMessage" and "Task Completed" in html and "AGY_TOOL_SUCCESS_881B" in html:
            replies.append(index)

assert len(sends) == len(edits) == len(replies) == 1, (
    f"Expected one Read send, result edit and final reply. "
    f"Observed {len(sends)}, {len(edits)}, {len(replies)}"
)
(sent_at, sent_id), (edited_at, edited_id) = sends[0], edits[0]
assert sent_id == edited_id, "The result edit targeted a different message"
assert sent_at < edited_at < replies[0], "The acknowledgement order did not match the tool flow"
PY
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
pass "TC6: native read events, one ordered Telegram result edit and final reply, and tool failure"
agy_close
fi

if [ -z "${E2E_AGY_CASE:-}" ] || [ "$E2E_AGY_CASE" = TC7 ]; then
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
  agy_wait "$TIMEOUT" "Telegram read permission $choice" agy_permission_card_ready "$choice.txt"
  agy_capture "approval-$choice"
}

agy_approval allow AGY_TOOL_ALLOWED_6E4B
allow="$(agy_permission_card allow.txt)"
agy_permission_click "$allow" Allow '✅ allow' "$AGY_EVIDENCE/tc7-read-allow-callback.jsonl"
agy_expect_tg 'Task Completed.*AGY_TOOL_ALLOWED_6E4B'
agy_idle
agy_permission_receipts "$AGY_EVIDENCE/tc7-read-allow-telegram.jsonl" "$allow" allow "$work/allow.txt" Read permissions

agy_approval deny AGY_TOOL_DENIED_53A8
deny="$(agy_permission_card deny.txt)"
agy_permission_click "$deny" Deny '✅ deny' "$AGY_EVIDENCE/tc7-read-deny-callback.jsonl"
agy_idle
agy_permission_receipts "$AGY_EVIDENCE/tc7-read-deny-telegram.jsonl" "$deny" deny "$work/deny.txt" Read permissions
[ "$(agy_text_count PLANNER_RESPONSE AGY_TOOL_DENIED_53A8)" = 0 ] ||
  fail "TC7: a denied tool read the file"

agy_approval interrupt AGY_TOOL_INTERRUPTED_48AB
interrupted="$(agy_permission_card interrupt.txt)"
agy_update "/bot_perm_plan"
agy_expect_tg 'Switch failed.*resolve any open approval'
agy_view_has 'interrupt.txt' && ! agy_view_has 'plan ·' ||
  fail "TC7: permission-mode request changed the active approval or mode"
agy_update "/t"
agy_expect_tg 'Escape sent'
agy_idle
agy_wait "$TIMEOUT" "Telegram froze the interrupted read" agy_permission_frozen "$interrupted"
agy_permission_replays "$interrupted" "$AGY_EVIDENCE/tc7-read-interrupt"
agy_permission_receipts "$AGY_EVIDENCE/tc7-read-interrupt-telegram.jsonl" "$interrupted" cancel "$work/interrupt.txt" Read permissions
agy_idle
[ "$(agy_text_count PLANNER_RESPONSE AGY_TOOL_INTERRUPTED_48AB)" = 0 ] ||
  fail "TC7: replaying the stale approval resumed the cancelled tool"
agy_mode default '\? for shortcuts'
agy_turn "Reply with exactly AGY_APPROVAL_RECOVERED. Do not use any tools." AGY_APPROVAL_RECOVERED
pass "TC7: native modes changed in place, approval blocked switching, allow/deny/interrupt and stale replay checked"
agy_close
jq '.toolPermission="always-proceed"' "$AGY_CONFIG/settings.json" > "$AGY_CONFIG/settings.json.next"
mv "$AGY_CONFIG/settings.json.next" "$AGY_CONFIG/settings.json"
fi

if [ -z "${E2E_AGY_CASE:-}" ] || [ "$E2E_AGY_CASE" = TC7_COMMANDS ] || [ "$E2E_AGY_CASE" = TC7_MANUAL ]; then
work="$AGY_EVIDENCE/command-approval"
mkdir -p "$work"
automatic_command="touch $work/automatic.marker"
jq --arg command "command($automatic_command)" --arg outside "unsandboxed($automatic_command)" \
  '.toolPermission="request-review" | .permissions.allow=[$command,$outside]' \
  "$AGY_CONFIG/settings.json" > "$AGY_CONFIG/settings.json.next"
mv "$AGY_CONFIG/settings.json.next" "$AGY_CONFIG/settings.json"
agy_launch command-permissions "$work" 'agy --model deepseek-flash --sandbox'
agy_turn 'Reply exactly AGY_COMMAND_PERMISSION_READY. Do not use any tools.' AGY_COMMAND_PERMISSION_READY
command_session="$(agy_conversation)"
command_pid="$(agy_pid)"
command_target="$AGY_PANE"
cp "$AGY_CONFIG/settings.json" "$work/settings-before-commands.json"
agy_update '/bot_perm_status'
agy_expect_tg 'Current mode: default'
agy_tg_window > "$work/mode-before-approval-telegram.jsonl"

# This observer reads only the test process and GetCascadeTrajectory. It never submits a decision.
agy_command_snapshot() {
  local label="$1" expected="$2"
  [ "$(agy_pid)" = "$command_pid" ] && [ "$(agy_conversation)" = "$command_session" ] &&
    [ "$AGY_PANE" = "$command_target" ] || fail "TC7_COMMANDS: the native process, pane or conversation changed"
  python3 - "$LOG_FILE" "$AGY_BEGIN" "$command_pid" "$command_session" "$command_target" \
    "$command_line" "$work" "$command_case" "$label" "$expected" <<'PY'
import json
from pathlib import Path
import re
import sys
import urllib.request

log, offset, pid, session, pane, command, work, case, label, expected = sys.argv[1:]
hooks = []
for line in Path(log).read_text().splitlines()[int(offset):]:
    if "Raw hook payload [PreToolUse]: " not in line:
        continue
    hook = json.loads(line.split("Raw hook payload [PreToolUse]: ", 1)[1])
    if (hook.get("session_id") == session and hook.get("tmux_target", "").partition("@")[0] == pane
            and hook.get("tool_input", {}).get("command") == command):
        hooks.append(hook)
assert len(hooks) == 1, "Expected exactly one real PreToolUse for the command"
hook = hooks[0]
process = Path("/proc") / pid
environment = dict(entry.split(b"=", 1) for entry in process.joinpath("environ").read_bytes().split(b"\0") if b"=" in entry)
token = environment.get(b"ANTIGRAVITY_SERVER_CSRF_TOKEN", b"").decode()
native_log = environment.get(b"TG_CLI_AGY_LOG_FILE", b"").decode()
assert token and native_log, "Product native API bootstrap is missing"
log_pid, port = None, None
for line in Path(native_log).read_text().splitlines():
    match = re.search(r"Starting language server process with pid (\d+)(?:\s|$)", line)
    if match:
        log_pid = match[1]
    match = re.search(r"Language server listening on random port at (\d+) for HTTP(?:\s|$)", line)
    if match and log_pid == pid:
        port = int(match[1])
        break
assert port and 0 < port < 65536, "Missing HTTP listener for the test process"
request = urllib.request.Request(
    f"http://127.0.0.1:{port}/exa.language_server_pb.LanguageServerService/GetCascadeTrajectory",
    data=json.dumps({"cascadeId": session}).encode(),
    headers={"Content-Type": "application/json", "x-codeium-csrf-token": token},
)
with urllib.request.build_opener(urllib.request.ProxyHandler({})).open(request, timeout=3) as response:
    trajectory = json.load(response)["trajectory"]
step = trajectory["steps"][hook["index"]]
permission = step.get("requestedInteraction", {}).get("permission")
resource = {"action": "unsandboxed", "target": command}
matching_responses = [
    interaction["response"]["permission"]
    for interaction in step.get("completedInteractions", [])
    if interaction.get("request", {}).get("permission", {}).get("resource") == resource
    and interaction.get("response", {}).get("trajectoryId") == trajectory["trajectoryId"]
    and interaction.get("response", {}).get("stepIndex") == hook["index"]
    and isinstance(interaction.get("response", {}).get("permission"), dict)
]
Path(work, f"{case}-{label}-native.json").write_text(
    json.dumps({"pid": pid, "hook": hook, "trajectory_id": trajectory["trajectoryId"], "step": step,
                "matching_permission_responses": matching_responses}) + "\n"
)
status = step.get("status")
error = step.get("error") or {}
details = f"status={status!r}, error={step.get('error')!r}, matching_permission_responses={matching_responses!r}"
assert hook["tool_input"]["BypassSandbox"] is True and hook["tool_name"] == "Bash", ("Wrong native tool or sandbox request", details)
assert hook["tool_use_id"], ("Missing real native tool ID", details)
assert trajectory["cascadeId"] == session and trajectory["trajectoryId"], ("Wrong native trajectory", details)
tool = step.get("metadata", {}).get("toolCall", {})
if tool:
    assert tool["id"] == hook["tool_use_id"] and tool["name"] == "run_command", ("Native tool identity changed", details)
    arguments = json.loads(tool["argumentsJson"])
    assert arguments["CommandLine"] == command and arguments["BypassSandbox"] is True, ("Native command arguments changed", details)
if expected == "waiting":
    assert tool and status == "CORTEX_STEP_STATUS_WAITING" and permission, ("Missing actual native permission wait", details)
    assert permission["resource"] == resource and not matching_responses, ("Wrong resource or an early native decision", details)
elif expected in ("done", "allowed"):
    assert status == "CORTEX_STEP_STATUS_DONE" and step["runCommand"].get("exitCode", 0) == 0, ("Native command did not finish successfully", details)
    if expected == "allowed":
        assert tool and not permission and len(matching_responses) == 1 and matching_responses[0].get("allow") is True, (
            "Expected one explicit Allow on this trajectory, step and resource", details
        )
elif expected == "denied":
    assert status in ("CORTEX_STEP_STATUS_ERROR", "CORTEX_STEP_STATUS_CANCELED") and not permission, ("Native rejection did not terminate the command", details)
    assert len(matching_responses) == 1 and (
        matching_responses[0].get("allow") is False
        or ("allow" not in matching_responses[0] and matching_responses[0].get("scope") == "PERMISSION_SCOPE_ONCE")
    ), ("Native one-time Deny response missing or allowed", details)
elif expected == "manual-denied":
    assert tool and not permission, ("Native menu denial left a pending permission or lost its tool", details)
    assert sum("permission" in interaction.get("response", {})
               for interaction in step.get("completedInteractions", [])) == len(matching_responses), (
        "Native menu denial returned a permission response for the wrong trajectory, step or resource", details
    )
    if status == "CORTEX_STEP_STATUS_CANCELED":
        assert not matching_responses, ("A permission response contradicted native menu cancellation", details)
    else:
        assert status == "CORTEX_STEP_STATUS_ERROR", ("Native menu denial did not terminate the command", details)
        assert any("user denied permission" in error.get(field, "") and command in error.get(field, "")
                   for field in ("shortError", "fullError")), ("Expected a permission denial for this command", details)
        assert len(matching_responses) <= 1 and all("allow" not in response for response in matching_responses), (
            "Native menu denial returned multiple responses or an explicit allow field", details
        )
else:
    assert expected == "cancelled" and status == "CORTEX_STEP_STATUS_CANCELED" and not permission, (
        "Native command did not enter the cancelled state", details
    )
    assert not matching_responses, ("An explicit native permission response contradicted cancellation", details)
waiting_snapshot = Path(work, f"{case}-waiting-native.json")
if expected == "manual-denied":
    assert waiting_snapshot.exists(), ("Missing the waiting snapshot for native menu denial", details)
if label != "waiting" and waiting_snapshot.exists():
    before = json.loads(waiting_snapshot.read_text())
    assert before["trajectory_id"] == trajectory["trajectoryId"] and before["hook"]["tool_use_id"] == hook["tool_use_id"], ("Approval identity changed", details)
    if expected == "manual-denied":
        assert before["hook"]["index"] == hook["index"] and (
            before["step"]["requestedInteraction"]["permission"]["resource"] == resource
        ), ("Native menu denial changed the waiting step or permission resource", details)
PY
}

agy_command_request() {
  command_case="$1"
  command_line="${2:-touch $work/$1.marker}"
  agy_idle
  agy_mark
  agy_update "Use run_command exactly once with CommandLine exactly '$command_line', BypassSandbox=true, WaitMsBeforeAsync=10000. If it succeeds or is denied, reply exactly AGY_COMMAND_${command_case}_DONE. Do not retry or use other tools."
  agy_wait 40 "native command approval $command_case" agy_permission_card_ready "$work/"
  command_card="$(agy_permission_card "$work/")"
  printf '%s\n' "$command_card" > "$work/$command_case-card.json"
  agy_capture "command-$command_case-four-options"
  agy_view_has '1\. Yes, run command' && agy_view_has '4\. No, cancel' ||
    fail "TC7_COMMANDS: the command did not reach the real four-option native approval"
  agy_command_snapshot waiting waiting
}

agy_command_receipts() {
  local expected="$1" decision="${2:-}"
  agy_permission_receipts "$work/$command_case-telegram.jsonl" "${command_card:-}" "$expected" \
    "$command_line" Bash command-permissions
  tail -n "+$((AGY_BEGIN + 1))" "$LOG_FILE" > "$work/$command_case.log"
  if [ "$expected" = automatic ]; then
    return
  fi
  local message tool_id observed
  message="$(jq -er '.result.message_id' <<< "$command_card")"
  tool_id="$(jq -er '.hook.tool_use_id' "$work/$command_case-waiting-native.json")"
  [ "$(rg -Fc "Antigravity approval sent: chat=$AGY_CHAT topic=$AGY_TOPIC msg_id=$message tool_use_id=$tool_id" \
    "$work/$command_case.log")" = 1 ] || fail "Telegram card did not match exactly one native tool ID"
  observed="$(awk -v key="Antigravity approval decided: session=$command_session tool_use_id=$tool_id decision=" '
    index($0, key) {print substr($0, index($0, key) + length(key))}
  ' "$work/$command_case.log")"
  [ "$observed" = "$decision" ] || fail "Unexpected native API decision(s) for $command_case: $observed"
}
fi

# Give each tested input its own real Telegram message and receipt-reaction identity.
agy_manual_update() {
  local label="$1" text="$2" input="$work/$1-input-telegram.json"
  agy_telegram sendMessage "$(jq -n --argjson chat "$AGY_CHAT" --argjson topic "$AGY_TOPIC" --arg text "$text" \
    '{chat_id:$chat,message_thread_id:$topic,text:$text}')" > "$input"
  jq -e --arg text "$text" '.ok and .result.message_id > 0 and .result.text == $text' "$input" >/dev/null
  agy_update "$text" "$(jq -c '.result | {msg_id:.message_id}' "$input")"
}

agy_manual_evidence() {
  local label="$1" input="$2" count="$3" reply="$4" next_prompt="${5:-}"
  agy_tg_window > "$work/$label-telegram.jsonl"
  tail -n "+$((AGY_BEGIN + 1))" "$LOG_FILE" > "$work/$label.log"
  cp "$(agy_transcript)" "$work/$label-transcript.jsonl"
  python3 - "$work" "$label" "$input" "$count" "$reply" "$next_prompt" \
    "$AGY_CHAT" "$AGY_TOPIC" "$command_session" <<'PY' > "$work/$label-input-proof.json"
import json
from pathlib import Path
import sys

work, label, text, count, reply, next_prompt, chat, topic, session = sys.argv[1:]
work, count = Path(work), int(count)
sent = json.loads(work.joinpath(f"{label}-input-telegram.json").read_text())["result"]
assert sent["chat"]["id"] == int(chat) and sent["message_thread_id"] == int(topic)
message = sent["message_id"]
rows = [json.loads(line) for line in work.joinpath(f"{label}-telegram.jsonl").read_text().splitlines()]
records = [json.loads(line) for line in work.joinpath(f"{label}-transcript.jsonl").read_text().splitlines()]

def prompt(record):
    content = record.get("content", "")
    if "<USER_REQUEST>" in content:
        content = content.split("<USER_REQUEST>", 1)[1].split("</USER_REQUEST>", 1)[0]
    return content.strip()

inputs = [row for row in records if row["type"] == "USER_INPUT" and prompt(row) == text]
assert len(inputs) == count, "The digit was submitted as a model prompt an unexpected number of times"
other_digit = "4" if text == "1" else "1"
assert not any(row["type"] == "USER_INPUT" and prompt(row) == other_digit for row in records), "A menu digit became a model prompt"
lines = work.joinpath(f"{label}.log").read_text().splitlines()
hooks, boundary = [], len(lines)
for index, line in enumerate(lines):
    if "Raw hook payload [" not in line:
        continue
    event, payload = line.split("Raw hook payload [", 1)[1].split("]: ", 1)
    hook = json.loads(payload)
    if hook.get("session_id") != session:
        continue
    hooks.append((event, hook))
    if next_prompt and event == "PreInvocation" and hook.get("prompt") == next_prompt:
        boundary = min(boundary, index)
invocations = [hook for event, hook in hooks if event == "PreInvocation" and hook.get("prompt") == text]
turns = sorted({hook["turn_id"] for hook in invocations})
assert len(turns) == count, "The digit did not have the expected native model-turn identity"
if count:
    assert turns == [f"{inputs[0]['step_index']}/{inputs[0]['created_at']}"], "The input and native invocation belonged to different turns"
else:
    assert not any(hook.get("prompt") in ("1", "4") for _, hook in hooks), "A native hook reported a menu digit as a model prompt"

finals = []
for row in rows:
    result, request = row.get("result"), row.get("request") or {}
    if row["method"] != "sendRichMessage" or not row.get("ok") or not isinstance(result, dict):
        continue
    html = request.get("rich_message", {}).get("html", "")
    if reply and "Task Completed" in html and reply in html:
        assert row["http"] == 200 and result["chat"]["id"] == int(chat)
        assert int(result.get("message_thread_id") or request["message_thread_id"]) == int(topic)
        finals.append(result["message_id"])
if reply:
    assert len(finals) == 1, "The input did not produce exactly one real Telegram final receipt"

# Keep the reaction state before the queued model prompt can clear earlier acknowledgements.
if next_prompt:
    assert boundary < len(lines), "The queued prompt never reached a native PreInvocation"
    assert sum(row["type"] == "USER_INPUT" and prompt(row) == next_prompt for row in records) == 1
work.joinpath(f"{label}-before-next-prompt.log").write_text("\n".join(lines[:boundary]) + "\n")
reaction_events = []
for index, line in enumerate(lines):
    if "] [DEBUG] TG API: " not in line:
        continue
    row = json.loads(line.split("] [DEBUG] TG API: ", 1)[1])
    request = row.get("request") or {}
    if row["method"] == "setMessageReaction" and str(request.get("chat_id")) == chat:
        reaction_events.append((index, row))

def successful_reactions(receipts):
    return [row for row in receipts if row.get("http") == 200 and row.get("ok") is True and row.get("result") is True]

def has_writing(reaction):
    return any(item.get("emoji") == "✍" for item in reaction)

reactions = [row for index, row in reaction_events if index < boundary and row["request"].get("message_id") == message]
work.joinpath(f"{label}-input-reactions.jsonl").write_text("".join(json.dumps(row) + "\n" for row in reactions))
successful = successful_reactions(reactions)
last_reaction = successful[-1]["request"]["reaction"] if successful else None
added = [index for index, row in enumerate(successful) if has_writing(row["request"]["reaction"])]
cleared = [index for index, row in enumerate(successful) if row["request"]["reaction"] == []]
proof = {"input_message_id": message, "text": text, "native_inputs": len(inputs),
         "native_turns": turns, "final_message_ids": finals, "reaction_receipts": len(reactions),
         "next_prompt_boundary": bool(next_prompt), "last_successful_reaction": last_reaction,
         "reaction_add_http200": len(added), "reaction_clear_http200": len(cleared),
         "writing_reaction_remains": has_writing(last_reaction) if last_reaction is not None else None}
if next_prompt:
    queued = json.loads(work.joinpath("pending-long-text-input-telegram.json").read_text())["result"]
    queued_message = queued["message_id"]
    assert queued_message != message and queued["text"] == next_prompt
    assert queued["chat"]["id"] == int(chat) and queued["message_thread_id"] == int(topic)
    queued_reactions = [row for _, row in reaction_events if row["request"].get("message_id") == queued_message]
    queued_before = successful_reactions([row for index, row in reaction_events
                                         if index < boundary and row["request"].get("message_id") == queued_message])
    work.joinpath(f"{label}-queued-input-reactions.jsonl").write_text("".join(json.dumps(row) + "\n" for row in queued_reactions))
    queued_last = queued_before[-1]["request"]["reaction"] if queued_before else None
    proof.update({"queued_input_message_id": queued_message,
                  "queued_last_reaction_before_native_start": queued_last,
                  "queued_early_clear_http200": sum(row["request"]["reaction"] == [] for row in queued_before)})
print(json.dumps(proof), flush=True)
if count == 0:
    assert added and cleared and min(added) < max(cleared) and last_reaction == [], "The manual input reaction was not added and cleared successfully before the next model prompt"
    if next_prompt:
        assert queued_last is not None and has_writing(queued_last), "The queued message lost its receipt reaction before its native prompt started"
        assert not any(row["request"]["reaction"] == [] for row in queued_before), "Clearing the manual input also cleared the queued message too early"
PY
}

if [ -z "${E2E_AGY_CASE:-}" ] || [ "$E2E_AGY_CASE" = TC7_COMMANDS ] || [ "$E2E_AGY_CASE" = TC7_MANUAL ]; then
if [ "${E2E_AGY_CASE:-}" != TC7_MANUAL ]; then
once_command="echo AGY_ALLOW_ONCE >> $work/allow.marker"
agy_command_request allow "$once_command"
first_command_card="$command_card"
test ! -e "$work/allow.marker" || fail "TC7_COMMANDS: command ran before approval"
agy_update 'Reply exactly AGY_COMMAND_QUEUED_AFTER_APPROVAL. Do not use any tools.'
agy_expect_tg 'Queued.*AGY_COMMAND_QUEUED_AFTER_APPROVAL'
[ "$(agy_text_count USER_INPUT AGY_COMMAND_QUEUED_AFTER_APPROVAL)" = 0 ] ||
  fail "TC7_COMMANDS: a queued message entered the native conversation during approval"
agy_command_snapshot queued waiting
agy_update '/bot_perm_plan'
agy_expect_tg 'Switch failed.*resolve any open approval'
agy_command_snapshot mode-blocked waiting
[ "$(agy_text_count USER_INPUT AGY_COMMAND_QUEUED_AFTER_APPROVAL)" = 0 ] &&
  test ! -e "$work/allow.marker" || fail "TC7_COMMANDS: input or command ran while approval remained pending"
agy_permission_click "$command_card" Allow '✅ allow' "$work/allow-callback.jsonl"
agy_expect_tg 'Task Completed.*AGY_COMMAND_allow_DONE'
agy_expect_tg 'Task Completed.*AGY_COMMAND_QUEUED_AFTER_APPROVAL'
agy_idle
[ "$(wc -l < "$work/allow.marker")" = 1 ] && [ "$(cat "$work/allow.marker")" = AGY_ALLOW_ONCE ] ||
  fail "TC7_COMMANDS: Allow did not execute the command exactly once"
[ "$(agy_text_count USER_INPUT AGY_COMMAND_QUEUED_AFTER_APPROVAL)" = 1 ] ||
  fail "TC7_COMMANDS: queued input was not released exactly once after approval"
agy_command_snapshot allowed allowed
agy_update '/bot_perm_status'
agy_expect_tg 'Current mode: default'
agy_wait "$TIMEOUT" "Telegram froze the allowed command" agy_permission_frozen "$command_card"
agy_permission_replays "$command_card" "$work/allow"
agy_command_snapshot stale-rejected allowed
[ "$(wc -l < "$work/allow.marker")" = 1 ] || fail "TC7_COMMANDS: replay executed the allowed command"
agy_command_receipts allow allow > "$work/allow-receipts-proof.json"
pass "TC7_COMMANDS: real Telegram Allow executes once, pending text queues, and mode switching remains blocked"

rm "$work/allow.marker"
agy_command_request repeat "$once_command"
test ! -e "$work/allow.marker" || fail "TC7_COMMANDS: allowing once authorized the repeated command"
jq -es '.[0].hook.tool_use_id != .[1].hook.tool_use_id and .[0].hook.index != .[1].hook.index' \
  "$work/allow-waiting-native.json" "$work/repeat-waiting-native.json" >/dev/null ||
  fail "TC7_COMMANDS: repeating a command reused its native tool identity"
[ "$(jq -r '.result.message_id' <<< "$first_command_card")" != "$(jq -r '.result.message_id' <<< "$command_card")" ] ||
  fail "TC7_COMMANDS: repeated command reused the old Telegram approval card"
repeat_offset="$(wc -l < "$LOG_FILE")"
first_message="$(jq -er '.result.message_id' <<< "$first_command_card")"
agy_permission_click "$first_command_card" Allow Expired "$work/repeat-old-shared-callback.jsonl"
# An upgrade may leave a legacy button on an existing message.
legacy_card="$(jq -c '.result.reply_markup.inline_keyboard = [[
  {"text":"Allow", "callback_data":"\fagy_perm|0123456789abcdef01234567|allow"}
]]' <<< "$first_command_card")"
agy_permission_click "$legacy_card" Allow Expired "$work/repeat-old-legacy-callback.jsonl"
agy_permission_no_edit_since "$repeat_offset" "$first_message"
agy_permission_no_edit_since "$repeat_offset" "$(jq -er '.result.message_id' <<< "$command_card")"
first_tool="$(jq -er '.hook.tool_use_id' "$work/allow-waiting-native.json")"
if tail -n "+$((repeat_offset + 1))" "$LOG_FILE" |
  rg -F "Antigravity approval decided: session=$command_session tool_use_id=$first_tool decision=" >/dev/null; then
  fail "TC7_COMMANDS: replay submitted another decision for the first native tool"
fi
agy_command_snapshot stale-rejected waiting
test ! -e "$work/allow.marker" || fail "TC7_COMMANDS: stale Allow executed the new command"
agy_permission_click "$command_card" Deny '✅ deny' "$work/repeat-callback.jsonl"
agy_expect_tg 'Task Completed.*AGY_COMMAND_repeat_DONE'
agy_idle
test ! -e "$work/allow.marker" || fail "TC7_COMMANDS: Deny executed the repeated command"
agy_command_snapshot denied denied
agy_wait "$TIMEOUT" "Telegram froze the denied command" agy_permission_frozen "$command_card"
agy_permission_replays "$command_card" "$work/repeat"
agy_command_snapshot denied-replayed denied
test ! -e "$work/allow.marker" || fail "TC7_COMMANDS: replay executed the denied command"
agy_command_receipts deny deny > "$work/repeat-receipts-proof.json"
pass "TC7_COMMANDS: the same command requires new approval, old Allow cannot resolve it, and real Telegram Deny prevents execution"

agy_command_request button-cancel
agy_permission_click "$command_card" '❌ Cancel' '❌ Cancelled' "$work/button-cancel-callback.jsonl"
agy_idle
agy_command_snapshot button-cancelled cancelled
agy_wait "$TIMEOUT" "Telegram froze the cancelled command" agy_permission_frozen "$command_card"
agy_permission_replays "$command_card" "$work/button-cancel"
agy_command_snapshot cancelled-replayed cancelled
test ! -e "$work/button-cancel.marker" || fail "TC7_COMMANDS: the Cancel button or its replay executed the command"
agy_command_receipts cancel cancel > "$work/button-cancel-receipts-proof.json"
pass "TC7_COMMANDS: Telegram Cancel ends the native command and freezes the original approval card"

agy_command_request interrupt
agy_update '/t'
agy_expect_tg 'Escape sent'
agy_idle
agy_command_snapshot interrupted cancelled
agy_wait "$TIMEOUT" "Telegram froze the command cancelled with /t" agy_permission_frozen "$command_card"
agy_permission_replays "$command_card" "$work/interrupt"
agy_command_snapshot cancelled-replayed cancelled
test ! -e "$work/interrupt.marker" || fail "TC7_COMMANDS: /t or a replay executed the pending command"
agy_command_receipts cancel cancel > "$work/interrupt-receipts-proof.json"
agy_turn 'Reply exactly AGY_COMMAND_AFTER_INTERRUPT. Do not use any tools.' AGY_COMMAND_AFTER_INTERRUPT
[ "$(agy_pid)" = "$command_pid" ] && [ "$(agy_conversation)" = "$command_session" ] ||
  fail "TC7_COMMANDS: /t replaced the native process or conversation"
pass "TC7_COMMANDS: real /t cancels native command approval and the same conversation continues"

agy_command_request native-cancel
agy_update '/bot_escape'
agy_expect_tg 'Escape sent'
agy_idle
test ! -e "$work/native-cancel.marker" || fail "TC7_COMMANDS: raw native cancellation executed the command"
agy_command_snapshot native-cancelled cancelled
agy_wait "$TIMEOUT" "native cancellation froze its Telegram card before stale replay" agy_permission_frozen "$command_card"
agy_permission_replays "$command_card" "$work/native-cancel"
agy_command_snapshot stale-rejected cancelled
test ! -e "$work/native-cancel.marker" || fail "TC7_COMMANDS: replay executed the cancelled command"
agy_command_receipts closed > "$work/native-cancel-receipts-proof.json"
pass "TC7_COMMANDS: raw native cancellation freezes the old Telegram card and rejects its Allow button"

command_case=automatic
command_line="$automatic_command"
agy_turn "Use run_command exactly once with CommandLine exactly '$command_line', BypassSandbox=true, WaitMsBeforeAsync=10000. Reply exactly AGY_COMMAND_AUTOMATIC_DONE. Do not retry or use other tools." AGY_COMMAND_AUTOMATIC_DONE
test -f "$work/automatic.marker" || fail "TC7_COMMANDS: the exact native grants did not execute their command"
agy_command_snapshot automatic done
agy_command_receipts automatic > "$work/automatic-receipts-proof.json"
pass "TC7_COMMANDS: exact command and unsandboxed grants execute without an unnecessary Telegram approval"
fi

agy_command_request manual-allow "echo AGY_MANUAL_ALLOW_ONCE >> $work/manual-allow.marker"
test ! -e "$work/manual-allow.marker" || fail "TC7_MANUAL: command ran before native approval"
manual_queued_prompt='Reply exactly AGY_MANUAL_QUEUED_AFTER_APPROVAL. Do not use any tools.'
agy_manual_update pending-long-text "$manual_queued_prompt"
agy_expect_tg 'Queued.*AGY_MANUAL_QUEUED_AFTER_APPROVAL'
[ "$(agy_text_count USER_INPUT AGY_MANUAL_QUEUED_AFTER_APPROVAL)" = 0 ] ||
  fail "TC7_MANUAL: long text entered the native conversation during approval"
agy_command_snapshot text-queued waiting
agy_manual_update manual-allow '1'
agy_expect_tg 'Task Completed.*AGY_COMMAND_manual-allow_DONE'
agy_expect_tg 'Task Completed.*AGY_MANUAL_QUEUED_AFTER_APPROVAL'
agy_idle
[ "$(wc -l < "$work/manual-allow.marker")" = 1 ] &&
  [ "$(cat "$work/manual-allow.marker")" = AGY_MANUAL_ALLOW_ONCE ] ||
  fail "TC7_MANUAL: native 1 did not append exactly one marker line"
[ "$(agy_text_count USER_INPUT AGY_MANUAL_QUEUED_AFTER_APPROVAL)" = 1 ] ||
  fail "TC7_MANUAL: long pending text was not released exactly once"
agy_command_snapshot manual-allowed allowed
agy_wait "$TIMEOUT" "manual Allow froze its Telegram card" agy_permission_frozen "$command_card"
agy_permission_replays "$command_card" "$work/manual-allow"
agy_command_snapshot stale-rejected allowed
[ "$(wc -l < "$work/manual-allow.marker")" = 1 ] || fail "TC7_MANUAL: stale Allow executed the command again"
agy_command_receipts allow > "$work/manual-allow-receipts-proof.json"
agy_manual_evidence manual-allow '1' 0 AGY_COMMAND_manual-allow_DONE "$manual_queued_prompt"
pass "TC7_MANUAL: Telegram 1 executes the real four-option command once, long text queues once, and the old card expires"

agy_command_request manual-deny "echo AGY_MANUAL_DENY_UNEXPECTED >> $work/manual-deny.marker"
test ! -e "$work/manual-deny.marker" || fail "TC7_MANUAL: rejected command ran before approval"
agy_manual_update manual-deny '4'
agy_idle
test ! -e "$work/manual-deny.marker" || fail "TC7_MANUAL: native 4 executed the rejected command"
agy_command_snapshot manual-denied manual-denied
agy_wait "$TIMEOUT" "manual Deny froze its Telegram card" agy_permission_frozen "$command_card"
agy_permission_replays "$command_card" "$work/manual-deny"
agy_command_snapshot stale-rejected manual-denied
test ! -e "$work/manual-deny.marker" || fail "TC7_MANUAL: stale Allow executed the rejected command"
agy_command_receipts closed > "$work/manual-deny-receipts-proof.json"
agy_manual_evidence manual-deny '4' 0 ''
pass "TC7_MANUAL: Telegram 4 rejects the real command, the old card expires, and neither menu digit becomes a model prompt"

agy_turn 'For the next user message consisting only of 1, reply exactly AGY_MANUAL_TEXT_ONE_DONE and do not use tools. For this message, reply exactly AGY_MANUAL_TEXT_ONE_READY.' AGY_MANUAL_TEXT_ONE_READY
agy_mark
agy_manual_update ordinary-one '1'
agy_expect_tg 'Task Completed.*AGY_MANUAL_TEXT_ONE_DONE'
agy_idle
agy_wait 15 "registered idle after ordinary 1" agy_registered_idle "$command_session"
[ "$(agy_pid)" = "$command_pid" ] && [ "$(agy_conversation)" = "$command_session" ] ||
  fail "TC7_MANUAL: ordinary 1 changed the native process or conversation"
agy_manual_evidence ordinary-one '1' 1 AGY_MANUAL_TEXT_ONE_DONE
pass "TC7_MANUAL: ordinary 1 in an empty composer submits once and receives one real Telegram final"

cmp "$AGY_CONFIG/settings.json" "$work/settings-before-commands.json" ||
  fail "TC7_COMMANDS: a one-time decision changed the persisted native permission policy"
agy_close
jq '.toolPermission="always-proceed" | del(.permissions.allow)' "$AGY_CONFIG/settings.json" > "$AGY_CONFIG/settings.json.next"
mv "$AGY_CONFIG/settings.json.next" "$AGY_CONFIG/settings.json"
fi

if [ -z "${E2E_AGY_CASE:-}" ] || [ "$E2E_AGY_CASE" = TC7_NO_CONNECTION ]; then
work="$AGY_EVIDENCE/direct-command-approval"
mkdir -p "$work"
first_grant="touch $work/first.marker"
second_grant="touch $work/second.marker"
jq --arg work "$work" --arg first "$first_grant" --arg second "$second_grant" '
  .toolPermission = "request-review"
  | .trustedWorkspaces = ((.trustedWorkspaces // []) + [$work] | unique)
  | .permissions.allow = ["command(\($first))", "unsandboxed(\($first))", "command(\($second))", "unsandboxed(\($second))"]
' "$AGY_CONFIG/settings.json" > "$AGY_CONFIG/settings.json.next"
mv "$AGY_CONFIG/settings.json.next" "$AGY_CONFIG/settings.json"

$TMUX_TEST new-session -d -s direct-approval -c "$work"
AGY_PANE="$(agy_session_pane direct-approval)"
$TMUX_TEST send-keys -t "$AGY_PANE" 'exec env -u ANTIGRAVITY_SERVER_CSRF_TOKEN -u TG_CLI_AGY_LOG_FILE agy --model deepseek-flash --sandbox' Enter
agy_idle
command_pid="$(agy_pid)"
test -n "$command_pid" && test -r "/proc/$command_pid/environ" ||
  fail "TC7_NO_CONNECTION: cannot inspect the isolated native process"
if grep -zqE '^(ANTIGRAVITY_SERVER_CSRF_TOKEN|TG_CLI_AGY_LOG_FILE)=' "/proc/$command_pid/environ"; then
  fail "TC7_NO_CONNECTION: direct process unexpectedly has the managed connection environment"
fi
agy_api session/list | jq -e --arg target "$(agy_pane_target)" '.sessions | any(.target == $target)' >/dev/null ||
  fail "TC7_NO_CONNECTION: the direct pane was not adopted"
agy_mark
agy_update '/bot_name direct-approval'
agy_expect_tg 'Session named.*direct-approval'
agy_update '/bot_bind direct-approval'
agy_expect_tg 'Bound to this chat'
agy_turn 'Reply exactly AGY_DIRECT_READY. Do not use any tools.' AGY_DIRECT_READY
command_session="$(agy_conversation)"

agy_mark
direct_begin="$AGY_BEGIN"
for name in first second; do
  reply="AGY_DIRECT_${name^^}_DONE"
  agy_manual_update "direct-$name" "Use run_command exactly once with CommandLine exactly 'touch $work/$name.marker', BypassSandbox=true, WaitMsBeforeAsync=10000. Reply exactly $reply. Do not retry or use other tools."
  agy_expect_tg "Task Completed.*$reply"
  agy_idle
  agy_wait 15 "registered Antigravity idle after $name" agy_registered_idle "$command_session"
  test -f "$work/$name.marker" || fail "TC7_NO_CONNECTION: native grant did not execute $name"
done

for decision in allow deny; do
  label="direct-$decision"
  marker="$work/$label.marker"
  agy_mark
  agy_update "Use run_command exactly once with CommandLine exactly 'echo AGY_DIRECT_ONCE >> $marker', BypassSandbox=true, WaitMsBeforeAsync=10000. If it succeeds or is denied, reply exactly AGY_DIRECT_${decision^^}_DONE. Do not retry or use other tools."
  agy_wait 40 "direct process native approval $decision" agy_view_has '4\. No, cancel'
  agy_view_has '1\. Yes, run command' && test ! -e "$marker" ||
    fail "TC7_NO_CONNECTION: command did not wait for a real four-option native approval"
  agy_capture "$label-waiting"
  if [ "$decision" = allow ]; then
    agy_manual_update "$label" '1'
    agy_expect_tg 'Task Completed.*AGY_DIRECT_ALLOW_DONE'
    agy_idle
    [ "$(wc -l < "$marker")" = 1 ] && [ "$(cat "$marker")" = AGY_DIRECT_ONCE ] ||
      fail "TC7_NO_CONNECTION: native 1 did not execute exactly once"
    agy_manual_evidence "$label" '1' 0 AGY_DIRECT_ALLOW_DONE
  else
    agy_manual_update "$label" '4'
    agy_idle
    test ! -e "$marker" || fail "TC7_NO_CONNECTION: native 4 executed the denied command"
    deny_message_id="$(jq -er '.result.message_id' "$work/$label-input-telegram.json")"
    agy_direct_deny_reaction_cleared() {
      agy_tg_window | jq -es --argjson chat "$AGY_CHAT" --argjson message "$1" '
        any(.[]; .method == "setMessageReaction" and .http == 200 and .ok == true
          and .result == true and (.request.chat_id | tonumber) == $chat
          and .request.message_id == $message and .request.reaction == [])
      ' >/dev/null
    }
    agy_wait 10 "Telegram cleared the native Deny input reaction" agy_direct_deny_reaction_cleared "$deny_message_id"
    agy_manual_evidence "$label" '4' 0 ''
  fi
  agy_wait 15 "registered Antigravity idle after $decision" agy_registered_idle "$command_session"
done

[ "$(agy_pid)" = "$command_pid" ] && [ "$(agy_conversation)" = "$command_session" ] ||
  fail "TC7_NO_CONNECTION: manual input changed the process or its native conversation"
AGY_BEGIN="$direct_begin"
agy_tg_window > "$work/direct-telegram.jsonl"
tail -n "+$((direct_begin + 1))" "$LOG_FILE" > "$work/direct.log"
jq -es 'all(.[]; (.request | tostring | test("Antigravity approval API unavailable|Antigravity native connection is not enabled|agy_perm\\||Permission Request") | not))' \
  "$work/direct-telegram.jsonl" >/dev/null ||
  fail "TC7_NO_CONNECTION: a background warning or approval card reached Telegram"
direct_observations="$(awk -v sid="$command_session" '
  index($0, "Antigravity approval API: session=" sid) && /Antigravity native connection is not enabled/ {
    split($0, fields, "tool_use_id="); split(fields[2], tool, " "); seen[tool[1]] = 1
  }
  END {for (id in seen) count++; print count + 0}
' "$work/direct.log")"
[ "$direct_observations" -ge 4 ] ||
  fail "TC7_NO_CONNECTION: expected observations for two granted and two manual tools"
agy_close
jq '.toolPermission="always-proceed" | del(.permissions.allow)' "$AGY_CONFIG/settings.json" > "$AGY_CONFIG/settings.json.next"
mv "$AGY_CONFIG/settings.json.next" "$AGY_CONFIG/settings.json"
pass "TC7_NO_CONNECTION: direct Antigravity logs missing connections, sends no approval warnings, and processes native 1 and 4 with Telegram receipts"
fi
