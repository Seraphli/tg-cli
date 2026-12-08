#!/bin/bash
if [ "${CODEX_PHASE18_NATIVE_QUESTION:-0}" = 1 ]; then
  working_prompt_prefix="NATIVE_ASYNC_QUESTION: Ask a brief optional question using request_user_input_async, then continue without waiting. "
  working_resumed_suffix=' on the first line and exactly Working (2s • esc to interrupt) on the second line.'

  working_prepare_codex_catalog() {
    local catalog="$CODEX_HOME/async-question-catalog.json" config="$CODEX_HOME/config.toml"
    codex debug models --bundled | jq -e --arg model "${CODEX_MODEL:?Set CODEX_MODEL for the native question run}" '
      {models: ([.models[] | select((.experimental_supported_tools // []) | index("request_user_input_async"))
        | del(.tool_mode) | .slug = $model][0:1])} | select(.models | length == 1)
    ' > "$catalog" || fail "The selected Codex CLI has no async question model in its bundled catalog"
    { printf 'model_catalog_json = %s\n' "$(jq -cn --arg path "$catalog" '$path')"; cat "$config"; } > "$config.next"
    sed -i '/^[[:space:]]*default_mode_request_user_input[[:space:]]*=/d
      /^\[features\]$/a default_mode_request_user_input = true' "$config.next"
    mv "$config.next" "$config"
  }

  working_native_action_title() {
    $TMUX_TEST display-message -pt "$AGY_PANE" '#{pane_title}' |
      grep -E "^\\[ ${1:-[!.]} \\] Action Required( \\||$)"
  }

  working_action_receipts() {
    e2e_tg_receipts_since "$working_action_begin" |
      jq -esc --argjson chat "$AGY_CHAT" --argjson topic "$AGY_TOPIC" --argjson count "$1" \
        --arg header "⚠️ [$AGENT_NAME] Action Required" '
        [.[] | select(.ok and (.method == "sendRichMessage" or .method == "sendMessage"))
          | select((.result.chat.id | tonumber) == $chat
              and ((.result.message_thread_id // .request.message_thread_id // -1) | tonumber) == $topic)
          | select((.request.rich_message.html // .request.text // "") | startswith($header))]
          | select(length >= $count)'
  }

  working_check_action_receipts() {
    local expected="$1" message="$2" evidence="$AGY_EVIDENCE/action-required-$1.json"
    agy_wait 20 "$message" working_action_receipts "$expected" > "$evidence" || fail "$message"
    jq -e --argjson count "$expected" 'length == $count' "$evidence" >/dev/null ||
      fail "Codex sent repeated Action Required warnings in one episode"
    jq -e --arg header "⚠️ [$AGENT_NAME] Action Required" \
      --arg body "Codex needs your attention. Open the terminal to take action." '
      all(.[]; .result.rich_message.blocks as $blocks
        | ($blocks | length) == 3 and $blocks[0].text == $header and $blocks[1].type == "details"
          and ($blocks[1].summary | startswith("📋 C:")) and $blocks[2].text == $body)
    ' "$evidence" >/dev/null || fail "Codex Action Required warning has incorrect text or folded context"
  }

  working_native_question_visible() {
    local pane
    working_native_action_title >/dev/null || return 1
    pane="$($TMUX_TEST capture-pane -pt "$AGY_PANE")" || return 1
    if [ "${1:-}" = blocking ]; then
      grep -F 'Question 1/1 (1 unanswered)' <<< "$pane" >/dev/null
      return
    fi
    awk '
      /^[•◦] Working \(.*esc to interrupt\)/ { step = 1 }
      /^• Queued follow-up inputs/ && step == 1 { step = 2 }
      /^  \? 1 question/ && step == 2 { step = 3 }
      /^    shift\+← to answer/ && step == 3 { step = 4 }
      /^›([[:space:]]|$)/ { found = (step == 4); step = 0 }
      END { exit !found }
    ' <<< "$pane"
  }

  working_check_native_question() {
    local frames="$AGY_EVIDENCE/question-title.txt" other_frame='[!]'
    working_action_begin="$AGY_BEGIN"
    agy_wait 10 "native Working with the pending question" working_native_question_visible ||
      fail "Codex never showed Working and its queued question under Action Required"
    working_native_action_title > "$frames" || fail "Codex lost its Action Required title"
    if grep -q '^\[ ! \]' "$frames"; then other_frame='[.]'; fi
    agy_wait 5 "other native Action Required frame" working_native_action_title "$other_frame" >> "$frames" ||
      fail "Codex did not show both Action Required blink frames"
    $TMUX_TEST capture-pane -ept "$AGY_PANE" > "$AGY_EVIDENCE/panes/native-async-question.ansi"
    # The registered-session API reads the 1s busy loop. Let it replace the pre-question reading.
    sleep 2
    working_native_question_visible && working_is_busy || fail "Codex returned idle with Working and a queued question"
    working_check_action_receipts 1 "Codex did not warn for the first Action Required episode"
    agy_wait 20 "Telegram Working under Action Required" agy_working_has_button "$AGENT_NAME" ||
      fail "Working disappeared from Telegram while Codex had a queued question"
    pass "codex: native async question keeps foreground work busy in the API and Telegram"
  }

  working_check_codex_history() {
    $TMUX_TEST capture-pane -pt "$AGY_PANE" |
      grep -E '^[[:space:]•]*Working \(2s • esc to interrupt\)[[:space:]]*$' >/dev/null ||
      fail "Codex did not display the quoted Working line"
  }

  working_check_native_action_reset() {
    working_check_action_receipts 1 "Codex did not retain its first Action Required warning"
    agy_update "NATIVE_PENDING_ONLY: Open one blocking question using request_user_input."
    agy_wait 15 "Codex blocking question under Action Required" working_native_question_visible blocking ||
      fail "Codex did not show the second native pending question"
    agy_wait 10 "idle while Codex waits for input" working_is_idle || fail "Codex stayed busy with only a pending question"
    working_check_action_receipts 2 "Codex did not warn for a second Action Required episode"
    working_native_question_visible blocking && working_is_idle || fail "The second Action Required episode did not stay idle"
    agy_capture native-pending-only
    pass "codex: one Action Required warning per native pending episode"
  }
fi
source "$(dirname "${BASH_SOURCE[0]}")/../common/working_interrupt_common.sh" codex
