#!/bin/bash
set -euo pipefail
SCRIPT_DIR="$(cd "$(dirname "$0")" && pwd)"
source "${SCRIPT_DIR}/codex_common.sh"

echo ""
echo "--- Header options test (session send --no-header, cron inject header, --skip-tmux) ---"

ensure_infrastructure

start_codex "e2e-codex-13"

# Name the fresh per-phase session so `session send --name e2e-cli` resolves
SESSION_ID=$(curl -s "http://127.0.0.1:$TEST_PORT/session/list" | python3 -c '
import sys, json
pane = sys.argv[1]
d = json.load(sys.stdin)
for s in d.get("sessions", []):
    t = s.get("target", "")
    if t == pane or t.startswith(pane + "@"):
        print(s.get("id", ""))
        sys.exit(0)
print("")
' "$E2E_PANE" 2>/dev/null || echo "")
if [ -n "$SESSION_ID" ]; then
  curl -s "http://127.0.0.1:$TEST_PORT/session/name?session_id=$SESSION_ID&name=e2e-cli" > /dev/null 2>&1 || true
fi

# =============================================
# Test 1: session send --no-header
# =============================================

# 1a: Send WITH header (default) — should have TG notification
LOG_BEFORE_H=$(wc -l < "$LOG_FILE" 2>/dev/null || echo 0)
./tg-cli --config-dir "$TEST_CONFIG_DIR" session send --name e2e-cli --port "$TEST_PORT" --from e2e-test --text "Reply with exactly: header_test_with. Do not run any tools or commands." > /dev/null 2>&1 || true
sleep 2
set +eo pipefail
tail -n +"$((LOG_BEFORE_H + 1))" "$LOG_FILE" | grep -q "Session send notification:"
_ps=("${PIPESTATUS[@]}")
set -eo pipefail
if [ "${_ps[1]}" -eq 0 ]; then
  pass "session send: TG notification sent (with header)"
else
  fail "session send: TG notification missing (with header)"
fi

wait_for_idle

# 1b: Send WITHOUT header (--no-header) — TG notification should still be sent
LOG_BEFORE_NH=$(wc -l < "$LOG_FILE" 2>/dev/null || echo 0)
./tg-cli --config-dir "$TEST_CONFIG_DIR" session send --name e2e-cli --port "$TEST_PORT" --from e2e-test --text "Reply with exactly: header_test_noheader. Do not run any tools or commands." --no-header > /dev/null 2>&1 || true
sleep 2
set +eo pipefail
tail -n +"$((LOG_BEFORE_NH + 1))" "$LOG_FILE" | grep -q "Session send via API:.*header_test_noheader"
_ps=("${PIPESTATUS[@]}")
set -eo pipefail
if [ "${_ps[1]}" -eq 0 ]; then
  pass "session send --no-header: API log recorded"
else
  fail "session send --no-header: API log not found"
fi
set +eo pipefail
tail -n +"$((LOG_BEFORE_NH + 1))" "$LOG_FILE" | grep -q "Session send notification:"
_ps=("${PIPESTATUS[@]}")
set -eo pipefail
if [ "${_ps[1]}" -eq 0 ]; then
  pass "session send --no-header: TG notification still sent"
else
  fail "session send --no-header: TG notification missing"
fi

wait_for_idle

# =============================================
# Test 2: --skip-tmux
# =============================================

# Run install with --skip-tmux and check stdout
INSTALL_OUTPUT=$(echo "" | ./tg-cli --config-dir "$TEST_CONFIG_DIR" install --port "$TEST_PORT" --settings "$TEST_CLAUDE_CONFIG_DIR/settings.json" --skip-tmux --skip-agy 2>&1) || true
echo "  DEBUG: INSTALL_OUTPUT (${#INSTALL_OUTPUT} chars): $INSTALL_OUTPUT"
set +eo pipefail
echo "$INSTALL_OUTPUT" | grep -q "tmux hook registered"
_ps=("${PIPESTATUS[@]}")
set -eo pipefail
if [ "${_ps[1]}" -eq 0 ]; then
  fail "--skip-tmux: tmux hooks were registered despite --skip-tmux"
else
  pass "--skip-tmux: tmux hooks correctly skipped"
fi

# =============================================
# Test 3: cron inject header
# =============================================

# Get the CC session name for inject target
SESSION_NAME="e2e-cli"

# 3a: Add inject job WITH header (default)
LOG_BEFORE_CRON=$(wc -l < "$LOG_FILE" 2>/dev/null || echo 0)
CRON_TOKEN="cron-header-test-$RANDOM"
CRON_ADD_RESP=$(curl -s -X POST "http://127.0.0.1:$TEST_PORT/cron/add" \
  -H "Content-Type: application/json" \
  -d "{\"mode\":\"inject\",\"schedule\":\"1s\",\"prompt\":\"$CRON_TOKEN\",\"agent_name\":\"$SESSION_NAME\"}")
echo "  DEBUG: CRON_ADD_RESP (${#CRON_ADD_RESP} chars): $CRON_ADD_RESP"
CRON_JOB_ID=$(echo "$CRON_ADD_RESP" | jq -r '.id // ""')

if [ -z "$CRON_JOB_ID" ]; then
  fail "cron inject header: failed to add job"
else
  # Poll for cron execution (30s tick + margin)
  CRON_ELAPSED=0
  CRON_FIRED=false
  while [ $CRON_ELAPSED -lt 60 ]; do
    set +eo pipefail
    tail -n +"$((LOG_BEFORE_CRON + 1))" "$LOG_FILE" | grep -q "Cron inject job: injected to"
    _ps=("${PIPESTATUS[@]}")
    set -eo pipefail
    if [ "${_ps[1]}" -eq 0 ]; then
      CRON_FIRED=true
      break
    fi
    sleep 2
    CRON_ELAPSED=$((CRON_ELAPSED + 2))
    echo "  Waiting for cron inject... ${CRON_ELAPSED}s / 60s"
  done

  if [ "$CRON_FIRED" = true ]; then
    pass "cron inject header: job executed"

    # Capture pane to verify header was injected
    PANE_CONTENT=$(curl -s "http://127.0.0.1:$TEST_PORT/capture?target=$(printf '%s' "$E2E_PANE" | jq -sRr @uri)" | jq -r '.content // ""')
    echo "  DEBUG: PANE_CONTENT (${#PANE_CONTENT} chars): $PANE_CONTENT"
    set +eo pipefail
    echo "$PANE_CONTENT" | grep -q "Cron:"
    _ps=("${PIPESTATUS[@]}")
    set -eo pipefail
    if [ "${_ps[1]}" -eq 0 ]; then
      pass "cron inject header: ⏰ Cron header found in pane"
    else
      fail "cron inject header: ⏰ Cron header NOT found in pane"
    fi
  else
    fail "cron inject header: job did not execute within 60s"
  fi

  # Cleanup
  curl -s -X POST "http://127.0.0.1:$TEST_PORT/cron/remove" \
    -H "Content-Type: application/json" \
    -d "{\"id\":\"$CRON_JOB_ID\"}" > /dev/null 2>&1
fi

wait_for_idle
pane_log "[header_options] AFTER all tests"
