#!/bin/bash

agy_background_alive() {
  [ ! -e "$background/release" ] && agy_view_has '●.*background\.sh running'
}

agy_background_identity() {
  [ "$(agy_pid)" = "$background_pid" ] && [ "$(agy_conversation)" = "$background_sid" ] ||
    fail "TC5 background: native process or conversation changed"
}

agy_background_mode() {
  agy_mark
  agy_update '/bot_perm_status'
  agy_expect_tg "Current mode: $1"
  agy_view_has "$2" && agy_background_alive || fail "TC5 background: mode $1 or task missing from pane"
  cmp "$AGY_CONFIG/settings.json" "$background/settings-before.json" ||
    fail "TC5 background: mode switch modified global settings"
  agy_background_identity
}

agy_background_history() {
  agy_api 'session/log?name=background&lines=500&no_tools=1' |
    jq -ce '[.messages[] | select(.origin_kind == "human")]'
}

background="$AGY_EVIDENCE/background"
agy_launch background "$background"
background_begin=$AGY_BEGIN
working_pattern='sendMessage.*\[background\] Working'
cat > "$background/background.sh" <<'FIXTURE'
#!/bin/bash
for ((second=0; second<300; second++)); do
  if [ -e "${0%/*}/release" ]; then
    echo AGY_BACKGROUND_FINISHED
    exit 0
  fi
  sleep 1
done
exit 2
FIXTURE
trap '_e2e_on_exit; touch "$background/release"' EXIT
printf '%s\n' AGY_BACKGROUND_WAKE_DONE > "$background/answer.txt"
agy_mark
agy_update "Use run_command once to execute bash $background/background.sh with WaitMsBeforeAsync=500. Leave it in the background. Do not poll it or set NotificationTimeoutSeconds. Reply exactly AGY_BACKGROUND_STARTED. When its completion arrives later, use read_file once on $background/answer.txt and reply with its content."
agy_expect_tg 'Task Completed.*AGY_BACKGROUND_STARTED'
agy_idle
background_sid="$(agy_conversation)"
background_pid="$(agy_pid)"
[ -n "$background_sid" ] && [ -n "$background_pid" ] || fail "TC5 background: no native PID or SID"
background_transcript="$(agy_transcript "$background_sid")"
agy_wait 15 "registered idle with background task" agy_registered_idle "$background_sid"
agy_background_alive || fail "TC5 background: background task stopped before release"
$TMUX_TEST capture-pane -p -t "$AGY_PANE" > "$background/idle-pane.txt"
cp "$background_transcript" "$background/idle-transcript.jsonl"
background_started=$AGY_BEGIN

cp "$AGY_CONFIG/settings.json" "$background/settings-before.json"
agy_mark
agy_update '/bot_settings'
agy_expect_tg 'settings\|perm'
agy_click "$(agy_tg 'settings\|perm')" Permission
agy_expect_tg 'Accept edits.*settings_perm|settings_perm.*Accept edits'
agy_click "$(agy_tg 'Accept edits.*settings_perm|settings_perm.*Accept edits')" 'Accept edits'
agy_expect_tg 'Current: acceptEdits'
agy_background_mode acceptEdits 'accept-edits ·'
agy_update '/bot_perm_default'
agy_expect_tg 'Switched to default mode'
agy_background_mode default '\? for shortcuts'

text_prompt='AGY_BACKGROUND_TEXT: Reply exactly AGY_BACKGROUND_TEXT_DONE without tools.'
caption='AGY_BACKGROUND_DOCUMENT: Read the attached document and reply with its exact content.'
printf '%s\n' AGY_BACKGROUND_DOCUMENT_DONE > "$background/document.txt"

(AGY_BEGIN=$background_started; agy_tg_window) > "$background/idle-telegram.jsonl"
agy_mark
agy_start_foreground "$background/foreground" AGY_BACKGROUND_FOREGROUND_DONE "$background/release"
agy_expect_tg "$working_pattern"
agy_wait 20 "first background and Working sample" agy_working_sample first-working 0
background_waits="$(agy_foreground_wait_count "$AGY_FOREGROUND_DIR/first-working.jsonl")"
agy_wait 25 "next timed foreground with background task" agy_next_timed_foreground "$((background_waits + 1))"
agy_update '/bot_perm_plan'
agy_expect_tg 'Switch failed.*wait for an empty Antigravity input box'
agy_update '/rewind'
agy_expect_tg 'agent is busy'
agy_background_identity
e2e_telegram sendMessage -D "$background/text.http" -H 'Content-Type: application/json' -d "$(jq -n --argjson chat "$AGY_CHAT" --argjson topic "$AGY_TOPIC" \
  --arg text "$text_prompt" '{chat_id:$chat,message_thread_id:$topic,text:$text}')" > "$background/text.json"
agy_upload "$background/document.txt" sendDocument document -D "$background/document.http" -F "caption=$caption" > "$background/document.json"
text_id="$(jq -er '.result.message_id' "$background/text.json")"
document_id="$(jq -er '.result.message_id' "$background/document.json")"

agy_update "$text_prompt" "$(jq -nc --argjson id "$text_id" '{msg_id:$id}')"
agy_expect_tg 'Queued.*AGY_BACKGROUND_TEXT'
agy_update '' "$(jq -c '.result | {msg_id:.message_id,caption,document:(.document | {file_id,file_name})}' "$background/document.json")"
agy_expect_tg 'Queued.*AGY_BACKGROUND_DOCUMENT'
agy_wait 20 "foreground and intact Working after both messages queued" agy_working_sample queued-working 0
agy_background_alive && [ ! -e "$AGY_FOREGROUND_DIR/prince-arrived" ] ||
  fail "TC5 background: a task ended before its sentinel was released"
agy_assert_no_idle_working_delete
cp "$background_transcript" "$background/before-foreground-release.jsonl"
agy_tg_window > "$background/before-foreground-telegram.jsonl"
agy_release_foreground
for marker in FOREGROUND_DONE TEXT_DONE DOCUMENT_DONE; do
  agy_expect_tg "Task Completed.*AGY_BACKGROUND_$marker"
done
agy_idle
agy_wait 15 "registered idle after queued items" agy_registered_idle "$background_sid"
agy_background_identity
agy_assert_foreground_turn true
agy_background_mode default '\? for shortcuts'

agy_mark
agy_update '/rewind'
agy_expect_tg 'rw_pick'
agy_click "$(agy_tg 'rw_pick')" '1. '
agy_expect_tg 'Rewind conversation to here'
background_stale="$(agy_tg 'Rewind conversation to here')"
agy_background_alive || fail "TC5 background: task stopped before system wake"
cp "$background_transcript" "$background/before-wake.jsonl"
agy_background_history > "$background/before-wake-history.json"
agy_mark
touch "$background/release"
agy_expect_tg 'Task Completed.*AGY_BACKGROUND_WAKE_DONE'
agy_idle
agy_wait 15 "registered idle after system wake" agy_registered_idle "$background_sid"
agy_background_identity
agy_click "$background_stale" 'Rewind conversation to here'
agy_expect_tg 'conversation changed'
cp "$background_transcript" "$background/after-wake.jsonl"
agy_background_history > "$background/after-wake-history.json"
agy_turn 'Reply exactly AGY_BACKGROUND_READY_AGAIN without tools.' AGY_BACKGROUND_READY_AGAIN
agy_background_identity
cp "$background_transcript" "$background/after-final.jsonl"
AGY_BEGIN=$background_begin
tail -n "+$((AGY_BEGIN + 1))" "$LOG_FILE" > "$background/bot.log"
agy_tg_window > "$background/telegram.jsonl"
python3 - "$background" "$AGY_CHAT" "$AGY_TOPIC" "$background_sid" "$text_id" "$document_id" \
  <<'PY' > "$background/proof.json"
import json
from pathlib import Path
import sys

work, chat, topic, session, text_id, document_id = sys.argv[1:]
work, chat, topic = Path(work), int(chat), int(topic)

def rows(name):
    return [json.loads(line) for line in (work / name).read_text().splitlines()]

def matching(records, kind, marker):
    return [row for row in records if row["type"] == kind and marker in (row.get("content") or "")]

def identity(record):
    return f"{record['step_index']}/{record['created_at']}"

def successful(row):
    return row["http"] == 200 and row["ok"] is True

def scoped_message(row):
    result, request = row.get("result"), row["request"]
    return (successful(row) and isinstance(result, dict) and result.get("message_id", 0) > 0
            and result.get("chat", {}).get("id") == chat
            and int(result.get("message_thread_id") or request.get("message_thread_id") or -1) == topic)

def html(row):
    return row["request"].get("rich_message", {}).get("html", "")

def final_receipt(receipts, marker):
    matches = [(number, row) for number, row in enumerate(receipts)
               if row["method"] == "sendRichMessage" and scoped_message(row)
               and "Task Completed" in html(row) and marker in html(row)]
    assert len(matches) == 1, f"Expected exactly one successful final for {marker}, got {len(matches)}"
    return matches[0]

def read_hooks(lines):
    for number, line in enumerate(lines, 1):
        if "Raw hook payload [" in line:
            event, payload = line.split("Raw hook payload [", 1)[1].split("]: ", 1)
            hook = json.loads(payload)
            if hook["session_id"] == session:
                yield number, event, hook

def wake_hooks(hooks, turn, answer, command):
    pair = [(number, event, hook) for number, event, hook in hooks
            if event in ("PreToolUse", "PostToolUse") and hook["tool_name"] == "Read"
            and hook["tool_input"]["file_path"] == answer]
    assert [event for _, event, _ in pair] == ["PreToolUse", "PostToolUse"], "Expected one native Read pair"
    assert all(hook["turn_id"] == turn for _, _, hook in pair), "Wake Read did not belong to the SYSTEM_MESSAGE"
    read_before, read_after = pair[0][0], pair[1][0]
    completed = [number for number, event, hook in hooks if event == "PostToolUse"
                 and hook["tool_name"] == "Bash" and hook["tool_input"].get("command") == command]
    assert len(completed) == 1, "Expected one native background command completion"
    # The first wake invocation can still carry the previous user Turn.
    assert any(completed[0] < number < read_before and event == "PreInvocation"
               for number, event, _ in hooks), "Wake Read had no PreInvocation after background completion"
    assert any(read_after < invocation < stop
               for invocation, event, hook in hooks if event == "PreInvocation" and hook["turn_id"] == turn
               for stop, event, hook in hooks if event == "Stop" and hook["turn_id"] == turn), (
        "Wake Read had no subsequent PreInvocation and Stop on the SYSTEM_MESSAGE"
    )

def reactions(receipts, message):
    return [(number, row["request"]["reaction"]) for number, row in receipts
            if row["method"] == "setMessageReaction" and successful(row) and row["result"] is True
            and int(row["request"]["chat_id"]) == chat and str(row["request"]["message_id"]) == message]

log = (work / "bot.log").read_text().split("\n")
hooks = list(read_hooks(log))
log_receipts = [(number, json.loads(line.split("] [DEBUG] TG API: ", 1)[1]))
                for number, line in enumerate(log, 1) if "] [DEBUG] TG API: " in line]
telegram = rows("telegram.jsonl")
assert [row for _, row in log_receipts] == telegram[:len(log_receipts)], "Telegram and log snapshots differ"
telegram = telegram[:len(log_receipts)]
before = rows("before-foreground-release.jsonl")
before_wake, after_wake = rows("before-wake.jsonl"), rows("after-wake.jsonl")
after = rows("after-final.jsonl")
idle = rows("idle-transcript.jsonl")
start = "AGY_BACKGROUND_STARTED"
wake_marker = "AGY_BACKGROUND_WAKE_DONE"
markers = [start, "AGY_BACKGROUND_FOREGROUND_DONE", "AGY_BACKGROUND_TEXT_DONE",
           "AGY_BACKGROUND_DOCUMENT_DONE", wake_marker, "AGY_BACKGROUND_READY_AGAIN"]
assert len(matching(idle, "GENERIC", "background.sh")) == 1
running = matching(idle, "GENERIC", "background.sh")[0]
assert running["status"] == "RUNNING" and "running as a background task" in running["content"]
calls = [call for row in idle for call in (row.get("tool_calls") or [])]
assert len(calls) == 1 and calls[0]["name"] == "run_command"
args = calls[0]["args"]
assert args["CommandLine"] == f"bash {work}/background.sh" and args["WaitMsBeforeAsync"] == 500
assert "NotificationTimeoutSeconds" not in args

def working_ids(receipts):
    return [row["result"]["message_id"] for row in receipts if row["method"] == "sendMessage"
            and scoped_message(row) and "[background] Working" in row["result"]["text"]]

def deleted_ids(receipts):
    return {int(row["request"]["message_id"]) for row in receipts if row["method"] == "deleteMessage"
            and successful(row) and row["result"] is True and int(row["request"]["chat_id"]) == chat}

idle_telegram = rows("idle-telegram.jsonl")
first_final, _ = final_receipt(idle_telegram, start)
assert not working_ids(idle_telegram[first_final + 1:]), "Background-only idle started a new Working message"
assert set(working_ids(idle_telegram)) <= deleted_ids(idle_telegram), "Working remained during background-only idle"
queued_telegram = rows("before-foreground-telegram.jsonl")
assert queued_telegram, "No foreground Telegram receipts before release"
window_length = len(queued_telegram)
window_starts = [index for index, row in enumerate(telegram) if row == queued_telegram[0]
                 and telegram[index:index + window_length] == queued_telegram]
assert len(window_starts) == 1, "Expected a unique foreground Telegram window in the log"
window_start = window_starts[0]
foreground_receipts = log_receipts[window_start:window_start + window_length]
first_line, last_line = foreground_receipts[0][0], foreground_receipts[-1][0]
route = f"chat={chat} topic={topic}"
assert not any(f"busy status deleted {route} " in line and "(session idle)" in line
               for line in log[first_line - 1:last_line]), "Foreground Working was cleared as session idle"

working_sends = [(number, ids[0]) for number, row in foreground_receipts if (ids := working_ids([row]))]
working_deletes = {message: number for number, row in foreground_receipts for message in deleted_ids([row])}
refloat_prefix = f"busy status re-floated {route} new_msg_id="
queued = [(number, html(row)) for number, row in enumerate(queued_telegram)
          if row["method"] in ("sendRichMessage", "editMessageText")
          and scoped_message(row) and "Queued" in html(row)]
text_queued = [number for number, body in queued if "AGY_BACKGROUND_TEXT:" in body]
document_queued = [number for number, body in queued if "AGY_BACKGROUND_DOCUMENT:" in body]
assert text_queued and document_queued and min(text_queued) < min(document_queued)
for sample in ("first-working", "second-working", "queued-working"):
    pane = work / "foreground" / f"{sample}.txt"
    assert "background.sh running" in pane.read_text(), f"{sample} omitted the running task"
    ids = working_ids(rows(f"foreground/{sample}-working.jsonl"))
    assert len(ids) == 1, f"No successful Working receipt for {sample}"
    message = ids[0]
    assert any(message_id == message for _, message_id in working_sends)
    if sample == "queued-working":
        assert message not in working_deletes, "Final Working sample was deleted before release"
    elif message in working_deletes:
        deleted = working_deletes[message]
        next_delete = min((line for line in working_deletes.values() if line > deleted), default=last_line + 1)
        refloated = next(((number, int(line.split(refloat_prefix, 1)[1].split()[0]))
                         for number, line in enumerate(log[deleted:next_delete - 1], deleted + 1)
                         if refloat_prefix in line and line.endswith(' label="background"')), None)
        assert refloated is not None, f"Working replacement for {message} was not re-floated"
        floated_at, replacement_id = refloated
        assert replacement_id != message and any(deleted < sent < floated_at and sent_id == replacement_id
                                                 for sent, sent_id in working_sends), (
            f"No successful Working replacement {replacement_id} for {message}"
        )

user = "USER_INPUT"
assert sum(row["type"] == user for row in before_wake) == sum(row["type"] == user for row in before) + 2
turns = {}
for kind, message, marker in (("text", text_id, markers[2]), ("document", document_id, markers[3])):
    status = [line.split()[1] for line in (work / f"{kind}.http").read_text().splitlines()
              if line.startswith("HTTP/")]
    assert status and status[-1] == "200", f"{kind} upload did not return HTTP 200"
    upload = json.loads((work / f"{kind}.json").read_text())
    sent = upload["result"]
    assert upload["ok"] is True and sent["chat"]["id"] == chat and sent["message_thread_id"] == topic
    assert sent["message_id"] > 0 and str(sent["message_id"]) == message
    inbound = [line for line in log if "Test update: " in line and f" msg_id={message} chat={chat} " in line]
    assert len(inbound) == 1 and f"has_doc={'true' if kind == 'document' else 'false'}" in inbound[0]
    if kind == "text":
        assert "AGY_BACKGROUND_TEXT:" in sent["text"]
        prompt_marker = "AGY_BACKGROUND_TEXT:"
    else:
        assert sent["document"]["file_id"] and sent["document"]["file_name"] == "document.txt"
        assert "AGY_BACKGROUND_DOCUMENT:" in sent["caption"]
        prompt_marker = "AGY_BACKGROUND_DOCUMENT:"
    assert not matching(before, user, prompt_marker), f"{kind} was submitted before foreground release"
    inputs = matching(before_wake, user, prompt_marker)
    assert len(inputs) == 1, f"{kind} was not submitted exactly once"
    turn = turns[marker] = identity(inputs[0])
    pending = reactions(enumerate(queued_telegram), message)
    assert pending and all(any(item.get("emoji") == "✍" for item in reaction) for _, reaction in pending)
    starts = [number for number, event, hook in hooks if event == "PreInvocation" and hook["turn_id"] == turn]
    assert starts, f"{kind} never reached its own PreInvocation"
    added = [number for number, reaction in reactions(log_receipts, message) if any(
        item.get("emoji") == "✍" for item in reaction)]
    cleared = [number for number, reaction in reactions(log_receipts, message) if not reaction]
    assert len(cleared) == 1 and added and min(added) < min(starts) < cleared[0], (
        f"{kind} receipt cleared early or repeatedly"
    )
    if kind == "text":
        assert not any(event == "PreToolUse" and hook["turn_id"] == turn for _, event, hook in hooks)

system = matching(after_wake, "SYSTEM_MESSAGE", "AGY_BACKGROUND_FINISHED")
assert len(system) == 1 and not matching(before_wake, "SYSTEM_MESSAGE", "AGY_BACKGROUND_FINISHED")
assert [row for row in before_wake if row["type"] == user] == [row for row in after_wake if row["type"] == user]
assert rows("before-wake-history.json") == rows("after-wake-history.json"), "Wake changed human history"
turns[wake_marker] = identity(system[0])
wake_hooks(hooks, turns[wake_marker], f"{work}/answer.txt", args["CommandLine"])
assert turns[wake_marker] != identity([row for row in before_wake if row["type"] == user][-1])

for marker in (start, markers[1], markers[-1]):
    inputs = matching(after, user, marker)
    assert len(inputs) == 1, f"No unique native input for {marker}"
    turns[marker] = identity(inputs[0])

finals = {}
for index, marker in enumerate(markers):
    stops = [(number, hook) for number, event, hook in hooks if event == "Stop" and hook["turn_id"] == turns[marker]]
    assert len(stops) == 1 and stops[0][1]["stop_reason"] == "NO_TOOL_CALL", f"No unique Stop for {marker}"
    assert stops[0][1]["final"] is (index >= 4), f"Unexpected fullyIdle for {marker}"
    finals[marker] = final_receipt(telegram, marker)
assert len(set(turns.values())) == len(markers) and text_id != document_id
assert len({row["result"]["message_id"] for _, row in finals.values()}) == len(markers)
assert [finals[marker][0] for marker in markers] == sorted({index for index, _ in finals.values()})
assert all(marker not in html(finals[wake_marker][1]) for marker in markers[:4]), "Wake final replayed an earlier reply"

reads = [(number, row) for number, row in enumerate(telegram) if scoped_message(row)
         and "🔧 [background] Read" in html(row) and f"{work}/answer.txt" in html(row)]
assert [row["method"] for _, row in reads] == ["sendRichMessage", "editMessageText"]
assert reads[0][1]["result"]["message_id"] == reads[1][1]["result"]["message_id"]
assert "Result" in html(reads[1][1]) and wake_marker in html(reads[1][1])
assert reads[0][0] < reads[1][0] < finals[wake_marker][0]
print(json.dumps({"chat": chat, "topic": topic, "session": session, "turns": turns,
                  "input_message_ids": [int(text_id), int(document_id)],
                  "final_message_ids": {marker: row["result"]["message_id"] for marker, (_, row) in finals.items()}}))
PY
pass "TC5 background: foreground finals, queue receipts, permission and rewind, and a distinct native system wake"
agy_close
trap '_e2e_on_exit' EXIT
