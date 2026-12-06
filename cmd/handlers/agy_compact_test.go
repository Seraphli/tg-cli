package handlers

import (
	"os"
	"reflect"
	"strings"
	"testing"

	"github.com/Seraphli/tg-cli/cmd/helpers"
	"github.com/Seraphli/tg-cli/cmd/stores"
	tele "gopkg.in/telebot.v3"
)

func TestAGYCompactTelegramRoutesKeepOriginalReceipt(t *testing.T) {
	for _, tc := range []struct {
		name, pendingTool string
		reply             bool
	}{
		{name: "reply to session notification", pendingTool: "AskUserQuestion", reply: true},
		{name: "group topic route", pendingTool: "Bash"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			const screen = "Choose a native action\r\n> 1. Continue\r\n  4. Cancel\r\n"
			e, keys := newAGYReceiptInput(t, screen, helpers.AGYUnknown)
			e.bs.PendingWait.Register(&stores.PendingWaitEntry{UUID: "waiting", TmuxTarget: e.pane, ToolName: tc.pendingTool})
			legacy := stores.ReactionEntry{ChatID: forumChat.ID, MsgID: 90}
			e.bs.ReactionTracker.RecordPending(nil, e.pane, legacy.ChatID, legacy.MsgID)
			const command = "/compact keep the decision"
			msg := topicRootMsg(91, command)
			msg.ReplyTo = nil
			if tc.reply {
				msg.ReplyTo = &tele.Message{ID: 81, Chat: forumChat, Text: topicRootNotifyText + "\n📟 " + e.pane}
			}
			e.bot.ProcessUpdate(tele.Update{Message: msg})

			if snap, ok := e.bs.PendingWait.GetSnapshot("waiting"); !ok || snap.Resolved {
				t.Fatal("compact resolved the waiting approval")
			}
			want := &stores.ReactionEntry{ChatID: forumChat.ID, MsgID: msg.ID}
			items := e.bs.InjectQueue.Flush(e.pane)
			if len(items) != 1 || items[0].Text != command || !reflect.DeepEqual(items[0].Receipt, want) {
				t.Fatalf("queued compact lost its arguments or receipt: %+v", items)
			}
			if entries := e.bs.ReactionTracker.TakeReactions(e.pane); !reflect.DeepEqual(entries, []stores.ReactionEntry{legacy}) {
				t.Fatalf("compact used the target-wide reaction tracker: %+v", entries)
			}
			acknowledgments := 0
			for _, call := range e.s.Calls() {
				if call.Method != "setMessageReaction" {
					continue
				}
				reactions, _ := call.Params["reaction"].([]interface{})
				if call.Params["chat_id"] != float64(forumChat.ID) || call.Params["message_id"] != float64(msg.ID) || len(reactions) != 1 || reactions[0].(map[string]interface{})["emoji"] != "✍" {
					t.Fatalf("unexpected queued command reaction: %+v", call.Params)
				}
				acknowledgments++
			}
			if acknowledgments != 1 {
				t.Fatalf("receipt acknowledgments = %d, want 1", acknowledgments)
			}
			if data, err := os.ReadFile(keys); err != nil || len(data) != 0 {
				t.Fatalf("queued command reached the native dialog: %q, err=%v", data, err)
			}
		})
	}
}

func TestAGYCompactTelegramReportsInjectionFailure(t *testing.T) {
	const screen = "You are currently not signed in.\r\nSelect login method:\r\n> Google OAuth\r\n"
	e, _ := newAGYReceiptInput(t, screen, helpers.AGYLogin)
	e.bot.ProcessUpdate(tele.Update{Message: topicRootMsg(91, "/compact")})
	if got := strings.Join(e.replies(), "\n"); !strings.Contains(got, "Injection failed: Sign in to Antigravity") {
		t.Fatalf("missing injection error: %q", got)
	}
}
