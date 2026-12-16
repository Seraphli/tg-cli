package helpers

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Seraphli/tg-cli/internal/archive"
	"github.com/Seraphli/tg-cli/internal/logger"
	"github.com/Seraphli/tg-cli/internal/markdown"
	"github.com/Seraphli/tg-cli/internal/telegram"
	"github.com/Seraphli/tg-cli/internal/tgfake"
	"github.com/gotd/td/tg"
	"github.com/gotd/td/tgerr"
)

func TestRichTransportFinalLimits(t *testing.T) {
	const tail = "TAIL"
	bytesHTML := func(n int) string {
		padding := n - len("<p>"+tail+"</p>")
		return "<p>" + strings.Repeat("字", padding/3) + strings.Repeat(".", padding%3) + tail + "</p>"
	}
	blocksHTML := func(n int) string {
		// The details contains one implicit paragraph. The final bare tail is another.
		return "<details><summary>Title</summary>hidden<br>lines</details>" +
			strings.Repeat("<hr>", n-4) + "<tg-math-block>a</tg-math-block>" + tail
	}
	for _, edit := range []bool{false, true} {
		for _, tc := range []struct {
			name, html, overflow string
		}{
			{name: "32000 bytes", html: bytesHTML(32000)},
			{name: "32001 bytes", html: bytesHTML(32001), overflow: "32001 UTF-8 bytes"},
			{name: "500 blocks", html: blocksHTML(500)},
			{name: "501 blocks", html: blocksHTML(501), overflow: "501 blocks"},
			{name: "newlines", html: strings.Repeat("x\n", 6400) + tail, overflow: "UTF-8 bytes"},
			{name: "escaping", html: markdown.EscapeHTML(strings.Repeat("&", 6400) + tail), overflow: "UTF-8 bytes"},
			{name: "rune hard ceiling", html: strings.Repeat("x", 32769) + tail, overflow: "UTF-8 bytes"},
		} {
			t.Run(fmt.Sprintf("edit=%t/%s", edit, tc.name), func(t *testing.T) {
				srv := tgfake.New(t)
				bot := srv.Bot(t)
				delivery := RichDelivery{Legacy: true, HTML: "stale"}
				opts := RichSendOpts{Delivery: &delivery}
				chat := int64(1)
				var err error
				wantMethod := "sendRichMessage"
				if edit {
					wantMethod = "editMessageText"
					err = RetryEditRich(bot, telegram.MessageAt(chat, 21), tc.html, opts)
				} else {
					_, err = RetrySendRich(bot, chat, tc.html, opts)
				}
				if tc.overflow != "" {
					if !errors.Is(err, ErrRichPageLimit) || !strings.Contains(err.Error(), tc.overflow) || len(srv.Calls()) != 0 || delivery != (RichDelivery{}) {
						t.Fatalf("local rejection: err=%v, requests=%d, delivery=%v", err, len(srv.Calls()), delivery)
					}
					return
				}
				if err != nil || len(srv.Calls()) != 1 {
					t.Fatalf("accepted request: err=%v, requests=%d", err, len(srv.Calls()))
				}
				req := srv.Calls()[0]
				if req.Method != wantMethod || req.Params["rich_message"] == nil || req.Params["rich_message"].(map[string]any)["html"].(string) != tc.html || !strings.Contains(req.Params["rich_message"].(map[string]any)["html"].(string), tail) ||
					delivery != (RichDelivery{HTML: tc.html}) {
					t.Fatalf("accepted rich request or delivery differs from the finalized fixture")
				}
			})
		}
	}
}

func TestRichTransportLegacyFallbackLimit(t *testing.T) {
	for _, edit := range []bool{false, true} {
		for _, runes := range []int{4096, 4097} {
			t.Run(fmt.Sprintf("edit=%t/runes=%d", edit, runes), func(t *testing.T) {
				legacy := "<b>" + strings.Repeat("字", runes-len("<b>TAIL</b>")) + "TAIL</b>"
				srv := tgfake.New(t)
				for _, method := range []string{"sendRichMessage", "editMessageText"} {
					srv.On(method, func(p map[string]any) tgfake.Reply {
						if rich, _ := p["rich_message"].(map[string]any); rich != nil {
							return tgfake.Reply{Err: "MESSAGE_TOO_LONG"}
						}
						return tgfake.Updated()
					})
				}
				bot := srv.Bot(t)
				chat := int64(1)
				delivery := RichDelivery{Legacy: true, HTML: "stale"}
				opts := RichSendOpts{LegacyHTML: legacy, Delivery: &delivery}
				method := "sendMessage"
				var err error
				if edit {
					method = "editMessageText"
					err = RetryEditRich(bot, telegram.MessageAt(chat, 21), "<p>rich</p>", opts)
				} else {
					_, err = RetrySendRich(bot, chat, "<p>rich</p>", opts)
				}
				if runes > 4096 {
					if !errors.Is(err, ErrLegacyPageLimit) || len(srv.Calls()) != 1 || delivery != (RichDelivery{}) {
						t.Fatalf("fallback rejection: err=%v, requests=%d, delivery=%v", err, len(srv.Calls()), delivery)
					}
					return
				}
				if err != nil || len(srv.Calls()) != 2 || delivery != (RichDelivery{Legacy: true, HTML: legacy}) {
					t.Fatalf("fallback result: err=%v, requests=%d, legacy=%v", err, len(srv.Calls()), delivery.Legacy)
				}
				req := srv.Calls()[1]
				if req.Method != method || req.Params["rich_message"] != nil || !tgfake.MatchesHTML(req.Params, legacy) {
					t.Fatalf("fallback request differs from the legacy fixture")
				}
			})
		}
	}
}

func TestRichTransportArchiveAndFinalizedEdit(t *testing.T) {
	path := filepath.Join(t.TempDir(), "messages.db")
	a, err := archive.New(path)
	if err != nil {
		t.Fatal(err)
	}
	previous := Archive
	Archive = a
	t.Cleanup(func() {
		Archive = previous
		a.Close()
	})
	chat := int64(1)
	msg := telegram.MessageAt(chat, 21)
	const prefix = "<details><summary>Title</summary>"
	const suffix = "</details><pre>one\n\ttwo\ntgcli-archive-id</pre><br>TAIL"
	finalized := prefix + "🆔 #85947<br>📂 path" + suffix
	srv := tgfake.New(t)
	for _, method := range []string{"sendRichMessage", "editMessageText"} {
		srv.On(method, func(p map[string]any) tgfake.Reply {
			if rich, _ := p["rich_message"].(map[string]any); rich != nil && strings.HasSuffix(rich["html"].(string), "REJECT") {
				return tgfake.Reply{Err: "MESSAGE_TOO_LONG"}
			}
			return tgfake.Updated()
		})
	}
	bot := srv.Bot(t)
	// Fits with the placeholder removed. The actual archive ID makes it oversized.
	raw := strings.Repeat("x", 31998) + ArchiveIDPlaceholder
	if len(FinalizeRichHTML(raw)) != 31998 {
		t.Fatal("bad archive sizing fixture")
	}
	delivery := RichDelivery{Legacy: true, HTML: "stale"}
	opts := RichSendOpts{LegacyHTML: "legacy", Delivery: &delivery}
	if _, err := RetrySendRich(bot, chat, raw, opts); !errors.Is(err, ErrRichPageLimit) {
		t.Fatalf("archived send returned %v", err)
	}
	if err := RetryEditRich(bot, msg, raw, opts); !errors.Is(err, ErrRichPageLimit) {
		t.Fatalf("archived edit returned %v", err)
	}
	if len(srv.Calls()) != 0 || delivery != (RichDelivery{}) {
		t.Fatalf("local rejection: requests=%d delivery=%v", len(srv.Calls()), delivery)
	}
	if err := RetryEditFinalizedRich(bot, msg, finalized, opts); err != nil || delivery != (RichDelivery{HTML: finalized}) {
		t.Fatalf("finalized edit: err=%v delivery=%v", err, delivery)
	}
	if err := RetryEditFinalizedRich(bot, msg, finalized+"REJECT", opts); !errors.Is(err, telegram.ErrRejected) || delivery != (RichDelivery{}) {
		t.Fatalf("failed finalized edit: err=%v delivery=%v", err, delivery)
	}
	if len(srv.Calls()) != 2 {
		t.Fatalf("finalized edit requests = %d, want two rich edits", len(srv.Calls()))
	}
	for i, want := range []string{finalized, finalized + "REJECT"} {
		req := srv.Calls()[i]
		if req.Method != "editMessageText" || req.Params["rich_message"] == nil || req.Params["rich_message"].(map[string]any)["html"].(string) != want {
			t.Fatalf("finalized request did not preserve its HTML: %+v", req)
		}
	}
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var count int
	if err := db.QueryRow("SELECT count(*) FROM operations").Scan(&count); err != nil || count != 1 {
		t.Fatalf("archive operations: count=%d err=%v", count, err)
	}
	var html string
	if err := db.QueryRow("SELECT content FROM operations WHERE op='edit' AND rich=1").Scan(&html); err != nil || html != finalized {
		t.Fatalf("archive content: %q, err=%v", html, err)
	}
}

func TestRichPayloadAndFreeze(t *testing.T) {
	srv := tgfake.New(t)
	b := srv.Bot(t)
	kb := Keyboard(Row(Button("OK", "perm", "yes|all")))
	const raw = "one\ntwo\n<pre>code\nline</pre>"
	const html = "one<br>two<br><pre>code\nline</pre>"
	id, err := RetrySendRich(b, 999, raw, RichSendOpts{Markup: kb, TopicID: 7, Silent: true, SkipEntityDetection: true})
	if err != nil || id != 9001 {
		t.Fatal(id, err)
	}
	send := srv.Calls()[0].Request.(*tg.MessagesSendMessageRequest)
	rich := send.RichMessage.(*tg.InputRichMessageHTML)
	if !send.Silent || !rich.Noautolink || rich.HTML != html || send.ReplyTo.(*tg.InputReplyToMessage).ReplyToMsgID != 7 || string(send.ReplyMarkup.(*tg.ReplyInlineMarkup).Rows[0].Buttons[0].Type.(*tg.InlineButtonTypeCallback).Data) != "\fperm|yes|all" {
		t.Fatal("invalid rich body, topic or inline callback")
	}
	if _, err = RetrySendRich(b, 999, raw, RichSendOpts{}); err != nil || srv.Calls()[1].Request.(*tg.MessagesSendMessageRequest).ReplyMarkup != nil {
		t.Fatal("unexpected markup", err)
	}
	for _, v := range []struct {
		rich bool
		body string
	}{{true, raw}, {false, "<b>done</b>"}, {true, ""}} {
		if err := RetryFreezeEditAuto(b, telegram.MessageAt(999, id), v.rich, v.body, kb); err != nil {
			t.Fatal(err)
		}
		calls := srv.Calls()
		edit := calls[len(calls)-1].Request.(*tg.MessagesEditMessageRequest)
		if edit.ID != id || edit.ReplyMarkup == nil || telegram.InputChat(edit.Peer) != 999 {
			t.Fatal("wrong freeze coordinates or markup")
		}
		if v.rich && v.body != "" {
			if edit.RichMessage.(*tg.InputRichMessageHTML).HTML != html {
				t.Fatal("rich freeze changed body")
			}
		} else if edit.RichMessage != nil || v.body != "" && (edit.Message != "done" || len(edit.Entities) != 1) {
			t.Fatal("legacy or markup-only freeze changed format")
		}
	}
}

func TestRichRPCDiagnostics(t *testing.T) {
	const name = "RICH_MESSAGE_CONTENT_REQUIRED"
	if telegram.ErrorCategory(fmt.Errorf("private body: %w", tgerr.New(400, name))) != "content rpc=400/"+name {
		t.Fatal("wrapped RPC lost its safe diagnosis")
	}
	defer logger.Init(os.DevNull, false)
	for _, tc := range []struct{ raw, category, label string }{
		{name, "content rpc=400/" + name, name},
		{"INVALID\nprivate body sk-test-key", "rpc rpc=400", "rpc"},
	} {
		path := filepath.Join(t.TempDir(), "bot.log")
		logger.Init(path, true)
		s := tgfake.New(t)
		s.On("sendRichMessage", func(map[string]any) tgfake.Reply { return tgfake.Reply{Err: tc.raw} })
		p := telegram.PendingSend{ChatID: -100, Payload: telegram.Payload{Rich: true, Text: "<p>hello</p>"}}
		_, sendErr := prepareText(s.Bot(t), p, nil, nil)
		data, err := os.ReadFile(path)
		log := string(data)
		_, tail, _ := strings.Cut(log, "TG API: ")
		line, _, _ := strings.Cut(tail, "\n")
		var event map[string]any
		if sendErr == nil || err != nil || strings.Contains(log, "private body") || strings.Contains(log, "sk-test-key") ||
			!strings.Contains(log, "category="+tc.category) || json.Unmarshal([]byte(line), &event) != nil ||
			event["error"] != tc.label || event["error_code"] != float64(400) {
			t.Fatal("missing or unsafe RPC diagnostics")
		}
	}
}

func TestRichRejectionFallback(t *testing.T) {
	for _, method := range []string{"sendRichMessage", "editMessageText"} {
		for _, code := range []string{"RICH_MESSAGE_INVALID", "RICH_MESSAGE_CONTENT_REQUIRED", "MESSAGE_TOO_LONG", "CHAT_WRITE_FORBIDDEN", "MESSAGE_ID_INVALID"} {
			s := tgfake.New(t)
			b := s.Bot(t)
			s.On(method, func(p map[string]any) tgfake.Reply {
				if p["rich_message"] != nil {
					return tgfake.Reply{Err: code}
				}
				return tgfake.Updated()
			})
			o := RichSendOpts{LegacyHTML: "<b>alpha</b>\nbeta"}
			var err error
			if method == "editMessageText" {
				err = RetryEditRich(b, telegram.MessageAt(1, 77), "alpha\nbeta", o)
			} else {
				_, err = RetrySendRich(b, 1, "alpha\nbeta", o)
			}
			calls := s.Calls()
			if code == "CHAT_WRITE_FORBIDDEN" || code == "MESSAGE_ID_INVALID" {
				if err == nil || len(calls) != 1 {
					t.Fatalf("%s retried after %s", method, code)
				}
				continue
			}
			if err != nil || len(calls) != 2 || calls[1].Params["text"] != "alpha\nbeta" || calls[1].Params["rich_message"] != nil {
				t.Fatalf("failed legacy fallback after %s: %v %v", code, err, s.Methods())
			}
			if method == "editMessageText" && calls[1].Params["message_id"] != 77 ||
				method == "sendRichMessage" && calls[1].Request.(*tg.MessagesSendMessageRequest).RandomID != calls[0].Request.(*tg.MessagesSendMessageRequest).RandomID {
				t.Fatal("fallback changed edit target or random ID")
			}
		}
	}
}
