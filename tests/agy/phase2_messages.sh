#!/bin/bash
set -euo pipefail
source "$(dirname "$0")/../e2e_common.sh"
source "$(dirname "$0")/agy_common.sh"

work="$AGY_EVIDENCE/messages"
agy_launch messages "$work"
agy_turn "Reply with exactly AGY_MESSAGE_ONE. Do not use tools." AGY_MESSAGE_ONE
reply="$(agy_tg 'Task Completed.*AGY_MESSAGE_ONE')"
agy_mark
agy_update $'Reply with AGY_MESSAGE_TWO and nothing else.\nThis is a multiline Telegram reply.' "$(agy_reply_target "$reply")"
agy_expect_tg 'Task Completed.*AGY_MESSAGE_TWO'
agy_idle
[ "$(agy_text_count USER_INPUT 'This is a multiline Telegram reply.')" = 1 ] ||
  fail "TC3: multiline Telegram reply not found exactly once in the transcript"

python3 - "$work/color.png" <<'PY'
import struct
import sys
import zlib
with open(sys.argv[1], "wb") as image:
    image.write(b"\x89PNG\r\n\x1a\n")
    def chunk(kind, data):
        image.write(struct.pack(">I", len(data)) + kind + data + struct.pack(">I", zlib.crc32(kind + data)))
    chunk(b"IHDR", struct.pack(">IIBBBBB", 32, 32, 8, 2, 0, 0, 0))
    chunk(b"IDAT", zlib.compress((b"\x00" + b"\xff\x00\x00" * 32) * 32))
    chunk(b"IEND", b"")
PY
photo_upload="$(agy_upload "$work/color.png" sendPhoto photo)"
photo="$(jq -er '.result.photo[-1].file_id' <<< "$photo_upload")"
photo_message="$(jq -er '.result.message_id | numbers | select(. > 0)' <<< "$photo_upload")"
photo_caption="AGY_SINGLE_PHOTO_CAPTION: Inspect the attached image. If it is red, reply with exactly AGY_SINGLE_PHOTO_RED. Do not use any tools."
photo_session="$(agy_conversation)"

agy_photo_confirmed() {
  local marker="safeInjectText: Antigravity input confirmed, target=$AGY_PANE"
  awk -v offset="$AGY_BEGIN" -v marker="$marker" '
    NR > offset && substr($0, length($0) - length(marker) + 1) == marker { seen=1 }
    END { exit !seen }
  ' "$LOG_FILE"
}

agy_mark
agy_update "" "$(jq -nc --arg file "$photo" --arg caption "$photo_caption" --argjson msg "$photo_message" \
  '{msg_id:$msg,photo:{file_id:$file},caption:$caption}')"
agy_expect_tg 'Task Completed.*AGY_SINGLE_PHOTO_RED'
agy_idle
[ "$(agy_conversation)" = "$photo_session" ] ||
  fail "TC4: the single photo changed the native conversation"
jq -se --arg caption "$photo_caption" '
  [.[] | select(.type == "USER_INPUT" and ((.content // "") | contains($caption)))]
  | length == 1 and ((.[0].media // []) | length) == 1
' "$(agy_transcript)" >/dev/null ||
  fail "TC4: Antigravity did not record one caption with one native image"

photo_receipts="$AGY_EVIDENCE/tc4-single-photo-telegram.jsonl"
agy_tg_window > "$photo_receipts"
jq -es --argjson chat "$AGY_CHAT" --argjson msg "$photo_message" '
  any(.[]; .method == "setMessageReaction" and .ok == true and (.result.type | test("^Updates(Combined)?$|^UpdateShort$"))
    and .request.chat_id == $chat and .request.message_id == $msg
    and .request.reaction == [{"type":"emoji","emoji":"✍"}])
' "$photo_receipts" >/dev/null ||
  fail "TC4: Telegram did not acknowledge the receipt reaction on the original photo"
agy_wait 15 "native confirmation for the single Telegram photo" agy_photo_confirmed ||
  fail "TC4: the photo reached Antigravity but its input was not confirmed"

agy_tg_window > "$photo_receipts"
photo_log="$AGY_EVIDENCE/tc4-single-photo.log"
tail -n "+$((AGY_BEGIN + 1))" "$LOG_FILE" > "$photo_log"
python3 - "$photo_log" "$AGY_CHAT" "$photo_message" "$AGY_PANE" "$photo_session" "$photo_caption" <<'PY' ||
import json
import sys

log, chat, message, pane, session, caption = sys.argv[1:]
reactions = []
starts = []
confirmations = []
with open(log, encoding="utf-8") as lines:
    for number, line in enumerate(lines, 1):
        if line.rstrip().endswith(f"safeInjectText: Antigravity input confirmed, target={pane}"):
            confirmations.append(number)
        elif "Raw hook payload [PreInvocation]: " in line:
            hook = json.loads(line.split("Raw hook payload [PreInvocation]: ", 1)[1])
            if (hook.get("session_id") == session
                    and hook.get("tmux_target", "").partition("@")[0] == pane
                    and caption in (hook.get("prompt") or "")):
                starts.append(number)
        elif "[DEBUG] TG API: " in line:
            receipt = json.loads(line.split("[DEBUG] TG API: ", 1)[1])
            request = receipt.get("request") or {}
            if (receipt.get("method") == "setMessageReaction"
                    and request.get("chat_id") == int(chat)
                    and request.get("message_id") == int(message)):
                reactions.append((number, receipt))

assert len(reactions) == 2, "Expected one add request and one clear request"
(added, add), (cleared, clear) = reactions
assert add["request"]["reaction"] == [{"type": "emoji", "emoji": "✍"}]
assert clear["request"]["reaction"] == []
assert all(r["ok"] is True and r["result"]["type"] in ("Updates", "UpdatesCombined", "UpdateShort") for r in (add, clear))
assert any(added < started < cleared for started in starts), "Reaction cleared before native input"
assert len(confirmations) == 1 and cleared < confirmations[0], "Missing successful injection confirmation"
PY
  fail "TC4: the original Telegram photo reaction was not cleared after native input"
pass "TC4: single photo confirmed and its Telegram receipt reaction cleared"

agy_media_clear_received() {
  agy_tg_window | jq -es --argjson chat "$AGY_CHAT" --argjson msg "$1" '
    any(.[]; .method == "setMessageReaction" and .ok == true and (.result.type | test("^Updates(Combined)?$|^UpdateShort$"))
      and .request.chat_id == $chat and .request.message_id == $msg and .request.reaction == [])
  ' >/dev/null
}

agy_media_receipt_check() {
  local label="$1"
  shift
  local case_spec message
  for case_spec in "$@"; do
    message="${case_spec%%:*}"
    agy_wait 15 "Telegram cleared receipt for media $message" agy_media_clear_received "$message" || break
  done
  local window="$AGY_EVIDENCE/$label.log"
  tail -n "+$((AGY_BEGIN + 1))" "$LOG_FILE" > "$window"
  agy_tg_window > "$AGY_EVIDENCE/$label-telegram.jsonl"
  python3 - "$window" "$(agy_transcript)" "$AGY_CHAT" "$AGY_PANE" "$(agy_conversation)" "$label" "$@" <<'PY'
import json
import sys

window, transcript, chat, pane, session, label, *cases = sys.argv[1:]
markers = {int(case.split(":", 1)[0]): case.split(":", 1)[1] for case in cases}
reactions = {message: [] for message in markers}
starts = {message: [] for message in markers}
tools = []
with open(window, encoding="utf-8") as lines:
    for number, line in enumerate(lines, 1):
        if "Raw hook payload [PreToolUse]" in line:
            tools.append(number)
        if "Raw hook payload [PreInvocation]: " in line:
            hook = json.loads(line.split("Raw hook payload [PreInvocation]: ", 1)[1])
            if hook.get("session_id") == session and hook.get("tmux_target", "").partition("@")[0] == pane:
                for message, marker in markers.items():
                    if marker in (hook.get("prompt") or ""):
                        starts[message].append(number)
        if "[DEBUG] TG API: " in line:
            receipt = json.loads(line.split("[DEBUG] TG API: ", 1)[1])
            request = receipt["request"]
            if (receipt["method"] == "setMessageReaction" and request.get("chat_id") == int(chat)
                    and request.get("message_id") in reactions):
                reactions[request["message_id"]].append((number, receipt))
with open(transcript, encoding="utf-8") as lines:
    inputs = [row for row in map(json.loads, lines) if row.get("type") == "USER_INPUT"]

print(json.dumps({"starts": starts, "reactions": reactions, "tool_lines": tools}, ensure_ascii=False))
for message, marker in markers.items():
    matched = [row for row in inputs if marker in (row.get("content") or "")]
    assert len(matched) == 1 and len(matched[0].get("media") or []) == 1, marker
    assert len(reactions[message]) == 2, (message, reactions[message])
    (added, add), (cleared, clear) = reactions[message]
    assert add["request"]["reaction"] == [{"type": "emoji", "emoji": "✍"}], message
    assert clear["request"]["reaction"] == [], message
    assert all(row["ok"] is True and row["result"]["type"] in ("Updates", "UpdatesCombined", "UpdateShort") for row in (add, clear)), message
    assert starts[message] and added < starts[message][0] < cleared, (message, added, starts[message], cleared)
if label == "tc4-photo-pair":
    first, second = markers
    assert not tools and all(len(lines) == 1 for lines in starts.values())
    assert reactions[second][0][0] < starts[first][0] < reactions[first][1][0] < starts[second][0]
else:
    (album,) = markers
    assert any(reactions[album][0][0] < tool < starts[album][0] for tool in tools)
PY
}

pair_session="$(agy_conversation)"
$TMUX_TEST send-keys -t "$AGY_PANE" -l 'AGY_PAIR_DRAFT'
agy_wait 5 "native draft before the photo pair" agy_view_has '^[[:space:]]*>[[:space:]]+AGY_PAIR_DRAFT[[:space:]]*$'
[ "$(check_session_idle "$AGY_PANE")" = busy ] || fail "TC4: native draft did not block the photo pair"
pair_ids=()
agy_mark
for part in FIRST SECOND; do
  pair_upload="$(agy_upload "$work/color.png" sendPhoto photo)"
  pair_file="$(jq -er 'select(.ok) | .result.photo[-1].file_id' <<< "$pair_upload")"
  pair_msg="$(jq -er 'select(.ok) | .result.message_id | numbers | select(. > 0)' <<< "$pair_upload")"
  pair_ids+=("$pair_msg")
  pair_caption="AGY_PAIR_$part: Inspect the attached photo. If it is red, reply with exactly AGY_PAIR_${part}_RED. Do not use any tools."
  pair_update='{msg_id:$msg,photo:{file_id:$file},caption:$caption}'
  agy_update "" "$(jq -nc --arg file "$pair_file" --arg caption "$pair_caption" --argjson msg "$pair_msg" "$pair_update")"
  agy_expect_tg "Queued.*AGY_PAIR_$part:"
done
[ "${pair_ids[0]}" != "${pair_ids[1]}" ] || fail "TC4: the photo pair reused a Telegram message ID"
agy_capture draft-blocks-photo-pair
[ "$(agy_text_count USER_INPUT AGY_PAIR_FIRST:)" = 0 ] &&
  [ "$(agy_text_count USER_INPUT AGY_PAIR_SECOND:)" = 0 ] ||
  fail "TC4: a photo was submitted before draft release"
$TMUX_TEST send-keys -t "$AGY_PANE" C-u
agy_expect_tg 'Task Completed.*AGY_PAIR_FIRST_RED'
agy_expect_tg 'Task Completed.*AGY_PAIR_SECOND_RED'
agy_idle
[ "$(agy_conversation)" = "$pair_session" ] || fail "TC4: the photo pair changed the native conversation"
agy_media_receipt_check tc4-photo-pair "${pair_ids[0]}:AGY_PAIR_FIRST:" "${pair_ids[1]}:AGY_PAIR_SECOND:" > "$AGY_EVIDENCE/tc4-photo-pair-proof.json" ||
  fail "TC4: photos must clear their own Telegram receipt reactions after their native input"
pass "TC4: two queued photos cleared their Telegram receipt reactions separately after native input"

agy_mark
agy_update 'Return Markdown only: begin with AGY_FORMAT_HEAD and 中文. Include a Markdown table with two columns, then a Python fenced code block with print("AGY_CODE"). After the code, write 90 separate lines of "Antigravity Telegram format testing line N" with N numbered 1 to 90. Finish with AGY_FORMAT_TAIL. Do not use any tools.'
agy_expect_tg 'Task Completed.*AGY_FORMAT_HEAD'
agy_idle
formatted="$(agy_tg 'Task Completed.*AGY_FORMAT_HEAD')"
format_pages="$AGY_EVIDENCE/format-pages.jsonl"
printf '%s\n' "$formatted" > "$format_pages"
format_id="$(jq -er '.result.message_id' <<< "$formatted")"
total_pages="$(jq -er '[.result.reply_markup.inline_keyboard[][]?.text | select(test("^1/[0-9]+$"))]
  | .[0] | split("/")[1] | tonumber | select(. > 1)' <<< "$formatted")" ||
  fail "TC3: the long formatted reply did not paginate"
for ((page = 2; page <= total_pages; page++)); do
  agy_mark
  agy_click "$formatted" '▶️'
  agy_expect_tg 'editMessage.*Task Completed'
  formatted="$(agy_tg 'editMessage.*Task Completed')"
  printf '%s\n' "$formatted" >> "$format_pages"
  jq -e --argjson id "$format_id" --arg label "$page/$total_pages" \
    '.result.message_id == $id and any(.result.reply_markup.inline_keyboard[][]?; .text == $label)' \
    <<< "$formatted" >/dev/null || fail "TC3: expected page $page/$total_pages on message $format_id"
done
jq -e 'tostring|contains("AGY_FORMAT_TAIL")' <<< "$formatted" >/dev/null ||
  fail "TC3: Telegram pagination lost the end of the response"

python3 - "$format_pages" "$(agy_transcript)" <<'PY' || fail "TC3: Telegram rich pages did not preserve the formatted reply"
import json
import sys

with open(sys.argv[1], encoding="utf-8") as pages:
    blocks = [
        block
        for row in map(json.loads, pages)
        for block in row["result"]["rich_message"]["blocks"][1:]
    ]
with open(sys.argv[2], encoding="utf-8") as transcript:
    replies = [
        row["content"]
        for row in map(json.loads, transcript)
        if row.get("type") == "PLANNER_RESPONSE" and "AGY_FORMAT_HEAD" in (row.get("content") or "")
    ]

prefix = "Antigravity Telegram format testing line "
expected = [f"{prefix}{number}" for number in range(1, 91)]
assert replies, "Missing native formatted reply"
native_lines = [line for line in replies[-1].splitlines() if line.startswith(prefix)]
paragraphs = [block["text"] for block in blocks if block["type"] == "*tg.PageBlockParagraph"]
telegram_lines = [
    line
    for paragraph in paragraphs
    for line in paragraph.splitlines()
    if line.startswith(prefix)
]
assert native_lines == expected, "The native reply must contain numbered lines 1 through 90"
assert telegram_lines == native_lines, "The Telegram pages must contain the same complete lines in order"
assert any("中文" in paragraph for paragraph in paragraphs), "Missing Chinese paragraph text"
assert any(block["type"] == "*tg.PageBlockTable" for block in blocks), "Missing rich table"
assert any(block["type"] == "*tg.PageBlockPreformatted" and "AGY_CODE" in block["text"] for block in blocks), "Missing rich code block"
PY

printf '%s\n' 'AGY_HISTORY_FILE_8DC9' > "$work/history.txt"
read_prompt="Use read_file on $work/history.txt and reply with its exact text."
agy_turn "$read_prompt" AGY_HISTORY_FILE_8DC9
read_notification="$(agy_tg 'Task Completed.*AGY_HISTORY_FILE_8DC9')"
read_reply_target="$(jq -ce '
  .result
  | (.text // ([.rich_message.blocks[]? | select(.type=="*tg.PageBlockDetails") | .blocks[]?.text
    | select(type=="string")] | join("\n"))) as $text
  | ($text | split("\n") | map(select(startswith("📟 "))) | .[0]) as $pane
  | select($pane != null)
  | {reply_to_msg_id:.message_id, reply_to_text:$pane}
' <<< "$read_notification")" || fail "TC3: the Read turn notification did not include its reply target"

agy_mark
agy_update "/bot_settings"
agy_expect_tg 'Routes.*callback_data|callback_data.*Routes'
settings="$(agy_tg 'Routes.*callback_data|callback_data.*Routes')"
agy_mark
agy_click "$settings" Routes
agy_expect_tg 'editMessageText.*🗺 Routes'
routes="$(agy_tg 'editMessageText.*🗺 Routes')"
jq -e --argjson id "$(jq -er '.result.message_id' <<< "$settings")" '
  .result.message_id == $id and
  ([.result.reply_markup.inline_keyboard[][]] |
    length > 0 and all(.[]; (.callback_data // "" | contains("agy_history") | not)))
' <<< "$routes" >/dev/null || fail "TC3: Routes did not open without a history control"
printf '%s\n' "$routes" > "$AGY_EVIDENCE/history-routes.jsonl"

agy_mark
agy_update "/bot_history"
agy_expect_tg 'sendMessage.*Antigravity history · messages'
direct_history="$(agy_tg 'sendMessage.*Antigravity history · messages')"
jq -e 'any(.result.reply_markup.inline_keyboard[][]; .text=="Show tools")' <<< "$direct_history" >/dev/null ||
  fail "TC3: the history command did not start with tools hidden"

agy_mark
agy_update "/bot_history" "$read_reply_target"
agy_expect_tg 'sendMessage.*Antigravity history · messages'
history="$(agy_tg 'sendMessage.*Antigravity history · messages')"
jq -e --argjson direct "$direct_history" '
  .result.message_id != $direct.result.message_id and .result.text == $direct.result.text and
  .result.reply_markup == $direct.result.reply_markup
' <<< "$history" >/dev/null || fail "TC3: replying to the Read notification did not open the same Antigravity history"
printf '%s\n' "$direct_history" "$history" > "$AGY_EVIDENCE/history-command.jsonl"

agy_collect_history_pages() {
  local current="$1" id="$2" toggle="$3" evidence="$4" total page
  total="$(jq -er '[.result.reply_markup.inline_keyboard[][]?.text | select(test("^1/[0-9]+$"))]
    | .[0] | split("/")[1] | tonumber | select(. > 1)' <<< "$current")" ||
    fail "TC3: the Antigravity history did not span multiple pages"
  : > "$evidence"
  for ((page = 1; page <= total; page++)); do
    printf '%s\n' "$current" >> "$evidence"
    jq -e --argjson id "$id" --arg label "$page/$total" --arg toggle "$toggle" '
      .result.message_id == $id and
      any(.result.reply_markup.inline_keyboard[][]; .text == $label) and
      any(.result.reply_markup.inline_keyboard[][]; .text == $toggle)
    ' <<< "$current" >/dev/null || fail "TC3: unexpected history page or toggle for message $id"
    if ((page < total)); then
      agy_mark
      agy_click "$current" '▶️'
      agy_expect_tg 'editMessageText.*Antigravity history · messages'
      current="$(agy_tg 'editMessageText.*Antigravity history · messages')"
    fi
  done
}

history_id="$(jq -er '.result.message_id' <<< "$history")"
history_with_tools="$AGY_EVIDENCE/history-with-tools.jsonl"
history_without_tools="$AGY_EVIDENCE/history-without-tools.jsonl"
agy_mark
agy_click "$history" 'Show tools'
agy_expect_tg 'editMessageText.*Antigravity history · messages.*Hide tools'
agy_collect_history_pages "$(agy_tg 'editMessageText.*Antigravity history · messages.*Hide tools')" \
  "$history_id" 'Hide tools' "$history_with_tools"

agy_mark
agy_click "$(tail -1 "$history_with_tools")" 'Hide tools'
agy_expect_tg 'editMessageText.*Antigravity history · messages.*Show tools'
agy_collect_history_pages "$(agy_tg 'editMessageText.*Antigravity history · messages.*Show tools')" \
  "$history_id" 'Show tools' "$history_without_tools"

for tool_count in 1 0; do
  history_pages="$history_with_tools"
  if [ "$tool_count" = 0 ]; then
    history_pages="$history_without_tools"
  fi
  jq -es --arg prompt "$read_prompt" --arg reply 'AGY_HISTORY_FILE_8DC9' \
    --arg tool "Read $work/history.txt" --argjson count "$tool_count" '
      def occurrences($line): map(select(. == $line)) | length;
      [.[].result.text | split("\n")[]] as $lines
      | ($lines | occurrences($tool)) == $count
        and ($lines | occurrences($prompt)) == 1
        and ($lines | occurrences($reply)) == 1
        and (last.result.text | split("\n") | index($reply)) != null
    ' "$history_pages" >/dev/null || fail "TC3: unexpected Read entries or reply in the Telegram history"
done

./tg-cli --config-dir "$TEST_CONFIG_DIR" session log --port "$TEST_PORT" --name messages --lines 20 > "$AGY_EVIDENCE/messages-cli.txt"
rg -q AGY_HISTORY_FILE_8DC9 "$AGY_EVIDENCE/messages-cli.txt" ||
  fail "TC3: the tool turn is missing from CLI history"
agy_api 'session/log?name=messages&lines=20&no_tools=1' | jq -e '.messages|all(.tool!="Read")' >/dev/null ||
  fail "TC3: Read was not filtered from CLI history"
agy_api 'session/log?name=messages&lines=20' | jq -e '.messages|any(.tool=="Read")' >/dev/null ||
  fail "TC3: Read was absent from unfiltered CLI history"
pass "TC3: real topic replies, long Markdown pagination and shared history query"

agy_mark
espeak -s 135 -w "$work/speech.wav" 'Good morning from the telegram test. Reply with the word pineapple.'
ffmpeg -loglevel error -i "$work/speech.wav" -c:a libopus "$work/speech.ogg"
voice="$(agy_upload "$work/speech.ogg" sendVoice voice)"
agy_update "" "$(jq -ce '.result | {msg_id:.message_id,voice:{file_id:.voice.file_id}}' <<< "$voice")"
agy_expect_tg 'Task Completed.*[Pp]ineapple'
agy_idle
agy_expect_tg 'editMessageText.*🗣️.*[Pp]ineapple'
jq -se '[.[] | select(.type=="USER_INPUT" and ((.content // "") | test("reply with the word pineapple"; "i")))] | length == 1' \
  "$(agy_transcript)" >/dev/null || fail "TC4: voice text was not submitted exactly once"
agy_tg_window |
  jq -se --argjson topic "$AGY_TOPIC" '
    [.[] | select(.ok and .method=="sendRichMessage" and (.result | type)=="object")
      | select(((.result.message_thread_id // .request.message_thread_id // -1) | tonumber)==$topic)
      | .result.rich_message | tostring
      | select(contains("Task Completed") and test("pineapple"; "i"))] | length == 1
  ' >/dev/null || fail "TC4: Telegram did not acknowledge exactly one rich voice reply"

printf '%s\n' 'AGY_MEDIA_DOC_961A' > "$work/media-document.txt"
album_photo_upload="$(agy_upload "$work/color.png" sendPhoto photo)"
album_photo="$(jq -er 'select(.ok) | .result.photo[-1].file_id' <<< "$album_photo_upload")"
album_msg="$(jq -er 'select(.ok) | .result.message_id | numbers | select(. > 0)' <<< "$album_photo_upload")"
album_doc_upload="$(agy_upload "$work/media-document.txt" sendDocument document)"
document="$(jq -er 'select(.ok) | .result.document.file_id' <<< "$album_doc_upload")"
album_doc_msg="$(jq -er 'select(.ok) | .result.message_id | numbers | select(. > 0)' <<< "$album_doc_upload")"
[ "$album_msg" -lt "$album_doc_msg" ] || fail "TC4: album photo was not uploaded before its document"
id="$(agy_conversation)"
agy_mark
agy_start_foreground "$work/foreground" AGY_MEDIA_BUSY
agy_expect_tg '\[messages\] Working'
agy_update "" "$(jq -nc --arg f "$album_photo" --argjson msg "$album_msg" '{media_group_id:"agy-album",msg_id:$msg,photo:{file_id:$f},caption:"AGY_ALBUM_CAPTION: Reply with the dominant image color and read the exact token from the attached document."}')"
agy_update "" "$(jq -nc --arg f "$document" --argjson msg "$album_doc_msg" '{media_group_id:"agy-album",msg_id:$msg,document:{file_id:$f,file_name:"media-document.txt"}}')"
agy_expect_tg 'Queued.*AGY_ALBUM_CAPTION'
album_previous_tools="$(agy_hook_count "$id" PreToolUse)"
album_next_tool() {
  [ "$(agy_hook_count "$id" PreToolUse)" -gt "$album_previous_tools" ]
}
agy_wait 20 "another foreground tool while the album is queued" album_next_tool
agy_wait 20 "native command while the album is queued" agy_foreground_busy album-queued
[ ! -e "$AGY_FOREGROUND_DIR/prince-arrived" ] &&
  [ "$(agy_text_count USER_INPUT AGY_ALBUM_CAPTION)" = 0 ] ||
  fail "TC4: Antigravity received the album while the foreground command was busy"
agy_release_foreground
agy_expect_tg 'Task Completed.*AGY_MEDIA_BUSY'
agy_expect_tg 'Task Completed.*AGY_MEDIA_DOC_961A'
agy_idle
[ "$(agy_conversation)" = "$id" ] || fail "TC4: busy album changed the native conversation"
agy_assert_foreground_turn true
[ "$(agy_text_count USER_INPUT AGY_ALBUM_CAPTION)" = 1 ] ||
  fail "TC4: busy album was not submitted exactly once"
jq -se 'any(.[]; .type=="USER_INPUT" and (.content|contains("AGY_ALBUM_CAPTION")) and ((.media // [])|length)==1)' "$(agy_transcript)" >/dev/null ||
  fail "TC4: Antigravity transcript did not record one native image on the album turn"
agy_text_count PLANNER_RESPONSE 'AGY_MEDIA_DOC_961A' | rg -q '^[1-9]' ||
  fail "TC4: document content missing from the assistant response"
agy_tg 'Task Completed.*([Rr]ed.*AGY_MEDIA_DOC_961A|AGY_MEDIA_DOC_961A.*[Rr]ed)' | rg '.' >/dev/null ||
  fail "TC4: image color and document content were not returned together"
agy_media_receipt_check tc4-album-reaction "$album_msg:AGY_ALBUM_CAPTION:" > "$AGY_EVIDENCE/tc4-album-reaction-proof.json" ||
  fail "TC4: a foreground tool or another turn cleared the queued album reaction before its own input"
pass "TC4: real Telegram voice and media IDs, native image and document, busy album submitted once"
agy_close
