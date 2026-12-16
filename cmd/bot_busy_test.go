package cmd

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Seraphli/tg-cli/cmd/helpers"
	"github.com/Seraphli/tg-cli/cmd/stores"
	"github.com/Seraphli/tg-cli/internal/config"
	"github.com/Seraphli/tg-cli/internal/injector"
	"github.com/Seraphli/tg-cli/internal/telegram"
	"github.com/Seraphli/tg-cli/internal/tgfake"
)

// newBusyButtonRig isolates the route and state reader; Telegram requests are recorded by tgfake.
func newBusyButtonRig(t *testing.T) (*BotState, *tgfake.Server, *stores.BusyState) {
	t.Helper()
	t.Cleanup(setTestConfigDir(t, t.TempDir()))
	if err := config.SaveAppConfig(config.AppConfig{}); err != nil {
		t.Fatal(err)
	}
	if err := config.SaveRoutes(config.Routes{NameRouteMap: map[string]config.NameRoute{"owner": {ChatID: -1002, TopicID: 7}}}); err != nil {
		t.Fatal(err)
	}
	if err := config.SaveCredentials(config.Credentials{PairingAllow: config.PairingAllow{DefaultChatID: "5001"}}); err != nil {
		t.Fatal(err)
	}
	state := stores.BusyWorking
	origLive, origFloat, origFlood := liveBusyState, helpers.FloatMarker, helpers.FloodBackoff
	liveBusyState = func(*stores.HookRunningStateStore, string) (stores.BusyState, string, string) {
		return state, "20s", ""
	}
	helpers.FloatMarker, helpers.FloodBackoff = helpers.NewFloatMarkerStore(), nil
	t.Cleanup(func() { liveBusyState, helpers.FloatMarker, helpers.FloodBackoff = origLive, origFloat, origFlood })
	s := tgfake.New(t)
	scriptBusyMessageIDs(s, -1002)
	bs := &BotState{Bot: s.Bot(t), SessionState: stores.NewSessionStateStore(t.TempDir()),
		HookRunning: stores.NewHookRunningStateStore(), BusyStatus: stores.NewBusyStatusStore(t.TempDir())}
	bs.SessionState.Add("owner-session", "%1@/tmp/tg-cli-test-none", "/work", "")
	bs.SessionState.SetName("owner-session", "owner")
	return bs, s, &state
}

func scriptBusyMessageIDs(s *tgfake.Server, chatID int64) {
	var ids atomic.Int64
	ids.Store(9000)
	s.On("sendMessage", func(map[string]interface{}) tgfake.Reply {
		return tgfake.Sent(int(ids.Add(1)))
	})
}

func waitBusyButtonAction(t *testing.T, bs *BotState, chatID int64, topicID int, ready func() bool) {
	t.Helper()
	key := routeKey(chatID, topicID)
	waitUntil(t, 2*time.Second, func() bool {
		if !ready() || !bs.BusyStatus.TryBeginAction(key) {
			return false
		}
		bs.BusyStatus.EndAction(key)
		return true
	})
}

func assertBusyButton(t *testing.T, call tgfake.Call) {
	t.Helper()
	raw, _ := json.Marshal(call.Params["reply_markup"])
	var kb tgfake.Buttons
	if err := json.Unmarshal([]byte(raw), &kb); err != nil {
		t.Fatalf("%s reply_markup %q: %v", call.Method, raw, err)
	}
	if len(kb.InlineKeyboard) != 1 || len(kb.InlineKeyboard[0]) != 1 {
		t.Fatalf("%s keyboard = %+v, want one interrupt button", call.Method, kb)
	}
	button := kb.InlineKeyboard[0][0]
	if button.Text != "⏹ Interrupt" || button.Data != "\fbusy_interrupt" {
		t.Errorf("%s button = %+v", call.Method, button)
	}
}

func assertBusyButtonRequests(t *testing.T, s *tgfake.Server) {
	t.Helper()
	for _, call := range s.Calls() {
		if call.Method != "sendMessage" && call.Method != "editMessageText" {
			continue
		}
		assertBusyButton(t, call)
		if fmt.Sprint(call.Params["chat_id"]) != "-1002" {
			t.Errorf("%s chat = %v, want -1002", call.Method, call.Params["chat_id"])
		}
		if call.Method == "sendMessage" && fmt.Sprint(call.Params["message_thread_id"]) != "7" {
			t.Errorf("send topic = %v, want 7", call.Params["message_thread_id"])
		}
	}
}

func assertBusyButtonRefloat(t *testing.T, bs *BotState, s *tgfake.Server, entry stores.BusyStatusEntry, textPrefix string) int {
	t.Helper()
	priorCalls := len(s.Calls())
	entry.LastFloatAt = time.Now().Add(-3 * time.Second)
	bs.BusyStatus.Update(entry)
	helpers.FloatMarker.Mark(entry.ChatID, entry.TopicID, time.Now())
	runBusyTick(bs)
	waitBusyButtonAction(t, bs, entry.ChatID, entry.TopicID, func() bool {
		current, _ := bs.BusyStatus.Get(entry.ChatID, entry.TopicID)
		return current.MsgID != 0 && current.MsgID != entry.MsgID
	})
	current, _ := bs.BusyStatus.Get(entry.ChatID, entry.TopicID)
	if current.SessionID != entry.SessionID || current.State != entry.State || !current.StartedAt.Equal(entry.StartedAt) {
		t.Fatalf("refloat changed owner, state or elapsed anchor: before=%+v after=%+v", entry, current)
	}
	calls := s.Calls()[priorCalls:]
	if len(calls) != 2 || calls[0].Method != "deleteMessage" || calls[1].Method != "sendMessage" ||
		fmt.Sprint(calls[0].Params["message_id"]) != fmt.Sprint(entry.MsgID) ||
		fmt.Sprint(calls[1].Params["chat_id"]) != fmt.Sprint(entry.ChatID) ||
		(entry.TopicID != 0 && fmt.Sprint(calls[1].Params["message_thread_id"]) != fmt.Sprint(entry.TopicID)) {
		t.Fatalf("refloat did not replace status message %d: %+v", entry.MsgID, calls)
	}
	if text := fmt.Sprint(calls[1].Params["text"]); !strings.HasPrefix(text, textPrefix) {
		t.Errorf("replacement did not retain status %v: %q", entry.State, text)
	}
	assertBusyButton(t, calls[1])
	return current.MsgID
}

func TestBusyTick_InterruptButtonLifecycle(t *testing.T) {
	bs, s, state := newBusyButtonRig(t)
	runBusyTick(bs)
	waitBusyButtonAction(t, bs, -1002, 7, func() bool { e, _ := bs.BusyStatus.Get(-1002, 7); return e.MsgID == 9001 })
	entry, _ := bs.BusyStatus.Get(-1002, 7)
	if entry.SessionID != "owner-session" {
		t.Fatalf("created owner = %q", entry.SessionID)
	}
	for i, next := range []stores.BusyState{stores.BusyWaiting, stores.BusyCompacting} {
		*state = next
		runBusyTick(bs)
		waitBusyButtonAction(t, bs, -1002, 7, func() bool { return s.Count("editMessageText") == i+1 })
	}
	entry, _ = bs.BusyStatus.Get(-1002, 7)
	entry.LastEditAt = time.Now().Add(-16 * time.Second)
	bs.BusyStatus.Update(entry)
	runBusyTick(bs)
	waitBusyButtonAction(t, bs, -1002, 7, func() bool { return s.Count("editMessageText") == 3 })
	entry, _ = bs.BusyStatus.Get(-1002, 7)
	started := entry.StartedAt
	entry.LastFloatAt = time.Now().Add(-3 * time.Second)
	bs.BusyStatus.Update(entry)
	helpers.FloatMarker.Mark(-1002, 7, time.Now())
	before := len(s.Calls())
	runBusyTick(bs)
	bs.Bot.WaitSends()
	calls := s.Calls()[before:]
	entry, _ = bs.BusyStatus.Get(-1002, 7)
	if len(calls) != 2 || calls[0].Method != "deleteMessage" || fmt.Sprint(calls[0].Params["message_id"]) != "9001" ||
		calls[1].Method != "sendMessage" || entry.MsgID != 9002 {
		t.Fatalf("refloat did not replace card 9001 with 9002: current=%d calls=%+v", entry.MsgID, calls)
	}
	if entry.SessionID != "owner-session" || !entry.StartedAt.Equal(started) {
		t.Errorf("refloat changed ownership or elapsed anchor: %+v", entry)
	}
	assertBusyButtonRequests(t, s)
	*state = stores.BusyIdle
	runBusyTick(bs)
	waitBusyButtonAction(t, bs, -1002, 7, func() bool { _, ok := bs.BusyStatus.Get(-1002, 7); return !ok })
	if s.Count("sendMessage") != 2 || s.Count("deleteMessage") != 2 {
		t.Errorf("lifecycle methods = %v, want two sends and deletes", s.Methods())
	}
}

func TestBusyTick_InterruptOwnerDeletedBeforeReplacement(t *testing.T) {
	for _, owner := range []string{"previous-session", ""} {
		t.Run("owner="+owner, func(t *testing.T) {
			bs, s, _ := newBusyButtonRig(t)
			now := time.Now()
			entry := newEntry(-1002, 7, 42, now, now, now, now)
			entry.SessionID = owner
			bs.BusyStatus.Update(*entry)
			var deletes atomic.Int32
			s.On("deleteMessage", func(map[string]interface{}) tgfake.Reply {
				if deletes.Add(1) == 1 {
					return tgfake.Reply{Err: "MESSAGE_DELETE_FORBIDDEN"}
				}
				return tgfake.Deleted()
			})
			runBusyTick(bs)
			waitBusyButtonAction(t, bs, -1002, 7, func() bool { return s.Count("deleteMessage") == 1 })
			retained, ok := bs.BusyStatus.Get(-1002, 7)
			if !ok || retained.MsgID != 42 || retained.SessionID != owner || s.Count("sendMessage") != 0 {
				t.Fatalf("failed deletion must retain old message for retry, got %+v present=%v", retained, ok)
			}
			runBusyTick(bs)
			waitBusyButtonAction(t, bs, -1002, 7, func() bool { _, ok := bs.BusyStatus.Get(-1002, 7); return !ok })
			if s.Count("sendMessage") != 0 {
				t.Fatal("replacement was sent in the deletion tick")
			}
			runBusyTick(bs)
			waitBusyButtonAction(t, bs, -1002, 7, func() bool { e, _ := bs.BusyStatus.Get(-1002, 7); return e.MsgID == 9001 })
			replacement, _ := bs.BusyStatus.Get(-1002, 7)
			if replacement.SessionID != "owner-session" {
				t.Fatalf("replacement owner = %q", replacement.SessionID)
			}
			assertBusyButtonRequests(t, s)
		})
	}
}

// newEntry is a test helper that builds a BusyStatusEntry with a live MsgID.
func newEntry(chatID int64, topicID, msgID int, startedAt, sentAt, lastEditAt, lastFloatAt time.Time) *stores.BusyStatusEntry {
	return &stores.BusyStatusEntry{
		ChatID:      chatID,
		TopicID:     topicID,
		MsgID:       msgID,
		StartedAt:   startedAt,
		SentAt:      sentAt,
		LastEditAt:  lastEditAt,
		LastFloatAt: lastFloatAt,
		State:       stores.BusyWorking,
	}
}

func TestDecideBusyAction_NilEntry(t *testing.T) {
	now := time.Now()

	// e==nil && running → create
	if got := decideBusyAction(nil, stores.BusyWorking, time.Time{}, false, now); got != busyCreate {
		t.Errorf("nil+running: want busyCreate, got %v", got)
	}
	// e==nil && !running → none
	if got := decideBusyAction(nil, stores.BusyIdle, time.Time{}, false, now); got != busyNone {
		t.Errorf("nil+!running: want busyNone, got %v", got)
	}
}

func TestDecideBusyAction_InFlight(t *testing.T) {
	now := time.Now()
	// MsgID==0 while running → none (in-flight create, not yet completed)
	e := &stores.BusyStatusEntry{MsgID: 0, SentAt: now.Add(-30 * time.Second)}
	if got := decideBusyAction(e, stores.BusyWorking, time.Time{}, false, now); got != busyNone {
		t.Errorf("in-flight running: want busyNone, got %v", got)
	}
	// MsgID==0 while idle → none (same: a placeholder is never deleted)
	if got := decideBusyAction(e, stores.BusyIdle, time.Time{}, false, now); got != busyNone {
		t.Errorf("in-flight idle: want busyNone, got %v", got)
	}
}

func TestDecideBusyAction_Refloat(t *testing.T) {
	now := time.Now()
	sentAt := now.Add(-30 * time.Second)
	lastFloatAt := now.Add(-3 * time.Second) // >=2s ago
	// lastMark is AFTER sentAt → re-float
	lastMark := now.Add(-25 * time.Second) // after sentAt
	e := newEntry(1, 0, 42, sentAt, sentAt, now.Add(-20*time.Second), lastFloatAt)

	if got := decideBusyAction(e, stores.BusyWorking, lastMark, false, now); got != busyRefloat {
		t.Errorf("refloat: want busyRefloat, got %v", got)
	}
}

func TestDecideBusyAction_Refloat_Backoff(t *testing.T) {
	now := time.Now()
	sentAt := now.Add(-30 * time.Second)
	lastFloatAt := now.Add(-3 * time.Second)
	lastMark := now.Add(-25 * time.Second)
	e := newEntry(1, 0, 42, sentAt, sentAt, now.Add(-20*time.Second), lastFloatAt)

	// In flood backoff → no refloat
	if got := decideBusyAction(e, stores.BusyWorking, lastMark, true, now); got == busyRefloat {
		t.Errorf("backoff-gated: refloat must not fire during backoff, got %v", got)
	}
}

func TestDecideBusyAction_Refloat_Debounce(t *testing.T) {
	now := time.Now()
	sentAt := now.Add(-30 * time.Second)
	// lastFloatAt < 2s ago → debounce blocks refloat
	lastFloatAt := now.Add(-1 * time.Second)
	lastMark := now.Add(-25 * time.Second)
	e := newEntry(1, 0, 42, sentAt, sentAt, now.Add(-20*time.Second), lastFloatAt)

	got := decideBusyAction(e, stores.BusyWorking, lastMark, false, now)
	if got == busyRefloat {
		t.Errorf("2s debounce: refloat must not fire < 2s after lastFloatAt, got %v", got)
	}
}

func TestDecideBusyAction_RefloatBeforeEdit(t *testing.T) {
	now := time.Now()
	sentAt := now.Add(-30 * time.Second)
	lastFloatAt := now.Add(-3 * time.Second)
	// lastEditAt also >15s ago → but refloat condition is met first → refloat wins
	lastEditAt := now.Add(-20 * time.Second)
	lastMark := now.Add(-25 * time.Second)
	e := newEntry(1, 0, 42, sentAt, sentAt, lastEditAt, lastFloatAt)

	if got := decideBusyAction(e, stores.BusyWorking, lastMark, false, now); got != busyRefloat {
		t.Errorf("precedence: want busyRefloat over busyEdit, got %v", got)
	}
}

func TestDecideBusyAction_Edit(t *testing.T) {
	now := time.Now()
	sentAt := now.Add(-30 * time.Second)
	lastFloatAt := now.Add(-3 * time.Second)
	// lastMark NOT after sentAt → no refloat; but lastEditAt >15s ago → edit
	lastMark := sentAt.Add(-5 * time.Second) // before sentAt
	lastEditAt := now.Add(-20 * time.Second)
	e := newEntry(1, 0, 42, sentAt, sentAt, lastEditAt, lastFloatAt)

	if got := decideBusyAction(e, stores.BusyWorking, lastMark, false, now); got != busyEdit {
		t.Errorf("edit: want busyEdit, got %v", got)
	}
}

func TestDecideBusyAction_Edit_Backoff(t *testing.T) {
	now := time.Now()
	sentAt := now.Add(-30 * time.Second)
	lastFloatAt := now.Add(-3 * time.Second)
	lastMark := sentAt.Add(-5 * time.Second)
	lastEditAt := now.Add(-20 * time.Second)
	e := newEntry(1, 0, 42, sentAt, sentAt, lastEditAt, lastFloatAt)

	// In flood backoff → no edit
	if got := decideBusyAction(e, stores.BusyWorking, lastMark, true, now); got == busyEdit {
		t.Errorf("backoff-gated: edit must not fire during backoff, got %v", got)
	}
}

// TestDecideBusyAction_E_FreshPostSendStampConsumesMark is the f29 E regression. With SentAt stamped by a
// FRESH time.Now() taken AFTER the send completes (the fix), a FloatMarker mark created DURING that send
// (tickNow < lastMark < postSendStamp) is CONSUMED by SentAt and must NOT spuriously re-float. Before the
// fix SentAt held the pre-I/O tick `now`, so such a mark satisfied lastMark.After(SentAt) and re-floated
// ~2s later. A mark created AFTER the post-send stamp still triggers a legit re-float (positive control).
func TestDecideBusyAction_E_FreshPostSendStampConsumesMark(t *testing.T) {
	tickNow := time.Now()
	postSendStamp := tickNow.Add(1 * time.Second)         // the send took ~1s; the fresh stamp is AFTER the tick
	markDuringSend := tickNow.Add(500 * time.Millisecond) // tickNow < mark < postSendStamp
	now := postSendStamp.Add(3 * time.Second)             // past the 2s LastFloatAt gate

	// busyCreate path with the fix: SentAt/LastFloatAt/LastEditAt = postSendStamp; StartedAt = tickNow.
	e := newEntry(1, 0, 42, tickNow, postSendStamp, postSendStamp, postSendStamp)
	if got := decideBusyAction(e, stores.BusyWorking, markDuringSend, false, now); got == busyRefloat {
		t.Errorf("f29 E: a mark created DURING the send (consumed by the fresh post-send SentAt) must NOT refloat, got %v", got)
	}

	// Chain: after a re-float, SentAt2 is a later post-send stamp; a mark before it must still not refloat.
	postSendStamp2 := now
	now2 := postSendStamp2.Add(3 * time.Second)
	markBeforeStamp2 := postSendStamp2.Add(-500 * time.Millisecond)
	e2 := newEntry(1, 0, 43, tickNow, postSendStamp2, postSendStamp2, postSendStamp2)
	if got := decideBusyAction(e2, stores.BusyWorking, markBeforeStamp2, false, now2); got == busyRefloat {
		t.Errorf("f29 E (chain): after a re-float, a mark before the fresh stamp must NOT refloat again, got %v", got)
	}

	// Positive control: a genuine outbound message AFTER the post-send stamp still triggers a legit refloat.
	markAfterStamp := postSendStamp.Add(500 * time.Millisecond) // > SentAt
	if got := decideBusyAction(e, stores.BusyWorking, markAfterStamp, false, now); got != busyRefloat {
		t.Errorf("f29 E: a mark created AFTER the send must still refloat (the fix must not over-suppress), got %v", got)
	}
}

func TestBusyDisplayName(t *testing.T) {
	cases := []struct {
		name       string
		tmuxTarget string
		want       string
	}{
		{"", "%1@/tmp/x", "%1"},
		{"mysession", "%1@/tmp/x", "mysession"},
		{"", "%3", "%3"},
		{"", "", ""},
	}
	for _, tc := range cases {
		got := busyDisplayName(tc.name, tc.tmuxTarget)
		if got != tc.want {
			t.Errorf("busyDisplayName(%q, %q) = %q, want %q", tc.name, tc.tmuxTarget, got, tc.want)
		}
	}
}

func TestStatusText(t *testing.T) {
	cases := []struct {
		elapsed time.Duration
		want    string
	}{
		{0, "⏳ [mybot] Working… (0s)"},
		{15 * time.Second, "⏳ [mybot] Working… (15s)"},
		{2*time.Minute + 15*time.Second, "⏳ [mybot] Working… (2m15s)"},
		{60 * time.Second, "⏳ [mybot] Working… (1m0s)"},
	}
	for _, tc := range cases {
		got := statusText("mybot", tc.elapsed, stores.BusyWorking, "")
		if got != tc.want {
			t.Errorf("statusText(%v) = %q, want %q", tc.elapsed, got, tc.want)
		}
	}
}

// TestStatusTextWaiting covers the stall text with the countdown copied from the pane.
func TestStatusTextWaiting(t *testing.T) {
	if got, want := statusText("mybot", 2*time.Minute+15*time.Second, stores.BusyWaiting, "4m 40s"), "⚠️ [mybot] Waiting for API response · retry in 4m 40s (2m15s)"; got != want {
		t.Errorf("waiting with countdown = %q, want %q", got, want)
	}
}

func TestStatusTextApproval(t *testing.T) {
	if got, want := statusText("agynote", 15*time.Second, stores.BusyApproval, ""), "🔐 [agynote] Waiting for approval (15s)"; got != want {
		t.Errorf("approval = %q, want %q", got, want)
	}
}

// TestStatusTextCompacting covers the compaction text: its own message, in English.
func TestStatusTextCompacting(t *testing.T) {
	if got, want := statusText("mybot", 2*time.Minute+15*time.Second, stores.BusyCompacting, ""), "🗜️ [mybot] Compacting conversation (2m15s)"; got != want {
		t.Errorf("compacting = %q, want %q", got, want)
	}
}

// TestDecideBusyAction_StateChange proves a change of the shown state (working, waiting, compacting) edits the
// message at the next tick, not at the 15s cadence: an entry edited 1s ago is left alone while the shown state
// is still right.
func TestDecideBusyAction_StateChange(t *testing.T) {
	now := time.Now()
	sentAt := now.Add(-30 * time.Second)
	e := newEntry(1, 0, 42, sentAt, sentAt, now.Add(-time.Second), now.Add(-3*time.Second))
	for _, c := range []struct {
		shown, current stores.BusyState
		want           busyAction
	}{
		{stores.BusyWorking, stores.BusyWorking, busyNone},
		{stores.BusyWorking, stores.BusyWaiting, busyEdit},
		{stores.BusyWaiting, stores.BusyWorking, busyEdit},
		{stores.BusyWorking, stores.BusyCompacting, busyEdit},
		{stores.BusyWorking, stores.BusyApproval, busyEdit},
		{stores.BusyApproval, stores.BusyWorking, busyEdit},
	} {
		e.State = c.shown
		if got := decideBusyAction(e, c.current, time.Time{}, false, now); got != c.want {
			t.Errorf("message shows %v, session now %v: want %v, got %v", c.shown, c.current, c.want, got)
		}
	}
}

func TestBusyTick_AGYApprovalPreservesWaitingUntilResolved(t *testing.T) {
	t.Cleanup(setTestConfigDir(t, t.TempDir()))
	const chatID, topicID = -1001, 0
	const sessionID = "native-session"
	if err := config.SaveRoutes(config.Routes{NameRouteMap: map[string]config.NameRoute{
		"approval": {ChatID: chatID},
	}}); err != nil {
		t.Fatal(err)
	}
	original, originalFloat, originalFlood := liveBusyState, helpers.FloatMarker, helpers.FloodBackoff
	helpers.FloatMarker, helpers.FloodBackoff = helpers.NewFloatMarkerStore(), nil
	live := stores.BusyIdle
	liveBusyState = func(_ *stores.HookRunningStateStore, _ string) (stores.BusyState, string, string) {
		return live, "", ""
	}
	t.Cleanup(func() {
		liveBusyState, helpers.FloatMarker, helpers.FloodBackoff = original, originalFloat, originalFlood
	})
	server := tgfake.New(t)
	scriptBusyMessageIDs(server, chatID)
	bs := &BotState{
		Bot:          server.Bot(t),
		SessionState: stores.NewSessionStateStore(t.TempDir()),
		HookRunning:  stores.NewHookRunningStateStore(),
		BusyStatus:   stores.NewBusyStatusStore(t.TempDir()),
		PendingWait:  stores.NewPendingWaitStore(),
		InjectQueue:  stores.NewInjectQueueStore(t.TempDir()),
	}
	const target = "%91@/tmp/tg-cli-busy-approval-test.sock"
	bs.SessionState.Add(sessionID, target, "/work", "")
	bs.SessionState.SetBackend(sessionID, "agy")
	bs.SessionState.SetName(sessionID, "approval")
	bs.PendingWait.Register(&stores.PendingWaitEntry{
		UUID: "native-approval", SessionID: sessionID, TmuxTarget: target, ToolName: "Bash",
	})
	bs.InjectQueue.Enqueue(target, stores.InjectItem{Text: "a later message"})
	bs.HookRunning.SetBusyState(target, stores.BusyWorking, "")
	runBusyTick(bs)
	if state, _ := bs.HookRunning.GetBusyState(target); state != stores.BusyApproval {
		t.Fatalf("pending native approval became state %v", state)
	}
	waitBusyButtonAction(t, bs, chatID, topicID, func() bool {
		entry, ok := bs.BusyStatus.Get(chatID, topicID)
		return ok && entry.MsgID != 0
	})
	entry, _ := bs.BusyStatus.Get(chatID, topicID)
	if entry.SessionID != sessionID || entry.State != stores.BusyApproval {
		t.Fatalf("new approval button bound to wrong status: %+v", entry)
	}
	const approvalText = "🔐 [approval] Waiting for approval ("
	send := server.Calls()[0]
	if text := fmt.Sprint(send.Params["text"]); !strings.HasPrefix(text, approvalText) || strings.Contains(text, "API response") {
		t.Fatalf("incorrect approval status message: %q", text)
	}
	assertBusyButton(t, send)

	entry.LastEditAt = time.Now().Add(-16 * time.Second)
	bs.BusyStatus.Update(entry)
	runBusyTick(bs)
	waitBusyButtonAction(t, bs, chatID, topicID, func() bool { return server.Count("editMessageText") == 1 })
	edited, _ := bs.BusyStatus.Get(chatID, topicID)
	if edited.SessionID != sessionID || edited.State != stores.BusyApproval || edited.MsgID != entry.MsgID {
		t.Fatalf("approval edit changed status or owner: before=%+v after=%+v", entry, edited)
	}
	edit := server.Calls()[1]
	if text := fmt.Sprint(edit.Params["text"]); !strings.HasPrefix(text, approvalText) ||
		fmt.Sprint(edit.Params["message_id"]) != fmt.Sprint(entry.MsgID) {
		t.Fatalf("incorrect approval edit: %+v", edit)
	}
	assertBusyButton(t, edit)
	assertBusyButtonRefloat(t, bs, server, edited, approvalText)

	if !bs.InjectQueue.HasItems(target) {
		t.Fatal("approval wait released queued input")
	}
	bs.PendingWait.ResolveIfUnresolved("native-approval", stores.WaitEvent{Type: "cancel"})
	live = stores.BusyWorking
	runBusyTick(bs)
	if state, _ := bs.HookRunning.GetBusyState(target); state != stores.BusyWorking {
		t.Fatalf("resolved approval kept state %v", state)
	}
	waitBusyButtonAction(t, bs, chatID, topicID, func() bool {
		entry, ok := bs.BusyStatus.Get(chatID, topicID)
		return ok && entry.State == stores.BusyWorking
	})
	// An unresolved entry belonging to the replaced session cannot keep this one waiting.
	bs.PendingWait.Register(&stores.PendingWaitEntry{
		UUID: "old-approval", SessionID: "old-session", TmuxTarget: target, ToolName: "Bash",
	})
	entry, _ = bs.BusyStatus.Get(chatID, topicID)
	entry.LastEditAt = time.Now().Add(-16 * time.Second)
	bs.BusyStatus.Update(entry)
	runBusyTick(bs)
	waitBusyButtonAction(t, bs, chatID, topicID, func() bool { return server.Count("editMessageText") == 3 })
	if state, _ := bs.HookRunning.GetBusyState(target); state != stores.BusyWorking {
		t.Fatalf("old session's approval changed current state to %v", state)
	}
}

func TestBusyTick_AGYCompactingFromPane(t *testing.T) {
	idle := agyQueueComposer("")
	compact := "⣻  Compacting conversation… (31s · esc to cancel)\n" +
		"└ Tip: Press esc to interrupt generation.\n" +
		"▸ queued text (alt+m to send immediately)\n" +
		strings.Replace(idle, "? for shortcuts", "Press up to edit queued messages", 1)
	working := "⣷  Generating...\n" + strings.Replace(idle, "? for shortcuts", "esc to cancel", 1)
	rig, tmux, _, _ := newAGYQueueReceiptRig(t, compact, helpers.AGYCompacting)
	bs := rig.bs
	originalFloat, originalFlood := helpers.FloatMarker, helpers.FloodBackoff
	helpers.FloatMarker, helpers.FloodBackoff = helpers.NewFloatMarkerStore(), nil
	t.Cleanup(func() { helpers.FloatMarker, helpers.FloodBackoff = originalFloat, originalFlood })
	bs.BusyStatus = stores.NewBusyStatusStore(t.TempDir())
	const chatID, topicID = -1001, 17
	scriptBusyMessageIDs(rig.tg, chatID)
	if err := config.SaveRoutes(config.Routes{NameRouteMap: map[string]config.NameRoute{
		"agy-receipts": {ChatID: chatID, TopicID: topicID},
	}}); err != nil {
		t.Fatal(err)
	}
	target, err := injector.ParseTarget(tmux)
	if err != nil {
		t.Fatal(err)
	}
	tty, err := injector.TmuxCmd(target, "display-message", "-p", "-t", target.PaneID, "#{pane_tty}").Output()
	if err != nil {
		t.Fatal(err)
	}
	terminal, err := os.OpenFile(strings.TrimSpace(string(tty)), os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = terminal.Close() })
	paint := func(screen string, expected helpers.AGYInputState) {
		t.Helper()
		if _, err := terminal.WriteString("\x1b[2J\x1b[H" + strings.ReplaceAll(screen, "\n", "\r\n")); err != nil {
			t.Fatal(err)
		}
		waitUntil(t, 2*time.Second, func() bool {
			view, err := helpers.ReadAGYView(target)
			return err == nil && view.State == expected
		})
	}
	var messageID int
	for _, step := range []struct {
		screen, method, text string
		input                helpers.AGYInputState
		state                stores.BusyState
	}{
		{compact, "sendMessage", "🗜️ [agy-receipts] Compacting conversation (", helpers.AGYCompacting, stores.BusyCompacting},
		{working, "editMessageText", "⏳ [agy-receipts] Working… (", helpers.AGYWorking, stores.BusyWorking},
		{compact, "editMessageText", "🗜️ [agy-receipts] Compacting conversation (", helpers.AGYCompacting, stores.BusyCompacting},
		{idle, "deleteMessage", "", helpers.AGYEmpty, stores.BusyIdle},
	} {
		paint(step.screen, step.input)
		priorCalls := len(rig.tg.Calls())
		runBusyTick(bs)
		if state, _ := bs.HookRunning.GetBusyState(tmux); state != step.state {
			t.Fatalf("live busy state = %v, want %v", state, step.state)
		}
		waitBusyButtonAction(t, bs, chatID, topicID, func() bool {
			entry, exists := bs.BusyStatus.Get(chatID, topicID)
			if step.state == stores.BusyIdle {
				return !exists
			}
			return exists && entry.MsgID != 0 && entry.State == step.state
		})
		entry, _ := bs.BusyStatus.Get(chatID, topicID)
		if step.state != stores.BusyIdle && entry.SessionID != "agy-receipts" {
			t.Fatalf("wrong owner after %s: %+v", step.method, entry)
		}
		if step.method == "sendMessage" {
			messageID = entry.MsgID
		}
		calls := rig.tg.Calls()[priorCalls:]
		if len(calls) != 1 || calls[0].Method != step.method || fmt.Sprint(calls[0].Params["chat_id"]) != fmt.Sprint(chatID) {
			t.Fatalf("expected one %s in chat %d, got %+v", step.method, chatID, calls)
		}
		params := calls[0].Params
		if step.text != "" && !strings.HasPrefix(fmt.Sprint(params["text"]), step.text) {
			t.Fatalf("%s text = %q, want prefix %q", step.method, params["text"], step.text)
		}
		if step.state != stores.BusyIdle {
			assertBusyButton(t, calls[0])
		}
		if step.method == "sendMessage" {
			if fmt.Sprint(params["message_thread_id"]) != fmt.Sprint(topicID) {
				t.Fatalf("status was sent in the wrong topic: %+v", params)
			}
		} else if fmt.Sprint(params["message_id"]) != fmt.Sprint(messageID) {
			t.Fatalf("%s changed status message %d: %+v", step.method, messageID, params)
		}
		if step.method == "editMessageText" && step.state == stores.BusyCompacting {
			messageID = assertBusyButtonRefloat(t, bs, rig.tg, entry, step.text)
		}
	}
}

// TestBusyTick_StatusMessageOnlyForSingleSessionGroupRoute covers where a working session can be routed: an
// unnamed session falls back to the private chat (the paired user's own chat), two sessions bound to the same
// group chat share one route, and a second session that is idle must not make the shared route show and drop a
// message as the first one runs. None of these gets a busy status message; a working session alone on a group
// route does, and its message follows the session: edited when it starts to compact, deleted at the first tick that
// reads idle.
func TestBusyTick_StatusMessageOnlyForSingleSessionGroupRoute(t *testing.T) {
	t.Cleanup(setTestConfigDir(t, t.TempDir()))
	routes := config.Routes{NameRouteMap: map[string]config.NameRoute{}}
	for name, chat := range map[string]int64{"grp": -1002, "shared-a": -1003, "shared-b": -1003, "mixed-a": -1004, "mixed-b": -1004} {
		routes.NameRouteMap[name] = config.NameRoute{ChatID: chat}
	}
	if err := config.SaveRoutes(routes); err != nil {
		t.Fatal(err)
	}
	if err := config.SaveCredentials(config.Credentials{PairingAllow: config.PairingAllow{DefaultChatID: "5001"}}); err != nil {
		t.Fatal(err)
	}
	const idleTarget = "%6@/tmp/tg-cli-test-none"
	busy, codexTitle := stores.BusyWorking, ""
	orig := liveBusyState
	liveBusyState = func(_ *stores.HookRunningStateStore, target string) (stores.BusyState, string, string) {
		if target == idleTarget {
			return stores.BusyIdle, "", codexTitle
		}
		return busy, "", codexTitle
	}
	t.Cleanup(func() { liveBusyState = orig })
	s := tgfake.New(t)
	bs := &BotState{
		Bot:          s.Bot(t),
		SessionState: stores.NewSessionStateStore(t.TempDir()),
		HookRunning:  stores.NewHookRunningStateStore(),
		BusyStatus:   stores.NewBusyStatusStore(t.TempDir()),
	}
	for i, name := range []string{"", "grp", "shared-a", "shared-b", "mixed-a", "mixed-b"} {
		sid := fmt.Sprintf("sess-%d", i)
		bs.SessionState.Add(sid, fmt.Sprintf("%%%d@/tmp/tg-cli-test-none", i+1), "/work", "")
		if name != "" {
			bs.SessionState.SetName(sid, name)
		}
	}
	runBusyTick(bs)
	waitUntil(t, 2*time.Second, func() bool { return s.Count("sendMessage") > 0 })
	time.Sleep(200 * time.Millisecond)
	var chats []string
	for _, c := range s.Calls() {
		if c.Method == "sendMessage" {
			chats = append(chats, fmt.Sprint(c.Params["chat_id"]))
		}
	}
	if len(chats) != 1 || chats[0] != "-1002" {
		t.Errorf("busy status messages went to chats %v, want only the single-session group route -1002", chats)
	}
	// The session starts to compact: one edit at the next tick, none at the tick after (the entry holds the shown state).
	busy = stores.BusyCompacting
	runBusyTick(bs)
	waitUntil(t, 2*time.Second, func() bool { return s.Count("editMessageText") > 0 })
	runBusyTick(bs)
	time.Sleep(200 * time.Millisecond)
	if n := s.Count("editMessageText"); n != 1 {
		t.Errorf("%d edits in two ticks of a compacting session, want 1", n)
	}
	// The session turns idle: the very next tick deletes the message.
	busy = stores.BusyIdle
	runBusyTick(bs)
	waitUntil(t, 2*time.Second, func() bool { return s.Count("deleteMessage") > 0 })

	// Restored warnings stay quiet, and a new warning requires a current exclusive route at send time.
	bs.MessageQueue = stores.NewSessionEventStore()
	bs.SessionState.LoadFromFile()
	checkWarning := func(title string, count int, afterTick func()) {
		codexTitle = title
		runBusyTick(bs)
		if afterTick != nil {
			afterTick()
		}
		for sid := range bs.SessionState.All() {
			_ = bs.MessageQueue.Dispatch(sid, "test:drain-warning", func() error { return nil })
		}
		if got := s.Count("sendRichMessage"); got != count {
			t.Fatalf("warning count after %q = %d, want %d", title, got, count)
		}
	}
	const pending = "[ ! ] Action Required | project"
	checkWarning(pending, 0, nil)
	checkWarning("project", 0, nil)
	release := make(chan struct{})
	bs.MessageQueue.DispatchAsync("sess-1", "test:hold-warning", func() error { <-release; return nil })
	checkWarning(pending, 0, func() {
		routes.NameRouteMap["grp"] = config.NameRoute{ChatID: -1002, TopicID: 7}
		bs.SessionState.Add("private-codex", "%7@/tmp/tg-cli-test-none", "/work", "")
		routes.NameRouteMap["private-codex"] = config.NameRoute{ChatID: 5002}
		err := config.SaveRoutes(routes)
		close(release)
		if err != nil {
			t.Fatal(err)
		}
	})
	checkWarning("project", 0, nil)
	checkWarning(pending, 1, nil)
}

// TestBusyTick_CodexErrorTurnNotifies covers the end of a codex turn that ended on an API error: codex has no hook
// there, so the loop reads the rollout file at the busy→idle change. The route of the session whose rollout holds
// an error turn gets ONE Run Error message; a session whose rollout file is gone gets none; the next tick (the
// stored state is idle by then) sends nothing more.
func TestBusyTick_CodexErrorTurnNotifies(t *testing.T) {
	t.Cleanup(setTestConfigDir(t, t.TempDir()))
	if err := config.SaveRoutes(config.Routes{NameRouteMap: map[string]config.NameRoute{"cx-err": {ChatID: -1005}, "cx-gone": {ChatID: -1006}}}); err != nil {
		t.Fatal(err)
	}
	if err := config.SaveCredentials(config.Credentials{PairingAllow: config.PairingAllow{DefaultChatID: "5001"}}); err != nil {
		t.Fatal(err)
	}
	orig := liveBusyState
	liveBusyState = func(*stores.HookRunningStateStore, string) (stores.BusyState, string, string) {
		return stores.BusyIdle, "", ""
	}
	t.Cleanup(func() { liveBusyState = orig })
	s := tgfake.New(t)
	bs := &BotState{
		Bot:          s.Bot(t),
		SessionState: stores.NewSessionStateStore(t.TempDir()),
		HookRunning:  stores.NewHookRunningStateStore(),
		BusyStatus:   stores.NewBusyStatusStore(t.TempDir()),
		MessageQueue: stores.NewSessionEventStore(),
		InjectQueue:  stores.NewInjectQueueStore(t.TempDir()),
		CompactTools: stores.NewCompactToolStore(),
	}
	rollouts := map[string]string{"cx-err": "../tests/fixtures/codex-rollout/error-turn.jsonl", "cx-gone": filepath.Join(t.TempDir(), "gone.jsonl")}
	for i, name := range []string{"cx-err", "cx-gone"} {
		target := fmt.Sprintf("%%%d@/tmp/tg-cli-test-none", 11+i)
		bs.SessionState.Add("sid-"+name, target, "/work", rollouts[name])
		bs.SessionState.SetName("sid-"+name, name)
		bs.SessionState.SetBackend("sid-"+name, "codex")
		bs.HookRunning.SetBusyState(target, stores.BusyWorking, "")
	}
	tickAndDrain := func() {
		runBusyTick(bs)
		// Wait for both notifications to finish, including the warning from the missing rollout.
		for _, sid := range []string{"sid-cx-err", "sid-cx-gone"} {
			if err := bs.MessageQueue.Dispatch(sid, "test:drain-codex-notification", func() error { return nil }); err != nil {
				t.Fatal(err)
			}
		}
	}
	tickAndDrain()
	if s.Count("sendRichMessage") == 0 {
		t.Fatal("first busy tick did not send the Codex error")
	}
	tickAndDrain()
	var sent []string
	for _, c := range s.Calls() {
		if c.Method == "sendRichMessage" || c.Method == "sendMessage" {
			sent = append(sent, fmt.Sprint(c.Params["chat_id"], " ", c.Params["rich_message"], c.Params["text"]))
		}
	}
	if len(sent) != 1 || !strings.HasPrefix(sent[0], "-1005 ") || !strings.Contains(sent[0], "Run Error") ||
		!strings.Contains(sent[0], "⚠️ codex run error") || !strings.Contains(sent[0], "The usage limit of this test account is reached.") {
		t.Errorf("messages sent = %q, want exactly one to chat -1005 holding Run Error, the codex run error line and the rollout's message", sent)
	}
}

func TestBusyLateReceiptAfterRefloat(t *testing.T) {
	const chat, topic = -1002, 7
	for _, lost := range []int{1, 2} {
		t.Run(fmt.Sprintf("lost-%d", lost), func(t *testing.T) {
			bs, _, state := newBusyButtonRig(t)
			archive := helpers.Archive
			helpers.Archive = nil
			t.Cleanup(func() { helpers.Archive = archive })
			r := &delayedReceiptRPC{lose: map[int]bool{lost: true}}
			r.attach(t, bs)
			dir := t.TempDir()
			bs.BusyStatus = stores.NewBusyStatusStore(dir)
			if err := restoreBusyStatus(bs); err != nil {
				t.Fatal(err)
			}
			runBusyTick(bs)
			waitBusyButtonAction(t, bs, chat, topic, func() bool { e, _ := bs.BusyStatus.Get(chat, topic); return e.RandomID != 0 })
			first, _ := bs.BusyStatus.Get(chat, topic)
			if lost == 2 {
				first.LastFloatAt = time.Now().Add(-3 * time.Second)
				if err := bs.BusyStatus.Update(first); err != nil {
					t.Fatal(err)
				}
				helpers.FloatMarker.Mark(chat, topic, time.Now())
				runBusyTick(bs)
				waitBusyButtonAction(t, bs, chat, topic, func() bool {
					e, _ := bs.BusyStatus.Get(chat, topic)
					return e.RandomID != 0 && e.RandomID != first.RandomID
				})
			}
			pending, _ := bs.BusyStatus.Get(chat, topic)
			if pending.MsgID != 0 || pending.RandomID != r.sent[lost-1] || !pending.StartedAt.Equal(first.StartedAt) {
				t.Fatalf("wrong pending card %+v", pending)
			}
			if id, err := helpers.RetrySend(bs.Bot, chat, "follow-up", helpers.SendOpts{TopicID: topic}); err != nil || id != lost+1 {
				t.Fatal("ordinary send blocked")
			}
			bs.Bot.ClosePending()
			bs.BusyStatus = stores.NewBusyStatusStore(dir)
			if err := bs.Bot.OpenPending(t.Context()); err != nil {
				t.Fatal(err)
			}
			if err := restoreBusyStatus(bs); err != nil {
				t.Fatal(err)
			}
			if e, ok := bs.BusyStatus.Get(chat, topic); !ok || e.RandomID != pending.RandomID {
				t.Fatal("restart discarded pending card")
			}
			if lost == 1 {
				*state = stores.BusyIdle
			} else {
				bs.SessionState.Remove("owner-session")
				bs.SessionState.Add("replacement", "%2@/tmp/tg-cli-test-none", "/work", "")
				bs.SessionState.SetName("replacement", "owner")
			}
			runBusyTick(bs)
			waitBusyButtonAction(t, bs, chat, topic, func() bool { _, ok := bs.BusyStatus.Get(chat, topic); return !ok })
			*state = stores.BusyWorking
			runBusyTick(bs)
			waitBusyButtonAction(t, bs, chat, topic, func() bool { e, ok := bs.BusyStatus.Get(chat, topic); return ok && e.MsgID == lost+2 })
			current, _ := bs.BusyStatus.Get(chat, topic)
			r.confirm(t, bs, lost)
			stop := runReceiptRecovery(t, bs)
			defer stop()
			awaitReceiptCount(t, bs, 0)
			r.confirm(t, bs, lost)
			if e, ok := bs.BusyStatus.Get(chat, topic); !ok || e != current {
				t.Fatal("late receipt removed the new card")
			}
			*state = stores.BusyWaiting
			runBusyTick(bs)
			waitBusyButtonAction(t, bs, chat, topic, func() bool { e, _ := bs.BusyStatus.Get(chat, topic); return e.State == stores.BusyWaiting })
			want := []int{1}
			if lost == 2 {
				want = append(want, 2)
			}
			r.mu.Lock()
			defer r.mu.Unlock()
			if !slices.Equal(r.deletes, want) || !slices.Equal(r.edits, []int{current.MsgID}) || len(r.sent) != lost+2 {
				t.Fatalf("deletes=%v edits=%v sends=%d", r.deletes, r.edits, len(r.sent))
			}
		})
	}
}

func TestBusyCrashBeforeRandomIDWrite(t *testing.T) {
	bs, _, _ := newBusyButtonRig(t)
	r := &delayedReceiptRPC{}
	r.attach(t, bs)
	dir := t.TempDir()
	s := stores.NewBusyStatusStore(dir)
	if err := s.Load(bs.Bot.BotID); err != nil {
		t.Fatal(err)
	}
	e := stores.BusyStatusEntry{ChatID: -1002, TopicID: 7, SessionID: "owner-session", StartedAt: time.Now(), State: stores.BusyWorking}
	if err := s.Update(e); err != nil {
		t.Fatal(err)
	}
	id, err := bs.Bot.Prepare(t.Context(), telegram.PendingSend{ChatID: e.ChatID, TopicID: e.TopicID,
		Owner:   telegram.Owner{Kind: "busy", SessionID: e.SessionID, StartedAt: e.StartedAt, State: int(e.State)},
		Payload: telegram.Payload{Text: statusText("owner", 0, e.State, ""), NoFloat: true, Silent: true, Markup: helpers.BusyInterruptKeyboard()}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	bs.Bot.ClosePending()
	if err := bs.Bot.OpenPending(t.Context()); err != nil {
		t.Fatal(err)
	}
	bs.BusyStatus = stores.NewBusyStatusStore(dir)
	if err := restoreBusyStatus(bs); err != nil {
		t.Fatal(err)
	}
	stop := runReceiptRecovery(t, bs)
	awaitReceiptCount(t, bs, 0)
	stop()
	got, ok := bs.BusyStatus.Get(e.ChatID, e.TopicID)
	if !ok || got.RandomID != id || got.MsgID != 1 || got.SentAt.IsZero() || !got.StartedAt.Equal(e.StartedAt) || !slices.Equal(r.sent, []int64{id}) || len(r.deletes) != 0 {
		t.Fatal("startup did not recover the original Working send")
	}
}
