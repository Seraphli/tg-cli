package cmd

import (
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/Seraphli/tg-cli/cmd/helpers"
	"github.com/Seraphli/tg-cli/cmd/stores"
	"github.com/Seraphli/tg-cli/internal/config"
	"github.com/Seraphli/tg-cli/internal/injector"
	"github.com/Seraphli/tg-cli/internal/logger"
	"github.com/Seraphli/tg-cli/internal/markdown"
	"github.com/Seraphli/tg-cli/internal/notify"
	"github.com/Seraphli/tg-cli/internal/telegram"
)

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
