package hooks

import (
	"fmt"

	"github.com/Seraphli/tg-cli/cmd/helpers"
	"github.com/Seraphli/tg-cli/cmd/types"
	"github.com/Seraphli/tg-cli/internal/logger"
)

func handlePiAgentStart(bs *types.BotState, cb Callbacks, p *helpers.HookPayload) {
	// pi extension POSTs agent_start at run start (before the first tool call) to mark busy.
	if p.TmuxTarget != "" {
		bs.HookRunning.SetRunning(p.TmuxTarget)
		cb.TypingLog("state: event=agent_start target=%s state=running", p.TmuxTarget)
	}
}

func handlePiAgentIdle(bs *types.BotState, cb Callbacks, p *helpers.HookPayload, chat int64, cwdForRoute, hookAgentName string, hookTopicID int) {
	// pi extension POSTs agent_idle at agent_settled when a run ended in an INTERRUPTED/ERROR
	// stopReason (aborted = ESC, error = retries exhausted) — instead of Stop (which would relabel
	// the last bubble to "Task Completed"). Clears busy (pi busy is store-held with no reaper; Stop's
	// SetIdle is the only other clear) and does NOTHING else to the turn — no
	// finalize/relabel/TryClose/StopCooldown/CancelPendingWait (pending waits are cancelled by the
	// next UserPromptSubmit, ~register.go:256). Matches CC, which posts no Stop on an interrupt.
	// R2/R3 — notifications unify UPWARD: EVERY interrupt notifies. Dispatch on stop_reason (pi's own
	// value, forwarded VERBATIM by the extension — never guessed here): "aborted" => a standalone
	// Interrupted notification; "error" => the AgentError notification carrying error_message;
	// anything else => SetIdle only, no notification.
	if p.TmuxTarget != "" {
		bs.HookRunning.SetIdle(p.TmuxTarget)
		cb.TypingLog("state: event=agent_idle target=%s state=idle", p.TmuxTarget)
		// The run ended (interrupted or on an error) and no Stop follows: the held queue no longer holds past it.
		bs.InjectQueue.ClearHeld(p.TmuxTarget)
	}
	if chat != 0 {
		switch p.StopReason {
		case "aborted":
			// §I3: route the AgentInterrupted send onto the Message FIFO instead of inline on the Hook FIFO.
			aiChat := chat
			flushCompactPending(bs, p.SessionID)
			bs.MessageQueue.DispatchAsync(p.SessionID, "msg:agent-interrupted-notify", func() error {
				cb.SendEventNotification(bs, aiChat, p.SessionID, "AgentInterrupted", p.Project, cwdForRoute, p.TmuxTarget, "⏹ pi run interrupted", "", hookAgentName, hookTopicID)
				return nil
			})
		case "error":
			errBody := "⚠️ pi run error\n\n" + p.ErrorMessage
			// §I3: route the AgentError send onto the Message FIFO instead of inline on the Hook FIFO.
			aeChat := chat
			aeBody := errBody
			flushCompactPending(bs, p.SessionID)
			bs.MessageQueue.DispatchAsync(p.SessionID, "msg:agent-error-notify", func() error {
				cb.SendEventNotification(bs, aeChat, p.SessionID, "AgentError", p.Project, cwdForRoute, p.TmuxTarget, aeBody, "", hookAgentName, hookTopicID)
				return nil
			})
		}
	}
}

func handlePiAgentRetry(bs *types.BotState, cb Callbacks, p *helpers.HookPayload) {
	// pi extension POSTs agent_retry at the retry's agent_start when the PREVIOUS run of this SAME turn
	// ended in a retryable provider error (stream truncation / overloaded / 429 / 5xx) and pi is auto-
	// continuing. Mark the already-rendered (truncated) bubble of this turn interrupted-and-retrying
	// (Item 7): a complete answer follows in a new bubble below. The retry's own agent_start already
	// SetRunning, so agent_retry touches ONLY the bubble — no busy state, no notification. Complementary
	// to (never disturbs) the agent_idle settled path (Item 3b: retries EXHAUSTED -> AgentError).
	if bs.Streams.MarkInterruptedRetry(p.SessionID, p.TurnID) {
		cb.FlushStreamOp(bs, p.SessionID) // re-render the sealed bubble once with the interrupted mark
		logger.Info(fmt.Sprintf("agent_retry: marked interrupted bubble session=%s turn_id=%s error=%s", p.SessionID, p.TurnID, p.ErrorMessage))
	} else {
		logger.Info(fmt.Sprintf("agent_retry: no bubble to mark session=%s turn_id=%s", p.SessionID, p.TurnID))
	}
}
