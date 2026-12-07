package handlers

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/Seraphli/tg-cli/cmd/stores"
	"github.com/Seraphli/tg-cli/cmd/types"
	"github.com/Seraphli/tg-cli/internal/notify"
	"github.com/Seraphli/tg-cli/internal/tgfake"
	tele "gopkg.in/telebot.v3"
)

func TestAskActionCardCallbacks(t *testing.T) {
	for _, tc := range []struct {
		action, terminal, label string
		multi, rich             bool
	}{
		{action: "submit", terminal: "answer", label: "✅ Q1.2 ", multi: true, rich: true},
		{action: "0:1", terminal: "answer", label: "✅ Q1.2 "},
		{action: "chat", terminal: "answer", label: "💬 Chat mode selected", multi: true},
		{action: "cancel", terminal: "cancel", label: "❌ Cancelled", multi: true, rich: true},
	} {
		t.Run(tc.action, func(t *testing.T) {
			server := tgfake.New(t)
			bs := &types.BotState{
				Bot: server.Bot(t), PendingWait: stores.NewPendingWaitStore(), PendingMsgStore: stores.NewPendingMsgStore(),
				ReactionTracker: stores.NewReactionTrackerStore(),
			}
			RegisterCallbackHandlers(bs)
			const uuid, question, chatID, topicID, msgID = "ask", "Which options?", -101, 18, 24
			const descriptionID = msgID - 1
			chat := &tele.Chat{ID: chatID}
			longLabel := strings.Repeat("完整标签<&>", 50) + "option tail"
			choices := notify.BuildQuestionChoicesText(notify.QuestionData{Questions: []notify.QuestionEntry{
				{Header: "Choice", Question: question},
			}}, 72)
			bs.PendingWait.Register(&stores.PendingWaitEntry{
				UUID: uuid, ChatID: chatID, TopicID: topicID, MsgID: msgID, ToolName: "AskUserQuestion", Rich: tc.rich, MsgText: choices,
				Questions: []stores.QuestionMeta{{
					QuestionText: question, NumOptions: 2, OptionLabels: []string{"First", longLabel},
					MultiSelect: tc.multi, SelectedOption: -1,
				}},
			})
			bs.PendingMsgStore.SetAndDrain(uuid, msgID, chatID, choices, topicID)
			server.On("editMessageReplyMarkup", func(map[string]interface{}) tgfake.Reply {
				return tgfake.Reply{Result: map[string]int{"message_id": msgID}}
			})
			press(bs.Bot, chat, descriptionID, topicID, "tool", "AskUserQuestion|"+tc.action)
			press(bs.Bot, &tele.Chat{ID: chatID + 1}, msgID, topicID, "tool", "AskUserQuestion|"+tc.action)
			press(bs.Bot, chat, msgID, topicID+1, "tool", "AskUserQuestion|"+tc.action)
			if bs.PendingWait.PeekTerminal(uuid) != nil || server.Count("editMessageReplyMarkup") != 0 {
				t.Fatal("a foreign or description message acted on the question")
			}
			if tc.multi {
				snap, _ := bs.PendingWait.GetSnapshot(uuid)
				message := &tele.Message{ID: msgID, Chat: chat, ThreadID: topicID}
				labels, err := ToggleAskAndReedit(bs, message, snap, 0, 1)
				if err != nil || len(labels) < 3 || !strings.HasPrefix(labels[1], "✅ Q1.2 ") || strings.Contains(labels[1], "option tail") {
					t.Fatalf("toggle did not preserve bounded numbered labels: labels=%v err=%v", labels, err)
				}
				press(bs.Bot, chat, msgID, topicID, "tool", "AskUserQuestion|0:0")
			}
			press(bs.Bot, chat, msgID, topicID, "tool", "AskUserQuestion|"+tc.action)
			terminal := bs.PendingWait.PeekTerminal(uuid)
			if terminal == nil || terminal.Type != tc.terminal {
				t.Fatal("action did not resolve the bound question")
			}
			var output struct {
				HookSpecificOutput struct {
					Decision struct {
						UpdatedInput struct {
							Answers map[string]string `json:"answers"`
						} `json:"updatedInput"`
					} `json:"decision"`
				} `json:"hookSpecificOutput"`
			}
			if tc.terminal == "answer" {
				if err := json.Unmarshal(terminal.Output, &output); err != nil {
					t.Fatal(err)
				}
				answers := output.HookSpecificOutput.Decision.UpdatedInput.Answers
				switch tc.action {
				case "chat":
					if answers["__chat"] != "true" {
						t.Fatal("chat mode was lost")
					}
				case "submit":
					if answers[question] != "First, "+longLabel {
						t.Fatal("submit returned display labels instead of the full options in order")
					}
				case "0:1":
					if answers[question] != longLabel {
						t.Fatal("single selection returned the shortened option label")
					}
				}
			}
			last := lastCall(t, server, "editMessageReplyMarkup")
			if last.Params["text"] != nil || last.Params["rich_message"] != nil || server.Count("editMessageText") != 0 {
				t.Fatal("keyboard edit rewrote the question text")
			}
			if fmt.Sprint(last.Params["message_id"]) != "24" || fmt.Sprint(last.Params["chat_id"]) != "-101" ||
				!strings.Contains(fmt.Sprint(last.Params["reply_markup"]), tc.label) {
				t.Fatalf("freeze did not edit the action card and selected state: %+v", last)
			}
			count := server.Count("editMessageReplyMarkup")
			press(bs.Bot, chat, msgID, topicID, "tool", "AskUserQuestion|0:1")
			if server.Count("editMessageReplyMarkup") != count {
				t.Fatal("a late option callback changed frozen controls")
			}
		})
	}
}
