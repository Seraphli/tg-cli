#!/bin/bash
# Phase 6 = SPEC (f): `tg-cli install` registers the pi extension into a TEST pi config dir, and
# `tg-cli install --uninstall` removes it (file present then absent; port substituted; idempotent; the
# extensions/ dir survives uninstall). Uses a dedicated isolated dir so the running suite's pi dir is
# untouched. This is the E2E of the product install path (TC-install covers the Go unit level).
set -euo pipefail
SCRIPT_DIR="$(cd "$(dirname "$0")" && pwd)"
source "${SCRIPT_DIR}/pi_common.sh"

echo ""
echo "--- pi (f) install / uninstall lifecycle ---"

ensure_infrastructure

(
TEST_CONFIG_DIR="$(mktemp -d /tmp/tg-cli-e2e-pi-install.XXXXXXXX)"
TEST_CLAUDE_CONFIG_DIR="$TEST_CONFIG_DIR/claude-config"
TEST_SETTINGS="$TEST_CLAUDE_CONFIG_DIR/settings.json"
CODEX_HOME="$TEST_CONFIG_DIR/codex-home"
PI_CODING_AGENT_DIR="$TEST_CONFIG_DIR/pi-agent"
trap 'rm -f "$TEST_CONFIG_DIR/credentials.json"' EXIT
install -m 600 "$CREDENTIALS" "$TEST_CONFIG_DIR/credentials.json"
echo "  Pi install evidence: $TEST_CONFIG_DIR"
FDIR="$PI_CODING_AGENT_DIR"
EXT="$FDIR/extensions/tg-cli.ts"

pi_install_step() {
  local stage="$1" rc=0
  shift
  e2e_install --skip-tmux "$@" </dev/null > "$TEST_CONFIG_DIR/$stage.log" 2>&1 || rc=$?
  echo "$rc" > "$TEST_CONFIG_DIR/$stage.exit"
  if [ "$rc" -ne 0 ] || grep -Fiq 'Warning:' "$TEST_CONFIG_DIR/$stage.log"; then
    fail "pi (f): $stage failed or reported a warning; see $TEST_CONFIG_DIR/$stage.log"
  fi
}

# (f.1) fresh install into a dir with no extensions/ subdir creates the dir + writes tg-cli.ts.
pi_install_step install
if [ -f "$EXT" ] && [ -d "$FDIR/extensions" ]; then
  pass "pi (f): install created extensions/tg-cli.ts in the test pi dir"
else
  fail "pi (f): install did not create $EXT"
fi

# (f.2) the written file has the substituted bot port and NO leftover __HOOK_PORT__ placeholder.
if grep -Fq "$TEST_PORT" "$EXT" && ! grep -Fq '__HOOK_PORT__' "$EXT"; then
  pass "pi (f): extension carries the substituted port ($TEST_PORT) and no __HOOK_PORT__ placeholder"
else
  fail "pi (f): extension has an incorrect port or an unsubstituted port placeholder"
fi

# (f.3) idempotent: re-install with the same port is byte-identical.
cp "$EXT" "$TEST_CONFIG_DIR/pi-ext-snapshot.ts"
pi_install_step reinstall
if cmp -s "$EXT" "$TEST_CONFIG_DIR/pi-ext-snapshot.ts"; then
  pass "pi (f): re-install is byte-idempotent (same port -> identical bytes)"
else
  fail "pi (f): re-install produced different bytes (not idempotent)"
fi

# (f.4) uninstall removes ONLY the file; the extensions/ dir survives.
pi_install_step uninstall --uninstall
if [ ! -f "$EXT" ] && [ -d "$FDIR/extensions" ]; then
  pass "pi (f): uninstall removed tg-cli.ts and left the extensions/ dir intact"
else
  fail "pi (f): uninstall wrong (file_present=$([ -f "$EXT" ] && echo yes || echo no) dir_present=$([ -d "$FDIR/extensions" ] && echo yes || echo no))"
fi

echo "  pi (f) install/uninstall test complete."
)
