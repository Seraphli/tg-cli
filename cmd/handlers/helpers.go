package handlers

// helpers.go contains internal helper functions for the handlers package.
// These bridge cmd/helpers functions with BotState fields.

import (
	"errors"
	"fmt"
	"os/exec"
	"regexp"
	"sort"
	"strconv"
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
	"github.com/Seraphli/tg-cli/internal/telegram"
	"github.com/gotd/td/tg"
)

// CaptureHeader is the standard header prefix for pane capture messages.
const CaptureHeader = helpers.CaptureHeader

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
		ResolveChat: func(target string) (int64, int) {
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

// handlePermCommand handles /bot_perm_<cmd>.
func handlePermCommand(c *incoming, target injector.TmuxTarget) error {
	cmd := strings.TrimPrefix(c.msg.Message, "/bot_perm_")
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

// A non-forum reply can also carry a top message ID.
func topicOf(m *tg.Message) int {
	if m != nil {
		if r, ok := m.ReplyTo.(*tg.MessageReplyHeader); ok && r.ForumTopic {
			if r.ReplyToTopID > 0 {
				return r.ReplyToTopID
			}
			return r.ReplyToMsgID
		}
	}
	return 0
}

// SendCaptureReply sends a pane capture on its last page, or collapsed for rewind.
func SendCaptureReply(bot *telegram.Client, chat int64, topicID int, pages *stores.PageCacheStore, content string, collapsed bool) (int, error) {
	cfg, _ := config.LoadAppConfig()
	entry := &stores.PageEntry{
		Source: &stores.PageSource{Raw: content}, Header: CaptureHeader,
		Rich: true, TopicID: topicID, Collapsed: collapsed,
	}
	if err := rebuildCapturePages(entry, helpers.PageRich, cfg.RichMaxRunes); err != nil {
		return 0, err
	}
	entry.CurrentPage = len(entry.Chunks)
	text, _, markup := buildPageView(entry)
	var delivery helpers.RichDelivery
	sent, err := helpers.RetrySendRich(bot, chat, text, helpers.RichSendOpts{
		TopicID: topicID, Markup: markup, SkipEntityDetection: true, LegacyHTML: text, Delivery: &delivery,
	})
	if errors.Is(err, helpers.ErrLegacyPageLimit) {
		if err := rebuildCapturePages(entry, helpers.PageLegacy, 0); err != nil {
			return 0, err
		}
		entry.CurrentPage = len(entry.Chunks)
		text, _, markup = buildPageView(entry)
		sent, err = helpers.RetrySend(bot, chat, text, helpers.SendOpts{TopicID: topicID, HTML: true, Markup: markup})
		delivery.Legacy = true
	}
	if err != nil {
		return 0, err
	}
	if sent == 0 {
		return 0, errors.New("capture send returned no message ID")
	}
	entry.Rich = !delivery.Legacy
	pages.Store(chat, sent, "", entry)
	logger.Info(fmt.Sprintf("Capture reply sent: chat=%s msg_id=%d chunks=%d collapsed=%v", strconv.FormatInt(chat, 10), sent, len(entry.Chunks), collapsed))
	return sent, nil
}

func rebuildCapturePages(entry *stores.PageEntry, format helpers.PageFormat, maxRunes int) error {
	if err := helpers.BuildCollapsiblePages(entry, format, maxRunes); err != nil {
		return err
	}
	tail := []rune(helpers.ShortenSeparators(captureTail(entry.Source.Raw)))
	render := func(start int) string {
		return CaptureCollapsedHeader + markdown.EscapeHTML(string(tail[start:]))
	}
	check := helpers.CheckLegacyPageHTML
	if format == helpers.PageRich {
		check = func(text string) error { return helpers.CheckRichPageHTML(text, maxRunes) }
	}
	if err := check(CaptureCollapsedHeader); err != nil {
		return err
	}
	start := sort.Search(len(tail), func(i int) bool { return check(render(i)) == nil })
	entry.CollapsedText = render(start)
	return nil
}

// captureTail is the last captureTailLines lines of a pane capture with the trailing blank lines dropped: the body of the collapsed view.
func captureTail(content string) string {
	lines := strings.Split(strings.TrimRight(content, " \t\r\n"), "\n")
	return strings.Join(lines[max(len(lines)-captureTailLines, 0):], "\n")
}

// handleCaptureCommand handles /bot_capture and /p (collapsed false: the expanded view) and posts the pane after a failed /rewind list (collapsed true).
func handleCaptureCommand(bs *types.BotState, c *incoming, target injector.TmuxTarget, collapsed bool) error {
	logger.Debug(fmt.Sprintf("handleCaptureCommand: target=%v", target))
	content, err := injector.CapturePane(target)
	if err != nil {
		return c.replyText(fmt.Sprintf("❌ Capture failed: %v", err))
	}
	logger.Debug(fmt.Sprintf("handleCaptureCommand: captured %d bytes", len(content)))
	if content == "" {
		return c.replyText("(empty pane)")
	}
	_, err = SendCaptureReply(c.bot, c.chatID, c.topicID, bs.Pages, content, collapsed)
	return err
}

func replyCommandResult(c *incoming, text string) error {
	for {
		err := c.replyText(text)
		wait, flooded := helpers.FloodWait(err)
		if !flooded {
			return err
		}
		time.Sleep(wait)
	}
}

// handleEscapeCommand handles /bot_escape: one raw Escape in every state.
func handleEscapeCommand(c *incoming, target injector.TmuxTarget) error {
	if err := injector.SendKeys(target, "Escape"); err != nil {
		return c.replyText(fmt.Sprintf("❌ Escape failed: %v", err))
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
func handleInterruptCommand(bs *types.BotState, c *incoming, target injector.TmuxTarget) error {
	sent, err := interruptSession(bs, target)
	if err != nil {
		return c.replyText(fmt.Sprintf("❌ Escape failed: %v", err))
	}
	if !sent {
		return replyCommandResult(c, "💤 Agent is idle, nothing sent. /bot_escape sends a raw Escape.")
	}
	return replyCommandResult(c, "⏹ Escape sent")
}

// handleEscapeFamily routes /bot_escape (raw Escape) and /t, /stop (busy-only).
func handleEscapeFamily(bs *types.BotState, c *incoming, target injector.TmuxTarget) error {
	if text := c.msg.Message; text == "/bot_escape" || strings.HasPrefix(text, "/bot_escape@") {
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

// handleUsageCommand handles /bot_usage.
func handleUsageCommand(bs *types.BotState, c *incoming) error {
	id, err := helpers.RetrySend(bs.Bot, c.chatID, "⏳ Fetching usage...", helpers.SendOpts{TopicID: c.topicID, HTML: true})
	msg := telegram.MessageAt(c.chatID, id)
	if err != nil {
		return err
	}
	delKb := &tg.ReplyInlineMarkup{}
	appendDeleteButton(delKb)
	formatted, claudeCache, codexCache, apiErr := helpers.FetchMergedUsage(claudeUsageCache, codexUsageCache)
	claudeUsageCache = claudeCache
	codexUsageCache = codexCache
	if apiErr != nil {
		logger.Error(fmt.Sprintf("handleUsageCommand: %v", apiErr))
		helpers.RetryEdit(bs.Bot, msg, fmt.Sprintf("❌ %s", apiErr.Error()), helpers.SendOpts{HTML: true, Markup: delKb})
		return nil
	}
	logger.Info(fmt.Sprintf("handleUsageCommand: usage fetched len=%d", len(formatted)))
	helpers.RetryEdit(bs.Bot, msg, formatted, helpers.SendOpts{HTML: true, Markup: delKb})
	return nil
}

var claudeUsageCache *helpers.UsageCacheEntry
var codexUsageCache *helpers.UsageCacheEntry

// handleUsageCommandAPI fetches CC usage from the Anthropic OAuth API.
func handleUsageCommandAPI(bs *types.BotState, c *incoming, existingMsg *tg.Message) error {
	bot := bs.Bot
	var msg *tg.Message
	if existingMsg != nil {
		msg = existingMsg
	} else {
		id, err := helpers.RetrySend(bot, c.chatID, "⏳ Fetching CC usage...", helpers.SendOpts{HTML: true, TopicID: c.topicID})
		msg = telegram.MessageAt(c.chatID, id)
		if err != nil {
			return err
		}
	}
	delKb := &tg.ReplyInlineMarkup{}
	appendDeleteButton(delKb)
	var apiErr error
	var formatted string
	formatted, claudeUsageCache, apiErr = helpers.FetchUsageFormatted(claudeUsageCache)
	if apiErr != nil {
		logger.Error(fmt.Sprintf("handleUsageCommand: %v", apiErr))
		helpers.RetryEdit(bot, msg, fmt.Sprintf("❌ %s", apiErr.Error()), helpers.SendOpts{HTML: true, Markup: delKb})
		return nil
	}
	logger.Info(fmt.Sprintf("handleUsageCommand: usage fetched len=%d", len(formatted)))
	helpers.RetryEdit(bot, msg, formatted, helpers.SendOpts{HTML: true, Markup: delKb})
	logger.Info("handleUsageCommand: done")
	return nil
}

// handleUsageCommandTmux fetches CC usage via a temporary tmux session.
func handleUsageCommandTmux(bs *types.BotState, c *incoming, existingMsg *tg.Message, fetchUsage func() (string, error)) error {
	bot := bs.Bot
	var msg *tg.Message
	if existingMsg != nil {
		msg = existingMsg
	} else {
		chat := c.chatID
		id, err := helpers.RetrySend(bot, chat, "⏳ Fetching CC usage...", helpers.SendOpts{HTML: true, TopicID: c.topicID})
		msg = telegram.MessageAt(c.chatID, id)
		if err != nil {
			return err
		}
	}
	delRow := helpers.Row(helpers.Button("🗑 Delete", "del"))
	formatted, err := fetchUsage()
	if err != nil {
		logger.Error(fmt.Sprintf("handleUsageCommand: %v", err))
		errKb := helpers.Keyboard(delRow)
		helpers.RetryEdit(bot, msg, fmt.Sprintf("❌ %s", err.Error()), helpers.SendOpts{HTML: true, Markup: errKb})
		return nil
	}
	logger.Info(fmt.Sprintf("handleUsageCommand: parsed output len=%d", len(formatted)))
	chunks := helpers.SplitBody(formatted, 4000)
	if len(chunks) <= 1 {
		okKb := helpers.Keyboard(delRow)
		helpers.RetryEdit(bot, msg, formatted, helpers.SendOpts{HTML: true, Markup: okKb})
	} else {
		kb := helpers.BuildPageKeyboardWithExtra(1, len(chunks), []tg.KeyboardInlineButtonRow{delRow})
		if err := helpers.RetryEdit(bot, msg, chunks[0]+fmt.Sprintf("\n\n📄 1/%d", len(chunks)), helpers.SendOpts{HTML: true, Markup: kb}); err == nil {
			bs.Pages.Store(telegram.ChatID(msg.PeerID), msg.ID, "", &stores.PageEntry{TopicID: c.topicID, Chunks: chunks, PermRows: []tg.KeyboardInlineButtonRow{delRow}})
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
func buildVoiceMenu(engine string, apiConfigured bool) *tg.ReplyInlineMarkup {
	menu := &tg.ReplyInlineMarkup{}
	btnWhisper := helpers.Button("🔊 whisper", "voice", "engine:whisper")
	btnSenseVoice := helpers.Button("🔊 sensevoice", "voice", "engine:sensevoice")
	btnLangAuto := helpers.Button("🌐 auto", "voice", "lang:auto")
	btnLangZh := helpers.Button("🇨🇳 zh", "voice", "lang:zh")
	btnLangEn := helpers.Button("🇺🇸 en", "voice", "lang:en")
	btnLangJa := helpers.Button("🇯🇵 ja", "voice", "lang:ja")
	engineRow := []tg.KeyboardInlineButton{btnWhisper, btnSenseVoice}
	if apiConfigured {
		engineRow = append(engineRow, helpers.Button("🔊 api", "voice", "engine:api"))
	}
	rows := []tg.KeyboardInlineButtonRow{
		helpers.Row(engineRow...),
	}
	if engine == "" || engine == "whisper" {
		rows = append(rows,
			helpers.Row(
				helpers.Button("tiny", "voice", "model:tiny"),
				helpers.Button("base", "voice", "model:base"),
				helpers.Button("small", "voice", "model:small"),
			),
			helpers.Row(
				helpers.Button("medium", "voice", "model:medium"),
				helpers.Button("turbo", "voice", "model:large-v3-turbo"),
				helpers.Button("large", "voice", "model:large-v3"),
			),
		)
	}
	rows = append(rows, helpers.Row(btnLangAuto, btnLangZh, btnLangEn, btnLangJa))
	menu = helpers.Keyboard(rows...)
	return menu
}

func buildSettingsTopText() string {
	return "⚙️ <b>Bot Settings</b>\nSelect a category:"
}

func buildSettingsTopMenu() *tg.ReplyInlineMarkup {
	menu := helpers.Keyboard(
		helpers.Row(
			helpers.Button("🔒 Permission", "settings", "perm"),
			helpers.Button("🎤 Voice", "settings", "voice"),
		),
		helpers.Row(
			helpers.Button("📂 CWD", "settings", "cwd"),
			helpers.Button("🔔 Tool Notify", "settings", "toolnotify"),
		),
		helpers.Row(
			helpers.Button("🗺 Routes", "settings", "routes"),
			helpers.Button("📬 Mailbox", "settings", "mailbox"),
		),
		helpers.Row(
			helpers.Button("📊 Status", "settings", "status"),
			helpers.Button("⏰ Cron", "settings", "cron"),
		),
		helpers.Row(
			helpers.Button("👤 Display Name", "settings", "displayname"),
		),
	)
	appendDeleteButton(menu)
	return menu
}

func appendBackButton(menu *tg.ReplyInlineMarkup) {
	back := helpers.Button("⬅️ Back", "settings", "main")
	del := helpers.Button("🗑 Delete", "del")
	menu.Rows = append(menu.Rows, helpers.Row(back, del))
}

// appendDeleteButton appends a 🗑 Delete row (Unique "del").
func appendDeleteButton(menu *tg.ReplyInlineMarkup) {
	btn := helpers.Button("🗑 Delete", "del")
	menu.Rows = append(menu.Rows, helpers.Row(btn))
}

// SendSettingsMenu sends the top-level settings menu to chat (topic topicID, 0 = no topic), records it in
// SettingsMenuMsgs, and returns the sent message ID.
func SendSettingsMenu(bs *types.BotState, chat int64, topicID int) (int, error) {
	sent, err := helpers.RetrySend(bs.Bot, chat, buildSettingsTopText(), helpers.SendOpts{TopicID: topicID, Markup: buildSettingsTopMenu(), HTML: true})
	if err != nil {
		return 0, err
	}
	bs.SettingsMenuMsgs.Store(stores.MessageKey(chat, sent), true)
	return sent, nil
}

// IsSettingsMenu reports whether the given message ID is a settings menu message.
func IsSettingsMenu(bs *types.BotState, chatID int64, msgID int) bool {
	_, ok := bs.SettingsMenuMsgs.Load(stores.MessageKey(chatID, msgID))
	return ok
}

// RenderSettingsSubmenu renders the given settings sub-menu onto msg and reports
// whether data matched a known sub-menu.
func RenderSettingsSubmenu(bs *types.BotState, msg *tg.Message, data string) bool {
	switch data {
	case "main":
		helpers.RetryEdit(bs.Bot, msg, buildSettingsTopText(), helpers.SendOpts{HTML: true, Markup: buildSettingsTopMenu()})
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

func buildPermSubMenu(currentMode string, isAGY ...bool) *tg.ReplyInlineMarkup {
	menu := &tg.ReplyInlineMarkup{}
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
	var row1, row2 []tg.KeyboardInlineButton
	for i, m := range modes {
		label := m.label
		if m.data == currentMode {
			label = "✅ " + label
		}
		btn := helpers.Button(label, "settings_perm", m.data)
		if i < 3 {
			row1 = append(row1, btn)
		} else {
			row2 = append(row2, btn)
		}
	}
	rows := []tg.KeyboardInlineButtonRow{helpers.Row(row1...)}
	if len(row2) > 0 {
		rows = append(rows, helpers.Row(row2...))
	}
	menu = helpers.Keyboard(rows...)
	return menu
}

// showSettingsVoice displays the voice settings sub-menu in the settings message.
func showSettingsVoice(bot *telegram.Client, bs *types.BotState, msg *tg.Message) {
	cfg, err := config.LoadAppConfig()
	if err != nil {
		helpers.RetryEdit(bot, msg, "❌ Failed to load config", helpers.SendOpts{HTML: true})
		return
	}
	engine := cfg.VoiceEngine
	if engine == "" {
		engine = "whisper"
	}
	text := buildVoiceText(cfg)
	menu := buildVoiceMenu(engine, cfg.VoiceAPIBaseURL != "")
	appendBackButton(menu)
	helpers.RetryEdit(bot, msg, text, helpers.SendOpts{HTML: true, Markup: menu})
}

func buildCwdMenu() *tg.ReplyInlineMarkup {
	menu := &tg.ReplyInlineMarkup{}
	btnTmux := helpers.Button("📟 tmux CWD", "cwd", "tmux")
	btnPayload := helpers.Button("📦 payload CWD", "cwd", "payload")
	menu = helpers.Keyboard(helpers.Row(btnTmux, btnPayload))
	return menu
}

// showSettingsCwd displays the CWD source settings sub-menu in the settings message.
func showSettingsCwd(bot *telegram.Client, bs *types.BotState, msg *tg.Message) {
	cfg, err := config.LoadAppConfig()
	if err != nil {
		helpers.RetryEdit(bot, msg, "❌ Failed to load config", helpers.SendOpts{HTML: true})
		return
	}
	current := cfg.CWDSource
	if current == "" {
		current = "tmux"
	}
	menu := buildCwdMenu()
	appendBackButton(menu)
	helpers.RetryEdit(bot, msg, fmt.Sprintf("📂 <b>CWD Source</b>\nCurrent: %s\n\nSelect source for working directory:", current), helpers.SendOpts{HTML: true, Markup: menu})
}

// showSettingsToolNotify displays the tool notification settings sub-menu in the settings message.
func showSettingsToolNotify(bot *telegram.Client, bs *types.BotState, msg *tg.Message) {
	cfg, err := config.LoadAppConfig()
	if err != nil {
		helpers.RetryEdit(bot, msg, "❌ Failed to load config", helpers.SendOpts{HTML: true})
		return
	}
	enabled := cfg.ToolNotifyEnabled == nil || *cfg.ToolNotifyEnabled
	menu := &tg.ReplyInlineMarkup{}
	var rows []tg.KeyboardInlineButtonRow
	var controlRow []tg.KeyboardInlineButton
	var textParts []string
	textParts = append(textParts, "🔔 <b>Tool Notifications</b>")
	if telegram.ChatID(msg.PeerID) < 0 {
		routes, _ := config.LoadRoutes()
		routeFound := false
		for key, route := range routes.NameRouteMap {
			if route.ChatID == telegram.ChatID(msg.PeerID) {
				routeFound = true
				// Shorten label to fit alongside other buttons in one row
				label := "✅ Forward: ON"
				if route.ToolNotifyOff {
					label = "⬜ Forward: OFF"
				}
				controlRow = append(controlRow, helpers.Button(label, "tools_route_toggle", key))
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
	controlRow = append(controlRow, helpers.Button(globalLabel, "verbose", "toggle"))
	textParts = append(textParts, "Global: "+globalStatus+" — Master switch for all tool notifications")
	compactLabel := "⬜ Compact: OFF"
	compactStatus := "⬜ OFF"
	if cfg.ToolNotifyCompact {
		compactLabel = "✅ Compact: ON"
		compactStatus = "✅ ON"
	}
	controlRow = append(controlRow, helpers.Button(compactLabel, "tool_compact", "toggle"))
	textParts = append(textParts, "Compact: "+compactStatus+" — Merge tool calls into one message")
	// Place all control buttons on a single row
	rows = append(rows, helpers.Row(controlRow...))
	toolsMenu := buildToolsMenu(cfg.ToolNotifyList)
	rows = append(rows, toolsMenu.Rows...)
	menu = helpers.Keyboard(rows...)
	appendBackButton(menu)
	if len(cfg.ToolNotifyList) > 0 {
		textParts = append(textParts, "Tools: "+strings.Join(cfg.ToolNotifyList, ", "))
	} else {
		textParts = append(textParts, "Tools: (none selected)")
	}
	helpers.RetryEdit(bot, msg, strings.Join(textParts, "\n"), helpers.SendOpts{HTML: true, Markup: menu})
}

// showSettingsPerm displays the permission mode settings sub-menu in the settings message.
// Resolves the tmux target from active sessions (works for both private and group chats).
func showSettingsPerm(bot *telegram.Client, bs *types.BotState, msg *tg.Message) {
	var tmuxStr string
	if telegram.ChatID(msg.PeerID) < 0 {
		str, _, err := resolveGroupTarget(bs, telegram.ChatID(msg.PeerID), topicOf(msg))
		if err != nil {
			menu := &tg.ReplyInlineMarkup{}
			appendBackButton(menu)
			errMsg := "💡 No active sessions found."
			if err.Error() == "multiple sessions bound" {
				errMsg = "💡 Multiple sessions bound to this group. Reply to a notification message to target a specific session."
			}
			helpers.RetryEdit(bot, msg, "🔒 <b>Permission Mode</b>\n\n"+errMsg, helpers.SendOpts{HTML: true, Markup: menu})
			return
		}
		tmuxStr = str
	} else {
		sessions := bs.SessionState.All()
		if len(sessions) == 0 {
			menu := &tg.ReplyInlineMarkup{}
			appendBackButton(menu)
			helpers.RetryEdit(bot, msg, "🔒 <b>Permission Mode</b>\n\n💡 No active sessions found.", helpers.SendOpts{HTML: true, Markup: menu})
			return
		}
		if len(sessions) > 1 {
			menu := &tg.ReplyInlineMarkup{}
			appendBackButton(menu)
			helpers.RetryEdit(bot, msg, "🔒 <b>Permission Mode</b>\n\n💡 Multiple sessions active. Reply to a notification message to target a specific session.", helpers.SendOpts{HTML: true, Markup: menu})
			return
		}
		for _, info := range sessions {
			tmuxStr = info.TmuxTarget
		}
	}
	target, err := injector.ParseTarget(tmuxStr)
	if err != nil {
		menu := &tg.ReplyInlineMarkup{}
		appendBackButton(menu)
		helpers.RetryEdit(bot, msg, fmt.Sprintf("🔒 <b>Permission Mode</b>\n\n❌ Invalid target: %v", err), helpers.SendOpts{HTML: true, Markup: menu})
		return
	}
	mode, _, err := helpers.DetectPermMode(target)
	if err != nil {
		menu := &tg.ReplyInlineMarkup{}
		appendBackButton(menu)
		helpers.RetryEdit(bot, msg, fmt.Sprintf("🔒 <b>Permission Mode</b>\n\n❌ Detect mode failed: %v", err), helpers.SendOpts{HTML: true, Markup: menu})
		return
	}
	menu := buildPermSubMenu(mode, helpers.DetectBackend(tmuxStr) == "agy")
	bs.SettingsMenuMsgs.Store(stores.MessageKey(telegram.ChatID(msg.PeerID), msg.ID), tmuxStr)
	appendBackButton(menu)
	helpers.RetryEdit(bot, msg, fmt.Sprintf("🔒 <b>Permission Mode</b>\n📟 %s\nCurrent: %s", notify.FormatPaneID(tmuxStr), mode), helpers.SendOpts{HTML: true, Markup: menu})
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
func showSettingsRoutes(bot *telegram.Client, bs *types.BotState, msg *tg.Message) {
	sections := buildRoutesSections(bs)
	routes, _ := config.LoadRoutes()
	menu := &tg.ReplyInlineMarkup{}
	var rows []tg.KeyboardInlineButtonRow
	var keys []string
	idx := 1
	for name := range routes.NameRouteMap {
		keys = append(keys, name)
		rows = append(rows, helpers.Row(helpers.Button(fmt.Sprintf("🗑 Unbind: %s", name), "unbind_select", fmt.Sprintf("%d", idx))))
		idx++
	}
	if telegram.ChatID(msg.PeerID) < 0 {
		sessions := bs.SessionState.All()
		if len(sessions) > 0 {
			rows = append(rows, helpers.Row(helpers.Button("🔗 Bind session to this group", "settings_bind", "")))
		}
	}
	menu.Rows = rows
	appendBackButton(menu)
	if len(keys) > 0 {
		bs.UnbindMenuItems.Store(stores.MessageKey(telegram.ChatID(msg.PeerID), msg.ID), keys)
	}
	var text string
	if len(sections) == 0 {
		text = "🗺 <b>Routes</b>\nNo active route bindings or sessions."
	} else {
		text = "🗺 <b>Routes</b>\n" + strings.Join(sections, "\n\n")
	}
	helpers.RetryEdit(bot, msg, text, helpers.SendOpts{HTML: true, Markup: menu})
}

func buildMailboxContent(chatID int64, routes config.Routes) (string, *tg.ReplyInlineMarkup) {
	menu := &tg.ReplyInlineMarkup{}
	if chatID < 0 {
		if routes.MailboxChatID == chatID {
			menu = helpers.Keyboard(helpers.Row(helpers.Button("✅ Bound (click to unbind)", "mailbox_unbind")))
			return fmt.Sprintf("📬 <b>Mailbox Group</b>\nStatus: ✅ Bound as mailbox group\nChat ID: %d", chatID), menu
		}
		if routes.MailboxChatID != 0 {
			menu = helpers.Keyboard(helpers.Row(helpers.Button("📬 Re-bind to this group", "mailbox_bind")))
			return fmt.Sprintf("📬 <b>Mailbox Group</b>\nStatus: Bound to another group (%d)\nChat ID: %d", routes.MailboxChatID, chatID), menu
		}
		menu = helpers.Keyboard(helpers.Row(helpers.Button("📬 Bind as mailbox group", "mailbox_bind")))
		return fmt.Sprintf("📬 <b>Mailbox Group</b>\nStatus: No mailbox group set\nChat ID: %d", chatID), menu
	}
	if routes.MailboxChatID != 0 {
		return fmt.Sprintf("📬 <b>Mailbox</b>\nBound to chat %d", routes.MailboxChatID), menu
	}
	return "📬 <b>Mailbox</b>\nNo mailbox group bound. Open /bot_settings → 📬 Mailbox in a group to bind it.", menu
}

// showSettingsMailbox displays the mailbox binding settings sub-menu in the settings message.
func showSettingsMailbox(bot *telegram.Client, bs *types.BotState, msg *tg.Message) {
	routes, _ := config.LoadRoutes()
	text, menu := buildMailboxContent(telegram.ChatID(msg.PeerID), routes)
	appendBackButton(menu)
	helpers.RetryEdit(bot, msg, text, helpers.SendOpts{HTML: true, Markup: menu})
}

// showSettingsStatus displays the bot status sub-menu in the settings message.
func showSettingsStatus(bot *telegram.Client, bs *types.BotState, msg *tg.Message) {
	creds, _ := config.LoadCredentials()
	paired := len(creds.PairingAllow.IDs) > 0 || creds.PairingAllow.DefaultChatID != ""
	statusLine := "❌ Not paired"
	if paired {
		statusLine = "✅ Paired and running"
	}
	menu := &tg.ReplyInlineMarkup{}
	appendBackButton(menu)
	helpers.RetryEdit(bot, msg, fmt.Sprintf("📊 <b>Status</b>\nBot: %s", statusLine), helpers.SendOpts{HTML: true, Markup: menu})
}

func buildCronContent(jobs []*stores.CronJob) (string, []tg.KeyboardInlineButtonRow) {
	var text strings.Builder
	var rows []tg.KeyboardInlineButtonRow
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
		rows = append(rows, helpers.Row(helpers.Button(btnLabel, "cron_delete", j.ID)))
	}
	return text.String(), rows
}

// showSettingsCron displays the cron jobs sub-menu in the settings message.
func showSettingsCron(bot *telegram.Client, bs *types.BotState, msg *tg.Message) {
	jobs := bs.CronJobs.All()
	menu := &tg.ReplyInlineMarkup{}
	if len(jobs) == 0 {
		appendBackButton(menu)
		helpers.RetryEdit(bot, msg, "⏰ <b>Cron Jobs</b>\nNo cron jobs configured.", helpers.SendOpts{HTML: true, Markup: menu})
		return
	}
	body, rows := buildCronContent(jobs)
	menu = helpers.Keyboard(rows...)
	appendBackButton(menu)
	helpers.RetryEdit(bot, msg, "⏰ <b>Cron Jobs</b>\n\n"+body, helpers.SendOpts{HTML: true, Markup: menu})
}

func showSettingsDisplayName(bot *telegram.Client, bs *types.BotState, msg *tg.Message) {
	cfg, err := config.LoadAppConfig()
	if err != nil {
		helpers.RetryEdit(bot, msg, "❌ Failed to load config", helpers.SendOpts{HTML: true})
		return
	}
	current := cfg.DisplayName
	if current == "" {
		current = "(not set)"
	}
	menu := helpers.Keyboard(helpers.Row(helpers.Button("✏️ Set Name", "settings_displayname", "set")))
	appendBackButton(menu)
	helpers.RetryEdit(bot, msg, fmt.Sprintf("👤 <b>Display Name</b>\nCurrent: %s\n\nClick \"Set Name\" then reply to set your display name.", current), helpers.SendOpts{HTML: true, Markup: menu})
}
