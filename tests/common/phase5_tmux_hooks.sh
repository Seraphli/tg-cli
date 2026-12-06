#!/bin/bash
set -euo pipefail
SCRIPT_DIR="$(cd "$(dirname "$0")" && pwd)"
source "${SCRIPT_DIR}/../e2e_common.sh"

echo ""
echo "--- Tmux hook registration and triggering test ---"

INSTALL_REPORT="$(mktemp -d /tmp/tg-cli-e2e-install.XXXXXXXX)"
echo "  Install evidence: $INSTALL_REPORT"

snapshot_host_install() {
  local path
  for path in \
    "$HOME/.claude/settings.json" "$HOME/.claude/settings.json.backup" \
    "$HOME/.claude/commands/tg-cli/cron.md" "$HOME/.claude/commands/tg-cli/agent.md" \
    "$HOME/.codex/hooks.json" "$HOME/.codex/config.toml" \
    "$HOME/.gemini/config/hooks.json" "$HOME/.gemini/antigravity-cli/hooks.json" \
    "$HOME/.gemini/antigravity-cli/settings.json" "$HOME/.gemini/antigravity-cli/cache/onboarding.json" \
    "$HOME/.pi/agent/extensions/tg-cli.ts" "$HOME/.tmux.conf"; do
    if [ -f "$path" ]; then
      stat -L -c '%n | %y | %a | %s' "$path"
      sha256sum "$path"
    else
      printf '%s | missing\n' "$path"
    fi
  done
}

snapshot_host_install > "$INSTALL_REPORT/host-before.txt"
ensure_infrastructure
pane_log "[tmux_hooks] BEFORE test"

(
TMUX_CONF_TEST="$TEST_CONFIG_DIR/tmux.conf"
HOOK_TEST_SESSION="tg-cli-hook-test-$$"
cleanup_tmux_hooks() {
  $TMUX_TEST set-hook -gu session-created
  $TMUX_TEST set-hook -gu session-closed
  rm -f "$TMUX_CONF_TEST"
}
trap cleanup_tmux_hooks EXIT

# =============================================
# Test 1: tg-cli install registers tmux hooks on test server
# =============================================

if ! e2e_install <<< "" > "$INSTALL_REPORT/tmux-install.log" 2>&1 ||
   grep -Fiq 'Warning:' "$INSTALL_REPORT/tmux-install.log"; then
  fail "tmux hooks: install failed or reported a warning; see $INSTALL_REPORT/tmux-install.log"
fi

# Verify tmux.conf was written
if [ -f "$TMUX_CONF_TEST" ] && grep -q "tg-cli" "$TMUX_CONF_TEST"; then
  pass "tmux hooks: tmux.conf written with hook config"
else
  fail "tmux hooks: tmux.conf not written or missing tg-cli hooks"
fi

# Verify hooks are registered on test server
for event in session-created session-closed; do
  hook_output="$INSTALL_REPORT/$event.txt"
  $TMUX_TEST show-hooks -g "$event" > "$hook_output"
  if grep -Fq 'run-shell' "$hook_output" &&
     grep -Fq -- "$(pwd -P)/tg-cli tmux-hook --event $event" "$hook_output" &&
     grep -Fq -- "--port $TEST_PORT" "$hook_output"; then
    pass "tmux hooks: $event uses the test binary and port"
  else
    fail "tmux hooks: $event has no matching run-shell command; see $hook_output"
  fi
done

expect_tmux_event() {
  local event="$1" log_before="$2" elapsed
  for ((elapsed = 0; elapsed < 15; elapsed++)); do
    if tail -n "+$((log_before + 1))" "$LOG_FILE" |
       grep "tmux $event notification:.*$HOOK_TEST_SESSION" > /dev/null; then
      pass "tmux hooks: $event event triggered and logged"
      return
    fi
    sleep 1
  done
  fail "tmux hooks: $event event not detected within 15s"
}

# Test 2: Creating a session sends the lifecycle event to the test bot.
LOG_BEFORE_CREATE=$(wc -l < "$LOG_FILE" 2>/dev/null || echo 0)
$TMUX_TEST new-session -d -s "$HOOK_TEST_SESSION"
expect_tmux_event session-created "$LOG_BEFORE_CREATE"

# Test 3: Closing the same session sends the next lifecycle event.
LOG_BEFORE_CLOSE=$(wc -l < "$LOG_FILE" 2>/dev/null || echo 0)
$TMUX_TEST kill-session -t "=$HOOK_TEST_SESSION"
expect_tmux_event session-closed "$LOG_BEFORE_CLOSE"

# =============================================
# Cleanup
# =============================================

cleanup_tmux_hooks
trap - EXIT
for event in session-created session-closed; do
  $TMUX_TEST show-hooks -g "$event" > "$INSTALL_REPORT/$event-after.txt"
  if grep -Fq 'run-shell' "$INSTALL_REPORT/$event-after.txt"; then
    fail "tmux hooks: $event still registered after cleanup"
  fi
done
pass "tmux hooks: unregistered both test hooks"
)
pane_log "[tmux_hooks] AFTER test"

(
TEST_CONFIG_DIR="$(mktemp -d "$INSTALL_REPORT/lifecycle.XXXXXXXX")"
TEST_CLAUDE_CONFIG_DIR="$TEST_CONFIG_DIR/claude-config"
TEST_SETTINGS="$TEST_CLAUDE_CONFIG_DIR/settings.json"
PI_CODING_AGENT_DIR="$TEST_CONFIG_DIR/pi-agent"
CODEX_HOME="$TEST_CONFIG_DIR/codex-home"
AGY_HOME="$TEST_CONFIG_DIR/gemini/antigravity-cli"
trap 'rm -f "$TEST_CONFIG_DIR/credentials.json"' EXIT
install -m 600 "$CREDENTIALS" "$TEST_CONFIG_DIR/credentials.json"
mkdir -p "$TEST_CLAUDE_CONFIG_DIR" "$CODEX_HOME" "$AGY_HOME" "$PI_CODING_AGENT_DIR/extensions"
printf '%s\n' '{"hooks":{"Stop":[{"matcher":"","hooks":[{"type":"command","command":"/bin/true"}]}]}}' |
  tee "$TEST_SETTINGS" > "$CODEX_HOME/hooks.json"
printf '%s\n' '# Keep this Codex config entry' > "$CODEX_HOME/config.toml"
printf '%s\n' '{"another-hook-group":{"enabled":false}}' > "$AGY_HOME/hooks.json"
printf '%s\n' '{"title":{"command":"printf test-title"},"toolPermission":"always-proceed"}' > "$AGY_HOME/settings.json"
printf '%s\n' '// Keep this extension' > "$PI_CODING_AGENT_DIR/extensions/other.ts"

install_step() {
  local stage="$1" rc=0
  shift
  e2e_install --skip-tmux "$@" <<< "" > "$INSTALL_REPORT/$stage.log" 2>&1 || rc=$?
  echo "$rc" > "$INSTALL_REPORT/$stage.exit"
  if [ "$rc" -ne 0 ] || grep -Fiq 'Warning:' "$INSTALL_REPORT/$stage.log"; then
    fail "install lifecycle: $stage failed or reported a warning; see $INSTALL_REPORT/$stage.log"
  fi
}

hook_count() {
  jq -er --arg backend "--backend $1" \
    '[.. | objects | .command? | strings | select(contains($backend))] | length' "$2"
}

installed_hooks() {
  hook_count cc "$TEST_SETTINGS"
  hook_count codex "$CODEX_HOME/hooks.json"
  hook_count agy "$AGY_HOME/hooks.json"
}

install_step initial-install
installed_hooks > "$INSTALL_REPORT/initial-counts.txt"
{
  hook_count cc "$SCRIPT_DIR/../../cmd/config/cc.json"
  hook_count codex "$SCRIPT_DIR/../../cmd/config/codex.json"
  echo 6
} > "$INSTALL_REPORT/expected-counts.txt"
if cmp -s "$INSTALL_REPORT/initial-counts.txt" "$INSTALL_REPORT/expected-counts.txt" &&
   jq -e '.statusLine.command | endswith(" statusline")' "$TEST_SETTINGS" > /dev/null &&
   grep -Fxq 'hooks = true' "$CODEX_HOME/config.toml" &&
   jq -e '.title.command | test(" statusline --backend agy -- tg-cli-[0-9a-f]{16} \"7072696e746620746573742d7469746c65\"$")' "$AGY_HOME/settings.json" > /dev/null &&
   jq -e '.onboardingComplete == true' "$AGY_HOME/cache/onboarding.json" > /dev/null &&
   [ -s "$PI_CODING_AGENT_DIR/extensions/tg-cli.ts" ] &&
   [ -s "$TEST_CLAUDE_CONFIG_DIR/commands/tg-cli/agent.md" ] &&
   [ -s "$TEST_CLAUDE_CONFIG_DIR/commands/tg-cli/cron.md" ]; then
  pass "install lifecycle: installed all four backends and both skill docs"
else
  fail "install lifecycle: missing installed artifacts; see $INSTALL_REPORT"
fi

cp "$AGY_HOME/settings.json" "$INSTALL_REPORT/agy-settings-installed.json"
cp "$AGY_HOME/cache/onboarding.json" "$INSTALL_REPORT/agy-onboarding-installed.json"
jq '.title.command |= sub("^.+ statusline --backend agy -- "; "\u0027/retired/tg-cli\u0027 agy-title -- ")' \
  "$INSTALL_REPORT/agy-settings-installed.json" > "$AGY_HOME/settings.json"
install_step reinstall-legacy-title
installed_hooks > "$INSTALL_REPORT/reinstall-counts.txt"
if cmp -s "$INSTALL_REPORT/initial-counts.txt" "$INSTALL_REPORT/reinstall-counts.txt" &&
   cmp -s "$AGY_HOME/settings.json" "$INSTALL_REPORT/agy-settings-installed.json"; then
  pass "install lifecycle: reinstall migrated the legacy title and did not duplicate hooks"
else
  fail "install lifecycle: reinstall changed hook counts or failed to migrate the title; see $INSTALL_REPORT"
fi

install_step reinstall-current-title
if ! cmp -s "$AGY_HOME/settings.json" "$INSTALL_REPORT/agy-settings-installed.json"; then
  fail "install lifecycle: reinstall rewrote the current title; see $INSTALL_REPORT"
fi

foreign_group=tg-cli-0000000000000000
if jq -e --arg group "$foreign_group" '.title.command | contains($group)' \
   "$INSTALL_REPORT/agy-settings-installed.json" > /dev/null; then
  foreign_group=tg-cli-ffffffffffffffff
fi
for wrapper in "agy-title" "statusline --backend agy"; do
  jq --arg wrapper "$wrapper" --arg group "$foreign_group" \
    '.title.command |= sub("statusline --backend agy -- tg-cli-[0-9a-f]{16} "; $wrapper + " -- " + $group + " ")' \
    "$INSTALL_REPORT/agy-settings-installed.json" > "$INSTALL_REPORT/agy-settings-foreign.json"
  cp "$INSTALL_REPORT/agy-settings-foreign.json" "$AGY_HOME/settings.json"
  install_step "reinstall-foreign-${wrapper%% *}"
  if ! cmp -s "$AGY_HOME/settings.json" "$INSTALL_REPORT/agy-settings-foreign.json"; then
    fail "install lifecycle: reinstall changed a foreign title; see $INSTALL_REPORT"
  fi
done
if ! cmp -s "$AGY_HOME/cache/onboarding.json" "$INSTALL_REPORT/agy-onboarding-installed.json"; then
  fail "install lifecycle: title migration changed AGY onboarding; see $INSTALL_REPORT"
fi
cp "$INSTALL_REPORT/agy-settings-installed.json" "$AGY_HOME/settings.json"

install_step uninstall --uninstall
installed_hooks > "$INSTALL_REPORT/uninstall-counts.txt"
if [ "$(cat "$INSTALL_REPORT/uninstall-counts.txt")" != $'0\n0\n0' ] ||
   [ -e "$PI_CODING_AGENT_DIR/extensions/tg-cli.ts" ]; then
  fail "install lifecycle: uninstall left tg-cli hooks or extension; see $INSTALL_REPORT"
fi
if jq -es 'all(.[]; any(.hooks.Stop[].hooks[]; .command == "/bin/true"))' "$TEST_SETTINGS" "$CODEX_HOME/hooks.json" > /dev/null &&
   grep -Fxq '# Keep this Codex config entry' "$CODEX_HOME/config.toml" &&
   jq -e '."another-hook-group" == {enabled:false}' "$AGY_HOME/hooks.json" > /dev/null &&
   jq -e '.title.command == "printf test-title" and .toolPermission == "always-proceed"' "$AGY_HOME/settings.json" > /dev/null &&
   grep -Fxq '// Keep this extension' "$PI_CODING_AGENT_DIR/extensions/other.ts"; then
  pass "install lifecycle: uninstall removed tg-cli hooks and preserved other configuration"
else
  fail "install lifecycle: uninstall changed unrelated configuration; see $INSTALL_REPORT"
fi
)

snapshot_host_install > "$INSTALL_REPORT/host-after.txt"
if diff -u "$INSTALL_REPORT/host-before.txt" "$INSTALL_REPORT/host-after.txt" > "$INSTALL_REPORT/host.diff"; then
  pass "install lifecycle: compared host configuration paths were unchanged"
else
  fail "install lifecycle: host configuration changed; see $INSTALL_REPORT/host.diff"
fi
