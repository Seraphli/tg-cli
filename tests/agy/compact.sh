#!/bin/bash

source "$(dirname "${BASH_SOURCE[0]}")/../common/context_usage.sh"

agy_compact_prepare_update() {
  local name="$1" text="$2" input="$compact_work/$1-input.json"
  jq -e --argjson chat "$AGY_CHAT" --argjson topic "$AGY_TOPIC" --arg text "$text" '
    .ok and .result.chat.id == $chat and .result.message_thread_id == $topic
    and .result.message_id > 0 and (.result.text // .result.caption) == $text
  ' "$input" >/dev/null || fail "TC5_COMPACT: invalid Telegram input $name"
  jq -n --argjson sender "$DEFAULT_CHAT_ID" --slurpfile input "$input" '
    $input[0].result | {chat_id:.chat.id,chat_type:"supergroup",topic_id:.message_thread_id,
      topic_message:true,sender_id:$sender,msg_id:.message_id,text:(.text // "")}
      + (if $input[0].result.photo then
           $input[0].result | {photo:{file_id:.photo[-1].file_id},caption:.caption}
         else {} end)
  ' > "$compact_work/$name-update.json"
}

agy_compact_prepare_text() {
  agy_telegram sendMessage "$(jq -n --argjson chat "$AGY_CHAT" --argjson topic "$AGY_TOPIC" --arg text "$2" \
    '{chat_id:$chat,message_thread_id:$topic,text:$text}')" > "$compact_work/$1-input.json"
  agy_compact_prepare_update "$1" "$2"
}

agy_compact_post_update() {
  agy_post test/update "$(<"$compact_work/$1-update.json")" | jq -e '.ok == true' >/dev/null
}

agy_compact_capture_active() {
  $TMUX_TEST capture-pane -pt "$AGY_PANE" > "$1"
  rg -qU '^[⠁-⣿][[:blank:]]+Compacting conversation(…|\.\.\.)[[:blank:]]+\([^\n]*esc to cancel\)[[:blank:]]*\n([[:blank:]]*└ Tip:[^\n]*\n)?─{12,}\n>[[:blank:]]*\n─{12,}' "$1"
}

agy_compact_native_queued() {
  tail -n "+$((AGY_BEGIN + 1))" "$LOG_FILE" | awk -v marker="$1" -v target="$AGY_PANE" '
    index($0,"safeInjectText: Antigravity busy, queued for target=" target) && index($0,marker) { found=1 }
    END { exit !found }
  '
}

agy_compact_assert_identity() {
  [ "$(agy_conversation)" = "$compact_id" ] && [ "$(agy_pid)" = "$compact_pid" ] ||
    fail "TC5_COMPACT: $1 changed the native process or conversation"
}

agy_compact_start() {
  agy_idle
  agy_wait 15 "registered idle before $1 compact" agy_registered_idle "$compact_id"
  agy_compact_assert_identity "before $1 compact"
  cp "$compact_transcript" "$compact_work/$1-before.jsonl"
  agy_mark
  printf '%s\n' "$AGY_BEGIN" > "$compact_work/$1-start-line.txt"
  agy_compact_post_update "$1"
  agy_wait 20 "native compact spinner ($1)" agy_compact_capture_active "$compact_work/$1-active.pane.txt"
}

agy_compact_snapshot() {
  $TMUX_TEST capture-pane -pt "$AGY_PANE" > "$compact_work/$1-end.pane.txt"
  cp "$compact_transcript" "$compact_work/$1-after.jsonl"
  tail -n "+$((AGY_BEGIN + 1))" "$LOG_FILE" > "$compact_work/$1-bot.log"
  agy_tg_window > "$compact_work/$1-telegram.jsonl"
  agy_compact_assert_identity "$1"
}

agy_compact_prime() {
  local choice="$1" reply="$2" seed="$compact_work/seed-$1.txt"
  {
    printf 'Remember R17_COMPACT_CHOICE as %s. The following data is for context only. Reply exactly %s. Do not use tools.' "$choice" "$reply"
    for number in {000..119}; do
      printf '\nfact-%s is the example item for the isolated context sample.' "$number"
    done
  } > "$seed"
  agy_idle
  agy_mark
  # Seed the native composer with the same long paste as the native compact probe.
  $TMUX_TEST load-buffer -b compact-seed "$seed"
  $TMUX_TEST paste-buffer -t "$AGY_PANE" -b compact-seed -r -p -d
  sleep 0.35
  $TMUX_TEST send-keys -t "$AGY_PANE" C-m
  agy_expect_tg "Task Completed.*$reply"
  if [ "${E2E_CONTEXT_CHECK:-0}" = 1 ]; then
    agy_tg "Task Completed.*$reply" | jq -e '
      .result.rich_message.blocks[1].title | startswith("📋 C:")' >/dev/null ||
      fail "TC5_COMPACT: ordinary reply $reply did not show native context"
  fi
  agy_idle
  if [ -z "${compact_id:-}" ]; then
    compact_id="$(agy_conversation)"
    test -n "$compact_id" || fail "TC5_COMPACT: missing native conversation after the first seed"
    compact_transcript="$(agy_transcript "$compact_id")"
  fi
  agy_compact_assert_identity "seed $choice"
  agy_wait 15 "registered idle after priming compact" agy_registered_idle "$compact_id"
  sleep 3
}

agy_compact_idle_deleted() {
  local row id
  row="$(agy_tg '🗜️ \[compact\] Compacting conversation')" || return 1
  [ -n "$row" ] || return 1
  id="$(jq -er '.result.message_id' <<< "$row")" || return 1
  tail -n "+$((AGY_BEGIN + 1))" "$LOG_FILE" |
    rg -F "busy status deleted chat=$AGY_CHAT topic=$AGY_TOPIC msg_id=$id (session idle)" >/dev/null
}

compact_work="$AGY_EVIDENCE/compact"
agy_launch compact "$compact_work"
compact_id=""
compact_pid="$(agy_pid)"
test -n "$compact_pid" || fail "TC5_COMPACT: missing native process after launch"
compact_arg='/compact keep R17_COMPACT_CHOICE'
compact_text='R17_COMPACT_QUEUE_TEXT: Reply exactly R17_COMPACT_TEXT_DONE without tools.'
compact_caption='R17_COMPACT_QUEUE_PHOTO: Inspect the attached photo. If it is red, reply exactly R17_COMPACT_PHOTO_RED without tools.'

# Prepare every input before starting compact so Telegram RPC sends cannot consume the spinner window.
agy_compact_prepare_text bare '/compact'
agy_compact_prepare_text parameter "$compact_arg"
agy_compact_prepare_text text "$compact_text"
agy_compact_prepare_text interrupt '/compact'
agy_compact_prepare_text escape '/t'
python3 - "$compact_work/red.png" <<'PY'
import struct
import sys
import zlib

def chunk(kind, data):
    return struct.pack(">I", len(data)) + kind + data + struct.pack(">I", zlib.crc32(kind + data))

with open(sys.argv[1], "wb") as image:
    image.write(b"\x89PNG\r\n\x1a\n")
    image.write(chunk(b"IHDR", struct.pack(">IIBBBBB", 32, 32, 8, 2, 0, 0, 0)))
    image.write(chunk(b"IDAT", zlib.compress((b"\x00" + b"\xff\x00\x00" * 32) * 32)))
    image.write(chunk(b"IEND", b""))
PY
agy_upload "$compact_work/red.png" sendPhoto photo -F "caption=$compact_caption" > "$compact_work/photo-input.json"
agy_compact_prepare_update photo "$compact_caption"
jq -es 'map(.result.message_id) | length == 6 and (unique | length) == 6' "$compact_work/"*-input.json >/dev/null ||
  fail "TC5_COMPACT: test inputs did not have six distinct Telegram message IDs"

agy_compact_prime FIRST R17_COMPACT_FIRST_READY
agy_compact_start bare
agy_expect_tg 'Task Completed.*Conversation compacted\.'
agy_idle
agy_wait 25 "Telegram idle removal of the bare compact status" agy_compact_idle_deleted
agy_compact_snapshot bare

agy_compact_prime SECOND R17_COMPACT_SECOND_READY
agy_compact_start parameter
agy_compact_post_update text
# Wait only for the local enqueue before posting the photo. Telegram delivery is asynchronous.
agy_wait 5 "text queued during compact" agy_compact_native_queued R17_COMPACT_QUEUE_TEXT
agy_compact_post_update photo
agy_wait 5 "photo queued during compact" agy_compact_native_queued R17_COMPACT_QUEUE_PHOTO
cp "$compact_transcript" "$compact_work/parameter-queued.jsonl"
agy_compact_capture_active "$compact_work/parameter-queued.pane.txt" ||
  fail "TC5_COMPACT: native compact finished before both inputs were observed in the queue"
agy_expect_tg 'Task Completed.*R17_COMPACT_TEXT_DONE'
agy_expect_tg 'Task Completed.*R17_COMPACT_PHOTO_RED'
agy_idle
agy_wait 25 "registered idle after draining the compact queue" agy_registered_idle "$compact_id"
sleep 3
agy_compact_snapshot parameter

agy_compact_prime THIRD R17_COMPACT_THIRD_READY
agy_compact_start interrupt
agy_compact_post_update escape
agy_expect_tg 'Escape sent'
agy_idle
$TMUX_TEST capture-pane -pt "$AGY_PANE" > "$compact_work/interrupt-after-escape.pane.txt"
# A fresh reply establishes that the session and Telegram notification FIFO recovered.
agy_update 'Reply exactly R17_COMPACT_INTERRUPT_RECOVERED. Do not use any tools.'
agy_expect_tg 'Task Completed.*R17_COMPACT_INTERRUPT_RECOVERED'
agy_idle
sleep 3
agy_compact_snapshot interrupt

compaction_verify_receipts "$AGY_CHAT" "$AGY_TOPIC" compact 1 < "$compact_work/bare-telegram.jsonl" ||
  fail "TC5_COMPACT: expected one successful compact notice in the topic without context"
compaction_verify_receipts "$AGY_CHAT" "$AGY_TOPIC" compact 0 < "$compact_work/interrupt-telegram.jsonl" ||
  fail "TC5_COMPACT: interrupted compact sent a success notice"

python3 - "$compact_work" "$AGY_CHAT" "$AGY_TOPIC" "$compact_id" "$AGY_PANE" <<'PY' > "$compact_work/proof.json"
from datetime import datetime
import json
from pathlib import Path
import re
import sys

work, chat, topic, session, pane = sys.argv[1:]
work, chat, topic = Path(work), int(chat), int(topic)
inputs = {file.name.removesuffix("-update.json"): json.loads(file.read_text())
          for file in work.glob("*-update.json")}

def records(file):
    return [json.loads(line) for line in work.joinpath(file).read_text().splitlines()]

def only(items, label):
    assert len(items) == 1, (label, len(items))
    return items[0]

def identity(row):
    return f"{row['step_index']}/{row['created_at']}"

def prompt(row):
    return row["content"].split("<USER_REQUEST>", 1)[-1].split("</USER_REQUEST>", 1)[0].strip()

def routed(row):
    result = row["result"]
    req = row["request"]
    return (isinstance(result, dict) and result.get("chat", {}).get("id") == chat
            and int(result.get("message_thread_id", 0)) == topic and result["message_id"] > 0
            and int(req["chat_id"]) == chat and int(req.get("message_thread_id", topic)) == topic
            and int(req.get("message_id", result["message_id"])) == result["message_id"])

def body(row):
    req = row["request"]
    return req.get("rich_message", {}).get("html", req.get("text", ""))

def rich_text(node, separator=""):
    if isinstance(node, str):
        return node
    if isinstance(node, list):
        return separator.join(rich_text(child) for child in node
                              if not isinstance(child, dict) or child.get("type") != "details")
    if "text" in node:
        return rich_text(node["text"])
    return rich_text(node.get("blocks", node.get("items", [])), "\n")

def planner_text(row):
    return rich_text(row["result"]["rich_message"]["blocks"][1:], "\n")

def words(text):
    return re.findall(r"\w+", text)

proof = {}
for case in ("bare", "parameter", "interrupt"):
    raw = work.joinpath(f"{case}-bot.log").read_text().splitlines()
    offset = int(work.joinpath(f"{case}-start-line.txt").read_text())
    hooks, receipts = [], []
    for number, line in enumerate(raw, offset + 1):
        if "Raw hook payload [" in line:
            event, payload = line.split("Raw hook payload [", 1)[1].split("]: ", 1)
            hook = json.loads(payload)
            if hook["backend"] == "agy" and hook["session_id"] == session:
                assert hook["tmux_target"].split("@", 1)[0] == pane
                hooks.append((number, event, hook))
        if "] [DEBUG] TG API: " in line:
            row = json.loads(line.split("] [DEBUG] TG API: ", 1)[1])
            if not row.get("control") and row.get("ok") is True:
                if "readback" in row:
                    row["result"] = row["readback"]
                receipts.append((number, row))
    assert receipts, (case, "no successful Telegram RPC receipts")
    messages = [(line, row) for line, row in receipts if routed(row)]

    def reactions(name, start, before=None):
        msg = inputs[name]["msg_id"]
        matching = [(line, row["request"]["reaction"]) for line, row in receipts
                    if row["method"] == "setMessageReaction" and row["result"]["type"] in ("Updates", "UpdatesCombined", "UpdateShort")
                    and int(row["request"]["chat_id"]) == chat and int(row["request"]["message_id"]) == msg]
        added = only([line for line, value in matching if value == [{"type": "emoji", "emoji": "✍"}]],
                     f"{name}: successful reaction add")
        cleared = only([line for line, value in matching if value == []], f"{name}: successful reaction clear")
        assert len(matching) == 2 and added < start < cleared, (name, matching, start)
        if before is not None:
            assert added < before, (name, "reaction added after compact ended")
        return {"message_id": msg, "added_line": added, "cleared_line": cleared}

    def delete_lines(message_id):
        return [line for line, row in receipts if row["method"] == "deleteMessage" and row["result"]["type"] == "MessagesAffectedMessages"
                and int(row["request"]["chat_id"]) == chat and int(row["request"]["message_id"]) == message_id]

    passed = records(f"{case}-before.jsonl")
    later = records(f"{case}-after.jsonl")
    prior_steps = {identity(row) for row in passed}
    added_steps = [row for row in later if identity(row) not in prior_steps]
    command = inputs[case]["text"]
    anchor = only([row for row in added_steps if row["type"] == "USER_INPUT" and prompt(row) == command],
                  f"{case}: transcript compact input")
    turn = identity(anchor)
    pre, _, pre_hook = only([entry for entry in hooks if entry[1] == "PreInvocation"
                             and entry[2]["prompt"] == command], f"{case}: native PreInvocation")
    assert pre_hook["turn_id"] == turn, (case, pre_hook, turn)
    stops = [(line, hook) for line, event, hook in hooks if event == "Stop" and hook["turn_id"] == turn]
    next_input = min((row["step_index"] for row in added_steps
                      if row["type"] == "USER_INPUT" and row["step_index"] > anchor["step_index"]),
                     default=float("inf"))
    same_turn = [row for row in added_steps if anchor["step_index"] < row["step_index"] < next_input]
    checkpoints = [row for row in same_turn if row["type"] == "CHECKPOINT"
                   and row["source"] == "SYSTEM" and row["status"] == "DONE"]
    responses = [row for row in same_turn if row["type"] == "PLANNER_RESPONSE" and row["content"].strip()]
    finals = [(line, row) for line, row in messages if row["method"] in ("sendMessage", "sendRichMessage")
              and "Task Completed" in body(row)]
    compact_status = [(line, row["result"]["message_id"]) for line, row in messages
                      if row["method"] in ("sendMessage", "editMessageText")
                      and body(row).startswith("🗜️ [compact] Compacting conversation (")]
    fallback = [(line, row) for line, row in finals if planner_text(row).strip() == "Conversation compacted."]
    result = {"turn_id": turn, "preinvocation_line": pre, "reaction": reactions(case, pre),
              "checkpoint_steps": [row["step_index"] for row in checkpoints],
              "compact_status": compact_status, "finals": [row["result"]["message_id"] for _, row in finals]}
    proof[case] = result

    if case == "interrupt":
        msg = inputs["escape"]["msg_id"]
        sent, reply = only([(line, row) for line, row in messages if row["method"] == "sendMessage"
                            and row["result"].get("text") == "⏹ Escape sent"
                            and int(row["request"]["reply_to_message_id"]) == msg
                            and row["result"].get("reply_to_message", {}).get("message_id") == msg],
                           "successful /t reply")
        update = only([line for line, data in enumerate(raw, offset + 1)
                       if "Test update:" in data and f" msg_id={msg} chat={chat} " in data
                       and 'text="/t"' in data], "/t input")
        assert pre < update < sent and not checkpoints and not responses
        if stops:
            line, hook = only(stops, "canceled compact Stop")
            assert update < line and hook["prompt"] == command and hook["stop_reason"] == "USER_CANCELED"
        assert not fallback and len(finals) == 1 and "R17_COMPACT_INTERRUPT_RECOVERED" in body(finals[0][1])
        assert sent < finals[0][0]
        result.update(escape_input_id=msg, escape_update_line=update, escape_reply_line=sent,
                      escape_reply_id=reply["result"]["message_id"], canceled_stops=stops)
        continue

    stop, stop_hook = only(stops, f"{case}: matching Stop")
    assert pre < stop and stop_hook["prompt"] == command and stop_hook["final"] and not stop_hook["error"]
    assert stop_hook["stop_reason"] not in ("", "ERROR", "USER_CANCELED"), stop_hook
    checkpoint = only(checkpoints, f"{case}: new successful checkpoint in the compact turn")
    active_compacting = [(line, msg) for line, msg in compact_status if pre < line < stop]
    active_statuses = {msg for _, msg in active_compacting}
    assert active_statuses, (case, "no Telegram compact status while the native turn was active")
    working = [(line, row) for line, row in messages
               if pre < line < stop and body(row).startswith("⏳ [compact] Working")]
    result.update(stop_line=stop, stop_reason=stop_hook["stop_reason"], checkpoint=identity(checkpoint))

    if case == "bare":
        assert not working, (case, "published Working during compact")
        line, final = only(finals, "bare compact Telegram final")
        assert not responses and len(fallback) == 1 and planner_text(final).strip() == "Conversation compacted."
        assert stop < line
        deleted = {msg: [line for line in delete_lines(msg) if line > stop] for msg in active_statuses}
        assert all(deleted.values()), ("bare compact statuses left in Telegram", deleted)
        assert any(f"busy status deleted chat={chat} topic={topic} msg_id={msg} (session idle)" in line
                   for msg in active_statuses for line in raw)
        result["idle_deletions"] = deleted
        continue

    assert responses and not fallback and len(finals) == 3
    # Telegram stores edit_date in whole seconds, so compare both clocks at that precision.
    first_response_second = min(
        int(datetime.fromisoformat(row["created_at"].replace("Z", "+00:00")).timestamp())
        for row in responses
    )
    for line, row in working:
        msg = row["result"]["message_id"]
        edit_date = row["result"].get("edit_date")
        assert row["method"] == "editMessageText", (case, "sent a separate Working message", line)
        assert any(compact_line < line and compact_msg == msg for compact_line, compact_msg in active_compacting), (
            case, "edited Working without an earlier Compacting status on the same message", msg, line)
        assert isinstance(edit_date, int) and edit_date >= first_response_second, (
            case, "edited Working before planner response", msg, edit_date, first_response_second)

    planner_line, planner = finals[0]
    assert stop < planner_line and words(planner_text(planner)) == words("\n".join(row["content"] for row in responses))
    snapshot = records("parameter-queued.jsonl")
    expected_replies = {"text": "R17_COMPACT_TEXT_DONE", "photo": "R17_COMPACT_PHOTO_RED"}
    queue_lines, native_starts, queue_reactions = [], [], {}
    for name, expected in expected_replies.items():
        value = inputs[name].get("caption", inputs[name]["text"])
        assert not any(row["type"] == "USER_INPUT" and prompt(row) == value for row in snapshot)
        native = only([row for row in added_steps if row["type"] == "USER_INPUT" and prompt(row) == value],
                      f"{name}: queued input submitted exactly once")
        if name == "photo":
            media = only(native["media"], "native image on the queued photo input")
            assert media["mime_type"].startswith("image/"), media
        start, _, hook = only([entry for entry in hooks if entry[1] == "PreInvocation"
                              and entry[2]["prompt"] == value], f"{name}: matching native PreInvocation")
        assert hook["turn_id"] == identity(native) and stop < start
        queue_line = only([line for line, data in enumerate(raw, offset + 1)
                           if pre < line < stop and value in data
                           and f"safeInjectText: Antigravity busy, queued for target={pane}" in data],
                          f"{name}: local queue entry")
        final_line, _ = only([(line, row) for line, row in finals if expected in planner_text(row)],
                             f"{name}: actual Telegram final")
        assert start < final_line
        queue_lines.append(queue_line)
        native_starts.append(start)
        queue_reactions[name] = reactions(name, start, before=stop)
    assert queue_lines[0] < queue_lines[1] and native_starts[0] < native_starts[1]
    assert queue_reactions["text"]["cleared_line"] < native_starts[1]

    queued_send, ticket = only([(line, row["result"]["message_id"]) for line, row in messages
                                if pre < line < stop and row["method"] == "sendRichMessage"
                                and body(row).startswith("⏳ Queued") and "R17_COMPACT_QUEUE_TEXT" in body(row)],
                               "initial compact queue Telegram message")
    queued_edit, _ = only([(line, row) for line, row in messages if queued_send < line < stop
                           and row["method"] == "editMessageText" and row["result"]["message_id"] == ticket
                           and body(row).startswith("⏳ Queued")
                           and re.search("R17_COMPACT_QUEUE_TEXT.*R17_COMPACT_QUEUE_PHOTO", body(row), re.S)],
                          "compact queue edit with both inputs in order")
    resumed = [(line, row["method"], row["result"]["message_id"]) for line, row in messages
               if stop < line and row["method"] in ("sendMessage", "editMessageText")
               and body(row).startswith("⏳ [compact] Working")]
    assert resumed, "No Working status when native queued turns resumed"
    for status_id in active_statuses:
        if any(method == "editMessageText" and msg == status_id for _, method, msg in resumed):
            continue
        assert any(line < resumed[0][0] for line in delete_lines(status_id)), (status_id, resumed)
    delivered = [(line, row["result"]["message_id"]) for line, row in messages
                 if native_starts[1] < line and row["method"] == "editMessageText"
                 and body(row).startswith("✅ Injected") and "R17_COMPACT_QUEUE_PHOTO" in body(row)]
    assert delivered, "No successful Telegram queue delivery edit for the photo"
    result.update(queue_lines=queue_lines, queue_ticket=ticket, queued_edit_line=queued_edit,
                  native_starts=native_starts, queue_reactions=queue_reactions, delivered=delivered,
                  working_status=resumed, compact_status_deletions={msg: delete_lines(msg) for msg in active_statuses})

print(json.dumps({"chat_id": chat, "topic_id": topic, "session_id": session, "cases": proof},
                 ensure_ascii=False, indent=2))
PY

pass "TC5_COMPACT: native compact status and same-turn completion, ordered Telegram text and photo delivery with individual receipts, and /t interruption"
agy_close
