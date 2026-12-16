#!/bin/bash
set -euo pipefail
SCRIPT_DIR="$(cd "$(dirname "$0")" && pwd)"
source "${SCRIPT_DIR}/codex_common.sh"

echo ""
echo "--- CapturePane test ---"

ensure_infrastructure

start_codex "e2e-codex-10"
pane_log "[capture_pane] BEFORE test"

# Test CapturePane via HTTP API endpoint
ENCODED_PANE=$(printf '%s' "$E2E_PANE" | python3 -c "import sys,urllib.parse; print(urllib.parse.quote(sys.stdin.read()))")
CAPTURE_RESP=$(curl -s "http://127.0.0.1:$TEST_PORT/capture?target=$ENCODED_PANE")

if [ -n "$CAPTURE_RESP" ] && [ "$CAPTURE_RESP" != "null" ] && [ ${#CAPTURE_RESP} -gt 10 ]; then
  pass "CapturePane: /capture API returns content"
else
  fail "CapturePane: /capture API returned empty or error - response: $CAPTURE_RESP"
fi
pane_log "[capture_pane] AFTER test"

(
  forum="${E2E_FORUM_CHAT_ID:-}"
  [[ "$forum" =~ ^-100[0-9]+$ ]] || fail "CapturePane: E2E_FORUM_CHAT_ID must identify a test forum"
  evidence="$(mktemp -d "${TMPDIR:-/tmp}/tg-cli-capture.XXXXXXXX")"
  session="phase10-capture-$E2E_RUN_ID"
  topic=""
  tail_marker="CAPTURE_TAIL_$E2E_RUN_ID"
  echo "  CapturePane evidence: $evidence"

  capture_telegram() {
    e2e_telegram "$1" -H 'Content-Type: application/json' -d "$2"
  }

  capture_cleanup() {
    local rc=$?
    $TMUX_TEST kill-session -t "=$session" 2>/dev/null || true
    if [ -n "$topic" ]; then
      capture_telegram deleteForumTopic "$(jq -n --argjson chat "$forum" --argjson topic "$topic" \
        '{chat_id:$chat,message_thread_id:$topic}')" >/dev/null || true
    fi
    return "$rc"
  }
  trap capture_cleanup EXIT

  capture_wait() {
    local label="$1" deadline=$((SECONDS + TIMEOUT))
    shift
    until "$@"; do
      (( SECONDS < deadline )) || fail "CapturePane: timeout waiting for $label"
      sleep 0.2
    done
  }

  capture_receipt() {
    local offset="$1" method="$2" message="$3"
    e2e_tg_receipts_since "$offset" | jq -ces --arg method "$method" --argjson msg "$message" \
      --argjson chat "$forum" --argjson topic "$topic" '
        map(select(.method==$method and .ok==true and (.result | type)=="object")
          | select(.result.chat.id==$chat and .result.message_thread_id==$topic)
          | select(($msg==0 or .result.message_id==$msg) and
            (.request.rich_message.html | strings | startswith("📺 Pane Capture<br>"))))
        | last | select(. != null)'
  }

  # A separate terminal fixture keeps the capture deterministic while preserving the live Codex check above.
  python3 - "$evidence/source.txt" "$tail_marker" <<'PY'
import html
from pathlib import Path
import sys

lines = []
for number in range(1, 361):
    lines.append(f"CAPTURE-{number:04d} " + "隔离终端中文记录" * 5 + " <&>")
    if number % 3 == 0:
        lines.append("")
lines.append(f"输入> 末尾中文 <&> {sys.argv[2]}")
body = "\n".join(lines)
escaped = html.escape(body, quote=False)
old_html = "📺 Pane Capture<br>" + escaped.replace("\n", "<br>")
assert len(escaped) < 29_800 and len(old_html.encode()) > 41_527
Path(sys.argv[1]).write_text(body + "\n", encoding="utf-8")
PY
  printf -v source_file '%q' "$evidence/source.txt"
  target="$($TMUX_TEST new-session -d -x 120 -y 32 -s "$session" -P -F '#{pane_id}@#{socket_path}' "cat $source_file; sleep $((TIMEOUT * 2))")"
  pane="${target%@*}"
  capture_pane_ready() {
    $TMUX_TEST capture-pane -t "$pane" -p -S - > "$evidence/pane.txt" &&
      grep -Fq "$tail_marker" "$evidence/pane.txt"
  }
  capture_wait "deterministic terminal text" capture_pane_ready
  topic="$(capture_telegram createForumTopic "$(jq -n --argjson chat "$forum" --arg name "$E2E_RUN_ID Capture" \
    '{chat_id:$chat,name:$name}')" | jq -er '.result.message_thread_id')"
  reply_text="📟 $target"
  anchor="$(capture_telegram sendMessage "$(jq -n --argjson chat "$forum" --argjson topic "$topic" --arg text "$reply_text" \
    '{chat_id:$chat,message_thread_id:$topic,text:$text}')" | jq -er '.result.message_id')"

  for command in /p /bot_capture; do
    pages="$evidence/${command#/}"
    mkdir "$pages"
    mark="$(wc -l < "$LOG_FILE")"
    # The poller-equivalent update goes through the normal reply-to-pane command handler.
    jq -n --arg text "$command" --argjson chat "$forum" --argjson topic "$topic" --argjson sender "$DEFAULT_CHAT_ID" \
      --argjson anchor "$anchor" --arg reply "$reply_text" \
      '{chat_id:$chat,chat_type:"supergroup",topic_id:$topic,topic_message:true,
        sender_id:$sender,text:$text,reply_to_msg_id:$anchor,reply_to_text:$reply}' |
      curl -fsS --max-time 15 -H 'Content-Type: application/json' -d @- "http://127.0.0.1:$TEST_PORT/test/update" |
      jq -e '.ok == true' >/dev/null
    capture_wait "$command send receipt" capture_receipt "$mark" sendRichMessage 0 > "$pages/first-receipt.json"
    msg="$(jq -er '.result.message_id' "$pages/first-receipt.json")"
    total="$(jq -er '
      [.result.reply_markup.inline_keyboard[][].text
       | select(test("^[0-9]+/[0-9]+$")) | split("/") | map(tonumber)]
      | first | select(.[0]==.[1] and .[1]>1) | .[1]
    ' "$pages/first-receipt.json")"
    printf -v page_file '%s/page-%05d.json' "$pages" "$total"
    mv "$pages/first-receipt.json" "$page_file"
    for (( page=total-1; page>=1; page-- )); do
      mark="$(wc -l < "$LOG_FILE")"
      curl -fsS --max-time "$TIMEOUT" "http://127.0.0.1:$TEST_PORT/callback?chat_id=$forum&msg_id=$msg&page=$page" >/dev/null
      printf -v page_file '%s/page-%05d.json' "$pages" "$page"
      capture_wait "$command page $page edit receipt" capture_receipt "$mark" editMessageText "$msg" > "$page_file"
    done
    python3 - "$pages" "$evidence/source.txt" "$evidence/pane.txt" <<'PY'
import html
import json
from pathlib import Path
import sys

pages = sorted(Path(sys.argv[1]).glob("page-*.json"))
source = Path(sys.argv[2]).read_text(encoding="utf-8").rstrip("\n")
assert source == Path(sys.argv[3]).read_text(encoding="utf-8").rstrip("\n"), "tmux fixture wrapped or changed"
body = []
delivered = []
for number, page in enumerate(pages, 1):
    receipt = json.loads(page.read_text(encoding="utf-8"))
    request = receipt["request"]["rich_message"]["html"]
    assert request.startswith("📺 Pane Capture<br>") and len(request.encode()) <= 32_000, page
    body.append(html.unescape(request.removeprefix("📺 Pane Capture<br>").replace("<br>", "\n")))
    result = receipt["result"]
    text = "\n".join(block["text"] for block in result["rich_message"]["blocks"] if block["type"] == "*tg.PageBlockParagraph")
    assert text.startswith("📺 Pane Capture\n"), page
    delivered.extend(line for line in text.removeprefix("📺 Pane Capture\n").splitlines() if line)
    labels = [button["text"] for row in result["reply_markup"]["inline_keyboard"] for button in row]
    assert f"{number}/{len(pages)}" in labels and "📗 Collapse" in labels and "🗑 Delete" in labels, page
    assert receipt["method"] == ("sendRichMessage" if number == len(pages) else "editMessageText"), page
    if number == len(pages):
        assert text.rstrip().endswith(source.splitlines()[-1]), "first Telegram message lost the complete input line"
assert "".join(body) == source, "request page boundaries lost or duplicated pane content"
assert delivered == [line for line in source.splitlines() if line], "Telegram receipts lost, reordered, or changed pane lines"
PY
    pass "CapturePane: $command delivers the tail first, then reconstructs all numbered lines from Telegram receipts"
  done

  legacy_text='📺 Pane Capture — ordinary HTML conversion'
  capture_telegram editMessageText "$(jq -n --argjson chat "$forum" --argjson msg "$msg" --arg text "$legacy_text" --argjson topic "$topic" \
    '{chat_id:$chat,message_thread_id:$topic,message_id:$msg,parse_mode:"HTML",text:$text}')" > "$evidence/legacy-edit.json"
  jq -e --argjson msg "$msg" --argjson chat "$forum" --arg text "$legacy_text" \
    '.ok == true and .result.chat.id == $chat and .result.message_id == $msg and .result.text == $text' \
    "$evidence/legacy-edit.json" >/dev/null
  pass "CapturePane: Telegram accepts an ordinary HTML edit of the original rich message"
)
