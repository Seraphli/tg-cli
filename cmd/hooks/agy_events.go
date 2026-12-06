package hooks

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"

	"github.com/Seraphli/tg-cli/cmd/helpers"
	"github.com/Seraphli/tg-cli/cmd/stores"
	"github.com/Seraphli/tg-cli/cmd/types"
	"github.com/Seraphli/tg-cli/internal/logger"
	tele "gopkg.in/telebot.v3"
)

// handleAGYEvent runs on the Hook FIFO. Only events shared with the tool
// notification path fall through after consuming any visible transcript text.
func handleAGYEvent(bs *types.BotState, cb Callbacks, p *helpers.HookPayload, event string, chat *tele.Chat, chatID, cwd, name string, topic int) bool {
	if event == "SessionStart" {
		return false
	}
	anchor, records, err := helpers.ReadAGYTurn(p.TranscriptPath)
	turn := p.TurnID
	if err == nil && anchor.Kind != "" {
		if turn != "" && anchor.Identity() != turn {
			return true
		}
		turn = anchor.Identity()
	}
	userInput := anchor.Kind == "USER_INPUT"
	compactAnchor, compactTurn := false, false
	if userInput {
		prompt := anchor.UserText()
		compactAnchor = helpers.IsAGYCompactCommand(prompt)
		// A delayed hook can be forwarded after the next input becomes the transcript anchor.
		if (event == "PreInvocation" || event == "Stop") && p.Prompt != "" && p.Prompt != prompt &&
			(compactAnchor || helpers.IsAGYCompactCommand(p.Prompt)) {
			return true
		}
		compactTurn = compactAnchor && p.TurnID != "" && p.Prompt == prompt
	}
	progress := bs.SessionCounts.AGYProgress(p.SessionID)
	if turn != "" && progress.Turn != turn {
		*progress = stores.AGYTurnProgress{Turn: turn, LastText: anchor.Step}
		resetCompactAndScheduleDelete(bs, p.SessionID)
		busyState := stores.BusyWorking
		startedCompact := event == "PreInvocation" && compactTurn
		if startedCompact {
			busyState = stores.BusyCompacting
		}
		bs.HookRunning.SetBusyState(p.TmuxTarget, busyState, "")
		if userInput && (!compactAnchor || startedCompact) {
			bs.InjectConfirm.NotifyUserPromptSubmit(p.TmuxTarget, p.Prompt)
		}
	}
	send := func(kind, text string) {
		if chat == nil || text == "" {
			return
		}
		resetCompactAndScheduleDelete(bs, p.SessionID)
		bs.MessageQueue.DispatchAsync(p.SessionID, "msg:agy-"+kind, func() error {
			cb.SendEventNotification(bs, chat, chatID, p.SessionID, kind, p.Project, cwd, p.TmuxTarget, text, "", name, topic)
			return nil
		})
	}
	visible := func() string {
		var chunks []string
		priorStep := progress.LastText
		for _, record := range records {
			if record.Kind == "PLANNER_RESPONSE" && record.Step > priorStep && strings.TrimSpace(record.Content) != "" {
				chunks = append(chunks, record.Content)
				priorStep = record.Step
			}
		}
		progress.LastText = priorStep
		return strings.Join(chunks, "\n\n")
	}
	finishTools := func() {
		for _, result := range progress.Tools {
			entry, exists := bs.ToolUseMsgs.Get(result.ID)
			if !exists {
				continue
			}
			var response json.RawMessage
			if result.Error != "" {
				response, _ = json.Marshal(map[string]string{"error": result.Error})
			} else {
				for _, record := range records {
					if record.Step == result.Step && record.Kind == "GENERIC" && record.Content != "" {
						response, _ = json.Marshal(record.Content)
						break
					}
				}
			}
			bs.ToolUseMsgs.Delete(result.ID)
			enqueueToolResultEdit(bs, p.SessionID, p.Project, cwd, p.TmuxTarget, result.Tool, name, p.Backend, result.ID, entry, response, false)
		}
		progress.Tools = nil
	}
	switch event {
	case "PreInvocation":
		bs.HookRunning.SetRunning(p.TmuxTarget)
		cb.TypingLog("state: event=PreInvocation target=%s state=running", p.TmuxTarget)
	case "PreToolUse":
		if !progress.Stopped {
			send("PreToolUse", visible())
			watchAGYPermission(bs, p, chat, topic)
		}
		return progress.Stopped
	case "PostToolUse":
		progress.Tools = append(progress.Tools, stores.AGYToolResult{ID: p.ToolUseID, Tool: p.ToolName, Error: p.Error, Step: p.Index})
		if p.ToolUseID != "" {
			finishAGYPermission(bs, p.SessionID, p.ToolUseID)
		}
		if p.Error != "" && p.ToolUseID != "" {
			logger.Info(fmt.Sprintf("Antigravity tool failed: session=%s tool_use_id=%s error=%s", p.SessionID, p.ToolUseID, p.Error))
		}
	case "PostInvocation":
		finishTools()
	case "Stop":
		// fullyIdle=false means that background tasks remain after the foreground loop ends.
		if progress.Stopped {
			return true
		}
		progress.Stopped = true
		finishTools()
		finishAGYPermission(bs, p.SessionID, "")
		bs.HookRunning.SetIdle(p.TmuxTarget)
		bs.InjectQueue.ClearHeld(p.TmuxTarget)
		bs.StopCooldown.Record(p.TmuxTarget)
		cb.TypingLog("state: event=Stop target=%s state=idle", p.TmuxTarget)
		body := visible()
		if p.Error != "" || p.StopReason == "ERROR" {
			if body != "" {
				send("Stop", body)
			}
			detail := p.Error
			if detail == "" {
				detail = p.StopReason
			}
			send("AgentError", "⚠️ Antigravity run error\n\n"+detail)
		} else if compactTurn && p.StopReason != "USER_CANCELED" && progress.LastText == anchor.Step &&
			slices.ContainsFunc(records, func(record helpers.AGYRecord) bool {
				return record.Step > anchor.Step && record.Source == "SYSTEM" && record.Kind == "CHECKPOINT" && record.Status == "DONE"
			}) {
			send("Stop", "Conversation compacted.")
		} else {
			send("Stop", body)
		}
		bs.SessionWatch.Notify(name, stores.WatchEvent{Event: event, Agent: name, Summary: "Task completed", Detail: body})
	}
	return true
}
