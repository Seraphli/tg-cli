package helpers

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/Seraphli/tg-cli/internal/archive"
	"github.com/Seraphli/tg-cli/internal/logger"
	"github.com/Seraphli/tg-cli/internal/notify"
	"github.com/Seraphli/tg-cli/internal/telegram"
	"github.com/gotd/td/bin"
	gotd "github.com/gotd/td/telegram"
	"github.com/gotd/td/tg"
	"github.com/gotd/td/tgerr"
)

// Fix 22: FinalizeRichHTML applies the exact send-time transforms (collapse header metadata into a
// <details> block, then convert body newlines to <br>) that the rich senders apply, so a logged body
// equals what was sent. Same function + same input on both the send and the log path → they match.
func TestFinalizeRichHTML(t *testing.T) {
	in := "💬 Update\n📂 /p\n📟 %1@s\n📊 Context: 9%\n\nStep 1\nStep 2"
	got := FinalizeRichHTML(in)
	if !strings.Contains(got, "<details><summary>📋 C:9%</summary>") {
		t.Errorf("header metadata should be collapsed into a <details> block; got=%q", got)
	}
	if !strings.Contains(got, "Step 1<br>Step 2") {
		t.Errorf("body newlines should be converted to <br>; got=%q", got)
	}
	if strings.Contains(got, "\n") {
		t.Errorf("no bare newlines should remain in the finalized rich HTML; got=%q", got)
	}
	if FinalizeRichHTML(in) != got {
		t.Errorf("FinalizeRichHTML must be deterministic for the same input")
	}
}

func TestRuntimeSelectionHeaders(t *testing.T) {
	render := func(p HookPayload) string {
		return FinalizeRichHTMLWithID(notify.BuildNotificationText(notify.NotificationData{
			Event: "Stop", Project: "demo", TmuxTarget: "%3", Runtime: p.DirectRuntime(nil), ContextUsedPct: -1,
		}), 42)
	}
	for _, selection := range []struct{ model, name, level, title, expanded string }{
		{"big-pickle", "", "low", "big-pickle L", "big-pickle"},
		{"big-pickle", "Big Pickle", "low", "Big Pickle L", "Big Pickle"},
		{"deepseek-v4.1-flash-free", "", "high", "deepseek-v4.1-fla… H", "deepseek-v4.1-flash-free"},
		{"deepseek-v4.1-flash-free", "DeepSeek V4.1 Flash Free", "high", "DeepSeek V4.1 Fla… H", "DeepSeek V4.1 Flash Free"},
	} {
		model, _ := json.Marshal(selection.model)
		level, _ := json.Marshal(selection.level)
		p := HookPayload{Backend: "pi", Model: model, ThinkingLevel: level, PermissionMode: json.RawMessage(`"plan"`)}
		if selection.name != "" {
			p.ModelName, _ = json.Marshal(selection.name)
		}
		got := render(p)
		if !utf8.ValidString(got) || !strings.Contains(got, "<summary>📋 "+selection.title+"</summary>") ||
			!strings.Contains(got, "🤖 Model: "+selection.expanded+" · Effort: "+selection.level+"<br>") || strings.Contains(got, "🔒") {
			t.Fatalf("Pi selection %s lost full model or level: %s", selection.model, got)
		}
	}
	got := render(HookPayload{Backend: "agy", AGYRuntime: notify.RuntimeInfo{
		Model: "Gemini 4 Neon (XHigh)", Effort: "xhigh", PermissionMode: "acceptEdits",
	}})
	if !strings.Contains(got, "<summary>📋 Gemini 4 Neon xH</summary>") ||
		!strings.Contains(got, "🤖 Model: Gemini 4 Neon (XHigh) · Effort: xhigh<br>🔒 Permission Mode: acceptEdits<br></details>") {
		t.Fatalf("AGY lost display name, effort or permission: %s", got)
	}
}

func TestFinalizeRichHTMLRunStatus(t *testing.T) {
	const usage = "25% (16.0k/64.0k)"
	const metadata = "📂 demo<br>📟 %3<br>"
	for _, tc := range []struct {
		name, event, agent, cli, body string
		interrupted                   bool
		page, total, pct              int
	}{
		{"run_error", "AgentError", "demo", "codex", "<p>Provider connection closed.</p>", false, 1, 2, 25},
		{"interrupted", "AgentInterrupted", "", "pi", "<p>⏹ pi run interrupted</p>", false, 0, 0, -1},
		{"retrying", "Message", "demo", "pi", "<p>Partial answer before retry.</p>", true, 2, 2, -1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			raw := notify.BuildNotificationText(notify.NotificationData{
				Event: tc.event, AgentName: tc.agent, Project: "demo", TmuxTarget: "%3", CLICommand: tc.cli,
				Body: tc.body, Interrupted: tc.interrupted, Page: tc.page, TotalPages: tc.total,
				ContextUsedPct: tc.pct, ContextUsedTokens: 16000, ContextWindowSize: 64000,
			})
			title, _, _ := strings.Cut(raw, "\n")
			summary, details := "📋 Session", metadata
			if tc.pct >= 0 {
				summary = "📋 C:" + usage
				details += "📊 Context: " + usage + "<br>"
			}
			want := title + "<details><summary>" + summary + "</summary>🆔 #42<br>" +
				details + "🖥 " + tc.cli + "<br></details>" + tc.body
			if got := FinalizeRichHTMLWithID(raw, 42); got != want {
				t.Fatalf("rich notification = %q, want %q", got, want)
			}
		})
	}
}

func TestFinalizeRichHTMLDoesNotCollapsePlainWarnings(t *testing.T) {
	const warning = "⚠️ Partly injected [sample] (1 of 3)"
	for _, body := range []string{
		"📟 %3\n──────\n📂 /work/archive\n──────",         // Receipt layout.
		"📂 /work/archive\nAttempted to send this path.", // Title gate check with a folder-like body line.
	} {
		in := warning + "\n" + body
		if got, want := FinalizeRichHTMLWithID(in, 42), strings.ReplaceAll(in, "\n", "<br>"); got != want {
			t.Errorf("plain warning = %q, want %q", got, want)
		}
	}
}

// Fix 21: exponential backoff (1,2,4,8,16s) capped at 30s, no attempt limit (plateaus at 30s).
func TestNetworkRetryBackoff(t *testing.T) {
	cases := map[int]time.Duration{
		1:   1 * time.Second,
		2:   2 * time.Second,
		3:   4 * time.Second,
		4:   8 * time.Second,
		5:   16 * time.Second,
		6:   30 * time.Second,
		10:  30 * time.Second,
		100: 30 * time.Second,
	}
	for attempt, want := range cases {
		if got := networkRetryBackoff(attempt); got != want {
			t.Errorf("networkRetryBackoff(%d) = %v, want %v", attempt, got, want)
		}
	}
}

func newTempArchive(t *testing.T) *archive.Archive {
	t.Helper()
	a, err := archive.New(filepath.Join(t.TempDir(), "messages.db"))
	if err != nil {
		t.Fatalf("archive.New: %v", err)
	}
	t.Cleanup(func() { a.Close() })
	return a
}

// FinalizeRichHTMLWithID injects the 🆔 line for a positive id; id 0 (and the plain FinalizeRichHTML used
// by the logger call sites) must not.
func TestFinalizeRichHTMLWithID(t *testing.T) {
	in := "🟢 Idle\n📂 /p\n📊 Context: 5%\n\nbody"
	if got := FinalizeRichHTMLWithID(in, 12); !strings.Contains(got, "🆔 #12") {
		t.Errorf("expected 🆔 #12 in %q", got)
	}
	if got := FinalizeRichHTMLWithID(in, 0); strings.Contains(got, "🆔") {
		t.Errorf("id 0 should have no 🆔 line: %q", got)
	}
	if got := FinalizeRichHTML(in); strings.Contains(got, "🆔") {
		t.Errorf("FinalizeRichHTML should have no 🆔 line: %q", got)
	}
}

// FinalizeRichHTMLWithID fills the ArchiveIDPlaceholder with 🆔 #<id> (id>0), and removes it plus a
// leading newline when there is no id — for non-session headers (e.g. mailbox) to carry the archive ID.
func TestFinalizeRichHTMLWithID_Placeholder(t *testing.T) {
	const literal = "begin tgcli-archive-id end"
	in := "<details><summary>📬 From: a → b</summary>\n🔖 hex123\n" + ArchiveIDPlaceholder + "\n</details>\nSubject: " + literal
	withID := FinalizeRichHTMLWithID(in, 7)
	if !strings.Contains(withID, "🆔 #7") {
		t.Errorf("expected 🆔 #7 from placeholder, got %q", withID)
	}
	if strings.Contains(withID, ArchiveIDPlaceholder) {
		t.Errorf("placeholder must be replaced, got %q", withID)
	}
	if !strings.Contains(withID, literal) {
		t.Errorf("positive ID must preserve the literal text, got %q", withID)
	}
	noID := FinalizeRichHTMLWithID(in, 0)
	if strings.Contains(noID, ArchiveIDPlaceholder) || strings.Contains(noID, "🆔") {
		t.Errorf("id 0 must drop the placeholder line and add no 🆔, got %q", noID)
	}
	if !strings.Contains(noID, literal) {
		t.Errorf("id 0 must preserve the literal text, got %q", noID)
	}
	// The dropped placeholder must not leave a stray blank line inside the details block.
	if strings.Contains(noID, "🔖 hex123<br><br>") {
		t.Errorf("id 0 left a blank line where the placeholder was, got %q", noID)
	}
}

// resolveReservation: a non-zero reservedID is returned unchanged (never re-reserved, M1); a nil Archive
// or a skip condition (chatID==0, non-text) returns 0; and none of these leak a message row.
func TestResolveReservation(t *testing.T) {
	Archive = nil
	if got := resolveReservation(0, 123, true); got != 0 {
		t.Errorf("nil Archive resolveReservation = %d, want 0", got)
	}
	a := newTempArchive(t)
	Archive = a
	defer func() { Archive = nil }()
	if got := resolveReservation(7, 123, true); got != 7 {
		t.Errorf("resolveReservation(7,...) = %d, want 7 (unchanged, no re-reserve)", got)
	}
	if got := resolveReservation(0, 0, true); got != 0 {
		t.Errorf("chatID==0 should skip, got %d", got)
	}
	if got := resolveReservation(0, 123, false); got != 0 {
		t.Errorf("non-text payload should skip, got %d", got)
	}
	// None of the above reserved a row, so the first genuine reserve returns id 1.
	if id, err := a.ReserveSend(123); err != nil || id != 1 {
		t.Errorf("first genuine ReserveSend = (%d,%v), want (1,nil) — a skip/reuse leaked a row", id, err)
	}
}

type floodRPC struct {
	first  time.Time
	random int64
	calls  int
	secret string
	rich   bool
}

func (r *floodRPC) Invoke(_ context.Context, in bin.Encoder, out bin.Decoder) error {
	r.calls++
	var id int64
	var rich tg.InputRichMessageClass
	switch req := in.(type) {
	case *tg.MessagesSendMessageRequest:
		id = req.RandomID
		rich = req.RichMessage
	case *tg.MessagesEditMessageRequest:
		rich = req.RichMessage
	default:
		return telegram.ErrRejected
	}
	if (rich != nil) != r.rich {
		return telegram.ErrRejected
	}
	if r.calls == 1 {
		r.first = time.Now()
		r.random = id
		return fmt.Errorf("%s %s: %w", r.secret, url.QueryEscape(r.secret), tgerr.New(420, "FLOOD_WAIT_6"))
	}
	if id != r.random || time.Since(r.first) < 6*time.Second {
		return telegram.ErrRejected
	}
	out.(*tg.UpdatesBox).Updates = &tg.UpdateShortSentMessage{ID: 531}
	return nil
}

func TestRetryTelegramFloodRPC(t *testing.T) {
	log := filepath.Join(t.TempDir(), "bot.log")
	logger.Init(log, true)
	defer logger.Init(os.DevNull, false)
	const secret = "123456:test/sensitive+value"
	failure := errors.New(secret + " " + url.QueryEscape(secret))
	telegram.LogReconnect(gotd.ConnDeadEvent{Kind: gotd.ConnKindData, Err: failure})
	telegram.LogReconnect(gotd.ConnDeadEvent{Kind: gotd.ConnKindPrimary, Err: context.Canceled})
	telegram.LogReconnect(gotd.ConnDeadEvent{Kind: gotd.ConnKindPrimary, Err: failure})
	const chat = -100
	msg := telegram.MessageAt(chat, 531)
	var wg sync.WaitGroup
	for i := range 5 {
		wg.Go(func() {
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			rpc := &floodRPC{rich: i >= 2, secret: secret}
			b := telegram.NewClient(ctx, t.TempDir(), 71, tg.NewUpdateDispatcher())
			b.Client = tg.NewClient(b.Debug(secret).Handle(rpc))
			if err := b.OpenPending(ctx); err != nil {
				t.Error(err)
				return
			}
			defer b.ClosePending()
			backoff := NewFloodBackoffStore()
			b.OnFlood = backoff.Set
			var err error
			switch i {
			case 0:
				_, err = RetrySend(b, chat, "hello")
			case 1:
				err = RetryEdit(b, msg, "hello")
			case 2:
				body := `<pre>base_url="https://example.invalid/v1" mode="local"</pre>`
				_, err = RetrySendRich(b, chat, body, RichSendOpts{})
			default:
				err = RetryEditRich(b, msg, "<b>hello</b>", RichSendOpts{NoFloodRetry: i == 4})
			}
			if !backoff.InBackoff(chat, rpc.first.Add(5900*time.Millisecond)) {
				t.Errorf("operation %d lost deadline", i)
			}
			if i == 4 {
				if wait, ok := FloodWait(err); !ok || wait != 6*time.Second || rpc.calls != 1 || time.Since(rpc.first) >= 5*time.Second {
					t.Error("NoFloodRetry did not return immediately")
				}
			} else if err != nil || rpc.calls != 2 {
				t.Errorf("operation %d calls=%d err=%v", i, rpc.calls, err)
			}
		})
	}
	wg.Wait()
	data, err := os.ReadFile(log)
	if err != nil || strings.Count(string(data), "Telegram primary reconnect:") != 1 || !strings.Contains(string(data), "category=flood") || strings.Contains(string(data), secret) || strings.Contains(string(data), url.QueryEscape(secret)) {
		t.Fatal("missing or unsafe flood or reconnect logs")
	}

	var accepted int
	for _, line := range strings.Split(string(data), "\n") {
		_, raw, ok := strings.Cut(line, "TG API: ")
		if !ok {
			continue
		}
		var event struct {
			Method  string
			OK      bool
			Request struct {
				ChatID int64                 `json:"chat_id"`
				Rich   struct{ HTML string } `json:"rich_message"`
			}
			Result struct {
				ID int `json:"message_id"`
			}
		}
		if err := json.Unmarshal([]byte(raw), &event); err != nil {
			t.Fatalf("invalid RPC receipt: %v", err)
		}
		if strings.Contains(raw, "example.invalid") {
			t.Fatal("URL leaked into RPC receipt")
		}
		if event.Method == "sendRichMessage" && event.OK {
			accepted++
			if event.Request.ChatID != chat || event.Result.ID != 531 || !strings.Contains(event.Request.Rich.HTML, `base_url="[redacted]" mode="local"`) {
				t.Fatal("quoted URL redaction damaged rich receipt")
			}
		}
	}
	if accepted != 1 {
		t.Fatalf("expected one successful rich receipt, got %d", accepted)
	}
}

// editArchiveID skips (returns 0, creates no row) for a nonnumeric message id, chatID==0, a nonpositive
// tg msg id, a markup-only payload, or a nil Archive; a valid edit mints the FIRST id (proving the skips
// created nothing).
func TestEditArchiveIDSkip(t *testing.T) {
	a := newTempArchive(t)
	Archive = a
	defer func() { Archive = nil }()
	cases := []struct {
		name   string
		msgID  string
		chatID int64
		isText bool
	}{
		{"nonnumeric msg id", "inline123", 55, true},
		{"zero chat id", "10", 0, true},
		{"zero tg msg id", "0", 55, true},
		{"negative tg msg id", "-4", 55, true},
		{"markup-only (non-text)", "10", 55, false},
	}
	for _, tc := range cases {
		if got := editArchiveID(tc.msgID, tc.chatID, tc.isText); got != 0 {
			t.Errorf("%s: editArchiveID = %d, want 0", tc.name, got)
		}
	}
	Archive = nil
	if got := editArchiveID("10", 55, true); got != 0 {
		t.Errorf("nil Archive editArchiveID = %d, want 0", got)
	}
	Archive = a
	if got := editArchiveID("999", 55, true); got != 1 {
		t.Errorf("valid editArchiveID = %d, want 1 — a skip leaked a row", got)
	}
}

type lateReceiptRPC struct {
	mu     sync.Mutex
	writes []int64
	second chan struct{}
}

func (r *lateReceiptRPC) Invoke(ctx context.Context, in bin.Encoder, out bin.Decoder) error {
	req, ok := in.(*tg.MessagesSendMessageRequest)
	if !ok {
		return fmt.Errorf("unexpected %T", in)
	}
	reply, ok := req.ReplyTo.(*tg.InputReplyToMessage)
	if !ok || reply.ReplyToMsgID != 12 {
		return errors.New("wrong topic")
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.writes = append(r.writes, req.RandomID)
	switch len(r.writes) {
	case 1:
		return io.ErrUnexpectedEOF
	case 2:
		return tgerr.New(400, "RANDOM_ID_DUPLICATE")
	case 3:
		close(r.second)
		out.(*tg.UpdatesBox).Updates = &tg.UpdateShortSentMessage{ID: 93}
		return nil
	default:
		return errors.New("unexpected replay")
	}
}

func TestLateMessageIDDoesNotBlockTopic(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "messages.db")
	a, err := archive.New(path)
	if err != nil {
		t.Fatal(err)
	}
	previous := Archive
	Archive = a
	defer func() { Archive = previous; a.Close() }()
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	rpc := &lateReceiptRPC{second: make(chan struct{})}
	ctx := t.Context()
	open := func() *telegram.Client {
		b := telegram.NewClient(ctx, dir, 71, tg.NewUpdateDispatcher())
		b.Client = tg.NewClient(rpc)
		if err := b.OpenPending(ctx); err != nil {
			t.Fatal(err)
		}
		return b
	}
	recoverRows := func(b *telegram.Client) func() {
		run, cancel := context.WithCancel(ctx)
		done := make(chan struct{})
		go func() {
			defer close(done)
			b.RunRecovery(run, func(_ context.Context, p telegram.PendingSend) error { return CompletePrepared(b, p) })
		}()
		return func() { cancel(); <-done }
	}
	await := func(ok func() bool, reason string) {
		t.Helper()
		deadline := time.After(4 * time.Second)
		for !ok() {
			select {
			case <-deadline:
				t.Fatal(reason)
			case <-time.After(10 * time.Millisecond):
			}
		}
	}
	first := open()
	other := telegram.NewClient(ctx, dir, 71, tg.NewUpdateDispatcher())
	if err := other.OpenPending(ctx); err == nil {
		other.ClosePending()
		t.Fatal("two processes can own pending rows")
	}
	opts := RichSendOpts{TopicID: 12}
	result := make(chan error, 1)
	go func() {
		id, err := RetrySendRich(first, -45, "Task Completed", opts)
		if id != 0 {
			err = fmt.Errorf("unconfirmed id %d", id)
		}
		result <- err
	}()
	var pending *telegram.PendingError
	select {
	case err := <-result:
		if !errors.As(err, &pending) {
			t.Fatalf("expected pending delivery, got %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("first send blocked the topic waiting for a mapping")
	}
	key := pending.RandomID
	stop := recoverRows(first)
	await(func() bool {
		p, err := first.Pending(ctx, key)
		return err == nil && p.MsgID == 0 && p.NextAttempt == nil
	}, "duplicate was not parked")
	stop()
	original, err := first.Pending(ctx, key)
	if err != nil {
		t.Fatal(err)
	}
	first.ClosePending()

	second := open()
	stop = recoverRows(second)
	go func() {
		id, err := RetrySendRich(second, -45, "Update", opts)
		if err == nil && id != 93 {
			err = fmt.Errorf("unexpected second id %d", id)
		}
		result <- err
	}()
	select {
	case <-rpc.second:
	case <-time.After(2 * time.Second):
		t.Fatal("second request did not reach Telegram before first mapping")
	}
	select {
	case err := <-result:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("second send blocked on first mapping")
	}
	stop()
	checkArchive := func(id int64, msg, count int) {
		t.Helper()
		var got, n int
		err := db.QueryRow(`SELECT tg_msg_id,(SELECT count(*) FROM operations WHERE msg_id=messages.id AND op='send') FROM messages WHERE id=? AND chat_id=-45`, id).Scan(&got, &n)
		if err != nil || got != msg || n != count {
			t.Fatalf("archive %d: got (%d,%d), want (%d,%d), err=%v", id, got, n, msg, count, err)
		}
	}
	var nextID int64
	if err := db.QueryRow("SELECT id FROM messages WHERE tg_msg_id=93 AND chat_id=-45").Scan(&nextID); err != nil {
		t.Fatal(err)
	}
	checkArchive(original.ArchiveID, 0, 0)
	checkArchive(nextID, 93, 1)
	if err := second.Confirm(ctx, key+1, 99); err != nil {
		t.Fatal(err)
	}
	if p, err := second.Pending(ctx, key); err != nil || p.MsgID != 0 || p.NextAttempt != nil {
		t.Fatal("unrelated update woke parked send")
	}
	for range 2 {
		if err := second.Confirm(ctx, key, 90); err != nil {
			t.Fatal(err)
		}
	}
	if err := second.Confirm(ctx, key, 93); err == nil {
		t.Fatal("conflicting mapping accepted")
	}
	// Simulate an exit after the archive commit but before pending cleanup.
	p, err := second.Pending(ctx, key)
	if err != nil || p.MsgID != 90 {
		t.Fatal("lost durable receipt")
	}
	if err := CompletePrepared(second, p); err != nil {
		t.Fatal(err)
	}
	second.ClosePending()

	third := open()
	defer third.ClosePending()
	stop = recoverRows(third)
	defer stop()
	await(func() bool { _, err := third.Pending(ctx, key); return errors.Is(err, sql.ErrNoRows) }, "confirmed send was not retired")
	if err := third.Confirm(ctx, key, 90); err != nil {
		t.Fatal(err)
	}
	checkArchive(original.ArchiveID, 90, 1)
	checkArchive(nextID, 93, 1)
	rpc.mu.Lock()
	defer rpc.mu.Unlock()
	if len(rpc.writes) != 3 || rpc.writes[0] != key || rpc.writes[1] != key || rpc.writes[2] == key {
		t.Fatalf("unexpected logical sends %v", rpc.writes)
	}
}
