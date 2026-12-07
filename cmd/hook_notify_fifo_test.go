package cmd

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/Seraphli/tg-cli/cmd/handlers"
	"github.com/Seraphli/tg-cli/cmd/helpers"
	"github.com/Seraphli/tg-cli/cmd/hooks"
	"github.com/Seraphli/tg-cli/cmd/stores"
	"github.com/Seraphli/tg-cli/cmd/types"
	"github.com/Seraphli/tg-cli/internal/tgfake"
	tele "gopkg.in/telebot.v3"
)

const notificationRichRejected = "Bad Request: can't parse rich message"

func drainNotificationQueues(rig *hookRig) {
	_ = rig.bs.SessionEvents.Dispatch(rigSession, "test:hook-drain", func() error { return nil })
	_ = rig.bs.MessageQueue.Dispatch(rigSession, "test:message-drain", func() error { return nil })
}

var notificationBlocks = regexp.MustCompile(`<(p|pre|details|blockquote|table|hr)(>| |/)`)

func notificationRequest(t *testing.T, call tgfake.Call, rich bool, limit int) string {
	t.Helper()
	body, _ := call.Params["text"].(string)
	if rich {
		object, _ := call.Params["rich_message"].(map[string]interface{})
		body, _ = object["html"].(string)
		if len(body) > 32000 || len(notificationBlocks.FindAllStringIndex(body, -1)) > 500 {
			t.Fatalf("%s exceeded the rich byte or block budget", call.Method)
		}
	} else if call.Params["parse_mode"] != "HTML" || call.Params["rich_message"] != nil ||
		strings.Contains(body, "<details>") || strings.Contains(body, "<summary>") {
		t.Fatalf("%s did not use ordinary HTML", call.Method)
	}
	if runes := utf8.RuneCountInString(body); runes == 0 || runes > limit {
		t.Fatalf("%s has %d runes, want 1..%d", call.Method, runes, limit)
	}
	return body
}

func notificationPagesFromTelegram(t *testing.T, rig *hookRig, chatID int64, msgID int, first tgfake.Call, rich bool, limit int) string {
	t.Helper()
	entry, ok := rig.bs.Pages.Get(chatID, msgID)
	if !ok || entry.Rich != rich || entry.Source == nil || entry.CurrentPage != 1 {
		t.Fatalf("message %d has no delivered first page in the requested format", msgID)
	}
	var all strings.Builder
	all.WriteString(notificationRequest(t, first, rich, limit))
	for page := 2; page <= len(entry.Chunks); page++ {
		before := len(rig.tg.Calls())
		message := &tele.Message{ID: msgID, Chat: &tele.Chat{ID: chatID}}
		if err := handlers.EditPage(rig.bs, message, entry, page); err != nil {
			t.Fatalf("edit to page %d: %v", page, err)
		}
		calls := rig.tg.Calls()[before:]
		if len(calls) != 1 || calls[0].Method != "editMessageText" ||
			fmt.Sprint(calls[0].Params["message_id"]) != fmt.Sprint(msgID) ||
			fmt.Sprint(calls[0].Params["chat_id"]) != fmt.Sprint(chatID) || calls[0].Params["reply_markup"] == nil {
			t.Fatalf("page %d did not edit the original message with navigation", page)
		}
		all.WriteString(notificationRequest(t, calls[0], rich, limit))
	}
	return all.String()
}

func TestHookNotify_ToolResultPages(t *testing.T) {
	for _, tc := range []struct {
		name                       string
		legacy, reject, longResult bool
	}{
		{name: "rich"},
		{name: "legacy", legacy: true, longResult: true},
		{name: "rejected single edit", legacy: true, reject: true},
		{name: "rejected paged edit", reject: true, longResult: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rig := newHookRig(t, "codex")
			rig.bs.ReactionTracker = stores.NewReactionTrackerStore()
			cap := 600
			if tc.legacy {
				cap = 30000
			}
			pagingConfig(t, fmt.Sprintf(`{"toolNotifyEnabled":true,"toolNotifyList":["Bash"],"richMaxRunes":%d}`, cap))
			const chatID, msgID = 84, 42
			delivered := tgfake.Reply{Result: map[string]interface{}{"message_id": msgID, "chat": map[string]interface{}{"id": chatID}}}
			rig.tg.On("sendRichMessage", func(map[string]interface{}) tgfake.Reply {
				if tc.legacy {
					return tgfake.Reply{Err: notificationRichRejected}
				}
				return delivered
			})
			rig.tg.On("sendMessage", func(map[string]interface{}) tgfake.Reply { return delivered })
			rig.tg.On("editMessageText", func(map[string]interface{}) tgfake.Reply { return delivered })
			args := "arg<&>-START"
			if !tc.legacy {
				args += strings.Repeat("参", 1600)
			}
			args += "-ARG-TAIL"
			rig.post("PreToolUse", map[string]interface{}{
				"tool_name": "Bash", "tool_use_id": "tool-pages", "tool_input": map[string]string{"command": args},
			})
			drainNotificationQueues(rig)
			initial, ok := rig.bs.Pages.Get(chatID, msgID)
			if !ok || initial.Rich == tc.legacy || (len(initial.Chunks) == 1) != tc.legacy {
				t.Fatal("the actual delivered ToolUse view was not recorded")
			}
			first := rig.tg.Calls()[len(rig.tg.Calls())-1]
			limit := cap
			if tc.legacy {
				limit = 4096
			}
			// The first notification can be reconstructed from the requests to the original message.
			beforeResult := notificationPagesFromTelegram(t, rig, chatID, msgID, first, !tc.legacy, limit)
			if !strings.Contains(beforeResult, "arg&lt;&amp;&gt;-START") || !strings.Contains(beforeResult, "ARG-TAIL") ||
				strings.Count(beforeResult, "参") != strings.Count(args, "参") {
				t.Fatal("the first ToolUse view lost arguments")
			}
			message := &tele.Message{ID: msgID, Chat: &tele.Chat{ID: chatID}}
			// Result failure applies to the result request only.
			if !tc.reject {
				if err := handlers.EditPage(rig.bs, message, initial, 1); err != nil {
					t.Fatal(err)
				}
			} else {
				rig.tg.On("editMessageText", func(map[string]interface{}) tgfake.Reply {
					return tgfake.Reply{Err: "Bad Request: message to edit not found"}
				})
			}
			prior, _ := rig.bs.Pages.Get(chatID, msgID)
			result := "RESULT-BEGIN-" + strings.Repeat("果", 1700)
			if tc.longResult {
				result += strings.Repeat("果", 7000)
			} else if tc.reject {
				result = "short result"
			}
			result += "-RESULT-TAIL"
			before := len(rig.tg.Calls())
			rig.post("PostToolUse", map[string]interface{}{"tool_name": "Bash", "tool_use_id": "tool-pages", "tool_response": result})
			drainNotificationQueues(rig)
			calls := rig.tg.Calls()[before:]
			if len(calls) == 0 || calls[0].Method != "editMessageText" ||
				fmt.Sprint(calls[0].Params["message_id"]) != fmt.Sprint(msgID) || fmt.Sprint(calls[0].Params["chat_id"]) != fmt.Sprint(chatID) {
				t.Fatal("PostToolUse missed the acknowledged message coordinates")
			}
			current, _ := rig.bs.Pages.Get(chatID, msgID)
			if tc.reject {
				if current != prior || strings.Contains(current.Source.Raw, "RESULT-TAIL") {
					t.Fatal("a rejected edit replaced the delivered ToolUse view")
				}
				return
			}
			if len(calls) != 1 || current == prior || current.Rich == tc.legacy || len(current.Chunks) < 2 {
				t.Fatal("the result did not replace the original ToolUse view in its actual format")
			}
			combined := notificationPagesFromTelegram(t, rig, chatID, msgID, calls[0], !tc.legacy, limit)
			if !strings.Contains(combined, "ARG-TAIL") || !strings.Contains(combined, "RESULT-BEGIN-") ||
				!strings.Contains(combined, "RESULT-TAIL") || strings.Index(combined, "ARG-TAIL") > strings.Index(combined, "RESULT-BEGIN-") ||
				strings.Count(combined, "参") != strings.Count(args, "参") || strings.Count(combined, "果") != strings.Count(result, "果") {
				t.Fatal("the edited pages lost or reordered arguments and result")
			}
		})
	}
}

func TestHookNotify_LongStopPages(t *testing.T) {
	for _, legacy := range []bool{false, true} {
		t.Run(fmt.Sprintf("legacy=%t", legacy), func(t *testing.T) {
			rig := newHookRig(t, "codex")
			pagingConfig(t, `{"richMaxRunes":30000}`)
			if legacy {
				rig.tg.On("sendRichMessage", func(map[string]interface{}) tgfake.Reply {
					return tgfake.Reply{Err: notificationRichRejected}
				})
			}
			body := "STOP-BEGIN " + strings.Repeat("终", 15000) + " STOP-TAIL"
			msgID := sendEventNotification(rig.bs, &tele.Chat{ID: 1}, "1", rigSession, "Stop", "proj", "", "%900", body, "", "Agent", 0)
			calls := rig.tg.Calls()
			limit, count := 30000, 1
			if legacy {
				limit, count = 4096, 2
			}
			if msgID == 0 || len(calls) != count || calls[0].Method != "sendRichMessage" ||
				legacy && calls[1].Method != "sendMessage" || calls[count-1].Params["reply_markup"] == nil {
				t.Fatal("long Stop did not deliver a navigable first page")
			}
			if richPage := notificationRequest(t, calls[0], true, 30000); strings.Count(richPage, "终") <= 4096 {
				t.Fatal("the initial rich page used the ordinary HTML budget")
			}
			actual := notificationPagesFromTelegram(t, rig, 1, msgID, calls[count-1], !legacy, limit)
			if !strings.Contains(actual, "Task Completed") || !strings.Contains(actual, "[Agent]") ||
				!strings.Contains(actual, "STOP-BEGIN") || !strings.Contains(actual, "STOP-TAIL") ||
				strings.Count(actual, "终") != strings.Count(body, "终") {
				t.Fatal("Stop pages lost metadata, text, or the tail marker")
			}
		})
	}
}

// notifyFIFOCall records one cb.SendEventNotification invocation captured by the test stub in
// TestHookNotify_OnMessageFIFO, after the stub's release gate opens.
type notifyFIFOCall struct {
	event     string
	sessionID string
	body      string
}

// newHookNotifyFIFOState builds the minimal BotState + Callbacks needed to drive the SessionStart and
// agent_idle (aborted/error) hook paths through hooks.Register, isolated from production state
// (config.ConfigDir + bs.SessionState both point at t.TempDir()). The SendEventNotification stub blocks on
// release until the test closes it, so the caller can assert a later hook job runs BEFORE the
// notification actually sends — proving the send is enqueued onto the Message FIFO rather than running
// inline on the Hook FIFO.
func newHookNotifyFIFOState(t *testing.T, release <-chan struct{}) (*BotState, hooks.Callbacks, *[]notifyFIFOCall, *sync.Mutex) {
	t.Helper()
	t.Cleanup(setTestConfigDir(t, t.TempDir()))
	bs := &types.BotState{
		SessionState:  stores.NewSessionStateStore(t.TempDir()),
		HookRunning:   stores.NewHookRunningStateStore(),
		SessionEvents: stores.NewSessionEventStore(),
		MessageQueue:  stores.NewSessionEventStore(),
		CompactTools:  stores.NewCompactToolStore(),
		InjectQueue:   stores.NewInjectQueueStore(t.TempDir()),
	}
	var mu sync.Mutex
	var calls []notifyFIFOCall
	cb := hooks.Callbacks{
		ResolveChat: func(bs *types.BotState, tmuxTarget string) (*tele.Chat, string, int) {
			return &tele.Chat{ID: 1}, "1", 0
		},
		SendEventNotification: func(bs *types.BotState, chat *tele.Chat, chatID, sessionID, event, project, cwd, tmuxTarget, body, toolName, agentName string, topicID int) *tele.Message {
			<-release
			mu.Lock()
			calls = append(calls, notifyFIFOCall{event: event, sessionID: sessionID, body: body})
			mu.Unlock()
			return nil
		},
		TypingLog: func(format string, args ...interface{}) {},
	}
	return bs, cb, &calls, &mu
}

// postHookNotifyFIFO POSTs a hook payload, then a probe hook of the same session (agent_start: it only marks its
// own pane running) and waits for the probe's effect while the notification send is still held on the unreleased
// gate. The reply no longer waits for the job, so the probe is the check: it is a later job of the same Hook
// FIFO, and when the send runs inline on that FIFO the probe stays queued behind the closed gate.
func postHookNotifyFIFO(t *testing.T, srv *httptest.Server, bs *BotState, event string, payload map[string]string) {
	t.Helper()
	post := func(event string, payload map[string]string) {
		body, err := json.Marshal(payload)
		if err != nil {
			t.Fatalf("marshal payload: %v", err)
		}
		resp, err := http.Post(srv.URL+"/hook/"+event, "application/json", bytes.NewReader(body))
		if err != nil {
			t.Fatalf("POST /hook/%s: %v", event, err)
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("/hook/%s: expected 200, got %d", event, resp.StatusCode)
		}
	}
	post(event, payload)
	probe := "%probe-" + payload["session_id"]
	post("agent_start", map[string]string{"session_id": payload["session_id"], "tmux_target": probe, "project": "proj"})
	for deadline := time.Now().Add(time.Second); ; time.Sleep(time.Millisecond) {
		if running, _ := bs.HookRunning.IsRunning(probe); running {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("a later hook of the session did not run within 1 s of /hook/%s: the send appears to run INLINE on the Hook FIFO, behind the unreleased notification gate", event)
		}
	}
}

// TestHookNotify_SessionStart_OnMessageFIFO asserts the SessionStart notification (register.go ~117, the
// ~20-min registration blocker under a TG flood) is enqueued onto the Message FIFO via DispatchAsync,
// not sent inline on the Hook FIFO.
func TestHookNotify_SessionStart_OnMessageFIFO(t *testing.T) {
	release := make(chan struct{})
	closeOnce := sync.Once{}
	closeRelease := func() { closeOnce.Do(func() { close(release) }) }
	t.Cleanup(closeRelease)

	bs, cb, calls, mu := newHookNotifyFIFOState(t, release)
	mux := http.NewServeMux()
	hooks.Register(mux, bs, 0, cb)
	srv := httptest.NewServer(mux)
	defer srv.Close()

	postHookNotifyFIFO(t, srv, bs, "SessionStart", map[string]string{
		"session_id":  "sess-ss-fifo",
		"tmux_target": "%501",
		"project":     "proj",
	})

	mu.Lock()
	n := len(*calls)
	mu.Unlock()
	if n != 0 {
		t.Fatalf("SessionStart notification must not have sent yet (blocked on release), got %d calls", n)
	}

	closeRelease()
	waitUntil(t, 2*time.Second, func() bool {
		mu.Lock()
		defer mu.Unlock()
		return len(*calls) == 1
	})
	mu.Lock()
	got := (*calls)[0]
	mu.Unlock()
	if got.event != "SessionStart" || got.sessionID != "sess-ss-fifo" {
		t.Fatalf("unexpected notification call: %+v", got)
	}
}

// TestHookNotify_AgentInterrupted_OnMessageFIFO asserts the agent_idle/aborted -> AgentInterrupted
// notification (register.go ~473) is enqueued onto the Message FIFO, not sent inline on the Hook FIFO.
func TestHookNotify_AgentInterrupted_OnMessageFIFO(t *testing.T) {
	release := make(chan struct{})
	closeOnce := sync.Once{}
	closeRelease := func() { closeOnce.Do(func() { close(release) }) }
	t.Cleanup(closeRelease)

	bs, cb, calls, mu := newHookNotifyFIFOState(t, release)
	mux := http.NewServeMux()
	hooks.Register(mux, bs, 0, cb)
	srv := httptest.NewServer(mux)
	defer srv.Close()

	postHookNotifyFIFO(t, srv, bs, "agent_idle", map[string]string{
		"session_id":  "sess-ai-fifo",
		"tmux_target": "%502",
		"project":     "proj",
		"stop_reason": "aborted",
	})

	mu.Lock()
	n := len(*calls)
	mu.Unlock()
	if n != 0 {
		t.Fatalf("AgentInterrupted notification must not have sent yet (blocked on release), got %d calls", n)
	}

	closeRelease()
	waitUntil(t, 2*time.Second, func() bool {
		mu.Lock()
		defer mu.Unlock()
		return len(*calls) == 1
	})
	mu.Lock()
	got := (*calls)[0]
	mu.Unlock()
	if got.event != "AgentInterrupted" || got.sessionID != "sess-ai-fifo" {
		t.Fatalf("unexpected notification call: %+v", got)
	}
}

// TestHookNotify_AgentError_OnMessageFIFO asserts the agent_idle/error -> AgentError notification
// (register.go ~476) is enqueued onto the Message FIFO, not sent inline on the Hook FIFO.
func TestHookNotify_AgentError_OnMessageFIFO(t *testing.T) {
	release := make(chan struct{})
	closeOnce := sync.Once{}
	closeRelease := func() { closeOnce.Do(func() { close(release) }) }
	t.Cleanup(closeRelease)

	bs, cb, calls, mu := newHookNotifyFIFOState(t, release)
	mux := http.NewServeMux()
	hooks.Register(mux, bs, 0, cb)
	srv := httptest.NewServer(mux)
	defer srv.Close()

	postHookNotifyFIFO(t, srv, bs, "agent_idle", map[string]string{
		"session_id":    "sess-ae-fifo",
		"tmux_target":   "%503",
		"project":       "proj",
		"stop_reason":   "error",
		"error_message": "provider retries exhausted",
	})

	mu.Lock()
	n := len(*calls)
	mu.Unlock()
	if n != 0 {
		t.Fatalf("AgentError notification must not have sent yet (blocked on release), got %d calls", n)
	}

	closeRelease()
	waitUntil(t, 2*time.Second, func() bool {
		mu.Lock()
		defer mu.Unlock()
		return len(*calls) == 1
	})
	mu.Lock()
	got := (*calls)[0]
	mu.Unlock()
	if got.event != "AgentError" || got.sessionID != "sess-ae-fifo" {
		t.Fatalf("unexpected notification call: %+v", got)
	}
}

// TestHookStopFailure_AgentErrorOnly covers a cc turn that ends on an API error: cc posts StopFailure instead
// of Stop, with the pane's error line in last_assistant_message. The turn gives ONE Run Error notification with
// that line and nothing of a Stop (no Task Completed notice), and the hook run state reads idle again (a state
// left running makes the idle diagnostic write a bot.log line at the next idle reading).
func TestHookStopFailure_AgentErrorOnly(t *testing.T) {
	release := make(chan struct{})
	close(release)
	bs, cb, calls, mu := newHookNotifyFIFOState(t, release)
	cb.ProcessTranscriptUpdates = func(*types.BotState, string, string, ...bool) string { return "transcript text" }
	mux := http.NewServeMux()
	hooks.Register(mux, bs, 0, cb)
	srv := httptest.NewServer(mux)
	defer srv.Close()
	bs.HookRunning.SetRunning("%504")
	const errLine = "There's an issue with the selected model (claude-test-0)."
	postHookNotifyFIFO(t, srv, bs, "StopFailure", map[string]string{
		"session_id": "sess-sf", "tmux_target": "%504", "project": "proj",
		"error": "model_not_found", "last_assistant_message": errLine,
	})
	waitUntil(t, 2*time.Second, func() bool {
		mu.Lock()
		defer mu.Unlock()
		return len(*calls) > 0
	})
	time.Sleep(200 * time.Millisecond)
	mu.Lock()
	got := append([]notifyFIFOCall(nil), *calls...)
	mu.Unlock()
	if len(got) != 1 || got[0].event != "AgentError" || got[0].body != "⚠️ cc run error\n\n"+errLine {
		t.Errorf("notifications = %+v, want exactly one AgentError with the cc run error line and the pane's error line", got)
	}
	if running, _ := bs.HookRunning.IsRunning("%504"); running {
		t.Error("hook run state after StopFailure = running, want idle")
	}
}

// TestHookUserPromptSubmit_StoresWorking covers a second Telegram message arriving right after a submit:
// the UserPromptSubmit hook stores working at once, so the session reads running before the next 1 s tick.
func TestHookUserPromptSubmit_StoresWorking(t *testing.T) {
	release := make(chan struct{})
	close(release)
	bs, cb, _, _ := newHookNotifyFIFOState(t, release)
	bs.InjectConfirm = stores.NewInjectConfirmStore()
	bs.Streams = stores.NewStreamStore()
	bs.PendingWait = stores.NewPendingWaitStore()
	mux := http.NewServeMux()
	hooks.Register(mux, bs, 0, cb)
	srv := httptest.NewServer(mux)
	defer srv.Close()
	target := "%503@/tmp/tg-cli-test-none"
	bs.HookRunning.SetBusyState(target, stores.BusyIdle, "")
	postHookNotifyFIFO(t, srv, bs, "UserPromptSubmit", map[string]string{"session_id": "sess-ups", "tmux_target": target, "project": "proj"})
	if !helpers.IsSessionRunning(bs.HookRunning, target) {
		t.Error("IsSessionRunning after UserPromptSubmit = false, want true before any tick")
	}
}
