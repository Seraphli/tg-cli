package api

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/Seraphli/tg-cli/cmd/handlers"
	"github.com/Seraphli/tg-cli/cmd/helpers"
	"github.com/Seraphli/tg-cli/cmd/stores"
	"github.com/Seraphli/tg-cli/cmd/types"
	"github.com/Seraphli/tg-cli/internal/config"
	"github.com/Seraphli/tg-cli/internal/tgfake"
	tele "gopkg.in/telebot.v3"
)

func setPaginationConfig(t *testing.T, rich, forward int) {
	t.Helper()
	old := config.ConfigDir
	config.ConfigDir = t.TempDir()
	t.Cleanup(func() { config.ConfigDir = old })
	if err := config.SaveAppConfig(config.AppConfig{RichMaxRunes: rich, PaginationMaxRunes: forward}); err != nil {
		t.Fatal(err)
	}
}

func pageRequest(mux *http.ServeMux, path string) *httptest.ResponseRecorder {
	w := httptest.NewRecorder()
	mux.ServeHTTP(w, httptest.NewRequest(http.MethodGet, path, nil))
	return w
}

func paginationPress(bs *types.BotState, chat *tele.Chat, msgID, topic int, unique, data string) {
	bs.Bot.ProcessUpdate(tele.Update{Callback: &tele.Callback{
		ID: "page-test", Sender: &tele.User{ID: 1}, Data: "\f" + unique + "|" + data,
		Message: &tele.Message{ID: msgID, Chat: chat, ThreadID: topic},
	}})
}

func TestPageCallbackTransportsShareLiteralView(t *testing.T) {
	setPaginationConfig(t, 600, 500)
	const msgID, topic = 1234, 19
	for _, name := range []string{"capture", "forward"} {
		t.Run(name, func(t *testing.T) {
			server := tgfake.New(t)
			server.On("sendRichMessage", func(map[string]interface{}) tgfake.Reply {
				return tgfake.Reply{Result: map[string]interface{}{"message_id": msgID}}
			})
			bs := &types.BotState{Bot: server.Bot(t), Pages: stores.NewPageCacheStore(), MessageQueue: stores.NewSessionEventStore()}
			handlers.RegisterCallbackHandlers(bs)
			mux := http.NewServeMux()
			registerPagination(mux, bs)
			RegisterTestEndpoints(mux, bs)
			chat := &tele.Chat{ID: -100124}
			content := strings.Repeat("中文原文 <&>\n", 140)
			var err error
			if name == "capture" {
				_, err = handlers.SendCaptureReply(bs.Bot, chat, topic, bs.Pages, content, false)
			} else {
				err = helpers.SendPagedForward(bs.Bot, chat, "Forward <&>\n", content, bs.Pages, "", &tele.SendOptions{ThreadID: topic})
			}
			if err != nil {
				t.Fatal(err)
			}
			initial, _ := bs.Pages.Get(chat.ID, msgID)
			query := fmt.Sprintf("msg_id=%d&chat_id=%d", msgID, chat.ID)
			preview := pageRequest(mux, "/test/callback?"+query+"&unique=p&data=2")
			var display struct {
				Text    string   `json:"text"`
				Buttons []string `json:"buttons"`
			}
			if err := json.Unmarshal(preview.Body.Bytes(), &display); preview.Code != http.StatusOK || err != nil {
				t.Fatalf("preview failed: %d %s", preview.Code, preview.Body)
			}
			if current, _ := bs.Pages.Get(chat.ID, msgID); current != initial || server.Count("editMessageText") != 0 {
				t.Fatal("render preview changed the delivered state")
			}
			paginationPress(bs, chat, msgID, topic, "p", "2")
			if w := pageRequest(mux, "/callback?"+query+"&page=2"); w.Code != http.StatusOK {
				t.Fatalf("HTTP edit failed: %d %s", w.Code, w.Body)
			}
			var edits []map[string]interface{}
			for _, call := range server.Calls() {
				if call.Method == "editMessageText" {
					edits = append(edits, call.Params)
				}
			}
			if len(edits) != 2 || !reflect.DeepEqual(edits[0], edits[1]) {
				t.Fatal("Telegram and HTTP requested different edits")
			}
			wantPre := name == "forward"
			rm := edits[0]["rich_message"].(map[string]interface{})
			if rm["html"] != helpers.FinalizeRichHTML(display.Text) || strings.Contains(display.Text, "<pre>") != wantPre ||
				!strings.Contains(display.Text, "&lt;&amp;&gt;") || strings.Contains(display.Text, "&amp;lt;") ||
				!slices.Contains(display.Buttons, "ce") || !slices.Contains(display.Buttons, "p") ||
				fmt.Sprint(edits[0]["chat_id"]) != fmt.Sprint(chat.ID) || fmt.Sprint(edits[0]["message_id"]) != fmt.Sprint(msgID) {
				t.Fatal("literal page view lost the wrapper, body, keyboard, or message coordinates")
			}
		})
	}
}

func TestPageCallbackG2RepagesOnlyAfterAnOversizedPage(t *testing.T) {
	setPaginationConfig(t, 12000, 12000)
	server := tgfake.New(t)
	const msgID = 854
	server.On("sendRichMessage", func(map[string]interface{}) tgfake.Reply {
		return tgfake.Reply{Result: map[string]interface{}{"message_id": msgID}}
	})
	chat := &tele.Chat{ID: -1001234}
	var denyLegacy atomic.Bool
	server.On("editMessageText", func(p map[string]interface{}) tgfake.Reply {
		if p["rich_message"] != nil {
			return tgfake.Reply{Err: "Bad Request: can't parse rich message"}
		}
		if denyLegacy.Load() {
			return tgfake.Reply{Err: "Bad Request: message can't be edited"}
		}
		return tgfake.Reply{Result: map[string]interface{}{"message_id": msgID, "chat": chat}}
	})
	bs := &types.BotState{Bot: server.Bot(t), Pages: stores.NewPageCacheStore(), MessageQueue: stores.NewSessionEventStore()}
	handlers.RegisterCallbackHandlers(bs)
	mux := http.NewServeMux()
	registerPagination(mux, bs)
	content := "原始开头\n\n" + strings.Repeat("甲<&>乙", 2500) + "\n\n原始末尾"
	if err := helpers.SendPagedForward(bs.Bot, chat, "Forward\n", content, bs.Pages, ""); err != nil {
		t.Fatal(err)
	}
	initial, _ := bs.Pages.Get(chat.ID, msgID)
	if initial == nil || len(initial.Chunks) < 3 || len(initial.Source.Ends) != len(initial.Chunks) ||
		utf8.RuneCountInString(helpers.CollapsiblePageHTML(initial, initial.Chunks[1])) <= 4096 {
		t.Fatal("fixture needs a short first page and an oversized interior page")
	}
	req := func(page int) *httptest.ResponseRecorder {
		return pageRequest(mux, fmt.Sprintf("/callback?msg_id=%d&chat_id=%d&page=%d", msgID, chat.ID, page))
	}
	paginationPress(bs, chat, msgID, 0, "p", "1")
	first, _ := bs.Pages.Get(chat.ID, msgID)
	if first.Rich || first.RawMode || first.CurrentPage != 1 || first.Source != initial.Source || !initial.Rich {
		t.Fatal("same-range G2 should publish its format and keep the original ranges")
	}
	denyLegacy.Store(true)
	if w := req(2); w.Code != http.StatusInternalServerError {
		t.Fatalf("rejected legacy edit returned %d %s", w.Code, w.Body)
	}
	if current, _ := bs.Pages.Get(chat.ID, msgID); current != first {
		t.Fatal("a failed re-paged edit replaced the last successful snapshot")
	}
	denyLegacy.Store(false)
	if w := req(2); w.Code != http.StatusOK {
		t.Fatalf("legacy re-pagination returned %d %s", w.Code, w.Body)
	}
	reflowed, _ := bs.Pages.Get(chat.ID, msgID)
	if reflowed.Rich || reflowed.CurrentPage != 2 || reflowed.Source == first.Source ||
		len(reflowed.Chunks) <= len(first.Chunks) || strings.Join(reflowed.Chunks, "") != content ||
		reflowed.Source.Ends[reflowed.CurrentPage-2] != first.Source.Ends[0] {
		t.Fatal("ordinary HTML pages no longer cover the original view location and full source")
	}
	denyLegacy.Store(true)
	paginationPress(bs, chat, msgID, 0, "ce", "c")
	if current, _ := bs.Pages.Get(chat.ID, msgID); current != reflowed || current.Collapsed {
		t.Fatal("failed collapse changed the delivered view")
	}
	denyLegacy.Store(false)
	for page := range reflowed.Chunks {
		if w := req(page + 1); w.Code != http.StatusOK {
			t.Fatalf("ordinary page %d returned %d %s", page+1, w.Code, w.Body)
		}
		calls := server.Calls()
		last := calls[len(calls)-1].Params
		text, _ := last["text"].(string)
		if last["parse_mode"] != "HTML" || utf8.RuneCountInString(text) > 4096 ||
			text != "Forward\n"+helpers.WrapRichPre(reflowed.Chunks[page]) ||
			fmt.Sprint(last["chat_id"]) != fmt.Sprint(chat.ID) || fmt.Sprint(last["message_id"]) != fmt.Sprint(msgID) {
			t.Fatalf("ordinary page %d used an invalid body, format, or message", page+1)
		}
	}
	calls := server.Calls()
	richEdits := 0
	for _, call := range calls {
		if call.Method == "editMessageText" && call.Params["rich_message"] != nil {
			richEdits++
		}
	}
	if richEdits != 1 {
		t.Fatalf("expected a single rich edit attempt before the actual legacy delivery, got %d", richEdits)
	}
	// A fresh rich view can encounter G2 on the oversized page before any format change.
	bs.Pages.Store(chat.ID, msgID, "", initial)
	start := len(calls)
	if w := req(2); w.Code != http.StatusOK {
		t.Fatalf("G2 on the oversized rich page returned %d %s", w.Code, w.Body)
	}
	calls = server.Calls()[start:]
	if len(calls) != 2 || calls[0].Params["rich_message"] == nil || calls[1].Params["parse_mode"] != "HTML" ||
		calls[1].Params["text"] != "Forward\n"+helpers.WrapRichPre(reflowed.Chunks[1]) {
		t.Fatal("oversized G2 attempted to deliver the original over-budget range")
	}
}

func TestPageCallbackPairedLegacyUsesMatchingBody(t *testing.T) {
	for _, event := range []string{"Cron", "SessionSend"} {
		t.Run(event, func(t *testing.T) {
			server := tgfake.New(t)
			bs := &types.BotState{Bot: server.Bot(t), Pages: stores.NewPageCacheStore(), MessageQueue: stores.NewSessionEventStore()}
			const chatID, msgID = -1001, 123
			bs.Pages.Store(chatID, msgID, "", &stores.PageEntry{
				Event: event, CurrentPage: 1,
				Chunks: []string{"rich one", "rich two"}, LegacyChunks: []string{"legacy one", "legacy two"},
				CronName: "snapshot cron", SendFrom: "snapshot sender", DeliveryStatus: "unconfirmed",
			})
			mux := http.NewServeMux()
			registerPagination(mux, bs)
			w := pageRequest(mux, "/callback?chat_id=-1001&msg_id=123&page=2")
			calls := server.Calls()
			if w.Code != http.StatusOK || len(calls) != 1 {
				t.Fatalf("paired page edit failed: %d %s", w.Code, w.Body)
			}
			p := calls[0].Params
			text := p["text"].(string)
			if p["parse_mode"] != "HTML" || !strings.Contains(text, "legacy two") ||
				strings.Contains(text, "<hr") || strings.Contains(text, "rich two") ||
				(event == "Cron" && !strings.Contains(text, "snapshot cron")) ||
				(event == "SessionSend" && (!strings.Contains(text, "snapshot sender") || !strings.Contains(text, "delivery unconfirmed"))) {
				t.Fatalf("paired legacy page lost its own formatting, metadata, or body: %q", text)
			}
		})
	}
}

func TestPageCallbackSharesQueueAcrossUnboundChatMessages(t *testing.T) {
	server := tgfake.New(t)
	bs := &types.BotState{Bot: server.Bot(t), Pages: stores.NewPageCacheStore(), MessageQueue: stores.NewSessionEventStore()}
	handlers.RegisterCallbackHandlers(bs)
	mux := http.NewServeMux()
	registerPagination(mux, bs)
	const chat, otherChat = -1001, -1002
	for _, coord := range []struct{ chat, msg int }{{chat, 42}, {chat, 43}, {otherChat, 42}} {
		bs.Pages.Store(int64(coord.chat), coord.msg, "", &stores.PageEntry{
			Chunks:      []string{"first", fmt.Sprintf("chat %d message %d", coord.chat, coord.msg)},
			CurrentPage: 1, RawMode: true,
		})
	}
	entered, release := make(chan struct{}), make(chan struct{})
	released := false
	defer func() {
		if !released {
			close(release)
		}
	}()
	key := fmt.Sprintf("page-chat:%d", chat)
	bs.MessageQueue.DispatchAsync(key, "test:block", func() error {
		close(entered)
		<-release
		return nil
	})
	<-entered
	done := make(chan *httptest.ResponseRecorder, 2)
	queue := func(msgID, depth int) {
		t.Helper()
		go func() {
			done <- pageRequest(mux, fmt.Sprintf("/callback?msg_id=%d&chat_id=%d&page=2", msgID, chat))
		}()
		deadline := time.Now().Add(time.Second)
		for bs.MessageQueue.QueueDepth(key) < depth && time.Now().Before(deadline) {
			time.Sleep(time.Millisecond)
		}
		if bs.MessageQueue.QueueDepth(key) != depth {
			t.Fatalf("message %d did not queue behind earlier edits in its chat", msgID)
		}
	}
	queue(42, 1)
	queue(43, 2)
	otherDone := make(chan struct{})
	go func() {
		paginationPress(bs, &tele.Chat{ID: otherChat}, 42, 0, "p", "2")
		close(otherDone)
	}()
	select {
	case <-otherDone:
	case <-time.After(time.Second):
		t.Fatal("another chat's callback was blocked by the original chat")
	}
	close(release)
	released = true
	for range 2 {
		if w := <-done; w.Code != http.StatusOK {
			t.Fatalf("queued edit failed: %d %s", w.Code, w.Body)
		}
	}
	var coords []string
	for _, call := range server.Calls() {
		if call.Method == "editMessageText" {
			coords = append(coords, fmt.Sprintf("%v/%v", call.Params["chat_id"], call.Params["message_id"]))
		}
	}
	if !slices.Equal(coords, []string{"-1002/42", "-1001/42", "-1001/43"}) {
		t.Fatalf("unexpected order or edit coordinates: %v", coords)
	}
}

func TestPermissionPagesHTTPFreezeAndLegacyFallback(t *testing.T) {
	server := tgfake.New(t)
	server.On("editMessageText", func(params map[string]interface{}) tgfake.Reply {
		if params["rich_message"] != nil {
			return tgfake.Reply{Err: "Bad Request: can't parse rich message"}
		}
		return tgfake.Reply{Result: map[string]interface{}{"message_id": 42, "chat": map[string]interface{}{"id": -1001}}}
	})
	bs := &types.BotState{
		Bot: server.Bot(t), Pages: stores.NewPageCacheStore(), MessageQueue: stores.NewSessionEventStore(),
		PendingWait: stores.NewPendingWaitStore(), PendingMsgStore: stores.NewPendingMsgStore(),
	}
	mux := http.NewServeMux()
	registerPagination(mux, bs)
	registerPermission(mux, bs)
	const msgID, chatID, sessionID = 42, -1001, "cc"
	markup := &tele.ReplyMarkup{}
	entry := &stores.PageEntry{
		Event: "PermissionRequest", SessionID: sessionID, ChatID: chatID, CurrentPage: 1, Rich: true,
		Chunks: []string{"<b>first</b>", "<code>&lt;第二页&gt;</code>"},
		PermRows: []tele.Row{
			markup.Row(markup.Data("Allow", "perm", "allow"), markup.Data("Deny", "perm", "deny")),
			markup.Row(markup.Data("Always Allow", "perm", "sAll")),
			markup.Row(markup.Data("❌ Cancel", "perm", "cancel")),
		},
	}
	bs.Pages.Store(chatID, msgID, sessionID, entry)
	suggestions := json.RawMessage(`[{"type":"toolAlwaysAllow","tool":"Bash"}]`)
	firstPage := entry.Chunks[0] + "\n\n📄 1/2"
	secondPage := entry.Chunks[1] + "\n\n📄 2/2"
	bs.PendingWait.Register(&stores.PendingWaitEntry{
		UUID: "cc", SessionID: sessionID, MsgID: msgID, ChatID: chatID, Rich: true,
		MsgText: firstPage, ToolName: "Bash", PermSuggestions: suggestions,
	})
	bs.PendingMsgStore.SetAndDrain("cc", msgID, chatID, firstPage, 0)

	request := func(path string) *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, httptest.NewRequest(http.MethodGet, path, nil))
		return w
	}
	if w := request("/callback?msg_id=42&page=2"); w.Code != http.StatusOK {
		t.Fatalf("page turn failed: %d %s", w.Code, w.Body)
	}
	if current, _ := bs.Pages.Get(chatID, msgID); current.Rich || current.CurrentPage != 2 || entry.CurrentPage != 1 {
		t.Fatal("successful page turn did not publish a new cache snapshot")
	}

	// Keep the freeze waiting in the FIFO while a page callback arrives.
	entered, release := make(chan struct{}), make(chan struct{})
	bs.MessageQueue.DispatchAsync(sessionID, "test:block", func() error {
		close(entered)
		<-release
		return nil
	})
	<-entered
	response := request("/permission/decide?msg_id=42&decision=sAll")
	replayed := make(chan *httptest.ResponseRecorder, 1)
	go func() { replayed <- request("/callback?msg_id=42&page=1") }()
	close(release)
	if w := <-replayed; w.Code != http.StatusOK {
		t.Fatalf("queued page turn failed: %d %s", w.Code, w.Body)
	}
	var wantPermissions any
	if err := json.Unmarshal(suggestions, &wantPermissions); err != nil {
		t.Fatalf("invalid CC suggestions fixture: %v", err)
	}
	type permissionDecision struct {
		Behavior           string `json:"behavior"`
		UpdatedPermissions any    `json:"updatedPermissions"`
	}
	var httpDecision permissionDecision
	if err := json.Unmarshal(response.Body.Bytes(), &httpDecision); err != nil {
		t.Fatalf("invalid HTTP permission response: %v (%d %s)", err, response.Code, response.Body)
	}
	if response.Code != http.StatusOK || httpDecision.Behavior != "allow" || !reflect.DeepEqual(httpDecision.UpdatedPermissions, wantPermissions) {
		t.Fatalf("unexpected HTTP permission response: %d %s", response.Code, response.Body)
	}
	terminal := bs.PendingWait.PeekTerminal("cc")
	if terminal == nil || terminal.Type != "answer" {
		t.Fatalf("CC hook output changed: %+v", terminal)
	}
	var hookOutput struct {
		HookSpecificOutput struct {
			HookEventName string             `json:"hookEventName"`
			Decision      permissionDecision `json:"decision"`
		} `json:"hookSpecificOutput"`
	}
	if err := json.Unmarshal(terminal.Output, &hookOutput); err != nil {
		t.Fatalf("invalid CC hook output: %v (%s)", err, terminal.Output)
	}
	hook := hookOutput.HookSpecificOutput
	if hook.HookEventName != "PermissionRequest" || hook.Decision.Behavior != "allow" || !reflect.DeepEqual(hook.Decision.UpdatedPermissions, wantPermissions) {
		t.Fatalf("unexpected CC hook output: %s", terminal.Output)
	}

	calls := server.Calls()
	if len(calls) != 4 {
		t.Fatalf("expected one rich attempt and three legacy edits, got %v", server.Methods())
	}
	rm, ok := calls[0].Params["rich_message"].(map[string]interface{})
	if !ok || rm["skip_entity_detection"] != true {
		t.Fatal("initial attempt lost rich edit options")
	}
	for i, want := range []struct {
		body   string
		labels []string
	}{
		{secondPage, []string{"Allow", "Deny", "Always Allow", "❌ Cancel", "◀️", "2/2"}},
		{secondPage, []string{"Allow", "Deny", "✅ Always Allow", "◀️", "2/2"}},
		{firstPage, []string{"Allow", "Deny", "✅ Always Allow", "1/2", "▶️"}},
	} {
		legacy := calls[i+1].Params
		if legacy["text"] != want.body || legacy["parse_mode"] != "HTML" {
			t.Fatalf("page %d edit lost legacy body: %v", i, legacy)
		}
		for _, params := range []map[string]interface{}{legacy} {
			if fmt.Sprint(params["message_id"]) != "42" || fmt.Sprint(params["chat_id"]) != "-1001" {
				t.Fatalf("page %d edited the wrong message: %+v", i, params)
			}
			raw, ok := params["reply_markup"].(string)
			if !ok {
				encoded, _ := json.Marshal(params["reply_markup"])
				raw = string(encoded)
			}
			var keyboard tele.ReplyMarkup
			if err := json.Unmarshal([]byte(raw), &keyboard); err != nil {
				t.Fatal(err)
			}
			var labels []string
			for _, row := range keyboard.InlineKeyboard {
				for _, button := range row {
					labels = append(labels, button.Text)
				}
			}
			if !slices.Equal(labels, want.labels) {
				t.Fatalf("page %d buttons = %v, want %v", i, labels, want.labels)
			}
		}
	}
	if current, _ := bs.Pages.Get(chatID, msgID); current.CurrentPage != 1 || entry.PermRows[2][0].Text != "❌ Cancel" {
		t.Fatal("replay did not retain frozen rows, or an earlier cache snapshot was mutated")
	}
}

func TestPaginationHTTPKeepsOrdinaryExtraRows(t *testing.T) {
	server := tgfake.New(t)
	bs := &types.BotState{Bot: server.Bot(t), Pages: stores.NewPageCacheStore(), MessageQueue: stores.NewSessionEventStore()}
	markup := &tele.ReplyMarkup{}
	bs.Pages.Store(123, 43, "ordinary", &stores.PageEntry{
		Event: "Usage", Chunks: []string{"first", "second"}, RawMode: true,
		PermRows: []tele.Row{markup.Row(markup.Data("Refresh", "usage", "refresh"))},
	})
	mux := http.NewServeMux()
	registerPagination(mux, bs)
	w := httptest.NewRecorder()
	mux.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/callback?msg_id=43&page=2", nil))
	calls := server.Calls()
	if w.Code != http.StatusOK || len(calls) != 1 {
		t.Fatalf("ordinary pagination failed: %d %s %v", w.Code, w.Body, server.Methods())
	}
	if p := calls[0].Params; p["text"] != "second\n\n📄 2/2" || !strings.Contains(fmt.Sprint(p["reply_markup"]), "Refresh") {
		t.Fatalf("ordinary page or extra buttons changed: %+v", p)
	}
}

func TestPaginationHTTPChatLookup(t *testing.T) {
	const firstChat, secondChat, msgID = -1001234567890, -1009876543210, 42
	for _, route := range []struct {
		name string
		path string
	}{
		{"callback", "/callback?page=2"},
		{"test_p", "/test/callback?unique=p&data=2"},
		{"test_ce", "/test/callback?unique=ce&data=c"},
		{"page_entry", "/test/page_entry?"},
	} {
		t.Run(route.name, func(t *testing.T) {
			server := tgfake.New(t)
			bs := &types.BotState{Bot: server.Bot(t), Pages: stores.NewPageCacheStore(), MessageQueue: stores.NewSessionEventStore()}
			mux := http.NewServeMux()
			registerPagination(mux, bs)
			RegisterTestEndpoints(mux, bs)
			first := stores.PageEntry{Header: "first header", Chunks: []string{"first page", "first tail"},
				PermRows: []tele.Row{}, CollapsedText: "first collapsed", CurrentPage: 1, RawMode: true}
			second := stores.PageEntry{Header: "second header", Chunks: []string{"second page", "second tail", "second last"},
				PermRows: []tele.Row{}, CollapsedText: "second collapsed", CurrentPage: 1, RawMode: true}
			bs.Pages.Store(firstChat, msgID, "first", &first)
			bs.Pages.Store(secondChat, msgID, "second", &second)
			request := func(msgID int, chatQuery string) *httptest.ResponseRecorder {
				w := httptest.NewRecorder()
				mux.ServeHTTP(w, httptest.NewRequest(http.MethodGet, fmt.Sprintf("%s&msg_id=%d%s", route.path, msgID, chatQuery), nil))
				return w
			}
			for _, rejection := range []struct {
				name  string
				msgID int
				query string
				code  int
			}{
				{"ambiguous", msgID, "", http.StatusConflict},
				{"wrong_chat", msgID, "&chat_id=456", http.StatusNotFound},
				{"missing_message", msgID + 1, "", http.StatusNotFound},
				{"empty_chat", msgID, "&chat_id=", http.StatusBadRequest},
				{"zero_chat", msgID, "&chat_id=0", http.StatusBadRequest},
				{"invalid_chat", msgID, "&chat_id=abc", http.StatusBadRequest},
				{"malformed_chat", msgID, "&chat_id=%ZZ", http.StatusBadRequest},
				{"overflow_chat", msgID, "&chat_id=9223372036854775808", http.StatusBadRequest},
			} {
				t.Run(rejection.name, func(t *testing.T) {
					w := request(rejection.msgID, rejection.query)
					if w.Code != rejection.code {
						t.Fatalf("response = %d %s, want %d", w.Code, w.Body, rejection.code)
					}
					if contentType := w.Header().Get("Content-Type"); !strings.HasPrefix(contentType, "text/plain") {
						t.Fatalf("error response content type = %q", contentType)
					}
					if w.Code == http.StatusConflict && !strings.Contains(w.Body.String(), "chat_id is required") {
						t.Fatalf("conflict response does not explain how to identify the chat: %s", w.Body)
					}
					if server.Count("editMessageText") != 0 {
						t.Fatalf("rejected callback edited Telegram: %v", server.Methods())
					}
					for _, chatID := range []int64{firstChat, secondChat} {
						entry, ok := bs.Pages.Get(chatID, msgID)
						if !ok || entry.Collapsed || entry.CurrentPage != 1 {
							t.Fatalf("rejected callback changed page state for chat %d: %+v", chatID, entry)
						}
					}
				})
			}
			checkSuccess := func(chatID int64, entry stores.PageEntry, chatQuery string) {
				t.Helper()
				before := server.Count("editMessageText")
				w := request(msgID, chatQuery)
				if w.Code != http.StatusOK {
					t.Fatalf("response = %d %s", w.Code, w.Body)
				}
				if route.name == "callback" {
					calls := server.Calls()
					if len(calls) != before+1 || calls[before].Method != "editMessageText" {
						t.Fatalf("expected one Telegram edit, got %v", server.Methods())
					}
					p := calls[before].Params
					wantText := entry.Header + entry.Chunks[1]
					if fmt.Sprint(p["chat_id"]) != fmt.Sprint(chatID) || fmt.Sprint(p["message_id"]) != fmt.Sprint(msgID) || p["text"] != wantText {
						t.Fatalf("wrong Telegram edit for chat %d: %+v", chatID, p)
					}
					return
				}
				var got struct {
					MsgID     int    `json:"msg_id"`
					Status    string `json:"status"`
					Unique    string `json:"unique"`
					Text      string `json:"text"`
					Page      int    `json:"page"`
					Total     int    `json:"total_pages"`
					Collapsed bool   `json:"collapsed"`
					Exists    bool   `json:"exists"`
					Header    string `json:"header"`
					Chunks    int    `json:"chunks"`
				}
				if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil || got.MsgID != msgID {
					t.Fatalf("invalid success response: %s (%v)", w.Body, err)
				}
				switch route.name {
				case "test_p":
					if got.Status != "ok" || got.Unique != "p" || got.Text != entry.Header+entry.Chunks[1] || got.Page != 2 || got.Total != len(entry.Chunks) {
						t.Fatalf("wrong pagination response: %s", w.Body)
					}
				case "test_ce":
					if got.Status != "ok" || got.Unique != "ce" || got.Text != entry.CollapsedText || !got.Collapsed {
						t.Fatalf("wrong collapse response: %s", w.Body)
					}
				case "page_entry":
					if !got.Exists || got.Header != entry.Header || got.Chunks != len(entry.Chunks) {
						t.Fatalf("wrong entry response: %s", w.Body)
					}
				}
				if server.Count("editMessageText") != before {
					t.Fatalf("test endpoint edited Telegram: %v", server.Methods())
				}
			}
			checkSuccess(firstChat, first, fmt.Sprintf("&chat_id=%d", firstChat))
			other, _ := bs.Pages.Get(secondChat, msgID)
			if other.Collapsed || other.CurrentPage != 1 {
				t.Fatalf("first chat's callback changed the second chat: %+v", other)
			}
			checkSuccess(secondChat, second, fmt.Sprintf("&chat_id=%d", secondChat))
			bs.Pages.CleanupSession("first")
			before := server.Count("editMessageText")
			if w := request(msgID, fmt.Sprintf("&chat_id=%d", firstChat)); w.Code != http.StatusNotFound || server.Count("editMessageText") != before {
				t.Fatalf("explicit missing chat fell back to the unique match: %d %s", w.Code, w.Body)
			}
			checkSuccess(secondChat, second, "")
		})
	}
}
