package helpers

import (
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/Seraphli/tg-cli/internal/config"
)

// IsDirectAGYLaunch recognizes a literal executable and a single shell command.
// Argument expansion remains the responsibility of the pane's shell.
func IsDirectAGYLaunch(command string) bool {
	_, ok := directAGYExecutable(command)
	return ok
}

func directAGYExecutable(command string) (string, bool) {
	command = strings.TrimLeft(command, " \t")
	if strings.HasPrefix(command, "~") && !strings.HasPrefix(command, "~/") {
		return "", false
	}
	var executable strings.Builder
	first, wordStart := true, true
	var quote byte
	for i := 0; i < len(command); i++ {
		ch := command[i]
		if ch == '\n' || ch == '\r' || ch == 0 {
			return "", false
		}
		switch {
		case quote != '\'' && ch == '\\':
			i++
			if i == len(command) || strings.ContainsRune("\n\r\x00", rune(command[i])) {
				return "", false
			}
			if first {
				if quote == '"' && !strings.ContainsRune("\\\"$`", rune(command[i])) {
					executable.WriteByte('\\')
				}
				executable.WriteByte(command[i])
			}
			wordStart = false
			continue
		case quote != 0 && ch == quote:
			quote = 0
			continue
		case quote == 0 && (ch == '\'' || ch == '"'):
			quote = ch
			wordStart = false
			continue
		case quote == 0 && (ch == ' ' || ch == '\t'):
			first, wordStart = false, true
			continue
		case quote == 0 && (strings.ContainsRune(";&|<>()", rune(ch)) || ch == '#' && wordStart):
			return "", false
		case quote != '\'' && (ch == '`' || ch == '$' && i+1 < len(command) && command[i+1] == '('):
			return "", false
		}
		if first {
			if quote != '\'' && ch == '$' || quote == 0 && strings.ContainsRune("*?[]{}!=", rune(ch)) {
				return "", false
			}
			executable.WriteByte(ch)
		}
		wordStart = false
	}
	path := executable.String()
	return path, quote == 0 && (path == "agy" || strings.HasSuffix(path, "/agy"))
}

func quoteAGYShell(value string) string {
	return "'" + strings.ReplaceAll(value, "'", "'\\''") + "'"
}

// PrepareAGYLaunch returns the injection text and a cleanup for unconsumed
// launch files. The script creates a log only after resolving the executable.
func PrepareAGYLaunch(command string) (string, func(), error) {
	executable, ok := directAGYExecutable(command)
	if !ok {
		return "", nil, fmt.Errorf("Antigravity launch requires a direct command")
	}
	logDir, err := filepath.Abs(filepath.Join(config.GetConfigDir(), "agy"))
	if err != nil {
		return "", nil, err
	}
	dir := filepath.Join(logDir, "launch")
	if err := ensureAGYLaunchDir(logDir, false); err != nil {
		return "", nil, err
	}
	if err := ensureAGYLaunchDir(dir, true); err != nil {
		return "", nil, err
	}
	cleanupStaleAGYLaunches(dir, time.Now())
	var token [32]byte
	if _, err := rand.Read(token[:]); err != nil {
		return "", nil, fmt.Errorf("prepare Antigravity connection: %w", err)
	}
	file, err := os.CreateTemp(dir, fmt.Sprintf("launch-%d-*.sh", os.Getpid()))
	if err != nil {
		return "", nil, fmt.Errorf("prepare Antigravity launch: %w", err)
	}
	cleanup := func() { _ = os.Remove(file.Name()) }
	command = strings.TrimLeft(command, " \t")
	expected := quoteAGYShell(executable)
	if strings.HasPrefix(command, "~/") {
		expected = `"$HOME/"` + quoteAGYShell(executable[2:])
	}
	_, writeErr := fmt.Fprintf(file, agyLaunchScript, expected, quoteAGYShell(logDir+"/native-XXXXXXXXXX.log"), hex.EncodeToString(token[:]))
	closeErr := file.Close()
	if writeErr != nil || closeErr != nil {
		cleanup()
		if writeErr == nil {
			writeErr = closeErr
		}
		return "", nil, fmt.Errorf("write Antigravity launch file: %w", writeErr)
	}
	return "/bin/sh -- " + quoteAGYShell(file.Name()) + " " + command, cleanup, nil
}

func ensureAGYLaunchDir(path string, private bool) error {
	if err := os.Mkdir(path, 0700); err != nil && !os.IsExist(err) {
		return fmt.Errorf("prepare Antigravity directory: %w", err)
	}
	info, err := os.Lstat(path)
	if err != nil {
		return fmt.Errorf("inspect Antigravity directory: %w", err)
	}
	owner, ok := info.Sys().(*syscall.Stat_t)
	if !info.IsDir() || info.Mode().Perm()&0022 != 0 || private && info.Mode() != os.ModeDir|0700 ||
		!ok || owner.Uid != uint32(os.Geteuid()) {
		return fmt.Errorf("Antigravity directory is not private: %s", path)
	}
	return nil
}

func cleanupStaleAGYLaunches(dir string, now time.Time) {
	entries, _ := os.ReadDir(dir)
	for _, entry := range entries {
		name := entry.Name()
		if !strings.HasPrefix(name, "launch-") || !strings.HasSuffix(name, ".sh") {
			continue
		}
		owner, random, found := strings.Cut(strings.TrimSuffix(strings.TrimPrefix(name, "launch-"), ".sh"), "-")
		pid, pidErr := strconv.Atoi(owner)
		_, randomErr := strconv.ParseUint(random, 10, 32)
		if !found || pidErr != nil || pid <= 0 || randomErr != nil {
			continue
		}
		info, err := entry.Info()
		if err != nil || info.Mode() != 0600 || now.Sub(info.ModTime()) < time.Hour {
			continue
		}
		stat, ok := info.Sys().(*syscall.Stat_t)
		if ok && stat.Uid == uint32(os.Geteuid()) && syscall.Kill(pid, 0) == syscall.ESRCH {
			_ = os.Remove(filepath.Join(dir, name))
		}
	}
}

// Unlinking claims this launch before inspecting argv. Assignments on exec
// affect only the AGY process, and the credential never enters shell history.
const agyLaunchScript = `set +x
umask 077
# Bash otherwise exits past its EXIT trap when exec fails.
if [ -n "${BASH_VERSION:-}" ]; then shopt -s execfail; fi
rm -- "$0" || exit 1
expected=%s
if [ "${1-}" != "$expected" ]; then
  echo 'Unexpected Antigravity executable' >&2
  exit 1
fi
resolved=$(command -v -- "$1")
if [ ! -f "$resolved" ] || [ ! -x "$resolved" ]; then
  echo 'Antigravity executable was not found' >&2
  exit 127
fi

log=
expect_path=
for arg do
  if [ -n "$expect_path" ]; then
    log="$arg"
    expect_path=
  else
    case "$arg" in
      --log-file) expect_path=yes; continue ;;
      --log-file=*) log=${arg#*=} ;;
      --) break ;;
      *) continue ;;
    esac
  fi
  if [ -z "$log" ]; then
    echo 'Antigravity --log-file requires a path' >&2
    exit 1
  fi
done
if [ -n "$expect_path" ]; then
  echo 'Antigravity --log-file requires a path' >&2
  exit 1
fi
case "$log" in
  '') log=$(mktemp -- %s) || exit 1
      trap 'rm -f -- "$log"' EXIT
      program="$1"
      shift
      set -- "$program" --log-file "$log" "$@" ;;
  /*) ;;
  *) log="$PWD/$log" ;;
esac
ANTIGRAVITY_SERVER_CSRF_TOKEN=%s TG_CLI_AGY_LOG_FILE="$log" exec "$@"
`
