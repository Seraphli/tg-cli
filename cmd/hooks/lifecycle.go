package hooks

import (
	"fmt"
	"strings"

	"github.com/Seraphli/tg-cli/cmd/helpers"
	"github.com/Seraphli/tg-cli/cmd/stores"
	"github.com/Seraphli/tg-cli/cmd/types"
	"github.com/Seraphli/tg-cli/internal/config"
	"github.com/Seraphli/tg-cli/internal/injector"
	"github.com/Seraphli/tg-cli/internal/logger"
	"github.com/Seraphli/tg-cli/internal/notify"
)

func handleSessionStart(bs *types.BotState, cb Callbacks, p *helpers.HookPayload, chat int64, cwdForRoute, hookAgentName string, hookTopicID int) {
	if p.Backend == "cc" || p.Backend == "" {
		bs.SessionState.ObserveCCPrompt(p.SessionID, "", "", true)
	}
	// Skip temp usage sessions
	if p.TmuxTarget != "" {
		if target, err := injector.ParseTarget(p.TmuxTarget); err == nil {
			sNameBytes, _ := injector.TmuxCmd(target, "display-message", "-p", "-t", target.PaneID, "#{session_name}").Output()
			if strings.HasPrefix(strings.TrimSpace(string(sNameBytes)), "tg-cli-usage-") {
				return
			}
		}
	}
	// A compaction ended: the slash command a Force flush held the later items for has run, also when its turn
	// was interrupted (Claude Code sends no Stop then). Other slash commands are not covered.
	if p.Source == "compact" && p.TmuxTarget != "" {
		bs.InjectQueue.ClearHeld(p.TmuxTarget)
	}
	if chat == 0 || p.TmuxTarget == "" {
		return
	}
	resetCompactAndScheduleDelete(bs, p.SessionID)
	// The native PostCompact event owns the completion notice.
	if p.Source != "compact" {
		nd := EventNotification(bs, p, "SessionStart", cwdForRoute, hookAgentName, "")
		// Send on the Message FIFO so Telegram I/O does not delay registration.
		bs.MessageQueue.DispatchAsync(p.SessionID, "msg:sessionstart-notify", func() error {
			cb.SendEventNotification(bs, chat, p.SessionID, nd, hookTopicID)
			return nil
		})
	}
	// Migrate route BEFORE Add() — Add() removes stale same-pane sessions
	if p.TmuxTarget != "" && p.SessionID != "" {
		for oldSID, oldInfo := range bs.SessionState.All() {
			if oldInfo.TmuxTarget == p.TmuxTarget && oldSID != p.SessionID {
				migrated := false
				err := config.UpdateRoutes(func(routes *config.Routes) bool {
					route, ok := routes.NameRouteMap[oldSID]
					if ok {
						routes.NameRouteMap[p.SessionID] = route
						delete(routes.NameRouteMap, oldSID)
					}
					migrated = ok
					return ok
				})
				if err == nil && migrated {
					logger.Info(fmt.Sprintf("Route migrated: old=%s new=%s pane=%s", oldSID[:8], p.SessionID[:8], p.TmuxTarget))
				}
				break
			}
		}
	}
	if p.SessionID != "" && p.TmuxTarget != "" {
		bs.SessionState.Add(p.SessionID, p.TmuxTarget, p.CWD, p.TranscriptPath)
		if p.Backend != "" {
			bs.SessionState.SetBackend(p.SessionID, p.Backend)
		}
		logger.Info(fmt.Sprintf("Session tracked: %s -> %s", p.SessionID, p.TmuxTarget))
	}
}

func handleSessionEnd(bs *types.BotState, cb Callbacks, p *helpers.HookPayload, chat int64, cwdForRoute, hookAgentName string, hookTopicID int, endKnown bool) {
	// Skip sessions not in sessionState at arrival (temp usage sessions filtered at SessionStart were never added)
	if p.SessionID != "" && !endKnown {
		return
	}
	if p.TmuxTarget != "" {
		bs.HookRunning.ClearCCActivity(p.TmuxTarget)
		// A /clear ends the session and starts the next one in this pane: no held state carries over.
		bs.InjectQueue.ClearHeld(p.TmuxTarget)
	}
	// S3b: compact-cycle cleanup stays on the Hook FIFO (INV5). The compact entry is discarded before the
	// notice below is enqueued, so its pending lines are edited in first. resetCompactAndScheduleDelete
	// enqueues the pending edit and the Message-FIFO msg:id-delete for its mapping.
	resetCompactAndScheduleDelete(bs, p.SessionID)
	if chat != 0 {
		text := notify.BuildNotificationText(notify.NotificationData{
			Event: "SessionEnd", Project: p.Project, CWD: cwdForRoute, TmuxTarget: p.TmuxTarget,
			AgentName: hookAgentName,
		})
		sessionEndOpts := helpers.SendOpts{TopicID: hookTopicID, HTML: true}
		// §F #1: the SessionEnd MAIN notification is a blocking send reachable on the Hook FIFO —
		// route it onto the Message FIFO. The msg_id is not reused, so DispatchAsync (fire-and-forget,
		// enqueued in Hook-FIFO order).
		endChat := chat
		endText := text
		endProject := p.Project
		endTarget := p.TmuxTarget
		bs.MessageQueue.DispatchAsync(p.SessionID, "msg:sessionend-main", func() error {
			helpers.RetrySend(bs.Bot, endChat, endText, sessionEndOpts)
			logger.Info(fmt.Sprintf("Notification sent to chat %d: SessionEnd [%s] tmux=%s", endChat, endProject, endTarget))
			return nil
		})
	}
	// Close all @ channels involving this session
	if hookAgentName != "" {
		closedPeers := bs.AtChannels.CloseAll(hookAgentName)
		for _, peer := range closedPeers {
			peerInfo := bs.SessionState.FindByName(peer)
			if peerInfo == nil {
				continue
			}
			msg := helpers.BuildAtMsg(hookAgentName, peer, "", "session ended, channel closed")
			peerChat, peerTopicID := cb.ResolveChat(bs, peerInfo.TmuxTarget)
			if peerChat != 0 {
				sendOpts := helpers.SendOpts{TopicID: peerTopicID}
				// §F #2 STATE/IO SPLIT: capture peerChat+msg+opts on the Hook FIFO (state), enqueue the
				// blocking peer-notify send onto the Message FIFO (DispatchAsync — the msg_id is not reused).
				peerSendChat := peerChat
				peerSendMsg := msg
				peerSendOpts := sendOpts
				bs.MessageQueue.DispatchAsync(p.SessionID, "msg:sessionend-peer", func() error {
					helpers.RetrySend(bs.Bot, peerSendChat, peerSendMsg, peerSendOpts)
					return nil
				})
			}
			// Inject to peer pane (they need to know the channel is gone)
			go func(target, text string) {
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
						return cb.ResolveChat(bs, t)
					},
					FormatPaneID: notify.FormatPaneID,
				}
				helpers.SafeInjectText(p, target, text)
			}(peerInfo.TmuxTarget, msg)
		}
	}
	// S3b: tool-use state cleanup stays on the Hook FIFO (INV5). CleanupSession drops any abandoned
	// PreToolUse tool-use entry for this session.
	bs.ToolUseMsgs.CleanupSession(p.SessionID)
	bs.SessionCounts.Cleanup(p.SessionID)
	CancelPendingWaitBySession(bs, p.SessionID, "", "", "") // cancel (resolve + push cancel) any still-pending hook waits for this session
	// S3b lifecycle-as-op: route EndSession (TTL tombstone; straggler deltas after SessionEnd are dropped)
	// + MsgIDMap.DeleteSession through the Message FIFO (SYNC Dispatch) so the clear is totally ordered
	// with every render op and the map delete runs after all prior mapping ops for this session (INV6).
	bs.MessageQueue.Dispatch(p.SessionID, "msg:lifecycle-endsession", func() error {
		bs.Pages.CleanupSession(p.SessionID)
		bs.Streams.EndSession(p.SessionID)
		bs.MsgIDMap.DeleteSession(p.SessionID)
		return nil
	})
	logger.Info(fmt.Sprintf("Cleaned up session %s", p.SessionID))
	// Signal pending upgrade restart
	if ch, ok := bs.PendingUpgradeRestart.Load(p.TmuxTarget); ok {
		select {
		case ch.(chan struct{}) <- struct{}{}:
		default:
		}
	}
	// Kill tmux pane if this session was exited via /session/exit API
	if _, ok := bs.PendingExitKill.LoadAndDelete(p.TmuxTarget); ok {
		target, parseErr := injector.ParseTarget(p.TmuxTarget)
		if parseErr != nil {
			logger.Error(fmt.Sprintf("SessionEnd kill-pane parse failed: target=%s err=%v", p.TmuxTarget, parseErr))
		} else if err := injector.TmuxCmd(target, "kill-pane", "-t", target.PaneID).Run(); err != nil {
			logger.Error(fmt.Sprintf("SessionEnd kill-pane failed: target=%s err=%v", p.TmuxTarget, err))
		} else {
			logger.Info(fmt.Sprintf("SessionEnd kill-pane: target=%s (exit API)", p.TmuxTarget))
		}
	}
}

func handleUserPromptSubmit(bs *types.BotState, cb Callbacks, p *helpers.HookPayload) {
	if p.Backend == "cc" || p.Backend == "" {
		bs.SessionState.ObserveCCPrompt(p.SessionID, p.PromptID, p.DirectRuntime(nil).PermissionMode, true)
	}
	if p.TmuxTarget != "" {
		// A submit makes the session busy at once; the busy loop classifies it from the next tick.
		bs.HookRunning.SetBusyState(p.TmuxTarget, stores.BusyWorking, "")
	}
	// Only codex Updates read the transcript: everything written so far counts as handled
	if p.Backend == "codex" && p.SessionID != "" && p.TranscriptPath != "" {
		recordCodexOffset(bs, p)
	}
	if p.TmuxTarget != "" {
		cb.TypingLog("state: event=UserPromptSubmit target=%s", p.TmuxTarget)
		bs.InjectConfirm.NotifyUserPromptSubmit(p.TmuxTarget, p.Prompt)
	}
	// A user prompt closes the open compact tool message (its pending lines are edited in first): the next
	// tool line starts a new message at the bottom of the chat instead of filling in the one above.
	resetCompactAndScheduleDelete(bs, p.SessionID)
	// S3b lifecycle-as-op: route Rotate through the Message FIFO (SYNC Dispatch, no lock held) so the
	// stream-clear is totally ordered with every render op — no render-after-clear race (INV6).
	bs.MessageQueue.Dispatch(p.SessionID, "msg:lifecycle-rotate", func() error {
		bs.Streams.Rotate(p.SessionID, p.PromptID) // clear previous turn's entries for new user turn (keeps ClosedTurns tombstone and the entries of this prompt)
		return nil
	})
}
