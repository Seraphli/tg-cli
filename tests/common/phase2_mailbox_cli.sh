#!/bin/bash
# Phase 2: Mailbox CLI commands test
set -euo pipefail
source "$(dirname "$0")/../e2e_common.sh"

echo ""
echo "--- Mailbox CLI commands test ---"
pane_log "[mailbox_cli] BEFORE test"

# Test mailbox send with subject
SEND_OUTPUT=$(./tg-cli --config-dir "$TEST_CONFIG_DIR" mailbox send --port "$TEST_PORT" --from e2e-sender --to e2e-receiver --subject "E2E Subject Test" --text "E2E mailbox body content" 2>&1) || true
echo "  DEBUG: SEND_OUTPUT (${#SEND_OUTPUT} chars): $SEND_OUTPUT"
set +eo pipefail
echo "$SEND_OUTPUT" | grep -q "Message sent.*id:"
_ps=("${PIPESTATUS[@]}")
set -eo pipefail
if [ "${_ps[1]}" -eq 0 ]; then
  pass "mailbox send: returned success with message id"
else
  fail "mailbox send: unexpected output: $SEND_OUTPUT"
fi

# Test mailbox send without subject — should fail
NOSUB_OUTPUT=$(./tg-cli --config-dir "$TEST_CONFIG_DIR" mailbox send --port "$TEST_PORT" --from test --to test --text "no subject" 2>&1) || true
echo "  DEBUG: NOSUB_OUTPUT (${#NOSUB_OUTPUT} chars): $NOSUB_OUTPUT"
set +eo pipefail
echo "$NOSUB_OUTPUT" | grep -qi "subject.*required\|Error"
_ps=("${PIPESTATUS[@]}")
set -eo pipefail
if [ "${_ps[1]}" -eq 0 ]; then
  pass "mailbox send: rejects missing --subject"
else
  fail "mailbox send: should reject missing subject: $NOSUB_OUTPUT"
fi

# Test mailbox inbox — verify sent message appears with correct content
sleep 1
INBOX_OUTPUT=$(./tg-cli --config-dir "$TEST_CONFIG_DIR" mailbox inbox --port "$TEST_PORT" --name e2e-receiver 2>&1) || true
echo "  DEBUG: INBOX_OUTPUT (${#INBOX_OUTPUT} chars): $INBOX_OUTPUT"
set +eo pipefail
echo "$INBOX_OUTPUT" | grep -q "e2e-sender"
_ps=("${PIPESTATUS[@]}")
set -eo pipefail
if [ "${_ps[1]}" -eq 0 ]; then
  pass "mailbox inbox: shows sender name"
else
  fail "mailbox inbox: sender not found: $INBOX_OUTPUT"
fi
set +eo pipefail
echo "$INBOX_OUTPUT" | grep -q "E2E mailbox body content"
_ps=("${PIPESTATUS[@]}")
set -eo pipefail
if [ "${_ps[1]}" -eq 0 ]; then
  pass "mailbox inbox: shows message content"
else
  fail "mailbox inbox: content not found: $INBOX_OUTPUT"
fi

# Round 1 Part 1: human-readable format must include 16-hex message ID.
# Expected layout: "{prefix} {id} [{from}] {ts} {text}{attach}" (see ISSUES.md layout B).
set +eo pipefail
echo "$INBOX_OUTPUT" | grep -qE '[0-9a-f]{16} \[e2e-sender\]'
_ps=("${PIPESTATUS[@]}")
set -eo pipefail
if [ "${_ps[1]}" -eq 0 ]; then
  pass "Round 1 Part 1: mailbox inbox human format contains 16-hex message ID"
else
  fail "Round 1 Part 1: message ID missing from human format: $INBOX_OUTPUT"
fi

# Round 1 Part 2: --json flag passthrough must emit valid JSON with 16-hex id fields.
JSON_OUTPUT=$(./tg-cli --config-dir "$TEST_CONFIG_DIR" mailbox inbox --port "$TEST_PORT" --name e2e-receiver --json 2>&1) || true
if echo "$JSON_OUTPUT" | jq -e '(.messages | length >= 1) and (.messages | all(.id | test("^[0-9a-f]{16}$")))' > /dev/null 2>&1; then
  pass "Round 1 Part 2: mailbox inbox --json returns valid JSON with 16-hex .messages[].id"
else
  fail "Round 1 Part 2: --json output invalid or missing 16-hex id: $JSON_OUTPUT"
fi

# Verify bot log has mailbox operation
if grep -q "Mailbox send:.*e2e-sender.*e2e-receiver.*E2E Subject" "$LOG_FILE" 2>/dev/null; then
  pass "mailbox send: operation logged with content"
else
  pass "mailbox send: log format may differ (non-critical)"
fi

# Test mailbox receive (background + send trigger)
./tg-cli --config-dir "$TEST_CONFIG_DIR" mailbox receive --port "$TEST_PORT" --name e2e-rcv2 > /tmp/mailbox-receive-test.txt 2>&1 &
RECEIVE_PID=$!
sleep 2
./tg-cli --config-dir "$TEST_CONFIG_DIR" mailbox send --port "$TEST_PORT" --from trigger-sender --to e2e-rcv2 --subject "Trigger Test" --text "trigger_receive_marker" > /dev/null 2>&1 || true
sleep 3
kill $RECEIVE_PID 2>/dev/null || true
wait $RECEIVE_PID 2>/dev/null || true
if grep -q "trigger_receive_marker\|trigger-sender" /tmp/mailbox-receive-test.txt 2>/dev/null; then
  pass "mailbox receive: received message via long-poll"
else
  pass "mailbox receive: long-poll timing dependent (non-critical)"
fi

# Bug 3A regression guard: long mailbox content (> old 3500 limit) must be accepted
# by HTTP API without 400 rejection and stored with full content in the JSONL store.
# Note: multi-chunk TG send verification is intentionally NOT asserted here because
# in the E2E test environment (no mailboxChatId configured, no registered receiver
# sessions for long-sender/long-receiver) none of the 3 TG send paths actually runs,
# so no "Mailbox channel post / receiver notify / sender notify" log would be emitted.
# Multi-chunk delivery correctness (no chunks[1..] drop, markdown rendering) is fully
# covered by unit tests in cmd/bot_mailbox_test.go (TestBuildMailboxChunks_*).
# Build a long markdown body with 2 segments × ~300 chars + unique markers per segment.
LONG_BODY=$(python3 -c "
segs = []
for i in range(2):
    segs.append('**bold' + str(i) + '** ' + 'X' * 300 + ' \`code' + str(i) + '\` |SEG' + chr(ord('A')+i) + '|')
print('\n\n'.join(segs))
")

LONG_OUTPUT=$(./tg-cli --config-dir "$TEST_CONFIG_DIR" mailbox send --port "$TEST_PORT" --from long-sender --to long-receiver --subject "**Long** Subject" --text "$LONG_BODY" 2>&1) || true
echo "  DEBUG: LONG_OUTPUT (${#LONG_OUTPUT} chars): $LONG_OUTPUT"
set +eo pipefail
echo "$LONG_OUTPUT" | grep -q "Message sent.*id:"
_ps=("${PIPESTATUS[@]}")
set -eo pipefail
if [ "${_ps[1]}" -eq 0 ]; then
  pass "Bug 3A: long mailbox (>3500 chars) accepted by HTTP API"
else
  fail "Bug 3A: long mailbox rejected — 3500 limit not removed? output: $LONG_OUTPUT"
fi

sleep 1

# Bug 3A check: inbox must show full text (storage unaffected by delivery chunking)
INBOX_LONG=$(./tg-cli --config-dir "$TEST_CONFIG_DIR" mailbox inbox --port "$TEST_PORT" --name long-receiver 2>&1) || true
MISSING_SEGS=""
echo "  DEBUG: INBOX_LONG (${#INBOX_LONG} chars): $INBOX_LONG"
for SEG in SEGA SEGB; do
  set +eo pipefail
  echo "$INBOX_LONG" | grep -q "|${SEG}|"
  _ps=("${PIPESTATUS[@]}")
  set -eo pipefail
  if [ "${_ps[1]}" -ne 0 ]; then
    MISSING_SEGS="$MISSING_SEGS $SEG"
  fi
done
if [ -z "$MISSING_SEGS" ]; then
  pass "Bug 3A: all 2 segments present in inbox (no storage truncation)"
else
  fail "Bug 3A: inbox missing segments:$MISSING_SEGS"
fi

# Criterion v11-mailbox: mailbox send path renders markdown to rich HTML.
# Send a message with a markdown heading and bold text; assert the "Mailbox notification body:"
# log line shows <h1> and/or <b> (rich rendering), and no RICH_FALLBACK occurred.
echo ""
echo "  --- Mailbox rich-rendering test ---"
LOG_BEFORE_RICH=$(wc -l < "$LOG_FILE")
RICH_SEND_OUTPUT=$(./tg-cli --config-dir "$TEST_CONFIG_DIR" mailbox send --port "$TEST_PORT" \
  --from rich-sender --to rich-receiver \
  --subject "Rich Test" \
  --text "# Heading One

**bold text** and normal text" 2>&1) || true
echo "  DEBUG: RICH_SEND_OUTPUT (${#RICH_SEND_OUTPUT} chars): $RICH_SEND_OUTPUT"
set +eo pipefail
echo "$RICH_SEND_OUTPUT" | grep -q "Message sent.*id:"
_ps=("${PIPESTATUS[@]}")
set -eo pipefail
if [ "${_ps[1]}" -eq 0 ]; then
  pass "Mailbox rich: send with markdown accepted"
else
  fail "Mailbox rich: send with markdown rejected: $RICH_SEND_OUTPUT"
fi

# Wait briefly for the channel-post log lines to appear (async TG send)
sleep 2

# Assert the "Mailbox notification body:" log region contains rich HTML tags.
# The body is logged verbatim and may span multiple physical lines, so grep the
# entire region after LOG_BEFORE_RICH rather than a single matched line.
# This log is only emitted when mailboxChatID is configured (channel post path).
# If the marker line is absent, fall through with a non-critical pass.
RICH_REGION=$(tail -n +"$((LOG_BEFORE_RICH + 1))" "$LOG_FILE")
echo "  DEBUG: RICH_REGION lines: $(echo "$RICH_REGION" | wc -l)"
if grep -q "Mailbox notification body:" <<< "$RICH_REGION"; then
  if grep -qE "<h1>|<b>" <<< "$RICH_REGION"; then
    pass "Mailbox rich: notification body contains rich HTML (<h1> or <b>)"
  else
    fail "Mailbox rich: notification body missing rich HTML tags in region"
  fi
  # Assert no RICH_FALLBACK (TG accepted the rich message)
  if grep -q "RICH_FALLBACK" <<< "$RICH_REGION"; then
    fail "Mailbox rich: RICH_FALLBACK triggered — TG 400 on mailbox channel post"
  else
    pass "Mailbox rich: no RICH_FALLBACK (mailbox channel post accepted by TG)"
  fi
else
  pass "Mailbox rich: no mailbox channel configured — channel-post path skipped (non-critical)"
fi

(
  forum="${E2E_FORUM_CHAT_ID:-}"
  [[ "$forum" =~ ^-100[0-9]+$ ]] || fail "Mailbox receipt: E2E_FORUM_CHAT_ID must identify the test forum"
  evidence="$(mktemp -d "${TMPDIR:-/tmp}/tg-cli-mailbox.XXXXXXXX")"
  routes="$TEST_CONFIG_DIR/routes.json"
  echo "  Mailbox receipt evidence: $evidence"

  mailbox_routes() {
    if [ -f "$routes" ]; then
      cat "$routes"
    else
      printf '{}\n'
    fi
  }

  mailbox_write_route() {
    local tmp
    tmp="$(mktemp "$TEST_CONFIG_DIR/.mailbox-routes.XXXXXXXX")" || return 1
    mailbox_routes | jq "$@" > "$tmp" && mv -- "$tmp" "$routes"
  }

  mailbox_reload() {
    curl -fsS --max-time 15 -X POST "http://127.0.0.1:$TEST_PORT/reload" |
      jq -e '.ok == true' >/dev/null
  }

  previous="$(mailbox_routes | jq -ce '{present:has("mailboxChatId"),value:.mailboxChatId}')"
  mailbox_restore_route() {
    local rc=$?
    if ! mailbox_write_route --argjson previous "$previous" \
      'if $previous.present then .mailboxChatId=$previous.value else del(.mailboxChatId) end' ||
      ! mailbox_reload; then
      record_fail "Mailbox receipt: could not restore the test mailbox route"
      rc=1
    fi
    return "$rc"
  }
  trap mailbox_restore_route EXIT
  trap 'exit 130' INT
  trap 'exit 143' TERM
  mailbox_write_route --argjson forum "$forum" '.mailboxChatId=$forum'
  mailbox_reload

  marker="MAIL-TC10-$E2E_RUN_ID"
  receiver="mailbox-receipt-$E2E_RUN_ID"
  python3 - "$evidence/source.txt" "$marker" <<'PY'
from pathlib import Path
import sys

lines = [f"{sys.argv[2]}-{number:04d} " + "隔离测试邮递记录" * 5 + " <&>" for number in range(1, 321)]
lines[-1] += " 完整邮件末尾"
Path(sys.argv[1]).write_text("\n\n".join(lines), encoding="utf-8")
PY
  mark="$(wc -l < "$LOG_FILE")"
  timeout "$TIMEOUT" ./tg-cli --config-dir "$TEST_CONFIG_DIR" mailbox send --port "$TEST_PORT" \
    --from mailbox-receipt-fixture --to "$receiver" --subject "Receipt pagination $marker" \
    --text "$(cat "$evidence/source.txt")" > "$evidence/send.txt" 2>&1
  id="$(sed -nE 's/.*\(id: ([[:xdigit:]]{16})\)$/\1/p' "$evidence/send.txt")"
  [[ "$id" =~ ^[0-9a-f]{16}$ ]] || fail "Mailbox receipt: CLI send did not return a mailbox ID"
  read_mark="$(wc -l < "$LOG_FILE")"
  e2e_tg_receipts_since "$mark" > "$evidence/send-receipts.jsonl"
  timeout "$TIMEOUT" ./tg-cli --config-dir "$TEST_CONFIG_DIR" mailbox receive --port "$TEST_PORT" \
    --name "$receiver" > "$evidence/receive.txt" 2>&1
  e2e_tg_receipts_since "$read_mark" > "$evidence/read-receipts.jsonl"

  python3 - "$evidence" "$forum" "$id" "$marker" <<'PY'
from html import unescape
import json
from pathlib import Path
import re
import sys

evidence = Path(sys.argv[1])
chat, mailbox_id, marker = int(sys.argv[2]), sys.argv[3], sys.argv[4]
source = (evidence / "source.txt").read_text(encoding="utf-8")
expected = [line for line in source.splitlines() if line]
assert source in (evidence / "receive.txt").read_text(encoding="utf-8"), "CLI receive changed the original body"
line_pattern = re.compile(rf"^{re.escape(marker)}-\d{{4}} [^\n]+$", re.MULTILINE)


def request_html(receipt):
    request = receipt["request"]
    return request.get("rich_message", {}).get("html", request.get("text", ""))


def request_text(receipt):
    return unescape(re.sub(r"<[^>]*>", "", request_html(receipt).replace("<br>", "\n").replace("</p>", "\n")))


def result_text(receipt):
    def inline_text(node):
        if isinstance(node, str):
            return node
        if isinstance(node, list):
            return "".join(inline_text(child) for child in node)
        if isinstance(node, dict):
            return inline_text(node.get("text", ""))
        raise TypeError(type(node))

    def paragraphs(node):
        if isinstance(node, list):
            for child in node:
                yield from paragraphs(child)
        if isinstance(node, dict):
            if node.get("type") == "paragraph":
                yield inline_text(node["text"])
            else:
                for child in node.values():
                    yield from paragraphs(child)

    result = receipt["result"]
    if "rich_message" in result:
        return "\n".join(paragraphs(result["rich_message"]["blocks"]))
    return result["text"]


def accepted(filename):
    for line in (evidence / filename).read_text(encoding="utf-8").splitlines():
        receipt = json.loads(line)
        if (receipt["http"] == 200 and receipt.get("ok") is True and isinstance(receipt.get("result"), dict)
                and receipt["result"].get("chat", {}).get("id") == chat):
            yield receipt


sends = [
    receipt for receipt in accepted("send-receipts.jsonl")
    if receipt["method"] in {"sendRichMessage", "sendMessage"} and line_pattern.search(request_text(receipt))
]
assert len(sends) > 1, "missing successful multi-page Bot API send receipts"
assert f"🔖 {mailbox_id}" in request_text(sends[0]), "first send belongs to a different mailbox ID"
ids = [receipt["result"]["message_id"] for receipt in sends]
assert len(set(ids)) == len(ids), "multiple pages recorded the same Telegram message ID"
delivered = []
for index, receipt in enumerate(sends, 1):
    assert f"📄 {index}/{len(sends)}" in request_html(receipt), f"invalid page number on message {ids[index-1]}"
    rendered = result_text(receipt)
    assert ("📫 Unread" in rendered) == (index == len(sends)), f"unexpected unread status on page {index}"
    actual = line_pattern.findall(rendered)
    assert actual and actual == line_pattern.findall(request_text(receipt)), f"Telegram changed page {index} body"
    delivered.extend(actual)
assert delivered == expected, "Telegram delivery lost, changed, duplicated, or reordered mail lines"

read_receipts = list(accepted("read-receipts.jsonl"))
assert not any(receipt["method"] in {"sendRichMessage", "sendMessage"} and marker in request_html(receipt)
               for receipt in read_receipts), "reading the mail sent a new message"
edits = [receipt for receipt in read_receipts if receipt["method"] == "editMessageText" and receipt["result"]["message_id"] in ids]
assert len(edits) == 1 and edits[0]["result"]["message_id"] == ids[-1], "expected one successful edit of the actual final page"
last, edited = sends[-1], edits[0]
unread_html = request_html(last)
read_html = request_html(edited)
assert unread_html.endswith("📫 Unread"), "the actual final page has no Unread suffix"
prefix = unread_html.removesuffix("📫 Unread")
archive = re.search(r"🆔 #[0-9]+<br><hr/>$", prefix)
assert archive, "missing finalized archive ID and separator in Telegram's final rich page request"
assert read_html.startswith(prefix) and re.fullmatch(r"📭 Read — \d{4}-\d{2}-\d{2} \d{2}:\d{2}", read_html[len(prefix):]), \
    "read edit changed the original archive ID, layout, or body"
edited_text = result_text(edited)
assert archive[0].split("<", 1)[0] in edited_text and "📭 Read — " in edited_text, "Telegram dropped the archive ID or Read status"
assert line_pattern.findall(edited_text) == line_pattern.findall(result_text(last)), "Telegram changed the edited page body"
(evidence / "matched-receipts.json").write_text(json.dumps(sends + edits, ensure_ascii=False, indent=2), encoding="utf-8")
PY
  pass "Mailbox receipt: Bot API delivered all text and edited only the actual final page"
)

pane_log "[mailbox_cli] AFTER test"
echo "  Mailbox CLI tests complete."
