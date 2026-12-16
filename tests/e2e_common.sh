#!/bin/bash

# Guard against double-sourcing
[ -n "${_E2E_COMMON_LOADED:-}" ] && return 0
_E2E_COMMON_LOADED=1

# Unset CC-injected env vars to prevent inheritance by E2E tmux server
unset CLAUDE_CODE_CHILD_SESSION CLAUDE_CODE_SESSION_ID CLAUDECODE
unset CLAUDE_CODE_ENTRYPOINT CLAUDE_CODE_EXECPATH
unset CLAUDE_CODE_DISABLE_ADAPTIVE_THINKING CLAUDE_CODE_DISABLE_LEGACY_MODEL_REMAP
unset CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC CLAUDE_CODE_ENABLE_EXPERIMENTAL_ADVISOR_TOOL
unset CLAUDE_EFFORT CLAUDE_PLUGIN_DATA
unset AI_AGENT CODEX_COMPANION_SESSION_ID
unset GIT_EDITOR COREPACK_ENABLE_AUTO_PIN

# Per-run isolation via run ID (PID of top-level process, inherited by subprocesses)
E2E_RUN_ID="${E2E_RUN_ID:-$$}"
export E2E_RUN_ID
TMUX_SERVER_NAME="${TMUX_SERVER_NAME:-tg-cli-test-${E2E_RUN_ID}}"
export TMUX_SERVER_NAME
BOT_SESSION="${BOT_SESSION:-tg-cli-e2e-bot-${E2E_RUN_ID}}"
export BOT_SESSION
E2E_SESSION="${E2E_SESSION:-tg-cli-e2e-${E2E_RUN_ID}}"
export E2E_SESSION
export TMUX_TEST="tmux -u -L $TMUX_SERVER_NAME -f /dev/null"

# Canonical toolNotifyList: ALL knownTools (cmd/helpers/version.go) + AskUserQuestion + "Other".
# Single source of truth so every config write uses the same full list (a text -> tool -> text turn
# never trips the V3 ordering check because every tool is a valid separator). Sourcing scripts
# (e.g. cc/phase26) call this to restore the full list instead of duplicating the literal.
tool_notify_list_json() {
  echo '["Edit","Write","Bash","Read","Glob","Grep","Agent","WebFetch","WebSearch","MCP","Skill","TaskCreate","TaskUpdate","TaskGet","TaskList","TaskStop","TaskOutput","NotebookEdit","EnterPlanMode","ExitPlanMode","EnterWorktree","ExitWorktree","AskUserQuestion","Other"]'
}
# Never share a live session or a binary with another invocation.
umask 077
TEST_CONFIG_DIR="${TEST_CONFIG_DIR:-$(mktemp -d /tmp/tg-cli-e2e.XXXXXXXX)}"
export TEST_CONFIG_DIR
_E2E_SHARED_CONFIG="$HOME/.tg-cli-test"
_E2E_SESSION_TOOL="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd -P)/e2e_session.py"

e2e_validate_config_dir() {
  case "$TEST_CONFIG_DIR" in
    /tmp/?*) ;;
    *) echo "E2E config directory must be under /tmp" >&2; return 1 ;;
  esac
  if [ "$(realpath -m -- "$TEST_CONFIG_DIR")" != "$TEST_CONFIG_DIR" ]; then
    echo "E2E config directory must use an absolute path without symlinks: $TEST_CONFIG_DIR" >&2
    return 1
  fi
}

e2e_validate_config_dir || return 1
mkdir -p "$TEST_CONFIG_DIR"
[[ ! -L "$_E2E_SHARED_CONFIG" ]] || return 1
for path in "$_E2E_SHARED_CONFIG/credentials.json" "$TEST_CONFIG_DIR/credentials.json"; do
  [[ ! -L "$path" && ( ! -e "$path" || -f "$path" ) ]] || return 1
done
if [ ! -f "$TEST_CONFIG_DIR/credentials.json" ] && [ -f "$_E2E_SHARED_CONFIG/credentials.json" ]; then
  jq '{botToken,pairingAllow,apiToken,api_id,api_hash} | with_entries(select(.value!=null))' \
    "$_E2E_SHARED_CONFIG/credentials.json" > "$TEST_CONFIG_DIR/credentials.json" || return 1
fi
TEST_CLAUDE_CONFIG_DIR="${TEST_CLAUDE_CONFIG_DIR:-$TEST_CONFIG_DIR/claude-config}"
export TEST_CLAUDE_CONFIG_DIR
TEST_SETTINGS="$TEST_CLAUDE_CONFIG_DIR/settings.json"
export TEST_SETTINGS
TEST_PORT="${TEST_PORT:-$(python3 -c "import socket; s=socket.socket(); s.bind(('127.0.0.1',0)); print(s.getsockname()[1]); s.close()")}"
export TEST_PORT
LOG_FILE="$TEST_CONFIG_DIR/bot.log"
export LOG_FILE
TYPING_LOG_FILE="$TEST_CONFIG_DIR/typing.log"
export TYPING_LOG_FILE
CREDENTIALS="$TEST_CONFIG_DIR/credentials.json"
export CREDENTIALS
CC_WORKDIR="$TEST_CONFIG_DIR/cwd"
mkdir -p "$CC_WORKDIR"
export CC_WORKDIR
# --- pi backend isolation (t11) ---
# The test CLI uses this profile at runtime. e2e_install mounts it at the native installation path.
export PI_CODING_AGENT_DIR="${PI_CODING_AGENT_DIR:-$TEST_CONFIG_DIR/pi-agent}"
# pi provider/model for the E2E: openai-completions via the NewAPI proxy (streams token-by-token, unlike
# CC's anthropic-messages dump-at-Stop). The proxy TOKEN is env-var only (NEWAPI_E2E_KEY), never hardcoded
# and never committed — same convention as the CC ANTHROPIC_AUTH_TOKEN. Base URL / model / provider are not
# secret, so they carry safe defaults.
export PI_E2E_PROVIDER="${PI_E2E_PROVIDER:-newapi}"
export PI_E2E_MODEL="${PI_E2E_MODEL:-deepseek-v4-flash-free}"
export PI_E2E_BASE_URL="${PI_E2E_BASE_URL:-https://newapi.seraphli.eu.cc/v1}"
# One common wait budget for all backends, sized for the slowest (codex). Formerly split by E2E_BACKEND;
# flattened per boss ruling 2026-07-31 so a range run gives codex the same 180 the all-phases branch already did.
TIMEOUT=180

# Keep the original RPC result and use the synchronous readback for message assertions.
e2e_tg_receipts_since() {
  local offset="$1"
  awk -v offset="$offset" 'NR > offset && sub(/^\[[^]]+\] \[PID=[0-9]+\] \[DEBUG\] TG API: /, "")' "$LOG_FILE" |
    jq -c 'select(.control != true and .simulated != true)
      | if .ok and (.method | test("^(send(Message|RichMessage|Document|Photo|Audio|Voice)|editMessage.*)$"))
        then .rpc_result=.result | .result=.readback else . end'
}

# The loopback endpoint accepts a limited set of operations in this run-specific forum topics.
e2e_telegram() {
  local method="$1"
  shift
  local response data status delay remaining deadline=$((SECONDS + TIMEOUT))
  while (( (remaining = deadline - SECONDS) > 0 )); do
    response="$(curl -q -sS --noproxy '*' --max-time "$remaining" -w '\n%{http_code}' \
      "http://127.0.0.1:$TEST_PORT/test/telegram?method=$method" "$@")" || return 1
    data="${response%$'\n'*}"
    status="${response##*$'\n'}"
    if [[ "$status" == 2[0-9][0-9] ]] && jq -e '.ok == true' >/dev/null <<< "$data"; then
      printf '%s\n' "$data"
      return 0
    fi
    if [[ "$status" != 2[0-9][0-9] ]] ||
       ! delay="$(jq -er 'select(.error=="FLOOD_WAIT") | .retry_after | numbers | select(. > 0 and . == floor)' <<< "$data")"; then
      echo "Telegram $method failed (local HTTP $status, $(jq -r '.error // "unknown"' <<< "$data"))" >&2
      return 1
    fi
    if (( delay >= deadline - SECONDS )); then
      break
    fi
    sleep "$delay"
  done
  echo "Telegram $method exceeded the ${TIMEOUT}s retry budget" >&2
  return 1
}

# Results tracking via shared file
E2E_RESULTS_FILE="${E2E_RESULTS_FILE:-/tmp/tg-cli-e2e-results-$$.txt}"
export E2E_RESULTS_FILE

pass() { echo "PASS|$1" >> "$E2E_RESULTS_FILE"; echo "  PASS: $1"; }
fail() { echo "FAIL|$1" >> "$E2E_RESULTS_FILE"; echo "  FAIL: $1"; exit 1; }
record_fail() { echo "FAIL|$1" >> "$E2E_RESULTS_FILE"; echo "  FAIL: $1"; }
pass_opt() { echo "OPT_PASS|$1" >> "$E2E_RESULTS_FILE"; echo "  OPT_PASS: $1"; }
warn() { echo "WARN|$1" >> "$E2E_RESULTS_FILE"; echo "  WARN: $1"; }
# Global error-exit logging
set -E

_e2e_last_error=""

_e2e_on_error() {
  local rc="$1"
  local line="$2"
  local cmd="$3"
  local pipestatus="$4"
  _e2e_last_error="rc=$rc line=$line cmd=$cmd pipestatus=$pipestatus"
  echo "ERROR|$_e2e_last_error" >> "$E2E_RESULTS_FILE"
}

_e2e_on_exit() {
  local rc="$?"
  if [ "$rc" -ne 0 ]; then
    echo "EXIT|rc=$rc last_error=${_e2e_last_error:-none}" >> "$E2E_RESULTS_FILE"
    echo "  EXIT: rc=$rc last_error=${_e2e_last_error:-none}"
  fi
}

trap '_e2e_on_error $? "$LINENO" "$BASH_COMMAND" "${PIPESTATUS[*]}"' ERR
trap '_e2e_on_exit' EXIT

# Log pane capture to bot log file via /capture API
# Usage: pane_log "label"
pane_log() {
  local label="$1"
  local target="${2:-${E2E_PANE:-}}"
  if [ -z "$target" ]; then
    echo "  === PANE: $label === (no pane)"
    return
  fi
  local pane_id="${target%@*}"
  local capture
  capture=$($TMUX_TEST capture-pane -t "$pane_id" -p -S - 2>/dev/null || echo "(capture failed)")
  echo "  === PANE: $label ==="
  echo "$capture"
  echo "  === END PANE ==="
}

# Reconstruct the final TG message content from bot-log Stream send/edit lines.
# Streaming logs each TG message (continuation chunk) multiple times as it grows: a 'Stream send'
# then one or more 'Stream edit ... full_text:'. Only the LAST continuation chunk of a turn is logged
# 'final=true'; earlier chunks finalize as 'final=false'. To reconstruct what TG actually shows we must,
# per chunk (msg_id), keep the LATEST full_text — NOT filter on final=true (that would drop every
# non-last chunk's grown content). Chunks are emitted in order, so concatenate them in first-seen order.
# Usage: reconstruct_tg_full_text "$NEW_LOGS" > out.html
reconstruct_tg_full_text() {
  printf '%s\n' "$1" | awk '
    /Stream (send|edit):.*full_text:/ {
      msg=""
      for (i = 1; i <= NF; i++) if ($i ~ /^msg_id=/) { msg=$i; break }
      if (!(msg in seen)) { order[++n]=msg; seen[msg]=1 }
      body[msg]=""
      sub(/.*full_text:/, "")
      if ($0 != "") body[msg]=$0 "\n"
      cur=msg
      next
    }
    cur != "" && /^\[[0-9]{4}-/ { cur=""; next }
    cur != "" { body[cur]=body[cur] $0 "\n" }
    END { for (i = 1; i <= n; i++) printf "%s", body[order[i]] }
  '
}

# Shared comparison methodology for streaming-alignment assertions (v43/v44/v45): compares an
# intermediate render against the SAME message's own FINAL render, so no markdown/HTML rendering
# needs to be reimplemented in bash — a literal/marker-substring compare fails on correctly-rendered
# rich HTML (e.g. a "Here is a nested list:" intermediate vs its finalized "<p>Here is a nested
# list:</p><ul>..." final has no literal/prefix relationship at the markup level).
#
# body(full_text) — reads full_text (one render's reconstructed multi-line text, collected the SAME
# way reconstruct_tg_full_text collects per-chunk continuation lines above) from stdin, writes to
# stdout everything AFTER the header's closing "</details>" marker. A render with no "</details>"
# marker (a plain streamed reply has no collapsible header) is returned unchanged.
body() {
  python3 -c '
import sys
t = sys.stdin.read()
i = t.find("</details>")
sys.stdout.write(t[i + len("</details>"):] if i != -1 else t)
'
}

# visible(x) — reads x from stdin, writes to stdout: HTML tags stripped, HTML entities decoded, and
# ALL whitespace removed. Used to compare rendered content independently of markup/whitespace noise.
visible() {
  python3 -c '
import sys, re, html
t = sys.stdin.read()
t = re.sub(r"<[^>]*>", "", t)
t = html.unescape(t)
sys.stdout.write(re.sub(r"\s+", "", t))
'
}

# allowed_cuts(final_body) — reads final_body (a FINAL render, already passed through body()) from
# stdin, writes to stdout every character offset right after a closing tag that brings the HTML
# tag-depth back to 0 (void tags br/hr/img are ignored — they never open a nesting level), one per
# line, plus len(final_body) as the last line. A final_body with no block-level tag at all (e.g. a
# single paragraph with no "\n\n") yields exactly one cut: the whole body.
allowed_cuts() {
  python3 -c '
import sys, re
t = sys.stdin.read()
void = {"br", "hr", "img"}
depth = 0
cuts = []
for m in re.finditer(r"<(/?)([a-zA-Z0-9]+)[^>]*>", t):
    closing = m.group(1) == "/"
    name = m.group(2).lower()
    if name in void:
        continue
    if closing:
        depth -= 1
        if depth == 0:
            cuts.append(m.end())
    else:
        depth += 1
cuts.append(len(t))
sys.stdout.write("\n".join(str(c) for c in cuts))
'
}

inject_prompt() {
  local text="$1"
  local image="${2:-}"
  local target="${3:-$E2E_PANE}"
  local api_url="http://127.0.0.1:$TEST_PORT/inject/message"
  local payload
  if [ -n "$image" ]; then
    payload=$(jq -n --arg t "$target" --arg txt "$text" --arg img "$image" \
      '{target: $t, text: $txt, imagePath: $img}')
  else
    payload=$(jq -n --arg t "$target" --arg txt "$text" \
      '{target: $t, text: $txt}')
  fi
  echo "  API call: POST $api_url target=$target text=${text:0:80}..."
  local resp
  resp=$(curl -s -w "\n%{http_code}" -X POST \
    -H "Content-Type: application/json" \
    -d "$payload" \
    "$api_url")
  local code
  code=$(echo "$resp" | tail -1)
  if [ "$code" != "200" ]; then
    echo "  WARNING: inject/message API returned $code"
    pane_log "[inject_prompt] failed ($code) target=$target"
    return 1
  fi
  return 0
}

wait_for_bot_ready() {
  local timeout=${1:-$TIMEOUT}
  local elapsed=0 reason
  while [ $elapsed -lt $timeout ]; do
    if [[ "$($TMUX_TEST list-panes -t "=$BOT_SESSION:" -F '#{pane_dead}' 2>/dev/null)" != 0 ]]; then
      reason=$(grep -Eo 'Telegram bot (status|login|identity) failed(: (ACCESS_TOKEN_EXPIRED|ACCESS_TOKEN_INVALID|API_ID_INVALID|API_ID_PUBLISHED_FLOOD|FLOOD_WAIT|AUTH_KEY_UNREGISTERED|SESSION_REVOKED)( \(wait=[1-9][0-9]*s\))?)?' "$LOG_FILE" 2>/dev/null | tail -1) || true
      echo "Bot exited before ready: ${reason:-startup failed}" >&2
      return 1
    fi
    if curl -sf --max-time 1 -o /dev/null "http://127.0.0.1:$TEST_PORT/health" 2>/dev/null; then
      echo "  bot ready after ${elapsed}s (port $TEST_PORT responding)"
      return 0
    fi
    sleep 1
    elapsed=$((elapsed + 1))
  done
  echo "WARN: wait_for_bot_ready timed out after ${timeout}s"
  # Boss directive: a non-starting bot MUST be diagnosable post-hoc. Capture the bot launch command,
  # a live startup probe, the bot tmux pane, and the current bot.log into a per-run file BEFORE the
  # next phase truncates the shared bot.log; also echo the pane so it lands in the tee'd run log.
  local ts diag
  ts=$(date +%Y%m%d-%H%M%S)
  diag="$TEST_CONFIG_DIR/bot-startup-fail-${ts}.log"
  {
    echo "=== wait_for_bot_ready TIMEOUT (${timeout}s) at $ts ==="
    echo "--- last bot launch command ---"
    echo "${_LAST_BOT_LAUNCH_CMD:-<unknown>}"
    echo "--- startup probe: curl http://127.0.0.1:$TEST_PORT/health ---"
    curl -sS -m 5 "http://127.0.0.1:$TEST_PORT/health" 2>&1 || echo "(probe failed: rc=$?)"
    echo ""
    echo "--- bot tmux pane ($BOT_SESSION) ---"
    $TMUX_TEST capture-pane -t "$BOT_SESSION" -p -S - 2>&1 || echo "(pane capture failed)"
    echo ""
    echo "--- bot.log ($LOG_FILE) ---"
    cat "$LOG_FILE" 2>&1 || echo "(no bot.log)"
  } > "$diag" 2>&1
  echo "  Bot startup diagnostics saved to: $diag"
  echo "  === BOT STARTUP FAIL PANE ($BOT_SESSION) ==="
  $TMUX_TEST capture-pane -t "$BOT_SESSION" -p -S - 2>/dev/null || echo "  (pane capture failed)"
  echo "  === END BOT STARTUP FAIL PANE ==="
  return 1
}

# check_session_idle — diagnose a session's busy/idle/unknown state via the idle API.
# Echoes one of: idle | busy | unknown. $1 = tmux target (pane_id@socket_path; empty = aggregate query).
# Parses the tg-cli /session/idle top-level .idle field (True->idle, False->busy, curl-fail/other->
# unknown) — the same shape the wait_for_idle poll and codex_api_idle (codex_common.sh) use. --max-time
# caps a stalled (accepted-but-silent) connection so it can't block forever.
check_session_idle() {
  local target="$1"
  local url="http://127.0.0.1:$TEST_PORT/session/idle"
  if [ -n "$target" ]; then
    local enc
    enc=$(printf '%s' "$target" | python3 -c "import sys,urllib.parse; print(urllib.parse.quote(sys.stdin.read()))")
    url="${url}?target=${enc}"
  fi
  local resp
  resp=$(curl -sf --max-time 5 "$url" 2>/dev/null) || { echo "unknown"; return; }
  local val
  val=$(printf '%s' "$resp" | python3 -c "import sys,json; print(json.load(sys.stdin).get('idle',''))" 2>/dev/null) || { echo "unknown"; return; }
  case "$val" in
    True)  echo "idle" ;;
    False) echo "busy" ;;
    *)     echo "unknown" ;;
  esac
}

# wait_for_idle — wait for a session to go idle, with a CA-style busy-extend so genuinely-slow models
# (e.g. grok-4.5) don't trip a hard timeout while the LLM is still computing. Polls /session/idle every
# 1s for a `timeout` window; on window-timeout it diagnoses via check_session_idle:
#   busy    -> extend by another window, up to max_retries=3 additional rounds (budget ~timeout*4)
#   idle    -> condition met (return 0). For wait_for_idle the wait condition IS idle, so an idle
#              diagnosis is SUCCESS, not a functional failure (differs from CA wait_for_event on purpose,
#              where idle-at-timeout means "pattern never emitted"). No double-poll: the inner loop
#              already hits the idle API, so check_session_idle runs once after the window (Occam).
#   unknown -> API unavailable: fail (original timeout behavior).
# TIMEOUT constants (60 CC / 180 codex) are UNCHANGED; the busy-extend handles slowness automatically.
# All curls use --max-time 5 so a stalled connection can't make the budget a lie — approximate budget =
# timeout*windows plus bounded overhead (the 5s settle sleep, and up to --max-time per stalled poll).
wait_for_idle() {
  # Leading settle: an inject confirms (HTTP 200) ~1s before the TUI busy state
  # propagates, so a first idle-poll fired immediately can read STALE idle and
  # return early — the next inject then lands mid-turn, is queued, and the 5s
  # MD-final routing window co-expires with the settle sleep so the UPS grep runs
  # before submit (full7 phase19 image-only killer: 200 @10:38:10, UPS @10:38:11,
  # first poll saw idle -> early return). Sleeping 5s before the first poll lets
  # busy propagate, so we wait for the real turn end. Covers every callsite incl.
  # the codex phase14 twin (phase14:21/50/81 call this same helper).
  sleep 5
  local timeout=${1:-$TIMEOUT}
  local target=${2:-}
  local url="http://127.0.0.1:$TEST_PORT/session/idle"
  if [ -n "$target" ]; then
    local encoded_target
    encoded_target=$(printf '%s' "$target" | python3 -c "import sys,urllib.parse; print(urllib.parse.quote(sys.stdin.read()))")
    url="${url}?target=${encoded_target}"
  fi
  local max_retries=3
  local retry=0
  while true; do
    local elapsed=0
    while [ $elapsed -lt $timeout ]; do
      local idle
      idle=$(curl -sf --max-time 5 "$url" 2>/dev/null \
        | python3 -c "import sys,json; print(json.load(sys.stdin).get('idle',False))" 2>/dev/null) || true
      if [ "$idle" = "True" ]; then
        sleep 5
        return 0
      fi
      sleep 1
      elapsed=$((elapsed + 1))
    done
    # Inner window timed out — diagnose busy vs idle vs unknown.
    local diagnosis
    diagnosis=$(check_session_idle "$target")
    if [ "$diagnosis" = "busy" ] && [ $retry -lt $max_retries ]; then
      retry=$((retry + 1))
      echo "  BUSY: LLM still processing, extending wait (round ${retry}/${max_retries}, +${timeout}s)..."
      continue
    fi
    if [ "$diagnosis" = "idle" ]; then
      # Session went idle right at the window boundary — condition met.
      sleep 5
      return 0
    fi
    break   # unknown, or busy retries exhausted
  done
  local total=$(( timeout * (retry + 1) ))
  local debug_resp debug_target
  debug_resp=$(curl -sf --max-time 5 "$url" 2>/dev/null || echo '{"error":"curl failed"}')
  debug_target="${target:-${E2E_PANE:-}}"
  pane_log "wait_for_idle TIMEOUT after ~${total}s (${retry}/${max_retries} busy-extends, idle_resp: $debug_resp)" "$debug_target"
  fail "wait_for_idle timed out after ~${total}s (${retry}/${max_retries} busy-extends) on target=${debug_target:-<none>} (idle_resp: $debug_resp)"
}

# wait_for_pane_content — poll the pane for a text pattern. NOTE: its `return 1` on timeout IS fatal to
# callers under `set -euo pipefail` when called unguarded (e.g. phase10_escape.sh:88, no `|| true`), so
# it is NOT "non-fatal". It is intentionally left WITHOUT the busy-extend anyway: its callers invoke it
# AFTER wait_for_idle (model slowness already absorbed) and it waits for pane-content PROPAGATION (a
# sub-second TUI render), not LLM computation — so it does not hit its timeout in practice, and the
# busy-extend (an LLM-slowness tool) is the wrong instrument here.
wait_for_pane_content() {
  local pattern="$1"
  local timeout=${2:-$TIMEOUT}
  local target=${3:-$E2E_PANE}
  local encoded_target
  encoded_target=$(printf '%s' "$target" | python3 -c "import sys,urllib.parse; print(urllib.parse.quote(sys.stdin.read()))")
  local elapsed=0
  while [ $elapsed -lt $timeout ]; do
    local content
    content=$(curl -sf "http://127.0.0.1:$TEST_PORT/capture?target=${encoded_target}" 2>/dev/null) || true
    set +eo pipefail
    echo "$content" | grep -q "$pattern" 2>/dev/null
    _ps=("${PIPESTATUS[@]}")
    set -eo pipefail
    if [ "${_ps[1]}" -eq 0 ]; then
      return 0
    fi
    sleep 2
    elapsed=$((elapsed + 2))
  done
  echo "WARN: wait_for_pane_content('$pattern') timed out after ${timeout}s"
  return 1
}

# validate_phase_log: after a CC phase completes, validate that phase's bot-log slice for
#   V1 - hook raw-payload completeness (every "Raw hook payload [E]:" has a JSON body; MessageDisplay too)
#   V2 - TG message content completeness (stream full_text non-empty; no truncated "Notification sent" body)
#   V3 - message ordering (no two consecutive DISTINCT Message-type sends without a separator send between)
# CC-scoped: skips phases with no CC streaming markers (codex/common phases unaffected). Failures call fail.
# Usage: validate_phase_log <label> <log_before_phase>
validate_phase_log() {
  local label="$1"
  local log_before="$2"
  local pane_target="${3:-${E2E_PANE:-}}"
  local slice
  slice=$(tail -n +"$((log_before + 1))" "$LOG_FILE" 2>/dev/null || true)
  # CC-scoped: only validate phases that produced CC streaming output. Use a here-string, NOT
  # `printf '%s\n' "$slice" | grep -q ...`: under `set -o pipefail`, grep -q closing the pipe on its first
  # match makes printf exit SIGPIPE(141), so the pipeline reads as failure and the check would WRONGLY skip
  # large phases (e.g. streaming) where the marker appears early. (Project lesson 2026-02-14.)
  if ! grep -q -e "Stream send:" -e "MessageDisplay delta:" <<< "$slice"; then
    return 0
  fi

  # --- V1: hook raw-payload completeness ---
  local bad_raw
  bad_raw=$(printf '%s\n' "$slice" | grep -E 'Raw hook payload \[[^]]+\]:' | grep -vE 'Raw hook payload \[[^]]+\]: *\{' || true)
  if [ -n "$bad_raw" ]; then
    echo "  [validate_phase_log:$label] V1 FAIL — raw-payload line(s) without a JSON body:"
    printf '%s\n' "$bad_raw" | head -5
    pane_log "[$label] V1 FAIL pane" "$pane_target"
    fail "[$label] V1 raw-payload completeness: empty/missing raw payload"
  fi
  if grep -q "MessageDisplay delta:" <<< "$slice"; then
    if ! grep -q 'Raw hook payload \[MessageDisplay\]:' <<< "$slice"; then
      pane_log "[$label] V1 FAIL pane" "$pane_target"
      fail "[$label] V1 raw-payload completeness: MessageDisplay deltas present but no 'Raw hook payload [MessageDisplay]' line (bot must run with --debug)"
    fi
  fi

  # --- V2: TG message content completeness (no truncation) ---
  if grep -q "Stream send:" <<< "$slice"; then
    local recon
    recon=$(reconstruct_tg_full_text "$slice")
    if [ -z "$(printf '%s' "$recon" | tr -d '[:space:]')" ]; then
      pane_log "[$label] V2 FAIL pane" "$pane_target"
      fail "[$label] V2 content completeness: Stream send lines present but reconstructed full_text is empty"
    fi
  fi
  # No "Notification sent" line shows the old truncation signature (large body_len but a ~200-rune+'...' body).
  # Conservative threshold (body_len>220 && on-line body<=210 chars && ends with '...') to avoid false positives.
  local trunc
  trunc=$(printf '%s\n' "$slice" | awk '
    /^\[[0-9]{4}-/ && /Notification sent .*body_len=[0-9]+ body=/ {
      if (match($0, /body_len=[0-9]+/)) {
        blen = substr($0, RSTART + 9, RLENGTH - 9) + 0
        idx = index($0, " body=")
        body = substr($0, idx + 6)
        if (blen > 220 && length(body) <= 210 && body ~ /\.\.\.$/) print
      }
    }' || true)
  if [ -n "$trunc" ]; then
    echo "  [validate_phase_log:$label] V2 FAIL — truncated 'Notification sent' line(s):"
    printf '%s\n' "$trunc" | head -5
    pane_log "[$label] V2 FAIL pane" "$pane_target"
    fail "[$label] V2 content completeness: truncated Notification sent body"
  fi

  # --- V3: message ordering (Problem-1 regression guard) ---
  # The Problem-1 bug is WITHIN one assistant turn (the CompactTools cycle is per-turn, reset at Stop):
  # a merged tool leaves two text bubbles adjacent with no tool between. So flag two distinct CC
  # message_id= "Stream send:" lines ONLY when they share the SAME turn_id with no separator between.
  # A turn_id change is a new user turn = a legitimate boundary (cross-turn text replies are normal).
  # Pagination chunks share message_id= -> counted once. Separator = a tool/interactive TG SEND, or an AskUserQuestion answer (responded) landing mid-turn.
  # f20 exemption (boss ruling): when the intervening tool's notification was DELIBERATELY disabled by
  # config, the missing separator is EXPECTED. A test phase that drops a tool from toolNotifyList (e.g.
  # phase13's ptu-flush sub-test) makes the bot log "ToolUse: notification disabled for tool=<T>" and emit
  # NO ToolUse separator, so a text->tool->text turn legitimately shows two adjacent same-turn sends. Scope
  # the evidence per turn: track the current turn_id from any turn-tagged line (MessageDisplay delta and
  # Stream send both carry turn_id=); a "notification disabled" line marks that turn. The disabled line can
  # precede the pair's first send (PreToolUse processed while the first delta was in flight), so keying on
  # the turn (not on position between the two sends) is required. A flagged pair whose turn is marked is
  # EXEMPTED with a visible NOTE (no silent pass). Production keeps every tool in toolNotifyList, so the
  # disabled line never appears and V3 stays fully sensitive.
  local v3raw v3notes v3viol
  v3raw=$(printf '%s\n' "$slice" | awk '
    !/^\[[0-9]{4}-/ { next }   # only real log lines (skip multi-line full_text content)
    { if (match($0, /turn_id=[^ ]+/)) curtid = substr($0, RSTART, RLENGTH) }   # current turn from any turn-tagged line
    /ToolUse: notification disabled for tool=/ { if (curtid != "") td[curtid] = 1; next }   # f20: mark this turn tool-notify-disabled
    /Raw hook payload \[agent_retry\]:/ {   # Item 7 signal: pi auto-retried THIS turn after a RETRYABLE provider error. This ONE line is turn-scoped ("turn_id":"tN") AND error-specific (agent_retry is POSTed by the pi extension ONLY on a retryable error — never for a queued continuation or overflow-compaction re-run), so it alone authorises the exemption; the old leg (b) transcript stopReason=error cross-check is gone (Occam — the signal already carries that fact).
      if (match($0, /"turn_id":"[^"]+"/)) {
        atk = substr($0, RSTART, RLENGTH); sub(/^"turn_id":"/, "", atk); sub(/"$/, "", atk)
        retry["turn_id=" atk] = 1
      }
      next
    }
    /compact tool sent|compact tool overflow sent/ { last = "SEP"; next }
    /Notification sent .*: ToolUse / { last = "SEP"; next }
    /AskUserQuestion sent: msg_id=/ { last = "SEP"; next }
    /AskUserQuestion responded: msg_id=/ { last = "SEP"; next }   # cross-turn AskQ: an answered AskQ landing between two same-turn bubbles is a valid separator
    /Permission request sent:/ { last = "SEP"; next }
    /Raw hook payload \[SessionStart\]:/ { last = "SEP"; lasttid = ""; lastmid = ""; next }   # V3 session scoping (boss-approved): a new session (e.g. a /new reset) is a turn boundary. Every /new session restarts at turn_id=t1, so WITHOUT this the validator conflates cross-session t1 pairs (session X t1 msg_id=2 -> SessionStart -> session Y t1 msg_id=1). Resetting the adjacency state here means the first Stream send of the new session is a fresh turn, never flagged against the prior session. The within-session Problem-1 guard stays FULLY sensitive: no SessionStart ever appears between two Stream sends of the SAME session/turn.
    /Stream send: / {
      mid = ""; tid = ""
      if (match($0, /message_id=[^ ]+/)) mid = substr($0, RSTART, RLENGTH)
      if (match($0, /turn_id=[^ ]+/)) tid = substr($0, RSTART, RLENGTH)
      if (mid == lastmid) next   # same logical message (pagination) — not a new Message event
      if (tid != lasttid) { last = "M"; lastmid = mid; lasttid = tid; next }   # new turn = boundary, not a violation
      if (last == "M") {
        if (td[tid])   # f20: tool notification disabled by config in this turn -> adjacency is expected
          print "NOTE: V3 exemption - same-turn consecutive sends accepted, ToolUse notification disabled by config in this turn (" tid "): " lastmid " -> " mid
        else if (retry[tid])   # Item 7 signal held (pi retried this turn after a retryable error) -> exempt directly; the agent_retry line is already error-specific, so no transcript read
          print "NOTE: V3 exemption - pi retry-after-error (network/error-caused re-run, boss-approved): agent_retry in " tid ": " lastmid " -> " mid
        else
          print "consecutive Message sends in same " tid " with no separator: " lastmid " -> " mid
      }
      last = "M"; lastmid = mid
      next
    }' || true)
  v3notes=$(printf '%s\n' "$v3raw" | grep "^NOTE:" || true)
  v3viol=$(printf '%s\n' "$v3raw" | grep "^consecutive " || true)
  # Item 5 (boss ruling — network/error retry ONLY), revisited under Item 7: the exemption keys DIRECTLY on the
  # pi extension's agent_retry signal (parsed in the awk above). agent_retry is emitted ONLY at a same-turn retry
  # after a RETRYABLE provider error (cmd/config/pi-extension.ts), so it is BOTH turn-scoped and error-specific —
  # one mechanism carries the whole fact. The old two-leg conjunction (a: a second agent_start; b: a jq transcript
  # stopReason=error cross-check) is REMOVED (Occam: two mechanisms for the same fact = duplicate state). A flagged
  # same-turn pair WITHOUT an agent_retry line stays a real violation, so a non-error re-run (queued continuation,
  # overflow-compaction — a second agent_start but no agent_retry) is NOT exempted. cc stays fully sensitive: it
  # emits no agent_retry (pi-extension only), so retry[] is never set and the exemption never engages.
  if [ -n "$(printf '%s' "$v3notes" | tr -d '[:space:]')" ]; then
    echo "  [validate_phase_log:$label] V3 exemption(s) applied:"
    printf '%s\n' "$v3notes" | grep -v '^[[:space:]]*$' | head -5
  fi
  if [ -n "$(printf '%s' "$v3viol" | tr -d '[:space:]')" ]; then
    echo "  [validate_phase_log:$label] V3 FAIL — message ordering:"
    printf '%s\n' "$v3viol" | grep -v '^[[:space:]]*$' | head -5
    pane_log "[$label] V3 FAIL pane" "$pane_target"
    fail "[$label] V3 message ordering: $(printf '%s\n' "$v3viol" | grep -v '^[[:space:]]*$' | head -1)"
  fi

  pass "[$label] log validations V1/V2/V3"
}

# validate_phase_inline: run the V1/V2/V3 log validations from WITHIN a phase, while its CC pane is
# still alive, so a FAIL capture shows what CC was doing (run_phase runs after the phase's cleanup has
# already killed the pane -> "(no pane)"). Touches a flag file so run_phase skips its post-phase
# fallback validation (no double count). Call at the end of a CC phase, before it tears down its CC
# session. Uses PHASE_LOG_BEFORE (exported by run_phase) as the phase's starting log offset.
# Usage: validate_phase_inline <pane_target>
validate_phase_inline() {
  local pane_target="${1:-${E2E_PANE:-}}"
  # Ensure CC has gone idle before validating: a still-busy pane means the phase injected/checked with a
  # timing gap and the log may be incomplete. wait_for_idle fails the phase if CC never settles (timing bug).
  if [ -n "$pane_target" ]; then
    wait_for_idle "${TIMEOUT:-180}" "$pane_target"
  fi
  validate_phase_log "$(basename "$0")" "${PHASE_LOG_BEFORE:-0}" "$pane_target"
  touch "$TEST_CONFIG_DIR/.phase-validated" 2>/dev/null || true
}

ensure_credentials() {
  if [ ! -f "$CREDENTIALS" ]; then
    echo "ERROR: $CREDENTIALS not found. Complete pairing first."
    exit 1
  fi
  export DEFAULT_CHAT_ID=$(jq -r '.pairingAllow.defaultChatId // empty' "$CREDENTIALS")
  if [ -z "$DEFAULT_CHAT_ID" ]; then
    echo "ERROR: No defaultChatId in credentials. Complete pairing first."
    exit 1
  fi
  echo "Paired chat ID: $DEFAULT_CHAT_ID"
}

start_bot() {
  # Boss directive: preserve the previous phase's bot.log before truncating, so a prior phase's bot
  # output survives across per-phase (separate-invocation) runs instead of being overwritten.
  if [ -s "$LOG_FILE" ]; then
    local prev_archive
    prev_archive="$TEST_CONFIG_DIR/bot-prev-$(date +%Y%m%d-%H%M%S).log"
    cp "$LOG_FILE" "$prev_archive" 2>/dev/null && echo "  Previous bot.log archived to: $prev_archive"
  fi
  > "$LOG_FILE"
  > "$TYPING_LOG_FILE"
  # Clean stale state from previous runs
  rm -f "$TEST_CONFIG_DIR"/pending/*.json 2>/dev/null || true
  rm -f "$TEST_CONFIG_DIR/inject-queue.json" "$TEST_CONFIG_DIR/merge-buffers.json" "$TEST_CONFIG_DIR/sessions.json" "$TEST_CONFIG_DIR/at-channels.json" 2>/dev/null || true
  rm -rf "$TEST_CONFIG_DIR/mailbox" 2>/dev/null || true
  # Record the launch command so wait_for_bot_ready's failure diagnostics can report it.
  [[ "${E2E_FORUM_CHAT_ID:-}" =~ ^-100[0-9]+$ && "$E2E_RUN_ID" =~ ^[[:alnum:]_-]+$ ]] || fail "Invalid test forum or run ID"
  [[ -f "$CREDENTIALS" && ! -L "$CREDENTIALS" ]] || fail "Missing test credentials"
  python3 "$_E2E_SESSION_TOOL" restore "$TEST_CONFIG_DIR" || fail "Cannot restore dedicated test session"
  printf -v _LAST_BOT_LAUNCH_CMD 'cd %q && exec env E2E_FORUM_CHAT_ID=%q E2E_RUN_ID=%q ./tg-cli --config-dir %q bot --port %q --tmux-server %q --debug 2>&1' \
    "$PWD" "$E2E_FORUM_CHAT_ID" "$E2E_RUN_ID" "$TEST_CONFIG_DIR" "$TEST_PORT" "$TMUX_SERVER_NAME"
  export _LAST_BOT_LAUNCH_CMD
  echo "  Bot launch command: $_LAST_BOT_LAUNCH_CMD"
  $TMUX_TEST new-session -d -s "$BOT_SESSION" "$_LAST_BOT_LAUNCH_CMD" || fail "Cannot launch isolated bot"
  echo "Waiting for bot to start..."
  wait_for_bot_ready || fail "Test bot startup failed"
  python3 "$_E2E_SESSION_TOOL" save "$TEST_CONFIG_DIR" || fail "Cannot save dedicated test session"
}

e2e_validate_install_paths() {
  e2e_validate_config_dir || return 1
  local path
  for path in "$TEST_CLAUDE_CONFIG_DIR" "$TEST_SETTINGS" "$PI_CODING_AGENT_DIR"; do
    if [[ "$path" != "$TEST_CONFIG_DIR/"* || "$(realpath -m -- "$path")" != "$path" ]]; then
      echo "E2E profile path must be inside this run's config directory: $path" >&2
      return 1
    fi
  done
}

# Run the real installer with writable per-run profiles and a read-only host filesystem.
e2e_install() {
  e2e_validate_install_paths || return 1
  local binary gemini_dir path
  binary="$(pwd -P)/tg-cli"
  if [[ ! -x "$binary" || "$(realpath -m -- "$binary")" != "$binary" ]]; then
    echo "E2E install requires the built test binary: $binary" >&2
    return 1
  fi
  if [[ -z "$TMUX_SERVER_NAME" || "$TMUX_SERVER_NAME" = default ]]; then
    echo "E2E install requires a private tmux server" >&2
    return 1
  fi
  gemini_dir="$TEST_CONFIG_DIR/gemini"
  if [ "${E2E_AGY_ISOLATED:-}" = 1 ]; then
    if [[ -z "${AGY_EVIDENCE:-}" || "$TEST_CONFIG_DIR" != "$AGY_EVIDENCE/config" ]]; then
      echo "E2E install requires the current Antigravity evidence directory" >&2
      return 1
    fi
    gemini_dir="$AGY_EVIDENCE/gemini"
  fi
  for path in "$gemini_dir" "$TEST_CONFIG_DIR/codex-home" "$TEST_CONFIG_DIR/pi-home" "$TEST_CONFIG_DIR/xdg"; do
    if [ "$(realpath -m -- "$path")" != "$path" ]; then
      echo "E2E install cannot mount a symlinked profile: $path" >&2
      return 1
    fi
  done
  mkdir -p "$TEST_CLAUDE_CONFIG_DIR" "$TEST_CONFIG_DIR/codex-home" "$gemini_dir/antigravity-cli" \
    "$TEST_CONFIG_DIR/pi-home/agent" "$PI_CODING_AGENT_DIR" "$TEST_CONFIG_DIR/xdg" || return 1
  bwrap --die-with-parent --ro-bind / / --dev /dev \
    --bind "$TEST_CONFIG_DIR" "$TEST_CONFIG_DIR" \
    --bind "$TEST_CLAUDE_CONFIG_DIR" "$HOME/.claude" \
    --bind "$TEST_CONFIG_DIR/codex-home" "$HOME/.codex" \
    --bind "$gemini_dir" "$HOME/.gemini" \
    --bind "$TEST_CONFIG_DIR/pi-home" "$HOME/.pi" \
    --bind "$PI_CODING_AGENT_DIR" "$HOME/.pi/agent" \
    --bind "$TEST_CONFIG_DIR/xdg" "$HOME/.config" \
    --unsetenv CODEX_HOME --unsetenv PI_CODING_AGENT_DIR --unsetenv CLAUDE_CONFIG_DIR \
    --unsetenv TMUX --unsetenv TMUX_PANE \
    "$binary" install "$@" --config-dir "$TEST_CONFIG_DIR" --port "$TEST_PORT" \
    --settings "$TEST_SETTINGS" --tmux-server "$TMUX_SERVER_NAME" --tmux-conf "$TEST_CONFIG_DIR/tmux.conf"
}

setup_hooks() {
  e2e_validate_install_paths || return 1
  # Clean previous test config
  rm -rf "$TEST_CLAUDE_CONFIG_DIR" 2>/dev/null || true
  mkdir -p "$TEST_CLAUDE_CONFIG_DIR"
  # Isolate Codex hooks via CODEX_HOME (must NOT be under /tmp — Codex refuses helper binaries there)
  export CODEX_HOME="$TEST_CONFIG_DIR/codex-home"
  rm -rf "$CODEX_HOME" 2>/dev/null || true
  mkdir -p "$CODEX_HOME"
  cp "$HOME/.codex/auth.json" "$CODEX_HOME/auth.json" 2>/dev/null || true
  # Copy credentials (CLAUDE_CONFIG_DIR maps to ~/.claude)
  cp "$HOME/.claude/.credentials.json" "$TEST_CLAUDE_CONFIG_DIR/.credentials.json" 2>/dev/null || true
  # Write minimal .claude.json (skip onboarding, no MCP leak, trust CWD + CC_WORKDIR)
  local cwd_escaped ccwd_escaped
  cwd_escaped=$(python3 -c "import json; print(json.dumps(\"$(pwd)\"))")
  ccwd_escaped=$(python3 -c "import json; print(json.dumps(\"$CC_WORKDIR\"))")
  cat > "$TEST_CLAUDE_CONFIG_DIR/.claude.json" << EOF
{"hasCompletedOnboarding":true,"hasInitOnboardingBeenShown":true,"numStartups":100,"autoUpdates":false,"projects":{$cwd_escaped:{"hasTrustDialogAccepted":true},$ccwd_escaped:{"hasTrustDialogAccepted":true}}}
EOF
  # Install hooks to user-level settings (CLAUDE_CONFIG_DIR/settings.json)
  TEST_SETTINGS="$TEST_CLAUDE_CONFIG_DIR/settings.json"
  e2e_install --skip-tmux <<< ""
  # Add skipDangerousModePermissionPrompt to settings
  python3 -c "import json;f='$TEST_SETTINGS';d=json.load(open(f));d['skipDangerousModePermissionPrompt']=True;p=d.setdefault('permissions',{});a=p.setdefault('allow',[]);r='Read(//tmp/**)';a.append(r) if r not in a else None;json.dump(d,open(f,'w'),indent=2)"
  # Write test app config
  mkdir -p "$TEST_CONFIG_DIR"
  # Build the claude launch command for bot-launched (session new) CC — e.g. phase23's e2e-integ-agent,
  # which does NOT go through start_claude. Mirror start_claude: BROWSER=none + config dir + provider/model
  # env passthrough + configurable model, so a custom-model run also applies to session-new CC. Values are
  # shell-quoted (printf %q). The auth token and API key are NOT in this string (see cc_launch_cmd): the
  # session-new pane gets them from the test tmux server environment, so config.json never holds them.
  # config.json is written via python3 (env-passed) so shell-escaped values with special chars can't break
  # the JSON.
  local cc_cmd
  cc_cmd="$(cc_launch_cmd --dangerously-skip-permissions)"
  # toolNotifyList = ALL knownTools (cmd/helpers/version.go) + AskUserQuestion + "Other", covering EVERY hook
  # tool category, so every tool use emits a ToolUse notification and every tool that REMAINS available is a
  # valid V3 separator (a text -> tool -> text turn never trips the ordering check). The CC --tools allowlist
  # applied inside cc_launch_cmd is a SEPARATE, narrower mechanism: it restricts which tools the session may
  # call at all (Agent is excluded), independent of this notification classification.
  CC_CMD="$cc_cmd" TOOL_LIST="$(tool_notify_list_json)" python3 -c "import json,os; json.dump({'toolNotifyList':json.loads(os.environ['TOOL_LIST']),'claudeCommand':os.environ['CC_CMD'],'paginationMaxRunes':500}, open('$TEST_CONFIG_DIR/config.json','w'))"
  echo "Hooks installed (isolated config: $TEST_CLAUDE_CONFIG_DIR)."
}

# cc_launch_cmd emits (to stdout, exactly ONE line, nothing else — callers use command substitution) the
# canonical Claude Code launch command used by every CC session the suite starts. perm_flag ($1) is REQUIRED:
# a missing arg fails early under set -u. It forwards seven of the nine provider/model env vars as VAR=value
# prefixes (printf %q quoted so URLs and model names with special chars cannot break or inject into the
# command), preserves the ${ANTHROPIC_MODEL:-sonnet} fallback, and pins --tools to an allowlist that
# STRUCTURALLY removes the Agent tool, so a model cannot spawn a background subagent regardless of the
# prompt. The allowlist literal lives ONLY here. An optional second argument names the model of ONE session
# (a model that does not exist, to end a turn on an API error); it is never read from or exported to the
# environment, so the cc process holds no ANTHROPIC_ variable for it.
# ANTHROPIC_AUTH_TOKEN and ANTHROPIC_API_KEY are deliberately NOT put on the line: the line is typed into a
# pane whose zsh appends it to the shell history, and it is stored as claudeCommand in config.json. CC gets
# the two tokens by inheriting the environment of the test tmux server, which the harness process starts
# (start_bot) after the operator exported them; every pane in that server, including the one the bot creates
# for `session new`, carries them.
cc_launch_cmd() {
  local perm_flag="$1"
  local model="${2:-${ANTHROPIC_MODEL:-sonnet}}"
  local prefix="BROWSER=none DISABLE_AUTOUPDATER=1 CLAUDE_CONFIG_DIR=$TEST_CLAUDE_CONFIG_DIR"
  local _v
  for _v in ANTHROPIC_BASE_URL ANTHROPIC_MODEL ANTHROPIC_DEFAULT_OPUS_MODEL ANTHROPIC_DEFAULT_SONNET_MODEL \
            ANTHROPIC_DEFAULT_HAIKU_MODEL CLAUDE_CODE_SUBAGENT_MODEL CLAUDE_CODE_EFFORT_LEVEL; do
    if [ -n "${!_v:-}" ]; then
      prefix="${prefix} ${_v}=$(printf '%q' "${!_v}")"
    fi
  done
  printf '%s\n' "$prefix claude --model $model $perm_flag --setting-sources user --no-chrome --tools \"Bash,Read,AskUserQuestion,TaskList\""
}

cleanup_sessions() {
  local exit_code=$?
  echo ""
  echo "Cleaning up..."
  $TMUX_TEST kill-session -t "=$E2E_SESSION" 2>/dev/null || true
  sleep 2
  $TMUX_TEST kill-session -t "=$BOT_SESSION" 2>/dev/null || true
  $TMUX_TEST kill-server 2>/dev/null || true
  rm -rf "$TEST_CONFIG_DIR/mtproto"
  rm -f "$CREDENTIALS" "$CREDENTIALS.pre-routes" "$TEST_CONFIG_DIR/codex-home/auth.json" "$TEST_CLAUDE_CONFIG_DIR/.credentials.json"
  if [ $exit_code -eq 0 ]; then
    rm -rf "$TEST_CONFIG_DIR" 2>/dev/null || true
  else
    echo "  Per-run config preserved for debugging: $TEST_CONFIG_DIR"
  fi
  return $exit_code
}

# Build the test binary with diagnostics. Used by BOTH ensure_infrastructure (standalone-phase path)
# and tests/e2e.sh's 3 build sites (orchestrated path), so cwd + binary info is logged at every entry
# point — a wrong cwd (building the master binary instead of the worktree) is then visible post-hoc.
build_test_binary() {
  echo "build_test_binary: cwd=$(pwd)"
  echo "build_test_binary: git toplevel=$(git rev-parse --show-toplevel 2>/dev/null || echo '<not a git repo>')"
  echo "Building binary..."
  local root candidate options=()
  root="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd -P)"
  candidate="$(mktemp -d "$TEST_CONFIG_DIR/candidate.XXXXXXXX")"
  if [[ -n "${E2E_MUTATION_OVERLAY:-}" ]]; then options+=(--mutation "$E2E_MUTATION_OVERLAY"); fi
  python3 "$root/tests/build_overlay.py" "$candidate/tg-cli" "${options[@]}" || exit 1
  sha256sum "$candidate/tg-cli"
  cd "$candidate" || exit 1
  echo "Built binary: $(pwd)/tg-cli"
  ls -l tg-cli 2>/dev/null || echo "  WARN: tg-cli binary not found after build"
  # TC14 (v14): the chromedp table-image dependency must be fully removed. A clean build plus a
  # chromedp-free go.mod/go.sum proves the native rich <table> path replaced the PNG renderer.
  if grep -iq chromedp "$root/go.mod" "$root/go.sum" 2>/dev/null; then
    echo "Build check FAILED: chromedp still present in go.mod/go.sum after migration"
    exit 1
  fi
  echo "Build check: chromedp-free build confirmed (TC14)"
}

ensure_infrastructure() {
  # The heavy bootstrap runs only in a standalone run; an orchestrated run (E2E_ORCHESTRATED=1) already
  # had it done once by e2e.sh. The config baseline below runs UNCONDITIONALLY at the COMMON TAIL.
  if [ "${E2E_ORCHESTRATED:-}" != "1" ]; then
    ensure_credentials
    trap cleanup_sessions EXIT
    build_test_binary
    start_bot
    export LOG_BEFORE=$(wc -l < "$LOG_FILE" 2>/dev/null || echo 0)
    setup_hooks
  fi
  # FIX 2 (r9): bot-notification config baseline. toolNotifyList / toolNotifyCompact / busyIndicator live
  # in the TEST config.json and are read by the bot daemon per hook event (register.go ShouldNotifyTool);
  # a phase that crashes mid-way (e.g. phase26 TC6 before its config-restore) would otherwise leak its
  # mutated whitelist into every LATER phase (the F1->F2/F4 cascade). Re-baselining these 3 fields at the
  # top of every phase removes that at its source. config.json is created only by setup_hooks, so this MUST
  # run at the tail (after bootstrap in a standalone run; immediately in an orchestrated run, where e2e.sh
  # already created config.json). Written ATOMICALLY (temp file + os.replace, the phase13:384-392 template)
  # because the bot daemon reads config.json continuously; load-merge preserves claudeCommand /
  # paginationMaxRunes. A phase that intentionally mutates these fields (phase13/26/31) does so AFTER this
  # baseline, so it is unaffected.
  TOOL_LIST="$(tool_notify_list_json)" python3 -c "
import json, os, tempfile
path = os.path.join('$TEST_CONFIG_DIR', 'config.json')
with open(path) as f:
    cfg = json.load(f)
cfg['toolNotifyCompact'] = False
cfg['toolNotifyList'] = json.loads(os.environ['TOOL_LIST'])
cfg.pop('busyIndicator', None)
d = os.path.dirname(path)
fd, tmp = tempfile.mkstemp(dir=d, prefix='.config.', suffix='.tmp')
with os.fdopen(fd, 'w') as f:
    json.dump(cfg, f)
os.replace(tmp, path)
"
}
