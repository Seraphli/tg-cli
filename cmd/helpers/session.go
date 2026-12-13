package helpers

import (
	"context"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/Seraphli/tg-cli/cmd/stores"
	"github.com/Seraphli/tg-cli/cmd/types"
	"github.com/Seraphli/tg-cli/internal/config"
	"github.com/Seraphli/tg-cli/internal/injector"
	"github.com/Seraphli/tg-cli/internal/logger"
	"github.com/Seraphli/tg-cli/internal/pairing"
	tele "gopkg.in/telebot.v3"
)

// ResolveChat finds the TG chat and topic for a tmux target.
func ResolveChat(sessionState *stores.SessionStateStore, tmuxTarget string) (*tele.Chat, string, int) {
	sid, info := sessionState.LookupTarget(tmuxTarget)
	return ResolveSessionChat(sessionState, sid, info)
}

// ResolveSessionChat finds the TG chat and topic for a session that has already been looked up.
// Priority: name route > session ID route > default chat. The "Route resolved" line is written when the session has
// no such line stored yet or its route differs from the stored one; an unchanged route writes nothing.
func ResolveSessionChat(sessionState *stores.SessionStateStore, sid string, info *stores.SessionInfo) (*tele.Chat, string, int) {
	routes, err := config.LoadRoutes()
	if err == nil && info != nil {
		if info.Name != "" {
			if route, ok := routes.NameRouteMap[info.Name]; ok {
				logRouteOnce(sessionState, sid, fmt.Sprintf("Route resolved: name=%s → chat=%d topic=%d (name route)", info.Name, route.ChatID, route.TopicID))
				return &tele.Chat{ID: route.ChatID}, strconv.FormatInt(route.ChatID, 10), route.TopicID
			}
		}
		if route, ok := routes.NameRouteMap[sid]; ok {
			logRouteOnce(sessionState, sid, fmt.Sprintf("Route resolved: sessionID=%s → chat=%d topic=%d (session route)", sid[:min(8, len(sid))], route.ChatID, route.TopicID))
			return &tele.Chat{ID: route.ChatID}, strconv.FormatInt(route.ChatID, 10), route.TopicID
		}
		sessionState.NoteRouteLine(sid, "")
	}
	chatIDStr := pairing.GetDefaultChatID()
	if chatIDStr == "" {
		return nil, "", 0
	}
	chatIDInt, _ := strconv.ParseInt(chatIDStr, 10, 64)
	return &tele.Chat{ID: chatIDInt}, chatIDStr, 0
}

// logRouteOnce writes line unless it is the line last written for the session.
func logRouteOnce(sessionState *stores.SessionStateStore, sid, line string) {
	if sessionState.NoteRouteLine(sid, line) {
		logger.Info(line)
	}
}

// CleanDeadSession cleans up state for a dead tmux session.
func CleanDeadSession(
	sessionState *stores.SessionStateStore,
	pages *stores.PageCacheStore,
	sessionCounts *stores.SessionCountStore,
	injectQueue *stores.InjectQueueStore,
	hookRunning *stores.HookRunningStateStore,
	tmuxTarget string,
) {
	sid, info := sessionState.LookupTarget(tmuxTarget)
	if info != nil {
		tmuxTarget = info.TmuxTarget
	}
	injectQueue.ClearTarget(tmuxTarget)
	hookRunning.ClearCCActivity(tmuxTarget)
	if info != nil {
		sessionState.Remove(sid)
		pages.CleanupSession(sid)
		sessionCounts.Cleanup(sid)
		// File-based pending cleanup removed; wait-store cleanup handled by CancelPendingWaitBySession
	}
}

// CleanupPendingState cleans up bot memory state and freezes TG buttons.
// Uses GetSnapshot(uuid) when uuid is available to look up entry data.
// EditFunc uses PendingMsgStore-provided msgID and chatID parameters.
func CleanupPendingState(bs *types.BotState, msgID int, uuid, reason string) {
	bot, pendingWait, pendingMsgStore := bs.Bot, bs.PendingWait, bs.PendingMsgStore
	if uuid != "" {
		snap, ok := pendingWait.GetSnapshot(uuid)
		if !ok {
			logger.Info(fmt.Sprintf("Stale pending cleanup: msg_id=%d uuid=%s reason=%s (entry not found)", msgID, uuid, reason))
			return
		}
		won, _, _ := pendingWait.ResolveIfUnresolved(uuid, stores.WaitEvent{Type: "cancel"})
		if won && snap.ToolName != "AskUserQuestion" && pendingMsgStore != nil {
			FreezePermissionEdit(bs, snap, "❌ Cancelled", false)
			logger.Info(fmt.Sprintf("Stale pending cleanup: msg_id=%d uuid=%s reason=%s", msgID, uuid, reason))
			return
		}
		var frozenMarkup *tele.ReplyMarkup
		var msgText string
		if snap.ToolName == "AskUserQuestion" {
			frozenMarkup = BuildFrozenMarkup(snap.Questions, "❌ Cancelled", snap.MsgText)
		} else {
			msgText = snap.MsgText
			sugLabel, _ := ParseSuggestionLabel(snap.PermSuggestions)
			frozenMarkup = BuildFrozenPermMarkup("❌ Cancelled", sugLabel)
		}
		if won && frozenMarkup != nil {
			if pendingMsgStore != nil {
				capturedMarkup := frozenMarkup
				capturedRich := snap.Rich
				pendingMsgStore.EditOrDefer(uuid, func(eID int, eChatID int64, editMsgText string, topicID int) {
					editMsg := &tele.Message{ID: eID, Chat: &tele.Chat{ID: eChatID}}
					if snap.ToolName == "AskUserQuestion" {
						editMsgText = ""
					}
					_, err := RetryFreezeEditAuto(bot, editMsg, capturedRich, editMsgText, capturedMarkup)
					if err != nil {
						logger.Error(fmt.Sprintf("CleanupPendingState: EDIT failed msg_id=%d err=%v", eID, err))
					} else {
						logger.Info(fmt.Sprintf("CleanupPendingState: EDIT completed msg_id=%d", eID))
					}
				})
			} else {
				editMsg := &tele.Message{ID: snap.MsgID, Chat: &tele.Chat{ID: snap.ChatID}}
				RetryFreezeEditAuto(bot, editMsg, snap.Rich, msgText, frozenMarkup)
			}
		}
	}
	logger.Info(fmt.Sprintf("Stale pending cleanup: msg_id=%d uuid=%s reason=%s", msgID, uuid, reason))
}

// IsSessionRunning reports whether the stored busy state of the session is anything but idle: working, waiting
// or compacting. The 1 s busy loop (runBusyTick) stores it from the pane and the UserPromptSubmit hook stores
// working at once; this makes no tmux call.
func IsSessionRunning(hookRunning *stores.HookRunningStateStore, tmuxTarget string) bool {
	state, _ := hookRunning.GetBusyState(tmuxTarget)
	return state != stores.BusyIdle
}

// LiveBusyState classifies the current pane without writing to the busy store.
func LiveBusyState(hookRunning *stores.HookRunningStateStore, tmuxTarget string) (stores.BusyState, string) {
	state, countdown, _ := LiveBusyStateWithTitle(hookRunning, tmuxTarget)
	return state, countdown
}

// LiveBusyStateWithTitle also returns the title used to classify a live Codex pane.
// AGY uses the viewport directly. Other backends require a pane title before classification.
func LiveBusyStateWithTitle(hookRunning *stores.HookRunningStateStore, tmuxTarget string) (stores.BusyState, string, string) {
	backend := DetectBackend(tmuxTarget)
	var title string
	if backend != "agy" {
		title = GetPaneTitle(tmuxTarget)
		if title == "" {
			return stores.BusyIdle, "", ""
		}
	}
	state, countdown := busyStateFor(context.Background(), hookRunning, backend, tmuxTarget, title)
	if backend != "codex" {
		title = ""
	}
	return state, countdown, title
}

// busyStateFor classifies cc and agy by the pane rules, codex by its live status
// and pane title, and pi by its compaction line and hook store.
func busyStateFor(ctx context.Context, hookRunning *stores.HookRunningStateStore, backend, tmuxTarget, title string) (stores.BusyState, string) {
	switch backend {
	case "cc":
		return ccBusyFromContent(ctx, hookRunning, tmuxTarget)
	case "codex":
		titleBusy := TitleIsBusy(backend, title)
		if !titleBusy && !IsCodexActionRequiredTitle(title) {
			return stores.BusyIdle, ""
		}
		viewport, _ := capturePane(ctx, tmuxTarget, captureViewportANSI)
		return codexBusyFromViewport(viewport, titleBusy), ""
	case "pi":
		if viewport, _ := capturePane(ctx, tmuxTarget, captureViewport); piCompacting(viewport) {
			return stores.BusyCompacting, ""
		}
	case "agy":
		viewport, _ := capturePane(ctx, tmuxTarget, captureViewport)
		switch ParseAGYView(viewport).State {
		case AGYCompacting:
			return stores.BusyCompacting, ""
		case AGYWorking:
			return stores.BusyWorking, ""
		}
		return stores.BusyIdle, ""
	}
	if storeOrTitleBusy(hookRunning, backend, tmuxTarget, title) {
		return stores.BusyWorking, ""
	}
	return stores.BusyIdle, ""
}

// storeOrTitleBusy is pure and unit-testable without a live tmux pane: the store is
// passed in, never a package var. For a pi target it consults the run-state store
// first (return running when known); every other backend uses the title path.
//
// LiveBusyState consults the pi store only when live detection reports pi and the pane has a title.
// If the process exits or the pane closes, these checks let it read idle even with a stored running state.
func storeOrTitleBusy(hookRunning *stores.HookRunningStateStore, backend, target, title string) bool {
	if backend == "pi" {
		if running, known := hookRunning.IsRunning(target); known {
			return running
		}
	}
	return TitleIsBusy(backend, title)
}

// IsCodexActionRequiredTitle identifies both blink frames of Codex's pending-action title.
func IsCodexActionRequiredTitle(title string) bool {
	header, _, _ := strings.Cut(title, "|")
	header = strings.TrimSpace(header)
	return header == "[ ! ] Action Required" || header == "[ . ] Action Required"
}

// TitleIsBusy classifies title prefixes after trimming surrounding whitespace.
// CC is busy unless the title starts with the "✳" idle marker. Codex titles
// starting with a braille spinner frame (U+2800–U+28FF) indicate work even if
// the name is truncated.
func TitleIsBusy(backend, title string) bool {
	title = strings.TrimSpace(title)
	if title == "" {
		return false
	}
	switch backend {
	case "cc":
		return !strings.HasPrefix(title, "✳")
	case "codex":
		r, _ := utf8.DecodeRuneInString(title)
		return r >= 0x2800 && r <= 0x28FF
	}
	return false
}

// CancelPermBySnapshot cancels a PermissionRequest using a snapshot (target-based path).
// Sends ESC to the tmux pane, resolves the entry, and defers an EDIT to freeze TG buttons.
// EditFunc uses PendingMsgStore-provided msgID and chatID parameters.
func CancelPermBySnapshot(bs *types.BotState, extractTarget func(string) string, snap stores.EntrySnapshot) {
	if snap.Backend == "agy" {
		return
	}
	// Parse snap.TmuxTarget → send ESC
	target := extractTarget(snap.TmuxTarget)
	if target != "" {
		parsed, err := injector.ParseTarget(target)
		if err == nil {
			injector.SendKeys(parsed, "Escape")
		}
	}
	// ResolveIfUnresolved — if !won, return
	if won, _, _ := bs.PendingWait.ResolveIfUnresolved(snap.UUID, stores.WaitEvent{Type: "cancel"}); won {
		FreezePermissionEdit(bs, snap, "❌ Cancelled", false)
	}
}

// CancelAskBySnapshot cancels an AskUserQuestion using a snapshot (session-exit path).
// Sends ESC to the tmux pane, resolves the entry, and defers an EDIT to freeze TG buttons.
// Mirrors CancelPermBySnapshot but for AskUserQuestion entries.
func CancelAskBySnapshot(bot *tele.Bot, pendingWait *stores.PendingWaitStore, pendingMsgStore *stores.PendingMsgStore, extractTarget func(string) string, snap stores.EntrySnapshot) {
	// Parse snap.TmuxTarget → send ESC
	target := extractTarget(snap.TmuxTarget)
	if target != "" {
		parsed, err := injector.ParseTarget(target)
		if err == nil {
			injector.SendKeys(parsed, "Escape")
		}
	}
	// ResolveIfUnresolved — if !won, return
	won, _, _ := pendingWait.ResolveIfUnresolved(snap.UUID, stores.WaitEvent{Type: "cancel"})
	if !won {
		return
	}
	// Build frozen AskQ markup from snap.Questions
	if len(snap.Questions) == 0 {
		return
	}
	frozenMarkup := BuildFrozenMarkup(snap.Questions, "❌ Cancelled", snap.MsgText)
	capturedMarkup := frozenMarkup
	// EditOrDefer EDIT — editFunc uses PendingMsgStore-provided msgID/chatID
	pendingMsgStore.EditOrDefer(snap.UUID, func(msgID int, chatID int64, _ string, _ int) {
		editMsg := &tele.Message{ID: msgID, Chat: &tele.Chat{ID: chatID}}
		_, err := RetryEdit(bot, editMsg, capturedMarkup)
		if err != nil {
			logger.Error(fmt.Sprintf("CancelAskBySnapshot: EDIT failed uuid=%s err=%v", snap.UUID, err))
		} else {
			logger.Info(fmt.Sprintf("CancelAskBySnapshot: EDIT completed uuid=%s", snap.UUID))
		}
	})
}

// InterruptIfBusy is the busy-only interrupt of /t and /stop. It reports whether it sent an Escape. A pane that no
// longer exists is an error. An unresolved permission or AskUserQuestion dialog on the target counts as busy and is
// dismissed through CancelPermBySnapshot or CancelAskBySnapshot (Escape, entry resolved, buttons frozen); otherwise
// the live pane decides (LiveBusyState) and an idle pane gets nothing.
func InterruptIfBusy(bs *types.BotState, extractTarget func(string) string, target injector.TmuxTarget, owner ...InterruptOwner) (bool, error) {
	if !injector.SessionExists(target) {
		return false, fmt.Errorf("tmux pane %s no longer exists", target.PaneID)
	}
	tmuxTarget := injector.FormatTarget(target)
	if snap, ok := bs.PendingWait.FindByTmuxTarget(tmuxTarget); ok {
		if len(owner) > 0 && (!owner[0].StillOwner() || (snap.SessionID != "" && snap.SessionID != owner[0].SessionID)) {
			return false, ErrInterruptOwnerExpired
		}
		if snap.ToolName == "AskUserQuestion" {
			CancelAskBySnapshot(bs.Bot, bs.PendingWait, bs.PendingMsgStore, extractTarget, *snap)
		} else {
			CancelPermBySnapshot(bs, extractTarget, *snap)
		}
		return true, nil
	}
	sent := false
	escapeIfBusy := func() error {
		if len(owner) > 0 && !owner[0].StillOwner() {
			return ErrInterruptOwnerExpired
		}
		if state, _ := LiveBusyState(bs.HookRunning, tmuxTarget); state == stores.BusyIdle {
			return nil
		}
		sent = true
		return injector.SendKeys(target, "Escape")
	}
	if len(owner) == 0 {
		err := escapeIfBusy()
		return sent, err
	}
	err := injector.WithInjectLock(target, escapeIfBusy)
	return sent, err
}

// DoCancelPerm cancels a CC PermissionRequest selected by its Telegram coordinates.
// EditFunc uses PendingMsgStore-provided msgID and chatID parameters.
func DoCancelPerm(
	bs *types.BotState,
	extractTarget func(string) (*injector.TmuxTarget, error),
	snap stores.EntrySnapshot,
) string {
	if snap.Backend == "agy" || snap.Resolved {
		return ""
	}
	msgID, uuid := snap.MsgID, snap.UUID
	won, _, _ := bs.PendingWait.ResolveIfUnresolved(uuid, stores.WaitEvent{Type: "cancel"})
	if !won {
		return ""
	}
	targetPtr, err := extractTarget(snap.MsgText)
	if err == nil && targetPtr != nil {
		injector.SendKeys(*targetPtr, "Escape")
	}
	FreezePermissionEdit(bs, snap, "❌ Cancelled", false)
	logger.Info(fmt.Sprintf("Permission cancelled: msg_id=%d uuid=%s", msgID, uuid))
	return uuid
}

// IsRouteToolNotifyOff checks if the resolved route for a tmux target has ToolNotifyOff=true.
func IsRouteToolNotifyOff(ss *stores.SessionStateStore, tmuxTarget string) bool {
	routes, err := config.LoadRoutes()
	if err != nil {
		return false
	}
	info := ss.FindInfoByTarget(tmuxTarget)
	if info == nil {
		return false
	}
	if info.Name != "" {
		if route, ok := routes.NameRouteMap[info.Name]; ok {
			return route.ToolNotifyOff
		}
	}
	sid, found := ss.FindByTarget(tmuxTarget)
	if found {
		if route, ok := routes.NameRouteMap[sid]; ok {
			return route.ToolNotifyOff
		}
	}
	return false
}

// GetPrivateChat returns the default private chat.
func GetPrivateChat() (*tele.Chat, string, int) {
	chatIDStr := pairing.GetDefaultChatID()
	if chatIDStr == "" {
		return nil, "", 0
	}
	chatIDInt, _ := strconv.ParseInt(chatIDStr, 10, 64)
	return &tele.Chat{ID: chatIDInt}, chatIDStr, 0
}

// DoDecidePerm resolves a PermissionRequest: ResolveIfUnresolved + EditOrDefer.
// EditFunc uses PendingMsgStore-provided msgID and chatID parameters.
func DoDecidePerm(
	bs *types.BotState,
	checkAlive func(string) bool,
	extractTarget func(string) (*injector.TmuxTarget, error),
	snap stores.EntrySnapshot,
	decision string,
) (*PermDecision, error) {
	msgID := snap.MsgID
	if snap.Backend == "agy" || snap.Resolved {
		return nil, fmt.Errorf("no pending permission for msg_id %d", msgID)
	}
	if snap.TmuxTarget != "" && !checkAlive(snap.TmuxTarget) {
		return nil, fmt.Errorf("session disconnected")
	}
	uuid := snap.UUID
	d, err := resolvePermissionFromSnap(snap, decision)
	if err != nil {
		return nil, err
	}
	var updatedPerms []interface{}
	if d.UpdatedPermissions != nil {
		var perms []interface{}
		json.Unmarshal(d.UpdatedPermissions, &perms)
		updatedPerms = perms
	}
	ccOutput := BuildPermCCOutput(d.Behavior, d.Message, updatedPerms)
	won, _, _ := bs.PendingWait.ResolveIfUnresolved(uuid, stores.WaitEvent{
		Type:   "answer",
		Output: ccOutput,
	})
	if !won {
		return nil, fmt.Errorf("no pending permission for msg_id %d", msgID)
	}
	FreezePermissionEdit(bs, snap, decision, false)
	logger.Info(fmt.Sprintf("Permission resolved: msg_id=%d decision=%s uuid=%s", msgID, decision, uuid))
	targetPtr, err2 := extractTarget(snap.MsgText)
	if err2 == nil && targetPtr != nil {
		bs.ReactionTracker.RecordPending(bs.Bot, injector.FormatTarget(*targetPtr), snap.ChatID, msgID)
	}
	return &d, nil
}
