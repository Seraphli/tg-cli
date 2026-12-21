package handlers

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"github.com/Seraphli/tg-cli/cmd/helpers"
	"github.com/Seraphli/tg-cli/cmd/stores"
	"github.com/Seraphli/tg-cli/cmd/types"
	"github.com/Seraphli/tg-cli/internal/config"
	"github.com/Seraphli/tg-cli/internal/injector"
	"github.com/Seraphli/tg-cli/internal/logger"
	"github.com/Seraphli/tg-cli/internal/pairing"
	"github.com/Seraphli/tg-cli/internal/telegram"
	"github.com/gotd/td/tg"
)

var builtinTools = []string{
	"Edit", "Write", "Bash", "Read", "Glob", "Grep",
	"Agent", "WebFetch", "WebSearch", "MCP", "Skill",
	"TaskCreate", "TaskUpdate", "TaskGet", "TaskList", "TaskStop", "TaskOutput",
	"NotebookEdit", "EnterPlanMode", "ExitPlanMode",
	"EnterWorktree", "ExitWorktree", "Other",
}

// buildToolsMenu builds an inline keyboard for tool notification selection.
func buildToolsMenu(selected []string) *tg.ReplyInlineMarkup {
	availTools := builtinTools
	menu := &tg.ReplyInlineMarkup{}
	selectedSet := make(map[string]bool)
	for _, t := range selected {
		selectedSet[t] = true
	}
	var rows []tg.KeyboardInlineButtonRow
	var pending []tg.KeyboardInlineButton
	for _, tool := range availTools {
		label := "⬜ " + tool
		if selectedSet[tool] {
			label = "✅ " + tool
		}
		pending = append(pending, helpers.Button(label, "tools_toggle", tool))
		if len(pending) == 3 {
			rows = append(rows, helpers.Row(pending...))
			pending = nil
		}
	}
	if len(pending) > 0 {
		rows = append(rows, helpers.Row(pending...))
	}
	// Add All toggle button on the last row
	allSelected := len(selected) >= len(availTools)
	if allSelected {
		for _, tool := range availTools {
			if !selectedSet[tool] {
				allSelected = false
				break
			}
		}
	}
	allLabel := "⬜ All"
	if allSelected {
		allLabel = "✅ All"
	}
	rows = append(rows, helpers.Row(helpers.Button(allLabel, "tools_toggle_all")))
	menu = helpers.Keyboard(rows...)
	return menu
}

// extractReplyTarget finds the pane in either a folded rich header or plain text.
func extractReplyTarget(replyTo *tg.Message) (*injector.TmuxTarget, error) {
	if replyTo == nil {
		return nil, fmt.Errorf("no reply message")
	}
	header, body := replyText(replyTo)
	if targetPtr, err := helpers.ExtractTmuxTargetFromText(header + "\n" + body); err == nil && targetPtr != nil {
		return targetPtr, nil
	}
	return nil, fmt.Errorf("no tmux target in reply")
}

// resolveReplyTargetFromReply resolves + liveness-checks a tmux target from a reply-to notification (its 📟 line).
func resolveReplyTargetFromReply(bs *types.BotState, replyTo *tg.Message) (injector.TmuxTarget, error) {
	targetPtr, err := extractReplyTarget(replyTo)
	if err != nil || targetPtr == nil {
		return injector.TmuxTarget{}, fmt.Errorf("no target found")
	}
	tmuxStr := injector.FormatTarget(*targetPtr)
	if !checkSessionAlive(bs, tmuxStr) {
		return injector.TmuxTarget{}, fmt.Errorf("session not found")
	}
	return *targetPtr, nil
}

// Register registers all Telegram bot handlers.
func Register(bs *types.BotState) {
	bot := bs.Bot
	d := bot.Dispatcher
	d.OnBefore(func(_ context.Context, _ tg.Entities, u tg.UpdateClass) error {
		logger.Info("TG recv " + u.TypeName())
		return nil
	})
	d.OnMessageID(func(ctx context.Context, _ tg.Entities, u *tg.UpdateMessageID) error {
		err := bot.Confirm(ctx, u.RandomID, u.ID)
		if errors.Is(err, telegram.ErrConflict) {
			return nil
		}
		return err
	})
	commands := handlerTable{}
	registerCCCommands(bs, bot, commands)

	registerSessionCommands(bs, bot, commands)

	commands.add("/start", func(c *incoming) error {
		kb := &tg.ReplyInlineMarkup{}
		appendDeleteButton(kb)
		return c.replyText("tg-cli bot is running. Use /bot_pair to pair this chat.", kb)
	})

	registerBindingCommands(bs, bot, commands)

	registerNewSessionCommand(bs, commands)

	usageHandler := func(c *incoming) error {
		userID := strconv.FormatInt(c.senderID, 10)
		chatID := strconv.FormatInt(c.chatID, 10)
		if !pairing.IsAllowed(userID) && !pairing.IsAllowed(chatID) {
			return c.replyText("❌ Not paired.")
		}
		return handleUsageCommand(bs, c)
	}
	commands.add("/bot_usage", usageHandler)
	commands.add("/u", usageHandler)

	checkUpdateHandler := func(c *incoming) error {
		userID := strconv.FormatInt(c.senderID, 10)
		chatID := strconv.FormatInt(c.chatID, 10)
		if !pairing.IsAllowed(userID) && !pairing.IsAllowed(chatID) {
			return c.replyText("❌ Not paired.")
		}
		if c.chatID < 0 {
			chatIDInt := c.chatID
			found := false
			for _, info := range bs.SessionState.All() {
				if info.Name == "" {
					continue
				}
				routes, _ := config.LoadRoutes()
				if route, ok := routes.NameRouteMap[info.Name]; ok && route.ChatID == chatIDInt {
					if checkSessionVersionByTarget(bs, info.TmuxTarget) {
						found = true
					}
				}
			}
			if !found {
				return c.replyText("✅ All sessions in this group are up to date.")
			}
			return nil
		}
		count := checkAllSessionVersions(bs)
		if count == 0 {
			return c.replyText("✅ All sessions are up to date.")
		}
		return nil
	}
	commands.add("/cu", checkUpdateHandler)
	commands.add("/check_update", checkUpdateHandler)

	mergeHandler := func(c *incoming) error {
		userID := strconv.FormatInt(c.senderID, 10)
		chatID := strconv.FormatInt(c.chatID, 10)
		if !pairing.IsAllowed(userID) && !pairing.IsAllowed(chatID) {
			return c.replyText("❌ Not paired.")
		}
		if c.chatID >= 0 {
			return c.replyText("❌ Merge mode is only available in groups.")
		}
		key := stores.MergeKey(c.chatID)
		// Force cancel: /bot_merge cancel
		if strings.TrimSpace(c.payload) == "cancel" {
			buf, _ := bs.MergeBuffers.Finish(key)
			logger.Info(fmt.Sprintf("Merge force cancelled: chat=%d key=%s", c.chatID, key))
			if buf != nil && buf.NotifyMsgID != 0 {
				editMsg := telegram.MessageAt(buf.ChatID, buf.NotifyMsgID)
				helpers.RetryEdit(bot, editMsg, BuildMergeNotifyText("❌ Cancelled", buf.Items), helpers.SendOpts{HTML: true})
			}
			return c.replyText("📎 Merge mode cancelled.")
		}
		if bs.MergeBuffers.Get(key) != nil {
			return c.replyText("⚠️ Merge mode already active. Send messages, then click Submit.")
		}
		tmuxStr, _, err := resolveGroupTarget(bs, c.chatID, c.topicID)
		if err != nil {
			if err.Error() == "multiple sessions bound" {
				return c.replyText("❌ Multiple sessions bound. Reply to a specific notification.")
			}
			return c.replyText("❌ No tmux session bound to this chat.")
		}
		menu := &tg.ReplyInlineMarkup{}
		btnSubmit := helpers.Button("📤 Submit", "merge_submit")
		btnCancel := helpers.Button("❌ Cancel", "merge_cancel")
		menu = helpers.Keyboard(helpers.Row(btnSubmit, btnCancel))
		sent, err := helpers.RetrySend(bot, c.chatID, BuildMergeNotifyText("📝 Collecting (0 messages)", nil), helpers.SendOpts{TopicID: c.topicID, ReplyID: c.msg.ID, Markup: menu, HTML: true})
		if err != nil {
			return err
		}
		bs.MergeBuffers.Start(key, c.chatID, tmuxStr, sent)
		logger.Info(fmt.Sprintf("Merge started: chat=%d target=%s key=%s notify_msg=%d", c.chatID, tmuxStr, key, sent))
		return nil
	}
	commands.add("/bot_merge", mergeHandler)
	commands.add("/m", mergeHandler)

	commands.add("/bot_settings", func(c *incoming) error {
		userID := strconv.FormatInt(c.senderID, 10)
		chatID := strconv.FormatInt(c.chatID, 10)
		if !pairing.IsAllowed(userID) && !pairing.IsAllowed(chatID) {
			return c.replyText("❌ Not paired. Use /bot_pair first.")
		}
		_, err := SendSettingsMenu(bs, c.chatID, c.topicID)
		return err
	})

	registerAtCommand(bs, commands)

	RegisterMessageHandlers(bs, commands)
	RegisterCallbackHandlers(bs)
}

// resolveSessionTarget resolves the target of a command like /resume: the notification replied to, else the
// session bound to the group. msg is the reply text when it cannot be resolved.
func resolveSessionTarget(bs *types.BotState, c *incoming) (tmuxStr string, target injector.TmuxTarget, msg string) {
	if c.reply != nil && !isTopicRootReply(c.msg) {
		t, err := resolveReplyTargetFromReply(bs, c.reply)
		if err != nil {
			if err.Error() == "no target found" {
				return "", injector.TmuxTarget{}, "❌ No tmux session info found in the original message."
			}
			return "", injector.TmuxTarget{}, "❌ tmux session not found. The Claude Code session may have ended."
		}
		return injector.FormatTarget(t), t, ""
	}
	if c.chatID < 0 {
		ts, t, err := resolveGroupTarget(bs, c.chatID, c.topicID)
		if err != nil {
			if err.Error() == "no targets bound" {
				return "", injector.TmuxTarget{}, "💡 Please reply to a notification message to target a session."
			}
			if err.Error() == "multiple sessions bound" {
				return "", injector.TmuxTarget{}, "❌ Multiple sessions bound to this group. Reply to a specific notification."
			}
			return "", injector.TmuxTarget{}, "❌ tmux session not found."
		}
		logger.Debug(fmt.Sprintf("resolveSessionTarget: resolved tmuxStr=%s", ts))
		return ts, t, ""
	}
	return "", injector.TmuxTarget{}, "💡 Please reply to a notification message to target a session."
}
