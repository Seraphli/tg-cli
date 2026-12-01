package handlers

import (
	"fmt"
	"strconv"
	"strings"

	"github.com/Seraphli/tg-cli/cmd/helpers"
	"github.com/Seraphli/tg-cli/cmd/stores"
	"github.com/Seraphli/tg-cli/cmd/types"
	"github.com/Seraphli/tg-cli/internal/config"
	"github.com/Seraphli/tg-cli/internal/markdown"
	"github.com/Seraphli/tg-cli/internal/pairing"
	tele "gopkg.in/telebot.v3"
)

func agyHistoryRoute(info stores.SessionInfo, id string, routes config.Routes, chatID int64, topic int) bool {
	route, found := routes.NameRouteMap[info.Name]
	if !found {
		route, found = routes.NameRouteMap[id]
	}
	return found && route.ChatID == chatID && route.TopicID == topic &&
		info.Backend == "agy" && info.TranscriptPath != ""
}

func registerAGYHistory(bs *types.BotState) {
	bs.Bot.Handle(&tele.InlineButton{Unique: "agy_history"}, func(c tele.Context) error {
		if c.Sender() == nil || (!pairing.IsAllowed(strconv.FormatInt(c.Sender().ID, 10)) &&
			!pairing.IsAllowed(strconv.FormatInt(c.Chat().ID, 10))) {
			return c.Respond(&tele.CallbackResponse{Text: "Not paired"})
		}
		id, tools, _ := strings.Cut(c.Data(), "|")
		info := bs.SessionState.FindInfoByID(id)
		routes, _ := config.LoadRoutes()
		if info == nil || !agyHistoryRoute(*info, id, routes, c.Chat().ID, c.Message().ThreadID) {
			return c.Respond(&tele.CallbackResponse{Text: "History is unavailable in this topic"})
		}
		c.Respond()
		result, err := helpers.ReadSessionLog(info, id, 20, tools != "on")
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
		if tools == "on" {
			toggle, option = "Hide tools", "off"
		}
		rows := []tele.Row{kb.Row(kb.Data(toggle, "agy_history", id, option))}
		markup := helpers.BuildPageKeyboardWithExtra(1, len(chunks), rows)
		first := chunks[0]
		if len(chunks) > 1 {
			first += fmt.Sprintf("\n\n📄 1/%d", len(chunks))
		}
		var msg *tele.Message
		if tools == "" {
			msg, err = helpers.RetrySend(c.Bot(), c.Chat(), first, inTopic(c.Message().ThreadID, markup, tele.ModeHTML)...)
		} else {
			msg = c.Message()
			_, err = helpers.RetryEdit(c.Bot(), msg, first, markup, tele.ModeHTML)
		}
		if err != nil {
			return err
		}
		bs.Pages.Store(msg.ID, id, &stores.PageEntry{Chunks: chunks, PermRows: rows, ChatID: c.Chat().ID})
		return nil
	})
}
