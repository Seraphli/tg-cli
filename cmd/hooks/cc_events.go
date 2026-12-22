package hooks

import (
	"fmt"
	"time"

	"github.com/Seraphli/tg-cli/cmd/helpers"
	"github.com/Seraphli/tg-cli/cmd/types"
	"github.com/Seraphli/tg-cli/internal/injector"
	"github.com/Seraphli/tg-cli/internal/logger"
	"github.com/Seraphli/tg-cli/internal/notify"
)

func handleCCStopFailure(bs *types.BotState, cb Callbacks, p *helpers.HookPayload, chat int64, cwdForRoute, hookAgentName string, hookTopicID int) {
	// cc fires StopFailure INSTEAD of Stop when an API error ended the turn (after cc's own retries: up to
	// about 3 minutes for a retryable kind). Like pi's agent_idle error arm it clears busy and sends the Run
	// Error notification with the pane's error line, and does NOTHING else to the turn: no relabel or
	// finalize of the last bubble, no StopCooldown, no CancelPendingWait and no ClearCCActivity (the next
	// UserPromptSubmit cancels the waits and rotates the streams, the 4 s stamp expires by itself). The
	// error kind is not read: every kind notifies.
	if p.TmuxTarget != "" {
		bs.HookRunning.SetIdle(p.TmuxTarget)
		cb.TypingLog("state: event=StopFailure target=%s state=idle", p.TmuxTarget)
		// The turn is over (no Stop follows): the held queue no longer holds past it.
		bs.InjectQueue.ClearHeld(p.TmuxTarget)
	}
	if chat != 0 {
		body := "⚠️ cc run error\n\n" + p.LastAssistantMessage
		nd := EventNotification(bs, p, "AgentError", cwdForRoute, hookAgentName, body)
		flushCompactPending(bs, p.SessionID)
		bs.MessageQueue.DispatchAsync(p.SessionID, "msg:agent-error-notify", func() error {
			cb.SendEventNotification(bs, chat, p.SessionID, nd, hookTopicID)
			return nil
		})
		// A weekly-window rate limit opens a popup and waits for a choice; the 5-hour window shows none and
		// cc continues alone, so "1" + Enter go out only when the popup is on screen. A goroutine: the wait
		// for the popup must not hold the Hook FIFO.
		if p.Error == "rate_limit" && p.TmuxTarget != "" {
			go func() {
				t, err := injector.ParseTarget(p.TmuxTarget)
				if err != nil || !helpers.WaitForPaneContent(t, "❯ 1. Stop and wait for limit to reset", 5*time.Second) {
					return
				}
				injector.SendKeys(t, "1")
				time.Sleep(500 * time.Millisecond)
				injector.SendKeys(t, "Enter")
				logger.Info(fmt.Sprintf("Rate-limit auto-handled: sent 1 + Enter to %s", p.TmuxTarget))
				sendOpts := helpers.SendOpts{TopicID: hookTopicID}
				text := fmt.Sprintf("⚠️ Rate limit detected\n📟 %s\n\nAuto-selected \"Stop and wait\"", notify.FormatPaneID(p.TmuxTarget))
				flushCompactPending(bs, p.SessionID)
				bs.MessageQueue.DispatchAsync(p.SessionID, "msg:rate-limit", func() error {
					helpers.RetrySend(bs.Bot, chat, text, sendOpts)
					return nil
				})
			}()
		}
	}
}

func flushCCToolBoundary(bs *types.BotState, cb Callbacks, p *helpers.HookPayload, arrivedAt time.Time) {
	transcriptPath := p.TranscriptPath
	tUseID := p.ToolUseID
	getText := func() (text string, hasText, lineWritten bool) {
		_, text, hasText, lineWritten = helpers.TailFindToolUse(transcriptPath, tUseID)
		return
	}
	ss := bs.Streams.Session(p.SessionID)
	seedGroup := func(messageID string) (map[int]string, int, bool) {
		ss.DataMu.Lock()
		defer ss.DataMu.Unlock()
		e, ok := ss.Msgs[messageID]
		if !ok {
			return nil, -1, false
		}
		deltas := make(map[int]string, len(e.Deltas))
		for k, v := range e.Deltas {
			deltas[k] = v
		}
		return deltas, e.FinalIdx, e.FinalIdx >= 0
	}
	isRendered := func(text string) bool {
		ss.DataMu.Lock()
		defer ss.DataMu.Unlock()
		for _, mid := range ss.Order {
			e := ss.Msgs[mid]
			if e.PromptID != p.PromptID {
				continue
			}
			if t, complete := e.AssembledText(); complete && t == text {
				return true
			}
		}
		return false
	}
	hadText := bs.SessionEvents.ResolveContentAddressedToolBoundary(p.SessionID, p.PromptID, getText, seedGroup, isRendered)
	logger.Info(fmt.Sprintf("tool-boundary wait done: session=%s prompt=%s branch=content_matched had_text=%v elapsed_ms=%d",
		p.SessionID, p.PromptID, hadText, time.Since(arrivedAt).Milliseconds()))
	cb.FlushStreamOp(bs, p.SessionID)
	sendBelow := bs.Streams.TakeSendBelowSinceTool(p.SessionID)
	if sendBelow {
		resetCompactAndScheduleDelete(bs, p.SessionID)
	}
}
