#!/bin/bash
set -euo pipefail
source "$(dirname "$0")/../e2e_common.sh"
source "$(dirname "$0")/agy_common.sh"
if [ "${E2E_CONTEXT_CHECK:-0}" = 1 ]; then source "$(dirname "$0")/../common/context_usage.sh"; fi

[ -z "${ANTIGRAVITY_SERVER_CSRF_TOKEN:-}" ] || fail "TC1: the runner must not seed the native API credential"

agy_bootstrap_check() {
  local label="$1" previous="${2:-}"
  [ "$($TMUX_TEST display-message -pt "$AGY_PANE" '#{pane_current_command}')" = agy ] ||
    fail "TC1: the foreground command is not the native Antigravity executable"
  $TMUX_TEST capture-pane -pt "$AGY_PANE" -S - > "$AGY_EVIDENCE/bootstrap-$label-pane.txt"
  python3 - "$(agy_pid)" "$TEST_CONFIG_DIR" "$previous" "$AGY_PANE" \
    "$($TMUX_TEST display-message -pt "$AGY_PANE" '#{pane_pid}')" "$AGY_EVIDENCE/bootstrap-$label-pane.txt" <<'PY' > "$AGY_EVIDENCE/bootstrap-$label.json"
import hashlib
import json
import os
from pathlib import Path
import re
import stat
import sys

pid, config, previous, pane, shell_pid, screen = sys.argv[1:]
process = Path("/proc") / pid
assert pid.isdecimal() and process.joinpath("comm").read_text().strip() == "agy", "Missing native foreground process"
environment = dict(entry.split(b"=", 1) for entry in process.joinpath("environ").read_bytes().split(b"\0") if b"=" in entry)
token = environment.get(b"ANTIGRAVITY_SERVER_CSRF_TOKEN", b"")
assert token, "The product did not initialize its native API credential"
assert token not in Path(screen).read_bytes(), "The pane contains its API credential"
assert shell_pid.isdecimal() and shell_pid != pid, "The native process replaced the pane shell"
assert not any(Path(config).joinpath("agy", "launch").iterdir()), "A consumed startup file remains"
log = Path(os.fsdecode(environment.get(b"TG_CLI_AGY_LOG_FILE", b"")))
assert log.is_absolute() and log.parent == Path(config) / "agy", "Missing independent native log"
assert stat.S_IMODE(log.stat().st_mode) == 0o600, "The native log is not private"
native_log = log.read_text()
assert token not in log.read_bytes(), "The native log contains its API credential"
log_pid, port = None, None
for line in native_log.splitlines():
    match = re.search(r"Starting language server process with pid (\d+)(?:\s|$)", line)
    if match:
        log_pid = match[1]
    match = re.search(r"Language server listening on random port at (\d+) for HTTP(?:\s|$)", line)
    if match and log_pid == pid:
        port = int(match[1])
        break
assert port and 0 < port < 65536, "The native log does not identify this process's HTTP port"
socket_inodes = set()
for fd in process.joinpath("fd").iterdir():
    try:
        target = fd.readlink().as_posix()
    except FileNotFoundError:
        continue
    if target.startswith("socket:["):
        socket_inodes.add(target[8:-1])
owned_listener = False
for family in ("tcp", "tcp6"):
    for line in process.joinpath("net", family).read_text().splitlines()[1:]:
        fields = line.split()
        if fields[3] == "0A" and int(fields[1].rsplit(":", 1)[1], 16) == port and fields[9] in socket_inodes:
            owned_listener = True
assert owned_listener, "The logged HTTP listener does not belong to the native process"
fingerprint = hashlib.sha256(token).hexdigest()
if previous:
    before = json.loads(Path(previous).read_text())
    assert before["pane"] == pane and before["shell_pid"] == shell_pid, "Restart replaced the original shell"
    assert before["pid"] != pid and before["log"] != str(log), "Restart reused the prior process or native log"
    assert before["credential_fingerprint"] != fingerprint, "Restart reused the prior native API credential"
print(json.dumps({"pid": pid, "log": str(log), "port": port, "credential_fingerprint": fingerprint,
                  "pane": pane, "shell_pid": shell_pid, "startup_files_consumed": True,
                  "native_foreground": True, "listener_owned": True}))
PY
}

agy_context_check() {
  local name=lifecycle-first marker=AGY_CONTEXT_BEGIN TIMEOUT=80
  local id estimate pct used total anchor first_page page_count
  jq -e '.statusLine.type == "command" and (.statusLine.command | contains("--backend agy-footer"))' \
    "$AGY_CONFIG/settings.json" >/dev/null || fail "Antigravity managed footer was not installed"
  agy_wait 10 "empty managed footer" agy_view_has 'Context —$'
  agy_capture context-empty-footer
  agy_turn "Start your reply with $marker. Then write 20 separate sentences of at least 12 words about lighthouse maintenance. Use the word lighthouse in every sentence. Do not use tools." "$marker"
  id="$(agy_conversation)"
  agy_bootstrap_check context
  anchor="$(jq -ers --arg marker "$marker" 'first(.[] | select(.type == "USER_INPUT" and (.content | contains($marker)))).step_index' "$(agy_transcript "$id")")"
  python3 - "$AGY_EVIDENCE/bootstrap-context.json" "$id" <<'PY' | jq -e --arg id "$id" --argjson anchor "$anchor" '
    .trajectory | select(.cascadeId == $id) | .generatorMetadata
    | map(select(.chatModel != null and any(.stepIndices[]?; . > $anchor))) | last
    | .chatModel.chatStartMetadata.contextWindowMetadata
    | select(.estimatedTokensUsed > 0 and .maxContextTokens > 0)
    | {used:.estimatedTokensUsed, total:.maxContextTokens, pct:(100 * .estimatedTokensUsed / .maxContextTokens | floor)}
  ' > "$AGY_EVIDENCE/native-context.json"
import http.client
import json
from pathlib import Path
import sys

owner = json.loads(Path(sys.argv[1]).read_text())
environment = dict(item.split(b"=", 1) for item in Path(f"/proc/{owner['pid']}/environ").read_bytes().split(b"\0") if b"=" in item)
connection = http.client.HTTPConnection("127.0.0.1", owner["port"], timeout=3)
connection.request("POST", "/exa.language_server_pb.LanguageServerService/GetCascadeTrajectory",
                   json.dumps({"cascadeId": sys.argv[2]}),
                   {"Content-Type": "application/json", "x-codeium-csrf-token": environment[b"ANTIGRAVITY_SERVER_CSRF_TOKEN"]})
response = connection.getresponse()
assert response.status == 200, f"Native trajectory HTTP status {response.status}"
sys.stdout.buffer.write(response.read())
PY
  estimate="$AGY_EVIDENCE/native-context.json"
  read -r pct used total < <(jq -r '[.pct, .used, .total] | @tsv' "$estimate")
  agy_capture context-idle-footer
  context_verify "$AGY_BEGIN" "$name" "$marker" "$pct" "$used" "$total" "$AGY_CHAT" "$AGY_TOPIC"

  first_page="$(agy_tg "sendRichMessage.*Task Completed.*$marker")"
  page_count="$(jq -er '[.result.reply_markup.inline_keyboard[][]?.text | capture("^1/(?<count>[0-9]+)$").count | tonumber | select(. > 1)][0]' <<< "$first_page")" ||
    fail "Antigravity context reply did not paginate"
  printf '%s\n' "$first_page" > "$AGY_EVIDENCE/context-page-1.json"
  agy_mark
  agy_click "$first_page" '▶️'
  agy_expect_tg 'editMessageText.*Task Completed'
  agy_tg 'editMessageText.*Task Completed' > "$AGY_EVIDENCE/context-page-2.json"
  jq -e --argjson sent "$first_page" --arg label "2/$page_count" --arg marker "$marker" '
    def blocks: .result.rich_message.blocks;
    def details: blocks | map(select(.type == "details"));
    def body: [blocks[2:][] | .. | objects | .text? | strings] | join("\n");
    ($sent | body) as $first_body | body as $next_body |
    .http == 200 and .ok and .result.message_id == $sent.result.message_id and .result.chat.id == $sent.result.chat.id
    and any(.result.reply_markup.inline_keyboard[][]?; .text == $label)
    and (details | length) == 1 and details == ($sent | details)
    and ($first_body | contains($marker)) and ($next_body | contains($marker) | not)
    and $next_body != $first_body and ($next_body | ascii_downcase | contains("lighthouse"))
  ' "$AGY_EVIDENCE/context-page-2.json" >/dev/null || fail "Antigravity pagination lost the current reply or its context fold"
  pass "Antigravity native trajectory, Telegram context and its next page, and session log agree"

  agy_mark
  agy_update '/bot_perm_plan'
  agy_expect_tg 'Switched to plan mode'
  $TMUX_TEST send-keys -t "$AGY_PANE" -l -- 'Context permission draft'
  agy_wait 6 "native permission draft" agy_view_has '> Context permission draft'
  agy_wait 10 "integer managed footer with draft" agy_view_has "Context $pct%$"
  agy_capture context-filled-footer
  agy_mark
  agy_update '/bot_perm_status'
  agy_expect_tg 'Current mode: plan'
  agy_tg 'Current mode: plan' > "$AGY_EVIDENCE/context-plan-mode.json"
  agy_view_has '> Context permission draft' || fail "Checking Plan disturbed the native draft"
  agy_capture context-plan-draft
  $TMUX_TEST send-keys -t "$AGY_PANE" C-u
  agy_idle
  agy_mark
  agy_update '/bot_perm_default'
  agy_expect_tg 'Switched to default mode'
  agy_update '/bot_perm_status'
  agy_expect_tg 'Current mode: default'
  agy_tg_window > "$AGY_EVIDENCE/context-default-mode.jsonl"
  [ "$(agy_session_pane "$name")" = "$AGY_PANE" ] && [ "$(agy_conversation)" = "$id" ] &&
    [ "$(agy_pid)" = "$(jq -r .pid "$AGY_EVIDENCE/bootstrap-context.json")" ] ||
    fail "Changing the Antigravity mode replaced the native pane, process or conversation"
  pass "Antigravity shows integer context and reports Plan with a native draft, then switches to Default in the same pane"
}

agy_recovery_turn() {
  local label="$1" prompt="$2" reply="$3" evidence session transcript pane_target cwd
  evidence="$AGY_EVIDENCE/recovery-$label"
  agy_idle
  agy_mark
  session="$(agy_conversation)"
  transcript="$(agy_transcript "$session")"
  pane_target="$AGY_PANE@$($TMUX_TEST display-message -pt "$AGY_PANE" '#{socket_path}')"
  cwd="$($TMUX_TEST display-message -pt "$AGY_PANE" '#{pane_current_path}')"
  mkdir "$evidence"
  cp "$transcript" "$evidence/before.jsonl"
  agy_capture "before-recovery-$label"

  agy_telegram sendMessage "$(jq -n --argjson chat "$AGY_CHAT" --argjson topic "$AGY_TOPIC" --arg text "$prompt" \
    '{chat_id:$chat,message_thread_id:$topic,text:$text}')" > "$evidence/input-telegram.json"
  jq -e --argjson chat "$AGY_CHAT" --argjson topic "$AGY_TOPIC" --arg text "$prompt" --argjson anchor "$AGY_ANCHOR" '
    .ok == true and (.result | .chat.id == $chat and .message_thread_id == $topic and .text == $text
      and (.message_id | type == "number" and . > 0 and . != $anchor))
  ' "$evidence/input-telegram.json" >/dev/null || fail "TC2: invalid Telegram input receipt for recovery $label"
  agy_update "$prompt" "$(jq -c '.result | {msg_id:.message_id}' "$evidence/input-telegram.json")"
  agy_expect_tg "Task Completed.*$reply"
  agy_idle
  agy_wait 15 "registered Antigravity idle after recovery $label" agy_registered_idle "$session"
  cp "$transcript" "$evidence/after.jsonl"
  agy_tg_window > "$evidence/receipts.jsonl"
  tail -n "+$((AGY_BEGIN + 1))" "$LOG_FILE" > "$evidence/bot.log"
  agy_capture "after-recovery-$label"

  python3 - "$evidence" "$session" "$AGY_CHAT" "$AGY_TOPIC" "$LOG_FILE" "$AGY_BEGIN" "$reply" "$pane_target" "$cwd" \
    <<'PY' > "$evidence/proof.json"
import json
from pathlib import Path
import re
import sys

directory, session, chat, topic, source_log, offset, marker, target, cwd = sys.argv[1:]
work, offset = Path(directory), int(offset)
before = [json.loads(line) for line in work.joinpath("before.jsonl").read_text().splitlines()]
after = [json.loads(line) for line in work.joinpath("after.jsonl").read_text().splitlines()]
before_users = [row for row in before if row["type"] == "USER_INPUT"]
after_users = [row for row in after if row["type"] == "USER_INPUT"]
assert len(after_users) == len(before_users) + 1, "Recovery must add exactly one user input"
users = [row for row in after_users if marker in (row.get("content") or "")]
assert len(users) == 1 and users[0] not in before_users, "Expected one new user input with the current marker"
user = users[0]
turn = f"{user['step_index']}/{user['created_at']}"
records = after[after.index(user) + 1:]
assert all(row["type"] != "USER_INPUT" for row in records), "An unexpected input followed the recovery marker"
responses = [row for row in records if row["type"] == "PLANNER_RESPONSE" and not row.get("tool_calls")]
assert len(responses) == 1 and marker in (responses[0].get("content") or ""), "Missing terminal recovery response"
response = responses[0]
notices = [row["step_index"] for row in records[:records.index(response)] if row["type"] == "SYSTEM_MESSAGE"]
assert notices, "No native system notice between the recovery input and terminal response"

message = json.loads(work.joinpath("input-telegram.json").read_text())["result"]["message_id"]
old_markers = {"AGY_LIFECYCLE_FIRST", "AGY_LIFECYCLE_ATTACH", "AGY_LIFECYCLE_RESTARTED",
               "AGY_LIFECYCLE_RESUMED", "AGY_RELOCATED_FIRST"} - {marker}
hooks, reactions, finals, confirmations = [], [], [], []
confirmation = f"safeInjectText: Antigravity input confirmed, target={target}"
for number, line in enumerate(work.joinpath("bot.log").read_bytes().decode().split("\n"), offset + 1):
    if line.endswith(confirmation):
        confirmations.append(number)
    hook = re.search(r"Raw hook payload \[(PreInvocation|Stop)\]: (.*)$", line)
    if hook:
        event, payload = hook.group(1), json.loads(hook.group(2))
        if payload.get("session_id") == session:
            assert payload["hook_event_name"] == event, "Hook event differs from its log header"
            hooks.append((number, payload))
    if "] [DEBUG] TG API: " not in line:
        continue
    row = json.loads(line.split("] [DEBUG] TG API: ", 1)[1])
    request, result = row.get("request") or {}, row.get("result")
    assert "Injection failed" not in json.dumps(request, ensure_ascii=False), "Injection failed during recovery"
    if row.get("http") != 200 or row.get("ok") is not True:
        continue
    if row["method"] == "setMessageReaction" and result is True:
        if str(request.get("chat_id")) == chat and request.get("message_id") == message:
            reactions.append((number, request["reaction"]))
    if row["method"] in ("sendRichMessage", "sendMessage") and isinstance(result, dict):
        content = (request.get("rich_message") or {}).get("html") or request.get("text") or ""
        if "Task Completed" not in content:
            continue
        assert not any(old in content for old in old_markers), "A previous lifecycle completion was resent"
        if marker in content:
            assert str(result["chat"]["id"]) == chat, "Completion was sent to a different chat"
            assert str(result.get("message_thread_id") or request["message_thread_id"]) == topic, \
                "Completion was sent to a different topic"
            assert type(result["message_id"]) is int and result["message_id"] > 0, "Missing real completion message ID"
            finals.append((number, result["message_id"]))

assert [payload["hook_event_name"] for _, payload in hooks] == ["PreInvocation", "Stop"], \
    "Expected one PreInvocation and one Stop for the recovered session"
assert all(payload["turn_id"] == turn and payload["tmux_target"] == target and payload["cwd"] == cwd
           for _, payload in hooks), "Recovery hooks changed the user turn, target or working directory"
assert hooks[1][1]["final"] is True, "Recovery Stop was not final"
pre_line = hooks[0][0]
added = [number for number, reaction in reactions if any(item.get("emoji") == "✍" for item in reaction)]
cleared = [number for number, reaction in reactions if reaction == []]
assert any(number < pre_line for number in added), "No successful writing reaction before the input's PreInvocation"
assert cleared and all(number > pre_line for number in cleared), "Expected successful clears only after PreInvocation"
assert reactions[-1][1] == [], "The input's last successful reaction did not clear the writing emoji"
assert len(finals) == 1, "Expected exactly one successful recovery completion"
assert confirmations, "Missing safeInjectText confirmation for the recovered pane"
print(json.dumps({
    "input_message_id": message,
    "user_step": user["step_index"],
    "notice_steps": notices,
    "response_step": response["step_index"],
    "turn_id": turn,
    "hooks": [{"line": number, "payload": payload} for number, payload in hooks],
    "reaction_add_lines": added,
    "reaction_clear_lines": cleared,
    "confirmation_lines": confirmations,
    "final_line": finals[0][0],
    "final_message_id": finals[0][1],
    "source_log": source_log,
    "slice_line_offset": offset,
}, indent=2))
PY
}

first="$AGY_EVIDENCE/lifecycle-first"
second="$AGY_EVIDENCE/lifecycle-second"
mkdir -p "$first" "$second"
test -f "$AGY_CONFIG/hooks.json" || fail "TC1: global hooks missing after install"
jq -e '[to_entries[] | select(.key|startswith("tg-cli-"))]|length==1' "$AGY_CONFIG/hooks.json" >/dev/null ||
  fail "TC1: repeated install added more than one hook group"

agy_launch lifecycle-first "$first"
if [ "${E2E_CONTEXT_CHECK:-0}" = 1 ]; then
  agy_context_check
  agy_close
  exit 0
fi
self_socket="$($TMUX_TEST display-message -pt "$AGY_PANE" '#{socket_path}')"
self_target="$AGY_PANE@$self_socket"
upload="$AGY_EVIDENCE/lifecycle-upload.txt"
caption="AGY file routing $E2E_RUN_ID"
printf '%s\n' 'Antigravity file routing test' > "$upload"
agy_mark
TMUX_PANE="$AGY_PANE" TMUX="$self_socket,0,0" ./tg-cli --config-dir "$TEST_CONFIG_DIR" send-file \
  --port "$TEST_PORT" --file "$upload" --caption "$caption" > "$AGY_EVIDENCE/file-send.out" 2>&1 ||
  fail "TC1: AGY send-file failed: $(cat "$AGY_EVIDENCE/file-send.out")"
agy_tg_window > "$AGY_EVIDENCE/file-send-telegram.jsonl"
jq -es --arg caption "$caption" --argjson chat "$AGY_CHAT" --argjson topic "$AGY_TOPIC" '
  [.[] | select(.method == "sendDocument" and .result.caption? == $caption)]
  | length == 1 and (.[0] | .http == 200 and .ok == true
    and .result.chat.id == $chat and .result.message_thread_id == $topic)
' "$AGY_EVIDENCE/file-send-telegram.jsonl" >/dev/null ||
  fail "TC1: AGY send-file did not produce exactly one upload in its bound chat and topic"
pass "TC1: AGY send-file delivered one document to its bound topic"

agy_turn $'Reply with exactly AGY_LIFECYCLE_FIRST.\nDo not use any tools.' 'AGY_LIFECYCLE_FIRST'
first_id="$(agy_conversation)"
first_pid="$(agy_pid)"
test -n "$first_id" && test -n "$first_pid" || fail "TC2: first turn did not expose a native ID and process"
[ "$(agy_hook_count "$first_id" SessionStart)" = 1 ] || fail "TC1: SessionStart was missing or repeated"
[ "$(agy_text_count USER_INPUT AGY_LIFECYCLE_FIRST)" = 1 ] || fail "TC1: first multiline input was duplicated"
agy_bootstrap_check new

self_cli() {
  local socket="$1"
  shift
  TMUX_PANE="$AGY_PANE" TMUX="$socket,0,0" ./tg-cli --config-dir "$TEST_CONFIG_DIR" session "$@"
}
self_cli "$self_socket" log --port "$TEST_PORT" --self --lines 1 --format json > "$AGY_EVIDENCE/self-log.json"
self_cli "$self_socket" log --port "$TEST_PORT" --name lifecycle-first --lines 1 --format json > "$AGY_EVIDENCE/self-log-by-name.json"
cmp "$AGY_EVIDENCE/self-log.json" "$AGY_EVIDENCE/self-log-by-name.json" ||
  fail "TC1: AGY self log resolved a different session"
jq -e --arg target "$self_target" '.target == $target and (.messages | any(.text | contains("AGY_LIFECYCLE_FIRST")))' "$AGY_EVIDENCE/self-log.json" >/dev/null ||
  fail "TC1: AGY self log lost the original pane or transcript entry"
self_cli "$self_socket" name --port "$TEST_PORT" --self > "$AGY_EVIDENCE/self-name.txt"
rg -q '^Session .+ name: lifecycle-first$' "$AGY_EVIDENCE/self-name.txt" ||
  fail "TC1: AGY self name did not resolve the registered name"
./tg-cli --config-dir "$TEST_CONFIG_DIR" session list --port "$TEST_PORT" > "$AGY_EVIDENCE/self-list.txt"
rg -Fq " name=lifecycle-first target=$self_target " "$AGY_EVIDENCE/self-list.txt" ||
  fail "TC1: notification sender lookup could not map the self-log target to its name"
if self_cli "$self_socket.unlisted" log --port "$TEST_PORT" --self --lines 1 --format json > "$AGY_EVIDENCE/self-other-socket.txt" 2>&1; then
  fail "TC1: AGY self log matched the same pane number on another socket"
fi
rg -Fq "no session found for target $AGY_PANE@$self_socket.unlisted" "$AGY_EVIDENCE/self-other-socket.txt" ||
  fail "TC1: AGY self lookup did not report the unmatched socket"
pass "TC1: AGY self identity resolves the registered name and transcript on its own tmux socket"

agy_mark
agy_update "/restart"
agy_expect_tg "Antigravity session restarted"
agy_idle
[ "$(agy_conversation)" = "$first_id" ] && [ "$(agy_pid)" != "$first_pid" ] ||
  fail "TC2: restart did not replace the CLI process and keep its native ID"
agy_bootstrap_check restart "$AGY_EVIDENCE/bootstrap-new.json"
pass "TC1: new and restarted native processes own independent credentials, logs and HTTP listeners"
jq -e --arg id "$first_id" '.[$id].name=="lifecycle-first"' "$TEST_CONFIG_DIR/sessions.json" >/dev/null
agy_recovery_turn restart "Reply with exactly AGY_LIFECYCLE_RESTARTED. Do not use any tools." AGY_LIFECYCLE_RESTARTED
agy_close

agy_mark
./tg-cli --config-dir "$TEST_CONFIG_DIR" session new --port "$TEST_PORT" \
  --session lifecycle-second --workdir "$second" --name lifecycle-second \
  --command "agy --model deepseek-flash --log-file 'explicit native.log'" \
  > "$AGY_EVIDENCE/cli-launch-response.txt"
agy_wait 15 "CLI launch pane" agy_session_pane lifecycle-second >/dev/null
AGY_PANE="$(agy_session_pane lifecycle-second)"
agy_idle
cli_ready_receipt() {
  agy_tg_window | jq -sce --arg pane "$AGY_PANE" '
    [.[] | select(.ok == true and (.result | type) == "object"
      and (.result.message_id | type == "number" and . > 0)
      and ((.result.text // .request.text // "") == ("Antigravity is ready.\n📟 " + $pane)))]
    | select(length == 1) | .[0]'
}
agy_wait 15 "CLI Antigravity readiness receipt" cli_ready_receipt > "$AGY_EVIDENCE/cli-launch-telegram.json"
python3 - "$(agy_pid)" "$second" "$TEST_CONFIG_DIR" <<'PY'
import os
from pathlib import Path
import sys

pid, workspace, config = sys.argv[1:]
process = Path("/proc") / pid
argv = process.joinpath("cmdline").read_bytes().split(b"\0")
at = argv.index(b"--log-file")
assert argv[at + 1] == b"explicit native.log", "CLI launch changed the explicit log argument"
environment = dict(entry.split(b"=", 1) for entry in process.joinpath("environ").read_bytes().split(b"\0") if b"=" in entry)
log = Path(workspace) / "explicit native.log"
assert Path(os.fsdecode(environment[b"TG_CLI_AGY_LOG_FILE"])) == log and log.is_file()
log_dir = Path(config) / "agy"
assert len(list(log_dir.glob("native-*.log"))) == 2, "CLI explicit log created an extra default log"
assert not any(log_dir.joinpath("launch").iterdir()), "CLI startup file remains"
PY
cli_pane="$AGY_PANE"
agy_close
cli_pane_removed() { ! $TMUX_TEST list-panes -a -F '#{pane_id}' | rg -Fxq "$cli_pane"; }
agy_wait 10 "CLI launch pane cleanup" cli_pane_removed
jq -n --arg pane "$cli_pane" '{pane:$pane,removed:true}' > "$AGY_EVIDENCE/cli-launch-cleanup.json"
[ -f "$second/explicit native.log" ] || fail "TC1: CLI cleanup removed the explicit native log"
jq -e --arg first "$first" --arg second "$second" \
  '(.trustedWorkspaces|index($first))!=null and (.trustedWorkspaces|index($second))!=null' "$AGY_CONFIG/settings.json" >/dev/null ||
  fail "TC1: Antigravity did not persist trust for both new workspaces"

agy_mark
agy_capture before-manual-launch
$TMUX_TEST new-session -d -s lifecycle-attach -c "$first"
AGY_PANE="$(agy_session_pane lifecycle-attach)"
$TMUX_TEST send-keys -t "$AGY_PANE" 'agy --model deepseek-flash' Enter
agy_idle
agy_capture after-manual-launch
agy_api session/list | jq -e --arg target "$(agy_pane_target)" '.sessions|any(.target==$target)' >/dev/null ||
  fail "TC1: session list did not adopt the manually launched pane"
agy_mark
agy_update "/bot_name lifecycle-attach"
agy_expect_tg "Session named.*lifecycle-attach"
agy_update "/bot_bind lifecycle-attach"
agy_expect_tg "Bound to this chat"
agy_turn $'Reply with exactly AGY_LIFECYCLE_ATTACH.\nDo not use any tools.' AGY_LIFECYCLE_ATTACH
[ "$(agy_text_count USER_INPUT AGY_LIFECYCLE_ATTACH)" = 1 ] || fail "TC1: attached pane received duplicate input"
pass "TC1: repeated install, two trusted directories, reopen and attach with a single Telegram round"

agy_mark
agy_update "/resume"
agy_expect_tg "callback_data.*resume"
resume="$(agy_tg 'callback_data.*resume')"
label="$(jq -er --arg id "$first_id" '[.result.reply_markup.inline_keyboard[][] | select(.callback_data|endswith($id))][0].text' <<< "$resume")"
history_shell="$($TMUX_TEST display-message -pt "$AGY_PANE" '#{pane_pid}')"
history_pid="$(agy_pid)"
agy_click "$resume" "$label"
agy_expect_tg "Antigravity conversation resumed"
agy_idle
[ "$(agy_conversation)" = "$first_id" ] || fail "TC2: selected earlier conversation was not resumed"
[ "$(agy_pid)" != "$history_pid" ] &&
  [ "$($TMUX_TEST display-message -pt "$AGY_PANE" '#{pane_pid}')" = "$history_shell" ] ||
  fail "TC2: history restore did not keep the shell and replace the native process"
agy_bootstrap_check resume
jq --arg old_pid "$history_pid" --arg id "$first_id" '. + {old_pid:$old_pid,conversation:$id}' \
  "$AGY_EVIDENCE/bootstrap-resume.json" > "$AGY_EVIDENCE/history-restore.json"
agy_recovery_turn resume "Reply with exactly AGY_LIFECYCLE_RESUMED. Do not use any tools." AGY_LIFECYCLE_RESUMED
pass "TC2: same conversation restarted with a new process, then history selection resumed the requested ID"

relocated_shell_ready() {
  local command
  command="$($TMUX_TEST display-message -pt "$AGY_PANE" '#{pane_current_command}')" || return 1
  case "$command" in
    bash|zsh|fish|sh) return 0 ;;
    *) return 1 ;;
  esac
}

relocated_conversation_ready() {
  agy_ready && [ "$(agy_conversation)" = "$first_id" ]
}

relocated_pane="$AGY_PANE"
relocated_old_pid="$(agy_pid)"
relocated_shell="$($TMUX_TEST display-message -pt "$AGY_PANE" '#{pane_pid}')"
relocated_route="$(jq -cSe '.nameRouteMap["lifecycle-attach"]' "$TEST_CONFIG_DIR/routes.json")" ||
  fail "TC2: resumed conversation has no named route"
[ -n "$relocated_old_pid" ] &&
  [ "$($TMUX_TEST display-message -pt "$AGY_PANE" '#{pane_current_path}')" = "$first" ] ||
  fail "TC2: conversation was not running in its first workspace before relocation"
agy_capture before-cross-workspace-exit
$TMUX_TEST send-keys -t "$AGY_PANE" -l /exit
$TMUX_TEST send-keys -t "$AGY_PANE" Enter
agy_wait 15 "Antigravity exited to its original shell" relocated_shell_ready ||
  fail "TC2: Antigravity did not exit to its original shell"
agy_capture after-cross-workspace-exit

printf -v relocated_command 'cd -- %q && agy --model deepseek-flash --conversation %s' "$second" "$first_id"
$TMUX_TEST send-keys -t "$AGY_PANE" -l "$relocated_command"
$TMUX_TEST send-keys -t "$AGY_PANE" Enter
agy_wait 25 "Antigravity input ready with the resumed conversation ID" relocated_conversation_ready ||
  fail "TC2: expected Antigravity composer and conversation $first_id, got conversation $(agy_conversation)"
agy_capture after-cross-workspace-resume
relocated_pid="$(agy_pid)"
[ -n "$relocated_pid" ] && [ "$relocated_pid" != "$relocated_old_pid" ] ||
  fail "TC2: Antigravity did not replace old process $relocated_old_pid (current: $relocated_pid)"
actual_pane="$(agy_session_pane lifecycle-attach)"
[ "$($TMUX_TEST display-message -pt "$AGY_PANE" '#{pane_pid}')" = "$relocated_shell" ] ||
  fail "TC2: cross-workspace resume replaced the original shell"
[ "$actual_pane" = "$relocated_pane" ] ||
  fail "TC2: expected pane $relocated_pane, got $actual_pane"
actual_workspace="$($TMUX_TEST display-message -pt "$AGY_PANE" '#{pane_current_path}')"
[ "$actual_workspace" = "$second" ] ||
  fail "TC2: expected workspace $second, got $actual_workspace"
relocated_target="$AGY_PANE@$($TMUX_TEST display-message -pt "$AGY_PANE" '#{socket_path}')"
relocated_pre="$(agy_hook_count "$first_id" PreInvocation)"
relocated_stop="$(agy_hook_count "$first_id" Stop)"
agy_capture before-cross-workspace-turn
agy_recovery_turn relocated "Reply with exactly AGY_RELOCATED_FIRST. Do not use any tools." AGY_RELOCATED_FIRST
agy_capture after-cross-workspace-turn

agy_tg_window > "$AGY_EVIDENCE/relocated-receipts.jsonl"
awk -v offset="$AGY_BEGIN" '
  NR > offset && sub(/^.*Raw hook payload \[(PreInvocation|Stop)\]: /, "") { print }
' "$LOG_FILE" > "$AGY_EVIDENCE/relocated-hooks.jsonl"
awk -v offset="$AGY_BEGIN" -v marker="safeInjectText: Antigravity input confirmed, target=$relocated_target" '
  NR > offset && index($0, marker) && substr($0, length($0) - length(marker) + 1) == marker { print }
' "$LOG_FILE" > "$AGY_EVIDENCE/relocated-input-confirmation.log"
[ -s "$AGY_EVIDENCE/relocated-input-confirmation.log" ] ||
  fail "TC2: tg-cli did not confirm the first Telegram input in the second workspace"
[ "$(agy_hook_count "$first_id" PreInvocation)" = "$((relocated_pre + 1))" ] &&
  [ "$(agy_hook_count "$first_id" Stop)" = "$((relocated_stop + 1))" ] &&
  jq -es --arg id "$first_id" --arg target "$relocated_target" --arg cwd "$second" '
    [.[] | select(.session_id == $id)] as $events
    | ($events | map(.hook_event_name)) == ["PreInvocation", "Stop"]
      and all($events[]; .tmux_target == $target and .cwd == $cwd)
      and $events[1].final
  ' "$AGY_EVIDENCE/relocated-hooks.jsonl" >/dev/null ||
  fail "TC2: relocated turn did not forward one PreInvocation and one final Stop for the same pane in the second workspace"
[ "$(agy_text_count USER_INPUT AGY_RELOCATED_FIRST)" = 1 ] ||
  fail "TC2: Antigravity did not record exactly one relocated input"
jq -es --argjson chat "$AGY_CHAT" --argjson topic "$AGY_TOPIC" '
  [ .[] | select(.ok == true and (.method == "sendMessage" or .method == "sendRichMessage")
      and (.request | tostring | contains("Task Completed") and contains("AGY_RELOCATED_FIRST"))) ] as $completed
  | ($completed | length) == 1
    and ($completed[0].result.message_id | type == "number" and . > 0)
    and $completed[0].result.chat.id == $chat
    and ($completed[0].result.message_thread_id // $completed[0].request.message_thread_id) == $topic
    and all(.[]; (.request | tostring | contains("Injection failed") | not))
' "$AGY_EVIDENCE/relocated-receipts.jsonl" >/dev/null ||
  fail "TC2: relocated turn did not produce exactly one successful completion in the original Telegram topic"
jq -e --arg id "$first_id" --arg cwd "$second" --arg target "$relocated_target" '
  .[$id] | select(.cwd == $cwd and .name == "lifecycle-attach" and .tmux_target == $target)
' "$TEST_CONFIG_DIR/sessions.json" > "$AGY_EVIDENCE/relocated-session.json" ||
  fail "TC2: the same session did not retain its name and persist the new workspace"
relocated_route_after="$(jq -cSe '.nameRouteMap["lifecycle-attach"]' "$TEST_CONFIG_DIR/routes.json")" &&
  [ "$relocated_route_after" = "$relocated_route" ] ||
  fail "TC2: named route changed during cross-workspace resume"
jq -n --arg pane "$relocated_pane" --arg shell "$relocated_shell" --arg old "$relocated_old_pid" \
  --arg current "$relocated_pid" --arg id "$first_id" --arg cwd "$second" \
  '{pane:$pane,shell_pid:$shell,old_native_pid:$old,native_pid:$current,conversation:$id,cwd:$cwd}' \
  > "$AGY_EVIDENCE/relocated-processes.json"
pass "TC2: first Telegram turn survives a cross-workspace Antigravity resume"
agy_close

cp "$AGY_CONFIG/settings.json" "$AGY_EVIDENCE/settings-signed-in.json"
jq 'del(.modelProvider,.customModelsConfig)' "$AGY_CONFIG/settings.json" > "$AGY_CONFIG/settings.json.next"
mv "$AGY_CONFIG/settings.json.next" "$AGY_CONFIG/settings.json"
$TMUX_TEST set-environment -gr GEMINI_API_KEY
$TMUX_TEST set-environment -gr GOOGLE_GEMINI_BASE_URL
agy_mark
agy_update "/bot_new @lifecycle-login #$first agy"
agy_wait 15 "login pane" agy_session_pane lifecycle-login >/dev/null
AGY_PANE="$(agy_session_pane lifecycle-login)"
agy_expect_tg "Sign in to Antigravity on the host"
login="$(agy_tg 'Sign in to Antigravity on the host')"
agy_wait 5 "native login" agy_view_has "Select login method:"
agy_mark
agy_update "AGY_NEVER_SEND_TO_LOGIN" "$(agy_reply_target "$login")"
agy_expect_tg "Injection failed.*Sign in to Antigravity"
agy_view_has "Select login method:" && ! agy_view_has AGY_NEVER_SEND_TO_LOGIN ||
  fail "TC9: the Telegram message changed the native login screen"
agy_close
cp "$AGY_EVIDENCE/settings-signed-in.json" "$AGY_CONFIG/settings.json"
python3 - <<'PY' | $TMUX_TEST source-file -
import os
import shlex
for key in ("GEMINI_API_KEY", "GOOGLE_GEMINI_BASE_URL"):
    print(f"set-environment -g {key} {shlex.quote(os.environ[key])}")
PY
pass "TC9: real signed-out Antigravity kept its login screen and Telegram returned host-login guidance"
