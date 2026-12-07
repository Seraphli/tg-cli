package helpers

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/Seraphli/tg-cli/internal/archive"
	"github.com/Seraphli/tg-cli/internal/markdown"
	tele "gopkg.in/telebot.v3"
)

type richTestRequest struct {
	Method      string
	Text        string
	ParseMode   string                 `json:"parse_mode"`
	RichMessage *struct{ HTML string } `json:"rich_message"`
}

func recordRichTestRequest(t *testing.T, r *http.Request) richTestRequest {
	t.Helper()
	request := richTestRequest{Method: extractMethodFromPath(r.URL.Path)}
	if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
		t.Errorf("decode request: %v", err)
	}
	return request
}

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
				requests := make(chan richTestRequest, 2)
				srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					requests <- recordRichTestRequest(t, r)
					fmt.Fprint(w, okResponse(21))
				}))
				defer srv.Close()
				bot := makeFakeBot(t, srv)
				delivery := RichDelivery{Legacy: true, HTML: "stale"}
				opts := RichSendOpts{Delivery: &delivery}
				chat := &tele.Chat{ID: 1}
				var err error
				wantMethod := "sendRichMessage"
				if edit {
					wantMethod = "editMessageText"
					_, err = RetryEditRich(bot, &tele.Message{ID: 21, Chat: chat}, tc.html, opts)
				} else {
					_, err = RetrySendRich(bot, chat, tc.html, opts)
				}
				if tc.overflow != "" {
					if !errors.Is(err, ErrRichPageLimit) || !strings.Contains(err.Error(), tc.overflow) || len(requests) != 0 || delivery != (RichDelivery{}) {
						t.Fatalf("local rejection: err=%v, requests=%d, delivery=%v", err, len(requests), delivery)
					}
					return
				}
				if err != nil || len(requests) != 1 {
					t.Fatalf("accepted request: err=%v, requests=%d", err, len(requests))
				}
				req := <-requests
				if req.Method != wantMethod || req.RichMessage == nil || req.RichMessage.HTML != tc.html || !strings.Contains(req.RichMessage.HTML, tail) ||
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
				requests := make(chan richTestRequest, 3)
				srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					req := recordRichTestRequest(t, r)
					requests <- req
					if req.RichMessage != nil {
						fmt.Fprint(w, `{"ok":false,"error_code":400,"description":"Bad Request: message is too long"}`)
						return
					}
					fmt.Fprint(w, okResponse(21))
				}))
				defer srv.Close()
				bot := makeFakeBot(t, srv)
				chat := &tele.Chat{ID: 1}
				delivery := RichDelivery{Legacy: true, HTML: "stale"}
				opts := RichSendOpts{LegacyHTML: legacy, Delivery: &delivery}
				method := "sendMessage"
				var err error
				if edit {
					method = "editMessageText"
					_, err = RetryEditRich(bot, &tele.Message{ID: 21, Chat: chat}, "<p>rich</p>", opts)
				} else {
					_, err = RetrySendRich(bot, chat, "<p>rich</p>", opts)
				}
				if runes > 4096 {
					if !errors.Is(err, ErrLegacyPageLimit) || !errors.Is(err, tele.ErrTooLongMessage) || len(requests) != 1 || delivery != (RichDelivery{}) {
						t.Fatalf("fallback rejection: err=%v, requests=%d, delivery=%v", err, len(requests), delivery)
					}
					return
				}
				if err != nil || len(requests) != 2 || delivery != (RichDelivery{Legacy: true, HTML: legacy}) {
					t.Fatalf("fallback result: err=%v, requests=%d, legacy=%v", err, len(requests), delivery.Legacy)
				}
				<-requests
				req := <-requests
				if req.Method != method || req.RichMessage != nil || req.ParseMode != "HTML" || req.Text != legacy {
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
	chat := &tele.Chat{ID: 1}
	msg := &tele.Message{ID: 21, Chat: chat}
	const prefix = "<details><summary>Title</summary>"
	const suffix = "</details><pre>one\n\ttwo\ntgcli-archive-id</pre><br>TAIL"
	finalized := prefix + "🆔 #85947<br>📂 path" + suffix
	requests := make(chan richTestRequest, 4)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		req := recordRichTestRequest(t, r)
		requests <- req
		if req.RichMessage != nil && strings.HasSuffix(req.RichMessage.HTML, "REJECT") {
			fmt.Fprint(w, `{"ok":false,"error_code":400,"description":"Bad Request: message is too long"}`)
			return
		}
		fmt.Fprint(w, okResponse(21))
	}))
	defer srv.Close()
	bot := makeFakeBot(t, srv)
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
	if _, err := RetryEditRich(bot, msg, raw, opts); !errors.Is(err, ErrRichPageLimit) {
		t.Fatalf("archived edit returned %v", err)
	}
	if len(requests) != 0 || delivery != (RichDelivery{}) {
		t.Fatalf("local rejection: requests=%d delivery=%v", len(requests), delivery)
	}
	if _, err := RetryEditFinalizedRich(bot, msg, finalized, opts); err != nil || delivery != (RichDelivery{HTML: finalized}) {
		t.Fatalf("finalized edit: err=%v delivery=%v", err, delivery)
	}
	if _, err := RetryEditFinalizedRich(bot, msg, finalized+"REJECT", opts); !errors.Is(err, tele.ErrTooLongMessage) || delivery != (RichDelivery{}) {
		t.Fatalf("failed finalized edit: err=%v delivery=%v", err, delivery)
	}
	if len(requests) != 2 {
		t.Fatalf("finalized edit requests = %d, want two rich edits", len(requests))
	}
	for _, want := range []string{finalized, finalized + "REJECT"} {
		req := <-requests
		if req.Method != "editMessageText" || req.RichMessage == nil || req.RichMessage.HTML != want {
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

// makeFakeBot creates a *tele.Bot in Offline mode pointing at srv.URL.
// bot.Raw calls: srv.URL + "/bot" + token + "/" + method.
// We set URL=srv.URL and Token="test", so the full path is srv.URL + "/bottest/" + method.
func makeFakeBot(t *testing.T, srv *httptest.Server) *tele.Bot {
	t.Helper()
	bot, err := tele.NewBot(tele.Settings{
		Token:   "test",
		URL:     srv.URL,
		Offline: true,
		Client:  srv.Client(),
	})
	if err != nil {
		t.Fatalf("NewBot: %v", err)
	}
	return bot
}

// extractMethodFromPath extracts the Telegram method name from the request path.
// Path format: /botTOKEN/METHOD
func extractMethodFromPath(path string) string {
	// Remove the leading /botTOKEN/ prefix
	parts := strings.SplitN(path, "/", 3)
	if len(parts) == 3 {
		return parts[2]
	}
	return path
}

// okResponse returns a JSON body simulating a successful Telegram message response.
func okResponse(msgID int) string {
	return fmt.Sprintf(`{"ok":true,"result":{"message_id":%d,"chat":{"id":1}}}`, msgID)
}

// TestRetrySendRich_Payload verifies TC2:
// - request path segment is "sendRichMessage"
// - payload JSON has rich_message.html == html
// - payload has chat_id
// - payload has reply_markup when markup is passed
// - returned *tele.Message has ID == 4242
func TestRetrySendRich_Payload(t *testing.T) {
	var capturedBody []byte
	var capturedPath string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		capturedPath = r.URL.Path
		capturedBody, _ = io.ReadAll(r.Body)
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, okResponse(4242))
	}))
	defer srv.Close()

	bot := makeFakeBot(t, srv)
	chat := &tele.Chat{ID: 999}
	markup := &tele.ReplyMarkup{
		InlineKeyboard: [][]tele.InlineButton{
			{{Text: "OK", Data: "ok"}},
		},
	}

	msg, err := RetrySendRich(bot, chat, "<b>hi</b>", RichSendOpts{Markup: markup})
	if err != nil {
		t.Fatalf("RetrySendRich returned error: %v", err)
	}

	// Assert method segment
	method := extractMethodFromPath(capturedPath)
	if method != "sendRichMessage" {
		t.Errorf("expected method sendRichMessage, got %q", method)
	}

	// Assert payload fields
	var payload map[string]json.RawMessage
	if err := json.Unmarshal(capturedBody, &payload); err != nil {
		t.Fatalf("unmarshal payload: %v (body=%q)", err, capturedBody)
	}
	if _, ok := payload["chat_id"]; !ok {
		t.Error("payload missing chat_id")
	}
	if _, ok := payload["reply_markup"]; !ok {
		t.Error("payload missing reply_markup")
	}

	// Assert rich_message.html
	var rm map[string]json.RawMessage
	if err := json.Unmarshal(payload["rich_message"], &rm); err != nil {
		t.Fatalf("unmarshal rich_message: %v", err)
	}
	var html string
	if err := json.Unmarshal(rm["html"], &html); err != nil {
		t.Fatalf("unmarshal rich_message.html: %v", err)
	}
	if html != "<b>hi</b>" {
		t.Errorf("rich_message.html = %q, want %q", html, "<b>hi</b>")
	}

	// Assert decoded message ID
	if msg == nil {
		t.Fatal("RetrySendRich returned nil message")
	}
	if msg.ID != 4242 {
		t.Errorf("msg.ID = %d, want 4242", msg.ID)
	}
}

// TestRetryEditRich_Payload verifies TC2 for the edit path:
// - request path segment is "editMessageText"
// - payload JSON has rich_message
func TestRetryEditRich_Payload(t *testing.T) {
	var capturedPath string
	var capturedBody []byte
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		capturedPath = r.URL.Path
		capturedBody, _ = io.ReadAll(r.Body)
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, okResponse(100))
	}))
	defer srv.Close()

	bot := makeFakeBot(t, srv)
	editMsg := tele.StoredMessage{MessageID: "77", ChatID: 1}

	msg, err := RetryEditRich(bot, editMsg, "<i>edit</i>", RichSendOpts{})
	if err != nil {
		t.Fatalf("RetryEditRich returned error: %v", err)
	}

	method := extractMethodFromPath(capturedPath)
	if method != "editMessageText" {
		t.Errorf("expected method editMessageText, got %q", method)
	}

	var payload map[string]json.RawMessage
	if err := json.Unmarshal(capturedBody, &payload); err != nil {
		t.Fatalf("unmarshal payload: %v", err)
	}
	if _, ok := payload["rich_message"]; !ok {
		t.Error("editMessageText payload missing rich_message")
	}

	if msg == nil {
		t.Fatal("RetryEditRich returned nil message")
	}
	if msg.ID != 100 {
		t.Errorf("msg.ID = %d, want 100", msg.ID)
	}
}

// TestRetrySendRich_NoMarkup verifies that when no markup is passed, reply_markup is absent.
func TestRetrySendRich_NoMarkup(t *testing.T) {
	var capturedBody []byte
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		capturedBody, _ = io.ReadAll(r.Body)
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, okResponse(1))
	}))
	defer srv.Close()

	bot := makeFakeBot(t, srv)
	chat := &tele.Chat{ID: 1}
	_, err := RetrySendRich(bot, chat, "<b>x</b>", RichSendOpts{})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	var payload map[string]json.RawMessage
	if err := json.Unmarshal(capturedBody, &payload); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if _, ok := payload["reply_markup"]; ok {
		t.Error("reply_markup should be absent when no markup is passed")
	}
}

// TestRetrySendRich_G2Fallback verifies TC3:
// - server returns 400 for sendRichMessage, 200 for sendMessage
// - RetrySendRich retries exactly ONCE via legacy sendMessage (not in a loop)
// - returns the legacy message (ID 7)
// - RICH_FALLBACK marker appears in logger output (stderr)
func TestRetrySendRich_G2Fallback(t *testing.T) {
	var requestCount atomic.Int32
	var paths []string

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requestCount.Add(1)
		paths = append(paths, r.URL.Path)
		method := extractMethodFromPath(r.URL.Path)
		w.Header().Set("Content-Type", "application/json")
		if method == "sendRichMessage" {
			// Return a known 400 error that produces a *tele.Error (ErrTooLongMessage)
			fmt.Fprint(w, `{"ok":false,"error_code":400,"description":"Bad Request: message is too long"}`)
		} else {
			// sendMessage succeeds
			fmt.Fprint(w, okResponse(7))
		}
	}))
	defer srv.Close()

	bot := makeFakeBot(t, srv)
	chat := &tele.Chat{ID: 1}

	// Capture stderr to check for RICH_FALLBACK marker
	origStderr := os.Stderr
	r, w, _ := os.Pipe()
	os.Stderr = w

	msg, err := RetrySendRich(bot, chat, "<b>hi</b>", RichSendOpts{LegacyHTML: "<b>hi</b>"})

	w.Close()
	os.Stderr = origStderr
	stderrBytes, _ := io.ReadAll(r)
	stderrOutput := string(stderrBytes)

	if err != nil {
		t.Fatalf("RetrySendRich G2 fallback returned error: %v", err)
	}

	// Assert: exactly 2 requests total (1 sendRichMessage + 1 sendMessage)
	count := int(requestCount.Load())
	if count != 2 {
		t.Errorf("expected exactly 2 requests (sendRichMessage + sendMessage), got %d; paths=%v", count, paths)
	}

	// Assert first request was sendRichMessage, second was sendMessage
	if len(paths) >= 2 {
		m0 := extractMethodFromPath(paths[0])
		m1 := extractMethodFromPath(paths[1])
		if m0 != "sendRichMessage" {
			t.Errorf("first request must be sendRichMessage, got %q", m0)
		}
		if m1 != "sendMessage" {
			t.Errorf("second request (fallback) must be sendMessage, got %q", m1)
		}
	}

	// Assert returned message ID is from the legacy path
	if msg == nil {
		t.Fatal("G2 fallback returned nil message")
	}
	if msg.ID != 7 {
		t.Errorf("G2 fallback msg.ID = %d, want 7", msg.ID)
	}

	// Assert RICH_FALLBACK marker was logged
	if !strings.Contains(stderrOutput, "RICH_FALLBACK") {
		t.Errorf("expected RICH_FALLBACK in stderr output, got: %q", stderrOutput)
	}
}

// TestRetrySendRich_G2Fallback_UnknownDescription verifies TC3 for the realistic rich-rejection case:
// telebot wraps novel (unknown) error descriptions as fmt.Errorf("telegram: %s (%d)") — NOT *tele.Error —
// so isTelegram400 must also match by the "(400)" suffix to trigger the G2 fallback.
func TestRetrySendRich_G2Fallback_UnknownDescription(t *testing.T) {
	var requestCount atomic.Int32
	var paths []string

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requestCount.Add(1)
		paths = append(paths, r.URL.Path)
		method := extractMethodFromPath(r.URL.Path)
		w.Header().Set("Content-Type", "application/json")
		if method == "sendRichMessage" {
			// Unknown description — telebot does NOT have this in its errors map, so it returns
			// fmt.Errorf("telegram: %s (%d)", description, code) rather than a *tele.Error.
			fmt.Fprint(w, `{"ok":false,"error_code":400,"description":"Bad Request: can't parse rich message: unexpected end tag"}`)
		} else {
			// Legacy sendMessage succeeds
			fmt.Fprint(w, okResponse(77))
		}
	}))
	defer srv.Close()

	bot := makeFakeBot(t, srv)
	chat := &tele.Chat{ID: 1}

	// Capture stderr to check for RICH_FALLBACK marker
	origStderr := os.Stderr
	pr, pw, _ := os.Pipe()
	os.Stderr = pw

	msg, err := RetrySendRich(bot, chat, "<b>x</b>", RichSendOpts{LegacyHTML: "<b>x</b>"})

	pw.Close()
	os.Stderr = origStderr
	stderrBytes, _ := io.ReadAll(pr)
	stderrOutput := string(stderrBytes)

	if err != nil {
		t.Fatalf("RetrySendRich G2 fallback (unknown desc) returned error: %v", err)
	}

	// Assert: exactly 2 requests total (1 sendRichMessage + 1 sendMessage, no loop)
	count := int(requestCount.Load())
	if count != 2 {
		t.Errorf("expected exactly 2 requests (sendRichMessage + sendMessage), got %d; paths=%v", count, paths)
	}

	// Assert order: sendRichMessage first, sendMessage second
	if len(paths) >= 2 {
		m0 := extractMethodFromPath(paths[0])
		m1 := extractMethodFromPath(paths[1])
		if m0 != "sendRichMessage" {
			t.Errorf("first request must be sendRichMessage, got %q", m0)
		}
		if m1 != "sendMessage" {
			t.Errorf("second request (fallback) must be sendMessage, got %q", m1)
		}
	}

	// Assert returned message is from the legacy path (ID 77)
	if msg == nil {
		t.Fatal("G2 fallback (unknown desc) returned nil message")
	}
	if msg.ID != 77 {
		t.Errorf("G2 fallback (unknown desc) msg.ID = %d, want 77", msg.ID)
	}

	// Assert RICH_FALLBACK marker was logged
	if !strings.Contains(stderrOutput, "RICH_FALLBACK") {
		t.Errorf("expected RICH_FALLBACK in stderr output, got: %q", stderrOutput)
	}
}

// TestRetrySendRich_NewlineToBr_LegacyUntouched verifies the multi-line rich fix: the rich payload's
// html has bare "\n" converted to <br> (rich HTML would otherwise collapse it to a space), while a
// G2 legacy fallback keeps the original "\n" byte-for-byte (legacy parse_mode=HTML treats \n as a
// line break — G3).
func TestRetrySendRich_NewlineToBr_LegacyUntouched(t *testing.T) {
	var richHTML, legacyText string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		method := extractMethodFromPath(r.URL.Path)
		w.Header().Set("Content-Type", "application/json")
		if method == "sendRichMessage" {
			var p struct {
				RichMessage struct {
					HTML string `json:"html"`
				} `json:"rich_message"`
			}
			json.Unmarshal(body, &p)
			richHTML = p.RichMessage.HTML
			// Force the G2 legacy fallback.
			fmt.Fprint(w, `{"ok":false,"error_code":400,"description":"Bad Request: can't parse rich message"}`)
			return
		}
		// Legacy sendMessage fallback — capture its text field.
		var p struct {
			Text string `json:"text"`
		}
		json.Unmarshal(body, &p)
		legacyText = p.Text
		fmt.Fprint(w, okResponse(9))
	}))
	defer srv.Close()

	// Silence the RICH_FALLBACK stderr marker.
	origStderr := os.Stderr
	_, pw, _ := os.Pipe()
	os.Stderr = pw

	bot := makeFakeBot(t, srv)
	_, err := RetrySendRich(bot, &tele.Chat{ID: 1}, "alpha\nbeta\n<pre>code\nline2</pre>", RichSendOpts{LegacyHTML: "alpha\nbeta"})

	pw.Close()
	os.Stderr = origStderr
	if err != nil {
		t.Fatalf("RetrySendRich: %v", err)
	}

	// Rich payload: \n outside <pre> -> <br>; \n inside <pre> preserved.
	if !strings.Contains(richHTML, "alpha<br>beta<br>") {
		t.Errorf("rich html did not convert outside-<pre> newlines to <br>: %q", richHTML)
	}
	if !strings.Contains(richHTML, "<pre>code\nline2</pre>") {
		t.Errorf("rich html corrupted <pre> newlines: %q", richHTML)
	}
	// Legacy fallback text: byte-identical to the LegacyHTML arg (\n preserved, no <br>).
	if legacyText != "alpha\nbeta" {
		t.Errorf("legacy fallback text was altered (G3 violation): got %q want %q", legacyText, "alpha\nbeta")
	}
}

// TestRetryFreezeEditRich_ConvertsNewlines confirms advisor condition 1: the third wrapper
// (RetryFreezeEditRich) also applies the newline->  <br> conversion (it delegates to RetryEditRich
// for non-empty html), so no rich path can bypass it.
func TestRetryFreezeEditRich_ConvertsNewlines(t *testing.T) {
	var richHTML string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		var p struct {
			RichMessage struct {
				HTML string `json:"html"`
			} `json:"rich_message"`
		}
		json.Unmarshal(body, &p)
		richHTML = p.RichMessage.HTML
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, okResponse(3))
	}))
	defer srv.Close()

	bot := makeFakeBot(t, srv)
	editMsg := tele.StoredMessage{MessageID: "3", ChatID: 1}
	markup := &tele.ReplyMarkup{}
	markup.Inline(markup.Row(markup.Data("OK", "u", "d")))
	if _, err := RetryFreezeEditRich(bot, editMsg, "one\ntwo", markup); err != nil {
		t.Fatalf("RetryFreezeEditRich: %v", err)
	}
	if !strings.Contains(richHTML, "one<br>two") {
		t.Errorf("RetryFreezeEditRich did not convert newlines to <br>: %q", richHTML)
	}
}

// TestRetrySendRich_CallbackDataEncoding guards against a regression where bot.Raw (unlike
// bot.Send) does NOT run telebot's processButtons, so a rich inline button's callback_data would
// omit the "\f<unique>|<data>" prefix and clicks would never route to their handler. The rich
// wrapper must apply the encoding itself; here the serialized payload must carry "\fce|c".
func TestRetrySendRich_CallbackDataEncoding(t *testing.T) {
	var capturedBody []byte
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		capturedBody, _ = io.ReadAll(r.Body)
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, okResponse(1))
	}))
	defer srv.Close()

	bot := makeFakeBot(t, srv)
	markup := &tele.ReplyMarkup{}
	markup.Inline(markup.Row(markup.Data("📗 Collapse", "ce", "c")))
	if _, err := RetrySendRich(bot, &tele.Chat{ID: 1}, "<b>x</b>", RichSendOpts{Markup: markup}); err != nil {
		t.Fatalf("RetrySendRich error: %v", err)
	}
	var payload struct {
		ReplyMarkup struct {
			InlineKeyboard [][]struct {
				CallbackData string `json:"callback_data"`
			} `json:"inline_keyboard"`
		} `json:"reply_markup"`
	}
	if err := json.Unmarshal(capturedBody, &payload); err != nil {
		t.Fatalf("unmarshal payload: %v (body=%q)", err, capturedBody)
	}
	if len(payload.ReplyMarkup.InlineKeyboard) == 0 || len(payload.ReplyMarkup.InlineKeyboard[0]) == 0 {
		t.Fatalf("no inline buttons in payload (body=%q)", capturedBody)
	}
	got := payload.ReplyMarkup.InlineKeyboard[0][0].CallbackData
	if got != "\fce|c" {
		t.Errorf("callback_data = %q, want %q (\\f-encoding missing → clicks would not route)", got, "\fce|c")
	}
}

// TestRetryFreezeEditAuto_MixedEra verifies TC10(c) — the G1 mixed-era edit dispatch:
//   - rich=true  → the edit is an editMessageText carrying rich_message (post-upgrade rich message)
//   - rich=false → the edit is an editMessageText with parse_mode=HTML and NO rich_message
//     (a pre-upgrade legacy message stays legacy when edited by the post-upgrade binary)
//
// A single message's format is thus preserved across an upgrade regardless of the running binary.
func TestRetryFreezeEditAuto_MixedEra(t *testing.T) {
	markup := &tele.ReplyMarkup{InlineKeyboard: [][]tele.InlineButton{{{Text: "OK", Data: "ok"}}}}

	cases := []struct {
		name        string
		rich        bool
		wantRichMsg bool // body must contain "rich_message"
		wantHTML    bool // body must contain parse_mode HTML
	}{
		{name: "rich message stays rich", rich: true, wantRichMsg: true, wantHTML: false},
		{name: "legacy message stays legacy", rich: false, wantRichMsg: false, wantHTML: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var capturedBody, capturedPath string
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				b, _ := io.ReadAll(r.Body)
				capturedBody = string(b)
				capturedPath = r.URL.Path
				w.Header().Set("Content-Type", "application/json")
				fmt.Fprint(w, okResponse(55))
			}))
			defer srv.Close()

			bot := makeFakeBot(t, srv)
			editMsg := tele.StoredMessage{MessageID: "55", ChatID: 1}
			if _, err := RetryFreezeEditAuto(bot, editMsg, tc.rich, "<b>frozen</b>", markup); err != nil {
				t.Fatalf("RetryFreezeEditAuto(rich=%v) error: %v", tc.rich, err)
			}
			if method := extractMethodFromPath(capturedPath); method != "editMessageText" {
				t.Errorf("expected editMessageText, got %q", method)
			}
			hasRichMsg := strings.Contains(capturedBody, "rich_message")
			if hasRichMsg != tc.wantRichMsg {
				t.Errorf("rich=%v: rich_message present=%v, want %v (body=%q)", tc.rich, hasRichMsg, tc.wantRichMsg, capturedBody)
			}
			hasHTML := strings.Contains(capturedBody, "HTML")
			if hasHTML != tc.wantHTML {
				t.Errorf("rich=%v: parse_mode HTML present=%v, want %v (body=%q)", tc.rich, hasHTML, tc.wantHTML, capturedBody)
			}
		})
	}
}

func TestRetryFreezeEditAuto_RichMarkupOnly(t *testing.T) {
	requests := make(chan map[string]json.RawMessage, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var payload map[string]json.RawMessage
		if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
			t.Errorf("decode request: %v", err)
		}
		payload["method"], _ = json.Marshal(extractMethodFromPath(r.URL.Path))
		requests <- payload
		fmt.Fprint(w, okResponse(55))
	}))
	defer srv.Close()

	bot := makeFakeBot(t, srv)
	msg := tele.StoredMessage{MessageID: "55", ChatID: 1}
	markup := &tele.ReplyMarkup{}
	markup.Inline(markup.Row(markup.Data("OK", "test", "done")))
	if _, err := RetryFreezeEditAuto(bot, msg, true, "", markup); err != nil {
		t.Fatal(err)
	}
	if len(requests) != 1 {
		t.Fatalf("got %d transport requests, want one", len(requests))
	}
	req := <-requests
	if string(req["method"]) != `"editMessageReplyMarkup"` || string(req["message_id"]) != `"55"` ||
		string(req["chat_id"]) != `"1"` || req["text"] != nil || req["rich_message"] != nil ||
		!strings.Contains(string(req["reply_markup"]), "test|done") {
		t.Fatalf("pure keyboard edit changed its text or coordinates: %v", req)
	}
}

// TestRetryEditRich_G2Fallback_UnknownDescription verifies G2 fallback symmetry for the edit path
// with an unknown error description (plain fmt.Errorf from telebot, not *tele.Error).
// The stub distinguishes rich vs legacy by checking whether the request body contains "rich_message".
func TestRetryEditRich_G2Fallback_UnknownDescription(t *testing.T) {
	var requestCount atomic.Int32
	var paths []string

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requestCount.Add(1)
		paths = append(paths, r.URL.Path)
		body, _ := io.ReadAll(r.Body)
		w.Header().Set("Content-Type", "application/json")
		// Rich editMessageText carries "rich_message" in its JSON body; the legacy
		// RetryEdit call does NOT — use that to distinguish the two code paths.
		if strings.Contains(string(body), "rich_message") {
			// Unknown description — same plain-error path as send
			fmt.Fprint(w, `{"ok":false,"error_code":400,"description":"Bad Request: can't parse rich message: unexpected end tag"}`)
		} else {
			// Legacy editMessageText (without rich_message, called by RetryEdit) succeeds
			fmt.Fprint(w, okResponse(88))
		}
	}))
	defer srv.Close()

	bot := makeFakeBot(t, srv)
	editMsg := tele.StoredMessage{MessageID: "88", ChatID: 1}

	// Capture stderr to check for RICH_FALLBACK marker
	origStderr := os.Stderr
	pr, pw, _ := os.Pipe()
	os.Stderr = pw

	msg, err := RetryEditRich(bot, editMsg, "<b>x</b>", RichSendOpts{LegacyHTML: "<b>x</b>"})

	pw.Close()
	os.Stderr = origStderr
	stderrBytes, _ := io.ReadAll(pr)
	stderrOutput := string(stderrBytes)

	if err != nil {
		t.Fatalf("RetryEditRich G2 fallback (unknown desc) returned error: %v", err)
	}

	// Assert: exactly 2 requests (1 editMessageText rich + 1 editMessageText legacy)
	count := int(requestCount.Load())
	if count != 2 {
		t.Errorf("expected exactly 2 requests, got %d; paths=%v", count, paths)
	}

	// Assert returned message is from the legacy path (ID 88)
	if msg == nil {
		t.Fatal("RetryEditRich G2 fallback (unknown desc) returned nil message")
	}
	if msg.ID != 88 {
		t.Errorf("RetryEditRich G2 fallback (unknown desc) msg.ID = %d, want 88", msg.ID)
	}

	// Assert RICH_FALLBACK marker was logged
	if !strings.Contains(stderrOutput, "RICH_FALLBACK") {
		t.Errorf("expected RICH_FALLBACK in stderr output, got: %q", stderrOutput)
	}
}
