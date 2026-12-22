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

# Offline callers provide captured request HTML on stdin. Only live runs have returned blocks.
context_validate() {
  python3 - "$@" 3<&0 <<'PY'
import html
import json
import os
import re
import sys
from pathlib import Path

backend, native, marker, stem, *args = sys.argv[1:]
def text(value):
    if isinstance(value, dict):
        return text(value.get("text", value.get("blocks", "")))
    if isinstance(value, list):
        return "".join(map(text, value))
    return value

def records(path):
    return [json.loads(line) for line in Path(path).read_text().splitlines() if line.strip()]

def display(raw, value):
    return (value.strip().replace("\r", " ").replace("\n", " ") or raw) if isinstance(value, str) else raw

def cc_name(raw, status):
    m = status.get("model")
    return display(raw, m.get("display_name")) if raw and isinstance(m, dict) and m.get("id") == raw else raw

def codex_name(raw, path):
    if not raw:
        return raw
    rollout = Path(os.path.abspath(path))
    home = Path(os.environ.get("CODEX_HOME") or Path.home() / ".codex")
    if Path(path).is_absolute() and rollout.match("rollout-*.jsonl"):
        home = next((d.parent for d in rollout.parents if d.name == "sessions"), home)
    try:
        entries = json.loads((home / "models_cache.json").read_text())["models"]
    except (OSError, ValueError, KeyError, TypeError):
        return raw
    if not isinstance(entries, list) or any(not isinstance(m, dict) or
            any(m.get(k) is not None and not isinstance(m[k], str) for k in ("slug", "display_name")) for m in entries):
        return raw
    return next((display(raw, m["display_name"]) for m in entries if m.get("slug") == raw
                 and (m.get("display_name") or "").strip()), raw)

def codex(rows):
    settings, turn, reroute = {}, None, ""
    for row in rows:
        p = row.get("payload", {})
        event = p.get("type") if row["type"] == "event_msg" else row["type"]
        if event in ("compacted", "context_compacted", "thread_rolled_back"):
            settings, turn, reroute = {}, None, ""
        elif event == "thread_settings_applied":
            settings, turn, reroute = p.get("thread_settings") or {}, None, ""
        elif event == "task_started":
            turn, reroute = None, ""
        elif event == "turn_context":
            turn, reroute = p, ""
        elif event == "model_reroute":
            reroute = p.get("to_model") or ""
    source = settings if turn is None else turn
    model = reroute or source.get("model")
    effort = source.get("reasoning_effort" if turn is None else "effort") if model == source.get("model") else ""
    tier = settings.get("service_tier") if model == settings.get("model") else ""
    sandbox = ""
    if turn is not None:
        a, b = turn.get("model_provider_id"), settings.get("model_provider_id")
        if not model or model != turn.get("model") or (a and b and a != b):
            tier = ""
        sandbox = (turn.get("sandbox_policy") or {}).get("type") or ""
    return model, effort, tier, "", source.get("approval_policy"), sandbox

def native_fields():
    if backend == "startup":
        hook = json.loads(native)
        raw = hook.get("model") or ""
        name = raw
        if stem:
            status = json.loads(Path(stem).with_name("cc-startup-native.json").read_text())
            if hook.get("session_id") and status.get("session_id") == hook["session_id"]:
                name = cc_name(raw, status)
        selected = name if name and "🤖 Model: " + name in lines else raw
        return selected, "", "", "", hook.get("permission_mode"), ""
    if backend == "codex":
        raw, *rest = codex(records(native))
        return codex_name(raw, native), *rest
    if backend == "pi":
        rows = records(native)
        by_id = {r["id"]: r for r in rows if "id" in r}
        reply = next(r for r in reversed(rows) if r.get("message", {}).get("role") == "assistant"
                     and marker in text(r["message"]["content"]))
        model, effort, node = "", "", reply
        provider = reply["message"].get("provider")
        while node:
            if node["type"] == "model_change" and not model:
                model = node["modelId"]
                provider = node.get("provider") or provider
            if node["type"] == "thinking_level_change" and not effort:
                effort = node["thinkingLevel"]
            node = by_id.get(node.get("parentId"))
        raw = model or reply["message"]["model"]
        profile = Path(os.environ["PI_CODING_AGENT_DIR"]) / "models.json"
        entries = json.loads(profile.read_text())["providers"][provider]["models"]
        selected = next(m for m in entries if m["id"] == raw)
        return display(raw, selected.get("name")), effort, "", "", "", ""
    if backend == "cc":
        status = json.loads(Path(native).read_text())
        session = status["session_id"]
        rows = records(status["transcript_path"])
        rows = [r for r in rows if r.get("sessionId") == session and not r.get("isSidechain") and not r.get("isMeta")]
        index = max(i for i, r in enumerate(rows) if r["type"] == "assistant" and r["message"].get("model") != "<synthetic>"
                    and marker in text(r["message"]["content"]))
        reply = rows[index]
        message = reply["message"]
        hooks = [json.loads(m[1]) for line in Path(os.environ["CONTEXT_LOG"]).read_text().splitlines()
                 if (m := re.search(r"Raw hook payload \[(?:UserPromptSubmit|MessageDisplay)\]: (\{.*\})$", line))]
        prompt = next(r["promptId"] for r in reversed(rows[:index]) if r["type"] == "user" and r.get("promptId"))
        mode = next((h["permission_mode"] for h in reversed(hooks) if h.get("session_id") == session
                     and h.get("permission_mode") and h.get("prompt_id") == prompt), "")
        effort = (reply.get("perTurnEffort") or "").strip() or reply.get("effort")
        return cc_name(message["model"], status), effort, "", message.get("usage", {}).get("speed"), mode, ""
    assert backend == "agy"
    planner = next(r for r in reversed(records(native)) if r["type"] == "PLANNER_RESPONSE" and marker in r.get("content", ""))
    title = os.environ["CONTEXT_AGY_TITLE"]
    assert title.endswith(":" + Path(native).parents[2].name + "]"), title
    mode = re.search(r"\[tg-cli-agy-mode:([^]]+)\]", title)
    # The native transcript uses the model ID. The managed footer carries the display name and separate effort.
    pane = max((Path(os.environ["CONTEXT_AGY_DIR"]) / "panes").glob("context-idle-footer.*"), key=lambda p: p.stat().st_mtime)
    footer = re.findall(r"(?m)^\s*(.*?) · Context (?:—|\d+%)\s*$", pane.read_text())
    model, _, effort = footer[-1].strip().partition(" · ") if footer else (planner["model"], "", "")
    return model, effort, "", "", mode[1] if mode else "", ""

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

receipt = None
if not stem:
    request, values = os.fdopen(3).read(), args
elif backend == "startup":
    receipt = json.loads(Path(stem).read_text())
    values = [""]
else:
    pct, used, total, chat, topic, previous = args
    values = [log_usage("-log.json", pct, used, total)]
    # CC can make a second statusline callback after the reply is already sent.
    if previous:
        values.append(log_usage("-before-log.json", *previous.split()))
    matching = [r for r in records(stem + "-receipts.jsonl") if r["method"] in ("sendRichMessage", "editMessageText") and
                r.get("ok") and str(r["result"]["chat"]["id"]) == chat and
                str(r["result"].get("message_thread_id", 0)) == topic and
                marker in r["request"].get("rich_message", {}).get("html", "")]
    assert matching, f"No successful rich Telegram receipt for {marker} in {chat}/{topic}"
    receipt = matching[-1]
    Path(stem + "-receipt.json").write_text(json.dumps(receipt, ensure_ascii=False, indent=2) + "\n")
if receipt is not None:
    request = receipt["request"]["rich_message"]["html"]

match = re.search(r"<details><summary>(.*?)</summary>(.*?)</details>(.*)", request, re.S)
assert match, request
lines = html.unescape(re.sub(r"<[^>]+>", "", match[2].replace("<br>", "\n"))).splitlines()
model, effort, tier, speed, mode, sandbox = (v or "" for v in native_fields())
assert model or backend == "startup", "missing native model"
mode = {"bypassPermissions": "bypass", "accept-edits": "acceptEdits"}.get(mode, mode)
fields = [("Model", model), ("Effort", effort), ("Tier", tier), ("Speed", speed)]
permissions = [("Permission Mode", mode), ("Sandbox", sandbox)]
short = model
if effort and short.lower().endswith(" (" + effort.lower() + ")"):
    short = short[:-len(effort)-3]
if len(short) > 18:
    short = short[:17] + "…"
level = {"low":"L", "medium":"M", "high":"H", "xhigh":"xH", "max":"Max"}.get(effort.lower(), effort)
bolt = "⚡️" if tier in ("priority", "fast") or speed in ("priority", "fast") else ""
summaries = {}
for usage in values:
    suffix = " ".join(filter(None, ["C:" + usage if usage else "", short, level, bolt]))
    summaries["📋 " + (suffix or "Session")] = usage

def validate(summary, lines, body):
    expected = []
    for icon, pairs in [("🤖", fields), ("🔒", permissions)]:
        row = " · ".join(f"{label}: {value}" for label, value in pairs if value)
        if row:
            expected.append(icon + " " + row)
    actual = [line for line in lines if line.startswith(("🤖 ", "🔒 "))]
    if model:
        assert actual and actual[0] == expected[0], f"model mismatch: {actual} != {expected[0]}"
    assert actual == expected, f"runtime mismatch: {actual} != {expected}"
    assert summary in summaries, f"summary mismatch: {summary} not in {list(summaries)}"
    if summaries[summary]:
        expected.append("📊 Context: " + summaries[summary])
    pane = next(i for i, line in enumerate(lines) if line.startswith("📟 "))
    assert lines[pane+1:-1] == expected and lines[-1].startswith("🖥 "), lines
    assert not any(line.startswith(("📊 ", "🖥 ")) for line in lines[:pane]), lines
    assert any(line.startswith("📂 ") for line in lines[:pane]), lines
    assert marker in body and (marker or not body.strip()), body
    assert not any(label in body for label in ("🤖 ", "🔒 ", "📊 Context: ", "🖥 ")), body

validate(html.unescape(match[1]), lines, match[3])
if receipt is not None:
    head, detail, *body = receipt["result"]["rich_message"]["blocks"]
    assert detail["type"] == "*tg.PageBlockDetails" and text(detail["title"]) == html.unescape(match[1]), detail
    validate(text(detail["title"]), text(detail).splitlines(), text(body))
PY
}

context_verify() {
  local evidence="$CONTEXT_EVIDENCE/$2-$3" backend native title=""
  e2e_tg_receipts_since "$1" > "$evidence-receipts.jsonl"
  ./tg-cli --config-dir "$TEST_CONFIG_DIR" session log --name "$2" --port "$TEST_PORT" \
    --lines 5 --format json > "$evidence-log.json" || fail "$2: cannot read session log"
  case "$3" in
    PI_*) backend=pi; native="$PI_TRANSCRIPT" ;;
    CODEX_*) backend=codex; native="$CODEX_ROLLOUT" ;;
    CC_*) backend=cc; native="$CC_NATIVE" ;;
    AGY_*) backend=agy; native="$(agy_transcript "$id")"; title="$(agy_title)" ;;
    *) fail "No native context source for $3" ;;
  esac
  CONTEXT_LOG="$LOG_FILE" CONTEXT_AGY_TITLE="$title" CONTEXT_AGY_DIR="${AGY_EVIDENCE:-}" \
    context_validate "$backend" "$native" "$3" "$evidence" "$4" "$5" "$6" "${7:-$CONTEXT_CHAT}" "${8:-$CONTEXT_TOPIC}" \
    "${CONTEXT_BEFORE_USAGE:-}" || fail "$2: context evidence differs for $3"
  pass "$2: native context matches session log and Telegram request and reply for $3"
}
