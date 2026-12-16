package handlers

import (
	"fmt"
	"strings"
	"testing"

	"github.com/Seraphli/tg-cli/cmd/stores"
	"github.com/Seraphli/tg-cli/cmd/types"
	"github.com/Seraphli/tg-cli/internal/telegram"
	"github.com/Seraphli/tg-cli/internal/tgfake"
	"github.com/gotd/td/tg"
)

func TestUsagePaginationUsesEditedMessageChat(t *testing.T) {
	const targetChat, commandChat, msgID = -1001234567890, -1009876543210, 42
	for _, tc := range []struct {
		name       string
		current    *tg.Message
		wantChatID int64
	}{
		{"existing message", telegram.MessageAt(targetChat, msgID), targetChat},
		{"reply missing chat", nil, commandChat},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := tgfake.New(t)
			server.On("sendMessage", func(map[string]interface{}) tgfake.Reply {
				return tgfake.Sent(int(msgID))
			})
			bot := server.Bot(t)
			bs := &types.BotState{Bot: bot, Pages: stores.NewPageCacheStore()}
			ctx := messageContext(bot, telegram.MessageAt(commandChat, 1))
			if err := handleUsageCommandTmux(bs, ctx, tc.current, func() (string, error) {
				return strings.Repeat("Usage text\n", 500), nil
			}); err != nil {
				t.Fatal(err)
			}
			edit := lastCall(t, server, "editMessageText")
			if fmt.Sprint(edit.Params["chat_id"]) != fmt.Sprint(tc.wantChatID) || fmt.Sprint(edit.Params["message_id"]) != fmt.Sprint(msgID) {
				t.Fatalf("usage edited the wrong message: %+v", edit.Params)
			}
			page, ok := bs.Pages.Get(tc.wantChatID, msgID)
			if !ok || page.ChatID != tc.wantChatID || len(page.Chunks) < 2 {
				t.Fatalf("usage was not stored under the edited message: %+v", page)
			}
		})
	}
}
