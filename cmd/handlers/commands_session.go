package handlers

import (
	"fmt"
	"strconv"
	"strings"

	"github.com/Seraphli/tg-cli/cmd/helpers"
	"github.com/Seraphli/tg-cli/cmd/types"
	"github.com/Seraphli/tg-cli/internal/injector"
	"github.com/Seraphli/tg-cli/internal/logger"
	"github.com/Seraphli/tg-cli/internal/markdown"
	"github.com/Seraphli/tg-cli/internal/notify"
	"github.com/Seraphli/tg-cli/internal/pairing"
	"github.com/Seraphli/tg-cli/internal/telegram"
)

func registerSessionCommands(bs *types.BotState, bot *telegram.Client, commands handlerTable) {
	commands.add("/resume", func(c *incoming) error {
		payload := strings.TrimSpace(c.payload)
		tmuxStr, target, msg := resolveSessionTarget(bs, c)
		if msg != "" {
			return c.replyText(msg)
		}
		// With payload: inject /resume <payload> directly
		agy := helpers.DetectBackend(tmuxStr) == "agy"
		if payload != "" {
			if agy {
				if err := helpers.RestartAGY(bs.SessionState, target, payload); err != nil {
					return c.replyText("❌ " + err.Error())
				}
				return c.replyText("✅ Antigravity conversation resumed.")
			}
			if err := helpers.QueuedInject(bs.SessionEvents, bs.SessionState, target, "/resume "+payload); err != nil {
				return c.replyText(fmt.Sprintf("❌ Injection failed: %v", err))
			}
			recordPending(bs, tmuxStr, c.chatID, c.msg.ID)
			return nil
		}
		// Without payload: show session picker
		var cwd string
		info := bs.SessionState.FindInfoByTarget(tmuxStr)
		logger.Debug(fmt.Sprintf("/resume: findInfoByTarget tmuxStr=%s found=%v", tmuxStr, info != nil))
		if info != nil && info.CWD != "" {
			cwd = info.CWD
		} else {
			// Fallback: get CWD directly from tmux pane
			if target, parseErr := injector.ParseTarget(tmuxStr); parseErr == nil {
				out, err := injector.TmuxCmd(target, "display-message", "-p", "-t", target.PaneID, "#{pane_current_path}").Output()
				if err == nil {
					cwd = strings.TrimSpace(string(out))
				}
			}
			logger.Debug(fmt.Sprintf("/resume: tmux fallback cwd=%s", cwd))
		}
		if cwd == "" {
			return c.replyText("❌ No working directory info available for this session.")
		}
		currentSID, _ := bs.SessionState.FindByTarget(tmuxStr)
		var sessions []helpers.SessionListEntry
		var err error
		if agy {
			sessions, err = helpers.ListAGYConversations(8, currentSID)
		} else if info != nil && info.ProjectDir != "" {
			sessions, err = helpers.ListProjectSessionsByDir(info.ProjectDir, 8, currentSID)
		} else {
			sessions, err = helpers.ListProjectSessions(cwd, 8, currentSID)
		}
		if err != nil || len(sessions) == 0 {
			return c.replyText("📂 No previous sessions found for this project.")
		}
		if len(sessions) == 0 {
			return c.replyText("📂 No other sessions found for this project.")
		}
		kb := helpers.BuildResumeKeyboard(sessions)
		var lines []string
		lines = append(lines, "📟 "+notify.FormatPaneID(tmuxStr))
		lines = append(lines, "")
		for i, s := range sessions {
			prefix := "🤖"
			if s.SummarySource == "user" {
				prefix = "👤"
			}
			lines = append(lines, fmt.Sprintf("%d. %s %s — %s", i+1, prefix, markdown.EscapeHTML(helpers.TruncateStr(s.Summary, 500)), helpers.RelativeTime(s.Modified)))
		}
		text := strings.Join(lines, "\n")
		_, err = helpers.RetrySend(bot, c.chatID, text, helpers.SendOpts{TopicID: c.topicID, HTML: true, Markup: kb})
		if err != nil {
			return c.replyText(fmt.Sprintf("❌ Failed to send: %v", err))
		}
		return nil
	})

	commands.add("/rewind", func(c *incoming) error { return handleRewindCommand(bs, c) })
	commands.add("/bot_history", func(c *incoming) error { return handleAGYHistoryCommand(bs, c) })
}

func registerNewSessionCommand(bs *types.BotState, commands handlerTable) {
	commands.add("/bot_new", func(c *incoming) error {
		userID := strconv.FormatInt(c.senderID, 10)
		chatID := strconv.FormatInt(c.chatID, 10)
		if !pairing.IsAllowed(userID) && !pairing.IsAllowed(chatID) {
			return c.replyText("❌ Not paired.")
		}
		args := strings.TrimSpace(c.payload)
		sessionName, workDir, command := ParseBotNewArgs(args)
		return StartLaunchFlow(bs, c, sessionName, workDir, command)
	})
}
