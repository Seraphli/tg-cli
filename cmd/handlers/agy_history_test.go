package handlers

import (
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/Seraphli/tg-cli/cmd/stores"
	"github.com/Seraphli/tg-cli/cmd/types"
	"github.com/Seraphli/tg-cli/internal/config"
	"github.com/Seraphli/tg-cli/internal/tgfake"
	tele "gopkg.in/telebot.v3"
)

func TestAGYHistoryToggleUsesCallbackMessageChat(t *testing.T) {
	setupTestConfig(t, config.AppConfig{})
	server := tgfake.New(t)
	dir := t.TempDir()
	bs := &types.BotState{Bot: server.Bot(t), Pages: stores.NewPageCacheStore(), SessionState: stores.NewSessionStateStore(dir)}
	RegisterCallbackHandlers(bs)
	const msgID = 17
	chats := []struct {
		id      int64
		session string
		target  string
	}{
		{-100101, "first-history", "main:0.0"},
		{-100102, "second-history", "main:1.0"},
	}
	creds := config.Credentials{Port: 12500}
	for _, chat := range chats {
		creds.PairingAllow.IDs = append(creds.PairingAllow.IDs, strconv.FormatInt(chat.id, 10))
	}
	if err := config.SaveCredentials(creds); err != nil {
		t.Fatal(err)
	}
	for _, chat := range chats {
		path := filepath.Join(dir, chat.session+".jsonl")
		record := fmt.Sprintf(`{"step_index":1,"type":"PLANNER_RESPONSE","content":%q,"tool_calls":[{"name":"run_command","args":{"command":%q}}]}`+"\n", chat.session, "tool in "+chat.session)
		if err := os.WriteFile(path, []byte(record), 0600); err != nil {
			t.Fatal(err)
		}
		if err := bs.SessionState.RegisterAGY(chat.session, chat.target, dir, path); err != nil {
			t.Fatal(err)
		}
		markup := &tele.ReplyMarkup{}
		bs.Pages.Store(chat.id, msgID, chat.session, &stores.PageEntry{
			Event: agyHistoryEvent, PermRows: []tele.Row{markup.Row(markup.Data("Show tools", agyHistoryButton, chat.session, "on"))},
		})
	}
	press(bs.Bot, &tele.Chat{ID: chats[0].id}, msgID, 0, agyHistoryButton, chats[1].session+"|on")
	if server.Count("editMessageText") != 0 {
		t.Fatal("history toggle accepted another chat's callback data")
	}
	for i, chat := range chats {
		press(bs.Bot, &tele.Chat{ID: chat.id}, msgID, 0, agyHistoryButton, chat.session+"|on")
		call := lastCall(t, server, "editMessageText")
		if server.Count("editMessageText") != i+1 ||
			fmt.Sprint(call.Params["chat_id"]) != fmt.Sprint(chat.id) ||
			fmt.Sprint(call.Params["message_id"]) != fmt.Sprint(msgID) ||
			!strings.Contains(callText(call), "tool in "+chat.session) {
			t.Fatalf("toggle did not edit chat %d with its own history: %+v", chat.id, call)
		}
		page, ok := bs.Pages.Get(chat.id, msgID)
		if !ok || page.PermRows[0][0].Text != "Hide tools" {
			t.Fatalf("toggle did not update chat %d's history control: %+v", chat.id, page)
		}
	}
	for _, msg := range []*tele.Message{nil, {ID: msgID}} {
		bs.Bot.ProcessUpdate(tele.Update{Callback: &tele.Callback{
			ID: "inaccessible", Sender: &tele.User{ID: 1},
			Data: "\f" + agyHistoryButton + "|" + chats[0].session + "|off", Message: msg,
		}})
		if got := callText(lastCall(t, server, "answerCallbackQuery")); got != "Not paired" {
			t.Errorf("inaccessible history callback response = %q", got)
		}
	}
	if server.Count("editMessageText") != len(chats) {
		t.Fatalf("inaccessible history callback issued an edit: %v", server.Methods())
	}
}
