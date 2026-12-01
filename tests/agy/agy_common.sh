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
  [ "$(agy --version)" = "1.5.21" ] || { echo "Antigravity E2E requires agy 1.5.21." >&2; exit 1; }
  export AGY_EVIDENCE
  AGY_EVIDENCE="$(mktemp -d /tmp/tg-cli-agy-e2e.XXXXXXXX)"
  mkdir -p "$AGY_EVIDENCE"/{config,claude,gemini,xdg,panes}
  export TEST_CONFIG_DIR="$AGY_EVIDENCE/config"
  export E2E_AGY_ISOLATED=1
  unset TMUX TMUX_PANE XDG_RUNTIME_DIR GOOGLE_APPLICATION_CREDENTIALS INVOCATION_ID
  echo "Antigravity evidence: $AGY_EVIDENCE"
  exec bwrap --bind / / --proc /proc --dev /dev \
    --bind "$AGY_EVIDENCE/gemini" "$HOME/.gemini" \
    --bind "$AGY_EVIDENCE/claude" "$HOME/.claude" \
    --bind "$AGY_EVIDENCE/xdg" "$HOME/.config" \
    --tmpfs "/run/user/$(id -u)" \
    --setenv DBUS_SESSION_BUS_ADDRESS "unix:path=$AGY_EVIDENCE/no-dbus" \
    --setenv XDG_CONFIG_HOME "$HOME/.config" \
    bash "$AGY_SCRIPT_DIR/../e2e.sh" "$@"
}

agy_install() {
  ./tg-cli --config-dir "$TEST_CONFIG_DIR" install --port "$TEST_PORT" \
    --settings "$TEST_CLAUDE_CONFIG_DIR/settings.json" --skip-tmux </dev/null
}

agy_setup() {
  export CODEX_HOME="$TEST_CONFIG_DIR/codex-home"
  export AGY_CONFIG="$HOME/.gemini/antigravity-cli"
  mkdir -p "$AGY_CONFIG" "$AGY_CONFIG/cache" "$CODEX_HOME" "$TEST_CLAUDE_CONFIG_DIR"
  cat > "$AGY_CONFIG/settings.json" <<'JSON'
{"modelProvider":"gemini","toolPermission":"always-proceed","customModelsConfig":{"customModels":{"deepseek-flash":{"modelName":"gemini-api://deepseek-flash","label":"DeepSeek Flash"}}}}
JSON
  agy_install
  agy_install
  local model
  model="$HOME/.local/share/whisper.cpp/models/ggml-large-v3-turbo.bin"
  jq -n --arg model "$model" --arg whisper "$(command -v whisper-cli || true)" \
    --argjson tools "$(tool_notify_list_json)" \
    '{voiceEngine:"whisper",whisperPath:$whisper,modelPath:$model,language:"en",
      toolNotifyEnabled:true,toolNotifyList:$tools,paginationMaxRunes:1000,richMaxRunes:1400,
      messageArchiveEnabled:false}' > "$TEST_CONFIG_DIR/config.json"
  python3 "$AGY_SCRIPT_DIR/observe_http.py" > "$AGY_EVIDENCE/relay.out" 2>&1 &
  AGY_RELAY_PID=$!
  agy_wait 5 "test Bot API relay" test -s "$AGY_EVIDENCE/relay.out"
  export TG_CLI_TELEGRAM_URL GOOGLE_GEMINI_BASE_URL GEMINI_API_KEY
  read -r TG_CLI_TELEGRAM_URL < "$AGY_EVIDENCE/relay.out"
  [[ "$TG_CLI_TELEGRAM_URL" == http://127.0.0.1:* ]] || fail "Test Bot API relay failed to start"
  GOOGLE_GEMINI_BASE_URL="$TG_CLI_TELEGRAM_URL"
  GEMINI_API_KEY="$E2E_AGY_GEMINI_API_KEY"
  start_bot
  export AGY_CHAT="$E2E_FORUM_CHAT_ID"
  export AGY_TOPIC
  AGY_TOPIC="$(agy_telegram createForumTopic "$(jq -n --argjson chat "$AGY_CHAT" --arg name "Antigravity E2E $E2E_RUN_ID" '{chat_id:$chat,name:$name}')" | jq -er '.result.message_thread_id')"
  export AGY_ANCHOR
  AGY_ANCHOR="$(agy_telegram sendMessage "$(jq -n --argjson chat "$AGY_CHAT" --argjson topic "$AGY_TOPIC" \
    '{chat_id:$chat,message_thread_id:$topic,text:"Antigravity E2E input anchor"}')" | jq -er '.result.message_id')"
}

agy_telegram() {
  local method="$1" data="$2" token
  token="$(jq -er '.botToken' "$CREDENTIALS")"
  printf 'url = "%s/bot%s/%s"\n' "$TG_CLI_TELEGRAM_URL" "$token" "$method" |
    curl -fsS --max-time 20 --config - -H 'X-AGY-E2E-Harness: 1' -H 'Content-Type: application/json' -d "$data"
}

agy_upload() {
  local file="$1" method="$2" field="$3" token
  token="$(jq -er '.botToken' "$CREDENTIALS")"
  printf 'url = "%s/bot%s/%s"\n' "$TG_CLI_TELEGRAM_URL" "$token" "$method" |
    curl -fsS --max-time 30 --config - -H 'X-AGY-E2E-Harness: 1' \
      -F "chat_id=$AGY_CHAT" -F "message_thread_id=$AGY_TOPIC" -F "$field=@$file"
}

agy_cleanup() {
  local status=$?
  if [ -n "${AGY_TOPIC:-}" ]; then
    agy_telegram closeForumTopic "$(jq -n --argjson chat "$AGY_CHAT" --argjson topic "$AGY_TOPIC" \
      '{chat_id:$chat,message_thread_id:$topic}')" >/dev/null || true
  fi
  $TMUX_TEST kill-server 2>/dev/null || true
  if [ -n "${AGY_RELAY_PID:-}" ]; then
    kill "$AGY_RELAY_PID" 2>/dev/null || true
    wait "$AGY_RELAY_PID" 2>/dev/null || true
  fi
  # The evidence directory is private; the copied Bot credentials are unnecessary afterward.
  rm -f "$CREDENTIALS" "$CREDENTIALS.pre-routes"
  echo "Antigravity evidence: $AGY_EVIDENCE"
  return "$status"
}

agy_cooldown() {
  printf 'Waiting 55s for the test Telegram chat before %s\n' "$1"
  sleep 55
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

agy_mark() { AGY_BEGIN="$(wc -l < "$AGY_EVIDENCE/telegram.jsonl")"; }
agy_tg_window() { tail -n "+$((${AGY_BEGIN:-0} + 1))" "$AGY_EVIDENCE/telegram.jsonl"; }

agy_tg() {
  agy_tg_window |
    jq -sc --arg pattern "$1" --argjson topic "$AGY_TOPIC" \
      'map(select(.ok and (.result|type)=="object")
        | select(((.result.message_thread_id // .request.message_thread_id // -1)|tonumber)==$topic)
        | select(tostring|test($pattern))) | last // empty'
}

agy_tg_seen() { [ -n "$(agy_tg "$1")" ]; }
agy_expect_tg() { agy_wait "${2:-35}" "Telegram $1" agy_tg_seen "$1"; }

agy_click() {
  local row="$1" label="$2" data unique messageID text markup payload log_begin
  AGY_CALLBACK_ID=""
  markup="$(jq -c '.result.reply_markup // .request.reply_markup' <<< "$row")" || return 1
  data="$(jq -er --arg text "$label" '[.inline_keyboard[][] | select(.text | contains($text))][0].callback_data' <<< "$markup")" || return 1
  data="${data#$'\f'}"
  unique="${data%%|*}"
  data="${data#*|}"
  [ "$data" != "$unique" ] || data=""
  messageID="$(jq -er '.result.message_id // .request.message_id' <<< "$row")" || return 1
  text="$(jq -r '.result.text // .request.text // ""' <<< "$row")" || return 1
  payload="$(jq -n --arg unique "$unique" --arg data "$data" --arg text "$text" \
    --argjson markup "$markup" --argjson chat "$AGY_CHAT" --argjson topic "$AGY_TOPIC" \
    --argjson sender "$DEFAULT_CHAT_ID" --argjson msg "$messageID" \
    '{unique:$unique,data:$data,chat_id:$chat,chat_type:"supergroup",topic_id:$topic,
      sender_id:$sender,msg_id:$msg,text:$text,reply_markup:$markup}')" || return 1
  agy_capture before-button || return 1
  log_begin="$(wc -l < "$LOG_FILE")" || return 1
  agy_post test/raw-callback "$payload" >/dev/null || return 1
  agy_capture after-button || return 1
  # The endpoint writes this ID before returning; correlate its real dispatch instead of guessing
  # the next synthetic ID or accepting an unrelated callback's delayed feedback.
  AGY_CALLBACK_ID="$(tail -n "+$((log_begin + 1))" "$LOG_FILE" | awk -v unique="$unique" -v message="$messageID" '
    index($0, "Test raw-callback:") {
      id=""; button=""; msg=""
      for (i=1; i<=NF; i++) {
        if ($i ~ /^synth_id=/) id=substr($i, 10)
        if ($i ~ /^unique=/) button=substr($i, 8)
        if ($i ~ /^msg_id=/) msg=substr($i, 8)
      }
      if (button == unique && msg == message) { count++; found=id }
    }
    END {
      if (count != 1 || found !~ /^[0-9]+$/) {
        print "Missing or ambiguous callback dispatch ID" > "/dev/stderr"
        exit 1
      }
      print found
    }')" || return 1
}

# Return the last successful send/edit for this route's Working message that has not been deleted.
# Button tests use the actual Telegram message and keyboard, including after a re-float or timer edit.
agy_working_message() {
  agy_tg_window | jq -sc --arg chat "$AGY_CHAT" --arg topic "$AGY_TOPIC" --arg label "$1" '
    map(select(.ok == true
      and (((.result | objects | .chat.id) // .request.chat_id) | tostring) == $chat
      and (((.result | objects | .message_thread_id) // .request.message_thread_id // $topic) | tostring) == $topic)) as $receipts
    | [$receipts[]
        | select((.method == "sendMessage" or .method == "editMessageText")
            and ((.result.text // .request.text // "") | contains("[" + $label + "] Working")))
        | . as $message
        | select(all($receipts[]; .method != "deleteMessage"
            or (.request.message_id | tostring) != ($message.result.message_id | tostring)))]
    | last // empty'
}

agy_working_has_button() {
  local message
  message="$(agy_working_message "$1")"
  [ -n "$message" ] && jq -e '
    [.result.reply_markup.inline_keyboard[][]
      | select(.text == "⏹ Interrupt" and .callback_data == "\fbusy_interrupt")] | length == 1' \
    <<< "$message" >/dev/null
}

agy_working_replaced() {
  local message
  message="$(agy_working_message "$1")"
  [ -n "$message" ] && [ "$(jq -r '.result.message_id' <<< "$message")" != "$2" ] &&
    agy_working_has_button "$1"
}

agy_working_edited() {
  local message
  message="$(agy_working_message "$1")"
  [ -n "$message" ] && [ "$(jq -r '.method' <<< "$message")" = editMessageText ] &&
    agy_working_has_button "$1"
}

agy_working_deleted() {
  agy_tg_window | jq -es --arg chat "$AGY_CHAT" --arg topic "$AGY_TOPIC" --arg label "$1" '
    map(select(.ok == true)) as $receipts
    | [$receipts[]
      | select(.method == "sendMessage"
          and ((.result.chat.id // .request.chat_id) | tostring) == $chat
          and ((.result.message_thread_id // .request.message_thread_id) | tostring) == $topic
          and ((.result.text // .request.text // "") | contains("[" + $label + "] Working")))
      | .result.message_id] as $working
    | ($working | length) > 0 and all($working[]; . as $id
        | $id != null and any($receipts[]; .method == "deleteMessage" and .result == true
            and (.request.chat_id | tostring) == $chat
            and (.request.message_id | tostring) == ($id | tostring)))' >/dev/null
}

# /test/raw-callback uses synthetic query IDs: Telegram rejects their ACK, even after the real handler
# runs. Inspect its outgoing feedback to distinguish a busy action lock from an accepted interrupt;
# native CLI state and successful send/edit/delete receipts remain the end-to-end success assertions.
agy_callback_feedback() {
  [ -n "$2" ] || return 1
  tail -n "+$(($1 + 1))" "$AGY_EVIDENCE/telegram.jsonl" | jq -scr --arg id "$2" '
    [.[] | select(.method == "answerCallbackQuery" and (.request.callback_query_id | tostring) == $id)
      | .request.text] | last // empty'
}

agy_callback_responded() { [ -n "$(agy_callback_feedback "$1" "$2")" ]; }

agy_interrupt_working() {
  local label="$1" message begin feedback attempt
  for attempt in {1..8}; do
    agy_wait 10 "Working button for $label" agy_working_has_button "$label" || return 1
    message="$(agy_working_message "$label")"
    begin="$(wc -l < "$AGY_EVIDENCE/telegram.jsonl")"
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
  agy_update "/bot_name $name" "$(jq -c '{reply_to_msg_id:.result.message_id,reply_to_text:(.result.text // .request.text)}' <<< "$message")"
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
  jq -c '{reply_to_msg_id:.result.message_id,reply_to_text:(.result.text // .request.text // ("📟 "+$pane))}' --arg pane "$AGY_PANE" <<< "$1"
}

agy_close() {
  agy_capture before-close || return 1
  agy_post tmux/kill "$(jq -n --arg target "$AGY_PANE" '{target:$target}')" >/dev/null || return 1
  agy_capture after-close || true
  AGY_PANE=""
}
