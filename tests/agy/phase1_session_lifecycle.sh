#!/bin/bash
set -euo pipefail
source "$(dirname "$0")/../e2e_common.sh"
source "$(dirname "$0")/agy_common.sh"

first="$AGY_EVIDENCE/lifecycle-first"
second="$AGY_EVIDENCE/lifecycle-second"
mkdir -p "$first" "$second"
test -f "$AGY_CONFIG/hooks.json" || fail "TC1: global hooks missing after install"
jq -e '[to_entries[] | select(.key|startswith("tg-cli-"))]|length==1' "$AGY_CONFIG/hooks.json" >/dev/null ||
  fail "TC1: repeated install added more than one hook group"

agy_launch lifecycle-first "$first"
agy_turn $'Reply with exactly AGY_LIFECYCLE_FIRST.\nDo not use any tools.' 'AGY_LIFECYCLE_FIRST'
first_id="$(agy_conversation)"
first_pid="$(agy_pid)"
test -n "$first_id" && test -n "$first_pid" || fail "TC2: first turn did not expose a native ID and process"
[ "$(agy_hook_count "$first_id" SessionStart)" = 1 ] || fail "TC1: SessionStart was missing or repeated"
[ "$(agy_text_count USER_INPUT AGY_LIFECYCLE_FIRST)" = 1 ] || fail "TC1: first multiline input was duplicated"

agy_mark
agy_update "/restart"
agy_expect_tg "Antigravity session restarted"
agy_idle
[ "$(agy_conversation)" = "$first_id" ] && [ "$(agy_pid)" != "$first_pid" ] ||
  fail "TC2: restart did not replace the CLI process and keep its native ID"
jq -e --arg id "$first_id" '.[$id].name=="lifecycle-first"' "$TEST_CONFIG_DIR/sessions.json" >/dev/null
agy_turn "Reply with exactly AGY_LIFECYCLE_RESTARTED. Do not use any tools." AGY_LIFECYCLE_RESTARTED
agy_close

agy_launch lifecycle-second "$second"
agy_close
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
agy_api session/list | jq -e --arg pane "$AGY_PANE" '.sessions|any(.target==$pane)' >/dev/null ||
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
agy_click "$resume" "$label"
agy_expect_tg "Antigravity conversation resumed"
agy_idle
[ "$(agy_conversation)" = "$first_id" ] || fail "TC2: selected earlier conversation was not resumed"
agy_turn "Reply with exactly AGY_LIFECYCLE_RESUMED. Do not use any tools." AGY_LIFECYCLE_RESUMED
pass "TC2: same conversation restarted with a new process, then history selection resumed the requested ID"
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
