package helpers

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/Seraphli/tg-cli/cmd/stores"
	"github.com/Seraphli/tg-cli/internal/injector"
)

func DiscoverAGYSessions(sessions *stores.SessionStateStore) {
	panes, err := injector.GlobalTmuxCmd("list-panes", "-a", "-F", "#{pane_id}\t#{pane_current_command}\t#{socket_path}").Output()
	if err != nil {
		return
	}
	for _, line := range strings.Split(string(panes), "\n") {
		fields := strings.SplitN(line, "\t", 3)
		if len(fields) != 3 || fields[0] == "" || fields[1] != "agy" || fields[2] == "" {
			continue
		}
		target := injector.TmuxTarget{PaneID: fields[0], Socket: fields[2]}
		if _, known := sessions.FindByTarget(injector.FormatTarget(target)); known {
			continue
		}
		view, err := ReadAGYView(target)
		if err == nil && view.State == AGYEmpty {
			_, _ = RegisterAGYPane(sessions, target)
		}
	}
}

func RegisterAGYPane(sessions *stores.SessionStateStore, target injector.TmuxTarget) (string, error) {
	target, err := injector.ResolvePaneTarget(target)
	if err != nil {
		return "", err
	}
	tmux := injector.FormatTarget(target)
	_, id := AGYTitleState(GetPaneTitle(tmux))
	var transcript string
	if ValidAGYID(id) {
		transcript = AGYTranscriptPath(id)
	} else if existing, ok := sessions.FindByTarget(tmux); ok && ValidAGYID(existing) {
		return existing, nil
	} else {
		id = "agy-pane-" + target.PaneID
	}
	return id, sessions.RegisterAGY(id, tmux, GetPaneCWD(tmux), transcript)
}

func ListAGYConversations(limit int, excludeID string) ([]SessionListEntry, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return nil, err
	}
	wire, err := os.ReadFile(filepath.Join(AGYConfigDir(home), "cache", "conversation_metadata.json"))
	if err != nil {
		return nil, err
	}
	var cache struct {
		Conversations map[string]struct {
			Summary  json.RawMessage `json:"summary"`
			Internal bool            `json:"is_internal"`
			Modified time.Time       `json:"last_modified_time"`
		} `json:"conversations"`
	}
	if err := json.Unmarshal(wire, &cache); err != nil {
		return nil, err
	}
	var sessions []SessionListEntry
	for id, info := range cache.Conversations {
		if id == excludeID || info.Internal || !ValidAGYID(id) {
			continue
		}
		var name string
		source := "assistant"
		if json.Unmarshal(info.Summary, &name) != nil {
			var summary struct {
				Title    string
				Preview  string
				Internal bool
			}
			if json.Unmarshal(info.Summary, &summary) != nil || summary.Internal {
				continue
			}
			name = summary.Title
			if name == "" {
				name, source = summary.Preview, "user"
			}
		}
		if name == "" {
			name = id
		}
		sessions = append(sessions, SessionListEntry{SessionID: id, Summary: name, SummarySource: source, Modified: info.Modified})
	}
	sort.Slice(sessions, func(i, j int) bool {
		return sessions[i].Modified.After(sessions[j].Modified)
	})
	if len(sessions) > limit {
		sessions = sessions[:limit]
	}
	return sessions, nil
}

func RestartAGY(sessions *stores.SessionStateStore, target injector.TmuxTarget, id string) error {
	if !ValidAGYID(id) {
		return fmt.Errorf("Antigravity has no saved conversation to resume yet")
	}
	target, err := injector.ResolvePaneTarget(target)
	if err != nil {
		return err
	}
	tmux := injector.FormatTarget(target)
	return injector.WithInjectLock(target, func() error {
		view, err := ReadAGYView(target)
		if err != nil {
			return err
		}
		if view.State != AGYEmpty {
			return fmt.Errorf("Antigravity is busy or has a draft. Wait for an empty input box")
		}
		dir, err := CanonicalAGYWorkDir(GetPaneCWD(tmux))
		if err != nil {
			return err
		}
		shell := agyPanePID(target)
		if shell == "" {
			return fmt.Errorf("Antigravity pane disappeared")
		}
		pid := AGYProcessID(target)
		if pid == "" || pid == shell {
			return fmt.Errorf("Antigravity is not running in its own foreground process")
		}
		process := filepath.Join("/proc", pid)
		executable, err := os.Readlink(filepath.Join(process, "exe"))
		if err != nil {
			return fmt.Errorf("read Antigravity executable: %w", err)
		}
		raw, err := os.ReadFile(filepath.Join(process, "cmdline"))
		if err != nil {
			return fmt.Errorf("read Antigravity arguments: %w", err)
		}
		argv := strings.Split(strings.TrimRight(string(raw), "\x00"), "\x00")
		native := quoteAGYShell(executable) + agyRestartArguments(argv) + " --conversation " + id
		if err := injector.PasteLocked(target, "/exit", false); err != nil {
			return err
		}
		if _, ready := pollViewport(target, time.Second, func(content string) bool {
			view := ParseAGYView(content)
			return view.State == AGYDraft && view.Draft == "/exit"
		}); !ready {
			return fmt.Errorf("Antigravity did not show /exit in its input box")
		}
		if err := injector.SendKeys(target, "Enter"); err != nil {
			return err
		}
		deadline := time.Now().Add(10 * time.Second)
		for time.Now().Before(deadline) {
			if agyPanePID(target) != shell {
				return fmt.Errorf("Antigravity pane was replaced")
			}
			if _, err := os.Stat(process); os.IsNotExist(err) && agyShellForeground(shell, GetPaneCommand(tmux)) {
				command, cleanup, err := PrepareAGYLaunch(native)
				if err != nil {
					return err
				}
				defer cleanup()
				if err := injector.PasteLocked(target, command, true); err != nil {
					return err
				}
				if err := waitAGYReady(target, dir, id, true); err != nil {
					return err
				}
				return sessions.RegisterAGY(id, tmux, GetPaneCWD(tmux), AGYTranscriptPath(id))
			}
			time.Sleep(100 * time.Millisecond)
		}
		return fmt.Errorf("Antigravity did not exit")
	})
}

func AGYProcessID(target injector.TmuxTarget) string {
	tty, err := injector.TmuxCmd(target, "display-message", "-pt", target.PaneID, "#{pane_tty}").Output()
	if err != nil {
		return ""
	}
	processes, err := exec.Command("ps", "-t", strings.TrimPrefix(strings.TrimSpace(string(tty)), "/dev/"),
		"-o", "pid=,comm=,stat=").Output()
	if err != nil {
		return ""
	}
	for _, process := range strings.Split(string(processes), "\n") {
		fields := strings.Fields(process)
		if len(fields) == 3 && fields[1] == "agy" && strings.Contains(fields[2], "+") {
			return fields[0]
		}
	}
	return ""
}

func agyShellForeground(pid, command string) bool {
	switch command {
	case "bash", "zsh", "fish", "sh", "dash", "ksh", "tcsh", "csh":
	default:
		return false
	}
	groups, err := exec.Command("ps", "-p", pid, "-o", "pgid=,tpgid=").Output()
	fields := strings.Fields(string(groups))
	return err == nil && len(fields) == 2 && fields[0] == fields[1]
}

func agyRestartArguments(argv []string) string {
	var result string
	for i := 1; i < len(argv); i++ {
		flag, value, equal := strings.Cut(argv[i], "=")
		switch flag {
		case "--sandbox":
			if !equal || value == "true" || value == "false" {
				result += " " + argv[i]
			}
		case "--dangerously-skip-permissions":
			if !equal || value == "true" {
				result += " " + flag
			}
		case "--log-file":
			if !equal && i+1 < len(argv) {
				i++
			}
		case "--":
			return result
		case "--model", "--effort":
			if !equal && i+1 < len(argv) && !strings.HasPrefix(argv[i+1], "-") {
				i++
				value = argv[i]
			}
			if value != "" {
				result += " " + flag + " " + quoteAGYShell(value)
			}
		}
	}
	return result
}

func agyPanePID(target injector.TmuxTarget) string {
	value, _ := injector.TmuxCmd(target, "display-message", "-pt", target.PaneID, "#{pane_pid}").Output()
	return strings.TrimSpace(string(value))
}
