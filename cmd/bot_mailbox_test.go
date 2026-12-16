package cmd

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/Seraphli/tg-cli/cmd/helpers"
	"github.com/Seraphli/tg-cli/cmd/stores"
	"github.com/Seraphli/tg-cli/internal/archive"
	"github.com/Seraphli/tg-cli/internal/config"
	"github.com/Seraphli/tg-cli/internal/telegram"
	"github.com/Seraphli/tg-cli/internal/tgfake"
	"github.com/gotd/td/bin"
	"github.com/gotd/td/fileid"
	"github.com/gotd/td/tg"
	"github.com/gotd/td/tgerr"
)

// TestBuildMailboxChunks_SingleShort verifies short text produces exactly one chunk
// with full header and body.
func TestBuildMailboxChunks_SingleShort(t *testing.T) {
	chunks := mailboxTestChunks(t, helpers.PageRich, "📥 Mail Received", "alice", "bob", "2026-04-11T10:00:00Z", "msg001", "Test Subject", "short body", "")
	if len(chunks) != 1 {
		t.Fatalf("expected 1 chunk, got %d", len(chunks))
	}
	out := chunks[0]
	if !strings.Contains(out, "📥 Mail Received") {
		t.Error("first chunk missing firstLine")
	}
	if !strings.Contains(out, "<details><summary>📬 From: alice → bob</summary>") {
		t.Errorf("first chunk missing collapsible From→To summary: %q", out)
	}
	if !strings.Contains(out, "Subject: Test Subject") {
		t.Error("first chunk missing Subject line")
	}
	if !strings.Contains(out, "short body") {
		t.Error("first chunk missing body")
	}
}

// TestBuildMailboxChunks_RichHeaderStructure verifies improvements 1-3: the metadata header is a
// collapsible <details> block (summary From→To; body has the 🔖 mailbox hex ID and the archive-ID
// placeholder), the subject stays OUTSIDE the block, and separators are <hr/>.
func TestBuildMailboxChunks_RichHeaderStructure(t *testing.T) {
	out := mailboxTestChunks(t, helpers.PageRich, "", "alice", "bob", "2026-04-11T10:00:00Z", "1434f78654f5998d", "Hi", "body", "")[0]
	if !strings.Contains(out, "<details><summary>📬 From: alice → bob</summary>") {
		t.Errorf("missing details summary: %q", out)
	}
	if !strings.Contains(out, "🔖 1434f78654f5998d") {
		t.Errorf("missing 🔖 mailbox hex ID inside details: %q", out)
	}
	if !strings.Contains(out, helpers.ArchiveIDPlaceholder) {
		t.Errorf("missing archive-ID placeholder (filled at send time): %q", out)
	}
	if !strings.Contains(out, "<hr/>") {
		t.Errorf("missing <hr/> separator: %q", out)
	}
	// Subject must be OUTSIDE (after) the </details> block.
	if d, s := strings.Index(out, "</details>"), strings.Index(out, "Subject: Hi"); d < 0 || s < 0 || s < d {
		t.Errorf("Subject must be outside/after the details block: %q", out)
	}
	// The mailbox hex ID must be INSIDE the details block (before </details>).
	if h, d := strings.Index(out, "🔖 1434f78654f5998d"), strings.Index(out, "</details>"); h < 0 || d < 0 || h > d {
		t.Errorf("🔖 hex ID must be inside the details block: %q", out)
	}
}

// TestBuildMailboxChunks_Fix1BoldSubjectNoSep verifies Fix 1 (no separator between the collapsed
// <details> header and the Subject line — the block boundary is the divider) and Fix 2 (the Subject
// line is bold). Exactly one <hr/> remains, sitting AFTER the Subject as the subject→body separator.
func TestBuildMailboxChunks_Fix1BoldSubjectNoSep(t *testing.T) {
	out := mailboxTestChunks(t, helpers.PageRich, "", "alice", "bob", "2026-04-11T10:00:00Z", "abc123", "Hi", "body", "")[0]
	// Fix 2: the Subject line is bold.
	if !strings.Contains(out, "<b>Subject: Hi</b>") {
		t.Errorf("Subject line must be bold: %q", out)
	}
	d := strings.Index(out, "</details>")
	s := strings.Index(out, "<b>Subject:")
	if d < 0 || s < 0 || s < d {
		t.Fatalf("Subject must come after </details>: %q", out)
	}
	// Fix 1: no <hr/> between the details header and the Subject line.
	if strings.Contains(out[d:s], "<hr/>") {
		t.Errorf("no separator allowed between the details header and Subject: %q", out[d:s])
	}
	// Exactly one <hr/> remains, and it is after the Subject (the subject→body separator).
	if n := strings.Count(out, "<hr/>"); n != 1 {
		t.Errorf("expected exactly one <hr/> (subject→body sep), got %d: %q", n, out)
	}
	if hr := strings.Index(out, "<hr/>"); hr < 0 || hr < s {
		t.Errorf("the <hr/> separator must sit after the Subject line: %q", out)
	}
}

// TestBuildMailboxChunks_ArchiveIDInjected verifies the placeholder becomes 🆔 #<id> at send-time
// finalization (id>0), and is removed cleanly when there is no id (id==0 / archiving off).
func TestBuildMailboxChunks_ArchiveIDInjected(t *testing.T) {
	rich := mailboxTestChunks(t, helpers.PageRich, "", "alice", "bob", "2026-04-11T10:00:00Z", "abc123", "Hi", "body", "")[0]
	withID := helpers.FinalizeRichHTMLWithID(rich, 42)
	if !strings.Contains(withID, "🆔 #42") {
		t.Errorf("expected 🆔 #42 after finalize with id: %q", withID)
	}
	if strings.Contains(withID, helpers.ArchiveIDPlaceholder) {
		t.Errorf("placeholder must be replaced: %q", withID)
	}
	noID := helpers.FinalizeRichHTMLWithID(rich, 0)
	if strings.Contains(noID, helpers.ArchiveIDPlaceholder) || strings.Contains(noID, "🆔") {
		t.Errorf("id 0 must drop the placeholder and add no 🆔: %q", noID)
	}
}

// TestBuildMailboxChunksLegacy_NoRichTags verifies the legacy fallback uses flat text (no <details>,
// no <hr>, no placeholder — parse_mode=HTML supports none of these and the legacy body is sent verbatim).
func TestBuildMailboxChunksLegacy_NoRichTags(t *testing.T) {
	out := mailboxTestChunks(t, helpers.PageLegacy, "", "alice", "bob", "2026-04-11T10:00:00Z", "abc123", "Hi", "body", "")[0]
	if !strings.Contains(out, "📤 From: alice") {
		t.Errorf("legacy header should be flat text with 📤 From: %q", out)
	}
	if !strings.Contains(out, "🔖 abc123") {
		t.Errorf("legacy header should show the 🔖 mailbox hex ID: %q", out)
	}
	if !strings.Contains(out, "━━━━━━━━━━") {
		t.Errorf("legacy header should use ━ text separators: %q", out)
	}
	for _, bad := range []string{"<details>", "<hr/>", helpers.ArchiveIDPlaceholder} {
		if strings.Contains(out, bad) {
			t.Errorf("legacy chunk must not contain %q: %q", bad, out)
		}
	}
}

// TestBuildMailboxChunks_MarkdownRendering verifies markdown in subject and text
// is converted to Telegram HTML tags, and the status line is appended to the end
// of the (single) chunk (body bottom, not header).
func TestBuildMailboxChunks_MarkdownRendering(t *testing.T) {
	chunks := mailboxTestChunks(t, helpers.PageRich, "", "alice", "bob", "2026-04-11T10:00:00Z", "msg002", "Bold Subject", "**bold text** and *italic text* with `code`", "📫 Unread")
	if len(chunks) != 1 {
		t.Fatalf("expected 1 chunk, got %d", len(chunks))
	}
	out := chunks[0]
	if !strings.Contains(out, "<b>bold text</b>") {
		t.Errorf("expected <b>bold text</b>, chunk: %s", out)
	}
	if !strings.Contains(out, "<i>italic text</i>") {
		t.Errorf("expected <i>italic text</i>, chunk: %s", out)
	}
	if !strings.Contains(out, "<code>code</code>") {
		t.Errorf("expected <code>code</code>, chunk: %s", out)
	}
	if !strings.HasSuffix(out, "📫 Unread") {
		t.Errorf("status line must be at end of chunk, got: %s", out)
	}
	// Status must come AFTER the body (rendered from markdown), not between header fields.
	bodyIdx := strings.Index(out, "<b>bold text</b>")
	statusIdx := strings.LastIndex(out, "📫 Unread")
	if bodyIdx == -1 || statusIdx == -1 || statusIdx < bodyIdx {
		t.Errorf("status must come after body, bodyIdx=%d statusIdx=%d", bodyIdx, statusIdx)
	}
	// Header block (From/To/Timestamp/ID/Subject separator) must NOT contain the status line.
	headerEnd := strings.Index(out, "Subject:")
	if headerEnd > 0 && strings.Contains(out[:headerEnd], "📫") {
		t.Errorf("status line leaked into header block, header: %s", out[:headerEnd])
	}
}

// TestBuildMailboxChunks_LongBodyMultiChunk verifies long body splits into multiple
// chunks, each covering a distinct portion of the text, with markers "📄 i/N".
// This guards against Bug 3A where chunks[1..] were silently dropped.
func TestBuildMailboxChunks_LongBodyMultiChunk(t *testing.T) {
	// Exceed the default rich page budget with five identifiable segments.
	var segments []string
	for i := 0; i < 5; i++ {
		segments = append(segments, strings.Repeat("X", 7499)+"|SEG"+string(rune('A'+i))+"|")
	}
	longBody := strings.Join(segments, "\n\n")
	chunks := mailboxTestChunks(t, helpers.PageRich, "", "alice", "bob", "2026-04-11T10:00:00Z", "msg003", "Long Mail", longBody, "")
	if len(chunks) < 2 {
		t.Fatalf("expected multi-chunk, got %d chunks", len(chunks))
	}
	// Combined chunks must preserve every segment marker (no drop).
	joined := strings.Join(chunks, "\n")
	for i := 0; i < 5; i++ {
		marker := "|SEG" + string(rune('A'+i)) + "|"
		if !strings.Contains(joined, marker) {
			t.Errorf("segment marker %s missing from chunks — data loss!", marker)
		}
	}
	// First chunk must contain the header.
	if !strings.Contains(chunks[0], "📬 From: alice → bob") {
		t.Error("first chunk missing header")
	}
	// All chunks must contain "📄 i/N" marker.
	for i, c := range chunks {
		expected := "📄 " + string(rune('0'+i+1)) + "/" + string(rune('0'+len(chunks)))
		if !strings.Contains(c, expected) {
			t.Errorf("chunk %d missing marker %q", i, expected)
		}
	}
	// Continuation chunks (i > 0) must NOT contain full header.
	for i := 1; i < len(chunks); i++ {
		if strings.Contains(chunks[i], "📬 From:") {
			t.Errorf("continuation chunk %d unexpectedly contains header", i)
		}
	}
}

// TestBuildMailboxChunks_StatusInLastChunk verifies that when a long body splits
// into multiple chunks, the status line ("📫 Unread") is appended ONLY to the
// last chunk (at body bottom) and does NOT appear in any earlier chunks nor in
// the header block of the first chunk. This guarantees editTGReadReceipt can
// target just the last TG message to flip read/unread without touching earlier
// continuation messages.
func TestBuildMailboxChunks_StatusInLastChunk(t *testing.T) {
	// Exceed the default rich page budget with five identifiable segments.
	var segments []string
	for i := 0; i < 5; i++ {
		segments = append(segments, strings.Repeat("Y", 7499)+"|STATUS_TEST_SEG"+string(rune('A'+i))+"|")
	}
	longBody := strings.Join(segments, "\n\n")
	status := "📫 Unread"
	chunks := mailboxTestChunks(t, helpers.PageRich, "", "alice", "bob", "2026-04-11T10:00:00Z", "msg004", "Status Test", longBody, status)
	if len(chunks) < 2 {
		t.Fatalf("expected multi-chunk for long body, got %d", len(chunks))
	}
	last := chunks[len(chunks)-1]
	if !strings.HasSuffix(last, status) {
		tailStart := len(last) - 120
		if tailStart < 0 {
			tailStart = 0
		}
		t.Errorf("last chunk must end with status %q, last chunk tail: %q", status, last[tailStart:])
	}
	// Earlier chunks must NOT contain the status marker at all.
	for i := 0; i < len(chunks)-1; i++ {
		if strings.Contains(chunks[i], status) {
			t.Errorf("chunk %d (not last) unexpectedly contains status marker %q", i, status)
		}
	}
	// First chunk header block (before Subject separator) must not contain status — guards
	// against regression of the previous design where status lived inside the header.
	first := chunks[0]
	headerEnd := strings.Index(first, "Subject:")
	if headerEnd > 0 && strings.Contains(first[:headerEnd], status) {
		t.Errorf("first chunk header contains status — should only appear in last chunk body tail")
	}
}

func TestPagingMailboxBudget(t *testing.T) {
	t.Cleanup(setTestConfigDir(t, t.TempDir()))
	body := strings.Repeat("邮", 1200)
	pagingConfig(t, `{"richMaxRunes":500}`)
	chunks := mailboxTestChunks(t, helpers.PageRich, "📥 Mail Received", "sender", "recipient", "now", "1", "subject", body, "")
	if len(chunks) < 2 || !strings.Contains(chunks[0], "subject") || strings.Count(strings.Join(chunks, ""), "邮") != 1200 {
		t.Fatal("mailbox did not paginate the complete body at the configured budget")
	}
	for _, page := range chunks {
		if err := helpers.CheckRichPageHTML(page, 500); err != nil {
			t.Fatal(err)
		}
	}
}

func mailboxTestChunks(t *testing.T, format helpers.PageFormat, firstLine, from, to, timestamp, id, subject, body, status string) []string {
	t.Helper()
	ts, _ := time.Parse(time.RFC3339, timestamp)
	source := mailboxSource{
		mailboxMessage: mailboxMessage{ID: id, From: from, To: to, Timestamp: ts, Subject: subject, Text: body},
		firstLine:      firstLine,
		receipt:        status == mailboxUnread,
	}
	cfg, _ := config.LoadAppConfig()
	pages, err := source.pages(0, 0, format, cfg.RichMaxRunes)
	if err != nil {
		t.Fatal(err)
	}
	chunks := make([]string, len(pages))
	for i, page := range pages {
		chunks[i] = page.HTML
		if source.receipt && i == len(pages)-1 {
			chunks[i] = mailboxUnreadHTML(chunks[i])
		}
	}
	return chunks
}

func mailboxTestMux(t *testing.T) (*http.ServeMux, *tgfake.Server, *stores.SessionStateStore) {
	t.Helper()
	dir := t.TempDir()
	t.Cleanup(setTestConfigDir(t, dir))
	pagingConfig(t, "{}")
	t.Cleanup(func() { config.UpdateAppConfigCache(config.AppConfig{}) })
	oldMailbox, oldArchive := mailbox, helpers.Archive
	mailbox = &mailboxStore{waiters: make(map[string][]chan []mailboxMessage)}
	mailbox.load()
	testArchive, err := archive.New(filepath.Join(dir, "mailbox-test.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	helpers.Archive = testArchive
	t.Cleanup(func() {
		helpers.Archive = oldArchive
		mailbox = oldMailbox
		testArchive.Close()
	})
	tg := tgfake.New(t)
	sessions := stores.NewSessionStateStore(dir)
	mux := http.NewServeMux()
	registerMailboxAPI(mux, &BotState{Bot: tg.Bot(t), SessionState: sessions})
	return mux, tg, sessions
}

func mailboxTestSend(t *testing.T, mux *http.ServeMux, from, to, subject, body string) string {
	t.Helper()
	form := url.Values{"from": {from}, "to": {to}, "subject": {subject}, "text": {body}}
	request := httptest.NewRequest(http.MethodPost, "/mailbox/send", strings.NewReader(form.Encode()))
	request.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	result := httptest.NewRecorder()
	mux.ServeHTTP(result, request)
	var response struct {
		OK bool   `json:"ok"`
		ID string `json:"id"`
	}
	if err := json.Unmarshal(result.Body.Bytes(), &response); result.Code != http.StatusOK || err != nil || !response.OK || response.ID == "" {
		t.Fatalf("send returned %d %s (%v)", result.Code, result.Body.String(), err)
	}
	return response.ID
}

func mailboxTestReceive(t *testing.T, mux *http.ServeMux, name, id, subject, body string) {
	t.Helper()
	result := httptest.NewRecorder()
	mux.ServeHTTP(result, httptest.NewRequest(http.MethodGet, "/mailbox/receive?name="+name, nil))
	var response struct{ Messages []mailboxMessage }
	if err := json.Unmarshal(result.Body.Bytes(), &response); result.Code != http.StatusOK || err != nil || len(response.Messages) != 1 {
		t.Fatalf("receive returned %d, messages=%d, error=%v", result.Code, len(response.Messages), err)
	}
	msg := response.Messages[0]
	if msg.ID != id || msg.Subject != subject || msg.Text != body || !msg.Read {
		t.Fatalf("receive did not return the complete read message: id=%q subject=%d bytes body=%d bytes read=%t", msg.ID, len(msg.Subject), len(msg.Text), msg.Read)
	}
	read := readAllLines(mailbox.readPath(name))
	if len(read) != 1 || read[0].ID != id || !read[0].Read || mailbox.hasUnread(name) {
		t.Fatal("the received message was not moved to the read mailbox")
	}
}

func mailboxTestHTML(call tgfake.Call) string {
	if rich, ok := call.Params["rich_message"].(map[string]any); ok {
		html, _ := rich["html"].(string)
		return html
	}
	html, _ := call.Params["text"].(string)
	return html
}

func TestMailboxReadReceipt(t *testing.T) {
	const routeChat = -1001234567890
	const returnedChat = routeChat
	const subject = "**TC10** receipt"
	const tail = "MAIL-TAIL<&>"
	const name = "mailbox-recipient"
	for _, tc := range []struct {
		name                          string
		length                        int
		legacy, repage, partial, fail bool
		route                         int64
	}{
		{name: "rich with changed route", length: 11300, route: -1001234567892},
		{name: "G2 same range with removed route", length: 11300, legacy: true},
		{name: "G2 suffix repagination", length: 18000, legacy: true, repage: true},
		{name: "incomplete delivery", length: 11300, partial: true, route: routeChat},
		{name: "original edit rejected", length: 11300, fail: true, route: routeChat},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mux, tg, _ := mailboxTestMux(t)
			if err := config.SaveRoutes(config.Routes{MailboxChatID: routeChat}); err != nil {
				t.Fatal(err)
			}
			var nextID atomic.Int32
			reply := func() tgfake.Reply {
				return tgfake.Sent(int(nextID.Add(1)))
			}
			rejectRich := func(html string) bool {
				return (tc.legacy || tc.partial) && strings.HasSuffix(html, mailboxUnread)
			}
			tg.On("sendRichMessage", func(p map[string]any) tgfake.Reply {
				if rejectRich(mailboxTestHTML(tgfake.Call{Params: p})) {
					return tgfake.Reply{Err: "RICH_MESSAGE_INVALID"}
				}
				return reply()
			})
			tg.On("sendMessage", func(map[string]any) tgfake.Reply {
				if tc.partial {
					return tgfake.Reply{Err: "MESSAGE_ID_INVALID"}
				}
				return reply()
			})
			if tc.fail {
				tg.On("editMessageText", func(map[string]any) tgfake.Reply {
					return tgfake.Reply{Err: "MESSAGE_ID_INVALID"}
				})
			}
			body := strings.Repeat("邮", tc.length) + "\n" + tail
			id := mailboxTestSend(t, mux, "sender", name, subject, body)
			sends := tg.Calls()
			accepted := make([]tgfake.Call, 0, len(sends))
			for _, call := range sends {
				if (call.Method == "sendRichMessage" && !rejectRich(mailboxTestHTML(call))) || (call.Method == "sendMessage" && !tc.partial) {
					accepted = append(accepted, call)
				}
			}
			messages := readAllLines(mailbox.unreadPath(name))
			if len(messages) != 1 || len(messages[0].TGMsgIDs) != len(accepted) {
				t.Fatalf("recorded messages or TG IDs mismatch: %d messages, %d accepted sends", len(messages), len(accepted))
			}
			page := messages[0].ReadPage
			if tc.partial {
				if len(accepted) != 1 || page != nil {
					t.Fatalf("partial send recorded a receipt or the wrong prefix length: %d sends, %+v", len(accepted), page)
				}
			} else {
				if len(accepted) < 2 || page == nil || page.ChatID != returnedChat || page.MessageID != len(accepted) || page.Legacy != tc.legacy {
					t.Fatalf("incorrect final coordinates or format: %d sends, %+v", len(accepted), page)
				}
				if tc.legacy && (tg.Count("sendMessage") > 1) != tc.repage {
					t.Fatalf("wrong number of G2 sends: %v", tg.Methods())
				}
				var delivered strings.Builder
				for i, call := range accepted {
					payload := mailboxTestHTML(call)
					last := i == len(accepted)-1
					if strings.Contains(payload, mailboxUnread) != last || strings.Contains(payload, mailboxReadLead) {
						t.Fatalf("unexpected status on page %d/%d", i+1, len(accepted))
					}
					if call.Method == "sendMessage" && (call.Params["rich_message"] != nil || helpers.CheckLegacyPageHTML(payload) != nil) {
						t.Fatalf("legacy page %d exceeds its budget or uses the wrong format", i+1)
					}
					if call.Method == "sendRichMessage" && (len(payload) > 32000 || utf8.RuneCountInString(payload) > 30000) {
						t.Fatalf("rich page %d exceeded its budget", i+1)
					}
					delivered.WriteString(payload)
				}
				if strings.Count(delivered.String(), "邮") != tc.length || !strings.Contains(page.HTMLPrefix, "MAIL-TAIL&lt;&amp;&gt;") {
					t.Fatal("delivery omitted or duplicated body text")
				}
				lastHTML := mailboxTestHTML(accepted[len(accepted)-1])
				if tc.legacy && !tgfake.MatchesHTML(accepted[len(accepted)-1].Params, page.HTMLPrefix+mailboxUnread) || !tc.legacy && lastHTML != page.HTMLPrefix+mailboxUnread {
					t.Fatal("stored prefix differs from the accepted wire payload")
				}
				readHTML := page.HTMLPrefix + mailboxReadLead + mailboxReadStamp
				if tc.legacy {
					if helpers.CheckLegacyPageHTML(readHTML) != nil {
						t.Fatal("the delivered ordinary HTML page did not reserve room for Read")
					}
				} else if !regexp.MustCompile(`🆔 #[0-9]+<br><hr/>$`).MatchString(page.HTMLPrefix) || len(readHTML) > 32000 ||
					utf8.RuneCountInString(readHTML) > 30000 {
					t.Fatal("the delivered rich prefix lost the archive ID or separator, or exceeds its Read budget")
				}
			}
			if err := config.SaveRoutes(config.Routes{MailboxChatID: tc.route}); err != nil {
				t.Fatal(err)
			}
			pagingConfig(t, `{"richMaxRunes":300}`)
			helpers.Archive = nil
			mailboxTestReceive(t, mux, name, id, subject, body)
			after := tg.Calls()[len(sends):]
			if tc.partial {
				if len(after) != 0 {
					t.Fatalf("partial delivery attempted a Telegram update: %v", tg.Methods())
				}
				return
			}
			if len(after) != 1 || after[0].Method != "editMessageText" {
				t.Fatalf("read requests %v did not contain exactly one edit", tg.Methods()[len(sends):])
			}
			edit := after[0]
			editHTML := mailboxTestHTML(edit)
			expectedPrefix := page.HTMLPrefix
			if tc.legacy {
				expectedPrefix = tgfake.Plain(expectedPrefix)
			}
			prefix, same := strings.CutPrefix(editHTML, expectedPrefix)
			chat := edit.Params["chat_id"]
			if chat != int64(returnedChat) {
				t.Fatalf("read edit used chat %v, want %d", chat, returnedChat)
			}
			if fmt.Sprint(edit.Params["message_id"]) != strconv.Itoa(page.MessageID) ||
				!same || !regexp.MustCompile(`^📭 Read — [0-9]{4}-[0-9]{2}-[0-9]{2} [0-9]{2}:[0-9]{2}$`).MatchString(prefix) ||
				(edit.Params["rich_message"] == nil) != tc.legacy {
				t.Fatalf("wrong read edit coordinates, format, or prefix: chat=%v message=%v", edit.Params["chat_id"], edit.Params["message_id"])
			}
		})
	}
}

func TestMailboxPageReservesReadBudget(t *testing.T) {
	for _, tc := range []struct {
		format helpers.PageFormat
		limit  int
	}{
		{helpers.PageRich, 500},
		{helpers.PageLegacy, 4096},
	} {
		t.Run(fmt.Sprint(tc.limit), func(t *testing.T) {
			mail := mailboxSource{mailboxMessage: mailboxMessage{Subject: "Reserve space"}, receipt: true}
			measure := func(html string) int {
				if tc.format == helpers.PageRich {
					html = helpers.FinalizeRichHTMLWithID(html, 9223372036854775807)
				}
				return utf8.RuneCountInString(html)
			}
			base := mail.assemblePage(helpers.SourcePage{End: len(mail.Subject)}, mail.Subject, "", 1, 1, tc.format)
			mail.Text = strings.Repeat("X", tc.limit-measure(base)+1)
			single, err := mail.renderPage(helpers.SourcePage{End: len(mail.Subject) + len(mail.Text)}, 1, 1, tc.format)
			if err != nil || measure(single) != tc.limit+1 || measure(mailboxUnreadHTML(single)) > tc.limit {
				t.Fatal("fixture must fit only in the Unread state")
			}
			pages, err := mail.pages(0, 0, tc.format, tc.limit)
			if err != nil || len(pages) < 2 {
				t.Fatalf("got %d pages, err=%v, want pagination for both states", len(pages), err)
			}
			for _, page := range pages {
				if measure(page.HTML) > tc.limit {
					t.Fatalf("a page exceeded the Read budget of %d", tc.limit)
				}
			}
		})
	}
}

type mailRPC struct {
	edits []*tg.MessagesEditMessageRequest
}

func (r *mailRPC) Invoke(_ context.Context, in bin.Encoder, out bin.Decoder) error {
	switch q := in.(type) {
	case *tg.MessagesEditMessageRequest:
		r.edits = append(r.edits, q)
		out.(*tg.UpdatesBox).Updates = &tg.Updates{}
	case *tg.UploadGetFileRequest:
		if q.Location.(*tg.InputDocumentFileLocation).ID != 77 {
			return tgerr.New(400, "FILE_REFERENCE_EXPIRED")
		}
		out.(*tg.UploadFileBox).File = &tg.UploadFile{Bytes: []byte("attachment bytes")}
	default:
		return telegram.ErrRejected
	}
	return nil
}

func TestMailboxReadReceiptOldJSON(t *testing.T) {
	_, server, _ := mailboxTestMux(t)
	b := server.Bot(t)
	rpc := new(mailRPC)
	b.Client = tg.NewClient(rpc)
	mux := http.NewServeMux()
	registerMailboxAPI(mux, &BotState{Bot: b})
	// The basic group reaches mailRPC directly, so a stray edit of the
	// old message cannot disappear behind an unsupported channel lookup.
	const chatID = -91
	if err := config.SaveRoutes(config.Routes{MailboxChatID: chatID}); err != nil {
		t.Fatal(err)
	}
	var old mailboxMessage
	if err := json.Unmarshal([]byte(`{"id":"old","from":"sender","to":"receiver","subject":"legacy","text":"old body","rich":true,"tg_msg_ids":[7,8]}`), &old); err != nil {
		t.Fatal(err)
	}
	mailbox.appendToUnread(old.To, old)
	mailboxTestReceive(t, mux, old.To, old.ID, old.Subject, old.Text)
	if len(rpc.edits) != 0 {
		t.Fatal("old text was edited without read coordinates")
	}
	// A late last page finds the message in read.jsonl, even before an earlier mapping.
	p := telegram.PendingSend{ChatID: chatID, MsgID: 38, Owner: telegram.Owner{Kind: "mail", Recipient: old.To, MailID: "late", Page: 1, End: 2}, Payload: telegram.Payload{Rich: true, Text: "tail" + mailboxSepRich + mailboxUnread}}
	if err := mailbox.appendToUnread(old.To, mailboxMessage{ID: "late", To: old.To}); err != nil {
		t.Fatal(err)
	}
	<-mailbox.receive(old.To)
	if err := mailbox.complete(b, p); err != nil {
		t.Fatal(err)
	}
	p.MsgID, p.Owner.Page = 36, 0
	if err := mailbox.complete(b, p); err != nil {
		t.Fatal(err)
	}
	rows := mailbox.inbox(old.To, 2)
	if len(rows) != 2 || !rows[0].Read || fmt.Sprint(rows[0].TGMsgIDs) != "[36 38]" || rows[1].ID != "old" || len(rpc.edits) != 1 || telegram.InputChat(rpc.edits[0].Peer) != chatID || rpc.edits[0].ID != 38 || !strings.HasPrefix(rpc.edits[0].RichMessage.(*tg.InputRichMessageHTML).HTML, "tail"+mailboxSepRich+mailboxReadLead) {
		t.Fatal("late page patched the wrong mail or edited the wrong body")
	}
	for _, n := range []int64{77, 78} {
		fid, err := fileid.EncodeFileID(fileid.FromDocument(&tg.Document{ID: n, DCID: 2, AccessHash: 88}))
		if err != nil {
			t.Fatal(err)
		}
		msg := mailboxMessage{ID: fmt.Sprint(n), To: old.To, FileID: fid, FileName: "report.txt", TGMsgIDs: []int{21, 22}}
		if err = mailbox.appendToUnread(old.To, msg); err != nil {
			t.Fatal(err)
		}
		if err = editTGReadReceipt(b, msg, chatID); err != nil {
			t.Fatal(err)
		}
		if last := rpc.edits[len(rpc.edits)-1]; last.ID != 22 || !strings.Contains(last.Message, mailboxReadLead) {
			t.Fatal("attachment caption missing")
		}
		before, _ := os.ReadFile(mailbox.unreadPath(old.To))
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, httptest.NewRequest("GET", "/mailbox/download?id="+msg.ID, nil))
		after, _ := os.ReadFile(mailbox.unreadPath(old.To))
		if string(before) != string(after) || n == 77 && (w.Code != 200 || w.Body.String() != "attachment bytes") || n == 78 && w.Code != 500 {
			t.Fatal("attachment download changed storage or returned incorrect bytes/status")
		}
	}
}

func TestMailboxAllRoutesPaginateLongSubject(t *testing.T) {
	mux, tg, sessions := mailboxTestMux(t)
	const channel, sender, receiver = -1001234567890, -1001234567891, -1001234567892
	var nextID atomic.Int32
	tg.On("sendRichMessage", func(p map[string]any) tgfake.Reply {

		return tgfake.Sent(int(nextID.Add(1)))
	})
	if err := config.SaveRoutes(config.Routes{MailboxChatID: channel, NameRouteMap: map[string]config.NameRoute{
		"sender": {ChatID: sender, TopicID: 2}, "receiver": {ChatID: receiver, TopicID: 3},
	}}); err != nil {
		t.Fatal(err)
	}
	sessions.Add("sender-session", "%1@/tmp/mailbox-fixture.sock", "/work", "")
	sessions.Add("receiver-session", "%2@/tmp/mailbox-fixture.sock", "/work", "")
	sessions.SetName("sender-session", "sender")
	sessions.SetName("receiver-session", "receiver")
	subject := "SUBJECT-START" + strings.Repeat("题", 13500) + "SUBJECT-END"
	mailboxTestSend(t, mux, "sender", "receiver", subject, "**BODY-START** then BODY-END")
	calls := tg.Calls()
	for _, route := range []struct {
		chat, thread int
		firstLine    string
	}{
		{channel, 0, "<details>"},
		{sender, 2, "📤 Mail Sent"},
		{receiver, 3, "📥 Mail Received"},
	} {
		var delivered strings.Builder
		count := 0
		for _, call := range calls {
			if fmt.Sprint(call.Params["chat_id"]) != strconv.Itoa(route.chat) {
				continue
			}
			payload := mailboxTestHTML(call)
			if call.Method != "sendRichMessage" || len(payload) > 32000 || utf8.RuneCountInString(payload) > 30000 ||
				(route.thread != 0 && fmt.Sprint(call.Params["message_thread_id"]) != strconv.Itoa(route.thread)) ||
				(count == 0 && !strings.HasPrefix(payload, route.firstLine)) {
				t.Fatalf("wrong payload or coordinates for route %+v page %d", route, count+1)
			}
			count++
			delivered.WriteString(payload)
		}
		joined := delivered.String()
		if count < 2 || strings.Count(joined, "题") != 13500 ||
			strings.Index(joined, "SUBJECT-START") < 0 || strings.Index(joined, "SUBJECT-END") < strings.Index(joined, "SUBJECT-START") ||
			!strings.Contains(joined, "<b>BODY-START</b> then BODY-END") ||
			strings.Index(joined, "BODY-START") < strings.Index(joined, "SUBJECT-END") ||
			strings.Contains(joined, mailboxUnread) != (route.chat == channel) {
			t.Fatalf("route %+v did not deliver the entire subject, body, and applicable status in order", route)
		}
	}
}
