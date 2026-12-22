package hooks

import (
	"encoding/json"
	"fmt"
	"strings"

	"github.com/Seraphli/tg-cli/cmd/helpers"
	"github.com/Seraphli/tg-cli/cmd/stores"
	"github.com/Seraphli/tg-cli/cmd/types"
	"github.com/Seraphli/tg-cli/internal/config"
	"github.com/Seraphli/tg-cli/internal/logger"
	"github.com/Seraphli/tg-cli/internal/markdown"
	"github.com/Seraphli/tg-cli/internal/notify"
	"github.com/Seraphli/tg-cli/internal/telegram"
)

// insertBeforeLastDetails inserts text before the last </details> in body.
// If </details> is not found, falls back to appending (for safety on non-rich bodies).
func insertBeforeLastDetails(body, text string) string {
	idx := strings.LastIndex(body, "</details>")
	if idx < 0 {
		return body + text
	}
	return body[:idx] + text + body[idx:]
}

// enqueueToolResultEdit enqueues the msg:tool-result op onto the Message FIFO (S9). The op resolves the TG
// msg id via MsgIDMap.Get (a missing mapping logs + skips — NO recovery send), applies the result edit at the
// resolved id, logs the canonical "PostToolUse: updated msg_id=" marker, then Delete(internalID) in-op so the
// mapping delete is ordered AFTER the tool-send op that Set it. inline annotates the fast-tool path (PostToolUse
// beat PreToolUse). Exactly one result edit per tool_use_id — the caller already Deleted the ToolUseMsgs entry.
func enqueueToolResultEdit(bs *types.BotState, sessionID, project, cwd, tmuxTarget, toolName, agentName, backend, toolUseID string, entry *stores.ToolUseMsgEntry, toolResponse json.RawMessage, inline bool) {
	internalID := entry.InternalID
	bs.MessageQueue.DispatchAsync(sessionID, "msg:tool-result", func() error {
		edit := func(tgMsgID int) {
			rl := applyToolResultEditAt(bs, sessionID, project, cwd, tmuxTarget, toolName, agentName, backend, tgMsgID, entry, toolResponse)
			if rl >= 0 && inline {
				logger.Info(fmt.Sprintf("PostToolUse: updated msg_id=%d tool=%s tool_use_id=%s result_len=%d (inline: PostToolUse beat PreToolUse under async)", tgMsgID, toolName, toolUseID, rl))
			} else if rl >= 0 {
				logger.Info(fmt.Sprintf("PostToolUse: updated msg_id=%d tool=%s tool_use_id=%s result_len=%d", tgMsgID, toolName, toolUseID, rl))
			}
			bs.MsgIDMap.Delete(internalID)
		}
		if msgID, ok := bs.MsgIDMap.Get(internalID); ok {
			edit(msgID)
		} else if !bs.MsgIDMap.DeferEdit(internalID, sessionID, edit) {
			logger.Info(fmt.Sprintf("PostToolUse: tool-result skipped, no mapping session=%s internal_id=%d tool=%s tool_use_id=%s", sessionID, internalID, toolName, toolUseID))
		}
		return nil
	})
}

// applyToolResultEditAt edits an existing standard-mode tool-notification message (at the resolved tgMsgID) to
// append the tool result. Runs INSIDE the msg:tool-result op on the Message FIFO. Returns result len.
func applyToolResultEditAt(bs *types.BotState, sessionID, project, cwd, tmuxTarget, toolName, agentName, backend string, tgMsgID int, entry *stores.ToolUseMsgEntry, toolResponse json.RawMessage) int {
	resultText := notify.BuildToolResultText(toolName, toolResponse)
	if backend == "agy" {
		var result struct{ Error string }
		if json.Unmarshal(toolResponse, &result) == nil && result.Error != "" {
			resultText = "❌ Tool failed:\n<pre>" + markdown.EscapeHTML(result.Error) + "</pre>"
		}
	}
	previous, exists := bs.Pages.Get(entry.ChatID, tgMsgID)
	format := helpers.PageRich
	if !entry.Rich {
		format = helpers.PageLegacy
	}
	var nd notify.NotificationData
	if exists {
		nd = helpers.NotificationPageData(previous)
		if !previous.RawMode && !previous.Rich {
			format = helpers.PageLegacy
		}
	} else {
		if backend == "" {
			backend = "cc"
		}
		nd = notify.NotificationData{
			Event: "ToolUse", Project: project, CWD: cwd, TmuxTarget: tmuxTarget, ToolName: toolName,
			AgentName: agentName, Backend: backend, CLICommand: helpers.GetPaneCLICommand(tmuxTarget),
			ContextUsedPct: -1,
		}
		if usage, ok := helpers.ReadSessionContextUsage(sessionID, bs.SessionState.FindInfoByID(sessionID)); ok {
			nd.ContextUsedPct, nd.ContextUsedTokens, nd.ContextWindowSize = int(usage.Percent), usage.UsedTokens, usage.WindowSize
		}
	}
	// Keep the result inside the expandable tool details alongside its arguments.
	nd.Body = insertBeforeLastDetails(entry.Body, "\n\n"+resultText)
	cfg, _ := config.LoadAppConfig()
	view, err := helpers.BuildNotificationPages(nd, format, cfg.RichMaxRunes)
	if err == nil {
		view.TopicID = entry.TopicID
		helpers.KeepNotificationPagePosition(view, previous)
		editMsg := telegram.MessageAt(entry.ChatID, tgMsgID)
		_, err = helpers.EditNotificationPage(bs.Bot, editMsg, view, false)
	}
	if err != nil {
		logger.Error(fmt.Sprintf("Tool result edit failed: session=%s msg_id=%d chat=%d: %v", sessionID, tgMsgID, entry.ChatID, err))
		return -1
	}
	if exists {
		bs.Pages.Replace(entry.ChatID, tgMsgID, previous, view)
	} else {
		bs.Pages.Store(entry.ChatID, tgMsgID, sessionID, view)
	}
	return len(resultText)
}
