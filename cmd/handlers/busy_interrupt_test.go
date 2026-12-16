package handlers

import (
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path"
	"path/filepath"
	"runtime"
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
	"github.com/gotd/td/tg"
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
	e.bs.BusyStatus.Load(e.bs.Bot.BotID)
	if pending {
		e.bs.PendingWait.Register(&stores.PendingWaitEntry{UUID: "busy-permission", SessionID: "sess-troot", TmuxTarget: e.pane, ToolName: "Bash"})
	}
	return e
}

func busyButtonCallback(id string) *incoming {
	m := topicRootMsg(71, "⏳ [troot] Working… (1s)")
	q := tgfake.Query(m, "\fbusy_interrupt")
	if id != "first" {
		q.QueryID = 2
	}
	return &incoming{msg: m, query: q}
}

func (e *topicRootEnv) interrupt(cb *incoming) {
	if cb.msg != nil {
		cb.query.MsgID = cb.msg.ID
		cb.query.Peer = cb.msg.PeerID
		cb.msg.ReplyMarkup = helpers.Keyboard(helpers.Row(helpers.Button("Interrupt", "busy_interrupt")))
	}
	if err := e.callbacks.DispatchCallback(e.bot.Context, e.bot, cb.query, cb.msg); err != nil {
		panic(err)
	}
}

func assertBusyButtonResponse(t *testing.T, server *tgfake.Server, want string) {
	t.Helper()
	calls := server.Calls()
	for i := len(calls) - 1; i >= 0; i-- {
		if calls[i].Method == "answerCallbackQuery" {
			if got := fmt.Sprint(calls[i].Params["text"]); !strings.Contains(strings.ToLower(got), strings.ToLower(want)) {
				t.Fatalf("callback response = %q, want %q", got, want)
			}
			return
		}
	}
	t.Fatal("button did not answer the callback")
}

func TestBusyInterrupt_RejectsInvalidMessages(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(*testing.T, *mediaEnv, *incoming)
		want   string
	}{
		{"old message", func(_ *testing.T, _ *mediaEnv, cb *incoming) { cb.msg.ID-- }, "expired"},
		{"wrong chat", func(_ *testing.T, _ *mediaEnv, cb *incoming) {
			cb.msg.PeerID = telegram.MessageAt(plainChat.ID, 71).PeerID
		}, "expired"},
		{"wrong topic", func(_ *testing.T, _ *mediaEnv, cb *incoming) { cb.msg.ReplyTo.(*tg.MessageReplyHeader).ReplyToMsgID++ }, "expired"},
		{"no message", func(_ *testing.T, _ *mediaEnv, cb *incoming) { cb.msg = nil }, "expired"},
		{"no chat", func(_ *testing.T, _ *mediaEnv, cb *incoming) { cb.msg.PeerID = nil }, "expired"},
		{"no sender", func(_ *testing.T, _ *mediaEnv, cb *incoming) { cb.query.UserID = 0 }, "expired"},
		{"zero message", func(_ *testing.T, _ *mediaEnv, cb *incoming) { cb.msg.ID = 0 }, "expired"},
		{"deleted entry", func(_ *testing.T, e *mediaEnv, _ *incoming) { e.bs.BusyStatus.Delete(forumChat.ID, 12) }, "expired"},
		{"empty owner", func(_ *testing.T, e *mediaEnv, _ *incoming) {
			entry, _ := e.bs.BusyStatus.Get(forumChat.ID, 12)
			entry.SessionID = ""
			e.bs.BusyStatus.Update(entry)
		}, "expired"},
		{"removed session", func(_ *testing.T, e *mediaEnv, _ *incoming) { e.bs.SessionState.Remove("sess-troot") }, "expired"},
		{"replacement session", func(_ *testing.T, e *mediaEnv, _ *incoming) {
			e.bs.SessionState.Add("replacement-session", e.pane, "/work", "")
		}, "expired"},
		{"rebound route", func(t *testing.T, _ *mediaEnv, _ *incoming) {
			if err := config.SaveRoutes(config.Routes{NameRouteMap: map[string]config.NameRoute{"troot": {ChatID: forumChat.ID, TopicID: 13}}}); err != nil {
				t.Fatal(err)
			}
		}, "expired"},
		{"shared route", func(t *testing.T, e *mediaEnv, _ *incoming) {
			e.bs.SessionState.Add("peer-session", "%99@/tmp/tg-cli-test-none", "/work", "")
			e.bs.SessionState.SetName("peer-session", "peer")
			if err := config.SaveRoutes(config.Routes{NameRouteMap: map[string]config.NameRoute{
				"troot": {ChatID: forumChat.ID, TopicID: 12}, "peer": {ChatID: forumChat.ID, TopicID: 12},
			}}); err != nil {
				t.Fatal(err)
			}
		}, "expired"},
		{"unpaired", func(t *testing.T, _ *mediaEnv, _ *incoming) {
			if err := config.SaveCredentials(config.Credentials{}); err != nil {
				t.Fatal(err)
			}
		}, "Not paired"},
		{"refresh in flight", func(t *testing.T, e *mediaEnv, _ *incoming) {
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
			e.interrupt(cb)
			assertBusyButtonResponse(t, e.s, tc.want)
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
	e.interrupt(busyButtonCallback("first"))
	assertBusyButtonResponse(t, e.s, "Escape sent")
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
	e.interrupt(busyButtonCallback("repeat"))
	assertBusyButtonResponse(t, e.s, "expired")
	e.expectPasted(t, "^[")
	if pending, _ := e.bs.PendingWait.Get("next-permission"); pending.Resolved {
		t.Fatal("repeated click interrupted the next pending operation")
	}
}

func TestBusyInterrupt_IdleConsumesWithoutEscape(t *testing.T) {
	e := newBusyInterruptEnv(t, false)
	e.interrupt(busyButtonCallback("idle"))
	assertBusyButtonResponse(t, e.s, "Agent is idle, nothing sent")
	e.expectPasted(t, "")
	if entry, _ := e.bs.BusyStatus.Get(forumChat.ID, 12); entry.SessionID != "" {
		t.Fatalf("idle button still has owner %q", entry.SessionID)
	}
}

func TestBusyInterrupt_ErrorLeavesButtonRetryable(t *testing.T) {
	e := newBusyInterruptEnv(t, true)
	e.bs.SessionState.Add("sess-troot", "%1@/tmp/tg-cli-missing-test-socket", "/work", "")
	e.interrupt(busyButtonCallback("error"))
	assertBusyButtonResponse(t, e.s, "Escape failed")
	if entry, _ := e.bs.BusyStatus.Get(forumChat.ID, 12); entry.SessionID != "sess-troot" {
		t.Fatalf("failed interrupt consumed owner: %+v", entry)
	}
	e.expectPasted(t, "")
	e.bs.SessionState.Add("sess-troot", e.pane, "/work", "")
	e.interrupt(busyButtonCallback("retry"))
	assertBusyButtonResponse(t, e.s, "Escape sent")
	e.expectPasted(t, "^[")
}

func TestBusyInterrupt_ConcurrentClickSharesActionLock(t *testing.T) {
	e := newBusyInterruptEnv(t, true)
	responding, release, done := make(chan struct{}), make(chan struct{}), make(chan struct{})
	e.s.On("answerCallbackQuery", func(p map[string]interface{}) tgfake.Reply {
		if p["callback_query_id"] == "1" {
			close(responding)
			<-release
		}
		return tgfake.Reply{Result: &tg.BoolTrue{}}
	})
	defer func() { close(release); <-done }()
	go func() {
		e.interrupt(busyButtonCallback("first"))
		close(done)
	}()
	select {
	case <-responding:
	case <-time.After(5 * time.Second):
		t.Fatal("first click did not reach its response")
	}
	e.interrupt(busyButtonCallback("second"))
	assertBusyButtonResponse(t, e.s, "Status is updating")
	e.expectPasted(t, "^[")
}

func exerciseAGYBusyButton(t *testing.T, e *topicRootEnv, sessionID, text string, state stores.BusyState) {
	t.Helper()
	e.bs.BusyStatus = stores.NewBusyStatusStore(t.TempDir())
	e.bs.BusyStatus.Update(stores.BusyStatusEntry{
		ChatID: forumChat.ID, TopicID: 12, MsgID: 72, SessionID: sessionID, State: state,
	})
	for _, click := range []struct {
		id        string
		messageID int
		reply     string
		owner     string
	}{
		{"replaced", 71, "expired", sessionID},
		{"current", 72, "Escape sent", ""},
		{"duplicate", 72, "expired", ""},
	} {
		cb := busyButtonCallback(click.id)
		cb.msg = topicRootMsg(click.messageID, text)
		before := e.s.Count("answerCallbackQuery")
		e.interrupt(cb)
		if got := e.s.Count("answerCallbackQuery"); got != before+1 {
			t.Fatalf("%s answered %d times, want one response", click.id, got-before)
		}
		assertBusyButtonResponse(t, e.s, click.reply)
		entry, _ := e.bs.BusyStatus.Get(forumChat.ID, 12)
		if entry.MsgID != 72 || entry.SessionID != click.owner {
			t.Fatalf("%s left status %+v, want message 72 with owner %q", click.id, entry, click.owner)
		}
	}
}

func assertBusyButtonKeys(t *testing.T, target injector.TmuxTarget, capture, want string) {
	t.Helper()
	// A sentinel after all clicks proves that the recorder has consumed their input.
	if err := injector.SendKeys(target, "x"); err != nil {
		t.Fatal(err)
	}
	var data []byte
	if !eventually(func() bool {
		data, _ = os.ReadFile(capture)
		return strings.HasSuffix(string(data), "x")
	}) {
		t.Fatal("the input recorder did not read the sentinel")
	}
	if got := string(data); got != want+"x" {
		t.Fatalf("native input = %q, want %q", got, want+"x")
	}
}

func TestBusyInterrupt_AGYCompactingSendsOneEscape(t *testing.T) {
	const text = "🗜️ [troot] Compacting conversation (1s)"
	rule := strings.Repeat("─", 52)
	screen := "⣽  Compacting conversation… (1s · esc to cancel)\n" +
		rule + "\n>\n" + rule + "\nesc to cancel    Test Model\n"
	e, keys := newAGYReceiptInput(t, strings.ReplaceAll(screen, "\n", "\r\n"), helpers.AGYCompacting)
	exerciseAGYBusyButton(t, e, "sess-troot", text, stores.BusyCompacting)
	assertBusyButtonKeys(t, injector.TmuxTarget{PaneID: e.pane}, keys, "\x1b")
}

func installBusyButton(t *testing.T, e *topicRootEnv, owner string) {
	t.Helper()
	e.bs.BusyStatus = stores.NewBusyStatusStore(t.TempDir())
	e.bs.BusyStatus.Update(stores.BusyStatusEntry{
		ChatID: forumChat.ID, TopicID: 12, MsgID: 71, SessionID: owner, State: stores.BusyWorking,
	})
}

func assertExpiredBusyButton(t *testing.T, e *topicRootEnv, owner string) {
	t.Helper()
	assertBusyButtonResponse(t, e.s, "This Working message has expired.")
	entry, ok := e.bs.BusyStatus.Get(forumChat.ID, 12)
	if !ok || entry.MsgID != 71 || entry.SessionID != owner {
		t.Fatalf("expired click changed the stored state: %+v", entry)
	}
}

func clickBusyButtonWhilePaneLocked(t *testing.T, e *topicRootEnv, target injector.TmuxTarget, change func()) {
	t.Helper()
	done := make(chan struct{})
	defer func() {
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Error("button click did not finish after releasing the pane lock")
		}
	}()
	_ = injector.WithInjectLock(target, func() error {
		go func() {
			defer close(done)
			e.interrupt(busyButtonCallback("waiting-click"))
		}()
		// Wait until the real handler has passed its first check and reached the pane mutex.
		stacks := make([]byte, 1<<20)
		if !eventually(func() bool {
			count := runtime.Stack(stacks, true)
			for _, stack := range strings.Split(string(stacks[:count]), "\n\n") {
				if strings.Contains(stack, "[sync.Mutex.Lock]") && strings.Contains(stack, "injector.WithInjectLock") &&
					strings.Contains(stack, "handlers.handleBusyInterrupt") {
					return true
				}
			}
			return false
		}) {
			t.Fatal("button click did not wait for the pane lock")
		}
		change()
		return nil
	})
}

func TestBusyInterrupt_AGYRevalidatesOwnerAfterPaneLock(t *testing.T) {
	const previous = "11111111-1111-4111-8111-111111111111"
	const current = "22222222-2222-4222-8222-222222222222"
	rule := strings.Repeat("─", 52)
	composer := rule + "\n>\n" + rule + "\n"
	for _, registered := range []bool{true, false} {
		t.Run(fmt.Sprintf("replacement registered=%v", registered), func(t *testing.T) {
			idle := strings.ReplaceAll(composer+"? for shortcuts    Test Model\n", "\n", "\r\n")
			e, keys := newAGYReceiptInput(t, idle, helpers.AGYEmpty)
			target, err := injector.ResolvePaneTarget(injector.TmuxTarget{PaneID: e.pane})
			if err != nil {
				t.Fatal(err)
			}
			e.bs.SessionState.Add("sess-troot", injector.FormatTarget(target), "", "")
			setTitle := func(state, id string) {
				t.Helper()
				title := "Antigravity [tg-cli-agy:" + state + ":" + id + "]"
				if err := injector.TmuxCmd(target, "select-pane", "-t", target.PaneID, "-T", title).Run(); err != nil {
					t.Fatal(err)
				}
			}
			register := func(id string) {
				t.Helper()
				got, err := helpers.RegisterAGYPane(e.bs.SessionState, target)
				if err != nil || got != id {
					t.Fatalf("register %q: got %q, err %v", id, got, err)
				}
			}
			setTitle("idle", previous)
			register(previous)
			installBusyButton(t, e, previous)

			clickBusyButtonWhilePaneLocked(t, e, target, func() {
				setTitle("idle", current)
				if registered {
					register(current)
					if e.bs.SessionState.FindInfoByID(previous) != nil {
						t.Fatal("the previous conversation remained registered")
					}
				}
				tty, err := injector.TmuxCmd(target, "display-message", "-p", "-t", target.PaneID, "#{pane_tty}").Output()
				if err != nil {
					t.Fatal(err)
				}
				terminal, err := os.OpenFile(strings.TrimSpace(string(tty)), os.O_WRONLY, 0)
				if err != nil {
					t.Fatal(err)
				}
				defer terminal.Close()
				screen := "New conversation submitted a prompt\n⣷  Generating...\n" + composer + "esc to cancel    Test Model\n"
				if _, err := terminal.WriteString("\x1b[2J\x1b[H" + strings.ReplaceAll(screen, "\n", "\r\n")); err != nil {
					t.Fatal(err)
				}
				setTitle("working", current)
				view, err := helpers.ReadAGYView(target)
				_, liveID := helpers.AGYTitleState(helpers.GetPaneTitle(injector.FormatTarget(target)))
				if err != nil || view.State != helpers.AGYWorking || liveID != current {
					t.Fatalf("replacement pane: view=%+v, native ID=%q, err=%v", view, liveID, err)
				}
			})
			assertExpiredBusyButton(t, e, previous)
			assertBusyButtonKeys(t, target, keys, "")
		})
	}
}

func TestBusyInterrupt_RevalidatesRouteAfterPaneLock(t *testing.T) {
	for _, shared := range []bool{false, true} {
		t.Run(fmt.Sprintf("route shared=%v", shared), func(t *testing.T) {
			rule := strings.Repeat("─", 52)
			screen := "⣷  Generating...\r\n" + rule + "\r\n>\r\n" + rule + "\r\nesc to cancel    Test Model\r\n"
			e, keys := newAGYReceiptInput(t, screen, helpers.AGYWorking)
			target := injector.TmuxTarget{PaneID: e.pane}
			installBusyButton(t, e, "sess-troot")

			clickBusyButtonWhilePaneLocked(t, e, target, func() {
				routes := map[string]config.NameRoute{"troot": {ChatID: forumChat.ID, TopicID: 13}}
				if shared {
					e.bs.SessionState.Add("peer-session", "%99@/tmp/tg-cli-test-none", "/work", "")
					e.bs.SessionState.SetName("peer-session", "peer")
					routes["troot"] = config.NameRoute{ChatID: forumChat.ID, TopicID: 12}
					routes["peer"] = routes["troot"]
				}
				if err := config.SaveRoutes(config.Routes{NameRouteMap: routes}); err != nil {
					t.Fatal(err)
				}
			})
			assertExpiredBusyButton(t, e, "sess-troot")
			assertBusyButtonKeys(t, target, keys, "")
		})
	}
}

func TestBusyInterrupt_NonAGYRevalidatesOwnerAfterPaneLock(t *testing.T) {
	e := newTopicRootEnv(t)
	target, keys := terminalInputPane(t, "pi")
	tmuxTarget := injector.FormatTarget(target)
	e.bs.SessionState.Add("sess-troot", tmuxTarget, "/work/troot", "")
	e.bs.SessionState.SetBackend("sess-troot", "pi")
	e.bs.HookRunning.SetRunning(tmuxTarget)
	installBusyButton(t, e, "sess-troot")

	clickBusyButtonWhilePaneLocked(t, e, target, func() {
		e.bs.SessionState.Add("replacement-session", tmuxTarget, "/work/troot", "")
		e.bs.SessionState.SetBackend("replacement-session", "pi")
		if state, _ := helpers.LiveBusyState(e.bs.HookRunning, tmuxTarget); state != stores.BusyWorking {
			t.Fatalf("replacement pane state = %v, want working", state)
		}
	})
	assertExpiredBusyButton(t, e, "sess-troot")
	assertBusyButtonKeys(t, target, keys, "")
}

func TestBusyInterrupt_RejectsAnotherSessionsAGYApproval(t *testing.T) {
	e, keys := newAGYReceiptInput(t, "Choose a native action\r\n> 1. Continue\r\n  4. Cancel\r\n", helpers.AGYUnknown)
	installBusyButton(t, e, "sess-troot")
	e.bs.PendingWait.Register(&stores.PendingWaitEntry{
		UUID: "different-approval", Backend: "agy", SessionID: "other-session", TmuxTarget: e.pane,
	})
	e.interrupt(busyButtonCallback("different-owner"))
	assertExpiredBusyButton(t, e, "sess-troot")
	pending, ok := e.bs.PendingWait.GetSnapshot("different-approval")
	if !ok || pending.Resolved {
		t.Fatal("the other session's native approval was closed")
	}
	assertBusyButtonKeys(t, injector.TmuxTarget{PaneID: e.pane}, keys, "")
}

func TestBusyInterrupt_AGYApprovalCancelsNativeInvocation(t *testing.T) {
	const sessionID = "764d4f3e-6f66-4f8a-86bb-21474ff47e3a"
	const toolID = "native-tool"
	const trajectoryID = "native-trajectory"
	const token = "isolated-approval-fixture"
	var reads, cancels atomic.Int32
	native := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			CascadeID string `json:"cascadeId"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body.CascadeID != sessionID ||
			r.Method != http.MethodPost || r.Header.Get("x-codeium-csrf-token") != token {
			t.Errorf("unexpected request for native approval: %s %s cascade=%q err=%v", r.Method, r.URL.Path, body.CascadeID, err)
			http.Error(w, "invalid native test request", http.StatusBadRequest)
			return
		}
		switch path.Base(r.URL.Path) {
		case "GetCascadeTrajectory":
			reads.Add(1)
			fmt.Fprintf(w, `{"trajectory":{"cascadeId":%q,"trajectoryId":%q,"steps":[{"status":"CORTEX_STEP_STATUS_WAITING","metadata":{"toolCall":{"id":%q}},"requestedInteraction":{"permission":{"resource":{"action":"unsandboxed","target":"test marker"}}}}]}}`, sessionID, trajectoryID, toolID)
		case "CancelCascadeInvocation":
			cancels.Add(1)
			fmt.Fprint(w, "{}")
		default:
			t.Errorf("unexpected native approval RPC: %s", r.URL.Path)
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(native.Close)
	logPath := filepath.Join(t.TempDir(), "native.log")
	t.Setenv("ANTIGRAVITY_SERVER_CSRF_TOKEN", token)
	t.Setenv("TG_CLI_AGY_LOG_FILE", logPath)
	e, keys := newAGYReceiptInput(t, "Choose a native action\r\n> 1. Continue\r\n  4. Cancel\r\n", helpers.AGYUnknown)
	target := injector.TmuxTarget{PaneID: e.pane}
	pid := helpers.AGYProcessID(target)
	if pid == "" {
		t.Fatal("missing foreground AGY fixture process")
	}
	nativeLog := fmt.Sprintf("Starting language server process with pid %s\nLanguage server listening on random port at %d for HTTP\n",
		pid, native.Listener.Addr().(*net.TCPAddr).Port)
	if err := os.WriteFile(logPath, []byte(nativeLog), 0600); err != nil {
		t.Fatal(err)
	}
	e.bs.SessionState.Add(sessionID, e.pane, "/work/troot", "")
	e.bs.SessionState.SetBackend(sessionID, "agy")
	payload, err := json.Marshal(struct {
		Hook helpers.HookPayload   `json:"hook"`
		PID  string                `json:"pid"`
		Step helpers.AGYNativeStep `json:"step"`
	}{
		Hook: helpers.HookPayload{SessionID: sessionID, TmuxTarget: e.pane, ToolUseID: toolID},
		PID:  pid,
		Step: helpers.AGYNativeStep{
			TrajectoryID: trajectoryID, ToolID: toolID, Status: "CORTEX_STEP_STATUS_WAITING",
			Permission: &helpers.AGYNativePermission{Action: "unsandboxed", Target: "test marker"},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	e.bs.PendingWait.Register(&stores.PendingWaitEntry{
		UUID: "native-approval", Backend: "agy", SessionID: sessionID, TmuxTarget: e.pane,
		ToolUseID: toolID, ToolName: "Bash", Payload: payload,
	})
	t.Run("route changes while waiting for native approval lock", func(t *testing.T) {
		installBusyButton(t, e, sessionID)
		original, err := config.LoadRoutes()
		if err != nil {
			t.Fatal(err)
		}
		clickBusyButtonWhilePaneLocked(t, e, target, func() {
			if err := config.SaveRoutes(config.Routes{NameRouteMap: map[string]config.NameRoute{"troot": {ChatID: forumChat.ID, TopicID: 13}}}); err != nil {
				t.Fatal(err)
			}
		})
		if err := config.SaveRoutes(original); err != nil {
			t.Fatal(err)
		}
		assertExpiredBusyButton(t, e, sessionID)
		if pending, ok := e.bs.PendingWait.GetSnapshot("native-approval"); !ok || pending.Resolved {
			t.Fatal("the expired button closed the native approval")
		}
		if reads.Load() != 0 || cancels.Load() != 0 {
			t.Fatalf("the expired button reached the native approval: reads=%d cancels=%d", reads.Load(), cancels.Load())
		}
	})
	t.Run("current button cancels native approval", func(t *testing.T) {
		exerciseAGYBusyButton(t, e, sessionID, "🔐 [troot] Waiting for approval (1s)", stores.BusyApproval)
		if reads.Load() != 1 || cancels.Load() != 1 {
			t.Fatalf("native approval reads = %d, cancellations = %d; want one of each", reads.Load(), cancels.Load())
		}
		if pending, _ := e.bs.PendingWait.GetSnapshot("native-approval"); !pending.Resolved {
			t.Fatal("native cancellation left the approval active")
		}
		assertBusyButtonKeys(t, target, keys, "")
	})
}
