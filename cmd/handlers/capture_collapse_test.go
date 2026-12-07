package handlers

import (
	"fmt"
	"slices"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/Seraphli/tg-cli/cmd/helpers"
	"github.com/Seraphli/tg-cli/cmd/stores"
	"github.com/Seraphli/tg-cli/cmd/types"
	"github.com/Seraphli/tg-cli/internal/config"
	"github.com/Seraphli/tg-cli/internal/markdown"
	"github.com/Seraphli/tg-cli/internal/tgfake"
	tele "gopkg.in/telebot.v3"
)

// TestCaptureCollapse sends a pane capture of 30 lines whose last rows are blank expanded the way /p sends it, taps Collapse and
// Expand, and then sends a capture the way the rewind does: it arrives collapsed (the last 12 lines, blank rows dropped, escaped).
func TestCaptureCollapse(t *testing.T) {
	setupTestConfig(t, config.AppConfig{})
	chat := &tele.Chat{ID: -1001234567890, Type: tele.ChatSuperGroup}
	allowChat(t, chat.ID)
	s := tgfake.New(t)
	s.On("sendRichMessage", func(map[string]interface{}) tgfake.Reply {
		return tgfake.Reply{Result: map[string]interface{}{"message_id": 9001}}
	})
	bot := s.Bot(t)
	bs := &types.BotState{Bot: bot, Pages: stores.NewPageCacheStore(), MessageQueue: stores.NewSessionEventStore(), SessionState: stores.NewSessionStateStore(t.TempDir()), CommandStats: stores.NewCommandStatsStore(t.TempDir())}
	Register(bs)
	lines := make([]string, 30)
	for i := range lines {
		lines[i] = fmt.Sprintf("line %02d", i+1)
	}
	lines[27] = "<b>build</b> & test tgcli-archive-id"
	content := strings.Join(lines, "\n") + "\n   \n\n  "
	collapsed := strings.ReplaceAll(strings.Join([]string{"📺 Pane Capture · last 12 lines",
		"line 19", "line 20", "line 21", "line 22", "line 23", "line 24", "line 25", "line 26", "line 27",
		"&lt;b&gt;build&lt;/b&gt; &amp; test tgcli-archive-id", "line 29", "line 30"}, "\n"), "\n", "<br>")
	// check compares the html (htmlOK, described by wantHTML) and the button texts of a recorded rich send or edit
	check := func(step string, c tgfake.Call, htmlOK func(string) bool, wantHTML string, wantButtons ...string) {
		t.Helper()
		rm, _ := c.Params["rich_message"].(map[string]interface{})
		html, _ := rm["html"].(string)
		var buttons []string
		markup, _ := c.Params["reply_markup"].(map[string]interface{})
		rows, _ := markup["inline_keyboard"].([]interface{})
		for _, row := range rows {
			for _, b := range row.([]interface{}) {
				buttons = append(buttons, b.(map[string]interface{})["text"].(string))
			}
		}
		if !htmlOK(html) || !slices.Equal(buttons, wantButtons) {
			t.Errorf("%s: html %q, buttons %q; want html %s, buttons %q", step, html, buttons, wantHTML, wantButtons)
		}
	}
	isCollapsed := func(html string) bool { return html == collapsed }
	sent, err := SendCaptureReply(bot, chat, 0, bs.Pages, content, false)
	if err != nil {
		t.Fatalf("SendCaptureReply (/p path): %v", err)
	}
	if page, ok := bs.Pages.Get(chat.ID, sent.ID); !ok || page.ChatID != chat.ID {
		t.Fatalf("capture was not stored under its recipient: %+v", page)
	}
	press(bot, chat, sent.ID, 0, "ce", "c")
	check("after Collapse", lastCall(t, s, "editMessageText"), isCollapsed, collapsed, "📖 Expand", "🗑 Delete")
	press(bot, chat, sent.ID, 0, "ce", "e")
	check("after Expand", lastCall(t, s, "editMessageText"), func(html string) bool {
		return strings.HasPrefix(html, "📺 Pane Capture<br>line 01<br>") &&
			strings.Contains(html, "tgcli-archive-id") && strings.Contains(html, "line 30")
	}, "the expanded capture (header, line 01 first, line 30 inside)", "📗 Collapse", "🗑 Delete")
	if _, err := SendCaptureReply(bot, chat, 0, bs.Pages, content, true); err != nil {
		t.Fatalf("SendCaptureReply (rewind path): %v", err)
	}
	check("rewind capture", lastCall(t, s, "sendRichMessage"), isCollapsed, collapsed, "📖 Expand", "🗑 Delete")
}

func TestCapturePagesRespectConfiguredBudget(t *testing.T) {
	const tail = "末尾输入 <&> 完整"
	content := strings.Repeat("捕获内容 "+strings.Repeat("中文<&>", 14)+"\n\n", 30) + strings.Repeat("─", 40) + "\n" + tail
	for _, limit := range []int{300, 600} {
		t.Run(fmt.Sprint(limit), func(t *testing.T) {
			setupTestConfig(t, config.AppConfig{RichMaxRunes: limit})
			server := tgfake.New(t)
			const msgID, topic = 123, 44
			server.On("sendRichMessage", func(map[string]interface{}) tgfake.Reply {
				return tgfake.Reply{Result: map[string]interface{}{"message_id": msgID}}
			})
			bs := &types.BotState{Bot: server.Bot(t), Pages: stores.NewPageCacheStore(), MessageQueue: stores.NewSessionEventStore()}
			RegisterCallbackHandlers(bs)
			chat := &tele.Chat{ID: -1001234}
			if _, err := SendCaptureReply(bs.Bot, chat, topic, bs.Pages, content, false); err != nil {
				t.Fatal(err)
			}
			initial, _ := bs.Pages.Get(chat.ID, msgID)
			if initial == nil || len(initial.Chunks) < 2 || initial.CurrentPage != len(initial.Chunks) ||
				initial.Source.Raw != content || strings.Join(initial.Chunks, "") != content {
				t.Fatal("capture was not split into ordered raw ranges starting at the last page")
			}
			payload := func(call tgfake.Call) string {
				t.Helper()
				rm := call.Params["rich_message"].(map[string]interface{})
				html := rm["html"].(string)
				if len(html) > 32000 || utf8.RuneCountInString(html) > limit {
					t.Fatalf("%s exceeds budget %d: %q", call.Method, limit, html)
				}
				return html
			}
			tailHTML := markdown.EscapeHTML(tail)
			send := lastCall(t, server, "sendRichMessage")
			if !strings.HasSuffix(payload(send), tailHTML) || fmt.Sprint(send.Params["message_thread_id"]) != fmt.Sprint(topic) {
				t.Fatal("initial capture did not deliver the original tail to its topic")
			}
			for i, raw := range initial.Chunks {
				press(bs.Bot, chat, msgID, topic, "p", fmt.Sprint(i+1))
				edit := lastCall(t, server, "editMessageText")
				if got, want := payload(edit), helpers.FinalizeRichHTML(CaptureHeader+markdown.EscapeHTML(raw)); got != want {
					t.Fatalf("page %d body differs: got %q, want %q", i+1, got, want)
				}
			}
			press(bs.Bot, chat, msgID, topic, "p", "1")
			press(bs.Bot, chat, msgID, topic, "ce", "c")
			collapsed, _ := bs.Pages.Get(chat.ID, msgID)
			if got := payload(lastCall(t, server, "editMessageText")); !strings.HasSuffix(got, tailHTML) ||
				!collapsed.Collapsed || collapsed.CurrentPage != 1 {
				t.Fatalf("collapsed preview lost the tail or selected page: %q", got)
			}
			press(bs.Bot, chat, msgID, topic, "ce", "e")
			expanded, _ := bs.Pages.Get(chat.ID, msgID)
			if got, want := payload(lastCall(t, server, "editMessageText")),
				helpers.FinalizeRichHTML(CaptureHeader+markdown.EscapeHTML(initial.Chunks[0])); got != want ||
				expanded.Collapsed || expanded.CurrentPage != 1 || !collapsed.Collapsed {
				t.Fatalf("expand did not restore page 1: %q", got)
			}
		})
	}
}

func TestCaptureInitialG2RepagesLastRange(t *testing.T) {
	setupTestConfig(t, config.AppConfig{})
	server := tgfake.New(t)
	server.On("sendRichMessage", func(map[string]interface{}) tgfake.Reply {
		return tgfake.Reply{Err: "Bad Request: can't parse rich message"}
	})
	chat := &tele.Chat{ID: -1001234}
	server.On("sendMessage", func(map[string]interface{}) tgfake.Reply {
		return tgfake.Reply{Result: map[string]interface{}{"message_id": 732, "chat": chat}}
	})
	pages := stores.NewPageCacheStore()
	content := "first\n" + strings.Repeat("甲<&>乙", 1000) + "\n原始末行"
	sent, err := SendCaptureReply(server.Bot(t), chat, 12, pages, content, false)
	if err != nil {
		t.Fatal(err)
	}
	entry, _ := pages.Get(chat.ID, sent.ID)
	if entry == nil || entry.Rich || entry.RawMode || len(entry.Chunks) < 2 ||
		entry.CurrentPage != len(entry.Chunks) || strings.Join(entry.Chunks, "") != content {
		t.Fatal("initial G2 did not publish the legacy last page")
	}
	call := lastCall(t, server, "sendMessage")
	text := callText(call)
	if !strings.HasSuffix(text, "\n原始末行") || utf8.RuneCountInString(text) > 4096 ||
		call.Params["parse_mode"] != "HTML" || fmt.Sprint(call.Params["message_thread_id"]) != "12" ||
		server.Count("sendMessage") != 1 || server.Count("sendRichMessage") != 1 {
		t.Fatal("ordinary HTML fallback did not deliver the bounded tail and original topic")
	}
}
