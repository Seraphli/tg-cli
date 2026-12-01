package handlers

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/Seraphli/tg-cli/cmd/stores"
	"github.com/Seraphli/tg-cli/internal/config"
	"github.com/Seraphli/tg-cli/internal/tgfake"
	tele "gopkg.in/telebot.v3"
)

// The recording pane is a unit-test input sink, not a substitute for the separate real-CLI E2E.
func newBusyInterruptEnv(t *testing.T, pending bool) *mediaEnv {
	t.Helper()
	e := newMediaEnv(t, func(string) *tgfake.Reply { return nil })
	dir := t.TempDir()
	e.bs.BusyStatus = stores.NewBusyStatusStore(dir)
	e.bs.BusyStatus.Update(stores.BusyStatusEntry{ChatID: forumChat.ID, TopicID: 12, MsgID: 71, SessionID: "sess-troot"})
	// Exercise ownership after a persisted-store reload as well as the in-memory update path.
	e.bs.BusyStatus = stores.NewBusyStatusStore(dir)
	e.bs.BusyStatus.Load()
	if pending {
		e.bs.PendingWait.Register(&stores.PendingWaitEntry{UUID: "busy-permission", SessionID: "sess-troot", TmuxTarget: e.pane, ToolName: "Bash"})
	}
	return e
}

func busyButtonCallback(id string) *tele.Callback {
	return &tele.Callback{ID: id, Sender: &tele.User{ID: 1}, Message: topicRootMsg(71, "⏳ [troot] Working… (1s)"), Data: "\fbusy_interrupt"}
}

func assertBusyButtonResponse(t *testing.T, e *mediaEnv, want string) {
	t.Helper()
	calls := e.calls("answerCallbackQuery")
	if len(calls) == 0 {
		t.Fatal("button did not answer the callback")
	}
	if got := fmt.Sprint(calls[len(calls)-1].Params["text"]); !strings.Contains(got, want) {
		t.Fatalf("callback response = %q, want %q", got, want)
	}
}

func TestBusyInterrupt_RejectsInvalidMessages(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(*testing.T, *mediaEnv, *tele.Callback)
		want   string
	}{
		{"old message", func(_ *testing.T, _ *mediaEnv, cb *tele.Callback) { cb.Message.ID-- }, "expired"},
		{"wrong chat", func(_ *testing.T, _ *mediaEnv, cb *tele.Callback) {
			cb.Message.Chat = &tele.Chat{ID: plainChat.ID, Type: tele.ChatGroup}
		}, "expired"},
		{"wrong topic", func(_ *testing.T, _ *mediaEnv, cb *tele.Callback) { cb.Message.ThreadID++ }, "expired"},
		{"no message", func(_ *testing.T, _ *mediaEnv, cb *tele.Callback) { cb.Message = nil }, "expired"},
		{"no chat", func(_ *testing.T, _ *mediaEnv, cb *tele.Callback) { cb.Message.Chat = nil }, "expired"},
		{"no sender", func(_ *testing.T, _ *mediaEnv, cb *tele.Callback) { cb.Sender = nil }, "expired"},
		{"zero message", func(_ *testing.T, _ *mediaEnv, cb *tele.Callback) { cb.Message.ID = 0 }, "expired"},
		{"deleted entry", func(_ *testing.T, e *mediaEnv, _ *tele.Callback) { e.bs.BusyStatus.Delete(forumChat.ID, 12) }, "expired"},
		{"empty owner", func(_ *testing.T, e *mediaEnv, _ *tele.Callback) {
			entry, _ := e.bs.BusyStatus.Get(forumChat.ID, 12)
			entry.SessionID = ""
			e.bs.BusyStatus.Update(entry)
		}, "expired"},
		{"removed session", func(_ *testing.T, e *mediaEnv, _ *tele.Callback) { e.bs.SessionState.Remove("sess-troot") }, "expired"},
		{"replacement session", func(_ *testing.T, e *mediaEnv, _ *tele.Callback) {
			e.bs.SessionState.Add("replacement-session", e.pane, "/work", "")
		}, "expired"},
		{"rebound route", func(t *testing.T, _ *mediaEnv, _ *tele.Callback) {
			if err := config.SaveRoutes(config.Routes{NameRouteMap: map[string]config.NameRoute{"troot": {ChatID: forumChat.ID, TopicID: 13}}}); err != nil {
				t.Fatal(err)
			}
		}, "expired"},
		{"shared route", func(t *testing.T, e *mediaEnv, _ *tele.Callback) {
			e.bs.SessionState.Add("peer-session", "%99@/tmp/tg-cli-test-none", "/work", "")
			e.bs.SessionState.SetName("peer-session", "peer")
			if err := config.SaveRoutes(config.Routes{NameRouteMap: map[string]config.NameRoute{
				"troot": {ChatID: forumChat.ID, TopicID: 12}, "peer": {ChatID: forumChat.ID, TopicID: 12},
			}}); err != nil {
				t.Fatal(err)
			}
		}, "expired"},
		{"unpaired", func(t *testing.T, _ *mediaEnv, _ *tele.Callback) {
			if err := config.SaveCredentials(config.Credentials{}); err != nil {
				t.Fatal(err)
			}
		}, "Not paired"},
		{"refresh in flight", func(t *testing.T, e *mediaEnv, _ *tele.Callback) {
			key := fmt.Sprintf("%d:12", forumChat.ID)
			if !e.bs.BusyStatus.TryBeginAction(key) {
				t.Fatal("could not claim refresh action")
			}
			t.Cleanup(func() { e.bs.BusyStatus.EndAction(key) })
		}, "Status is updating"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newBusyInterruptEnv(t, true)
			cb := busyButtonCallback(tc.name)
			tc.change(t, e, cb)
			e.bot.ProcessUpdate(tele.Update{Callback: cb})
			assertBusyButtonResponse(t, e, tc.want)
			e.expectPasted(t, "")
			if pending, _ := e.bs.PendingWait.Get("busy-permission"); pending.Resolved {
				t.Fatal("invalid button cancelled the session's pending permission")
			}
		})
	}
}

func TestBusyInterrupt_CancelsPermissionAndConsumesButton(t *testing.T) {
	e := newBusyInterruptEnv(t, true)
	// A paired user may use the button without separately pairing the group.
	if err := config.SaveCredentials(config.Credentials{PairingAllow: config.PairingAllow{IDs: []string{"1"}}}); err != nil {
		t.Fatal(err)
	}
	e.bot.ProcessUpdate(tele.Update{Callback: busyButtonCallback("first")})
	assertBusyButtonResponse(t, e, "Escape sent")
	e.expectPasted(t, "^[")
	entry, _ := e.bs.BusyStatus.Get(forumChat.ID, 12)
	if entry.SessionID != "" || entry.MsgID != 71 {
		t.Fatalf("consumed entry = %+v, want no owner and message retained for deletion", entry)
	}
	if pending, _ := e.bs.PendingWait.Get("busy-permission"); !pending.Resolved {
		t.Fatal("the existing permission-cancellation path was not used")
	}
	// Make the session busy again before replaying the old callback: it must not send another Escape.
	e.bs.PendingWait.Register(&stores.PendingWaitEntry{UUID: "next-permission", SessionID: "sess-troot", TmuxTarget: e.pane, ToolName: "Bash"})
	e.bot.ProcessUpdate(tele.Update{Callback: busyButtonCallback("repeat")})
	assertBusyButtonResponse(t, e, "expired")
	e.expectPasted(t, "^[")
	if pending, _ := e.bs.PendingWait.Get("next-permission"); pending.Resolved {
		t.Fatal("repeated click interrupted the next pending operation")
	}
}

func TestBusyInterrupt_IdleConsumesWithoutEscape(t *testing.T) {
	e := newBusyInterruptEnv(t, false)
	e.bot.ProcessUpdate(tele.Update{Callback: busyButtonCallback("idle")})
	assertBusyButtonResponse(t, e, "Agent is idle, nothing sent")
	e.expectPasted(t, "")
	if entry, _ := e.bs.BusyStatus.Get(forumChat.ID, 12); entry.SessionID != "" {
		t.Fatalf("idle button still has owner %q", entry.SessionID)
	}
}

func TestBusyInterrupt_ErrorLeavesButtonRetryable(t *testing.T) {
	e := newBusyInterruptEnv(t, true)
	e.bs.SessionState.Add("sess-troot", "%1@/tmp/tg-cli-missing-test-socket", "/work", "")
	e.bot.ProcessUpdate(tele.Update{Callback: busyButtonCallback("error")})
	assertBusyButtonResponse(t, e, "Escape failed")
	if entry, _ := e.bs.BusyStatus.Get(forumChat.ID, 12); entry.SessionID != "sess-troot" {
		t.Fatalf("failed interrupt consumed owner: %+v", entry)
	}
	e.expectPasted(t, "")
	e.bs.SessionState.Add("sess-troot", e.pane, "/work", "")
	e.bot.ProcessUpdate(tele.Update{Callback: busyButtonCallback("retry")})
	assertBusyButtonResponse(t, e, "Escape sent")
	e.expectPasted(t, "^[")
}

func TestBusyInterrupt_ConcurrentClickSharesActionLock(t *testing.T) {
	e := newBusyInterruptEnv(t, true)
	responding, release, done := make(chan struct{}), make(chan struct{}), make(chan struct{})
	e.s.On("answerCallbackQuery", func(p map[string]interface{}) tgfake.Reply {
		if p["callback_query_id"] == "first" {
			close(responding)
			<-release
		}
		return tgfake.Reply{Result: true}
	})
	defer func() { close(release); <-done }()
	go func() {
		e.bot.ProcessUpdate(tele.Update{Callback: busyButtonCallback("first")})
		close(done)
	}()
	select {
	case <-responding:
	case <-time.After(5 * time.Second):
		t.Fatal("first click did not reach its response")
	}
	e.bot.ProcessUpdate(tele.Update{Callback: busyButtonCallback("second")})
	assertBusyButtonResponse(t, e, "Status is updating")
	e.expectPasted(t, "^[")
}
