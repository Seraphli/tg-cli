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
paragraphs = [block["text"] for block in blocks if block["type"] == "paragraph"]
telegram_lines = [
    line
    for paragraph in paragraphs
    if "AGY_FORMAT_HEAD" not in paragraph and "AGY_FORMAT_TAIL" not in paragraph
    for line in paragraph.splitlines()
]
assert native_lines == expected, "The native reply must contain numbered lines 1 through 90"
assert telegram_lines == native_lines, "The Telegram pages must contain the same complete lines in order"
assert any("中文" in paragraph for paragraph in paragraphs), "Missing Chinese paragraph text"
assert any(block["type"] == "table" for block in blocks), "Missing rich table"
assert any(block["type"] == "pre" and "AGY_CODE" in block["text"] for block in blocks), "Missing rich code block"
PY

printf '%s\n' 'AGY_HISTORY_FILE_8DC9' > "$work/history.txt"
read_prompt="Use read_file on $work/history.txt and reply with its exact text."
agy_turn "$read_prompt" AGY_HISTORY_FILE_8DC9
read_notification="$(agy_tg 'Task Completed.*AGY_HISTORY_FILE_8DC9')"
read_reply_target="$(jq -ce '
  .result
  | (.text // ([.rich_message.blocks[]? | select(.type=="details") | .blocks[]?.text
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

agy_cooldown 'TC4 voice and media'
agy_mark
espeak -s 135 -w "$work/speech.wav" 'Good morning from the telegram test. Reply with the word pineapple.'
ffmpeg -loglevel error -i "$work/speech.wav" -c:a libopus "$work/speech.ogg"
voice="$(agy_upload "$work/speech.ogg" sendVoice voice | jq -er '.result.voice.file_id')"
agy_update "" "$(jq -nc --arg id "$voice" '{voice:{file_id:$id}}')"
agy_expect_tg 'Task Completed.*[Pp]ineapple'
agy_idle
agy_expect_tg 'editMessageText.*🗣️.*[Pp]ineapple'
jq -se '[.[] | select(.type=="USER_INPUT" and ((.content // "") | test("reply with the word pineapple"; "i")))] | length == 1' \
  "$(agy_transcript)" >/dev/null || fail "TC4: voice text was not submitted exactly once"
tail -n "+$((AGY_BEGIN + 1))" "$AGY_EVIDENCE/telegram.jsonl" |
  jq -se --argjson topic "$AGY_TOPIC" '
    [.[] | select(.ok and .method=="sendRichMessage" and (.result | type)=="object")
      | select(((.result.message_thread_id // .request.message_thread_id // -1) | tonumber)==$topic)
      | .result.rich_message | tostring
      | select(contains("Task Completed") and test("pineapple"; "i"))] | length == 1
  ' >/dev/null || fail "TC4: Telegram did not acknowledge exactly one rich voice reply"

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
printf '%s\n' 'AGY_MEDIA_DOC_961A' > "$work/media-document.txt"
photo="$(agy_upload "$work/color.png" sendPhoto photo | jq -er '.result.photo[-1].file_id')"
document="$(agy_upload "$work/media-document.txt" sendDocument document | jq -er '.result.document.file_id')"
touch "$AGY_EVIDENCE/hold-model"
agy_mark
agy_update "Reply with AGY_MEDIA_BUSY. Do not use tools."
agy_expect_tg 'Working'
agy_update "" "$(jq -nc --arg f "$photo" '{media_group_id:"agy-album",msg_id:610000010,photo:{file_id:$f},caption:"AGY_ALBUM_CAPTION: Reply with the dominant image color and read the exact token from the attached document."}')"
agy_update "" "$(jq -nc --arg f "$document" '{media_group_id:"agy-album",msg_id:610000011,document:{file_id:$f,file_name:"media-document.txt"}}')"
agy_expect_tg 'Queued.*AGY_ALBUM_CAPTION'
rm -f "$AGY_EVIDENCE/hold-model"
agy_expect_tg 'Task Completed.*AGY_MEDIA_DOC_961A'
agy_idle
[ "$(agy_text_count USER_INPUT AGY_ALBUM_CAPTION)" = 1 ] ||
  fail "TC4: busy album was not submitted exactly once"
jq -se 'any(.[]; .type=="USER_INPUT" and (.content|contains("AGY_ALBUM_CAPTION")) and ((.media // [])|length)==1)' "$(agy_transcript)" >/dev/null ||
  fail "TC4: Antigravity transcript did not record one native image on the album turn"
agy_text_count PLANNER_RESPONSE 'AGY_MEDIA_DOC_961A' | rg -q '^[1-9]' ||
  fail "TC4: document content missing from the assistant response"
agy_tg 'Task Completed.*([Rr]ed.*AGY_MEDIA_DOC_961A|AGY_MEDIA_DOC_961A.*[Rr]ed)' | rg '.' >/dev/null ||
  fail "TC4: image color and document content were not returned together"
pass "TC4: real Telegram voice and media IDs, native image and document, busy album submitted once"
agy_close
