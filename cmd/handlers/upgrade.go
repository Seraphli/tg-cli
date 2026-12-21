package handlers

import (
	"fmt"
	"os/exec"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/Seraphli/tg-cli/cmd/helpers"
	"github.com/Seraphli/tg-cli/cmd/types"
	"github.com/Seraphli/tg-cli/internal/injector"
	"github.com/Seraphli/tg-cli/internal/logger"
	"github.com/Seraphli/tg-cli/internal/markdown"
	"github.com/Seraphli/tg-cli/internal/notify"
	"github.com/Seraphli/tg-cli/internal/telegram"
)

// checkAllSessionVersions checks all active sessions for version updates.
func checkAllSessionVersions(bs *types.BotState) int {
	latest := helpers.GetInstalledCCVersion()
	if latest == "" {
		return 0
	}
	found := 0
	for sid, info := range bs.SessionState.All() {
		current := helpers.ReadSessionCCVersion(sid)
		if current == "" || current == latest {
			continue
		}
		bs.VersionNotified.Store(info.TmuxTarget, current+"→"+latest)
		sendVersionNotification(bs, info.TmuxTarget, current, latest)
		found++
	}
	return found
}

// checkSessionVersionByTarget checks a specific target and sends notification if update available.
func checkSessionVersionByTarget(bs *types.BotState, tmuxTarget string) bool {
	sessionID, found := bs.SessionState.FindByTarget(tmuxTarget)
	if !found {
		return false
	}
	current := helpers.ReadSessionCCVersion(sessionID)
	if current == "" {
		return false
	}
	latest := helpers.GetInstalledCCVersion()
	if latest == "" || current == latest {
		return false
	}
	bs.VersionNotified.Store(tmuxTarget, current+"→"+latest)
	sendVersionNotification(bs, tmuxTarget, current, latest)
	return true
}

// sendVersionNotification sends a TG notification about a CC version update.
func sendVersionNotification(bs *types.BotState, tmuxTarget, current, latest string) {
	chat, topicID := helpers.ResolveChat(bs.SessionState, tmuxTarget)
	if chat == 0 {
		return
	}
	sel := helpers.Keyboard(helpers.Row(helpers.Button("🔄 Upgrade", "upgrade", tmuxTarget)))
	paneLabel := notify.FormatPaneID(tmuxTarget)
	if info := bs.SessionState.FindInfoByTarget(tmuxTarget); info != nil && info.Name != "" {
		paneLabel += " (" + info.Name + ")"
	}
	text := fmt.Sprintf("🆕 CC update available\n📟 %s\n\n<b>%s</b> → <b>%s</b>", paneLabel, current, latest)
	helpers.RetrySend(bs.Bot, chat, text, helpers.SendOpts{HTML: true, TopicID: topicID, Markup: sel})
}

// doUpgradeSession exits CC and restarts it in the same tmux pane.
var upgradeMutexes sync.Map

func getUpgradeMutex(cwd string) *sync.Mutex {
	v, _ := upgradeMutexes.LoadOrStore(cwd, &sync.Mutex{})
	return v.(*sync.Mutex)
}

// exitCommandForCLI returns the slash command that quits the running CLI. pi has NO /exit — it quits with
// /quit (its built-ins are exactly compact/new/quit/reload); cc and codex (and any other/unknown) use /exit,
// both proven working. claudeCmd is the pane's process command line as read from ps (e.g. "pi --continue",
// "claude --resume", "codex ...").
func exitCommandForCLI(claudeCmd string) string {
	fields := strings.Fields(claudeCmd)
	if len(fields) == 0 {
		return "/exit"
	}
	base := fields[0]
	if i := strings.LastIndexByte(base, '/'); i >= 0 {
		base = base[i+1:]
	}
	if base == "pi" {
		return "/quit"
	}
	return "/exit"
}

// waitForSessionExit blocks until the pane's SessionEnd is signaled on ch or timeout elapses. Returns true
// if the session exited (safe to inject the restart command), false on timeout (the agent is still alive).
func waitForSessionExit(ch <-chan struct{}, timeout time.Duration) bool {
	select {
	case <-ch:
		return true
	case <-time.After(timeout):
		return false
	}
}

// restartSequence drives the exit-and-resume: send the backend's exit command, wait for the pane's
// SessionEnd, and ONLY if it exited inject the restart command. On timeout it ABORTS — it does NOT inject
// the launch command (which would land as a junk prompt in the still-live agent — the production /reload
// bug) and returns an error naming the pane. sendKeys/waitExit/inject are injected so the timeout-abort
// (no restart inject) is unit-testable without a live pane.
func restartSequence(target injector.TmuxTarget, tmuxTarget, exitCmd, restartCmd string,
	sendKeys func(injector.TmuxTarget, ...string) error, waitExit func() bool, inject func(string) error) error {
	if err := sendKeys(target, exitCmd, "Enter"); err != nil {
		return fmt.Errorf("send %s: %w", exitCmd, err)
	}
	logger.Info(fmt.Sprintf("doUpgradeSession: sent %s to %s", exitCmd, tmuxTarget))
	if !waitExit() {
		return fmt.Errorf("session %s did not exit within 30s after %s; aborted restart, launch command NOT injected (agent still running)", tmuxTarget, exitCmd)
	}
	logger.Info(fmt.Sprintf("doUpgradeSession: SessionEnd received for %s, restarting command=%s", tmuxTarget, restartCmd))
	return inject(restartCmd)
}

// backendDisplayName maps a DetectBackend result to a human label for restart status messages.
func backendDisplayName(backend string) string {
	switch backend {
	case "pi":
		return "pi"
	case "codex":
		return "Codex"
	case "agy":
		return "Antigravity"
	case "cc":
		return "Claude Code"
	default:
		return "agent"
	}
}

func doUpgradeSession(bs *types.BotState, tmuxTarget string) error {
	target, err := injector.ParseTarget(tmuxTarget)
	if err != nil {
		return fmt.Errorf("parse target: %w", err)
	}
	info := bs.SessionState.FindInfoByTarget(tmuxTarget)
	cwd := ""
	if info != nil {
		cwd = info.CWD
	}
	if cwd != "" {
		mu := getUpgradeMutex(cwd)
		mu.Lock()
		defer mu.Unlock()
	}
	pidOut, err := injector.TmuxCmd(target, "display-message", "-p", "-t", target.PaneID, "#{pane_pid}").Output()
	if err != nil {
		return fmt.Errorf("get pane pid: %w", err)
	}
	shellPID := strings.TrimSpace(string(pidOut))
	cmdOut, err := exec.Command("ps", "--ppid", shellPID, "-o", "cmd", "--no-headers").Output()
	if err != nil {
		return fmt.Errorf("get child process cmd: %w", err)
	}
	claudeCmd := strings.TrimSpace(string(cmdOut))
	if claudeCmd == "" {
		return fmt.Errorf("no child process found for shell pid %s", shellPID)
	}
	permMode, _, _ := helpers.DetectPermMode(target)
	permFlag := ""
	switch permMode {
	case "bypass":
		permFlag = " --permission-mode bypassPermissions"
	case "plan":
		permFlag = " --permission-mode plan"
	case "auto":
		permFlag = " --permission-mode auto"
	case "acceptEdits":
		permFlag = " --permission-mode acceptEdits"
	}
	if !strings.Contains(claudeCmd, "--continue") && !strings.Contains(claudeCmd, "--resume") {
		claudeCmd += " --continue"
	}
	if permFlag != "" {
		re := regexp.MustCompile(`\s*--permission-mode\s+\S+`)
		claudeCmd = re.ReplaceAllString(claudeCmd, "")
		claudeCmd += permFlag
	}
	exitCmd := exitCommandForCLI(claudeCmd)
	logger.Info(fmt.Sprintf("doUpgradeSession: detected command=%s permMode=%s exitCmd=%s target=%s", claudeCmd, permMode, exitCmd, tmuxTarget))
	ch := make(chan struct{}, 1)
	bs.PendingUpgradeRestart.Store(tmuxTarget, ch)
	err = restartSequence(target, tmuxTarget, exitCmd, claudeCmd,
		injector.SendKeys,
		func() bool {
			exited := waitForSessionExit(ch, 30*time.Second)
			bs.PendingUpgradeRestart.Delete(tmuxTarget)
			if exited {
				time.Sleep(3 * time.Second)
			}
			return exited
		},
		func(cmd string) error {
			if e := helpers.QueuedInject(bs.SessionEvents, bs.SessionState, target, cmd); e != nil {
				return fmt.Errorf("inject restart command: %w", e)
			}
			return nil
		},
	)
	if err != nil {
		return err
	}
	bs.VersionNotified.Delete(tmuxTarget)
	return nil
}

// handleRestartCommand handles /restart (alias /rs, /r) by exiting and resuming the agent in the same tmux
// pane. Reuses doUpgradeSession since the underlying "exit and re-enter" flow is identical to the version
// upgrade path. Status strings are backend-correct — this is NOT CC-specific (pi/codex resume too).
func handleRestartCommand(bs *types.BotState, c *incoming, target injector.TmuxTarget) error {
	tmuxTarget := injector.FormatTarget(target)
	if helpers.IsSessionRunning(bs.HookRunning, tmuxTarget) {
		return c.replyText("⚠️ Session is busy. Wait for idle before restarting.")
	}
	backend := helpers.DetectBackend(tmuxTarget)
	name := backendDisplayName(backend)
	paneLabel := notify.FormatPaneID(tmuxTarget)
	id, err := helpers.RetrySend(bs.Bot, c.chatID, fmt.Sprintf("🔄 Restarting %s session...\n📟 %s", name, paneLabel), helpers.SendOpts{TopicID: c.topicID, HTML: true})
	msg := telegram.MessageAt(c.chatID, id)
	if err != nil {
		return err
	}
	go func() {
		var err error
		if backend == "agy" {
			id, _ := bs.SessionState.FindByTarget(tmuxTarget)
			err = helpers.RestartAGY(bs.SessionState, target, id)
		} else {
			err = doUpgradeSession(bs, tmuxTarget)
		}
		if err != nil {
			logger.Error(fmt.Sprintf("handleRestartCommand: doUpgradeSession failed: %v", err))
			helpers.RetryEdit(bs.Bot, msg, fmt.Sprintf("❌ Restart failed: %s\n📟 %s", markdown.EscapeHTML(err.Error()), paneLabel), helpers.SendOpts{HTML: true})
			return
		}
		helpers.RetryEdit(bs.Bot, msg, fmt.Sprintf("✅ %s session restarted\n📟 %s", name, paneLabel), helpers.SendOpts{HTML: true})
	}()
	return nil
}
