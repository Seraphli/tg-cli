package cmd

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Seraphli/tg-cli/cmd/stores"
	"github.com/Seraphli/tg-cli/cmd/types"
	"github.com/Seraphli/tg-cli/internal/tgfake"
	tele "gopkg.in/telebot.v3"
)

// D4(a) end-to-end: when Stop installs the authoritative last_assistant_message onto a PARTIAL stream
// entry, the Stop flush must send the COMPLETE text (via the real render+send path), never the partial
// fragment — this is the Stop/MD truncation fix through a fake Bot API transport.
func TestStopFlush_RendersAuthoritativeFullText(t *testing.T) {
	var bodies []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		bodies = append(bodies, string(b))
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"ok":true,"result":{"message_id":555,"chat":{"id":1}}}`)
	}))
	defer srv.Close()

	bot, err := tele.NewBot(tele.Settings{Token: "test", URL: srv.URL, Offline: true, Client: srv.Client()})
	if err != nil {
		t.Fatalf("NewBot: %v", err)
	}
	// The dual-FIFO stop flush enqueues its render op onto the Message FIFO and touches MsgIDMap on the
	// op path, so both must be initialized or flushSession nil-panics (S3/S14 setup fix).
	bs := &types.BotState{Bot: bot, Streams: stores.NewStreamStore(), MessageQueue: stores.NewSessionEventStore(), MsgIDMap: stores.NewMsgIDMap(), CompactTools: stores.NewCompactToolStore()}
	sid := "sess-trunc"

	// A partial MD stream: one delta, NOT final (incomplete) — the truncation scenario.
	bs.Streams.AppendDelta(sid, stores.StreamMeta{MessageID: "m1", ChatID: 1}, 0, "partial fragment incomplete", false)
	// Stop arrives with the complete authoritative text.
	if got := bs.Streams.FinalizeLastWithText(sid, "the complete authoritative assistant reply"); got != stores.FinalizeExisting {
		t.Fatalf("FinalizeLastWithText = %v, want FinalizeExisting", got)
	}

	streamFlush(bs, sid, true)

	joined := strings.Join(bodies, "\n")
	if !strings.Contains(joined, "complete authoritative assistant reply") {
		t.Fatalf("Stop flush did not send the full authoritative text; sent=%q", joined)
	}
	if strings.Contains(joined, "partial fragment incomplete") {
		t.Errorf("Stop flush sent the PARTIAL text (truncation bug not fixed); sent=%q", joined)
	}
}

// newFakeStopBot returns a fake Bot API transport that records every send/edit request body, plus a live
// telebot handle wired to it. Used to count the terminal-outcome messages the Stop path produces.
func newFakeStopBot(t *testing.T, bodies *[]string) (*tele.Bot, func()) {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		*bodies = append(*bodies, string(b))
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"ok":true,"result":{"message_id":556,"chat":{"id":1}}}`)
	}))
	bot, err := tele.NewBot(tele.Settings{Token: "test", URL: srv.URL, Offline: true, Client: srv.Client()})
	if err != nil {
		srv.Close()
		t.Fatalf("NewBot: %v", err)
	}
	return bot, srv.Close
}

// runStopTerminal drives the S10 Stop terminal state machine (register.go PreToolUse/Stop) at the store/op
// level: install the authoritative body, then either sync-Dispatch a msg:stop-direct send (FinalizeNoEntry +
// non-empty body) or run the single SYNC stop render op — every branch ends in MarkStopped. This mirrors the
// register.go Stop CC branch WITHOUT the full interactive hook pipeline (the drain/wait/grace is gone in S10).
func runStopTerminal(bs *BotState, sessionID, body string) {
	if bs.Streams.FinalizeLastWithText(sessionID, body) == stores.FinalizeNoEntry && body != "" {
		bs.MessageQueue.Dispatch(sessionID, "msg:stop-direct", func() error {
			sendEventNotification(bs, &tele.Chat{ID: 1}, "1", sessionID, "Stop", "", "", "", body, "", "", 0)
			return nil
		})
		bs.Streams.MarkStopped(sessionID)
		return
	}
	streamFlush(bs, sessionID, true)
}

// S14h Stop terminal (S10, no-grace): the OLD stopMDGrace/AwaitEntryOrStop late-MD wait was DELETED, so this
// asserts the new terminal outcomes directly — (1) FinalizeNoEntry + non-empty body sends EXACTLY ONE
// msg:stop-direct message and ends MarkStopped; (2) a no-text Stop sends nothing and still MarkStopped; (3) an
// INCOMPLETE last entry is force-finalized + rendered ONCE and ends MarkStopped.
func TestStopTerminal_NoGrace(t *testing.T) {
	newBS := func(bot *tele.Bot) *BotState {
		return &types.BotState{Bot: bot, Streams: stores.NewStreamStore(),
			MessageQueue: stores.NewSessionEventStore(), MsgIDMap: stores.NewMsgIDMap(), CompactTools: stores.NewCompactToolStore(),
			SessionState: stores.NewSessionStateStore(t.TempDir())}
	}
	// isStopped reads the session's terminal Stopped flag under DataMu (no public accessor exists; the field
	// is exported so the cmd package can read it — this asserts the S10 "every branch ends MarkStopped" guarantee).
	isStopped := func(bs *BotState, sid string) bool {
		ss := bs.Streams.Session(sid)
		ss.DataMu.Lock()
		defer ss.DataMu.Unlock()
		return ss.Stopped
	}

	t.Run("NoEntry+body: exactly one direct send + MarkStopped", func(t *testing.T) {
		var bodies []string
		bot, closeFn := newFakeStopBot(t, &bodies)
		defer closeFn()
		bs := newBS(bot)
		sid := "sess-direct"
		body := "the complete authoritative reply after the tool"
		// No stream entry exists → FinalizeNoEntry; a non-empty body must direct-send ONCE.
		if got := bs.Streams.FinalizeLastWithText(sid, body); got != stores.FinalizeNoEntry {
			t.Fatalf("FinalizeLastWithText = %v, want FinalizeNoEntry", got)
		}
		runStopTerminal(bs, sid, body)
		if len(bodies) != 1 {
			t.Fatalf("expected EXACTLY ONE direct-send message, got %d: %q", len(bodies), bodies)
		}
		if !strings.Contains(bodies[0], "complete authoritative reply after the tool") {
			t.Errorf("direct-send must carry the full authoritative body; got %q", bodies[0])
		}
		if !isStopped(bs, sid) {
			t.Fatal("Stop terminal must MarkStopped after the direct send")
		}
	})

	t.Run("no-text Stop: nothing sent + MarkStopped", func(t *testing.T) {
		var bodies []string
		bot, closeFn := newFakeStopBot(t, &bodies)
		defer closeFn()
		bs := newBS(bot)
		sid := "sess-notext"
		// No entry and an EMPTY body → FinalizeSkipped, no direct send, still MarkStopped via the render path.
		runStopTerminal(bs, sid, "")
		if len(bodies) != 0 {
			t.Fatalf("no-text Stop must send NOTHING, got %d: %q", len(bodies), bodies)
		}
		if !isStopped(bs, sid) {
			t.Fatal("no-text Stop must still MarkStopped")
		}
	})

	t.Run("incomplete last entry: force-finalized + rendered once + MarkStopped", func(t *testing.T) {
		var bodies []string
		bot, closeFn := newFakeStopBot(t, &bodies)
		defer closeFn()
		bs := newBS(bot)
		sid := "sess-incomplete"
		// A partial (non-final) MD stream — the incomplete last entry. Stop arrives with NO authoritative body,
		// so FinalizeLastWithText is skipped and the force=true stop render must finalize+render the partial ONCE.
		bs.Streams.AppendDelta(sid, stores.StreamMeta{MessageID: "m1", ChatID: 1}, 0, "partial not final yet", false)
		runStopTerminal(bs, sid, "")
		if len(bodies) != 1 {
			t.Fatalf("incomplete last entry must be rendered EXACTLY ONCE, got %d: %q", len(bodies), bodies)
		}
		if !strings.Contains(bodies[0], "partial not final yet") {
			t.Errorf("forced stop render must send the partial text; got %q", bodies[0])
		}
		if !isStopped(bs, sid) {
			t.Fatal("incomplete Stop must MarkStopped after the forced render")
		}
	})
}

const streamTestChatID = 84

func newStreamDeliveryBot(t *testing.T, richMax int) (*BotState, *tgfake.Server, func(map[string]interface{}) tgfake.Reply) {
	t.Helper()
	bs := newSendBelowBS(t)
	pagingConfig(t, fmt.Sprintf(`{"richMaxRunes":%d}`, richMax))
	server := tgfake.New(t)
	bs.Bot = server.Bot(t)
	bs.Pages = stores.NewPageCacheStore()
	var nextID atomic.Int32
	nextID.Store(100)
	reply := func(map[string]interface{}) tgfake.Reply {
		return tgfake.Reply{Result: &tele.Message{ID: int(nextID.Add(1)), Chat: &tele.Chat{ID: streamTestChatID}}}
	}
	server.On("sendRichMessage", reply)
	server.On("sendMessage", reply)
	return bs, server, reply
}

func drainStream(t *testing.T, bs *BotState, sessionID string) {
	t.Helper()
	if err := bs.MessageQueue.Dispatch(sessionID, "test:drain", func() error { return nil }); err != nil {
		t.Fatal(err)
	}
}

func retryStreamTick(t *testing.T, bs *BotState, sessionID string) {
	t.Helper()
	if !slices.Contains(bs.Streams.DueSessions(0), sessionID) {
		t.Fatal("failed stream did not become due for retry")
	}
	if !flushSession(bs, sessionID, false, false, flushTry) {
		t.Fatal("ticker did not enqueue the pending delivery")
	}
	drainStream(t, bs, sessionID)
}

func checkStreamSource(t *testing.T, pages []stores.StreamPage, source string) string {
	t.Helper()
	var combined strings.Builder
	cursor := 0
	for _, page := range pages {
		if page.Start != cursor || page.End <= cursor || page.End > len(source) || page.ChatID != streamTestChatID || page.MessageID == 0 {
			t.Fatalf("invalid delivered page at source byte %d: %+v", cursor, page)
		}
		combined.WriteString(page.Template)
		cursor = page.End
	}
	if cursor != len(source) {
		t.Fatalf("delivered ranges end at %d, want %d", cursor, len(source))
	}
	return combined.String()
}

func TestStreamFinalPageBudget(t *testing.T) {
	for _, cap := range []int{300, 600} {
		t.Run(fmt.Sprint(cap), func(t *testing.T) {
			bs, tg, _ := newStreamDeliveryBot(t, cap)
			const sid, mid = "stream-budget", "m1"
			meta := stores.StreamMeta{MessageID: mid, ChatID: 1, TopicID: 42, AgentName: "agent<&>"}
			initial := "BEGIN<&>\n\n"
			bs.Streams.AppendDelta(sid, meta, 0, initial, false)
			streamFlush(bs, sid, false)
			drainStream(t, bs, sid)
			entry := bs.Streams.Session(sid).Msgs[mid]
			firstID := entry.SentPages[0].MessageID

			added := strings.Repeat("中文<&>\n", 150) + "BODY-TAIL"
			bs.Streams.AppendExisting(sid, mid, "", 1, added, true)
			streamFlush(bs, sid, true)
			pages := entry.SentPages
			combined := checkStreamSource(t, pages, initial+added)
			if len(pages) < 2 || pages[0].MessageID != firstID || !entry.Sealed || !entry.Relabeled ||
				!strings.Contains(combined, "BEGIN&lt;&amp;&gt;") || strings.Count(combined, "中文") != 150 ||
				strings.Count(combined, "Task Completed") != 1 || !strings.Contains(pages[len(pages)-1].Template, "BODY-TAIL") {
				t.Fatal("Stop did not deliver the complete paginated source and final header")
			}
			for _, call := range tg.Calls() {
				notificationRequest(t, call, true, cap)
				switch call.Method {
				case "sendRichMessage":
					if fmt.Sprint(call.Params["message_thread_id"]) != "42" {
						t.Fatal("stream send lost its topic")
					}
				case "editMessageText":
					if fmt.Sprint(call.Params["chat_id"]) != fmt.Sprint(streamTestChatID) ||
						fmt.Sprint(call.Params["message_id"]) != fmt.Sprint(firstID) {
						t.Fatal("stream edit did not use the delivered chat and message IDs")
					}
				}
			}
		})
	}
	t.Run("header cannot fit", func(t *testing.T) {
		bs, tg, _ := newStreamDeliveryBot(t, 1)
		const sid, mid = "stream-header-budget", "m1"
		bs.Streams.AppendDelta(sid, stores.StreamMeta{MessageID: mid, ChatID: 1}, 0, "RECOVERED", true)
		if flushSession(bs, sid, false, false, flushSync) || len(tg.Calls()) != 0 {
			t.Fatal("stream bypassed the configured rich limit")
		}
		entry := bs.Streams.Session(sid).Msgs[mid]
		if entry.PendingRender == nil || !entry.Dirty || entry.Sealed {
			t.Fatal("a budget failure did not retain the unfinished delivery")
		}
		pagingConfig(t, `{"richMaxRunes":300}`)
		retryStreamTick(t, bs, sid)
		checkStreamSource(t, entry.SentPages, "RECOVERED")
	})
}

func TestStreamFirstSendFailureRetriesEqualLength(t *testing.T) {
	bs, tg, accept := newStreamDeliveryBot(t, 600)
	const sid, mid = "stream-retry", "m1"
	fail := func(map[string]interface{}) tgfake.Reply { return tgfake.Reply{Err: "Bad Request: chat not found"} }
	tg.On("sendRichMessage", fail)
	tg.On("sendMessage", fail)
	source := "FIRST-SEND-TAIL\n\n"
	bs.Streams.AppendDelta(sid, stores.StreamMeta{MessageID: mid, ChatID: 1}, 0, source, false)
	if !flushSession(bs, sid, false, false, flushTry) {
		t.Fatal("first flush did not enqueue")
	}
	drainStream(t, bs, sid)
	entry := bs.Streams.Session(sid).Msgs[mid]
	if len(entry.SentPages) != 0 || entry.Sealed || entry.PendingRender == nil || !entry.Dirty ||
		entry.RenderedLen != len(source) || entry.PositionedChunks != 1 {
		t.Fatal("failed first send was recorded as delivered or lost its retry intent")
	}
	start := len(tg.Calls())
	tg.On("sendRichMessage", accept)
	retryStreamTick(t, bs, sid)
	if calls := tg.Calls()[start:]; len(calls) != 1 || calls[0].Method != "sendRichMessage" ||
		!strings.Contains(notificationRequest(t, calls[0], true, 600), "FIRST-SEND-TAIL") {
		t.Fatal("retry did not deliver the unchanged body")
	}
	checkStreamSource(t, entry.SentPages, source)
	if entry.PendingRender != nil || entry.Dirty {
		t.Fatal("successful retry left behind pending delivery")
	}
}

func TestStreamFailedPageMustPrecedeLaterDisplay(t *testing.T) {
	for _, tc := range []struct {
		name     string
		separate bool
	}{
		{name: "same batch"},
		{name: "separate queued batches", separate: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rig := newHookRig(t, "codex")
			rig.bs.ReactionTracker = stores.NewReactionTrackerStore()
			pagingConfig(t, `{"richMaxRunes":600}`)
			var allowTail atomic.Bool
			var nextID atomic.Int32
			nextID.Store(100)
			bodyOf := func(params map[string]any) string {
				if rich, ok := params["rich_message"].(map[string]any); ok {
					return fmt.Sprint(rich["html"])
				}
				return fmt.Sprint(params["text"])
			}
			respond := func(params map[string]any) tgfake.Reply {
				if strings.Contains(bodyOf(params), "A-TAIL") && !allowTail.Load() {
					return tgfake.Reply{Err: "Bad Request: chat not found"}
				}
				return tgfake.Reply{Result: &tele.Message{ID: int(nextID.Add(1)), Chat: &tele.Chat{ID: 1}}}
			}
			rig.tg.On("sendRichMessage", respond)
			rig.tg.On("sendMessage", respond)
			display := func(id, body string, final bool) {
				rig.post("MessageDisplay", map[string]any{
					"turn_id": "same-turn", "message_id": id, "index": 0, "final": final, "delta": body,
				})
				if err := rig.bs.SessionEvents.Dispatch(rigSession, "test:hook-drain", func() error { return nil }); err != nil {
					t.Fatal(err)
				}
			}

			const olderID, laterID = "older", "later"
			source := "A-FIRST " + strings.Repeat("甲", 420) + "\n\nA-TAIL " + strings.Repeat("乙", 420)
			mode := flushSync
			var release func()
			if tc.separate {
				gate := make(chan struct{})
				release = sync.OnceFunc(func() { close(gate) })
				defer release()
				rig.bs.MessageQueue.DispatchAsync(rigSession, "test:gate", func() error {
					<-gate
					return nil
				})
				// The first enqueue records A's full paragraph length, so the
				// second ticker snapshot contains only B while A is on the FIFO.
				mode = flushTry
				source += "\n\n"
			}
			display(olderID, source, !tc.separate)
			if tc.separate && !flushSession(rig.bs, rigSession, false, false, mode) {
				t.Fatal("the earlier MessageDisplay did not queue a render")
			}
			display(laterID, "B-LATER", true)
			if !flushSession(rig.bs, rigSession, false, false, mode) {
				t.Fatal("the later MessageDisplay did not queue a render")
			}
			if tc.separate {
				release()
				drainStream(t, rig.bs, rigSession)
			}

			session := rig.bs.Streams.Session(rigSession)
			older, later := session.Msgs[olderID], session.Msgs[laterID]
			if older == nil || later == nil || older.PendingRender == nil || len(older.SentPages) != 1 {
				t.Fatal("expected one accepted earlier page and one pending continuation")
			}
			firstID := older.SentPages[0].MessageID
			initial := rig.tg.Calls()
			for _, call := range initial {
				if strings.Contains(bodyOf(call.Params), "B-LATER") {
					t.Fatalf("%s attempted the later body before the earlier continuation was delivered", call.Method)
				}
			}
			if !slices.Equal(rig.tg.Methods(), []string{"sendRichMessage", "sendRichMessage", "sendMessage"}) ||
				!strings.Contains(notificationRequest(t, initial[0], true, 600), "A-FIRST") ||
				!strings.Contains(notificationRequest(t, initial[1], true, 600), "A-TAIL") ||
				!strings.Contains(notificationRequest(t, initial[2], false, 4096), "A-TAIL") {
				t.Fatal("expected A's first page and the rejected rich and ordinary HTML tail requests")
			}
			if !later.Dirty || later.PendingRender == nil || later.PendingRender.Text != "B-LATER" ||
				later.PendingRender.Header.Event != "Message" || !later.PendingRender.Finalize || len(later.SentPages) != 0 {
				t.Fatal("the blocked body did not retain its delivery intent")
			}

			allowTail.Store(true)
			retryStreamTick(t, rig.bs, rigSession)
			if len(older.SentPages) != 2 || len(later.SentPages) != 1 {
				t.Fatalf("delivered pages after retry: earlier=%d later=%d", len(older.SentPages), len(later.SentPages))
			}
			tailID, laterMessageID := older.SentPages[1].MessageID, later.SentPages[0].MessageID
			t.Logf("accepted IDs in source order: A-FIRST=%d A-TAIL=%d B-LATER=%d", firstID, tailID, laterMessageID)
			if older.SentPages[0].MessageID != firstID || firstID >= tailID || tailID >= laterMessageID {
				t.Fatal("retry changed the first page's ID or delivered the later body out of order")
			}
			retry := rig.tg.Calls()[len(initial):]
			if len(retry) != 2 || retry[0].Method != "sendRichMessage" || retry[1].Method != "sendRichMessage" ||
				!strings.Contains(bodyOf(retry[0].Params), "A-TAIL") || !strings.Contains(bodyOf(retry[1].Params), "B-LATER") {
				t.Fatal("retry did not send exactly A's missing tail and then B")
			}
		})
	}
}

func TestStopFlushRetriesFailedEditsBeforeRemovingSurplus(t *testing.T) {
	for _, failedPage := range []int{1, 2} {
		t.Run(fmt.Sprintf("page=%d", failedPage+1), func(t *testing.T) {
			bs, tg, _ := newStreamDeliveryBot(t, 600)
			const sid, mid = "stream-stop-retry", "m1"
			paragraph := func(word string) string { return strings.Repeat(word, 425) + "\n\n" }
			partial := paragraph("甲") + paragraph("乙") + paragraph("丙") + paragraph("丁")
			bs.Streams.AppendDelta(sid, stores.StreamMeta{MessageID: mid, ChatID: 1}, 0, partial, false)
			streamFlush(bs, sid, false)
			drainStream(t, bs, sid)
			entry := bs.Streams.Session(sid).Msgs[mid]
			initial := slices.Clone(entry.SentPages)
			if len(initial) != 4 {
				t.Fatalf("fixture delivered %d pages, want 4", len(initial))
			}

			final := paragraph("春") + paragraph("夏") + strings.Repeat("秋", 425) + "STOP-TAIL"
			if got := bs.Streams.FinalizeLastWithText(sid, final); got != stores.FinalizeExisting {
				t.Fatalf("FinalizeLastWithText = %v", got)
			}
			failedID := fmt.Sprint(initial[failedPage].MessageID)
			tg.On("editMessageText", func(p map[string]interface{}) tgfake.Reply {
				if fmt.Sprint(p["message_id"]) == failedID {
					return tgfake.Reply{Err: "Bad Request: message to edit not found"}
				}
				return tgfake.Reply{Result: true}
			})
			streamFlush(bs, sid, true)
			if !entry.Sealed || entry.Relabeled || !entry.Dirty || entry.PendingRender == nil || !entry.PendingRender.Relabel ||
				len(entry.SentPages) != 4 || !slices.Equal(entry.SentPages[failedPage:], initial[failedPage:]) || tg.Count("deleteMessage") != 0 ||
				!strings.Contains(entry.SentPages[0].Template, "春") {
				t.Fatal("failed Stop edit changed an unacknowledged page or removed surplus early")
			}
			if handled, dropped, _ := bs.Streams.AppendExisting(sid, mid, "", 0, "late delta", true); !handled || !dropped {
				t.Fatal("authoritative Stop lost its input seal on delivery failure")
			}
			if slices.Contains(bs.Streams.DueSessions(time.Minute), sid) {
				t.Fatal("failed complete delivery bypassed the ticker throttle")
			}

			tg.On("editMessageText", func(map[string]interface{}) tgfake.Reply { return tgfake.Reply{Result: true} })
			start := len(tg.Calls())
			retryStreamTick(t, bs, sid)
			calls := tg.Calls()[start:]
			if len(calls) != 4-failedPage || calls[len(calls)-1].Method != "deleteMessage" ||
				fmt.Sprint(calls[len(calls)-1].Params["message_id"]) != fmt.Sprint(initial[3].MessageID) {
				t.Fatalf("wrong Stop retry sequence: %+v", calls)
			}
			for i, call := range calls[:len(calls)-1] {
				if call.Method != "editMessageText" ||
					fmt.Sprint(call.Params["message_id"]) != fmt.Sprint(initial[failedPage+i].MessageID) {
					t.Fatal("retry changed the order, position or an already delivered prefix")
				}
				notificationRequest(t, call, true, 600)
			}
			combined := checkStreamSource(t, entry.SentPages, final)
			if !entry.Sealed || !entry.Relabeled || entry.PendingRender != nil ||
				!strings.Contains(entry.SentPages[2].Template, "STOP-TAIL") || strings.Count(combined, "Task Completed") != 1 {
				t.Fatal("Stop retry did not finish the original render intent")
			}
		})
	}
}

func TestStreamInterruptRetriesFailedLabel(t *testing.T) {
	bs, tg, _ := newStreamDeliveryBot(t, 300)
	const sid, mid, turnID = "stream-interrupt-retry", "m1", "turn-1"
	body := strings.Repeat("丁", 500) + "TRUNCATED"
	bs.Streams.AppendDelta(sid, stores.StreamMeta{MessageID: mid, TurnID: turnID, ChatID: 1}, 0, body, true)
	streamFlush(bs, sid, false)
	drainStream(t, bs, sid)
	entry := bs.Streams.Session(sid).Msgs[mid]
	if !entry.Sealed || !bs.Streams.MarkInterruptedRetry(sid, turnID) {
		t.Fatal("could not request the interrupted label on the delivered stream")
	}
	tg.On("editMessageText", func(map[string]interface{}) tgfake.Reply {
		return tgfake.Reply{Err: "Bad Request: message to edit not found"}
	})
	before := slices.Clone(entry.SentPages)
	streamFlush(bs, sid, false)
	drainStream(t, bs, sid)
	if entry.InterruptRendered || entry.PendingRender == nil || !entry.Sealed || !slices.Equal(entry.SentPages, before) {
		t.Fatal("failed interruption changed the delivered stream")
	}
	tg.On("editMessageText", func(map[string]interface{}) tgfake.Reply { return tgfake.Reply{Result: true} })
	retryStreamTick(t, bs, sid)
	tail := entry.SentPages[len(entry.SentPages)-1]
	if !entry.InterruptRendered || entry.PendingRender != nil || !strings.Contains(tail.Template, "Interrupted — retrying…") ||
		!strings.Contains(tail.Template, "TRUNCATED") {
		t.Fatal("the original interrupted tail did not recover")
	}
}

func TestStreamQueuedSuccessClearsEarlierFailure(t *testing.T) {
	bs, tg, accept := newStreamDeliveryBot(t, 600)
	const sid, mid = "stream-queued-retry", "m1"
	started, release := make(chan struct{}), make(chan struct{})
	tg.On("sendRichMessage", func(map[string]interface{}) tgfake.Reply {
		close(started)
		<-release
		return tgfake.Reply{Err: notificationRichRejected}
	})
	tg.On("sendMessage", func(map[string]interface{}) tgfake.Reply {
		return tgfake.Reply{Err: "Bad Request: chat not found"}
	})
	bs.Streams.AppendDelta(sid, stores.StreamMeta{MessageID: mid, ChatID: 1}, 0, "FINAL-RETRY", true)
	streamFlush(bs, sid, false)
	<-started
	tg.On("sendRichMessage", accept)
	streamFlush(bs, sid, false)
	close(release)
	drainStream(t, bs, sid)
	entry := bs.Streams.Session(sid).Msgs[mid]
	if !entry.Sealed || entry.Dirty || entry.PendingRender != nil || len(entry.SentPages) != 1 {
		t.Fatal("the queued success left the earlier failure dirty or delivered more than one page")
	}
	if slices.Contains(bs.Streams.DueSessions(0), sid) {
		t.Fatal("the sealed delivered entry is still due")
	}
}
