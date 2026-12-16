#!/bin/bash
set -euo pipefail
source "$(dirname "$0")/../e2e_common.sh"
source "$(dirname "$0")/agy_common.sh"

bash "$(dirname "$0")/../common/phase7_working_helpers.sh"

agy_working_present() {
  local working id
  working="$(agy_tg "$working_pattern")" || return 1
  id="$(jq -er --arg chat "$AGY_CHAT" '
    select(((.result.chat.id) | tostring) == $chat) | .result.message_id
  ' <<< "$working")" || return 1
  agy_tg_window |
    jq -es --arg chat "$AGY_CHAT" --arg id "$id" '
      all(.[]; .method != "deleteMessage" or .ok != true or .result.type != "MessagesAffectedMessages"
        or (.request.chat_id | tostring) != $chat or (.request.message_id | tostring) != $id)
    ' >/dev/null || return 1
  printf '%s\n' "$working"
}

agy_working_sample() {
  local sample="$1" waits="$2"
  agy_foreground_waited "$sample" "$waits" &&
    agy_working_present > "$AGY_FOREGROUND_DIR/$sample-working.jsonl"
}

agy_next_timed_foreground() {
  # Each command touches started when it actually begins. Wait for a fresh invocation.
  [ "$AGY_FOREGROUND_DIR/started" -nt "$AGY_FOREGROUND_DIR/first-working.txt" ] &&
    agy_working_sample second-working "$1" &&
    rg -qU '^[[:blank:]]*[⠁-⣿][[:blank:]]+Running command(\.\.\.|…)[[:blank:]]+[0-9]+[hms]([[:blank:]]*[0-9]+[hms])*[[:blank:]]*\n([[:blank:]]*└ Tip:[^\n]*\n)?[[:blank:]]*─{12,}[[:blank:]]*\n[[:blank:]]*>[[:blank:]]*\n[[:blank:]]*─{12,}[[:blank:]]*\n(([[:blank:]]*●[[:blank:]]+\[[0-9]{2}:[0-9]{2}:[0-9]{2}\][[:blank:]]+[^\n]+\n)+[[:blank:]]*─{12,}[[:blank:]]*\n)?[[:blank:]]*esc to cancel([[:blank:]]|$)' \
      "$AGY_FOREGROUND_DIR/second-working.txt"
}

agy_assert_no_idle_working_delete() {
  if awk -v offset="$AGY_BEGIN" -v route="busy status deleted chat=$AGY_CHAT topic=$AGY_TOPIC " '
    NR > offset && index($0, route) && /\(session idle\)/ { found=1 }
    END { exit !found }
  ' "$LOG_FILE"; then
    fail "TC5: Telegram cleared Working as idle before the interrupt"
  fi
}

agy_working_route_drained() {
  # A Working send awaiting a Telegram retry still has a reserved or active entry.
  jq -es --arg route "$AGY_CHAT:$AGY_TOPIC" '
    length == 1 and (.[0] | type == "object" and (has($route) | not))
  ' "$TEST_CONFIG_DIR/busy_status.json" >/dev/null 2>&1
}

# Do not release the foreground fixture before its next real tool event can exercise queue receipts.
agy_single_queued_tool() {
  python3 - "$LOG_FILE" "$AGY_BEGIN" "$AGY_CHAT" "$single_message" "$(agy_pane_target)" \
    "$id" "$single_turn" "$AGY_FOREGROUND_COMMAND" <<'PY'
import json
from pathlib import Path
import sys

log, offset, chat, message, pane, session, turn, command = sys.argv[1:]
added, queued = None, None
queue_prefix = f"safeInjectText: Antigravity busy, queued for target={pane} count="
for number, line in enumerate(Path(log).read_text().splitlines(), 1):
    if number <= int(offset):
        continue
    if "] [DEBUG] TG API: " in line:
        row = json.loads(line.split("] [DEBUG] TG API: ", 1)[1])
        request = row.get("request") or {}
        if (row["method"] == "setMessageReaction" and str(request.get("chat_id")) == chat
                and str(request.get("message_id")) == message
                and row.get("ok") is True and (row.get("result") or {}).get("type") in ("Updates", "UpdatesCombined", "UpdateShort")
                and any(item.get("emoji") == "✍" for item in request.get("reaction", []))):
            added = added or number
    if added and queue_prefix in line and line.endswith(" text=1"):
        queued = queued or number
    if queued and "Raw hook payload [PreToolUse]: " in line:
        hook = json.loads(line.split("Raw hook payload [PreToolUse]: ", 1)[1])
        if (hook.get("session_id") == session and hook.get("turn_id") == turn
                and hook.get("tool_input", {}).get("command") == command):
            print(json.dumps({"source_log": log, "added_line": added, "queued_line": queued,
                              "old_pretool_line": number, "hook": hook}))
            sys.exit(0)
sys.exit(1)
PY
}

if [ "${E2E_AGY_CASE:-}" = TC5_COMPACT ]; then
  source "$(dirname "${BASH_SOURCE[0]}")/compact.sh"
  exit
fi

if [ "${E2E_AGY_CASE:-}" = TC5_BACKGROUND ]; then
  source "$(dirname "${BASH_SOURCE[0]}")/background_tasks.sh"
  exit
fi

agy_launch queue "$AGY_EVIDENCE/queue"
working_pattern='sendMessage.*\[queue\] Working'
sleep 4
agy_tg_window > "$AGY_EVIDENCE/tc5-idle-bind.jsonl"
if agy_tg_seen "$working_pattern"; then
  fail "TC5: binding an idle Antigravity session sent Working"
fi

agy_mark
agy_start_foreground "$AGY_EVIDENCE/queue/foreground" AGY_QUEUE_INTERRUPTED
agy_expect_tg "$working_pattern"
agy_wait 20 "first live Working sample" agy_working_sample first-working 0
old_working="$(cat "$AGY_FOREGROUND_DIR/first-working-working.jsonl")"
agy_working_keyboard "$old_working" || fail "TC5: first Working message has no Interrupt button"
printf '%s\n' "$old_working" > "$AGY_EVIDENCE/tc5-working-original.json"
first_waits="$(agy_foreground_wait_count "$AGY_FOREGROUND_DIR/first-working.jsonl")"
agy_wait 25 "next live command with a timer" agy_next_timed_foreground "$((first_waits + 1))"
agy_assert_no_idle_working_delete
agy_update "/m"
agy_expect_tg 'Collecting \(0 messages\)'
agy_update 'AGY_QUEUE_FIRST: combine these lines into one instruction.'
agy_expect_tg 'Collecting \(1 messages\)'
agy_update 'AGY_QUEUE_SECOND: the previous waiting task is cancelled. Do not resume it or use tools. Reply with exactly AGY_QUEUE_RESUMED.'
agy_expect_tg 'Collecting \(2 messages\)'
queue_start="$(wc -l < "$LOG_FILE")"
agy_click "$(agy_tg 'Collecting \(2 messages\)')" Submit
queued_preview() {
  AGY_BEGIN="$queue_start" agy_tg '⏳ Queued' | jq -ec 'select(.result.message_id > 0)'
}
agy_wait 20 "queue preview" queued_preview > "$AGY_EVIDENCE/tc5-queued.json"
jq -e '.result.text | test("AGY_QUEUE_FIRST.*AGY_QUEUE_SECOND"; "m")' "$AGY_EVIDENCE/tc5-queued.json" >/dev/null ||
  fail "TC5: queue preview lost or reordered merged input"
old_working_id="$(jq -er '.result.message_id' <<< "$old_working")"
agy_wait 25 "Working re-float retains button" agy_working_replaced queue "$old_working_id" ||
  fail "TC5: Working did not re-float with its Interrupt button"
agy_working_message queue > "$AGY_EVIDENCE/tc5-working-refloated.json"
agy_expect_expired_working "$old_working" "TC5: re-floated Working message did not expire"
agy_wait 10 "foreground still working after expired click" agy_foreground_busy stale-working-did-not-interrupt ||
  fail "TC5: stale Working button interrupted the native session"
id="$(agy_conversation)"
stops="$(agy_hook_count "$id" Stop)"
[ ! -e "$AGY_FOREGROUND_DIR/prince-arrived" ] && [ "$stops" = 0 ] && ! agy_tg_seen 'Task Completed' ||
  fail "TC5: the foreground task finished before the interrupt"
agy_wait 20 "live foreground command before interrupt" agy_working_sample before-interrupt 0
agy_assert_no_idle_working_delete
[ "$(agy_text_count USER_INPUT AGY_QUEUE_FIRST)" = 0 ] ||
  fail "TC5: the merged message reached Antigravity before the interrupt"
agy_interrupt_working queue > "$AGY_EVIDENCE/tc5-working-interrupted.json" ||
  fail "TC5: current Working button did not interrupt"
agy_expect_tg 'Task Completed.*AGY_QUEUE_RESUMED'
agy_idle
[ "$(agy_conversation)" = "$id" ] || fail "TC5: queue resumed in a different native conversation"
transcript="$(agy_transcript)"
[ "$(agy_text_count USER_INPUT AGY_QUEUE_INTERRUPTED "$transcript")" -eq 1 ] ||
  fail "TC5: interrupted prompt was not submitted exactly once"
agy_wait 15 "delete all Telegram Working messages" agy_working_deleted queue ||
  fail "TC5: Telegram did not send and delete all Working messages"
agy_tg_window > "$AGY_EVIDENCE/tc5-working.jsonl"
jq -se '([.[]|select(.type=="USER_INPUT" and (.content|test("AGY_QUEUE_FIRST[\\s\\S]*AGY_QUEUE_SECOND")))]|length)==1' "$transcript" >/dev/null ||
  fail "TC5: merge did not preserve order in one input"
[ "$(agy_text_count USER_INPUT AGY_QUEUE_FIRST "$transcript")" = 1 ] &&
  [ "$(agy_text_count USER_INPUT AGY_QUEUE_SECOND "$transcript")" = 1 ] ||
  fail "TC5: a merged item was submitted more than once"
[ "$(agy_hook_count "$id" Stop)" -eq "$((stops + 1))" ] ||
  fail "TC5: interrupt was not exercised without a native Stop"
[ ! -e "$AGY_FOREGROUND_DIR/prince-arrived" ] && ! agy_tg_seen 'Task Completed.*AGY_QUEUE_INTERRUPTED' ||
  fail "TC5: the interrupted foreground turn finished before cleanup"
agy_assert_foreground_turn false
agy_release_foreground
agy_mark
agy_update "/stop"
agy_expect_tg 'Agent is idle, nothing sent'
agy_mark
agy_update "/bot_escape"
agy_expect_tg 'Escape sent'
agy_idle
agy_wait 15 "registered idle before native draft" agy_registered_idle "$id"
agy_wait 60 "previous Working status settled before native draft" agy_working_route_drained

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

agy_turn 'A later user message consisting only of 1 is an ordinary chat message. Reply to it exactly AGY_BUSY_SINGLE_ONE_DONE without tools. For this message, reply exactly AGY_BUSY_SINGLE_ONE_READY.' AGY_BUSY_SINGLE_ONE_READY
single_pid="$(agy_pid)"
agy_wait 60 "previous Working status settled before checklist" agy_working_route_drained
agy_mark
agy_start_foreground "$AGY_EVIDENCE/queue/single-foreground" AGY_SINGLE_FOREGROUND_RELEASED
single_turn="$(jq -esr --arg marker "$AGY_FOREGROUND_MARKER" \
  '[.[] | select(.type == "USER_INPUT" and ((.content // "") | contains($marker)))]
    | last | select(. != null) | "\(.step_index)/\(.created_at)"' "$transcript")"
agy_expect_tg "$working_pattern"
agy_wait 25 "live foreground before a single digit" agy_foreground_waited single-before-input 1
agy_telegram sendMessage "$(jq -n --argjson chat "$AGY_CHAT" --argjson topic "$AGY_TOPIC" \
  '{chat_id:$chat,message_thread_id:$topic,text:"1"}')" > "$AGY_FOREGROUND_DIR/input-telegram.json"
jq -e '.ok and .result.message_id > 0 and .result.text == "1"' "$AGY_FOREGROUND_DIR/input-telegram.json" >/dev/null
single_message="$(jq -er '.result.message_id' "$AGY_FOREGROUND_DIR/input-telegram.json")"
agy_wait 20 "live foreground after creating the Telegram input" agy_foreground_busy single-before-update
agy_update '1' "$(jq -c '.result | {msg_id:.message_id}' "$AGY_FOREGROUND_DIR/input-telegram.json")"
agy_expect_tg 'Queued.*1'
agy_wait 25 "old foreground PreToolUse after the single digit queued" agy_single_queued_tool \
  > "$AGY_FOREGROUND_DIR/after-queue-pretool.json"
agy_wait 20 "single digit queued during a live foreground command" agy_foreground_waited single-queued 1
cp "$transcript" "$AGY_FOREGROUND_DIR/before-release-transcript.jsonl"
jq -se '[.[] | select(.type == "USER_INPUT") | (.content // "")
  | select(test("<USER_REQUEST>\\s*1\\s*</USER_REQUEST>"))] | length == 0' \
  "$AGY_FOREGROUND_DIR/before-release-transcript.jsonl" >/dev/null ||
  fail "TC5: a single digit entered Antigravity before the foreground command was released"
[ ! -e "$AGY_FOREGROUND_DIR/prince-arrived" ] && ! agy_tg_seen 'Task Completed.*AGY_SINGLE_FOREGROUND_RELEASED' ||
  fail "TC5: the foreground task finished before its queued single digit was checked"
agy_tg_window > "$AGY_FOREGROUND_DIR/before-release-telegram.jsonl"
agy_capture single-before-release
agy_assert_no_idle_working_delete
agy_release_foreground
agy_capture single-after-release
agy_expect_tg 'Task Completed.*AGY_SINGLE_FOREGROUND_RELEASED'
agy_expect_tg 'Task Completed.*AGY_BUSY_SINGLE_ONE_DONE'
agy_idle
agy_wait 15 "registered idle after the queued single digit" agy_registered_idle "$id"
[ "$(agy_pid)" = "$single_pid" ] && [ "$(agy_conversation)" = "$id" ] ||
  fail "TC5: the queued single digit resumed in a different native process or conversation"
agy_assert_foreground_turn true
cp "$transcript" "$AGY_FOREGROUND_DIR/after-release-transcript.jsonl"
agy_tg_window > "$AGY_FOREGROUND_DIR/after-release-telegram.jsonl"
tail -n "+$((AGY_BEGIN + 1))" "$LOG_FILE" > "$AGY_FOREGROUND_DIR/bot.log"
python3 - "$AGY_FOREGROUND_DIR" "$AGY_CHAT" "$AGY_TOPIC" "$id" "$LOG_FILE" "$AGY_BEGIN" "$(agy_pane_target)" \
  <<'PY' > "$AGY_FOREGROUND_DIR/single-input-proof.json"
import json
from pathlib import Path
import sys

work, chat, topic, session, source_log, offset, pane = sys.argv[1:]
work, offset = Path(work), int(offset)
sent = json.loads(work.joinpath("input-telegram.json").read_text())["result"]
assert sent["chat"]["id"] == int(chat) and sent["message_thread_id"] == int(topic)
message = sent["message_id"]
before = [json.loads(line) for line in work.joinpath("before-release-transcript.jsonl").read_text().splitlines()]
after = [json.loads(line) for line in work.joinpath("after-release-transcript.jsonl").read_text().splitlines()]

def user_prompt(record):
    text = record.get("content", "")
    if "<USER_REQUEST>" in text:
        text = text.split("<USER_REQUEST>", 1)[1].split("</USER_REQUEST>", 1)[0]
    return text.strip()

def single_inputs(records):
    return [row for row in records if row["type"] == "USER_INPUT" and user_prompt(row) == "1"]

assert not single_inputs(before), "A busy single digit was submitted before release"
inputs = single_inputs(after)
assert len(inputs) == 1, "The queued single digit was not submitted exactly once after release"
assert sum(row["type"] == "USER_INPUT" for row in after) == sum(row["type"] == "USER_INPUT" for row in before) + 1
foreground = [row for row in before if row["type"] == "USER_INPUT"
              and "AGY_SINGLE_FOREGROUND_RELEASED" in user_prompt(row)]
assert len(foreground) == 1, "The queued digit did not have one identifiable foreground turn"
foreground_turn = f"{foreground[0]['step_index']}/{foreground[0]['created_at']}"
turns, native_starts, old_tools, queued, reactions = set(), [], [], [], []
queue_prefix = f"safeInjectText: Antigravity busy, queued for target={pane} count="
for number, line in enumerate(work.joinpath("bot.log").read_text().splitlines(), 1):
    source_line = offset + number
    if queue_prefix in line and line.endswith(" text=1"):
        queued.append(source_line)
    if "Raw hook payload [" in line:
        event, payload = line.split("Raw hook payload [", 1)[1].split("]: ", 1)
        hook = json.loads(payload)
        if hook.get("session_id") == session:
            if event == "PreInvocation" and hook.get("prompt") == "1":
                turns.add(hook["turn_id"])
                native_starts.append(source_line)
            elif event == "PreToolUse" and hook.get("turn_id") == foreground_turn:
                old_tools.append(source_line)
    if "] [DEBUG] TG API: " in line:
        row = json.loads(line.split("] [DEBUG] TG API: ", 1)[1])
        request = row.get("request") or {}
        if row["method"] == "setMessageReaction" and str(request.get("chat_id")) == chat and request.get("message_id") == message:
            reactions.append((source_line, row))
assert turns == {f"{inputs[0]['step_index']}/{inputs[0]['created_at']}"}, "The queued input did not have one matching native model turn"
rows = [json.loads(line) for line in work.joinpath("after-release-telegram.jsonl").read_text().splitlines()]
finals = []
for row in rows:
    result = row.get("readback")
    if row["method"] != "sendRichMessage" or not row.get("ok") or not isinstance(result, dict):
        continue
    body = result.get("text", "")
    if "Task Completed" in body and "AGY_BUSY_SINGLE_ONE_DONE" in body:
        assert result["rich_message"]["blocks"] and result["message_id"] > 0
        assert result["chat"]["id"] == int(chat)
        assert int(result["message_thread_id"]) == int(topic)
        finals.append(result["message_id"])
assert len(finals) == 1, "The queued digit did not receive one real Telegram final"
work.joinpath("input-reactions.jsonl").write_text("".join(json.dumps(row) + "\n" for _, row in reactions))
successful = [(number, row) for number, row in reactions
              if row.get("ok") is True and (row.get("result") or {}).get("type") in ("Updates", "UpdatesCombined", "UpdateShort")]
added = [number for number, row in successful
         if any(item.get("emoji") == "✍" for item in row["request"]["reaction"])]
cleared = [number for number, row in successful if row["request"]["reaction"] == []]
native_start = min(native_starts)
early_clears = [number for number in cleared if number < native_start]
later_clears = [number for number in cleared if number > native_start]
last_reaction = successful[-1][1]["request"]["reaction"] if successful else None
proof = {"input_message_id": message, "inputs_before_release": 0, "inputs_after_release": len(inputs),
         "native_turns": sorted(turns), "final_message_ids": finals,
         "reaction_receipts": len(reactions), "last_successful_reaction": last_reaction,
         "source_log": source_log, "slice_line_offset": offset,
         "reaction_add_rpc_lines": added, "queued_lines": queued,
         "foreground_turn": foreground_turn, "old_pretool_lines": old_tools,
         "input_preinvocation_lines": native_starts, "early_clear_rpc_lines": early_clears,
         "later_clear_rpc_lines": later_clears,
         "failed_reaction_attempt_lines": [number for number, row in reactions
                                           if row.get("ok") is not True or (row.get("result") or {}).get("type") not in ("Updates", "UpdatesCombined", "UpdateShort")]}
print(json.dumps(proof), flush=True)
assert added and queued and min(added) < min(queued), "The single digit was not acknowledged successfully before it queued"
assert any(min(queued) < number < native_start for number in old_tools), "No later foreground PreToolUse exercised the queued receipt"
assert not early_clears, "The queued digit reaction was cleared before its own native PreInvocation"
assert len(later_clears) == 1 and last_reaction == [], "The queued digit reaction was not cleared exactly once after its own native PreInvocation"
PY
pass "TC5: a real foreground command queues Telegram 1, preserves its reaction across later tool events, then submits and clears it once with one final in the same conversation"
agy_close
if [ "${E2E_AGY_CASE:-}" != TC5_QUEUE_ONLY ]; then
  source "$(dirname "${BASH_SOURCE[0]}")/background_tasks.sh"
fi
