package handlers

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/Seraphli/tg-cli/cmd/helpers"
	"github.com/Seraphli/tg-cli/cmd/stores"
	"github.com/Seraphli/tg-cli/cmd/types"
	"github.com/Seraphli/tg-cli/internal/config"
	"github.com/Seraphli/tg-cli/internal/notify"
	"github.com/Seraphli/tg-cli/internal/telegram"
	"github.com/Seraphli/tg-cli/internal/tgfake"
	"github.com/gotd/td/bin"
	"github.com/gotd/td/tg"
	"github.com/gotd/td/tgerr"
)

type handlerRPC func(bin.Encoder, bin.Decoder) error

func (f handlerRPC) Invoke(_ context.Context, in bin.Encoder, out bin.Decoder) error {
	return f(in, out)
}

func TestPermissionPageFallbackPreservesSourcePosition(t *testing.T) {
	server := tgfake.New(t)
	bs := &types.BotState{
		Bot: server.Bot(t), Pages: stores.NewPageCacheStore(), PendingWait: stores.NewPendingWaitStore(),
		PendingMsgStore: stores.NewPendingMsgStore(), MessageQueue: stores.NewSessionEventStore(),
	}
	RegisterCallbackHandlers(bs)
	const msgID, chatID, topicID, sessionID = 17, -101, 12, "permission-fallback"
	var raw strings.Builder
	for i := 1; i <= 36; i++ {
		fmt.Fprintf(&raw, "Line %02d %s\n\n", i, strings.Repeat("审批&lt;&amp;", 80))
	}
	entry := &stores.PageEntry{
		Event: "PermissionRequest", TopicID: topicID, CurrentPage: 1, Rich: true,
		Source:   &stores.PageSource{Raw: raw.String()},
		PermRows: []tg.KeyboardInlineButtonRow{helpers.Row(helpers.Button("Allow", "perm", "allow"), helpers.Button("Deny", "perm", "deny"))},
	}
	if err := helpers.BuildPermissionPages(entry, helpers.PageRich, 18000); err != nil {
		t.Fatal(err)
	}
	bs.Pages.Store(chatID, msgID, sessionID, entry)
	before, _ := bs.Pages.Get(chatID, msgID)
	requested := 2
	start := before.Source.Ends[requested-2]
	want := raw.String()[start : start+len("Line 01")]
	first, _ := helpers.PermissionPageView(before)
	bs.PendingWait.Register(&stores.PendingWaitEntry{
		UUID: sessionID, SessionID: sessionID, ChatID: chatID, TopicID: topicID, MsgID: msgID,
		Rich: true, ToolName: "Bash", MsgText: first,
	})
	bs.PendingMsgStore.SetAndDrain(sessionID, msgID, chatID, first, topicID)
	accept := false
	server.On("editMessageText", func(params map[string]interface{}) tgfake.Reply {
		if params["rich_message"] != nil {
			return tgfake.Reply{Err: "RICH_MESSAGE_INVALID"}
		}
		if !accept {
			return tgfake.Reply{Err: "MESSAGE_ID_INVALID"}
		}
		return tgfake.Sent(int(msgID))
	})
	if err := helpers.NavigatePermissionPage(bs, msgID, before, requested); err == nil {
		t.Fatal("a rejected fallback edit reported success")
	}
	if current, _ := bs.Pages.Get(chatID, msgID); current != before {
		t.Fatal("a rejected fallback edit changed the cache")
	}
	accept = true
	chat := int64(chatID)
	press(bs, chat, msgID, topicID, "p", "2")
	after, _ := bs.Pages.Get(chatID, msgID)
	legacy := lastCall(t, server, "editMessageText")
	if after.Rich || after.CurrentPage <= requested || !strings.Contains(callText(legacy), want) ||
		strings.Join(after.Chunks, "") != raw.String() {
		t.Fatalf("fallback lost the original selected position or source (page %d, want %q)", after.CurrentPage, want)
	}
	press(bs, chat, msgID, topicID, "perm", "deny")
	if err := bs.MessageQueue.Dispatch(sessionID, "test:drain", func() error { return nil }); err != nil {
		t.Fatal(err)
	}
	frozen := lastCall(t, server, "editMessageText")
	terminal := bs.PendingWait.PeekTerminal(sessionID)
	if terminal == nil || terminal.Type != "answer" || !strings.Contains(string(terminal.Output), `"behavior":"deny"`) ||
		callText(frozen) != callText(legacy) || !strings.Contains(fmt.Sprint(frozen.Params["reply_markup"]), "✅ Deny") {
		t.Fatal("the original request was not denied on the accepted legacy page")
	}
	count := server.Count("editMessageText")
	press(bs, chat, msgID, topicID, "perm", "allow")
	if server.Count("editMessageText") != count {
		t.Fatal("late approval edited an already completed request")
	}
}

func TestPermissionPagesTelegramNavigateCancelAndReplay(t *testing.T) {
	server := tgfake.New(t)
	bs := &types.BotState{
		Bot: server.Bot(t), Pages: stores.NewPageCacheStore(), PendingWait: stores.NewPendingWaitStore(),
		PendingMsgStore: stores.NewPendingMsgStore(), MessageQueue: stores.NewSessionEventStore(),
	}
	h := RegisterCallbackHandlers(bs)
	var edits []*tg.MessagesEditMessageRequest
	var reject bool
	var sent *tg.MessagesSendMessageRequest
	bs.Bot.Client = tg.NewClient(handlerRPC(func(in bin.Encoder, out bin.Decoder) error {
		switch q := in.(type) {
		case *tg.MessagesSendMessageRequest:
			sent = q
			out.(*tg.UpdatesBox).Updates = &tg.UpdateShortSentMessage{ID: 17}
		case *tg.MessagesSetBotCallbackAnswerRequest:
			out.(*tg.BoolBox).Bool = &tg.BoolTrue{}
		case *tg.MessagesEditMessageRequest:
			if reject && q.RichMessage != nil {
				return tgerr.New(400, "MESSAGE_TOO_LONG")
			}
			edits = append(edits, q)
			out.(*tg.UpdatesBox).Updates = &tg.Updates{}
		default:
			return telegram.ErrRejected
		}
		return nil
	}))
	const msgID, chatID, topicID, sessionID = 17, -101, 12, "cc-session"
	entry, e := helpers.BuildNotificationPages(notify.NotificationData{Event: "ToolUse", Project: "project", TmuxTarget: "%1", Body: strings.Repeat("one line\n", 200)}, helpers.PageRich, 800)
	if e != nil {
		t.Fatal(e)
	}
	entry.TopicID = topicID
	if mid, delivery, e := helpers.SendNotificationPage(bs.Bot, chatID, entry); e != nil || mid != msgID || delivery.Legacy || !strings.Contains(delivery.HTML, "<details>") || sent.ReplyTo.(*tg.InputReplyToMessage).ReplyToMsgID != topicID || !hasCallback(&tg.Message{ReplyMarkup: sent.ReplyMarkup}, []byte("\fp|2")) {
		t.Fatal("missing rich page, topic or navigation")
	}
	const uuid = "permission-page"
	const otherChatID, otherTopicID, otherSessionID, otherUUID = -102, 19, "other-session", "other-permission"
	const first, last = "<b>first</b>", "<pre>actual &lt;page&gt; 🌿</pre>"
	const otherFirst, otherLast = "<b>other first</b>", "<pre>other last</pre>"
	register := func(chat int64, topic int, session, uuid, first, last string) {

		bs.Pages.Store(chat, msgID, session, &stores.PageEntry{
			Event: "PermissionRequest", TopicID: topic,
			Chunks: []string{first, last}, CurrentPage: 1, Rich: true,
			PermRows: []tg.KeyboardInlineButtonRow{helpers.Row(helpers.Button("❌ Cancel", "perm", "cancel"), helpers.Button("Allow", "perm", "allow"))},
		})
		firstPage := first + "\n\n📄 1/2"
		bs.PendingWait.Register(&stores.PendingWaitEntry{
			UUID: uuid, SessionID: session, ChatID: chat, TopicID: topic, MsgID: msgID,
			ToolName: "Bash", MsgText: firstPage, Rich: true,
		})
		bs.PendingMsgStore.SetAndDrain(uuid, msgID, chat, firstPage, topic)
	}
	register(chatID, topicID, sessionID, uuid, first, last)
	register(otherChatID, otherTopicID, otherSessionID, otherUUID, otherFirst, otherLast)
	click := func(data string, chat int64, topic int) {
		m := telegram.MessageAt(chat, msgID)
		m.ReplyTo = &tg.MessageReplyHeader{ForumTopic: true, ReplyToMsgID: topic}
		if current, ok := bs.Pages.Get(chat, msgID); ok {
			_, kb := helpers.PermissionPageView(current)
			m.ReplyMarkup = kb
		} else {
			m.ReplyMarkup = sent.ReplyMarkup
		}
		if err := h.DispatchCallback(t.Context(), bs.Bot, &tg.UpdateBotCallbackQuery{Peer: m.PeerID, MsgID: msgID, Data: []byte(data), UserID: 1, QueryID: 11}, m); err != nil {
			t.Fatal(err)
		}
	}
	click("\fp|2", otherChatID-1, topicID)
	click("\fp|2", otherChatID, topicID)
	click("\fp|2", chatID, topicID+1)
	if len(edits) != 0 {
		t.Fatalf("foreign page callback edited message: %v", server.Methods())
	}
	click("\fp|2", chatID, topicID)
	click("\fp|2", otherChatID, otherTopicID)
	click("\fperm|cancel", chatID, topicID)
	if err := bs.MessageQueue.Dispatch(sessionID, "test:freeze-drain", func() error { return nil }); err != nil {
		t.Fatal(err)
	}
	for chat, want := range map[int64]string{chatID: "❌ Cancelled", otherChatID: "❌ Cancel"} {
		page, ok := bs.Pages.Get(chat, msgID)
		if !ok || page.CurrentPage != 2 || page.PermRows[0].Buttons[0].Text != want {
			t.Fatalf("chat %d page after first cancellation: %+v", chat, page)
		}
	}
	click("\fp|1", otherChatID, otherTopicID)
	click("\fp|1", chatID, topicID)
	click("\fperm|allow", otherChatID, otherTopicID)
	if err := bs.MessageQueue.Dispatch(otherSessionID, "test:freeze-drain", func() error { return nil }); err != nil {
		t.Fatal(err)
	}
	if terminal := bs.PendingWait.PeekTerminal(otherUUID); terminal == nil || terminal.Type != "answer" {
		t.Fatalf("other approval terminal state = %+v, want answer", terminal)
	}
	click("\fperm|cancel", chatID, topicID)
	click("\fperm|noop", chatID, topicID)
	if terminal := bs.PendingWait.PeekTerminal(uuid); terminal == nil || terminal.Type != "cancel" {
		t.Fatalf("terminal state = %+v, want cancel", terminal)
	}

	want := []struct {
		chat    int64
		body    string
		buttons []string
	}{
		{chatID, last, []string{"❌ Cancel", "Allow", "◀️", "2/2"}},
		{otherChatID, otherLast, []string{"❌ Cancel", "Allow", "◀️", "2/2"}},
		{chatID, last, []string{"❌ Cancelled", "◀️", "2/2"}},
		{otherChatID, otherFirst, []string{"❌ Cancel", "Allow", "1/2", "▶️"}},
		{chatID, first, []string{"❌ Cancelled", "1/2", "▶️"}},
		{otherChatID, otherFirst, []string{"✅ Allow", "Deny", "1/2", "▶️"}},
	}
	if len(edits) != len(want) {
		t.Fatalf("expected %d edits, got %d: %v", len(want), len(edits), server.Methods())
	}
	for i, call := range edits {
		v, ok := call.RichMessage.(*tg.InputRichMessageHTML)
		var labels []string
		for _, row := range call.ReplyMarkup.(*tg.ReplyInlineMarkup).Rows {
			for _, button := range row.Buttons {
				labels = append(labels, button.Text)
			}
		}
		if !ok || !v.Noautolink || call.ID != msgID || call.Peer.(*tg.InputPeerChat).ChatID != -want[i].chat || !strings.Contains(v.HTML, want[i].body) || !slices.Equal(labels, want[i].buttons) {
			t.Fatalf("incorrect edit %d", i)
		}
	}
	reject = true
	m := telegram.MessageAt(chatID, msgID)
	kb := helpers.Keyboard(helpers.Row(helpers.Button("done", "tool", "AskUserQuestion|noop")))
	if err := helpers.RetryFreezeEditRich(bs.Bot, m, last, kb); err != nil {
		t.Fatal(err)
	}
	edit := edits[len(edits)-1]
	if edit.RichMessage != nil || !strings.Contains(edit.Message, "actual <page>") || len(edit.Entities) == 0 || !hasCallback(&tg.Message{ReplyMarkup: edit.ReplyMarkup}, []byte("\ftool|AskUserQuestion|noop")) {
		t.Fatal("fallback lost body, entities or callback data")
	}
}

func TestPageCallbacksIsolateOrdinaryMessagesAndApproval(t *testing.T) {
	server := tgfake.New(t)
	bs := &types.BotState{Bot: server.Bot(t), Pages: stores.NewPageCacheStore(), MessageQueue: stores.NewSessionEventStore()}
	RegisterCallbackHandlers(bs)
	const msgID, approvalChat, approvalTopic = 17, -100101, 12
	bs.Pages.Store(approvalChat, msgID, "approval", &stores.PageEntry{
		Event: "PermissionRequest", TopicID: approvalTopic, CurrentPage: 1,
		Chunks:   []string{"approval first", "approval last"},
		PermRows: []tg.KeyboardInlineButtonRow{helpers.Row(helpers.Button("❌ Cancel", "perm", "cancel"))},
	})
	for _, tc := range []struct {
		name, event, header, collapsed string
		chat                           int64
	}{
		{name: "notification", event: "SessionSend", chat: -100102},
		{name: "capture", header: CaptureHeader, collapsed: "capture tail", chat: -100103},
		{name: "forward", header: "forward header\n", collapsed: "forward header", chat: -100104},
	} {
		t.Run(tc.name, func(t *testing.T) {
			chat := int64(tc.chat)
			last := tc.name + " last"
			bs.Pages.Store(chat, msgID, "", &stores.PageEntry{
				Event: tc.event, Header: tc.header, CollapsedText: tc.collapsed,
				Chunks: []string{tc.name + " first", last}, CurrentPage: 1, RawMode: true,
			})
			checkEdit := func(unique, data, body string) {
				t.Helper()
				count := server.Count("editMessageText")
				press(bs, chat, msgID, 0, unique, data)
				call := lastCall(t, server, "editMessageText")
				if server.Count("editMessageText") != count+1 ||
					fmt.Sprint(call.Params["chat_id"]) != fmt.Sprint(chat) ||
					fmt.Sprint(call.Params["message_id"]) != fmt.Sprint(msgID) ||
					!strings.Contains(callText(call), body) {
					t.Fatalf("%s/%s did not edit chat %d with %q: %+v", unique, data, chat, body, call)
				}
			}
			checkEdit("p", "2", last)
			if tc.header != "" {
				checkEdit("ce", "c", tc.collapsed)
				page, _ := bs.Pages.Get(chat, msgID)
				if page.CurrentPage != 2 || !page.Collapsed {
					t.Fatalf("collapse lost the current page: %+v", page)
				}
				checkEdit("ce", "e", last)
				expanded, _ := bs.Pages.Get(chat, msgID)
				if expanded.CurrentPage != 2 || expanded.Collapsed || !page.Collapsed {
					t.Fatalf("expand did not publish its own snapshot: %+v", expanded)
				}
			}
		})
	}
	count := server.Count("editMessageText")
	press(bs, int64(-100105), msgID, 0, "p", "2")
	press(bs, int64(-100105), msgID, 0, "ce", "c")
	press(bs, int64(approvalChat), msgID, approvalTopic+1, "p", "2")
	press(bs, int64(approvalChat), msgID, approvalTopic, "ce", "c")
	for _, msg := range []*tg.Message{nil, {ID: msgID}} {
		for _, data := range []string{"\fp|2", "\fce|c"} {
			click(bs, msg, data)
			if got := callText(lastCall(t, server, "answerCallbackQuery")); !strings.Contains(strings.ToLower(got), "expired") {
				t.Errorf("inaccessible message response for %q = %q", data, got)
			}
		}
	}
	approval, _ := bs.Pages.Get(approvalChat, msgID)
	if server.Count("editMessageText") != count || approval.CurrentPage != 1 || approval.Collapsed {
		t.Fatalf("foreign callbacks changed the approval or issued an edit: %+v, %v", approval, server.Methods())
	}
}

func TestPermissionCallbackRoutesByCoordinatesAndBackend(t *testing.T) {
	setupTestConfig(t, config.AppConfig{})
	allowChat(t, -101)
	server := tgfake.New(t)
	bs := &types.BotState{
		Bot: server.Bot(t), PendingWait: stores.NewPendingWaitStore(),
		PendingMsgStore: stores.NewPendingMsgStore(), MessageQueue: stores.NewSessionEventStore(),
	}
	RegisterCallbackHandlers(bs)
	bs.PendingWait.Register(&stores.PendingWaitEntry{
		UUID: "agy", Backend: "agy", MsgID: 14, ChatID: -101, TopicID: 12, TmuxTarget: "%91",
		ToolName: "Bash", Payload: json.RawMessage(`{"invalid":"native payload"}`),
	})
	bs.PendingWait.Register(&stores.PendingWaitEntry{
		UUID: "cc", MsgID: 14, ChatID: -102, TopicID: 12, ToolName: "Bash",
	})
	bs.PendingWait.Register(&stores.PendingWaitEntry{
		UUID: "unpaired", Backend: "agy", MsgID: 14, ChatID: -103, TopicID: 12, ToolName: "Bash",
	})

	for _, tc := range []struct {
		chat       int64
		topic      int
		wire, want string
	}{
		{-101, 13, "\fperm|cancel", "Expired"},
		{-101, 12, "\fagy_perm|agy|allow", "Expired"},
		{-101, 12, "\fperm|sAll", "invalid Antigravity approval decision"},
		{-103, 12, "\fperm|cancel", "Not paired"},
		{-102, 12, "\fperm|allow", "✅ allow"},
		{-101, 12, "\fperm|allow", "Expired"},
		{-101, 12, "\fperm|allow", "Expired"},
		{-101, 12, "\fperm|deny", "Expired"},
		{-101, 12, "\fperm|cancel", "Expired"},
		{-101, 12, "\fperm|noop", "Expired"},
	} {
		click(bs, tgfake.Text(tc.chat, 14, tc.topic, ""), tc.wire)
		calls := server.Calls()
		if len(calls) == 0 || calls[len(calls)-1].Method != "answerCallbackQuery" || calls[len(calls)-1].Params["text"] != tc.want {
			t.Fatalf("callback %q for chat %d topic %d, calls=%+v, want %q", tc.wire, tc.chat, tc.topic, calls, tc.want)
		}
	}

	if cc := bs.PendingWait.PeekTerminal("cc"); cc == nil || cc.Type != "answer" {
		t.Fatal("shared callback failed to resolve the matching CC card")
	}
	if agy := bs.PendingWait.PeekTerminal("agy"); agy == nil || agy.Type != "cancel" || len(agy.Output) != 0 {
		t.Fatal("invalid AGY identity fell through to the CC decision path")
	}
	if unpaired := bs.PendingWait.PeekTerminal("unpaired"); unpaired != nil {
		t.Fatal("unpaired callback changed a pending approval")
	}
	if server.Count("answerCallbackQuery") != 10 || server.Count("editMessageText") != 0 {
		t.Fatalf("replayed callbacks changed Telegram state: %v", server.Methods())
	}
}
