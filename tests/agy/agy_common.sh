#!/bin/bash

AGY_SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"

agy_sandbox() {
  : "${E2E_AGY_GEMINI_BASE_URL:?Set the isolated Gemini relay URL for Antigravity E2E}"
  : "${E2E_AGY_GEMINI_API_KEY:?Set the Gemini relay test key for Antigravity E2E}"
  : "${E2E_FORUM_CHAT_ID:?Set the Telegram test forum ID}"
  case "$E2E_AGY_GEMINI_BASE_URL" in
    http://127.0.0.1:*) ;;
    *) echo "Antigravity E2E requires a loopback Gemini relay." >&2; exit 1 ;;
  esac
  export AGY_EVIDENCE
  AGY_EVIDENCE="$(mktemp -d /tmp/tg-cli-agy-e2e.XXXXXXXX)"
  mkdir -p "$AGY_EVIDENCE"/{config,claude,gemini,xdg,panes}
  export TEST_CONFIG_DIR="$AGY_EVIDENCE/config"
  export E2E_AGY_ISOLATED=1
  unset TMUX TMUX_PANE XDG_RUNTIME_DIR GOOGLE_APPLICATION_CREDENTIALS INVOCATION_ID
  echo "Antigravity evidence: $AGY_EVIDENCE"
  exec bwrap --bind / / --dev /dev \
    --bind "$AGY_EVIDENCE/gemini" "$HOME/.gemini" \
    --bind "$AGY_EVIDENCE/claude" "$HOME/.claude" \
    --bind "$AGY_EVIDENCE/xdg" "$HOME/.config" \
    --tmpfs "/run/user/$(id -u)" \
    --setenv DBUS_SESSION_BUS_ADDRESS "unix:path=$AGY_EVIDENCE/no-dbus" \
    --setenv XDG_CONFIG_HOME "$HOME/.config" \
    bash "$AGY_SCRIPT_DIR/../e2e.sh" "$@"
}

agy_install() {
  local options=(--skip-tmux)
  if [ "${E2E_CONTEXT_CHECK:-0}" = 1 ]; then options+=(--agy-statusline); fi
  e2e_install "${options[@]}" </dev/null
}

agy_setup() {
  export CODEX_HOME="$TEST_CONFIG_DIR/codex-home"
  export AGY_CONFIG="$HOME/.gemini/antigravity-cli"
  mkdir -p "$AGY_CONFIG" "$AGY_CONFIG/cache" "$CODEX_HOME" "$TEST_CLAUDE_CONFIG_DIR"
  if [ "${E2E_CONTEXT_CHECK:-0}" = 1 ]; then
    jq -n --arg model "${E2E_AGY_MODEL:?Set the Antigravity E2E model}" '
      {modelProvider:"gemini",toolPermission:"always-proceed",customModelsConfig:{customModels:{
        ($model):{modelName:("gemini-api://" + $model),label:$model}
      }}}' > "$AGY_CONFIG/settings.json"
  else
    cat > "$AGY_CONFIG/settings.json" <<'JSON'
{"modelProvider":"gemini","toolPermission":"always-proceed","customModelsConfig":{"customModels":{"deepseek-flash":{"modelName":"gemini-api://deepseek-flash","label":"DeepSeek Flash"}}}}
JSON
  fi
  agy_install
  agy_install
  local model rich_max=1400
  if [ "${E2E_CONTEXT_CHECK:-0}" = 1 ]; then rich_max=850; fi
  model="$HOME/.local/share/whisper.cpp/models/ggml-large-v3-turbo.bin"
  jq -n --arg model "$model" --arg whisper "$(command -v whisper-cli || true)" --argjson rich_max "$rich_max" \
    --argjson tools "$(tool_notify_list_json)" \
    '{voiceEngine:"whisper",whisperPath:$whisper,modelPath:$model,language:"en",
      toolNotifyEnabled:true,toolNotifyList:$tools,paginationMaxRunes:1000,richMaxRunes:$rich_max,
      messageArchiveEnabled:false}' > "$TEST_CONFIG_DIR/config.json"
  export GOOGLE_GEMINI_BASE_URL="$E2E_AGY_GEMINI_BASE_URL"
  export GEMINI_API_KEY="$E2E_AGY_GEMINI_API_KEY"
  start_bot
  export AGY_CHAT="$E2E_FORUM_CHAT_ID"
  export AGY_TOPIC
  AGY_TOPIC="$(agy_telegram createForumTopic "$(jq -n --argjson chat "$AGY_CHAT" --arg name "$E2E_RUN_ID Antigravity" '{chat_id:$chat,name:$name}')" | jq -er '.result.message_thread_id')"
  export AGY_ANCHOR
  AGY_ANCHOR="$(agy_telegram sendMessage "$(jq -n --argjson chat "$AGY_CHAT" --argjson topic "$AGY_TOPIC" \
    '{chat_id:$chat,message_thread_id:$topic,text:"Antigravity E2E input anchor"}')" | jq -er '.result.message_id')"
}

agy_telegram() {
  e2e_telegram "$1" -H 'Content-Type: application/json' -d "$2"
}

agy_upload() {
  local file="$1" method="$2" field="$3"
  e2e_telegram "$method" -F "chat_id=$AGY_CHAT" -F "message_thread_id=$AGY_TOPIC" -F "$field=@$file" "${@:4}"
}

agy_delete_topic() {
  if agy_telegram deleteForumTopic "$(jq -n --argjson chat "$AGY_CHAT" --argjson topic "$AGY_TOPIC" \
      '{chat_id:$chat,message_thread_id:$topic}')" > "$AGY_EVIDENCE/delete-topic.json" &&
      jq -e '.ok and .result == true' "$AGY_EVIDENCE/delete-topic.json" >/dev/null; then
    return 0
  fi
  printf '%s\n' "$AGY_TOPIC" > "$AGY_EVIDENCE/cleanup-root"
  echo "Topic deletion unconfirmed, root ID in $AGY_EVIDENCE/cleanup-root" >&2
  return 1
}

agy_cleanup() {
  local status=$?
  if [ -n "${AGY_TOPIC:-}" ]; then
    agy_delete_topic || status=1
  fi
  $TMUX_TEST kill-server 2>/dev/null || true
  # The evidence directory is private; the copied Bot credentials are unnecessary afterward.
  rm -rf "$TEST_CONFIG_DIR/mtproto"
  rm -f "$CREDENTIALS" "$CREDENTIALS.pre-routes"
  echo "Antigravity evidence: $AGY_EVIDENCE"
  exit "$status"
}

agy_wait() {
  local seconds="$1" name="$2" deadline
  shift 2
  deadline=$((SECONDS + seconds))
  while ! "$@"; do
    if (( SECONDS >= deadline )); then
      agy_capture "timeout-$name" || true
      echo "Timed out: $name" >&2
      return 1
    fi
    sleep 0.2
  done
}

agy_capture() {
  local label="$1" target="${2:-${AGY_PANE:-}}" file
  file="$(mktemp "$AGY_EVIDENCE/panes/${label//[^[:alnum:]_-]/_}.XXXXXXXX")" || return 1
  if [ -n "$target" ]; then
    $TMUX_TEST capture-pane -p -t "$target" > "$file" 2>&1
  else
    $TMUX_TEST list-panes -a -F '#{session_name} #{pane_id} #{pane_current_command}' > "$file" 2>&1
  fi
}

agy_api() {
  curl -fsS --max-time 15 "http://127.0.0.1:$TEST_PORT/$@"
}

agy_post() {
  curl -fsS --max-time 15 -H 'Content-Type: application/json' -d "$2" "http://127.0.0.1:$TEST_PORT/$1"
}

agy_update() {
  local text="$1" extra="${2:-}" payload
  [ -n "$extra" ] || extra='{}'
  agy_capture before-update || return 1
  payload="$(jq -n --arg text "$text" --argjson chat "$AGY_CHAT" --argjson topic "$AGY_TOPIC" \
    --argjson sender "$DEFAULT_CHAT_ID" --argjson msg "$AGY_ANCHOR" --argjson extra "$extra" \
    '{chat_id:$chat,chat_type:"supergroup",topic_id:$topic,topic_message:true,
      sender_id:$sender,msg_id:$msg,text:$text}+$extra')"
  agy_post test/update "$payload" >/dev/null || return 1
  agy_capture after-update
}

agy_mark() { AGY_BEGIN="$(wc -l < "$LOG_FILE")"; }
agy_tg_window() { e2e_tg_receipts_since "${AGY_BEGIN:-0}"; }

agy_tg() {
  agy_tg_window |
    jq -sc --arg pattern "$1" --argjson chat "$AGY_CHAT" --argjson topic "$AGY_TOPIC" \
      'map(select(.ok and (.result|type)=="object")
        | select(((.result.message_thread_id // -1)|tonumber)==$topic)
        | select(.result.chat.id==$chat and ({method,result}|tostring|test($pattern)))) | last // empty'
}

agy_tg_seen() { [ -n "$(agy_tg "$1")" ]; }
agy_expect_tg() { agy_wait "${2:-$TIMEOUT}" "Telegram $1" agy_tg_seen "$1"; }

agy_click() {
  local row="$1" label="$2" data unique messageID markup payload log_begin
  AGY_CALLBACK_ID=""
  markup="$(jq -c '.result.reply_markup' <<< "$row")" || return 1
  data="$(jq -er --arg text "$label" '[.inline_keyboard[][] | select(.text | contains($text))][0].callback_data' <<< "$markup")" || return 1
  data="${data#$'\f'}"
  unique="${data%%|*}"
  data="${data#*|}"
  [ "$data" != "$unique" ] || data=""
  messageID="$(jq -er '.result.message_id' <<< "$row")" || return 1
  payload="$(jq -n --arg unique "$unique" --arg data "$data" \
    --argjson chat "$AGY_CHAT" --argjson topic "$AGY_TOPIC" \
    --argjson sender "$DEFAULT_CHAT_ID" --argjson msg "$messageID" \
    '{unique:$unique,data:$data,chat_id:$chat,chat_type:"supergroup",topic_id:$topic,
      sender_id:$sender,msg_id:$msg}')" || return 1
  agy_capture before-button || return 1
  log_begin="$(wc -l < "$LOG_FILE")" || return 1
  agy_post test/raw-callback "$payload" >/dev/null || return 1
  agy_capture after-button || return 1
  # The endpoint writes this ID before returning; correlate its real dispatch instead of guessing
  # the next synthetic ID or accepting an unrelated callback's delayed feedback.
  AGY_CALLBACK_ID="$(awk -v offset="$log_begin" -v unique="$unique" -v message="$messageID" \
    -v chat_id="$AGY_CHAT" -v sender="$DEFAULT_CHAT_ID" '
    NR > offset && index($0, "Test raw-callback:") {
      id=""; button=""; msg=""; chat=""; user=""
      for (i=1; i<=NF; i++) {
        if ($i ~ /^synth_id=/) id=substr($i, 10)
        if ($i ~ /^unique=/) button=substr($i, 8)
        if ($i ~ /^chat=/) chat=substr($i, 6)
        if ($i ~ /^msg_id=/) msg=substr($i, 8)
        if ($i ~ /^sender=/) user=substr($i, 8)
      }
      if (button == unique && msg == message && chat == chat_id && user == sender) { count++; found=id }
    }
    END {
      if (count != 1 || found !~ /^[0-9]+$/) {
        print "Missing or ambiguous callback dispatch ID" > "/dev/stderr"
        exit 1
      }
      print found
    }' "$LOG_FILE")" || return 1
}

# Return the last successful send/edit for this route's Working message that has not been deleted.
# Button tests use the actual Telegram message and keyboard, including after a re-float or timer edit.
agy_working_message() {
  agy_tg_window | jq -sc --arg chat "$AGY_CHAT" --arg topic "$AGY_TOPIC" --arg label "$1" '
    def chat_id: (if .method=="deleteMessage" then .request.chat_id else (.result | objects | .chat.id) end) | tostring;
    map(select(.ok == true and chat_id == $chat)) as $receipts
    | [$receipts[]
        | select(.method == "sendMessage"
            and ((.result.message_thread_id) | tostring) == $topic
            and ((.result.text // "") | contains("[" + $label + "] Working")))
        | .result.message_id] as $sent
    | [$receipts[]
        | select((.method == "sendMessage" or .method == "editMessageText")
            and ((.result.text // "") | contains("[" + $label + "] Working"))
            and (.result.message_id as $id | $sent | index($id) != null))
        | . as $message
        | select(all($receipts[]; .method != "deleteMessage"
            or .result.type != "MessagesAffectedMessages"
            or (.request.message_id | tostring) != ($message.result.message_id | tostring)))]
    | last // empty'
}

agy_working_keyboard() {
  jq -e '
    [.result.reply_markup.inline_keyboard[][]
      | select(.text == "⏹ Interrupt" and .callback_data == "\fbusy_interrupt")] | length == 1' \
    <<< "$1" >/dev/null
}

agy_working_has_button() {
  local message
  message="$(agy_working_message "$1")" || return 1
  [ -n "$message" ] && agy_working_keyboard "$message"
}

agy_working_replaced() {
  local message
  message="$(agy_working_message "$1")" || return 1
  [ -n "$message" ] && [ "$(jq -r '.result.message_id' <<< "$message")" != "$2" ] &&
    agy_working_keyboard "$message" &&
    agy_tg_window | jq -es --arg chat "$AGY_CHAT" --arg old "$2" '
      any(.[]; .method == "deleteMessage" and .ok == true and .result.type == "MessagesAffectedMessages"
        and (.request.chat_id | tostring) == $chat and (.request.message_id | tostring) == $old)' >/dev/null
}

agy_working_edited() {
  local message
  message="$(agy_working_message "$1")" || return 1
  [ -n "$message" ] && [ "$(jq -r '.method' <<< "$message")" = editMessageText ] &&
    agy_working_keyboard "$message" &&
    agy_tg_window | jq -es --argjson edit "$message" '
      any(.[]; .method == "sendMessage" and .ok and .result.message_id == $edit.result.message_id
        and .result.message_thread_id == $edit.result.message_thread_id and .result.text != $edit.result.text
        and .result.reply_markup == $edit.result.reply_markup)' >/dev/null
}

agy_working_deleted() {
  agy_tg_window | jq -es --arg chat "$AGY_CHAT" --arg topic "$AGY_TOPIC" --arg label "$1" '
    map(select(.ok == true)) as $receipts
    | [$receipts[]
      | select(.method == "sendMessage"
          and ((.result.chat.id) | tostring) == $chat
          and ((.result.message_thread_id) | tostring) == $topic
          and ((.result.text // "") | contains("[" + $label + "] Working")))
      | .result.message_id] as $working
    | ($working | length) > 0 and all($working[]; . as $id
        | $id != null and any($receipts[]; .method == "deleteMessage" and .result.type == "MessagesAffectedMessages"
            and (.request.chat_id | tostring) == $chat
            and (.request.message_id | tostring) == ($id | tostring)))' >/dev/null
}

# /test/raw-callback uses synthetic query IDs: Telegram rejects their ACK, even after the real handler
# runs. Inspect its outgoing feedback to distinguish a busy action lock from an accepted interrupt;
# native CLI state and successful send/edit/delete receipts remain the end-to-end success assertions.
agy_callback_feedback() {
  [ -n "$2" ] || return 1
  e2e_tg_receipts_since "$1" | jq -sr --arg id "$2" '
    [.[] | select(.method == "answerCallbackQuery" and (.request.callback_query_id | tostring) == $id)
      | .request.text] | last // empty'
}

agy_callback_responded() {
  e2e_tg_receipts_since "$1" | jq -es --arg id "$2" '
    any(.[]; .method == "answerCallbackQuery" and (.request.callback_query_id | tostring) == $id)' >/dev/null
}

# Re-click the same captured card only while the route's action slot is held.
agy_expect_expired_working() {
  local card="$1" failure="$2" begin attempt feedback
  for attempt in {1..8}; do
    begin="$(wc -l < "$LOG_FILE")"
    agy_click "$card" Interrupt || fail "Could not dispatch stale Working click"
    agy_wait 10 "stale Working feedback" agy_callback_responded "$begin" "$AGY_CALLBACK_ID" ||
      fail "No answer attempt for stale Working click"
    feedback="$(e2e_tg_receipts_since "$begin" | jq -sc --arg id "$AGY_CALLBACK_ID" '
      [.[] | select(.method == "answerCallbackQuery" and (.request.callback_query_id | tostring) == $id)
        | .request.text]')"
    case "$feedback" in
      '["This Working message has expired."]') return 0 ;;
      '["Status is updating. Try again."]') sleep 0.3 ;;
      *) fail "$failure" ;;
    esac
  done
  fail "Working status stayed locked for eight stale clicks"
}

agy_interrupt_working() {
  local label="$1" message begin feedback attempt
  for attempt in {1..8}; do
    agy_wait 10 "Working button for $label" agy_working_has_button "$label" || return 1
    message="$(agy_working_message "$label")" || return 1
    begin="$(wc -l < "$LOG_FILE")" || return 1
    agy_click "$message" Interrupt || return 1
    agy_wait 10 "interrupt callback feedback" agy_callback_responded "$begin" "$AGY_CALLBACK_ID" || return 1
    feedback="$(agy_callback_feedback "$begin" "$AGY_CALLBACK_ID")" || return 1
    case "$feedback" in
      '⏹ Escape sent') printf '%s\n' "$message"; return 0 ;;
      'Status is updating. Try again.'|'This Working message has expired.') sleep 0.3 ;;
      *) echo "Unexpected interrupt feedback: $feedback" >&2; return 1 ;;
    esac
  done
  echo "Working message kept changing during eight interrupt attempts" >&2
  return 1
}

agy_session_pane() { $TMUX_TEST list-panes -s -t "=$1" -F '#{pane_id}' 2>/dev/null | tail -1; }
agy_pane_target() { $TMUX_TEST display-message -pt "$AGY_PANE" '#{pane_id}@#{socket_path}'; }
agy_title() { $TMUX_TEST display-message -pt "$AGY_PANE" '#{pane_title}'; }
agy_ready() {
  [ "$($TMUX_TEST display-message -pt "$AGY_PANE" '#{pane_current_command}')" = agy ] &&
    [ "$(check_session_idle "$AGY_PANE")" = idle ]
}
agy_conversation() { agy_title | sed -n 's/.*\[tg-cli-agy:[^:]*:\([a-f0-9-]*\)\]$/\1/p'; }
agy_transcript() {
  local id="${1:-$(agy_conversation)}"
  printf '%s/brain/%s/.system_generated/logs/transcript_full.jsonl\n' "$AGY_CONFIG" "$id"
}
agy_pid() {
  local tty
  tty="$($TMUX_TEST display-message -pt "$AGY_PANE" '#{pane_tty}')"
  ps -t "${tty#/dev/}" -o pid=,comm=,stat= | awk '$2=="agy" && $3 ~ /\+/ {print $1; exit}'
}
agy_view_has() { $TMUX_TEST capture-pane -pt "$AGY_PANE" | rg -- "$1" >/dev/null; }
agy_idle() { agy_wait 25 "Antigravity idle" agy_ready; agy_capture ready; }

agy_launch() {
  local name="$1" dir="$2" command="${3:-agy --model deepseek-flash}"
  if [ "${E2E_CONTEXT_CHECK:-0}" = 1 ] && [ -z "${3:-}" ]; then
    printf -v command 'agy --model %q' "$E2E_AGY_MODEL"
  fi
  mkdir -p "$dir"
  agy_mark
  agy_update "/bot_new @$name #$dir $command"
  agy_wait 15 "pane $name" agy_session_pane "$name" >/dev/null
  AGY_PANE="$(agy_session_pane "$name")"
  agy_idle
  agy_expect_tg 'Antigravity is ready'
  local message
  message="$(agy_tg 'Antigravity is ready')"
  agy_name_and_bind "$name" "$message"
}

agy_name_and_bind() {
  local name="$1" message="$2"
  agy_mark
  agy_update "/bot_name $name" "$(jq -c '{reply_to_msg_id:.result.message_id,reply_to_text:(.result.text)}' <<< "$message")"
  agy_expect_tg "Session named.*$name"
  agy_mark
  agy_update "/bot_bind $name"
  agy_expect_tg "Bound to this chat"
}

agy_turn() {
  local prompt="$1" reply="$2"
  agy_idle
  agy_mark
  agy_update "$prompt"
  agy_expect_tg "Task Completed.*$reply"
  agy_idle
  agy_wait 15 "registered Antigravity idle state" agy_registered_idle "$(agy_conversation)"
}

# A finished composer can precede the busy loop update used by commands such as /restart.
agy_registered_idle() {
  agy_api session/list |
    jq -e --arg target "$(agy_pane_target)" --arg id "$1" \
      'any(.sessions[]; .target == $target and .id == $id and .running == false)' >/dev/null
}

# Capture only a running-command spinner in the current composer, with its cancel footer.
agy_foreground_pane() {
  local label="$1" pane
  pane="$($TMUX_TEST capture-pane -p -t "$AGY_PANE")" || return 1
  local progress='' steps=''
  if [ "$AGY_FOREGROUND_MARKER" = AGY_SINGLE_FOREGROUND_RELEASED ]; then
    progress='1/3 steps · '
    steps='  ⎿  ✓ Prepare\n     ● Wait\n     ○ Finish\n'
  fi
  rg -qU '^[⠁-⣿][[:blank:]]+'"$progress"'Running command(\.\.\.|…)([[:blank:]]+[0-9]+[hms]([[:blank:]]*[0-9]+[hms])*)?[[:blank:]]*\n(└ Tip:[^\n]*\n)?'"$steps"'[[:blank:]]*─{12,}[[:blank:]]*\n[[:blank:]]*>[[:blank:]]*\n[[:blank:]]*─{12,}[[:blank:]]*\n(([[:blank:]]*●[[:blank:]]+\[[0-9]{2}:[0-9]{2}:[0-9]{2}\][[:blank:]]+[^\n]+\n)+[[:blank:]]*─{12,}[[:blank:]]*\n)?[[:blank:]]*esc to cancel([[:blank:]]|$)' \
    <<< "$pane" || return 1
  printf '%s\n' "$pane" > "$AGY_FOREGROUND_DIR/$label.txt"
}

agy_foreground_busy() {
  local label="$1" state
  agy_foreground_pane "$label" || return 1
  state="$(check_session_idle "$AGY_PANE")"
  printf '%s\n' "$state" > "$AGY_FOREGROUND_DIR/$label-idle.txt"
  # A four-second command can end while the idle query runs. Sample again if it did.
  if [ "$state" != busy ]; then
    agy_foreground_pane "$label-after-idle-query" || return 1
    fail "Native foreground command is visible but the idle API reported $state"
  fi
}

agy_start_foreground() {
  local fixture="$1" marker="$2" extra_release="${3:-}" started script release
  mkdir "$fixture"
  cp "$AGY_SCRIPT_DIR/../cc/sleeping_beauty.sh" "$fixture/sleeping_beauty.sh"
  AGY_FOREGROUND_DIR="$fixture"
  AGY_FOREGROUND_MARKER="$marker"
  printf -v started '%q' "$fixture/started"
  printf -v script '%q' "$fixture/sleeping_beauty.sh"
  printf -v release '%q' "$fixture/prince-arrived"
  AGY_FOREGROUND_COMMAND="touch $started; bash $script 4 >/dev/null; if test -e $release; then echo AGY_RELEASED; else echo AGY_KEEP_WAITING; fi"
  if [ -n "$extra_release" ]; then
    printf -v extra_release '%q' "$extra_release"
    trap "_e2e_on_exit; agy_release_foreground; touch -- $extra_release" EXIT
  else
    trap '_e2e_on_exit; agy_release_foreground' EXIT
  fi
  trap 'exit 130' INT
  trap 'exit 143' TERM
  local instruction='Repeatedly'
  if [ "$marker" = AGY_SINGLE_FOREGROUND_RELEASED ]; then
    instruction='First call update_steps exactly once with three steps in order: Prepare (done), Wait (in_progress), Finish (pending). Keep these steps unchanged for the entire turn. After update_steps returns, repeatedly'
  fi
  agy_update "Run a foreground integration test. ${instruction} call run_command with WaitMsBeforeAsync=10000 and this exact command: $AGY_FOREGROUND_COMMAND
Each invocation lasts only four seconds. Whenever its output is AGY_KEEP_WAITING, immediately make another identical foreground run_command call, up to 30 calls total. Do not schedule anything, use background jobs, modify the fixture script, create the prince-arrived sentinel, or end your turn before AGY_RELEASED. The test controller will create the sentinel.
Once the command output contains AGY_RELEASED, immediately stop calling tools. Do not inspect, list, or stat the sentinel or fixture directory. Reply exactly $marker with no other text. Do not make any further tool calls."
  agy_wait 60 "native foreground fixture started" test -f "$fixture/started"
  agy_wait 20 "native foreground spinner and busy API" agy_foreground_busy foreground-start
}

agy_release_foreground() {
  if [ -n "${AGY_FOREGROUND_DIR:-}" ] && [ ! -e "$AGY_FOREGROUND_DIR/prince-arrived" ]; then
    touch "$AGY_FOREGROUND_DIR/prince-arrived"
  fi
}

# Limit transcript checks to the fixture's native turn, even after the queue resumes.
agy_foreground_turn() {
  jq -c --arg marker "$AGY_FOREGROUND_MARKER" '
    if .type == "USER_INPUT" then
      (if ((.content // "") | contains($marker)) then "start" else "end" end)
    else . end
  ' "$(agy_transcript)" |
    awk '/^"start"$/ { active=1; next } /^"end"$/ { active=0; next } active'
}

agy_foreground_wait_count() {
  jq -s '[.[] | select(.type=="GENERIC" and .status=="DONE"
    and ((.content // "") | contains("Command output:\nAGY_KEEP_WAITING")))] | length' "$1"
}

agy_foreground_waited() {
  local sample="$1" count
  agy_foreground_turn > "$AGY_FOREGROUND_DIR/$sample.jsonl" || return 1
  count="$(agy_foreground_wait_count "$AGY_FOREGROUND_DIR/$sample.jsonl")" || return 1
  [ "$count" -ge "$2" ] && agy_foreground_busy "$sample"
}

agy_assert_foreground_turn() {
  local completed="$1" evidence="$AGY_FOREGROUND_DIR/transcript.jsonl"
  agy_foreground_turn > "$evidence"
  jq -es --arg command "$AGY_FOREGROUND_COMMAND" --arg marker "$AGY_FOREGROUND_MARKER" \
    --argjson completed "$completed" '
    [.[] | .tool_calls[]?] as $calls
    | [$calls[] | select(.name == "run_command")] as $runs
    | [.[] | select(.type == "PLANNER_RESPONSE" and ((.content // "") | contains($marker)))] as $final
    | [.[] | select(.type == "GENERIC" and .status == "DONE"
        and ((.content // "") | contains("Command output:\nAGY_RELEASED")))] as $released
    | ($runs | length) >= 1 and ($runs | length) <= 30
      and (if $marker == "AGY_SINGLE_FOREGROUND_RELEASED" then
             $calls[0].name == "update_steps" and $calls[1:] == $runs
           else $calls == $runs end)
      and all($runs[]; .args.CommandLine == $command and .args.WaitMsBeforeAsync == 10000)
      and all(.[]; .type != "GENERIC" or (.status != "RUNNING"
        and ((.content // "") | contains("running as a background task") | not)))
      and (if $completed then ($released | length) == 1 and ($final | length) == 1
        else ($released | length) == 0 and ($final | length) == 0 end)
  ' "$evidence" >/dev/null || fail "Unexpected native foreground turn in $evidence"
}

agy_hook_count() {
  local id="$1" event="$2"
  awk -v id="$id" -v event="Raw hook payload [$event]" 'index($0, event) && index($0, id){n++} END{print n+0}' "$LOG_FILE"
}

agy_text_count() {
  local role="$1" tag="$2" file="${3:-$(agy_transcript)}"
  jq -sr --arg role "$role" --arg tag "$tag" \
    'map(select(.type==$role and ((.content // "")|contains($tag)))) | length' "$file"
}

agy_first_button() { jq -r '.result.reply_markup.inline_keyboard[0][0].text // empty' <<< "$1"; }

agy_reply_target() {
  jq -c '{reply_to_msg_id:.result.message_id,reply_to_text:(.result.text // ("📟 "+$pane))}' --arg pane "$AGY_PANE" <<< "$1"
}

agy_close() {
  agy_capture before-close || return 1
  agy_post tmux/kill "$(jq -n --arg target "$AGY_PANE" '{target:$target}')" >/dev/null || return 1
  agy_capture after-close || true
  AGY_PANE=""
}
