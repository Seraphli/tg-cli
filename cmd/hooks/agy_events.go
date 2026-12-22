package hooks

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/Seraphli/tg-cli/cmd/helpers"
	"github.com/Seraphli/tg-cli/cmd/stores"
	"github.com/Seraphli/tg-cli/cmd/types"
	"github.com/Seraphli/tg-cli/internal/injector"
	"github.com/Seraphli/tg-cli/internal/logger"
	"github.com/Seraphli/tg-cli/internal/notify"
)

var readNativeAGYContext = func(tmuxTarget, sessionID string, anchorStep int) (helpers.ContextUsage, error) {
	target, err := injector.ParseTarget(tmuxTarget)
	if err != nil {
		return helpers.ContextUsage{}, err
	}
	client, _, err := helpers.OpenAGYClient(target)
	if err != nil {
		return helpers.ContextUsage{}, err
	}
	return client.ContextUsage(sessionID, anchorStep)
}

// handleAGYEvent runs on the Hook FIFO. Only events shared with the tool
// notification path fall through after consuming any visible transcript text.
func handleAGYEvent(bs *types.BotState, cb Callbacks, p *helpers.HookPayload, event string, chat int64, cwd, name string, topic int) bool {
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
	var prior []helpers.AGYRecord
	if turn != "" && progress.Turn != turn {
		if anchor.Kind == "SYSTEM_MESSAGE" && progress.Turn != "" && !progress.Stopped {
			prior = helpers.ReadAGYContinuation(p.TranscriptPath, progress.Turn, progress.LastText, anchor.Step)
		}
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
	send := func(kind, text string, refreshContext bool) {
		notify := chat != 0 && text != ""
		if !notify && !refreshContext {
			return
		}
		if notify {
			resetCompactAndScheduleDelete(bs, p.SessionID)
		}
		nd := EventNotification(bs, p, kind, cwd, name, text)
		bs.MessageQueue.DispatchAsync(p.SessionID, "msg:agy-"+kind, func() error {
			if refreshContext {
				refreshAGYContext(p.SessionID, p.TmuxTarget, p.TranscriptPath, anchor, p.AGYAutoCompactOverride)
			}
			if notify {
				if kind == "Stop" {
					if usage, ok := helpers.ReadContextSnapshot(p.SessionID); ok {
						nd.ContextUsedPct, nd.ContextUsedTokens, nd.ContextWindowSize = int(usage.Percent), usage.UsedTokens, usage.WindowSize
					}
				}
				cb.SendEventNotification(bs, chat, p.SessionID, nd, topic)
			}
			return nil
		})
	}
	visible := func(records []helpers.AGYRecord, priorStep int) (string, int) {
		var chunks []string
		for _, record := range records {
			if record.Kind == "PLANNER_RESPONSE" && record.Step > priorStep && strings.TrimSpace(record.Content) != "" {
				chunks = append(chunks, record.Content)
				priorStep = record.Step
			}
		}
		return strings.Join(chunks, "\n\n"), priorStep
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
	if len(prior) > 0 {
		text, _ := visible(prior, -1)
		// A system wake can change the native model before we deliver the preceding reply.
		p.AGYRuntime = notify.RuntimeInfo{Model: helpers.AGYPlannerModel(prior, -1)}
		send("PreToolUse", text, false)
	}
	if event == "PreToolUse" || event == "Stop" {
		p.AGYRuntime = helpers.AGYTurnRuntime(p.SessionID, anchor, records)
	}
	switch event {
	case "PreInvocation":
		bs.HookRunning.SetRunning(p.TmuxTarget)
		cb.TypingLog("state: event=PreInvocation target=%s state=running", p.TmuxTarget)
	case "PreToolUse":
		if !progress.Stopped {
			text, last := visible(records, progress.LastText)
			progress.LastText = last
			send("PreToolUse", text, false)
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
		body, last := visible(records, progress.LastText)
		progress.LastText = last
		if p.Error != "" || p.StopReason == "ERROR" {
			if body != "" {
				send("Stop", body, false)
			}
			detail := p.Error
			if detail == "" {
				detail = p.StopReason
			}
			send("AgentError", "⚠️ Antigravity run error\n\n"+detail, false)
		} else if compactTurn && p.StopReason != "USER_CANCELED" && progress.LastText == anchor.Step &&
			slices.ContainsFunc(records, func(record helpers.AGYRecord) bool {
				return record.Step > anchor.Step && record.Source == "SYSTEM" && record.Kind == "CHECKPOINT" && record.Status == "DONE"
			}) {
			queueCompactionNotice(bs, cb, p, chat, cwd, name, topic)
		} else {
			refreshContext := !compactAnchor && p.StopReason != "USER_CANCELED" && progress.LastText > anchor.Step
			send("Stop", body, refreshContext)
		}
		bs.SessionWatch.Notify(name, stores.WatchEvent{Event: event, Agent: name, Summary: "Task completed", Detail: body})
	}
	return true
}

func refreshAGYContext(sessionID, tmuxTarget, transcriptPath string, anchor helpers.AGYRecord, override string) {
	since, err := time.Parse(time.RFC3339Nano, anchor.Timestamp)
	if err != nil || !helpers.ValidAGYID(sessionID) {
		return
	}
	// Even if the transcript's timestamp is ahead of the local clock, keep official
	// data recorded after this read starts.
	if readStarted := time.Now(); since.After(readStarted) {
		since = readStarted
	}
	if helpers.HasAGYOfficialContextSince(sessionID, since) {
		return
	}
	usage, err := readNativeAGYContext(tmuxTarget, sessionID, anchor.Step)
	if err != nil {
		return
	}
	if threshold := helpers.AGYOverrideThreshold(override, usage.WindowSize); threshold > 0 {
		usage.Percent = 100 * float64(usage.UsedTokens) / float64(threshold)
		usage.WindowSize = threshold
	}
	latest, _, err := helpers.ReadAGYTurn(transcriptPath)
	if err == nil && latest.Identity() == anchor.Identity() {
		_ = helpers.WriteAGYContextEstimate(sessionID, usage, since)
	}
}

func normalizeAGYTarget(p *helpers.HookPayload) bool {
	target, err := injector.ParseTarget(p.TmuxTarget)
	socket, socketErr := injector.ManagedSocket()
	if err != nil || socketErr != nil || target.Socket != socket || !helpers.ValidAGYID(p.SessionID) {
		return false
	}
	p.TmuxTarget = injector.FormatTarget(target)
	return true
}

func registerAGYHookSession(bs *types.BotState, p *helpers.HookPayload, event string) (bool, error) {
	_, liveID := helpers.AGYTitleState(helpers.GetPaneTitle(p.TmuxTarget))
	knownID, _ := bs.SessionState.FindByTarget(p.TmuxTarget)
	if helpers.GetPaneCommand(p.TmuxTarget) != "agy" ||
		(liveID != "" && liveID != p.SessionID) ||
		(liveID == "" && knownID != p.SessionID && event != "SessionStart") {
		return false, nil
	}
	if err := bs.SessionState.RegisterAGY(p.SessionID, p.TmuxTarget, p.CWD, p.TranscriptPath); err != nil {
		return false, err
	}
	return true, nil
}
