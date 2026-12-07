package handlers

// helpers.go contains internal helper functions for the handlers package.
// These bridge cmd/helpers functions with BotState fields.

import (
	"fmt"
	"os/exec"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/Seraphli/tg-cli/cmd/helpers"
	"github.com/Seraphli/tg-cli/cmd/hooks"
	"github.com/Seraphli/tg-cli/cmd/stores"
	"github.com/Seraphli/tg-cli/cmd/types"
	"github.com/Seraphli/tg-cli/internal/config"
	"github.com/Seraphli/tg-cli/internal/injector"
	"github.com/Seraphli/tg-cli/internal/logger"
	"github.com/Seraphli/tg-cli/internal/markdown"
	"github.com/Seraphli/tg-cli/internal/notify"
	tele "gopkg.in/telebot.v3"
)

// CaptureHeader is the standard header prefix for pane capture messages.
const CaptureHeader = "📺 Pane Capture\n"

// captureTailLines is the number of pane lines the collapsed view of a pane capture shows; CaptureCollapsedHeader is the header of that view (the expanded view has CaptureHeader).
const captureTailLines = 12

var CaptureCollapsedHeader = fmt.Sprintf("📺 Pane Capture · last %d lines\n", captureTailLines)

// injectParams builds the SafeInjectTextParams of the bot's stores.
func injectParams(bs *types.BotState) helpers.SafeInjectTextParams {
	return helpers.SafeInjectTextParams{
		Bot:              bs.Bot,
		PendingWait:      bs.PendingWait,
		InjectQueue:      bs.InjectQueue,
		InjectConfirm:    bs.InjectConfirm,
		StopCooldown:     bs.StopCooldown,
		ReactionTracker:  bs.ReactionTracker,
		SessionState:     bs.SessionState,
		HookRunning:      bs.HookRunning,
		HookSessionLocks: &bs.HookSessionLocks,
		SessionEvents:    bs.SessionEvents,
		PendingMsgStore:  bs.PendingMsgStore,
		ResolveChat: func(target string) (*tele.Chat, string, int) {
			return helpers.ResolveChat(bs.SessionState, target)
		},
		FormatPaneID: notify.FormatPaneID,
	}
}

// safeInjectText is a convenience wrapper that injects text with the SafeInjectTextParams of the bot.
func safeInjectText(bs *types.BotState, tmuxTarget string, text string, submit ...bool) error {
	return helpers.SafeInjectText(injectParams(bs), tmuxTarget, text, submit...)
}

// extractTarget returns the raw tmux target string from a TG message text (strips emoji prefix).
func extractTarget(target string) string {
	return notify.FormatPaneID(target)
}

// checkSessionAlive checks if a tmux session still exists; cleans up dead sessions.
func checkSessionAlive(bs *types.BotState, tmuxTarget string) bool {
	return helpers.CheckSessionAlive(tmuxTarget, func(t string) {
		helpers.CleanDeadSession(bs.SessionState, bs.Pages, bs.SessionCounts, bs.InjectQueue, bs.HookRunning, t)
	})
}

// recordPending sets the ✍ receipt-acknowledgement reaction on a received message; it is cleared
// once CC starts processing the prompt (ClearReactions).
func recordPending(bs *types.BotState, tmuxTarget string, chatID int64, msgID int) {
	bs.ReactionTracker.RecordPending(bs.Bot, tmuxTarget, chatID, msgID)
}

// handleStalePending checks if a pending entry is stale (wait store entry missing).
func handleStalePending(bs *types.BotState, uuid string) bool {
	// With the wait store, stale = entry not in wait store
	if _, ok := bs.PendingWait.Get(uuid); !ok {
		helpers.CleanupPendingState(bs, 0, uuid, "wait entry missing")
		return true
	}
	return false
}

// doCancelPerm cancels a PermissionRequest (TG-button path — real msgID from callback).
func doCancelPerm(bs *types.BotState, snap stores.EntrySnapshot) string {
	return helpers.DoCancelPerm(bs, func(text string) (*injector.TmuxTarget, error) {
		return helpers.ExtractTmuxTargetFromText(text)
	}, snap)
}

// doCancelAsk cancels an AskUserQuestion (TG-button path — real msgID from callback).
func doCancelAsk(bs *types.BotState, msgID int) string {
	return helpers.DoCancelAsk(bs.Bot, bs.PendingWait, bs.PendingMsgStore, func(text string) (*injector.TmuxTarget, error) {
		return helpers.ExtractTmuxTargetFromText(text)
	}, msgID)
}

// doDecidePerm resolves a PermissionRequest (TG-button path — real msgID from callback).
func doDecidePerm(bs *types.BotState, snap stores.EntrySnapshot, decision string) (*helpers.PermDecision, error) {
	return helpers.DoDecidePerm(
		bs,
		func(target string) bool { return checkSessionAlive(bs, target) },
		func(text string) (*injector.TmuxTarget, error) { return helpers.ExtractTmuxTargetFromText(text) },
		snap,
		decision,
	)
}

// doRespondAsk responds to AskUserQuestion (TG-button path — real msgID from callback).
func doRespondAsk(bs *types.BotState, msgID int, answers map[string]string, frozenLabel string) error {
	return helpers.DoRespondAsk(bs.Bot, bs.PendingWait, bs.ReactionTracker, bs.PendingMsgStore, msgID, answers, frozenLabel)
}

// doChatAsk handles chat mode for AskUserQuestion (TG-button path — real msgID from callback).
func doChatAsk(bs *types.BotState, msgID int) error {
	return helpers.DoChatAsk(bs.Bot, bs.PendingWait, bs.ReactionTracker, bs.PendingMsgStore, msgID)
}

// handlePermCommand handles /bot_perm_<cmd>.
func handlePermCommand(c tele.Context, target injector.TmuxTarget) error {
	cmd := strings.TrimPrefix(c.Message().Text, "/bot_perm_")
	if at := strings.Index(cmd, "@"); at != -1 {
		cmd = cmd[:at]
	}
	if cmd == "status" {
		mode, _, err := helpers.DetectPermMode(target)
		if err != nil {
			return replyCommandResult(c, fmt.Sprintf("❌ Detect mode failed: %v", err))
		}
		return replyCommandResult(c, fmt.Sprintf("🔐 Current mode: %s", mode))
	}
	finalMode, err := helpers.SwitchPermMode(target, cmd)
	if err != nil {
		currentMode, _, detectErr := helpers.DetectPermMode(target)
		if detectErr == nil && currentMode == "question" {
			return replyCommandResult(c, fmt.Sprintf("❌ Switch failed: CC is currently in question state (AskUserQuestion dialog). Answer or cancel the question first.\nError: %v", err))
		}
		if detectErr == nil {
			return replyCommandResult(c, fmt.Sprintf("❌ Switch failed: current state is '%s'. Error: %v", currentMode, err))
		}
		return replyCommandResult(c, fmt.Sprintf("❌ Switch failed: %v", err))
	}
	return replyCommandResult(c, fmt.Sprintf("🔐 Switched to %s mode", finalMode))
}

// topicOf returns the forum topic m was typed in: its ThreadID when Telegram marks it a topic message, else 0. A
// reply thread of a non-forum supergroup carries a ThreadID too, but sendMessage takes message_thread_id for forums only.
func topicOf(m *tele.Message) int {
	if m.TopicMessage {
		return m.ThreadID
	}
	return 0
}

// inTopic puts topicID first in the options of a send, so a message that answers something typed in a forum
// topic stays in that topic (topicID 0, the General topic or a plain chat, adds nothing). The *SendOptions
// must come first: telebot's extractOptions replaces everything collected before it.
func inTopic(topicID int, opts ...interface{}) []interface{} {
	if topicID <= 0 {
		return opts
	}
	return append([]interface{}{&tele.SendOptions{ThreadID: topicID}}, opts...)
}

// SendCaptureReply builds a pane-capture message (header + chunks + collapse button,
// with pagination when multi-page), sends it to topicID (0 = no topic), stores the PageEntry, and returns the
// sent message. Shared by handleCaptureCommand (the /p TG path) and the /test/capture_message endpoint
// so tests exercise the exact production message-building code.
//
// Capture is sent as a RICH message (Bot API 10.1, RetrySendRich) WITHOUT a <pre> code block: the raw
// terminal content is HTML-escaped and streamed as rich text, so the body may be up to RichMaxRunes
// (~30000, headroom under the 32768 API limit) rather than the 4096-char plain cap. Escaping BEFORE
// SplitBody is also load-bearing: raw terminal output contains tag-like sequences (e.g. <b>, <td>)
// that made SplitBody loop forever on large captures (the /p hang); escaping strips the raw '<'/'>'
// so SplitBody sees no tags. The stored chunks are already escaped; collapsibleBody renders capture
// (Rich) entries as-is (no <pre>).
//
// collapsed true sends the collapsed view (CaptureCollapsedHeader and the last captureTailLines lines of the capture, HTML-escaped, with the buttons "📖 Expand" and "🗑 Delete"), false the expanded view (CaptureHeader, the last page and its page keyboard). The rewind sends collapsed; /p, /bot_capture and /test/capture_message send expanded. The collapsed text is stored in the PageEntry (CollapsedText), so that Collapse shows the same lines.
func SendCaptureReply(bot *tele.Bot, chat *tele.Chat, topicID int, pages *stores.PageCacheStore, content string, collapsed bool) (*tele.Message, error) {
	content = helpers.ShortenSeparators(content)
	header := CaptureHeader
	cfg, _ := config.LoadAppConfig()
	richMax := 30000
	if cfg.RichMaxRunes > 0 {
		richMax = cfg.RichMaxRunes
	}
	maxBody := richMax - len([]rune(header)) - 100
	if maxBody < 500 {
		maxBody = 500
	}
	chunks := helpers.SplitBody(markdown.EscapeHTML(content), maxBody)
	lastPage := len(chunks)
	entry := &stores.PageEntry{Chunks: chunks, Header: header, Rich: true, CurrentPage: lastPage, Collapsed: collapsed,
		CollapsedText: CaptureCollapsedHeader + markdown.EscapeHTML(captureTail(content))}
	text, kb := header+chunks[lastPage-1], &tele.ReplyMarkup{}
	switch {
	case collapsed:
		text = entry.CollapsedText
		kb.Inline(CaptureExtraRow(true, false))
	case lastPage == 1:
		kb.Inline(CaptureExtraRow(true, true))
	default:
		kb = helpers.BuildPageKeyboardWithExtra(lastPage, len(chunks), []tele.Row{CaptureExtraRow(true, true)})
	}
	sent, err := helpers.RetrySendRich(bot, chat, text, helpers.RichSendOpts{TopicID: topicID, Markup: kb, SkipEntityDetection: true, LegacyHTML: text})
	if err != nil {
		return nil, err
	}
	pages.Store(helpers.MessageChatID(sent, chat), sent.ID, "", entry)
	logger.Info(fmt.Sprintf("Capture reply sent: chat=%s msg_id=%d chunks=%d collapsed=%v", chat.Recipient(), sent.ID, len(chunks), collapsed))
	return sent, nil
}

// captureTail is the last captureTailLines lines of a pane capture with the trailing blank lines dropped: the body of the collapsed view.
func captureTail(content string) string {
	lines := strings.Split(strings.TrimRight(content, " \t\r\n"), "\n")
	return strings.Join(lines[max(len(lines)-captureTailLines, 0):], "\n")
}

// handleCaptureCommand handles /bot_capture and /p (collapsed false: the expanded view) and posts the pane after a failed /rewind list (collapsed true).
func handleCaptureCommand(bs *types.BotState, c tele.Context, target injector.TmuxTarget, collapsed bool) error {
	logger.Debug(fmt.Sprintf("handleCaptureCommand: target=%v", target))
	content, err := injector.CapturePane(target)
	if err != nil {
		return c.Reply(fmt.Sprintf("❌ Capture failed: %v", err))
	}
	logger.Debug(fmt.Sprintf("handleCaptureCommand: captured %d bytes", len(content)))
	if content == "" {
		return c.Reply("(empty pane)")
	}
	_, err = SendCaptureReply(c.Bot(), c.Chat(), topicOf(c.Message()), bs.Pages, content, collapsed)
	return err
}

func replyCommandResult(c tele.Context, text string) error {
	for {
		err := c.Reply(text)
		wait, flooded := helpers.FloodWait(err)
		if !flooded {
			return err
		}
		time.Sleep(wait)
	}
}

// handleEscapeCommand handles /bot_escape: one raw Escape in every state.
func handleEscapeCommand(c tele.Context, target injector.TmuxTarget) error {
	if err := injector.SendKeys(target, "Escape"); err != nil {
		return c.Reply(fmt.Sprintf("❌ Escape failed: %v", err))
	}
	return replyCommandResult(c, "⏹ Escape sent")
}

// interruptSession is shared by /t, /stop and the Working message's button.
func interruptSession(bs *types.BotState, target injector.TmuxTarget, owner ...helpers.InterruptOwner) (bool, error) {
	if helpers.IsAGYTarget(bs.SessionState, injector.FormatTarget(target)) {
		return hooks.InterruptAGY(bs, target, owner...)
	}
	return helpers.InterruptIfBusy(bs, extractTarget, target, owner...)
}

// handleInterruptCommand handles /t and /stop: Escape only while the agent is busy or a dialog is pending.
func handleInterruptCommand(bs *types.BotState, c tele.Context, target injector.TmuxTarget) error {
	sent, err := interruptSession(bs, target)
	if err != nil {
		return c.Reply(fmt.Sprintf("❌ Escape failed: %v", err))
	}
	if !sent {
		return replyCommandResult(c, "💤 Agent is idle, nothing sent. /bot_escape sends a raw Escape.")
	}
	return replyCommandResult(c, "⏹ Escape sent")
}

// handleEscapeFamily routes /bot_escape (raw Escape) and /t, /stop (busy-only).
func handleEscapeFamily(bs *types.BotState, c tele.Context, target injector.TmuxTarget) error {
	if text := c.Message().Text; text == "/bot_escape" || strings.HasPrefix(text, "/bot_escape@") {
		return handleEscapeCommand(c, target)
	}
	return handleInterruptCommand(bs, c, target)
}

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
	chat, _, topicID := helpers.ResolveChat(bs.SessionState, tmuxTarget)
	if chat == nil {
		return
	}
	sel := &tele.ReplyMarkup{}
	sel.Inline(sel.Row(sel.Data("🔄 Upgrade", "upgrade", tmuxTarget)))
	paneLabel := notify.FormatPaneID(tmuxTarget)
	if info := bs.SessionState.FindInfoByTarget(tmuxTarget); info != nil && info.Name != "" {
		paneLabel += " (" + info.Name + ")"
	}
	text := fmt.Sprintf("🆕 CC update available\n📟 %s\n\n<b>%s</b> → <b>%s</b>", paneLabel, current, latest)
	var sendOpts []interface{}
	sendOpts = append(sendOpts, sel, tele.ModeHTML)
	if topicID > 0 {
		sendOpts = append(sendOpts, &tele.SendOptions{ThreadID: topicID})
	}
	helpers.RetrySend(bs.Bot, chat, text, sendOpts...)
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
func handleRestartCommand(bs *types.BotState, c tele.Context, target injector.TmuxTarget) error {
	tmuxTarget := injector.FormatTarget(target)
	if helpers.IsSessionRunning(bs.HookRunning, tmuxTarget) {
		return c.Reply("⚠️ Session is busy. Wait for idle before restarting.")
	}
	backend := helpers.DetectBackend(tmuxTarget)
	name := backendDisplayName(backend)
	paneLabel := notify.FormatPaneID(tmuxTarget)
	msg, err := helpers.RetrySend(bs.Bot, c.Chat(), fmt.Sprintf("🔄 Restarting %s session...\n📟 %s", name, paneLabel), inTopic(topicOf(c.Message()), tele.ModeHTML)...)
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
			helpers.RetryEdit(bs.Bot, msg, fmt.Sprintf("❌ Restart failed: %s\n📟 %s", markdown.EscapeHTML(err.Error()), paneLabel), tele.ModeHTML)
			return
		}
		helpers.RetryEdit(bs.Bot, msg, fmt.Sprintf("✅ %s session restarted\n📟 %s", name, paneLabel), tele.ModeHTML)
	}()
	return nil
}

// handleUsageCommand handles /bot_usage.
func handleUsageCommand(bs *types.BotState, c tele.Context) error {
	msg, err := helpers.RetrySend(bs.Bot, c.Chat(), "⏳ Fetching usage...", inTopic(topicOf(c.Message()), tele.ModeHTML)...)
	if err != nil {
		return err
	}
	delKb := &tele.ReplyMarkup{}
	appendDeleteButton(delKb)
	formatted, claudeCache, codexCache, apiErr := helpers.FetchMergedUsage(claudeUsageCache, codexUsageCache)
	claudeUsageCache = claudeCache
	codexUsageCache = codexCache
	if apiErr != nil {
		logger.Error(fmt.Sprintf("handleUsageCommand: %v", apiErr))
		helpers.RetryEdit(bs.Bot, msg, fmt.Sprintf("❌ %s", apiErr.Error()), delKb, tele.ModeHTML)
		return nil
	}
	logger.Info(fmt.Sprintf("handleUsageCommand: usage fetched len=%d", len(formatted)))
	helpers.RetryEdit(bs.Bot, msg, formatted, delKb, tele.ModeHTML)
	return nil
}

var claudeUsageCache *helpers.UsageCacheEntry
var codexUsageCache *helpers.UsageCacheEntry

// handleUsageCommandAPI fetches CC usage from the Anthropic OAuth API.
func handleUsageCommandAPI(bs *types.BotState, c tele.Context, existingMsg *tele.Message) error {
	bot := bs.Bot
	var msg *tele.Message
	if existingMsg != nil {
		msg = existingMsg
	} else {
		var err error
		msg, err = helpers.RetrySend(bot, c.Chat(), "⏳ Fetching CC usage...", tele.ModeHTML)
		if err != nil {
			return err
		}
	}
	delKb := &tele.ReplyMarkup{}
	appendDeleteButton(delKb)
	var apiErr error
	var formatted string
	formatted, claudeUsageCache, apiErr = helpers.FetchUsageFormatted(claudeUsageCache)
	if apiErr != nil {
		logger.Error(fmt.Sprintf("handleUsageCommand: %v", apiErr))
		helpers.RetryEdit(bot, msg, fmt.Sprintf("❌ %s", apiErr.Error()), delKb, tele.ModeHTML)
		return nil
	}
	logger.Info(fmt.Sprintf("handleUsageCommand: usage fetched len=%d", len(formatted)))
	helpers.RetryEdit(bot, msg, formatted, delKb, tele.ModeHTML)
	logger.Info("handleUsageCommand: done")
	return nil
}

// handleUsageCommandTmux fetches CC usage via a temporary tmux session.
func handleUsageCommandTmux(bs *types.BotState, c tele.Context, existingMsg *tele.Message, fetchUsage func() (string, error)) error {
	bot := bs.Bot
	var msg *tele.Message
	if existingMsg != nil {
		msg = existingMsg
	} else {
		chat := c.Chat()
		var err error
		msg, err = helpers.RetrySend(bot, chat, "⏳ Fetching CC usage...", tele.ModeHTML)
		if err != nil {
			return err
		}
		if msg.Chat == nil || msg.Chat.ID == 0 {
			msg.Chat = chat
		}
	}
	delMk := &tele.ReplyMarkup{}
	delRow := tele.Row{delMk.Data("🗑 Delete", "del")}
	formatted, err := fetchUsage()
	if err != nil {
		logger.Error(fmt.Sprintf("handleUsageCommand: %v", err))
		errKb := &tele.ReplyMarkup{}
		errKb.Inline(delRow)
		helpers.RetryEdit(bot, msg, fmt.Sprintf("❌ %s", err.Error()), errKb, tele.ModeHTML)
		return nil
	}
	logger.Info(fmt.Sprintf("handleUsageCommand: parsed output len=%d", len(formatted)))
	chunks := helpers.SplitBody(formatted, 4000)
	if len(chunks) <= 1 {
		okKb := &tele.ReplyMarkup{}
		okKb.Inline(delRow)
		helpers.RetryEdit(bot, msg, formatted, okKb, tele.ModeHTML)
	} else {
		kb := helpers.BuildPageKeyboardWithExtra(1, len(chunks), []tele.Row{delRow})
		if _, err := helpers.RetryEdit(bot, msg, chunks[0]+fmt.Sprintf("\n\n📄 1/%d", len(chunks)), kb, tele.ModeHTML); err == nil {
			bs.Pages.Store(msg.Chat.ID, msg.ID, "", &stores.PageEntry{Chunks: chunks, PermRows: []tele.Row{delRow}})
		}
	}
	logger.Info("handleUsageCommand: done")
	return nil
}

// buildVoiceText builds the voice settings display text.
func buildVoiceText(cfg config.AppConfig) string {
	engine := cfg.VoiceEngine
	if engine == "" {
		engine = "whisper"
	}
	lang := cfg.Language
	if lang == "" {
		lang = "auto"
	}
	text := fmt.Sprintf("🎙 Voice Settings\nEngine: %s", engine)
	if engine == "whisper" {
		model := helpers.CurrentWhisperModelName()
		if model == "" {
			model = "none"
		}
		text += fmt.Sprintf("\nModel: %s", model)
	}
	if engine == "api" {
		baseURL := cfg.VoiceAPIBaseURL
		if baseURL == "" {
			baseURL = "none"
		}
		model := cfg.VoiceAPIModel
		if model == "" {
			model = "none"
		}
		text += fmt.Sprintf("\nBase URL: %s\nModel: %s", baseURL, model)
	}
	text += fmt.Sprintf("\nLanguage: %s", lang)
	return text
}

// buildVoiceMenu builds the voice settings inline keyboard. The api engine button is only
// shown when apiConfigured (cfg.VoiceAPIBaseURL != "") — run `tg-cli voice` to configure it first.
func buildVoiceMenu(engine string, apiConfigured bool) *tele.ReplyMarkup {
	menu := &tele.ReplyMarkup{}
	btnWhisper := menu.Data("🔊 whisper", "voice", "engine:whisper")
	btnSenseVoice := menu.Data("🔊 sensevoice", "voice", "engine:sensevoice")
	btnLangAuto := menu.Data("🌐 auto", "voice", "lang:auto")
	btnLangZh := menu.Data("🇨🇳 zh", "voice", "lang:zh")
	btnLangEn := menu.Data("🇺🇸 en", "voice", "lang:en")
	btnLangJa := menu.Data("🇯🇵 ja", "voice", "lang:ja")
	engineRow := []tele.Btn{btnWhisper, btnSenseVoice}
	if apiConfigured {
		engineRow = append(engineRow, menu.Data("🔊 api", "voice", "engine:api"))
	}
	rows := []tele.Row{
		menu.Row(engineRow...),
	}
	if engine == "" || engine == "whisper" {
		rows = append(rows,
			menu.Row(
				menu.Data("tiny", "voice", "model:tiny"),
				menu.Data("base", "voice", "model:base"),
				menu.Data("small", "voice", "model:small"),
			),
			menu.Row(
				menu.Data("medium", "voice", "model:medium"),
				menu.Data("turbo", "voice", "model:large-v3-turbo"),
				menu.Data("large", "voice", "model:large-v3"),
			),
		)
	}
	rows = append(rows, menu.Row(btnLangAuto, btnLangZh, btnLangEn, btnLangJa))
	menu.Inline(rows...)
	return menu
}

func buildSettingsTopText() string {
	return "⚙️ <b>Bot Settings</b>\nSelect a category:"
}

func buildSettingsTopMenu() *tele.ReplyMarkup {
	menu := &tele.ReplyMarkup{}
	menu.Inline(
		menu.Row(
			menu.Data("🔒 Permission", "settings", "perm"),
			menu.Data("🎤 Voice", "settings", "voice"),
		),
		menu.Row(
			menu.Data("📂 CWD", "settings", "cwd"),
			menu.Data("🔔 Tool Notify", "settings", "toolnotify"),
		),
		menu.Row(
			menu.Data("🗺 Routes", "settings", "routes"),
			menu.Data("📬 Mailbox", "settings", "mailbox"),
		),
		menu.Row(
			menu.Data("📊 Status", "settings", "status"),
			menu.Data("⏰ Cron", "settings", "cron"),
		),
		menu.Row(
			menu.Data("👤 Display Name", "settings", "displayname"),
		),
	)
	appendDeleteButton(menu)
	return menu
}

func appendBackButton(menu *tele.ReplyMarkup) {
	back := menu.Data("⬅️ Back", "settings", "main")
	del := menu.Data("🗑 Delete", "del")
	menu.InlineKeyboard = append(menu.InlineKeyboard, []tele.InlineButton{*back.Inline(), *del.Inline()})
}

// appendDeleteButton appends a 🗑 Delete row (Unique "del").
func appendDeleteButton(menu *tele.ReplyMarkup) {
	btn := menu.Data("🗑 Delete", "del")
	menu.InlineKeyboard = append(menu.InlineKeyboard, []tele.InlineButton{*btn.Inline()})
}

// CaptureExtraRow builds the collapse/expand row for capture/@-forward messages,
// appending 🗑 Delete only for pane-capture entries (isCapture). Shared by the
// ce/p callbacks, SendCaptureReply, and the test endpoint so all paths match.
func CaptureExtraRow(isCapture, expanded bool) tele.Row {
	mk := &tele.ReplyMarkup{}
	var btn tele.Btn
	if expanded {
		btn = mk.Data("📗 Collapse", "ce", "c")
	} else {
		btn = mk.Data("📖 Expand", "ce", "e")
	}
	row := tele.Row{btn}
	if isCapture {
		row = append(row, mk.Data("🗑 Delete", "del"))
	}
	return row
}

// SendSettingsMenu sends the top-level settings menu to chat (topic topicID, 0 = no topic), records it in
// SettingsMenuMsgs, and returns the sent message. Shared by the /bot_settings
// handler and the /test/settings_message endpoint.
func SendSettingsMenu(bs *types.BotState, chat *tele.Chat, topicID int) (*tele.Message, error) {
	sent, err := helpers.RetrySend(bs.Bot, chat, buildSettingsTopText(), inTopic(topicID, buildSettingsTopMenu(), tele.ModeHTML)...)
	if err != nil {
		return nil, err
	}
	bs.SettingsMenuMsgs.Store(sent.ID, true)
	return sent, nil
}

// IsSettingsMenu reports whether the given message ID is a settings menu message.
func IsSettingsMenu(bs *types.BotState, msgID int) bool {
	_, ok := bs.SettingsMenuMsgs.Load(msgID)
	return ok
}

// RenderSettingsSubmenu renders the given settings sub-menu onto msg and reports
// whether `data` matched a known sub-menu. Shared by the "settings" callback and
// the /test/callback "settings" case (the bool lets the test catch an omitted/
// typo'd case; a panic/broken builder surfaces as an HTTP 500).
func RenderSettingsSubmenu(bs *types.BotState, msg *tele.Message, data string) bool {
	switch data {
	case "main":
		helpers.RetryEdit(bs.Bot, msg, buildSettingsTopText(), buildSettingsTopMenu(), tele.ModeHTML)
	case "voice":
		showSettingsVoice(bs.Bot, bs, msg)
	case "cwd":
		showSettingsCwd(bs.Bot, bs, msg)
	case "toolnotify":
		showSettingsToolNotify(bs.Bot, bs, msg)
	case "perm":
		showSettingsPerm(bs.Bot, bs, msg)
	case "routes":
		showSettingsRoutes(bs.Bot, bs, msg)
	case "mailbox":
		showSettingsMailbox(bs.Bot, bs, msg)
	case "status":
		showSettingsStatus(bs.Bot, bs, msg)
	case "cron":
		showSettingsCron(bs.Bot, bs, msg)
	case "displayname":
		showSettingsDisplayName(bs.Bot, bs, msg)
	default:
		return false
	}
	return true
}

func buildPermSubMenu(currentMode string, isAGY ...bool) *tele.ReplyMarkup {
	menu := &tele.ReplyMarkup{}
	modes := []struct{ label, data string }{
		{"Default", "default"},
		{"Plan", "plan"},
		{"Accept edits", "acceptEdits"},
		{"Auto", "auto"},
		{"Bypass", "bypass"},
	}
	if len(isAGY) > 0 && isAGY[0] {
		modes = []struct{ label, data string }{{"Default", "default"}, {"Accept edits", "acceptEdits"}, {"Plan", "plan"}}
	}
	var row1, row2 []tele.Btn
	for i, m := range modes {
		label := m.label
		if m.data == currentMode {
			label = "✅ " + label
		}
		btn := menu.Data(label, "settings_perm", m.data)
		if i < 3 {
			row1 = append(row1, btn)
		} else {
			row2 = append(row2, btn)
		}
	}
	rows := []tele.Row{menu.Row(row1...)}
	if len(row2) > 0 {
		rows = append(rows, menu.Row(row2...))
	}
	menu.Inline(rows...)
	return menu
}

// showSettingsVoice displays the voice settings sub-menu in the settings message.
func showSettingsVoice(bot *tele.Bot, bs *types.BotState, msg *tele.Message) {
	cfg, err := config.LoadAppConfig()
	if err != nil {
		helpers.RetryEdit(bot, msg, "❌ Failed to load config", tele.ModeHTML)
		return
	}
	engine := cfg.VoiceEngine
	if engine == "" {
		engine = "whisper"
	}
	text := buildVoiceText(cfg)
	menu := buildVoiceMenu(engine, cfg.VoiceAPIBaseURL != "")
	appendBackButton(menu)
	helpers.RetryEdit(bot, msg, text, menu, tele.ModeHTML)
}

func buildCwdMenu() *tele.ReplyMarkup {
	menu := &tele.ReplyMarkup{}
	btnTmux := menu.Data("📟 tmux CWD", "cwd", "tmux")
	btnPayload := menu.Data("📦 payload CWD", "cwd", "payload")
	menu.Inline(menu.Row(btnTmux, btnPayload))
	return menu
}

// showSettingsCwd displays the CWD source settings sub-menu in the settings message.
func showSettingsCwd(bot *tele.Bot, bs *types.BotState, msg *tele.Message) {
	cfg, err := config.LoadAppConfig()
	if err != nil {
		helpers.RetryEdit(bot, msg, "❌ Failed to load config", tele.ModeHTML)
		return
	}
	current := cfg.CWDSource
	if current == "" {
		current = "tmux"
	}
	menu := buildCwdMenu()
	appendBackButton(menu)
	helpers.RetryEdit(bot, msg, fmt.Sprintf("📂 <b>CWD Source</b>\nCurrent: %s\n\nSelect source for working directory:", current), menu, tele.ModeHTML)
}

// showSettingsToolNotify displays the tool notification settings sub-menu in the settings message.
func showSettingsToolNotify(bot *tele.Bot, bs *types.BotState, msg *tele.Message) {
	cfg, err := config.LoadAppConfig()
	if err != nil {
		helpers.RetryEdit(bot, msg, "❌ Failed to load config", tele.ModeHTML)
		return
	}
	enabled := cfg.ToolNotifyEnabled == nil || *cfg.ToolNotifyEnabled
	menu := &tele.ReplyMarkup{}
	var rows []tele.Row
	var controlRow []tele.Btn
	var textParts []string
	textParts = append(textParts, "🔔 <b>Tool Notifications</b>")
	if msg.Chat.Type == tele.ChatGroup || msg.Chat.Type == tele.ChatSuperGroup {
		routes, _ := config.LoadRoutes()
		routeFound := false
		for key, route := range routes.NameRouteMap {
			if route.ChatID == msg.Chat.ID {
				routeFound = true
				// Shorten label to fit alongside other buttons in one row
				label := "✅ Forward: ON"
				if route.ToolNotifyOff {
					label = "⬜ Forward: OFF"
				}
				controlRow = append(controlRow, menu.Data(label, "tools_route_toggle", key))
				if route.ToolNotifyOff {
					textParts = append(textParts, "Forward: ⬜ OFF — Forward tool notifications to this group")
				} else {
					textParts = append(textParts, "Forward: ✅ ON — Forward tool notifications to this group")
				}
				break
			}
		}
		if !routeFound {
			textParts = append(textParts, "💡 No route bound to this group")
		}
	}
	globalLabel := "✅ Global: ON"
	if !enabled {
		globalLabel = "⬜ Global: OFF"
	}
	globalStatus := "✅ ON"
	if !enabled {
		globalStatus = "⬜ OFF"
	}
	controlRow = append(controlRow, menu.Data(globalLabel, "verbose", "toggle"))
	textParts = append(textParts, "Global: "+globalStatus+" — Master switch for all tool notifications")
	compactLabel := "⬜ Compact: OFF"
	compactStatus := "⬜ OFF"
	if cfg.ToolNotifyCompact {
		compactLabel = "✅ Compact: ON"
		compactStatus = "✅ ON"
	}
	controlRow = append(controlRow, menu.Data(compactLabel, "tool_compact", "toggle"))
	textParts = append(textParts, "Compact: "+compactStatus+" — Merge tool calls into one message")
	// Place all control buttons on a single row
	rows = append(rows, menu.Row(controlRow...))
	toolsMenu := buildToolsMenu(cfg.ToolNotifyList)
	for _, row := range toolsMenu.InlineKeyboard {
		var btns []tele.Btn
		for _, btn := range row {
			btns = append(btns, tele.Btn{Text: btn.Text, Unique: btn.Unique, Data: btn.Data})
		}
		rows = append(rows, menu.Row(btns...))
	}
	menu.Inline(rows...)
	appendBackButton(menu)
	if len(cfg.ToolNotifyList) > 0 {
		textParts = append(textParts, "Tools: "+strings.Join(cfg.ToolNotifyList, ", "))
	} else {
		textParts = append(textParts, "Tools: (none selected)")
	}
	helpers.RetryEdit(bot, msg, strings.Join(textParts, "\n"), menu, tele.ModeHTML)
}

// showSettingsPerm displays the permission mode settings sub-menu in the settings message.
// Resolves the tmux target from active sessions (works for both private and group chats).
func showSettingsPerm(bot *tele.Bot, bs *types.BotState, msg *tele.Message) {
	var tmuxStr string
	if msg.Chat.Type == tele.ChatGroup || msg.Chat.Type == tele.ChatSuperGroup {
		str, _, err := resolveGroupTarget(bs, msg.Chat.ID, msg.ThreadID)
		if err != nil {
			menu := &tele.ReplyMarkup{}
			appendBackButton(menu)
			errMsg := "💡 No active sessions found."
			if err.Error() == "multiple sessions bound" {
				errMsg = "💡 Multiple sessions bound to this group. Reply to a notification message to target a specific session."
			}
			helpers.RetryEdit(bot, msg, "🔒 <b>Permission Mode</b>\n\n"+errMsg, menu, tele.ModeHTML)
			return
		}
		tmuxStr = str
	} else {
		sessions := bs.SessionState.All()
		if len(sessions) == 0 {
			menu := &tele.ReplyMarkup{}
			appendBackButton(menu)
			helpers.RetryEdit(bot, msg, "🔒 <b>Permission Mode</b>\n\n💡 No active sessions found.", menu, tele.ModeHTML)
			return
		}
		if len(sessions) > 1 {
			menu := &tele.ReplyMarkup{}
			appendBackButton(menu)
			helpers.RetryEdit(bot, msg, "🔒 <b>Permission Mode</b>\n\n💡 Multiple sessions active. Reply to a notification message to target a specific session.", menu, tele.ModeHTML)
			return
		}
		for _, info := range sessions {
			tmuxStr = info.TmuxTarget
		}
	}
	target, err := injector.ParseTarget(tmuxStr)
	if err != nil {
		menu := &tele.ReplyMarkup{}
		appendBackButton(menu)
		helpers.RetryEdit(bot, msg, fmt.Sprintf("🔒 <b>Permission Mode</b>\n\n❌ Invalid target: %v", err), menu, tele.ModeHTML)
		return
	}
	mode, _, err := helpers.DetectPermMode(target)
	if err != nil {
		menu := &tele.ReplyMarkup{}
		appendBackButton(menu)
		helpers.RetryEdit(bot, msg, fmt.Sprintf("🔒 <b>Permission Mode</b>\n\n❌ Detect mode failed: %v", err), menu, tele.ModeHTML)
		return
	}
	menu := buildPermSubMenu(mode, helpers.DetectBackend(tmuxStr) == "agy")
	bs.SettingsMenuMsgs.Store(msg.ID, tmuxStr)
	appendBackButton(menu)
	helpers.RetryEdit(bot, msg, fmt.Sprintf("🔒 <b>Permission Mode</b>\n📟 %s\nCurrent: %s", notify.FormatPaneID(tmuxStr), mode), menu, tele.ModeHTML)
}

func buildRoutesSections(bs *types.BotState) []string {
	routes, _ := config.LoadRoutes()
	sessions := bs.SessionState.All()
	var sections []string
	if len(routes.NameRouteMap) > 0 {
		var lines []string
		lines = append(lines, "📋 Agent routes:")
		for name, route := range routes.NameRouteMap {
			chatName := fmt.Sprintf("%d", route.ChatID)
			if route.Title != "" {
				chatName = fmt.Sprintf("%s (%d)", markdown.EscapeHTML(route.Title), route.ChatID)
			}
			topicStr := ""
			if route.TopicID != 0 {
				topicStr = fmt.Sprintf(", topic=#%d", route.TopicID)
			}
			paneID := ""
			if info := bs.SessionState.FindByName(name); info != nil {
				paneID = " (" + notify.FormatPaneID(info.TmuxTarget) + ")"
			}
			lines = append(lines, fmt.Sprintf("  %s%s → %s%s", markdown.EscapeHTML(name), paneID, chatName, topicStr))
		}
		sections = append(sections, strings.Join(lines, "\n"))
	}
	var unnamedLines []string
	for _, info := range sessions {
		if info.Name != "" {
			continue
		}
		label := notify.FormatPaneID(info.TmuxTarget)
		unnamedLines = append(unnamedLines, fmt.Sprintf("  %s → %s", label, notify.CompressPath(info.CWD)))
	}
	if len(unnamedLines) > 0 {
		sections = append(sections, "📟 Unnamed sessions:\n"+strings.Join(unnamedLines, "\n"))
	}
	return sections
}

// showSettingsRoutes displays the route bindings sub-menu in the settings message.
func showSettingsRoutes(bot *tele.Bot, bs *types.BotState, msg *tele.Message) {
	sections := buildRoutesSections(bs)
	routes, _ := config.LoadRoutes()
	menu := &tele.ReplyMarkup{}
	var rows []tele.Row
	var keys []string
	idx := 1
	for name := range routes.NameRouteMap {
		keys = append(keys, name)
		rows = append(rows, menu.Row(menu.Data(fmt.Sprintf("🗑 Unbind: %s", name), "unbind_select", fmt.Sprintf("%d", idx))))
		idx++
	}
	if msg.Chat.Type == tele.ChatGroup || msg.Chat.Type == tele.ChatSuperGroup {
		sessions := bs.SessionState.All()
		if len(sessions) > 0 {
			rows = append(rows, menu.Row(menu.Data("🔗 Bind session to this group", "settings_bind", "")))
		}
	}
	menu.Inline(rows...)
	appendBackButton(menu)
	if len(keys) > 0 {
		bs.UnbindMenuItems.Store(msg.ID, keys)
	}
	var text string
	if len(sections) == 0 {
		text = "🗺 <b>Routes</b>\nNo active route bindings or sessions."
	} else {
		text = "🗺 <b>Routes</b>\n" + strings.Join(sections, "\n\n")
	}
	helpers.RetryEdit(bot, msg, text, menu, tele.ModeHTML)
}

func buildMailboxContent(chatType tele.ChatType, chatID int64, routes config.Routes) (string, *tele.ReplyMarkup) {
	menu := &tele.ReplyMarkup{}
	if chatType == tele.ChatGroup || chatType == tele.ChatSuperGroup {
		if routes.MailboxChatID == chatID {
			menu.Inline(menu.Row(menu.Data("✅ Bound (click to unbind)", "mailbox_unbind")))
			return fmt.Sprintf("📬 <b>Mailbox Group</b>\nStatus: ✅ Bound as mailbox group\nChat ID: %d", chatID), menu
		}
		if routes.MailboxChatID != 0 {
			menu.Inline(menu.Row(menu.Data("📬 Re-bind to this group", "mailbox_bind")))
			return fmt.Sprintf("📬 <b>Mailbox Group</b>\nStatus: Bound to another group (%d)\nChat ID: %d", routes.MailboxChatID, chatID), menu
		}
		menu.Inline(menu.Row(menu.Data("📬 Bind as mailbox group", "mailbox_bind")))
		return fmt.Sprintf("📬 <b>Mailbox Group</b>\nStatus: No mailbox group set\nChat ID: %d", chatID), menu
	}
	if routes.MailboxChatID != 0 {
		return fmt.Sprintf("📬 <b>Mailbox</b>\nBound to chat %d", routes.MailboxChatID), menu
	}
	return "📬 <b>Mailbox</b>\nNo mailbox group bound. Open /bot_settings → 📬 Mailbox in a group to bind it.", menu
}

// showSettingsMailbox displays the mailbox binding settings sub-menu in the settings message.
func showSettingsMailbox(bot *tele.Bot, bs *types.BotState, msg *tele.Message) {
	routes, _ := config.LoadRoutes()
	text, menu := buildMailboxContent(msg.Chat.Type, msg.Chat.ID, routes)
	appendBackButton(menu)
	helpers.RetryEdit(bot, msg, text, menu, tele.ModeHTML)
}

// showSettingsStatus displays the bot status sub-menu in the settings message.
func showSettingsStatus(bot *tele.Bot, bs *types.BotState, msg *tele.Message) {
	creds, _ := config.LoadCredentials()
	paired := len(creds.PairingAllow.IDs) > 0 || creds.PairingAllow.DefaultChatID != ""
	statusLine := "❌ Not paired"
	if paired {
		statusLine = "✅ Paired and running"
	}
	menu := &tele.ReplyMarkup{}
	appendBackButton(menu)
	helpers.RetryEdit(bot, msg, fmt.Sprintf("📊 <b>Status</b>\nBot: %s", statusLine), menu, tele.ModeHTML)
}

func buildCronContent(jobs []*stores.CronJob, menu *tele.ReplyMarkup) (string, []tele.Row) {
	var text strings.Builder
	var rows []tele.Row
	for _, j := range jobs {
		modeIcon := "🖥️"
		if j.Mode == "inject" {
			modeIcon = "💉"
		}
		onceTag := ""
		if j.Once {
			onceTag = " [once]"
		}
		agentInfo := ""
		if j.AgentName != "" {
			agentInfo = fmt.Sprintf(" → %s", j.AgentName)
		}
		lastRunStr := "never"
		if !j.LastRun.IsZero() {
			lastRunStr = helpers.RelativeTime(j.LastRun)
		}
		nameStr := ""
		if j.Name != "" {
			nameStr = fmt.Sprintf(" <b>%s</b>", j.Name)
		}
		text.WriteString(fmt.Sprintf("%s <code>%s</code>%s%s%s\n📅 %s | Last: %s\n📝 %s\n\n",
			modeIcon, j.ID[:8], nameStr, onceTag, agentInfo, j.Schedule, lastRunStr, j.Prompt))
		btnLabel := "🗑 " + j.ID[:8]
		if j.Name != "" {
			btnLabel = "🗑 " + j.Name
		}
		rows = append(rows, menu.Row(menu.Data(btnLabel, "cron_delete", j.ID)))
	}
	return text.String(), rows
}

// showSettingsCron displays the cron jobs sub-menu in the settings message.
func showSettingsCron(bot *tele.Bot, bs *types.BotState, msg *tele.Message) {
	jobs := bs.CronJobs.All()
	menu := &tele.ReplyMarkup{}
	if len(jobs) == 0 {
		appendBackButton(menu)
		helpers.RetryEdit(bot, msg, "⏰ <b>Cron Jobs</b>\nNo cron jobs configured.", menu, tele.ModeHTML)
		return
	}
	body, rows := buildCronContent(jobs, menu)
	menu.Inline(rows...)
	appendBackButton(menu)
	helpers.RetryEdit(bot, msg, "⏰ <b>Cron Jobs</b>\n\n"+body, menu, tele.ModeHTML)
}

func showSettingsDisplayName(bot *tele.Bot, bs *types.BotState, msg *tele.Message) {
	cfg, err := config.LoadAppConfig()
	if err != nil {
		helpers.RetryEdit(bot, msg, "❌ Failed to load config", tele.ModeHTML)
		return
	}
	current := cfg.DisplayName
	if current == "" {
		current = "(not set)"
	}
	menu := &tele.ReplyMarkup{}
	menu.Inline(menu.Row(menu.Data("✏️ Set Name", "settings_displayname", "set")))
	appendBackButton(menu)
	helpers.RetryEdit(bot, msg, fmt.Sprintf("👤 <b>Display Name</b>\nCurrent: %s\n\nClick \"Set Name\" then reply to set your display name.", current), menu, tele.ModeHTML)
}
