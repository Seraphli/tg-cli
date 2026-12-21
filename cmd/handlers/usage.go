package handlers

import (
	"fmt"

	"github.com/Seraphli/tg-cli/cmd/helpers"
	"github.com/Seraphli/tg-cli/cmd/stores"
	"github.com/Seraphli/tg-cli/cmd/types"
	"github.com/Seraphli/tg-cli/internal/logger"
	"github.com/Seraphli/tg-cli/internal/telegram"
	"github.com/gotd/td/tg"
)

// handleUsageCommand handles /bot_usage.
func handleUsageCommand(bs *types.BotState, c *incoming) error {
	id, err := helpers.RetrySend(bs.Bot, c.chatID, "⏳ Fetching usage...", helpers.SendOpts{TopicID: c.topicID, HTML: true})
	msg := telegram.MessageAt(c.chatID, id)
	if err != nil {
		return err
	}
	delKb := &tg.ReplyInlineMarkup{}
	appendDeleteButton(delKb)
	formatted, claudeCache, codexCache, apiErr := helpers.FetchMergedUsage(claudeUsageCache, codexUsageCache)
	claudeUsageCache = claudeCache
	codexUsageCache = codexCache
	if apiErr != nil {
		logger.Error(fmt.Sprintf("handleUsageCommand: %v", apiErr))
		helpers.RetryEdit(bs.Bot, msg, fmt.Sprintf("❌ %s", apiErr.Error()), helpers.SendOpts{HTML: true, Markup: delKb})
		return nil
	}
	logger.Info(fmt.Sprintf("handleUsageCommand: usage fetched len=%d", len(formatted)))
	helpers.RetryEdit(bs.Bot, msg, formatted, helpers.SendOpts{HTML: true, Markup: delKb})
	return nil
}

var claudeUsageCache *helpers.UsageCacheEntry
var codexUsageCache *helpers.UsageCacheEntry

// handleUsageCommandAPI fetches CC usage from the Anthropic OAuth API.
func handleUsageCommandAPI(bs *types.BotState, c *incoming, existingMsg *tg.Message) error {
	bot := bs.Bot
	var msg *tg.Message
	if existingMsg != nil {
		msg = existingMsg
	} else {
		id, err := helpers.RetrySend(bot, c.chatID, "⏳ Fetching CC usage...", helpers.SendOpts{HTML: true, TopicID: c.topicID})
		msg = telegram.MessageAt(c.chatID, id)
		if err != nil {
			return err
		}
	}
	delKb := &tg.ReplyInlineMarkup{}
	appendDeleteButton(delKb)
	var apiErr error
	var formatted string
	formatted, claudeUsageCache, apiErr = helpers.FetchUsageFormatted(claudeUsageCache)
	if apiErr != nil {
		logger.Error(fmt.Sprintf("handleUsageCommand: %v", apiErr))
		helpers.RetryEdit(bot, msg, fmt.Sprintf("❌ %s", apiErr.Error()), helpers.SendOpts{HTML: true, Markup: delKb})
		return nil
	}
	logger.Info(fmt.Sprintf("handleUsageCommand: usage fetched len=%d", len(formatted)))
	helpers.RetryEdit(bot, msg, formatted, helpers.SendOpts{HTML: true, Markup: delKb})
	logger.Info("handleUsageCommand: done")
	return nil
}

// handleUsageCommandTmux fetches CC usage via a temporary tmux session.
func handleUsageCommandTmux(bs *types.BotState, c *incoming, existingMsg *tg.Message, fetchUsage func() (string, error)) error {
	bot := bs.Bot
	var msg *tg.Message
	if existingMsg != nil {
		msg = existingMsg
	} else {
		chat := c.chatID
		id, err := helpers.RetrySend(bot, chat, "⏳ Fetching CC usage...", helpers.SendOpts{HTML: true, TopicID: c.topicID})
		msg = telegram.MessageAt(c.chatID, id)
		if err != nil {
			return err
		}
	}
	delRow := helpers.Row(helpers.Button("🗑 Delete", "del"))
	formatted, err := fetchUsage()
	if err != nil {
		logger.Error(fmt.Sprintf("handleUsageCommand: %v", err))
		errKb := helpers.Keyboard(delRow)
		helpers.RetryEdit(bot, msg, fmt.Sprintf("❌ %s", err.Error()), helpers.SendOpts{HTML: true, Markup: errKb})
		return nil
	}
	logger.Info(fmt.Sprintf("handleUsageCommand: parsed output len=%d", len(formatted)))
	chunks := helpers.SplitBody(formatted, 4000)
	if len(chunks) <= 1 {
		okKb := helpers.Keyboard(delRow)
		helpers.RetryEdit(bot, msg, formatted, helpers.SendOpts{HTML: true, Markup: okKb})
	} else {
		kb := helpers.BuildPageKeyboardWithExtra(1, len(chunks), []tg.KeyboardInlineButtonRow{delRow})
		if err := helpers.RetryEdit(bot, msg, chunks[0]+fmt.Sprintf("\n\n📄 1/%d", len(chunks)), helpers.SendOpts{HTML: true, Markup: kb}); err == nil {
			bs.Pages.Store(telegram.ChatID(msg.PeerID), msg.ID, "", &stores.PageEntry{TopicID: c.topicID, Chunks: chunks, PermRows: []tg.KeyboardInlineButtonRow{delRow}})
		}
	}
	logger.Info("handleUsageCommand: done")
	return nil
}
