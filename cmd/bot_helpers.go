package cmd

import (
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/Seraphli/tg-cli/cmd/helpers"
	"github.com/Seraphli/tg-cli/cmd/stores"
	"github.com/Seraphli/tg-cli/internal/config"
	"github.com/Seraphli/tg-cli/internal/injector"
	"github.com/Seraphli/tg-cli/internal/logger"
	"github.com/Seraphli/tg-cli/internal/markdown"
	"github.com/Seraphli/tg-cli/internal/notify"
	"github.com/Seraphli/tg-cli/internal/pairing"
	"github.com/Seraphli/tg-cli/internal/telegram"
	"github.com/gotd/td/tg"
	"gopkg.in/natefinch/lumberjack.v2"
)

func processTranscriptUpdates(bs *BotState, sessionID, transcriptPath string, isQuestion ...bool) string {
	if transcriptPath == "" || sessionID == "" {
		return ""
	}
	lock := bs.SessionCounts.GetLock(sessionID)
	lock.Lock()
	defer lock.Unlock()
	var texts []string
	offset, known := bs.SessionCounts.Offsets[sessionID]
	question := len(isQuestion) > 0 && isQuestion[0]
	// Start unknown sessions (e.g. after bot restart) without sending history
	if !known {
		if question {
			// For AskUserQuestion, keep the last assistant message so it goes out with the question
			all, end := helpers.ReadAssistantTextsFrom(transcriptPath, 0)
			offset = end
			if len(all) > 0 {
				texts = all[len(all)-1:]
			}
		} else {
			offset = helpers.TranscriptSize(transcriptPath)
		}
		logger.Debug(fmt.Sprintf("Initialized session offset: session=%s offset=%d", sessionID, offset))
	}
	// Empty tool updates must not stall the hook queue. Allow one late write after restart.
	more, end := helpers.ReadAssistantTextsFrom(transcriptPath, offset)
	texts = append(texts, more...)
	retries := 0
	if question {
		retries = 5
	} else if !known {
		retries = 1
	}
	for retry := 0; len(texts) == 0 && retry < retries; retry++ {
		time.Sleep(500 * time.Millisecond)
		texts, end = helpers.ReadAssistantTextsFrom(transcriptPath, offset)
	}
	bs.SessionCounts.Offsets[sessionID] = end
	var newTexts []string
	for _, text := range texts {
		if strings.TrimSpace(text) != "" {
			newTexts = append(newTexts, strings.TrimSpace(text))
		}
	}
	return strings.Join(newTexts, "\n\n")
}

func sendEventNotification(bs *BotState, chat int64, sessionID, event, project, cwd, tmuxTarget, body, toolName, agentName string, topicID int) int {
	id, _ := deliverEventNotification(bs, chat, sessionID, event, project, cwd, tmuxTarget, body, toolName, agentName, topicID)
	return id
}

func deliverEventNotification(bs *BotState, chat int64, sessionID, event, project, cwd, tmuxTarget, body, toolName, agentName string, topicID int, owners ...telegram.Owner) (int, error) {
	chatID := strconv.FormatInt(chat, 10)
	var opts helpers.RichSendOpts
	var randomID int64
	if len(owners) > 0 {
		o := owners[0]
		opts.Owner = o
		opts.Prepared = func(id int64) error { randomID = id; return nil }
		if o.Kind == "stop" {
			var directID int64
			if o.TurnID == "" && o.PromptID == "" && o.MessageID == "" && bs.Streams != nil {
				ss := bs.Streams.Session(sessionID)
				ss.DataMu.Lock()
				directID = ss.DirectStopID
				ss.DataMu.Unlock()
				opts.Prepared = func(id int64) error {
					randomID = id
					ss.DataMu.Lock()
					ss.DirectStopID = id
					ss.DataMu.Unlock()
					return nil
				}
			}
			rows, err := bs.Bot.PendingSends(bs.Bot.Context)
			if err != nil {
				return 0, err
			}
			for _, row := range rows {
				r := row.Owner
				if row.ChatID != chat || row.TopicID != topicID || r.SessionID != o.SessionID {
					continue
				}
				if r.Kind != "stop" && (r.Kind != "final" || o.Mismatch) {
					continue
				}
				if o.TurnID != "" && r.TurnID != "" {
					if o.TurnID != r.TurnID {
						continue
					}
				} else if o.PromptID != "" && r.PromptID != "" {
					if o.PromptID != r.PromptID {
						continue
					}
				} else if row.RandomID != directID && (o.MessageID == "" || o.MessageID != r.MessageID) {
					continue
				}
				return 0, &telegram.PendingError{RandomID: row.RandomID}
			}
		}
	}
	finish := func(id int) (int, error) {
		if randomID != 0 {
			_ = helpers.FinishPrepared(bs.Bot, randomID, id)
		}
		return id, nil
	}
	backend := "cc"
	info := bs.SessionState.FindInfoByID(sessionID)
	backendInfo := info
	if backendInfo == nil {
		backendInfo = bs.SessionState.FindInfoByTarget(tmuxTarget)
	}
	if backendInfo != nil && backendInfo.Backend != "" {
		backend = backendInfo.Backend
	}
	nd := notify.NotificationData{
		Event: event, Project: project, CWD: cwd, TmuxTarget: tmuxTarget, Body: body,
		ToolName: toolName, AgentName: agentName, Backend: backend,
		CLICommand: helpers.GetPaneCLICommand(tmuxTarget), ContextUsedPct: -1,
	}
	if event != notify.PostCompactEvent {
		if usage, ok := helpers.ReadSessionContextUsage(sessionID, info); ok {
			nd.ContextUsedPct, nd.ContextUsedTokens, nd.ContextWindowSize = int(usage.Percent), usage.UsedTokens, usage.WindowSize
		}
	}
	cfg, _ := config.LoadAppConfig()
	if cfg.NotifyFormat != "raw" {
		entry, err := helpers.BuildNotificationPages(nd, helpers.PageRich, cfg.RichMaxRunes)
		if err != nil {
			logger.Error(fmt.Sprintf("Failed to build notification: event=%s session=%s chat=%s: %v", event, sessionID, chatID, err))
			return 0, err
		}
		fullBody := body
		if len(entry.Chunks) == 1 {
			fullBody = entry.Chunks[0]
		} else if event != "ToolUse" {
			fullBody = markdown.RenderRichHTML(body)
		}
		if logger.IsDebugMode() {
			logger.Debug(fmt.Sprintf("TG message [%s] full_body:\n%s", event, helpers.FinalizeRichHTML(fullBody)))
		}
		entry.TopicID = topicID
		sent, delivery, err := helpers.SendNotificationPage(bs.Bot, chat, entry, opts)
		if err != nil {
			logger.Error(fmt.Sprintf("Failed to send notification: %v", err))
			return 0, err
		}
		if sent <= 0 {
			return 0, err
		}
		if len(entry.Chunks) > 1 || event == "ToolUse" {
			bs.Pages.Store(chat, sent, sessionID, entry)
		}
		logEventNotification(nd, chatID, sent, len(entry.Chunks), fullBody, delivery.HTML)
		return finish(sent)
	}

	// Raw mode sends the original body without HTML conversion or parse mode.
	budget := notify.NotificationBodyBudget(&nd, cfg.PaginationMaxRunes, false)
	if budget == 0 {
		logger.Error(fmt.Sprintf("Notification header exceeds transport budget: event=%s session=%s chat=%s pane_runes=%d", event, sessionID, chatID, utf8.RuneCountInString(tmuxTarget)))
		return 0, telegram.ErrRejected
	}
	logger.Debug(fmt.Sprintf("TG message [%s] full_body:\n%s", event, body))
	chunks := helpers.SplitBody(body, budget)
	sendOpts := helpers.SendOpts{TopicID: topicID, Owner: opts.Owner, Prepared: opts.Prepared}
	if len(chunks) > 1 {
		nd.Body, nd.Page, nd.TotalPages = chunks[0], 1, len(chunks)
		sendOpts.Markup = helpers.BuildPageKeyboard(1, len(chunks))
	}
	text := notify.BuildNotificationText(nd)
	sent, err := helpers.RetrySend(bs.Bot, chat, text, sendOpts)
	if err != nil {
		logger.Error(fmt.Sprintf("Failed to send notification: %v html=%s", err, text))
		return 0, err
	}
	if sent <= 0 {
		return 0, err
	}
	if len(chunks) > 1 || event == "ToolUse" {
		entry := stores.NewNotificationPageEntry(nd, chunks, false)
		entry.CurrentPage, entry.TopicID = 1, topicID
		bs.Pages.Store(chat, sent, sessionID, entry)
	}
	logEventNotification(nd, chatID, sent, len(chunks), body, text)
	return finish(sent)
}

func logEventNotification(data notify.NotificationData, chatID string, msgID, pages int, body, text string) {
	bodyRunes := utf8.RuneCountInString(body)
	if pages <= 1 {
		logger.Info(fmt.Sprintf("Notification sent to chat %s: %s [%s] tmux=%s body_len=%d body=%s", chatID, data.Event, data.Project, data.TmuxTarget, bodyRunes, body))
		logger.Debug(fmt.Sprintf("TG message sent [%s] full_text:\n%s", data.Event, text))
		return
	}
	logger.Info(fmt.Sprintf("Notification sent to chat %s: %s [%s] tmux=%s (%d pages, msg_id=%d) body_len=%d body=%s", chatID, data.Event, data.Project, data.TmuxTarget, pages, msgID, bodyRunes, body))
	logger.Debug(fmt.Sprintf("TG message sent [%s] page=1/%d full_text:\n%s", data.Event, pages, text))
}

var typingLogWriter io.Writer

func initTypingLog(configDir string) {
	typingLogWriter = &lumberjack.Logger{
		Filename:   filepath.Join(configDir, "typing.log"),
		MaxSize:    5,
		MaxBackups: 3,
		Compress:   false,
	}
}

func typingLog(format string, args ...interface{}) {
	if typingLogWriter == nil {
		return
	}
	ts := time.Now().Format(time.RFC3339)
	msg := fmt.Sprintf(format, args...)
	typingLogWriter.Write([]byte(fmt.Sprintf("[%s] %s\n", ts, msg)))
}

// sendTypingForTarget sends typing action for a specific session target.
// Returns the chatID key used (for dedup tracking), or 0 if not sent.
func sendTypingForTarget(bot *telegram.Client, info stores.SessionInfo, routes *config.Routes, sentChats map[int64]bool) int64 {
	if info.Name != "" {
		if route, ok := routes.NameRouteMap[info.Name]; ok {
			key := route.ChatID*1000 + int64(route.TopicID)
			if sentChats != nil && sentChats[key] {
				return 0
			}
			err := typing(bot, route.ChatID, route.TopicID)
			if err != nil {
				typingLog("Typing send failed: chat=%d topic=%d target=%s err=%v", route.ChatID, route.TopicID, info.TmuxTarget, telegram.ErrorCategory(err))
				return 0
			}
			typingLog("Typing sent: chat=%d topic=%d target=%s", route.ChatID, route.TopicID, info.TmuxTarget)
			return key
		}
	}
	// Unbound session — use default chat
	defaultChatIDStr := pairing.GetDefaultChatID()
	if defaultChatIDStr == "" {
		return 0
	}
	chatID, _ := strconv.ParseInt(defaultChatIDStr, 10, 64)
	if chatID == 0 {
		return 0
	}
	if sentChats != nil && sentChats[chatID] {
		return 0
	}
	err := typing(bot, chatID, 0)
	if err != nil {
		typingLog("Typing send failed: chat=%d target=%s err=%v", chatID, info.TmuxTarget, telegram.ErrorCategory(err))
		return 0
	}
	typingLog("Typing sent: chat=%d target=%s", chatID, info.TmuxTarget)
	return chatID
}

// restoreSessionState brings persisted AGY targets and queues onto the managed socket before serving requests.
func restoreSessionState(bs *BotState, managedSocket string) error {
	bs.SessionState.LoadFromFile()
	bs.InjectQueue.Load()
	for id, info := range bs.SessionState.All() {
		pane := info.TmuxTarget
		if info.Backend != "agy" || !strings.HasPrefix(pane, "%") || strings.Contains(pane, "@") {
			continue
		}
		target := injector.FormatTarget(injector.TmuxTarget{PaneID: pane, Socket: managedSocket})
		var reason string
		switch {
		case managedSocket == "":
			reason = "managed tmux socket unavailable"
		case helpers.GetPaneCommand(target) != "agy":
			reason = "managed pane is absent or is not running Antigravity"
		default:
			_, liveID := helpers.AGYTitleState(helpers.GetPaneTitle(target))
			if id != "agy-pane-"+pane && (!helpers.ValidAGYID(id) || liveID != id) {
				reason = "live Antigravity conversation ID does not match"
			}
		}
		if reason != "" {
			target = ""
		}
		// Write the queue first so the persisted legacy session can retry an interrupted migration.
		if err := bs.InjectQueue.RestoreTargetKey(pane, target); err != nil {
			return fmt.Errorf("restore Antigravity queue for %s: %w", pane, err)
		}
		if reason == "" {
			if err := bs.SessionState.RegisterAGY(id, target, "", ""); err != nil {
				return fmt.Errorf("restore Antigravity session target %s: %w", target, err)
			}
		} else {
			if err := bs.SessionState.Remove(id); err != nil {
				return fmt.Errorf("remove stale Antigravity session target %s: %w", pane, err)
			}
			bs.SessionState.ClearPendingName(pane)
			logger.Info(fmt.Sprintf("Removed legacy Antigravity session: %s -> %s (%s)", id, pane, reason))
		}
	}
	bs.SessionState.ValidateAlive()
	cleanStaleRoutes(bs)
	bs.InjectQueue.ClearDeadTargets(injector.TargetExists)
	return nil
}

// cleanStaleRoutes is a no-op. Routes are permanent — never delete NameRouteMap entries automatically.
// Users manage routes via /bot_bind and /bot_unbind.
func cleanStaleRoutes(bs *BotState) {
	// Routes are permanent — never delete NameRouteMap entries automatically.
	// Users manage routes via /bot_bind and /bot_unbind.
}

// injectRouteWindow is the 5-second window opened on an MD-final (or a PreToolUse/Stop supplement) when
// the inject queue has items. The next hook event within the window (or a timeout) selects the delivery mode.
const injectRouteWindow = 5 * time.Second

// flushInjectQueue is the idle-ticker entry (bot.go). The pane is not running, so route in idle mode
// immediately (no window) — SafeInjectText WITHOUT Force takes the idle inject path.
func flushInjectQueue(bs *BotState, tmuxTarget string, toolUseID string) {
	if !bs.InjectQueue.HasItems(tmuxTarget) {
		return
	}
	// R3 permission guard: never inject into a permission picker — keep the queue.
	if snap, ok := bs.PendingWait.FindByTmuxTarget(tmuxTarget); ok && snap.ToolName != "AskUserQuestion" {
		logger.Info(fmt.Sprintf("flushInjectQueue: PermissionRequest pending, keeping queue for target=%s", tmuxTarget))
		return
	}
	if info := bs.SessionState.FindInfoByTarget(tmuxTarget); info != nil && info.Backend == "agy" && !helpers.AGYInputReady(tmuxTarget) {
		return
	}
	// R4 exactly-once claim: guard the idle-ticker path with the SAME claim so it never double-injects
	// against an in-flight MD-final/PreToolUse/Stop routing window.
	if _, _, won := bs.InjectRoute.ArmRoute(tmuxTarget, injectRouteWindow); !won {
		return
	}
	defer bs.InjectRoute.Release(tmuxTarget)
	deliverInjectQueue(bs, tmuxTarget, toolUseID, stores.InjectModeIdle)
}

// routeInjectQueue is the event-driven inject-queue trigger (R2/R5). It is triggered ONLY by the MD-final in
// handleMessageDisplay (R10-item1 removed the PreToolUse/Stop supplement triggers). It runs the routing
// DECISION on the caller's (Hook FIFO) goroutine cheaply — apply the permission guard, claim the target
// exactly-once (ArmRoute), then spawn a goroutine that waits up to injectRouteWindow for the NEXT hook event
// (delivered via InjectRoute.SignalEvent from the PreToolUse/Stop handlers), routes to the chosen mode, and
// dispatches the actual DELIVERY OFF the Hook FIFO.
func routeInjectQueue(bs *BotState, tmuxTarget, toolUseID string) {
	if !bs.InjectQueue.HasItems(tmuxTarget) {
		return
	}
	// R3 permission guard on the DECISION path: a non-AskQ PendingWait (PermissionRequest) is active →
	// do not deliver, keep the queue until the permission resolves.
	if snap, ok := bs.PendingWait.FindByTmuxTarget(tmuxTarget); ok && snap.ToolName != "AskUserQuestion" {
		logger.Info(fmt.Sprintf("routeInjectQueue: PermissionRequest pending, keeping queue for target=%s", tmuxTarget))
		return
	}
	// R2 exactly-once claim: MD-final can fire multiple times per turn. Only the ONE caller that wins the
	// claim opens a routing window.
	eventCh, toolCh, won := bs.InjectRoute.ArmRoute(tmuxTarget, injectRouteWindow)
	if !won {
		return
	}
	logger.Info(fmt.Sprintf("routeInjectQueue: MD-final trigger armed routing window for target=%s", tmuxTarget))
	go func() {
		defer bs.InjectRoute.Release(tmuxTarget)
		var event, tool string
		select {
		case event = <-eventCh:
			select {
			case tool = <-toolCh:
			default:
			}
		case <-time.After(injectRouteWindow):
			event, tool = "", "" // timeout → queued-command
		}
		mode := stores.RouteInjectMode(event, tool)
		logger.Info(fmt.Sprintf("routeInjectQueue: routing target=%s event=%q tool=%q mode=%d", tmuxTarget, event, tool, mode))
		deliverInjectQueue(bs, tmuxTarget, toolUseID, mode)
	}()
}

// deliverInjectQueue flushes the queued items for a target and delivers them per the chosen mode: a slash command
// is injected alone, each run of other items between slash commands is merged into one injection (groupInjectItems),
// and the groups go in queue order. Runs OFF the Hook FIFO (a goroutine or the idle-ticker Message-FIFO dispatch). Modes:
//   - InjectModeQueuedCommand : Force inject-while-busy (existing queued-command path)
//   - InjectModeAskQCustomReply: deliver as AskQ custom reply (Force → SafeInjectText detects AskQ, R1 wait)
//   - InjectModeIdle          : inject WITHOUT Force (existing idle path; waits for idle)
func deliverInjectQueue(bs *BotState, tmuxTarget, toolUseID string, mode stores.InjectMode) {
	if !bs.InjectQueue.HasItems(tmuxTarget) {
		return
	}
	// A slash command went in earlier in this turn and the later items were held, or the first item is a media item
	// (a picture/file message is pasted only by an idle-mode flush): only an idle-mode flush may take the items out. A
	// Force flush leaves the whole queue as it is (items queued later stay behind them).
	if mode != stores.InjectModeIdle && (bs.InjectQueue.Held(tmuxTarget) || bs.InjectQueue.HeadHasPaths(tmuxTarget)) {
		logger.Info(fmt.Sprintf("deliverInjectQueue: held until idle or media item first, Force flush leaves the queue (target=%s, mode=%d)", tmuxTarget, mode))
		return
	}
	// R10-item3: idle-mode delivery WAITS for the pane to go idle before flushing. A Stop-routed idle
	// delivery may fire while CC is still busy; poll IsSessionRunning every 500ms up to a 30s bound. If it
	// goes idle, proceed; if it stays busy past the bound, leave the queue intact for the idle ticker to
	// retry. The idle-ticker entry only fires when the pane is already idle (fast no-op); the routeInjectQueue
	// goroutine runs OFF the Hook FIFO so this wait never blocks the FIFO.
	if mode == stores.InjectModeIdle {
		waitDeadline := time.Now().Add(30 * time.Second)
		for helpers.IsSessionRunning(bs.HookRunning, tmuxTarget) {
			if time.Now().After(waitDeadline) {
				logger.Info(fmt.Sprintf("deliverInjectQueue: idle wait timed out, leaving queue for retry (target=%s, mode=idle)", tmuxTarget))
				return
			}
			time.Sleep(500 * time.Millisecond)
		}
	}
	endsBefore := bs.InjectQueue.TurnEnds(tmuxTarget)
	items, injectID, notice := bs.InjectQueue.FlushWithNotice(tmuxTarget)
	if len(items) == 0 {
		return
	}
	groups := groupInjectItems(items)
	logger.Info(fmt.Sprintf("flushInjectQueue: merging %d items in %d groups for target=%s mode=%d", len(items), len(groups), tmuxTarget, mode))
	if injectID == "" {
		injectID = fmt.Sprintf("%x", time.Now().UnixNano()%0xFFFFFF)
	}
	logger.Info(fmt.Sprintf("flushInjectQueue: [%s] starting flush for target=%s items=%d mode=%d", injectID, tmuxTarget, len(items), mode))
	// Diagnostic: log a tmux pane snapshot immediately before/after the Enter keypress so the injected
	// message landing (or stranding behind an AskQ popup) can be read from bot.log. Tail last 30 lines.
	diag := func(phase, pane string) {
		lines := strings.Split(pane, "\n")
		if len(lines) > 30 {
			lines = lines[len(lines)-30:]
		}
		logger.Info(fmt.Sprintf("INJECT_DIAG: [%s] phase=%s session=%s tool_use_id=%s pane_tail:\n%s",
			injectID, phase, tmuxTarget, toolUseID, strings.Join(lines, "\n")))
	}
	// Idle mode waits for idle (via SafeInjectText's StopCooldown WaitIfNeeded on the non-Force path); the
	// queued-command/AskQ modes use Force so the inject/answer lands while CC is busy. AskQ-custom-reply
	// routes through the AskQ handshake in SafeInjectText (R1 bounded wait for the PendingWait snapshot).
	force := mode != stores.InjectModeIdle
	pane := notify.FormatPaneID(tmuxTarget)
	// edit rewrites the flush notification: head is its first line, shown the items it lists, k the number of
	// items that went in, rest the mark of the others.
	edit := func(head string, shown []stores.InjectItem, k int, rest string) {
		if notice.MsgID != 0 {
			sendInjectReceipt(bs.Bot, notice, injectID, head, pane, injectNoticeSource(shown, k, rest))
		}
	}
	partial := func(k int) string { return fmt.Sprintf("✅ Injected [%s] (%d of %d)", injectID, k, len(items)) }
	// The groups run in queue order and the flush stops at the first problem; what went in is not touched again.
	k := 0 // items that went in
	// holdRest puts the items that did not go in back at the queue front, in order, and lists them in the target's one
	// "⏳ Queued" message (the one an item queued while this flush ran already has, else a new one); the idle flush that
	// injects them edits it to "✅ Injected".
	holdRest := func() {
		bs.InjectQueue.ReEnqueue(tmuxTarget, items[k:])
		edit(partial(k), items[:k], k, "")
		chat, topicID := helpers.ResolveChat(bs.SessionState, tmuxTarget)
		if chat != 0 {
			helpers.NotifyQueued(bs.Bot, bs.InjectQueue, chat, topicID, tmuxTarget, pane)
		}
	}
	for gi, g := range groups {
		// A media item is pasted only by an idle-mode flush: a Force flush stops in front of it, the item and everything
		// behind it go back to the queue in order. (The first group cannot be one: the head check above returned before Flush.)
		if force && len(g[0].Paths) > 0 {
			holdRest()
			return
		}
		texts := make([]string, len(g))
		for i, it := range g {
			texts[i] = it.Text
		}
		text := strings.Join(texts, "\n")
		later := items[k+len(g):]
		// AN3 re-queue guardrail: phase1 may re-queue (CC busy again after the idle wait, or a PermissionRequest
		// appeared) instead of injecting; restore all undelivered original items (RequeueItems).
		// requeued tells the code below to log/notify accurately rather than reporting a re-queue as "Injected".
		var requeued, answered bool
		p := helpers.SafeInjectTextParams{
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
			ResolveChat: func(t string) (int64, int) {
				return helpers.ResolveChat(bs.SessionState, t)
			},
			FormatPaneID:   notify.FormatPaneID,
			Force:          force,
			InjectDiag:     diag,
			AwaitAskQReady: mode == stores.InjectModeAskQCustomReply && gi == 0,
			Requeued:       &requeued,
			RequeueItems:   items[k:],
			AskAnswered:    &answered,
		}
		var err error
		if len(g[0].Paths) > 0 {
			err = helpers.InjectPaths(p, tmuxTarget, g[0])
		} else {
			err = helpers.SafeInjectText(p, tmuxTarget, text)
		}
		if err != nil {
			head := fmt.Sprintf("❌ Inject failed [%s] (%d)", injectID, len(items))
			if k > 0 {
				head = fmt.Sprintf("⚠️ Partly injected [%s] (%d of %d)", injectID, k, len(items))
			}
			// Error classification with sentinels
			if errors.Is(err, injector.ErrSubmitAfterPaste) || errors.Is(err, helpers.ErrInjectNotConfirmed) {
				// Post-paste error — do NOT re-enqueue this group (text may be in pane); the later groups go back
				logger.Error(fmt.Sprintf("flushInjectQueue: [%s] post-paste error (not re-enqueueing): target=%s err=%v", injectID, tmuxTarget, err))
				if len(later) > 0 {
					bs.InjectQueue.ReEnqueue(tmuxTarget, later)
				}
			} else {
				// Pre-paste error — safe to re-enqueue this group and the later ones
				logger.Error(fmt.Sprintf("flushInjectQueue: [%s] pre-paste error (re-enqueueing %d items): target=%s err=%v", injectID, len(items)-k, tmuxTarget, err))
				bs.InjectQueue.ReEnqueue(tmuxTarget, items[k:])
			}
			edit(head, items, k, "❌")
			return
		}
		// AN3: phase1 re-queued instead of injecting. The re-queue already sent its own "⏳ Queued" notification
		// — do NOT log "inject completed" or edit the notify message to "✅ Injected" for the whole flush.
		if requeued {
			logger.Info(fmt.Sprintf("flushInjectQueue: [%s] deferred: CC busy again after idle wait, re-queued (not injected): target=%s", injectID, tmuxTarget))
			if k > 0 { // the undelivered items sit in the new "⏳ Queued" message: this one lists the delivered ones only
				edit(partial(k), items[:k], k, "")
			}
			return
		}
		if len(g[0].Paths) == 0 {
			for _, it := range g {
				if it.Receipt != nil {
					it.Receipt.Clear(bs.Bot)
				}
			}
		}
		k += len(g)
		// Claude Code hands plain prompts to the running turn at the next tool boundary but runs a queued slash
		// command only at the turn end, so in the Force modes the later groups would reach the agent before the
		// command: hold them (back to the queue front in order) until an idle-mode flush, and hold items queued after
		// this flush too (the held state; not set when the turn ended during the injection). A first AskQ group that
		// only answered the picker was not injected as an input and starts no hold.
		if force && !answered && helpers.IsSlashText(text) {
			bs.InjectQueue.SetHeld(tmuxTarget, endsBefore)
			if k < len(items) {
				logger.Info(fmt.Sprintf("flushInjectQueue: [%s] slash command injected, holding %d later items until idle: target=%s", injectID, len(items)-k, tmuxTarget))
				holdRest()
				return
			}
		}
	}
	logger.Info(fmt.Sprintf("flushInjectQueue: [%s] inject completed: target=%s notify_msg_id=%d", injectID, tmuxTarget, notice.MsgID))
	edit(fmt.Sprintf("✅ Injected [%s] (%d)", injectID, len(items)), items, len(items), "")
}

// groupInjectItems splits a flush into injection groups in queue order: a slash command and a media item (one with
// Paths) are each a group of their own, each run of other items between them is one group (merged with "\n" when injected).
func groupInjectItems(items []stores.InjectItem) [][]stores.InjectItem {
	var groups [][]stores.InjectItem
	for i, it := range items {
		if i == 0 || helpers.IsSlashText(it.Text) || helpers.IsSlashText(items[i-1].Text) || len(it.Paths) > 0 || len(items[i-1].Paths) > 0 {
			groups = append(groups, nil)
		}
		groups[len(groups)-1] = append(groups[len(groups)-1], it)
	}
	return groups
}

// injectNoticeSource lists the original items in queue order, marking each item
// when only part of the flush went in (0 < k < len(items)).
func injectNoticeSource(items []stores.InjectItem, k int, rest string) string {
	lines := make([]string, len(items))
	for i, it := range items {
		lines[i] = it.Display()
		if k > 0 && k < len(items) {
			mark := rest
			if i < k {
				mark = "✅"
			}
			lines[i] = mark + " " + lines[i]
		}
	}
	return strings.Join(lines, "\n")
}

func sendInjectReceipt(bot *telegram.Client, notice stores.InjectQueueNotice, injectID, head, pane, source string) {
	cfg, _ := config.LoadAppConfig()
	chat := notice.ChatID
	msg := telegram.MessageAt(chat, notice.MsgID)
	format := helpers.PageRich
	if notice.Legacy {
		format = helpers.PageLegacy
	}
	paneLine := "\n📟 " + markdown.EscapeHTML(pane)
	wrap := func(title, body string) string {
		return title + paneLine + "\n──────\n" + markdown.EscapeHTML(body) + "\n──────"
	}
	edit := func(html string) error {
		if format == helpers.PageLegacy {
			if err := helpers.CheckLegacyPageHTML(html); err != nil {
				return err
			}
			err := helpers.RetryEdit(bot, msg, html, helpers.SendOpts{HTML: true})
			return err
		}
		if err := helpers.CheckRichPageHTML(html, cfg.RichMaxRunes); err != nil {
			return err
		}
		var delivery helpers.RichDelivery
		err := helpers.RetryEditRich(bot, msg, html, helpers.RichSendOpts{Delivery: &delivery})
		if delivery.Legacy || errors.Is(err, helpers.ErrLegacyPageLimit) {
			format = helpers.PageLegacy
		}
		return err
	}
	err := edit(wrap(head, source))
	if !errors.Is(err, helpers.ErrRichPageLimit) && !errors.Is(err, helpers.ErrLegacyPageLimit) {
		if err != nil {
			logger.Error(fmt.Sprintf("flushInjectQueue: [%s] receipt edit failed: msg_id=%d err=%v", injectID, msg.ID, err))
		}
		return
	}
	summary := head + paneLine
	if format == helpers.PageRich && helpers.CheckRichPageHTML(summary, cfg.RichMaxRunes) != nil {
		format = helpers.PageLegacy
	}
	if err := edit(summary); err != nil {
		logger.Error(fmt.Sprintf("flushInjectQueue: [%s] receipt summary edit failed: msg_id=%d err=%v", injectID, msg.ID, err))
	}
	if err := sendInjectReceiptPages(bot, chat, notice.TopicID, source, head, wrap, format, cfg.RichMaxRunes); err != nil {
		logger.Error(fmt.Sprintf("flushInjectQueue: [%s] receipt detail send failed: msg_id=%d err=%v", injectID, msg.ID, err))
	}
}

func sendInjectReceiptPages(bot *telegram.Client, chat int64, topicID int, source, head string, wrap func(string, string) string, format helpers.PageFormat, maxRunes int) error {
	offset, sent := 0, 0
	for {
		pages, err := helpers.BuildSourcePagesFrom(source, offset, helpers.PagePlainText, format, maxRunes,
			func(page helpers.SourcePage, number, _ int) string {
				return wrap(fmt.Sprintf("%s (page %d)", head, sent+number), page.HTML)
			})
		if err != nil {
			return err
		}
		for _, page := range pages {
			var msg int
			if format == helpers.PageRich {
				msg, err = helpers.RetrySendRich(bot, chat, page.HTML, helpers.RichSendOpts{TopicID: topicID})
				if errors.Is(err, helpers.ErrLegacyPageLimit) {
					// Keep accepted pages and repaginate only the original suffix.
					format = helpers.PageLegacy
					break
				}
			} else {
				msg, err = helpers.RetrySend(bot, chat, page.HTML, helpers.SendOpts{TopicID: topicID, HTML: true})
			}
			if err != nil {
				return fmt.Errorf("page %d: %w", sent+1, err)
			}
			if msg <= 0 {
				return fmt.Errorf("page %d response has no message ID", sent+1)
			}
			offset, sent = page.End, sent+1
		}
		if err == nil {
			return nil
		}
	}
}

// checkSessionVersion checks a single session for CC version updates.
func checkSessionVersion(bs *BotState, tmuxTarget string) {
	time.Sleep(2 * time.Second)
	_, found := bs.SessionState.FindByTarget(tmuxTarget)
	if !found {
		return
	}
	current := helpers.ReadSessionCCVersion(tmuxTarget)
	if current == "" {
		return
	}
	latest := helpers.GetInstalledCCVersion()
	if latest == "" || current == latest {
		return
	}
	notifyKey := current + "→" + latest
	if prev, ok := bs.VersionNotified.Load(tmuxTarget); ok && prev.(string) == notifyKey {
		return
	}
	bs.VersionNotified.Store(tmuxTarget, notifyKey)
	logger.Info(fmt.Sprintf("CC version update detected: target=%s current=%s latest=%s", tmuxTarget, current, latest))
	sendVersionNotification(bs, tmuxTarget, current, latest)
}

func sendVersionNotification(bs *BotState, tmuxTarget, current, latest string) {
	chat, topicID := helpers.ResolveChat(bs.SessionState, tmuxTarget)
	if chat == 0 {
		return
	}
	sel := helpers.Keyboard(helpers.Row(
		helpers.Button("🔄 Upgrade", "upgrade", tmuxTarget),
	))
	paneLabel := notify.FormatPaneID(tmuxTarget)
	if info := bs.SessionState.FindInfoByTarget(tmuxTarget); info != nil && info.Name != "" {
		name := info.Name
		if utf8.RuneCountInString(name) > 128 {
			name = string([]rune(name)[:127]) + "…"
		}
		paneLabel += " (" + name + ")"
	}
	// Escape dynamic fields; text uses only <b> and plain content valid in both rich and legacy HTML
	text := fmt.Sprintf("🆕 CC update available\n📟 %s\n\n<b>%s</b> → <b>%s</b>",
		markdown.EscapeRich(paneLabel), markdown.EscapeRich(current), markdown.EscapeRich(latest))
	helpers.RetrySendRich(bs.Bot, chat, text, helpers.RichSendOpts{
		TopicID:    topicID,
		Markup:     sel,
		LegacyHTML: text,
	})
}

func typing(b *telegram.Client, id int64, topic int) error {
	return b.WithPeer(b.Context, id, func(peer tg.InputPeerClass) error {
		r := &tg.MessagesSetTypingRequest{Peer: peer, Action: &tg.SendMessageTypingAction{}}
		if topic > 0 {
			r.SetTopMsgID(topic)
		}
		ok, err := b.MessagesSetTyping(b.Context, r)
		if err == nil && !ok {
			return telegram.ErrRejected
		}
		return err
	})
}
