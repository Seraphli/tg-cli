package hooks

import (
	"fmt"

	"github.com/Seraphli/tg-cli/cmd/helpers"
	"github.com/Seraphli/tg-cli/cmd/stores"
	"github.com/Seraphli/tg-cli/cmd/types"
	"github.com/Seraphli/tg-cli/internal/logger"
	"github.com/Seraphli/tg-cli/internal/telegram"
)

func recordCodexOffset(bs *types.BotState, p *helpers.HookPayload) {
	lock := bs.SessionCounts.GetLock(p.SessionID)
	lock.Lock()
	bs.SessionCounts.Offsets[p.SessionID] = helpers.TranscriptSize(p.TranscriptPath)
	lock.Unlock()
}

func sendCodexStop(bs *types.BotState, cb Callbacks, p *helpers.HookPayload, chat int64, cwdForRoute, hookAgentName string, hookTopicID int, body string, stopOwner telegram.Owner) {
	if body != "" {
		// §F #4: the codex Stop notification is a blocking send reachable on the Hook FIFO —
		// route it onto the Message FIFO. The msg_id is not reused (fire-and-forget), so
		// DispatchAsync in Hook-FIFO order. Distinct from the CC-branch msg:stop-direct op below
		// (mutually exclusive backends → no double-send).
		stopChat := chat
		stopBody := body
		bs.MessageQueue.DispatchAsync(p.SessionID, "msg:stop-codex", func() error {
			cb.SendEventNotification(bs, stopChat, p.SessionID, "Stop", p.Project, cwdForRoute, p.TmuxTarget, stopBody, "", hookAgentName, hookTopicID, stopOwner)
			return nil
		})
	}
}

func handleCodexPreToolUse(bs *types.BotState, cb Callbacks, p *helpers.HookPayload, chat int64, cwdForRoute, hookAgentName string, hookTopicID int) {
	var body string
	if chat != 0 && p.ToolName != "AskUserQuestion" {
		body = cb.ProcessTranscriptUpdates(bs, p.SessionID, p.TranscriptPath)
		if body != "" {
			// §F #6: the codex PreToolUse Update is a blocking send reachable on the Hook FIFO —
			// route it onto the Message FIFO. DispatchAsync (enqueued in Hook-FIFO order so codex
			// updates stay ordered; the msg_id is not reused).
			// New assistant text resets the compact tool message cycle (independent of the whitelist). S9a:
			// the entry is discarded (Hook FIFO) before the Update is enqueued, so its pending lines are
			// edited in first.
			resetCompactAndScheduleDelete(bs, p.SessionID)
			updChat := chat
			updBody := body
			bs.MessageQueue.DispatchAsync(p.SessionID, "msg:codex-update", func() error {
				cb.SendEventNotification(bs, updChat, p.SessionID, "PreToolUse", p.Project, cwdForRoute, p.TmuxTarget, updBody, "", hookAgentName, hookTopicID)
				return nil
			})
			// Accumulate Update text for @ channel forwarding
			if hookAgentName != "" {
				bs.AtChannels.AppendBuffer(hookAgentName, body)
			}
		} else {
			logger.Info(fmt.Sprintf("PreToolUse Update skipped: session=%s tool=%s reason=no_new_assistant_text", p.SessionID, p.ToolName))
		}
	}
}

func enqueueCodexPendingUpdate(bs *types.BotState, cb Callbacks, p *helpers.HookPayload, entry *stores.PendingWaitEntry, chat int64, topicID int, cwdForRoute, agentName string) {
	if updateBody := cb.ProcessTranscriptUpdates(bs, p.SessionID, p.TranscriptPath, true); updateBody != "" {
		// §F #8: executeSendPendingMessage runs ON the Hook FIFO (send:pending job), so the codex Update
		// blocking send must go onto the Message FIFO. DispatchAsync in Hook-FIFO order (the msg_id is
		// not reused). The compact reset + log stay on the Hook FIFO (state ordering).
		// S9a: discard the compact entry (Hook FIFO) before the Update is enqueued, so its pending lines are
		// edited in first; the ordered map-delete follows on the Message FIFO.
		resetCompactAndScheduleDelete(bs, p.SessionID)
		updChat := chat
		updBody := updateBody
		bs.MessageQueue.DispatchAsync(p.SessionID, "msg:codex-update", func() error {
			cb.SendEventNotification(bs, updChat, p.SessionID, "PreToolUse", p.Project, cwdForRoute, p.TmuxTarget, updBody, "", agentName, topicID)
			return nil
		})
		logger.Info(fmt.Sprintf("PreToolUse Update sent for pending request %s (chat=%d)", entry.UUID, chat))
	}
}
