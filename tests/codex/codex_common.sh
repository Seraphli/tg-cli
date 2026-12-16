#!/bin/bash
# Codex-specific test common: start_codex function
CODEX_COMMON_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
source "${CODEX_COMMON_DIR}/../e2e_common.sh"

# codex_api_idle: query /session/idle for the E2E codex pane via the bot HTTP API.
# Works even before the session is registered — the bot reads the pane title
# directly (product IsSessionRunning, single source of truth). Echoes True/False.
codex_api_idle() {
  local enc
  enc=$(printf '%s' "$E2E_PANE" | python3 -c "import sys,urllib.parse; print(urllib.parse.quote(sys.stdin.read()))")
  curl -sf "http://127.0.0.1:$TEST_PORT/session/idle?target=$enc" 2>/dev/null \
    | python3 -c "import sys,json; print(json.load(sys.stdin).get('idle',False))" 2>/dev/null || echo "False"
}

# build_codex_launch echoes the exact command string to type into the Codex pane via send-keys.
# When CODEX_MODEL + CODEX_BASE_URL + CODEX_API_KEY are ALL set, it defines a "custom" model provider at
# RUNTIME via -c overrides (no config.toml is written) so Codex uses the custom model/endpoint; otherwise
# it emits the default launch. The API key is NEVER placed on the command line — Codex reads it from the
# inherited environment via env_key. Every token is printf %q-quoted so the inner TOML quotes survive the
# send-keys -> pane-shell -> codex boundary intact (mirrors cc_common.sh's printf %q approach).
# Disable shell snapshots to keep CODEX_API_KEY out of $CODEX_HOME/shell_snapshots/*.sh.
build_codex_launch() {
  local q
  if [ "${1:-}" = config ]; then
    printf -v q '%q ' env -u OPENAI_API_KEY -u OPENAI_BASE_URL codex --no-daemon --yolo --enable hooks --disable shell_snapshot
  elif [ -n "${CODEX_MODEL:-}" ] && [ -n "${CODEX_BASE_URL:-}" ] && [ -n "${CODEX_API_KEY:-}" ]; then
    # JSON-encode the dynamic base_url: a JSON string is a valid TOML basic string, so the URL is preserved
    # byte-exact regardless of metacharacters.
    local base_url_toml
    base_url_toml=$(printf '%s' "$CODEX_BASE_URL" | python3 -c 'import json,sys;print(json.dumps(sys.stdin.read()))')
    local -a argv=(
      codex --model "$CODEX_MODEL"
      -c 'model_provider="custom"'
      -c 'model_providers.custom.name="Custom E2E"'
      -c "model_providers.custom.base_url=$base_url_toml"
      -c 'model_providers.custom.env_key="CODEX_API_KEY"'
      -c 'model_providers.custom.wire_api="responses"'
      --yolo --enable hooks --disable shell_snapshot
    )
    printf -v q '%q ' "${argv[@]}"
  else
    if [ -n "${CODEX_MODEL:-}${CODEX_BASE_URL:-}${CODEX_API_KEY:-}" ]; then
      echo "[start_codex] custom-model NOT activated (need ALL of CODEX_MODEL/CODEX_BASE_URL/CODEX_API_KEY); using default codex model" >&2
    fi
    printf -v q '%q ' codex --yolo --enable hooks --disable shell_snapshot
  fi
  printf 'CODEX_HOME=%s %s' "$(printf %q "$CODEX_HOME")" "$q"
}

# The Working phase binds its forum topic only after the warmup. No notification
# can be delivered before that bind, so require this pane's native reply.
codex_working_warmup() {
  local offset="$1" session stop deadline=$((SECONDS + 35))
  while (( SECONDS < deadline )); do
    if session="$(curl -fsS --max-time 2 "http://127.0.0.1:$TEST_PORT/session/list" |
      jq -er --arg pane "$E2E_PANE" '
        [.sessions[] | select(.target == $pane) | .id] |
        select(length == 1) | .[0] | strings | select(length > 0)')"; then
      stop="$(awk -v offset="$offset" 'NR > offset && sub(/^.*\[INFO\] Raw hook payload \[Stop\]: /, "")' "$LOG_FILE" |
        jq -sc --arg pane "$E2E_PANE" --arg id "$session" '
          first(.[] | select(.backend == "codex" and .hook_event_name == "Stop"
            and .session_id == $id and .tmux_target == $pane)) // empty')"
      if [ -n "$stop" ]; then
        jq -e '(.error // "") == "" and (.error_message // "") == ""
          and (.last_assistant_message | strings | test("^\\s*hello\\s*$"))' <<< "$stop" >/dev/null ||
          fail "Codex warmup failed or did not reply with hello"
        echo "Codex warmup: native Stop confirmed hello for the registered pane"
        return 0
      fi
    fi
    sleep 1
  done
  pane_log "[start_codex] missing native warmup Stop"
  fail "Codex warmup: no matching native Stop within 35s"
}

start_codex() {
  local session_name="${1:-$E2E_SESSION}"
  local install_trap="${2:-true}"
  local mode="${3:-}"
  local -a pane_dir=()
  if [ "$mode" = config ]; then pane_dir=(-c "$CC_WORKDIR"); fi
  E2E_SESSION="$session_name"
  export E2E_SESSION
  # Clean stale session state so bot doesn't confuse Codex pane with prior CC session
  rm -f "$TEST_CONFIG_DIR/sessions.json" 2>/dev/null || true
  $TMUX_TEST kill-session -t "=$E2E_SESSION" 2>/dev/null || true
  $TMUX_TEST new-session -d -s "$E2E_SESSION" -e DISABLE_AUTOUPDATER=1 "${pane_dir[@]}"
  E2E_PANE=$($TMUX_TEST list-panes -t "$E2E_SESSION" -F '#{pane_id}@#{socket_path}')
  export E2E_PANE
  $TMUX_TEST send-keys -t "$E2E_SESSION" "$(build_codex_launch "$mode")"
  sleep 1
  $TMUX_TEST send-keys -t "$E2E_SESSION" Enter
  echo "Waiting for Codex to start..."
  # Initial settle, aligned with CC start_claude (cc_common.sh:21): give codex time to
  # render its first dialog before ANY detection. Without this, the loop's first
  # iteration runs at t=0 when codex has drawn nothing yet — the dialog greps miss, the
  # pane title is still the default 'seraphli-ws' (non-spinner), so /session/idle falsely
  # reports idle and warmup injects into the not-yet-shown trust dialog (HTTP 500).
  sleep 5
  local elapsed=0
  local trust_handled=false
  local hooks_handled=false
  local update_handled=false
  local idle_stable=0
  while [ $elapsed -lt 90 ]; do
    PANE_CONTENT=$($TMUX_TEST capture-pane -t "${E2E_PANE%@*}" -p 2>/dev/null || true)
    set +eo pipefail
    echo "$PANE_CONTENT" | grep -qi "Hooks need review"
    _ps_hooks=("${PIPESTATUS[@]}")
    echo "$PANE_CONTENT" | grep -qi "Do you trust"
    _ps_trust=("${PIPESTATUS[@]}")
    echo "$PANE_CONTENT" | grep -qi "Update now"
    _ps_update_now=("${PIPESTATUS[@]}")
    echo "$PANE_CONTENT" | grep -qi "2\. Skip"
    _ps_update_skip=("${PIPESTATUS[@]}")
    set -eo pipefail
    local trust_visible=false
    if [[ "$PANE_CONTENT" == *'Folder access'* && "$PANE_CONTENT" == *'1. Trust and continue'* ]]; then
      if [ "$mode" = config ]; then
        [[ "$($TMUX_TEST display-message -p -t "${E2E_PANE%@*}" '#{pane_current_path}')" == "$CC_WORKDIR" ]] ||
          fail 'Codex folder access dialog is outside the test workspace'
      fi
      trust_visible=true
    elif [ "$mode" != config ] && [ "${_ps_trust[1]}" -eq 0 ]; then
      trust_visible=true
    fi
    local title api_idle stage
    title=$($TMUX_TEST display-message -t "${E2E_PANE%@*}" -p '#{pane_title}' 2>/dev/null || true)
    api_idle=$(codex_api_idle)
    # Determine which startup stage this snapshot is in (the loop handles 2 dialogs, then waits for idle).
    if   [ "$update_handled" = false ] && [ "${_ps_update_now[1]}" -eq 0 ] && [ "${_ps_update_skip[1]}" -eq 0 ]; then stage="update-dialog (about to skip 'Update available')"
    elif [ "$trust_visible" = true ]; then stage="trust-dialog (about to confirm folder access)"
    elif [ "${_ps_hooks[1]}" -eq 0 ]; then stage="hooks-dialog (about to select 'Trust all and continue')"
    elif [ "$api_idle" = "True" ]; then stage="idle (codex ready -> will inject warmup)"
    else stage="wait-idle (booted, /session/idle=False, codex still busy)"
    fi
    echo "  === PANE: codex startup t=$elapsed stage=[$stage] title='$title'(${#title}c) api_idle=$api_idle ==="
    echo "$PANE_CONTENT"
    echo "  === END PANE ==="
    # "Update available" interactive selector: cursor defaults to "1. Update now";
    # move Down to "2. Skip" then confirm. MUST be checked before idle — the API
    # falsely reports idle while this dialog is displayed. Detected via TWO
    # conditions ("Update now" + "2. Skip") to distinguish from the non-interactive
    # banner (no menu) and trust dialog (has "Press enter" but no "Update now").
    if [ "$update_handled" = false ] && [ "${_ps_update_now[1]}" -eq 0 ] && [ "${_ps_update_skip[1]}" -eq 0 ]; then
      $TMUX_TEST send-keys -t "$E2E_SESSION" Down
      sleep 1
      $TMUX_TEST send-keys -t "$E2E_SESSION" C-m
      update_handled=true
      echo "Codex update selector detected, selected 'Skip' at t=$elapsed"
      sleep 2
      elapsed=$((elapsed + 2))
      continue
    fi
    # "Hooks need review" dialog: cursor defaults to "1. Review hooks"; move Down to
    # "2. Trust all and continue" then confirm. Checked before the trust dialog because the
    # hooks dialog text also contains the word "continue".
    if [ "$hooks_handled" = false ] && [ "${_ps_hooks[1]}" -eq 0 ]; then
      $TMUX_TEST send-keys -t "$E2E_SESSION" Down
      sleep 1
      $TMUX_TEST send-keys -t "$E2E_SESSION" C-m
      hooks_handled=true
      echo "Codex hooks-review dialog detected, selected 'Trust all and continue' at t=$elapsed"
      sleep 2
      elapsed=$((elapsed + 2))
      continue
    fi
    # In both folder trust dialogs, the first option confirms trust.
    if [ "$trust_handled" = false ] && [ "$trust_visible" = true ]; then
      $TMUX_TEST send-keys -t "$E2E_SESSION" C-m
      trust_handled=true
      echo "Codex trust dialog detected and confirmed at t=$elapsed"
      sleep 2
      elapsed=$((elapsed + 2))
      continue
    fi
    # Codex is "ready" only after all startup dialogs (update -> trust -> hooks) have rendered AND been
    # handled or confirmed absent. The idle API reports True whenever the pane title is the default
    # (non-spinner) string — which is ALSO true while a dialog is displayed and during the brief gap
    # between the trust dialog dismissing and the hooks dialog appearing. So a single idle==True check
    # can preempt a not-yet-rendered dialog (the warmup inject then hits the dialog screen -> HTTP 500).
    # Guard: require a nonempty viewport with no visible dialog and idle==True for several consecutive
    # checks so any pending dialog has time to render and be handled first.
    local dialog_visible=false
    if [ "$trust_visible" = true ] || [ "${_ps_hooks[1]}" -eq 0 ] || { [ "${_ps_update_now[1]}" -eq 0 ] && [ "${_ps_update_skip[1]}" -eq 0 ]; }; then
      dialog_visible=true
    fi
    if [ "$api_idle" = "True" ] && [ -n "$PANE_CONTENT" ] && [ "$dialog_visible" = false ]; then
      idle_stable=$((idle_stable + 1))
    else
      idle_stable=0
    fi
    if [ $idle_stable -ge 4 ]; then
      echo "Codex idle detected via /session/idle (title: $title) [stable=$idle_stable trust=$trust_handled hooks=$hooks_handled]"
      sleep 5
      break
    fi
    sleep 2
    elapsed=$((elapsed + 2))
  done
  if [ $elapsed -ge 90 ]; then
    pane_log "[start_codex] readiness timeout"
    fail "Codex did not become ready within 90s"
  fi
  pane_log "[start_codex] after idle detection"
  echo "Codex warmup: injecting warmup prompt to register session..."
  local log_before_warmup
  log_before_warmup=$(wc -l < "$LOG_FILE" 2>/dev/null || echo 0)
  inject_prompt "Reply with exactly one word: hello"
  if [ -n "${WORKING_TESTS_DIR:-}" ]; then
    codex_working_warmup "$log_before_warmup"
  else
    elapsed=0
    while [ $elapsed -lt 90 ]; do
      if tail -n +"$((log_before_warmup + 1))" "$LOG_FILE" | grep "Session tracked" > /dev/null 2>&1; then
        echo "Codex warmup: session registered"
        break
      fi
      sleep 2
      elapsed=$((elapsed + 2))
    done
    if [ $elapsed -ge 90 ]; then
      echo "WARN: Codex warmup session registration not detected within 90s"
    fi
    elapsed=0
    while [ $elapsed -lt 180 ]; do
      if tail -n +"$((log_before_warmup + 1))" "$LOG_FILE" | grep "Notification sent.*Stop" > /dev/null 2>&1; then
        echo "Codex warmup: Stop received, warmup complete"
        break
      fi
      sleep 3
      elapsed=$((elapsed + 3))
    done
    if [ $elapsed -ge 180 ]; then
      echo "WARN: Codex warmup Stop not received within 180s (continuing anyway)"
    fi
  fi
  sleep 3
  pane_log "[start_codex] after warmup"
  _CODEX_PHASE_SESSION="$E2E_SESSION"
  if [ "$install_trap" = "true" ]; then
    trap '_codex_phase_cleanup' EXIT
  fi
}

stop_codex() {
  local session_name="${1:-$E2E_SESSION}"
  # Codex has no SessionEnd hook, so we can't wait on a log marker like stop_claude does.
  # Codex supports the /exit slash command — quit gracefully, then kill-session as a backstop.
  if $TMUX_TEST has-session -t "=$session_name" 2>/dev/null; then
    $TMUX_TEST send-keys -t "$session_name" "/exit"
    sleep 1
    $TMUX_TEST send-keys -t "$session_name" Enter
    sleep 3
    $TMUX_TEST kill-session -t "=$session_name" 2>/dev/null || true
  fi
  E2E_PANE=""
}

_codex_phase_cleanup() {
  local rc="${1:-$?}"
  if [ -z "${_CODEX_PHASE_SESSION:-}" ]; then
    if [ "${E2E_ORCHESTRATED:-}" != "1" ]; then
      cleanup_sessions 2>/dev/null || true
    fi
    return $rc
  fi
  if [ $rc -eq 0 ]; then
    stop_codex "$_CODEX_PHASE_SESSION"
  else
    echo "  [cleanup] codex phase exited with rc=$rc, capturing pane and killing session $_CODEX_PHASE_SESSION"
    pane_log "[cleanup] abnormal exit rc=$rc - $_CODEX_PHASE_SESSION"
    $TMUX_TEST kill-session -t "=$_CODEX_PHASE_SESSION" 2>/dev/null || true
    E2E_PANE=""
  fi
  _CODEX_PHASE_SESSION=""
  if [ "${E2E_ORCHESTRATED:-}" != "1" ]; then
    cleanup_sessions 2>/dev/null || true
  fi
  exit $rc
}
