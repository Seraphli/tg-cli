package handlers

import (
	"fmt"
	"strconv"
	"strings"

	"github.com/Seraphli/tg-cli/cmd/helpers"
	"github.com/Seraphli/tg-cli/cmd/stores"
	"github.com/Seraphli/tg-cli/cmd/types"
	"github.com/Seraphli/tg-cli/internal/markdown"
	"github.com/Seraphli/tg-cli/internal/pairing"
	"github.com/Seraphli/tg-cli/internal/telegram"
	"github.com/gotd/td/tg"
)

const (
	agyHistoryEvent  = "AGYHistory"
	agyHistoryButton = "agy_history"
)

func handleAGYHistoryCommand(bs *types.BotState, c *incoming) error {
	if c.senderID == 0 || (!pairing.IsAllowed(strconv.FormatInt(c.senderID, 10)) &&
		!pairing.IsAllowed(strconv.FormatInt(c.chatID, 10))) {
		return nil
	}
	tmuxStr, _, msg := resolveSessionTarget(bs, c)
	if msg != "" {
		return c.replyText(msg)
	}
	id, _ := bs.SessionState.FindByTarget(tmuxStr)
	info := bs.SessionState.FindInfoByID(id)
	if info == nil || info.Backend != "agy" || info.TranscriptPath == "" {
		return c.replyText("No Antigravity history available.")
	}
	return renderAGYHistory(bs, c, id, info, false)
}

func registerAGYHistory(bs *types.BotState, h handlerTable) {
	h.add(agyHistoryButton, func(c *incoming) error {
		msg := c.msg
		if msg == nil || msg.PeerID == nil || c.senderID == 0 || (!pairing.IsAllowed(strconv.FormatInt(c.senderID, 10)) &&
			!pairing.IsAllowed(strconv.FormatInt(telegram.ChatID(msg.PeerID), 10))) {
			return c.answer("Not paired", false)
		}
		entry, ok := bs.Pages.Get(telegram.ChatID(msg.PeerID), msg.ID)
		data := c.data
		if !ok || entry.Event != agyHistoryEvent ||
			entry.TopicID != c.topicID || !hasCallback(&tg.Message{ReplyMarkup: helpers.Keyboard(entry.PermRows...)}, c.query.Data) {
			return c.answer("History is unavailable in this topic", false)
		}
		id, tools, _ := strings.Cut(data, "|")
		info := bs.SessionState.FindInfoByID(id)
		if id != entry.SessionID || info == nil || info.Backend != "agy" || info.TranscriptPath == "" {
			return c.answer("History is unavailable in this topic", false)
		}
		c.answer("", false)
		return renderAGYHistory(bs, c, id, info, tools == "on")
	})
}

func renderAGYHistory(bs *types.BotState, c *incoming, id string, info *stores.SessionInfo, showTools bool) error {
	result, err := helpers.ReadSessionLog(info, id, 20, !showTools)
	if err != nil || len(result) == 0 {
		return c.replyText("No Antigravity history available.")
	}
	var parts []string
	for _, entry := range result {
		if entry.Tool != "" {
			parts = append(parts, "<b>"+markdown.EscapeHTML(entry.Tool)+"</b> "+markdown.EscapeHTML(entry.ToolDetail))
		} else {
			label := "Antigravity"
			if entry.Type == "user" {
				label = "You"
			}
			parts = append(parts, "<b>"+label+"</b>\n"+markdown.RenderTelegramHTML(entry.Text))
		}
	}
	label := info.Name
	if label == "" {
		label = info.TmuxTarget
	}
	head := "<b>Antigravity history · " + markdown.EscapeHTML(label) + "</b>\n\n"
	chunks := helpers.SplitBody(strings.Join(parts, "\n\n"), 3100)
	for i := range chunks {
		chunks[i] = head + chunks[i]
	}

	toggle, option := "Show tools", "on"
	if showTools {
		toggle, option = "Hide tools", "off"
	}
	rows := []tg.KeyboardInlineButtonRow{helpers.Row(helpers.Button(toggle, agyHistoryButton, id+"|"+option))}
	markup := helpers.BuildPageKeyboardWithExtra(1, len(chunks), rows)
	first := chunks[0]
	if len(chunks) > 1 {
		first += fmt.Sprintf("\n\n📄 1/%d", len(chunks))
	}
	msgID := c.msg.ID
	if c.query == nil {
		msgID, err = helpers.RetrySend(c.bot, c.chatID, first, helpers.SendOpts{TopicID: c.topicID, HTML: true, Markup: markup})
	} else {

		err = helpers.RetryEdit(c.bot, c.msg, first, helpers.SendOpts{HTML: true, Markup: markup})
	}
	if err != nil {
		return err
	}
	bs.Pages.Store(c.chatID, msgID, id, &stores.PageEntry{TopicID: c.topicID,
		Chunks:   chunks,
		Event:    agyHistoryEvent,
		PermRows: rows,
	})
	return nil
}
