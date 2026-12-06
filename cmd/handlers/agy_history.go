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
	tele "gopkg.in/telebot.v3"
)

const (
	agyHistoryEvent  = "AGYHistory"
	agyHistoryButton = "agy_history"
)

func handleAGYHistoryCommand(bs *types.BotState, c tele.Context) error {
	if c.Sender() == nil || (!pairing.IsAllowed(strconv.FormatInt(c.Sender().ID, 10)) &&
		!pairing.IsAllowed(strconv.FormatInt(c.Chat().ID, 10))) {
		return nil
	}
	tmuxStr, _, msg := resolveSessionTarget(bs, c)
	if msg != "" {
		return c.Reply(msg)
	}
	id, _ := bs.SessionState.FindByTarget(tmuxStr)
	info := bs.SessionState.FindInfoByID(id)
	if info == nil || info.Backend != "agy" || info.TranscriptPath == "" {
		return c.Reply("No Antigravity history available.")
	}
	return renderAGYHistory(bs, c, id, info, false)
}

func registerAGYHistory(bs *types.BotState) {
	bs.Bot.Handle(&tele.InlineButton{Unique: agyHistoryButton}, func(c tele.Context) error {
		msg := c.Message()
		if msg == nil || msg.Chat == nil || c.Sender() == nil || (!pairing.IsAllowed(strconv.FormatInt(c.Sender().ID, 10)) &&
			!pairing.IsAllowed(strconv.FormatInt(msg.Chat.ID, 10))) {
			return c.Respond(&tele.CallbackResponse{Text: "Not paired"})
		}
		entry, ok := bs.Pages.Get(msg.Chat.ID, msg.ID)
		data := c.Data()
		if !ok || entry.Event != agyHistoryEvent ||
			len(entry.PermRows) != 1 || len(entry.PermRows[0]) != 1 ||
			entry.PermRows[0][0].Unique != agyHistoryButton || entry.PermRows[0][0].Data != data {
			return c.Respond(&tele.CallbackResponse{Text: "History is unavailable in this topic"})
		}
		id, tools, _ := strings.Cut(data, "|")
		info := bs.SessionState.FindInfoByID(id)
		if info == nil || info.Backend != "agy" || info.TranscriptPath == "" {
			return c.Respond(&tele.CallbackResponse{Text: "History is unavailable in this topic"})
		}
		c.Respond()
		return renderAGYHistory(bs, c, id, info, tools == "on")
	})
}

func renderAGYHistory(bs *types.BotState, c tele.Context, id string, info *stores.SessionInfo, showTools bool) error {
	result, err := helpers.ReadSessionLog(info, id, 20, !showTools)
	if err != nil || len(result) == 0 {
		return c.Reply("No Antigravity history available.")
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
	kb := &tele.ReplyMarkup{}
	toggle, option := "Show tools", "on"
	if showTools {
		toggle, option = "Hide tools", "off"
	}
	rows := []tele.Row{kb.Row(kb.Data(toggle, agyHistoryButton, id, option))}
	markup := helpers.BuildPageKeyboardWithExtra(1, len(chunks), rows)
	first := chunks[0]
	if len(chunks) > 1 {
		first += fmt.Sprintf("\n\n📄 1/%d", len(chunks))
	}
	var msg *tele.Message
	if c.Callback() == nil {
		msg, err = helpers.RetrySend(c.Bot(), c.Chat(), first, inTopic(topicOf(c.Message()), markup, tele.ModeHTML)...)
	} else {
		msg = c.Message()
		_, err = helpers.RetryEdit(c.Bot(), msg, first, markup, tele.ModeHTML)
	}
	if err != nil {
		return err
	}
	bs.Pages.Store(helpers.MessageChatID(msg, c.Chat()), msg.ID, id, &stores.PageEntry{
		Chunks:   chunks,
		Event:    agyHistoryEvent,
		PermRows: rows,
	})
	return nil
}
