package api

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/Seraphli/tg-cli/cmd/stores"
	"github.com/Seraphli/tg-cli/cmd/types"
	"github.com/Seraphli/tg-cli/internal/tgfake"
	tele "gopkg.in/telebot.v3"
)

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
	if current, _ := bs.Pages.Get(chatID, msgID); current.CurrentPage != 2 || entry.CurrentPage != 1 {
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
	if len(calls) != 6 {
		t.Fatalf("expected 3 paired rich and fallback edits, got %v", server.Methods())
	}
	for i, want := range []struct {
		body   string
		labels []string
	}{
		{secondPage, []string{"Allow", "Deny", "Always Allow", "❌ Cancel", "◀️", "2/2"}},
		{secondPage, []string{"Allow", "Deny", "✅ Always Allow", "◀️", "2/2"}},
		{firstPage, []string{"Allow", "Deny", "✅ Always Allow", "1/2", "▶️"}},
	} {
		rich, legacy := calls[2*i].Params, calls[2*i+1].Params
		rm, ok := rich["rich_message"].(map[string]interface{})
		if !ok || rm["skip_entity_detection"] != true || legacy["text"] != want.body || legacy["parse_mode"] != "HTML" {
			t.Fatalf("page %d edits lost rich options or legacy body: %v / %v", i, rich, legacy)
		}
		for _, params := range []map[string]interface{}{rich, legacy} {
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
	bs := &types.BotState{Bot: server.Bot(t), Pages: stores.NewPageCacheStore()}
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
			bs := &types.BotState{Bot: server.Bot(t), Pages: stores.NewPageCacheStore()}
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
					wantText := fmt.Sprintf("%s\n\n📄 2/%d", entry.Chunks[1], len(entry.Chunks))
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
