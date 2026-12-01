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
jq -e '(.request|tostring|contains("中文")) and (.request|tostring|test("<table|AGY_CODE"))' <<< "$formatted" >/dev/null ||
  fail "TC3: expected Chinese and formatted table/code in the Telegram output"
jq -e '[.result.reply_markup.inline_keyboard[][]? | select(.text=="▶️")]|length==1' <<< "$formatted" >/dev/null ||
  fail "TC3: the long formatted reply did not paginate"
while jq -e '[.result.reply_markup.inline_keyboard[][]? | select(.text=="▶️")]|length==1' <<< "$formatted" >/dev/null; do
  agy_mark
  agy_click "$formatted" '▶️'
  agy_expect_tg 'editMessage.*Task Completed'
  formatted="$(agy_tg 'editMessage.*Task Completed')"
done
jq -e 'tostring|contains("AGY_FORMAT_TAIL")' <<< "$formatted" >/dev/null ||
  fail "TC3: Telegram pagination lost the end of the response"

printf '%s\n' 'AGY_HISTORY_FILE_8DC9' > "$work/history.txt"
agy_turn "Use read_file on $work/history.txt and reply with its exact text." AGY_HISTORY_FILE_8DC9
agy_mark
agy_update "/bot_settings"
agy_expect_tg 'Routes.*callback_data|callback_data.*Routes'
agy_click "$(agy_tg 'Routes.*callback_data|callback_data.*Routes')" Routes
agy_expect_tg 'History · messages'
agy_click "$(agy_tg 'History · messages')" 'History · messages'
agy_expect_tg 'Antigravity history · messages'
history="$(agy_tg 'Antigravity history · messages')"
agy_click "$history" 'Show tools'
agy_expect_tg 'Hide tools'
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
voice="$(agy_upload "$work/speech.ogg" sendVoice voice | jq -er '.result.voice.file_id')"
agy_update "" "$(jq -nc --arg id "$voice" '{voice:{file_id:$id}}')"
agy_expect_tg 'Task Completed.*[Pp]ineapple'
agy_idle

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
