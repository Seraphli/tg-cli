package cmd

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Seraphli/tg-cli/cmd/helpers"
	"github.com/Seraphli/tg-cli/cmd/stores"
	"github.com/Seraphli/tg-cli/cmd/types"
	"github.com/Seraphli/tg-cli/internal/notify"
	"github.com/Seraphli/tg-cli/internal/telegram"
	"github.com/Seraphli/tg-cli/internal/tgfake"
	"github.com/gotd/td/bin"
	"github.com/gotd/td/tg"
)

// D4(a) end-to-end: when Stop installs the authoritative last_assistant_message onto a PARTIAL stream
// entry, the Stop flush must send the COMPLETE text (via the real render+send path), never the partial
// fragment — this is the Stop/MD truncation fix through a fake Telegram RPC transport.
func TestStopFlush_RendersAuthoritativeFullText(t *testing.T) {
	var bodies []string
	bot, _ := newFakeStopBot(t, &bodies)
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

func newFakeStopBot(t *testing.T, bodies *[]string) (*telegram.Client, func()) {
	srv := tgfake.New(t)
	for _, m := range []string{"sendRichMessage", "sendMessage", "editMessageText"} {
		srv.On(m, func(p map[string]any) tgfake.Reply { *bodies = append(*bodies, fmt.Sprint(p)); return tgfake.Sent(556) })
	}
	return srv.Bot(t), func() {}
}

// runStopTerminal drives the S10 Stop terminal state machine (register.go PreToolUse/Stop) at the store/op
// level: install the authoritative body, then either sync-Dispatch a msg:stop-direct send (FinalizeNoEntry +
// non-empty body) or run the single SYNC stop render op — every branch ends in MarkStopped. This mirrors the
// register.go Stop CC branch WITHOUT the full interactive hook pipeline (the drain/wait/grace is gone in S10).
func runStopTerminal(bs *BotState, sessionID, body string) {
	if bs.Streams.FinalizeLastWithText(sessionID, body) == stores.FinalizeNoEntry && body != "" {
		bs.MessageQueue.Dispatch(sessionID, "msg:stop-direct", func() error {
			sendEventNotification(bs, int64(1), sessionID, "Stop", "", "", "", body, "", "", 0)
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
	newBS := func(bot *telegram.Client) *BotState {
		return &types.BotState{Bot: bot, Streams: stores.NewStreamStore(),
			MessageQueue: stores.NewSessionEventStore(), MsgIDMap: stores.NewMsgIDMap(), CompactTools: stores.NewCompactToolStore(),
			SessionState: stores.NewSessionStateStore(t.TempDir())}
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

func newStreamDeliveryBot(t *testing.T, sid string, richMax int) (*BotState, *tgfake.Server, func(map[string]interface{}) tgfake.Reply) {
	t.Helper()
	bs := newSendBelowBS(t)
	pagingConfig(t, fmt.Sprintf(`{"richMaxRunes":%d}`, richMax))
	server := tgfake.New(t)
	bs.Bot = server.Bot(t)
	t.Cleanup(func() { drainStream(t, bs, sid) })
	bs.Pages = stores.NewPageCacheStore()
	var nextID atomic.Int32
	nextID.Store(100)
	reply := func(map[string]interface{}) tgfake.Reply {
		return tgfake.Sent(int(nextID.Add(1)))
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

func useCCSnapshotDir(t *testing.T) {
	t.Helper()
	dir, err := os.MkdirTemp("/tmp", "cc.*")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	t.Setenv("TMPDIR", dir)
}

func writeCCStatusModel(t *testing.T, id, name string) {
	t.Helper()
	feedStdin(t, fmt.Sprintf(`{"session_id":%q,"model":{"id":%q,"display_name":%q}}`, rigSession, id, name))
	captureStdout(t)
	if err := runStatusline(nil, nil); err != nil {
		t.Fatal(err)
	}
}

func TestCCStreamRuntime(t *testing.T) {
	useCCSnapshotDir(t)
	writeCCStatusModel(t, "claude-opus-4-6", "Opus 4.6")
	rig := newHookRig(t, "cc")
	path := filepath.Join(t.TempDir(), "turn.jsonl")
	records := `{"type":"user","sessionId":"sess-late","promptId":"q"}
{"type":"assistant","sessionId":"sess-late","effort":"medium","perTurnEffort":"high","message":{"id":"answer","model":"claude-opus-4-6","usage":{"speed":"standard"}}}
{"type":"assistant","sessionId":"sess-late","effort":"low","message":{"id":"other","model":"other"}}
`
	if err := os.WriteFile(path, []byte(records), 0600); err != nil {
		t.Fatal(err)
	}
	rig.post("UserPromptSubmit", map[string]any{"prompt_id": "q", "transcript_path": path, "permission_mode": "bypassPermissions"})
	rig.post("MessageDisplay", map[string]any{"prompt_id": "q", "message_id": "answer", "delta": "Checking the files.", "final": true})
	drainNotificationQueues(rig)
	if !flushSession(rig.bs, rigSession, false, false, flushSync) {
		t.Fatal("no stream preview")
	}
	writeCCStatusModel(t, "claude-sonnet-5", "Sonnet 5")
	if err := os.WriteFile(path, []byte(`{"type":"user","sessionId":"sess-late","promptId":"next"}`), 0600); err != nil {
		t.Fatal(err)
	}
	if !flushSession(rig.bs, rigSession, true, false, flushSync) || len(rig.tg.Calls()) != 2 {
		t.Fatalf("missing Stop relabel: %v", rig.tg.Methods())
	}
	for _, call := range rig.tg.Calls() {
		head, body, ok := strings.Cut(notificationRequest(t, call, true, 30000), "</details>")
		if !ok || !strings.Contains(head, "<summary>📋 Opus 4.6 H</summary>") ||
			!strings.Contains(head, "🤖 Model: Opus 4.6 · Effort: high · Speed: standard<br>🔒 Permission Mode: bypass<br>") ||
			!strings.Contains(body, "Checking the files.") {
			t.Fatalf("incorrect stream header or body: %s / %s", head, body)
		}
	}
}

func TestStreamFinalPageBudget(t *testing.T) {
	for _, cap := range []int{300, 600} {
		t.Run(fmt.Sprint(cap), func(t *testing.T) {
			const sid, mid = "stream-budget", "m1"
			bs, tg, _ := newStreamDeliveryBot(t, sid, cap)
			meta := stores.StreamMeta{MessageID: mid, ChatID: streamTestChatID, TopicID: 42, AgentName: "agent<&>"}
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
		const sid, mid = "stream-header-budget", "m1"
		bs, tg, _ := newStreamDeliveryBot(t, sid, 1)
		bs.Streams.AppendDelta(sid, stores.StreamMeta{MessageID: mid, ChatID: streamTestChatID}, 0, "RECOVERED", true)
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
	const sid, mid = "stream-retry", "m1"
	bs, tg, accept := newStreamDeliveryBot(t, sid, 600)
	fail := func(map[string]interface{}) tgfake.Reply { return tgfake.Reply{Err: "MESSAGE_ID_INVALID"} }
	tg.On("sendRichMessage", fail)
	tg.On("sendMessage", fail)
	source := "FIRST-SEND-TAIL\n\n"
	bs.Streams.AppendDelta(sid, stores.StreamMeta{MessageID: mid, ChatID: streamTestChatID}, 0, source, false)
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
					if params["rich_message"] != nil {
						return tgfake.Reply{Err: notificationRichRejected}
					}
					return tgfake.Reply{Err: "MESSAGE_ID_INVALID"}
				}
				return tgfake.Sent(int(nextID.Add(1)))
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
			const sid, mid = "stream-stop-retry", "m1"
			bs, tg, _ := newStreamDeliveryBot(t, sid, 600)
			paragraph := func(word string) string { return strings.Repeat(word, 425) + "\n\n" }
			partial := paragraph("甲") + paragraph("乙") + paragraph("丙") + paragraph("丁")
			bs.Streams.AppendDelta(sid, stores.StreamMeta{MessageID: mid, ChatID: streamTestChatID}, 0, partial, false)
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
					return tgfake.Reply{Err: "MESSAGE_ID_INVALID"}
				}
				return tgfake.Updated()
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

			tg.On("editMessageText", func(map[string]interface{}) tgfake.Reply { return tgfake.Updated() })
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
	const sid, mid, turnID = "stream-interrupt-retry", "m1", "turn-1"
	bs, tg, _ := newStreamDeliveryBot(t, sid, 300)
	body := strings.Repeat("丁", 500) + "TRUNCATED"
	bs.Streams.AppendDelta(sid, stores.StreamMeta{MessageID: mid, TurnID: turnID, ChatID: 1}, 0, body, true)
	streamFlush(bs, sid, false)
	drainStream(t, bs, sid)
	entry := bs.Streams.Session(sid).Msgs[mid]
	if !entry.Sealed || !bs.Streams.MarkInterruptedRetry(sid, turnID) {
		t.Fatal("could not request the interrupted label on the delivered stream")
	}
	tg.On("editMessageText", func(map[string]interface{}) tgfake.Reply {
		return tgfake.Reply{Err: "MESSAGE_ID_INVALID"}
	})
	before := slices.Clone(entry.SentPages)
	streamFlush(bs, sid, false)
	drainStream(t, bs, sid)
	if entry.InterruptRendered || entry.PendingRender == nil || !entry.Sealed || !slices.Equal(entry.SentPages, before) {
		t.Fatal("failed interruption changed the delivered stream")
	}
	tg.On("editMessageText", func(map[string]interface{}) tgfake.Reply { return tgfake.Updated() })
	retryStreamTick(t, bs, sid)
	tail := entry.SentPages[len(entry.SentPages)-1]
	if !entry.InterruptRendered || entry.PendingRender != nil || !strings.Contains(tail.Template, "Interrupted — retrying…") ||
		!strings.Contains(tail.Template, "TRUNCATED") {
		t.Fatal("the original interrupted tail did not recover")
	}
}

func TestStreamQueuedSuccessClearsEarlierFailure(t *testing.T) {
	const sid, mid = "stream-queued-retry", "m1"
	bs, tg, accept := newStreamDeliveryBot(t, sid, 600)
	started, release := make(chan struct{}), make(chan struct{})
	unblock := sync.OnceFunc(func() { close(release) })
	defer unblock()
	tg.On("sendRichMessage", func(map[string]interface{}) tgfake.Reply {
		close(started)
		<-release
		return tgfake.Reply{Err: notificationRichRejected}
	})
	tg.On("sendMessage", func(map[string]interface{}) tgfake.Reply {
		return tgfake.Reply{Err: "MESSAGE_ID_INVALID"}
	})
	bs.Streams.AppendDelta(sid, stores.StreamMeta{MessageID: mid, ChatID: 1}, 0, "FINAL-RETRY", true)
	streamFlush(bs, sid, false)
	<-started
	tg.On("sendRichMessage", accept)
	streamFlush(bs, sid, false)
	unblock()
	drainStream(t, bs, sid)
	entry := bs.Streams.Session(sid).Msgs[mid]
	if !entry.Sealed || entry.Dirty || entry.PendingRender != nil || len(entry.SentPages) != 1 {
		t.Fatal("the queued success left the earlier failure dirty or delivered more than one page")
	}
	if slices.Contains(bs.Streams.DueSessions(0), sid) {
		t.Fatal("the sealed delivered entry is still due")
	}
}

// The server records acceptance before losing the response. No mapping
// reaches the client until the test explicitly releases it.
type delayedReceiptRPC struct {
	mu             sync.Mutex
	lose           map[int]bool
	sent           []int64
	bodies         []string
	edits, deletes []int
}

func (r *delayedReceiptRPC) Invoke(_ context.Context, in bin.Encoder, out bin.Decoder) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	var id int
	switch q := in.(type) {
	case *tg.MessagesSendMessageRequest:
		r.sent = append(r.sent, q.RandomID)
		body := q.Message
		if rich, ok := q.RichMessage.(*tg.InputRichMessageHTML); ok {
			body = rich.HTML
		}
		r.bodies = append(r.bodies, body)
		id = len(r.sent)
		if r.lose[id] {
			return io.ErrUnexpectedEOF
		}
	case *tg.MessagesEditMessageRequest:
		id = q.ID
		if id <= 0 {
			return telegram.ErrRejected
		}
		r.edits = append(r.edits, id)
	case *tg.MessagesDeleteMessagesRequest:
		if !q.Revoke || len(q.ID) != 1 || q.ID[0] <= 0 {
			return telegram.ErrRejected
		}
		r.deletes = append(r.deletes, q.ID[0])
		return nil
	default:
		return telegram.ErrRejected
	}
	out.(*tg.UpdatesBox).Updates = &tg.UpdateShortSentMessage{ID: id}
	return nil
}

func (r *delayedReceiptRPC) attach(t *testing.T, bs *BotState) {
	t.Helper()
	b := telegram.NewClient(t.Context(), t.TempDir(), 31, tg.NewUpdateDispatcher())
	b.Client = tg.NewClient(r)
	if err := b.OpenPending(t.Context()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(b.ClosePending)
	bs.Bot = b
}

func (r *delayedReceiptRPC) confirm(t *testing.T, bs *BotState, msg int) {
	t.Helper()
	r.mu.Lock()
	id := r.sent[msg-1]
	r.mu.Unlock()
	if err := bs.Bot.Confirm(t.Context(), id, msg); err != nil {
		t.Fatal(err)
	}
}

func runReceiptRecovery(t *testing.T, bs *BotState) func() {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() {
		defer close(done)
		bs.Bot.RunRecovery(ctx, func(ctx context.Context, p telegram.PendingSend) error {
			if err := helpers.CompletePrepared(bs.Bot, p); err != nil {
				return err
			}
			return completeStatusOrStream(ctx, bs, p)
		})
	}()
	return func() { cancel(); <-done }
}

func awaitReceiptCount(t *testing.T, bs *BotState, n int) {
	t.Helper()
	waitUntil(t, 3*time.Second, func() bool {
		rows, err := bs.Bot.PendingSends(t.Context())
		return err == nil && len(rows) == n
	})
}

func TestStreamLateReceipts(t *testing.T) {
	const sid = "late-stream"
	meta := stores.StreamMeta{MessageID: "out", PromptID: "prompt", TurnID: "turn", ChatID: -1002, TopicID: 7}
	for _, order := range []string{"preview-first", "stop-first", "restart", "committed-before-stop"} {
		t.Run(order, func(t *testing.T) {
			bs := newSendBelowBS(t)
			pagingConfig(t, `{"richMaxRunes":512}`)
			bs.SessionState = stores.NewSessionStateStore(t.TempDir())
			r := &delayedReceiptRPC{lose: map[int]bool{1: true, 2: true}}
			r.attach(t, bs)
			t.Cleanup(func() { drainStream(t, bs, sid) })
			bs.Streams.AppendDelta(sid, meta, 0, "first", false)
			flushSession(bs, sid, false, false, flushSync)
			e := bs.Streams.Session(sid).Msgs[meta.MessageID]
			if len(e.SentPages) != 1 || e.SentPages[0].RandomID != r.sent[0] || e.PendingRender != nil || e.Relabeled {
				t.Fatal("missing preview receipt blocked the stream")
			}
			bs.Streams.AppendDelta(sid, meta, 1, " second", false)
			flushSession(bs, sid, false, false, flushSync)
			if len(r.sent) != 1 || len(r.edits) != 0 {
				t.Fatal("duplicate preview or zero-ID edit")
			}
			if order == "preview-first" || order == "committed-before-stop" {
				r.confirm(t, bs, 1)
				if order == "preview-first" {
					stop := runReceiptRecovery(t, bs)
					defer stop()
					awaitReceiptCount(t, bs, 0)
					stop()
					if !slices.Equal(r.edits, []int{1}) || !strings.Contains(e.SentPages[0].Template, "second") {
						t.Fatal("late preview did not catch up")
					}
				}
				bs.Streams.FinalizeLastWithText(sid, "official")
				streamFlush(bs, sid, true)
				if len(r.sent) != 1 || !e.Relabeled || !strings.Contains(e.SentPages[0].Template, "official") || r.edits[len(r.edits)-1] != 1 {
					t.Fatal("Stop failed to reuse confirmed preview")
				}
				return
			}
			body := strings.Repeat("official reply. ", 95)
			bs.Streams.FinalizeLastWithText(sid, body)
			streamFlush(bs, sid, true)
			if len(r.sent) < 3 || e.Relabeled || e.PendingRender != nil || e.SentPages[0].RandomID != r.sent[1] || !isStopped(bs, sid) {
				t.Fatal("unconfirmed terminal blocked later pages or marked delivered")
			}
			count := len(r.sent)
			for i, b := range r.bodies {
				if strings.Contains(b, "Task Completed") != (i == count-1) {
					t.Fatal("completion heading on wrong page")
				}
			}
			streamFlush(bs, sid, true)
			if len(r.sent) != count {
				t.Fatal("repeated Stop resent a terminal page")
			}
			if order == "restart" {
				bs.Bot.ClosePending()
				bs.Streams = stores.NewStreamStore()
				if err := bs.Bot.OpenPending(t.Context()); err != nil {
					t.Fatal(err)
				}
				o := telegram.Owner{Kind: "stop", SessionID: sid, TurnID: meta.TurnID, PromptID: meta.PromptID}
				_, err := deliverEventNotification(bs, meta.ChatID, sid, notify.NotificationData{Event: "Stop", Body: body, ContextUsedPct: -1}, meta.TopicID, o)
				var pending *telegram.PendingError
				if !errors.As(err, &pending) || len(r.sent) != count {
					t.Fatal("direct replay sent the pending terminal again")
				}
			}
			done := make(chan int, 1)
			bs.MessageQueue.DispatchAsync(sid, "test:later", func() error {
				id, err := helpers.RetrySend(bs.Bot, meta.ChatID, "next", helpers.SendOpts{TopicID: meta.TopicID})
				done <- id
				return err
			})
			select {
			case id := <-done:
				if id != count+1 {
					t.Fatal("next message did not reach the server")
				}
			case <-time.After(2 * time.Second):
				t.Fatal("next message waited for the terminal mapping")
			}
			r.confirm(t, bs, 1)
			stop := runReceiptRecovery(t, bs)
			defer stop()
			waitUntil(t, time.Second, func() bool {
				row, err := bs.Bot.Pending(t.Context(), r.sent[0])
				return err == nil && row.NextAttempt != nil && *row.NextAttempt > time.Now().UnixMilli()
			})
			r.mu.Lock()
			early := len(r.deletes)
			r.mu.Unlock()
			if early != 0 {
				t.Fatal("preview deleted before terminal confirmation")
			}
			r.confirm(t, bs, 2)
			awaitReceiptCount(t, bs, 0)
			r.mu.Lock()
			defer r.mu.Unlock()
			if len(r.sent) != count+1 || !slices.Equal(r.deletes, []int{1}) {
				t.Fatalf("unexpected sends=%d cleanup=%v", len(r.sent), r.deletes)
			}
			if order == "stop-first" && (!e.Relabeled || e.SentPages[0].MessageID != 2) {
				t.Fatal("terminal coordinates not recovered")
			}
		})
	}
}

func TestDirectStopPendingBelongsToTurn(t *testing.T) {
	bs := newSendBelowBS(t)
	bs.SessionState = stores.NewSessionStateStore(t.TempDir())
	bs.Pages = stores.NewPageCacheStore()
	r := &delayedReceiptRPC{lose: map[int]bool{1: true}}
	r.attach(t, bs)
	o := telegram.Owner{Kind: "stop", SessionID: "turn-session"}
	send := func() (int, error) {
		return deliverEventNotification(bs, -1002, o.SessionID, notify.NotificationData{Event: "Stop", Body: "same body", ContextUsedPct: -1}, 7, o)
	}
	_, err := send()
	var first *telegram.PendingError
	if !errors.As(err, &first) {
		t.Fatal("lost direct receipt reported as delivered")
	}
	_, err = send()
	var second *telegram.PendingError
	if !errors.As(err, &second) || second.RandomID != first.RandomID || len(r.sent) != 1 {
		t.Fatal("repeated direct Stop sent twice")
	}
	bs.Streams.Rotate(o.SessionID, "next")
	if id, err := send(); err != nil || id != 2 {
		t.Fatal("identical text in a new turn was suppressed")
	}
}

// isStopped reads the session's terminal Stopped flag under DataMu (no public accessor exists; the field
// is exported so the cmd package can read it — this asserts the S10 "every branch ends MarkStopped" guarantee).
func isStopped(bs *BotState, sid string) bool {
	ss := bs.Streams.Session(sid)
	ss.DataMu.Lock()
	defer ss.DataMu.Unlock()
	return ss.Stopped
}
