#!/bin/bash

CONTEXT_EVIDENCE="${E2E_CONTEXT_EVIDENCE:-$TEST_CONFIG_DIR/context-evidence}"
mkdir -p "$CONTEXT_EVIDENCE"

context_route() {
  local topic_request
  CONTEXT_CHAT="${E2E_FORUM_CHAT_ID:?Set the Telegram test forum ID}"
  topic_request=$(jq -n --argjson chat "$CONTEXT_CHAT" --arg name "$E2E_RUN_ID-$2" '{chat_id:$chat,name:$name}')
  CONTEXT_TOPIC=$(e2e_telegram createForumTopic -H 'Content-Type: application/json' -d "$topic_request" |
    jq -er '.result.message_thread_id')
  jq -n --arg name "$2" --argjson chat "$CONTEXT_CHAT" --argjson topic "$CONTEXT_TOPIC" \
    '{name:$name,chat_id:$chat,topic_id:$topic}' |
    curl -fsS -H 'Content-Type: application/json' -d @- "http://127.0.0.1:$TEST_PORT/route/bind" |
    jq -e '.ok' >/dev/null
  curl -fsSG --data-urlencode "session_id=$1" --data-urlencode "name=$2" \
    "http://127.0.0.1:$TEST_PORT/session/name" | jq -e '.ok' >/dev/null
}

context_close() {
  [ -z "${CONTEXT_TOPIC:-}" ] || e2e_telegram deleteForumTopic \
    -H 'Content-Type: application/json' -d "$(jq -n --argjson chat "$CONTEXT_CHAT" --argjson topic "$CONTEXT_TOPIC" '{chat_id:$chat,message_thread_id:$topic}')" >/dev/null
}

context_start_compaction() {
  local pane="${E2E_PANE%@*}" before draft deadline=$((SECONDS + 5))
  pane_log "Before native /compact"
  before=$($TMUX_TEST capture-pane -pt "$pane")
  $TMUX_TEST send-keys -lt "$pane" /compact
  until draft=$($TMUX_TEST capture-pane -pt "$pane") && [ "$before" != "$draft" ] &&
    rg -q '^\s*([❯›]\s*)?/compact\s*$' <<< "$draft"; do
    (( SECONDS < deadline )) || fail "Native /compact draft did not appear"
    sleep 0.2
  done
  $TMUX_TEST send-keys -t "$pane" Enter
}

context_wait_compaction_notice() {
  local deadline=$((SECONDS + 50))
  until e2e_tg_receipts_since "$1" | jq -es '
    any(.[]; .ok and
      (.request.rich_message.html // .request.text // "" | contains("Conversation compacted.")))' >/dev/null; do
    (( SECONDS < deadline )) || fail "No Telegram receipt for native compaction"
    sleep 1
  done
}

compaction_verify_receipts() {
  jq -es --arg chat "$1" --arg topic "$2" --arg agent "$3" --argjson count "$4" '
    def message: .request.rich_message.html // .request.text // "";
    map(select(.ok)) |
    all(.[]; message | startswith("🟢 [" + $agent + "] Session Started") | not) and
    (map(select(message | contains("Conversation compacted."))) |
      length == $count and all(.[];
        .method == "sendRichMessage" and
        (.result.chat.id | tostring) == $chat and
        (.result.message_thread_id | tostring) == $topic and
        .result.message_id > 0 and
        (message | startswith("✅ [" + $agent + "] Task Completed") and
          contains("<summary>📋 Session</summary>") and (contains("📊 Context:") | not)) and
        .result.rich_message.blocks[1].type == "*tg.PageBlockDetails" and
        .result.rich_message.blocks[1].title == "📋 Session" and
        (.result.rich_message.blocks[1] | tostring | contains("📊 Context:") | not)))' >/dev/null
}

context_assert_compaction() {
  local evidence="$CONTEXT_EVIDENCE/$2-compaction-from-$1.jsonl"
  e2e_tg_receipts_since "$1" > "$evidence"
  compaction_verify_receipts "$CONTEXT_CHAT" "$CONTEXT_TOPIC" "$2" "$3" < "$evidence" ||
    fail "$2: expected $3 compaction notice(s) with no context and no session start"
  pass "$2: $3 compaction notice(s) with no context and no session start"
}

# Empty numeric fields expect the standard Session summary and missing usage fields.
context_verify() {
  local evidence="$CONTEXT_EVIDENCE/$2-$3"
  e2e_tg_receipts_since "$1" > "$evidence-receipts.jsonl"
  ./tg-cli --config-dir "$TEST_CONFIG_DIR" session log --name "$2" --port "$TEST_PORT" \
    --lines 5 --format json > "$evidence-log.json" || fail "$2: cannot read session log"
  python3 - "$evidence" "$3" "$4" "$5" "$6" "${7:-$CONTEXT_CHAT}" "${8:-$CONTEXT_TOPIC}" \
    "${CONTEXT_BEFORE_USAGE:-}" <<'PY' || fail "$2: context evidence differs for $3"
import html
import json
import re
import sys
from pathlib import Path

stem, marker, pct, used, total, chat, topic, previous = sys.argv[1:]
def text(value):
    if isinstance(value, dict):
        return text(value.get("text", value.get("blocks", "")))
    if isinstance(value, list):
        return "".join(map(text, value))
    return value

def inside(lines, context):
    pane = next(i for i, line in enumerate(lines) if line.startswith("📟 "))
    cli = next(i for i, line in enumerate(lines) if line.startswith("🖥 "))
    values = [i for i, line in enumerate(lines) if line.startswith("📊 Context: ")]
    assert pane < cli and (not values if context is None else
                          len(values) == 1 and pane < values[0] < cli and lines[values[0]] == context), lines

def format_tokens(value, millions=False):
    if not value:
        return ""
    tokens = int(value)
    return f"{tokens / 1_000_000:.1f}M" if millions and tokens >= 1_000_000 else f"{tokens / 1000:.1f}k"

def log_usage(suffix, pct, used, total):
    log = json.loads(Path(stem + suffix).read_text())
    assert (log["context_pct"], log["context_used"], log["context_total"]) == (
        int(pct or 0), format_tokens(used), format_tokens(total)), log
    return f"{pct}% ({format_tokens(used, True)}/{format_tokens(total, True)})" if pct else ""

values = [log_usage("-log.json", pct, used, total)]
# CC can make a second statusline callback after the reply is already sent.
if previous:
    values.append(log_usage("-before-log.json", *previous.split()))
summaries = {f"📋 C:{value}" if value else "📋 Session": value for value in values}

receipts = [json.loads(line) for line in Path(stem + "-receipts.jsonl").read_text().splitlines()]
matching = [r for r in receipts if r["method"] in ("sendRichMessage", "editMessageText") and
            r.get("ok") and str(r["result"]["chat"]["id"]) == chat and
            str(r["result"].get("message_thread_id", 0)) == topic and
            marker in r["request"].get("rich_message", {}).get("html", "")]
assert matching, f"No successful rich Telegram receipt for {marker} in {chat}/{topic}"
receipt = matching[-1]
Path(stem + "-receipt.json").write_text(json.dumps(receipt, ensure_ascii=False, indent=2) + "\n")
html_request = receipt["request"]["rich_message"]["html"]
match = re.search(r"<details><summary>(.*?)</summary>(.*?)</details>(.*)", html_request, re.S)
assert match and html.unescape(match[1]) in summaries, html_request
summary = html.unescape(match[1])
context = f"📊 Context: {summaries[summary]}" if summaries[summary] else None
inside(html.unescape(re.sub(r"<[^>]+>", "", match[2].replace("<br>", "\n"))).splitlines(), context)
assert marker in match[3] and all(label not in match[3] for label in ("📊 Context: ", "🖥 ")), html_request
head, detail, *body = receipt["result"]["rich_message"]["blocks"]
assert detail["type"] == "*tg.PageBlockDetails" and text(detail["title"]) == summary, detail
inside(text(detail).splitlines(), context)
assert marker in text(body) and all(label not in text(body) for label in ("📊 Context: ", "🖥 ")), body
PY
  pass "$2: native context matches session log and Telegram request and reply for $3"
}
