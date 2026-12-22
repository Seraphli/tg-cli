package hooks

import (
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/Seraphli/tg-cli/cmd/helpers"
	"github.com/Seraphli/tg-cli/cmd/stores"
	"github.com/Seraphli/tg-cli/cmd/types"
	"github.com/Seraphli/tg-cli/internal/config"
	"github.com/Seraphli/tg-cli/internal/logger"
	"github.com/Seraphli/tg-cli/internal/notify"
	"github.com/Seraphli/tg-cli/internal/telegram"
)

func handlePreToolUse(bs *types.BotState, cb Callbacks, p *helpers.HookPayload, chat int64, cwdForRoute, hookAgentName string, hookTopicID int, arrivedAt time.Time) {
	if p.TmuxTarget != "" {
		bs.HookRunning.SetRunning(p.TmuxTarget)
		cb.TypingLog("state: event=PreToolUse target=%s state=running", p.TmuxTarget)
	}
	// R10-item1: only an MD-final opens the routing window; PreToolUse is a routing SIGNAL within an
	// already-armed window, never an independent trigger. If no window is armed, SignalEvent is a
	// no-op (returns false) and the idle ticker is the only fallback for turns with no MD-final.
	if p.TmuxTarget != "" && bs.InjectQueue.HasItems(p.TmuxTarget) {
		bs.InjectRoute.SignalEvent(p.TmuxTarget, "PreToolUse", p.ToolName)
	}
	// Skip TG notifications for subagent tool calls
	if p.AgentID != "" {
		return
	}
	if p.TmuxTarget != "" {
		// §F #5 (B.7 STATE/IO SPLIT): TakeReactions removes the tracked entries on the Hook FIFO
		// (state); the clear I/O (ApplyClear) is enqueued onto the Message FIFO (DispatchAsync).
		clearEntries := bs.ReactionTracker.TakeReactions(p.TmuxTarget)
		if len(clearEntries) > 0 {
			bs.MessageQueue.DispatchAsync(p.SessionID, "msg:clear-reactions", func() error {
				bs.ReactionTracker.ApplyClear(bs.Bot, clearEntries)
				return nil
			})
		}
	}
	// Codex uses transcript-based Update; CC uses streaming boundary flush
	if p.Backend == "codex" {
		handleCodexPreToolUse(bs, cb, p, chat, cwdForRoute, hookAgentName, hookTopicID)
	} else if p.Backend != "agy" {
		if p.ToolName != "AskUserQuestion" {
			if p.Backend == "cc" {
				flushCCToolBoundary(bs, cb, p, arrivedAt)
			} else {
				flushStreamToolBoundary(bs, cb, p, arrivedAt)
			}
		}
	}
	// Send tool detail notification if configured
	toolCfg, _ := config.LoadAppConfig()
	if p.ToolName == "AskUserQuestion" {
		// AskUserQuestion has its own PendingWait/permission notification flow — no tool-detail
		// notification is emitted here. (Fix 13c: skip is intentional, logged at Debug.)
		logger.Debug(fmt.Sprintf("ToolUse: no tool-detail notification for AskUserQuestion (handled by PendingWait flow) tool_use_id=%s", p.ToolUseID))
	} else if !helpers.ShouldNotifyTool(p.ToolName, toolCfg.ToolNotifyEnabled, toolCfg.ToolNotifyList) {
		// Fix 13c: notification skipped because tool-notify is disabled or the tool is not in the
		// notify list. Log so future investigations are not blind about missing tool notifications.
		logger.Debug(fmt.Sprintf("ToolUse: notification disabled for tool=%s (tool-notify off or not in list)", p.ToolName))
	} else {
		// S7 shared PreToolUse point: a tool notification WILL be emitted (compact or standard),
		// so record the tool-notify mark BEFORE the branch for the late-MD residual observability.
		bs.Streams.SetLastToolNotify(p.SessionID, p.PromptID)
		toolChat, toolTopicID := chat, hookTopicID
		if chat != 0 && helpers.IsRouteToolNotifyOff(bs.SessionState, p.TmuxTarget) {
			toolChat, toolTopicID = helpers.GetPrivateChat()
		}
		if toolChat == 0 {
			// Fix 13c: no target chat resolved (routing off / no configured chat). Log the skip.
			logger.Debug(fmt.Sprintf("ToolUse: no target chat, skipping notification for tool=%s", p.ToolName))
		} else if toolCfg.ToolNotifyCompact {
			enqueueCompactTool(bs, p, toolChat, toolTopicID, cwdForRoute, hookAgentName, toolCfg)
		} else {
			// Standard detailed mode
			toolText := notify.BuildToolNotifyText(p.ToolName, p.ToolInput, cwdForRoute)
			if toolText != "" {
				if p.ToolUseID != "" {
					// S8: allocate the internal id on the Hook FIFO, store the tool-use entry (with
					// SessionID for CleanupSession), then enqueue a Message-FIFO msg:tool-send op that
					// sends the notification and Sets the internal-id -> TG-msg-id mapping on success.
					internalID := bs.MsgIDMap.Allocate()
					entry := &stores.ToolUseMsgEntry{InternalID: internalID, TopicID: toolTopicID, Body: toolText, Rich: true, SessionID: p.SessionID}
					bs.ToolUseMsgs.Store(p.ToolUseID, entry)
					session := p.SessionID
					nd := EventNotification(bs, p, "ToolUse", cwdForRoute, hookAgentName, toolText)
					nd.ToolName = p.ToolName
					sendChat := toolChat
					sendTopicID := toolTopicID
					bs.MessageQueue.DispatchAsync(session, "msg:tool-send", func() error {
						owner := telegram.Owner{Kind: "tool", SessionID: session, InternalID: internalID, ToolID: p.ToolUseID}
						sent, err := cb.SendEventNotification(bs, sendChat, session, nd, sendTopicID, owner)
						var unresolved *telegram.PendingError
						if errors.As(err, &unresolved) {
							bs.MsgIDMap.Await(internalID, unresolved.RandomID, session, owner.ToolID, func(rich bool) { entry.ChatID = sendChat; entry.Rich = rich })
						}
						if sent > 0 {
							entry.ChatID = sendChat
							bs.MsgIDMap.Set(internalID, sent, session)
						}
						return nil
					})
					// S9 fast-tool path: if PostToolUse already arrived (fast tool beat this PreToolUse
					// under async), capture the entry's internal id, Consume the buffered signal, Delete the
					// tool-use entry, and enqueue the SAME msg:tool-result op — exactly ONE result edit per
					// tool_use_id. The result op runs AFTER the tool-send op on the Message FIFO, so the
					// mapping is Set before the result op Gets it.
					if sig, pok := bs.Streams.GetPostToolArrived(p.SessionID, p.ToolUseID); pok {
						if entry, eok := bs.ToolUseMsgs.Get(p.ToolUseID); eok {
							bs.Streams.ConsumePostToolArrived(p.SessionID, p.ToolUseID)
							bs.ToolUseMsgs.Delete(p.ToolUseID)
							enqueueToolResultEdit(bs, p.SessionID, p.Project, cwdForRoute, p.TmuxTarget, p.ToolName, hookAgentName, p.Backend, p.ToolUseID, entry, sig.Response, true)
						}
					}
				}
			} else {
				// Fix 13c: empty notification body — only reachable when tool_input is absent or
				// unparseable (BuildToolNotifyText returns a name skeleton for no-arg tools). Log so
				// a missing tool notification is never silent.
				logger.Info(fmt.Sprintf("ToolUse: empty notification body for tool=%s (unparseable/absent tool_input), skipping", p.ToolName))
			}
		}
	}
}

func flushStreamToolBoundary(bs *types.BotState, cb Callbacks, p *helpers.HookPayload, arrivedAt time.Time) {
	// S6 QUEUE-LOOKAHEAD (rev 13 predicate; rev 14/15/16 ordering fixes): drain/wait for any
	// LAGGING pre-tool MessageDisplay for THIS tool boundary on the Hook FIFO, then flush it
	// before the tool notification (text -> tool). Replaces the old poll-external-state
	// tool-boundary wait. arrivedAt is the in-scope ingress stamp of this PTU job. f23 (boss
	// restoration): deadline = arrivedAt + budget (1500ms), floor = arrivedAt + b2Floor (500ms).
	deadline := arrivedAt.Add(budget)
	floor := arrivedAt.Add(b2Floor)
	// eligible: a MessageDisplay that arrived within the absolute deadline and is prompt-
	// compatible (a non-empty prompt_id mismatch disqualifies; empty on either side is fine).
	eligible := func(m stores.JobMeta) bool {
		return m.Event == "MessageDisplay" && !m.ArrivedAt.After(deadline) &&
			!(m.PromptID != "" && p.PromptID != "" && m.PromptID != p.PromptID)
	}
	// boundary: the front-scan STOPS here — the next tool, THIS tool's own PostToolUse (so a
	// post-tool MD is never drained into the pre-tool flush), a turn-terminal, anything past the
	// deadline, or a different-prompt MessageDisplay (rev 15 MAJOR1 zero-grace terminate).
	boundary := func(m stores.JobMeta) bool {
		return m.Event == "PreToolUse" || m.Event == "PostToolUse" || m.Event == "Stop" || m.Event == "UserPromptSubmit" ||
			m.Event == "SessionEnd" || m.ArrivedAt.After(deadline) ||
			(m.Event == "MessageDisplay" && m.PromptID != "" && p.PromptID != "" && m.PromptID != p.PromptID)
	}
	// (a) snapshot+clear the marker BEFORE the drain (a drain may re-set it for bubble B).
	initialText := bs.Streams.TakeNewTextSinceTool(p.SessionID)
	// (b) ALWAYS run every already-queued eligible pre-tool MD now (incl. a 2nd bubble), front-
	// scanning and stopping at a boundary (rev 15 BLOCKER — the drain is never skipped).
	n := bs.SessionEvents.DrainAndRunMatching(p.SessionID, eligible, boundary)
	// (c) WAIT only when no pre-tool text has arrived AND nothing was queued. f23: the floored
	// variant honors the b2Floor=500ms early-exit floor and the budget=1500ms deadline (nil
	// resolve = the pre-f23 drain-until-deadline semantics; an eligible pre-tool MD still drains
	// and thus renders before the tool at ANY time, including inside the floor).
	waitBranch := "skipped"
	if !initialText && n == 0 {
		waitBranch = bs.SessionEvents.WaitForMatchOrDeadlineFloored(p.SessionID, p.PromptID, eligible, boundary, nil, floor, deadline)
	}
	// (d) consume the post-drain marker on its OWN statement (NO || short-circuit, rev 16
	// BLOCKER3) so a drain-set marker (bubble B) cannot leak to the next PTU, then merge.
	drainedText := bs.Streams.TakeNewTextSinceTool(p.SessionID)
	hadNewText := initialText || drainedText
	// f23: log the tool-boundary wait resolution (branch + elapsed since ingress) like the
	// original 56e071f streamFlushAwaitToolBoundary did, so raws prove the restored window fired.
	logger.Info(fmt.Sprintf("tool-boundary wait done: session=%s prompt=%s branch=%s had_text=%v n_drained=%d elapsed_ms=%d floor_ms=%d budget_ms=%d",
		p.SessionID, p.PromptID, waitBranch, hadNewText, n, time.Since(arrivedAt).Milliseconds(), b2Floor.Milliseconds(), budget.Milliseconds()))
	// (e) UNCONDITIONAL plain pre-tool flush via the NON-DRAINING op (no drainUntilComplete —
	// the lookahead above already drained/waited). Renders the pre-tool text before the notify;
	// a cheap no-op when nothing is renderable (S3).
	cb.FlushStreamOp(bs, p.SessionID)
	// (f) f25: reset the compact-tool cycle iff a NEW TG text message was (or will be) placed
	// BELOW the last tool notification since the last tool — the placement signal, NOT any-text.
	// A continuation that only EDITS the bubble above the tool must not split the compact group
	// (rev 14 BLOCKER3 false split). SendBelowSinceTool is set in flushSession p3 at enqueue time,
	// incl. the pre-tool flush at (e) above, so TAKE it AFTER cb.FlushStreamOp. (No-op in standard
	// mode — ResetAndTake returns 0. Serialized with the Get/Store below on the Hook FIFO
	// worker — the off-FIFO Reset-vs-Store race stays fixed.)
	sendBelow := bs.Streams.TakeSendBelowSinceTool(p.SessionID)
	if sendBelow {
		resetCompactAndScheduleDelete(bs, p.SessionID)
	}
	// f25 observability (codexnote: not behavior proof): distinguish the any-text union (had_text,
	// wait-skip) from the placement signal (new_send_below, reset) in the raws.
	logger.Info(fmt.Sprintf("compact reset decision: session=%s prompt=%s new_send_below=%v had_text=%v",
		p.SessionID, p.PromptID, sendBelow, hadNewText))
}

func handlePostToolUse(bs *types.BotState, p *helpers.HookPayload, event, cwdForRoute, hookAgentName string) {
	// Correlate with pending wait entry and freeze TG button via ResolveIfUnresolved
	if waitEntry, ok := bs.PendingWait.FindMatch(p.SessionID, p.ToolName, helpers.CanonicalToolInput(p.ToolInput), p.ToolUseID); ok {
		label := "✅ Allowed on desktop"
		if waitEntry.ToolName == "AskUserQuestion" {
			var resp struct {
				Answers map[string]string `json:"answers"`
			}
			json.Unmarshal(p.ToolResponse, &resp)
			label = "⌨️ " + helpers.FormatAnswers(resp.Answers)
		}
		// FreezeWaitEntryOnDesktop: ResolveIfUnresolved + BuildFrozenMarkup (state, Hook FIFO); the
		// EditOrDefer callback enqueues msg:freeze-edit onto the Message FIFO (B.8)
		if snap, ok := bs.PendingWait.GetSnapshot(waitEntry.UUID); ok {
			helpers.FreezeWaitEntryOnDesktop(bs, snap, label)
		}
		logger.Info(fmt.Sprintf("Resolved on desktop: uuid=%s tool=%s tool_use_id=%q label=%s", waitEntry.UUID, waitEntry.ToolName, p.ToolUseID, label))
	}
	if event == "PostToolUseFailure" {
		return
	}
	if p.ToolUseID == "" {
		return
	}
	if p.ToolName == "AskUserQuestion" && p.TmuxTarget != "" {
		var resp struct {
			Answers map[string]string `json:"answers"`
		}
		json.Unmarshal(p.ToolResponse, &resp)
		bs.InjectConfirm.NotifyAskAnswered(p.TmuxTarget, resp.Answers)
	}
	if entry, ok := bs.ToolUseMsgs.Get(p.ToolUseID); ok {
		// S9: a tool-use entry exists — capture its internal id, delete the entry (Hook FIFO), and
		// enqueue the msg:tool-result op that resolves the TG msg id via MsgIDMap.Get, applies the
		// result edit, then Delete(internalID) in-op (ordered after tool-send). NO MsgID==0 sentinel.
		bs.Streams.ConsumePostToolArrived(p.SessionID, p.ToolUseID) // idempotent if the fast-tool path already consumed it
		bs.ToolUseMsgs.Delete(p.ToolUseID)
		enqueueToolResultEdit(bs, p.SessionID, p.Project, cwdForRoute, p.TmuxTarget, p.ToolName, hookAgentName, p.Backend, p.ToolUseID, entry, p.ToolResponse, false)
	} else {
		// Round 8 (countable Info): under async, PostToolUse can beat PreToolUse — the PreToolUse
		// fast-tool path handles the result edit, so a miss here is expected, not an error. Buffer the
		// arrival ON the Hook FIFO (S9 intent) so a later PreToolUse can apply the result; the ingress
		// off-FIFO SetPostToolArrived was removed by S0 (enqueue-first reservation).
		bs.Streams.SetPostToolArrived(p.SessionID, p.ToolUseID, p.ToolName, p.ToolResponse)
		logger.Info(fmt.Sprintf("PostToolUse: no stored msg (PreToolUse not yet stored / applied inline) tool_use_id=%s", p.ToolUseID))
	}
	// R9-item3: the PostToolUse-triggered inject-queue flush is REMOVED. The event-driven
	// MD-final trigger (handleMessageDisplay) + the PreToolUse/Stop supplement checks now route
	// queued injects; PostToolUse no longer flushes (the time-based flush was the AskQ-picker bug).
}
