package hooks

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Seraphli/tg-cli/cmd/helpers"
	"github.com/Seraphli/tg-cli/cmd/stores"
	"github.com/Seraphli/tg-cli/cmd/types"
	"github.com/Seraphli/tg-cli/internal/notify"
	"github.com/Seraphli/tg-cli/internal/tgfake"
	tele "gopkg.in/telebot.v3"
)

type agyEventNotice struct {
	event, body string
}

type agyEventTest struct {
	bs      *types.BotState
	server  *tgfake.Server
	payload helpers.HookPayload
	cb      Callbacks
	notices []agyEventNotice
}

func newAGYEventTest(t *testing.T) *agyEventTest {
	t.Helper()
	bs, server, _, p, _ := newPermissionTest(t)
	bs.HookRunning = stores.NewHookRunningStateStore()
	bs.InjectQueue = stores.NewInjectQueueStore(t.TempDir())
	bs.InjectConfirm = stores.NewInjectConfirmStore()
	bs.SessionCounts = stores.NewSessionCountStore()
	bs.CompactTools = stores.NewCompactToolStore()
	bs.ToolUseMsgs = stores.NewToolUseMsgStore()
	bs.MsgIDMap = stores.NewMsgIDMap()
	bs.StopCooldown = stores.NewStopCooldownStore()
	bs.SessionWatch = stores.NewSessionWatchStore()
	p.TranscriptPath = filepath.Join(t.TempDir(), "transcript.jsonl")
	p.Backend = "agy"
	p.ToolUseID = ""
	h := &agyEventTest{bs: bs, server: server, payload: p}
	h.cb = Callbacks{
		TypingLog: func(string, ...interface{}) {},
		SendEventNotification: func(_ *types.BotState, _ *tele.Chat, _, _, event, _, _, _, body, _, _ string, _ int) *tele.Message {
			h.notices = append(h.notices, agyEventNotice{event, body})
			return &tele.Message{ID: len(h.notices)}
		},
	}
	return h
}

func (h *agyEventTest) event(event string) bool {
	return handleAGYEvent(h.bs, h.cb, &h.payload, event, &tele.Chat{ID: -1001}, "-1001", "", "agy-test", 17)
}

func (h *agyEventTest) append(t *testing.T, records string) {
	t.Helper()
	f, err := os.OpenFile(h.payload.TranscriptPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0600)
	if err != nil {
		t.Fatal(err)
	}
	_, writeErr := fmt.Fprintln(f, records)
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	if writeErr != nil {
		t.Fatal(writeErr)
	}
}

func (h *agyEventTest) checkNotices(t *testing.T, want ...agyEventNotice) {
	t.Helper()
	drainPermissionMessages(t, h.bs, h.payload.SessionID)
	if !slices.Equal(h.notices, want) {
		t.Errorf("notices = %+v, want %+v", h.notices, want)
	}
}

func checkAGYWatch(t *testing.T, watch <-chan stores.WatchEvent, want string) {
	t.Helper()
	select {
	case got := <-watch:
		if want == "" || got.Event != "Stop" || got.Detail != want {
			t.Errorf("watch = %+v, want Stop with detail %q (empty means no event)", got, want)
		}
	default:
		if want != "" {
			t.Errorf("watch did not receive Stop with detail %q", want)
		}
	}
}

func TestAGYEventStopWithBackgroundTask(t *testing.T) {
	h := newAGYEventTest(t)
	h.append(t, `{"step_index":0,"type":"USER_INPUT","content":"start task"}
{"step_index":1,"type":"PLANNER_RESPONSE","tool_calls":[{"id":"run","name":"run_command"}]}
{"step_index":2,"type":"GENERIC","content":"task is still running"}`)
	h.payload.TurnID = "0/"
	h.event("PreInvocation")
	if h.event("PreToolUse") {
		t.Error("PreToolUse did not fall through for tool notification")
	}
	h.payload.ToolUseID, h.payload.Index = "run", 2
	h.event("PostToolUse")
	h.append(t, `{"step_index":3,"type":"PLANNER_RESPONSE","content":"foreground complete"}`)
	target := h.payload.TmuxTarget
	h.bs.InjectQueue.SetHeld(target, 0)
	watch := h.bs.SessionWatch.Register("agy-test")
	h.event("Stop")

	running, known := h.bs.HookRunning.IsRunning(target)
	progress := h.bs.SessionCounts.AGYProgress(h.payload.SessionID)
	if running || !known || h.bs.InjectQueue.Held(target) || !progress.Stopped || len(progress.Tools) != 0 ||
		!h.bs.StopCooldown.HasRecentStop(target, time.Minute) {
		t.Errorf("Stop with fullyIdle=false did not finish the turn: running=%v known=%v held=%v progress=%+v",
			running, known, h.bs.InjectQueue.Held(target), progress)
	}
	h.checkNotices(t, agyEventNotice{"Stop", "foreground complete"})
	checkAGYWatch(t, watch, "foreground complete")
	for _, final := range []bool{false, true} {
		watch := h.bs.SessionWatch.Register("agy-test")
		h.payload.Final = final
		h.event("Stop")
		checkAGYWatch(t, watch, "")
		h.bs.SessionWatch.Cancel("agy-test", watch)
	}
	if ends := h.bs.InjectQueue.TurnEnds(target); ends != 1 {
		t.Errorf("turn ends = %d, want 1", ends)
	}
	h.checkNotices(t, agyEventNotice{"Stop", "foreground complete"})
}

func TestAGYEventStopRefreshesContextOnce(t *testing.T) {
	t.Setenv("TMPDIR", t.TempDir())
	h := newAGYEventTest(t)
	h.payload.SessionID = "43892565-378f-472d-b69b-7f3c9e6224ef"
	started := time.Now().Add(-time.Minute).UTC().Format(time.RFC3339Nano)
	h.append(t, fmt.Sprintf(`{"step_index":4,"created_at":%q,"type":"USER_INPUT","content":"prompt"}
{"step_index":5,"type":"PLANNER_RESPONSE","content":"complete"}`, started))
	reads := 0
	original := readNativeAGYContext
	t.Cleanup(func() { readNativeAGYContext = original })
	readNativeAGYContext = func(string, string, int) (helpers.ContextUsage, error) {
		reads++
		return helpers.ContextUsage{}, context.DeadlineExceeded
	}
	h.event("PreInvocation")
	h.event("Stop")
	h.event("Stop")
	h.checkNotices(t, agyEventNotice{"Stop", "complete"})
	if reads != 1 {
		t.Errorf("native context lookups = %d, want one", reads)
	}
}

func TestAGYEventBackgroundContinuation(t *testing.T) {
	h := newAGYEventTest(t)
	h.append(t, `{"step_index":0,"type":"USER_INPUT","content":"start task"}
{"step_index":1,"type":"PLANNER_RESPONSE","content":"Reading","tool_calls":[{"id":"read","name":"read_file"}]}`)
	h.readTurn(t)
	h.event("PreInvocation")
	h.event("PreToolUse")
	h.append(t, `{"step_index":2,"type":"GENERIC","content":"result"}
{"step_index":3,"type":"PLANNER_RESPONSE","content":"Ready"}
{"step_index":4,"type":"SYSTEM_MESSAGE","content":"task completed"}`)
	h.event("PostInvocation")
	h.event("PreInvocation")
	h.append(t, `{"step_index":5,"type":"PLANNER_RESPONSE","content":"Done"}`)
	h.readTurn(t)
	h.event("PostInvocation")
	h.event("Stop")
	h.checkNotices(t, agyEventNotice{"PreToolUse", "Reading"}, agyEventNotice{"PreToolUse", "Ready"}, agyEventNotice{"Stop", "Done"})
}

func TestAGYEventSystemWake(t *testing.T) {
	h := newAGYEventTest(t)
	h.append(t, `{"step_index":4,"type":"USER_INPUT","content":"old prompt"}
{"step_index":15,"type":"PLANNER_RESPONSE","content":"old reply"}`)
	h.payload.TurnID, h.payload.Prompt, h.payload.Final = "4/", "old prompt", true
	h.event("PreInvocation")
	h.event("Stop")

	confirm := h.bs.InjectConfirm.Register(h.payload.TmuxTarget, stores.ConfirmUserPromptSubmit, "next prompt")
	h.append(t, `{"step_index":16,"type":"SYSTEM_MESSAGE","content":"task completed"}
{"step_index":17,"type":"PLANNER_RESPONSE","content":"reading the result","tool_calls":[{"id":"read","name":"read_file"}]}`)
	h.payload.TurnID = "16/"
	h.event("PreInvocation")
	if h.event("PreToolUse") {
		t.Error("new system turn's PreToolUse was consumed by the stopped turn")
	}
	progress := h.bs.SessionCounts.AGYProgress(h.payload.SessionID)
	if progress.Turn != "16/" || progress.LastText != 17 || progress.Stopped {
		t.Errorf("system turn did not reopen progress: %+v", progress)
	}
	select {
	case got := <-confirm:
		t.Errorf("system wake consumed pending user confirmation with value %v", got)
	default:
	}

	watch := h.bs.SessionWatch.Register("agy-test")
	h.payload.TurnID = "4/"
	h.event("Stop")
	running, _ := h.bs.HookRunning.IsRunning(h.payload.TmuxTarget)
	if !running || progress.Stopped || progress.LastText != 17 {
		t.Errorf("late Stop changed the active turn: running=%v progress=%+v", running, progress)
	}
	checkAGYWatch(t, watch, "")
	h.append(t, `{"step_index":18,"type":"GENERIC","content":"result"}
{"step_index":19,"type":"PLANNER_RESPONSE","content":"new reply"}`)
	h.payload.TurnID, h.payload.ToolUseID, h.payload.Index = "16/", "read", 18
	h.event("PostToolUse")
	h.event("PostInvocation")
	h.event("Stop")
	if progress.Turn != "16/" || progress.LastText != 19 || !progress.Stopped {
		t.Errorf("system turn did not finish: %+v", progress)
	}
	checkAGYWatch(t, watch, "new reply")
	h.checkNotices(t, agyEventNotice{"Stop", "old reply"},
		agyEventNotice{"PreToolUse", "reading the result"}, agyEventNotice{"Stop", "new reply"})

	h.append(t, `{"step_index":20,"type":"USER_INPUT","content":"next prompt"}`)
	h.payload.TurnID, h.payload.Prompt = "20/", "next prompt"
	h.event("PreInvocation")
	select {
	case got := <-confirm:
		if !got {
			t.Error("next user turn did not match pending confirmation")
		}
	default:
		t.Error("next user turn did not signal pending confirmation")
	}
}

func TestAGYEventStopErrorWithBackgroundTask(t *testing.T) {
	h := newAGYEventTest(t)
	h.append(t, `{"step_index":0,"type":"USER_INPUT","content":"start task"}
{"step_index":1,"type":"PLANNER_RESPONSE","content":"partial reply"}`)
	h.payload.TurnID, h.payload.StopReason, h.payload.Error = "0/", "ERROR", "native failure"
	h.event("Stop")
	h.checkNotices(t, agyEventNotice{"Stop", "partial reply"}, agyEventNotice{"AgentError", "⚠️ Antigravity run error\n\nnative failure"})
}

func TestAGYEventFirstUserConfirmation(t *testing.T) {
	for _, readable := range []bool{true, false} {
		name := "missing-transcript"
		if readable {
			name = "first-user-record"
		}
		t.Run(name, func(t *testing.T) {
			h := newAGYEventTest(t)
			h.payload.Prompt = "first prompt"
			if readable {
				h.append(t, `{"step_index":0,"type":"USER_INPUT","content":"first prompt"}`)
				h.payload.TurnID = "0/"
			}
			confirm := h.bs.InjectConfirm.Register(h.payload.TmuxTarget, stores.ConfirmUserPromptSubmit, h.payload.Prompt)
			h.event("PreInvocation")
			select {
			case got := <-confirm:
				if !readable || !got {
					t.Errorf("unexpected confirmation %v (readable=%v)", got, readable)
				}
			default:
				if readable {
					t.Error("first user turn did not confirm the prompt")
				}
			}
		})
	}
}

func (h *agyEventTest) readTurn(t *testing.T) {
	t.Helper()
	anchor, _, err := helpers.ReadAGYTurn(h.payload.TranscriptPath)
	if err != nil || anchor.Kind == "" {
		t.Fatalf("read forwarded turn: anchor=%+v err=%v", anchor, err)
	}
	h.payload.TurnID = anchor.Identity()
}

func checkAGYConfirmation(t *testing.T, confirm <-chan bool, want bool) {
	t.Helper()
	select {
	case got := <-confirm:
		if !want || !got {
			t.Errorf("unexpected confirmation %v (want signal=%v)", got, want)
		}
	default:
		if want {
			t.Error("did not receive user confirmation")
		}
	}
}

const agyCompletedCheckpoint = `{"step_index":7,"type":"CHECKPOINT","source":"SYSTEM","status":"DONE","content":"native summary"}`

func TestAGYEventManualCompact(t *testing.T) {
	for _, tc := range []struct {
		name, prompt, reason, record, body, notice string
	}{
		{
			name: "bare", prompt: "/compact", reason: "TERMINAL_CUSTOM_HOOK",
			notice: "Conversation compacted.",
		},
		{
			name: "with-instructions", prompt: "/compact keep the agreed test evidence and the next action", reason: "NO_TOOL_CALL",
			record: `{"step_index":8,"type":"PLANNER_RESPONSE","source":"MODEL","status":"DONE","content":"  Kept the evidence.\n\nNext: verify. "}`,
			body:   "  Kept the evidence.\n\nNext: verify. ", notice: "  Kept the evidence.\n\nNext: verify. ",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newAGYEventTest(t)
			h.append(t, fmt.Sprintf(`{"step_index":6,"created_at":"2026-12-05T01:42:30Z","type":"USER_INPUT","source":"USER_EXPLICIT","status":"DONE","content":"<USER_REQUEST>\n%s\n</USER_REQUEST>\n<ADDITIONAL_METADATA>\nLocal time\n</ADDITIONAL_METADATA>"}`, tc.prompt))
			h.readTurn(t)
			h.payload.Prompt = tc.prompt
			target := h.payload.TmuxTarget
			other := h.bs.InjectConfirm.RegisterExactUserPromptSubmit(target, tc.prompt+" again")
			confirm := h.bs.InjectConfirm.RegisterExactUserPromptSubmit(target, tc.prompt)

			h.event("PreInvocation")
			if busy, _ := h.bs.HookRunning.GetBusyState(target); busy != stores.BusyCompacting {
				t.Errorf("first PreInvocation busy state = %v, want Compacting", busy)
			}
			checkAGYConfirmation(t, confirm, true)
			checkAGYConfirmation(t, other, false)
			duplicate := h.bs.InjectConfirm.RegisterExactUserPromptSubmit(target, tc.prompt)
			h.event("PreInvocation")
			checkAGYConfirmation(t, duplicate, false)

			h.append(t, agyCompletedCheckpoint)
			if tc.record != "" {
				h.append(t, tc.record)
			}
			h.bs.InjectQueue.SetHeld(target, 0)
			watch := h.bs.SessionWatch.Register("agy-test")
			h.payload.StopReason, h.payload.Final = tc.reason, true
			h.event("Stop")
			h.event("Stop")
			if running, known := h.bs.HookRunning.IsRunning(target); running || !known || h.bs.InjectQueue.Held(target) ||
				h.bs.InjectQueue.TurnEnds(target) != 1 || !h.bs.StopCooldown.HasRecentStop(target, time.Minute) {
				t.Errorf("compact Stop did not release the turn exactly once: running=%v known=%v held=%v ends=%d",
					running, known, h.bs.InjectQueue.Held(target), h.bs.InjectQueue.TurnEnds(target))
			}
			select {
			case got := <-watch:
				if got.Event != "Stop" || got.Detail != tc.body {
					t.Errorf("watch = %+v, want Stop with transcript detail %q", got, tc.body)
				}
			default:
				t.Error("compact Stop did not notify the watcher")
			}
			noticeEvent := "Stop"
			if tc.record == "" {
				noticeEvent = notify.PostCompactEvent
			}
			h.checkNotices(t, agyEventNotice{noticeEvent, tc.notice})
		})
	}
}

func TestAGYEventManualCompactStaleHooks(t *testing.T) {
	h := newAGYEventTest(t)
	h.append(t, `{"step_index":5,"type":"USER_INPUT","content":"/compact old"}
{"step_index":6,"type":"USER_INPUT","content":"/compact current"}`)
	h.readTurn(t)
	target := h.payload.TmuxTarget
	old := h.bs.InjectConfirm.RegisterExactUserPromptSubmit(target, "/compact old")
	current := h.bs.InjectConfirm.RegisterExactUserPromptSubmit(target, "/compact current")

	h.payload.Prompt = "/compact old"
	h.event("PreInvocation")
	if running, _ := h.bs.HookRunning.IsRunning(target); running {
		t.Error("stale PreInvocation started the current turn")
	}
	checkAGYConfirmation(t, old, false)
	checkAGYConfirmation(t, current, false)
	h.payload.Prompt = "/compact current"
	h.event("PreInvocation")
	checkAGYConfirmation(t, current, true)
	h.append(t, agyCompletedCheckpoint)
	h.bs.InjectQueue.SetHeld(target, 0)

	h.payload.Prompt = "/compact old"
	h.event("Stop")
	h.payload.Prompt, h.payload.TurnID = "/compact current", "5/"
	h.event("Stop")
	if running, _ := h.bs.HookRunning.IsRunning(target); !running || !h.bs.InjectQueue.Held(target) ||
		h.bs.InjectQueue.TurnEnds(target) != 0 {
		t.Error("stale Stop ended the active compact turn")
	}
	h.checkNotices(t)
	h.readTurn(t)
	h.event("Stop")
	h.checkNotices(t, agyEventNotice{notify.PostCompactEvent, "Conversation compacted."})
}

func TestAGYEventManualCompactWithoutCompletionNotice(t *testing.T) {
	for _, tc := range []struct {
		name, prompt, prior, after, reason, detail string
		alreadyVisible                             bool
	}{
		{name: "no-checkpoint"},
		{name: "checkpoint-before-anchor", prior: strings.Replace(agyCompletedCheckpoint, ":7", ":5", 1)},
		{name: "old-step-record", after: strings.Replace(agyCompletedCheckpoint, ":7", ":5", 1)},
		{name: "checkpoint-pending", after: strings.Replace(agyCompletedCheckpoint, "DONE", "RUNNING", 1)},
		{name: "wrong-source", after: strings.Replace(agyCompletedCheckpoint, "SYSTEM", "MODEL", 1)},
		{name: "wrong-type", after: strings.Replace(agyCompletedCheckpoint, "CHECKPOINT", "GENERIC", 1)},
		{name: "next-turn-checkpoint", after: `{"step_index":7,"type":"USER_INPUT","content":"new prompt"}` + "\n" +
			strings.Replace(agyCompletedCheckpoint, ":7", ":8", 1)},
		{name: "cancelled", after: agyCompletedCheckpoint, reason: "USER_CANCELED"},
		{name: "error-reason", after: agyCompletedCheckpoint, reason: "ERROR"},
		{name: "error-detail", after: agyCompletedCheckpoint, reason: "TERMINAL_CUSTOM_HOOK", detail: "native failure"},
		{name: "automatic", prompt: "Continue with the task", after: agyCompletedCheckpoint},
		{name: "body-already-sent", after: agyCompletedCheckpoint + "\n" +
			`{"step_index":8,"type":"PLANNER_RESPONSE","content":"partial reply"}`, alreadyVisible: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newAGYEventTest(t)
			if tc.prior != "" {
				h.append(t, tc.prior)
			}
			prompt := tc.prompt
			if prompt == "" {
				prompt = "/compact"
			}
			h.append(t, fmt.Sprintf(`{"step_index":6,"type":"USER_INPUT","content":%q}`, prompt))
			h.readTurn(t)
			h.payload.Prompt = prompt
			h.event("PreInvocation")
			if tc.name == "automatic" {
				if busy, _ := h.bs.HookRunning.GetBusyState(h.payload.TmuxTarget); busy != stores.BusyWorking {
					t.Errorf("ordinary PreInvocation busy state = %v, want Working", busy)
				}
			}
			if tc.after != "" {
				h.append(t, tc.after)
			}
			if tc.alreadyVisible {
				h.event("PreToolUse")
			}
			h.payload.StopReason, h.payload.Error = tc.reason, tc.detail
			h.event("Stop")
			h.event("Stop")
			switch {
			case tc.detail != "":
				h.checkNotices(t, agyEventNotice{"AgentError", "⚠️ Antigravity run error\n\n" + tc.detail})
			case tc.reason == "ERROR":
				h.checkNotices(t, agyEventNotice{"AgentError", "⚠️ Antigravity run error\n\nERROR"})
			case tc.alreadyVisible:
				h.checkNotices(t, agyEventNotice{"PreToolUse", "partial reply"})
			default:
				h.checkNotices(t)
			}
		})
	}
}

func TestAGYEventResumptionNotice(t *testing.T) {
	const notice = `{"step_index":1,"type":"SYSTEM_MESSAGE","content":"<SYSTEM_MESSAGE>\n[Message] timestamp=2026-12-03T05:00:01Z sender=system priority=MESSAGE_PRIORITY_LOW content=resumption notice\n</SYSTEM_MESSAGE>"}`
	for _, timing := range []string{"before-forward-read", "after-forward-read"} {
		t.Run(timing, func(t *testing.T) {
			h := newAGYEventTest(t)
			h.append(t, `{"step_index":0,"type":"USER_INPUT","content":"resumed prompt"}`)
			target := h.payload.TmuxTarget
			h.payload.Prompt = "resumed prompt"
			confirm := h.bs.InjectConfirm.Register(target, stores.ConfirmUserPromptSubmit, h.payload.Prompt)
			if timing == "before-forward-read" {
				h.append(t, notice)
			}
			h.readTurn(t)
			if timing == "after-forward-read" {
				h.append(t, notice)
			}
			h.event("PreInvocation")
			h.event("PreInvocation")
			checkAGYConfirmation(t, confirm, true)
			checkAGYConfirmation(t, confirm, false)
			if progress := h.bs.SessionCounts.AGYProgress(h.payload.SessionID); progress.Turn != "0/" {
				t.Errorf("resumed turn = %q, want 0/", progress.Turn)
			}

			future := h.bs.InjectConfirm.Register(target, stores.ConfirmUserPromptSubmit, "future prompt")
			h.append(t, `{"step_index":2,"type":"PLANNER_RESPONSE","content":"resumed reply"}`)
			h.readTurn(t)
			watch := h.bs.SessionWatch.Register("agy-test")
			h.event("Stop")
			checkAGYWatch(t, watch, "resumed reply")
			watch = h.bs.SessionWatch.Register("agy-test")
			h.event("Stop")
			checkAGYWatch(t, watch, "")
			h.bs.SessionWatch.Cancel("agy-test", watch)
			if ends := h.bs.InjectQueue.TurnEnds(target); ends != 1 {
				t.Errorf("resumed turn ends = %d, want 1", ends)
			}
			checkAGYConfirmation(t, future, false)
			h.checkNotices(t, agyEventNotice{"Stop", "resumed reply"})

			h.append(t, `{"step_index":3,"type":"SYSTEM_MESSAGE","content":"background task completed"}`)
			h.readTurn(t)
			h.payload.Prompt = "future prompt"
			h.event("PreInvocation")
			if progress := h.bs.SessionCounts.AGYProgress(h.payload.SessionID); progress.Turn != "3/" {
				t.Errorf("background turn = %q, want 3/", progress.Turn)
			}
			h.append(t, `{"step_index":4,"type":"PLANNER_RESPONSE","content":"background reply"}`)
			h.event("Stop")
			checkAGYConfirmation(t, future, false)
			h.checkNotices(t, agyEventNotice{"Stop", "resumed reply"}, agyEventNotice{"Stop", "background reply"})

			h.append(t, `{"step_index":5,"type":"USER_INPUT","content":"future prompt"}`)
			h.readTurn(t)
			h.event("PreInvocation")
			checkAGYConfirmation(t, future, true)
		})
	}
}

func TestAGYEventToolResultThroughSystemNotice(t *testing.T) {
	const notice = `{"step_index":3,"type":"SYSTEM_MESSAGE","content":"<SYSTEM_MESSAGE>\n[Message] timestamp=2026-12-03T05:00:03Z sender=example/task-1 priority=MESSAGE_PRIORITY_HIGH content=task completed\n</SYSTEM_MESSAGE>"}`
	for _, timing := range []string{"before-post-tool-use", "after-post-tool-use", "after-forward-read"} {
		t.Run(timing, func(t *testing.T) {
			h := newAGYEventTest(t)
			h.append(t, `{"step_index":0,"type":"USER_INPUT","content":"read a file"}
{"step_index":1,"type":"PLANNER_RESPONSE","tool_calls":[{"id":"read","name":"read_file"}]}
{"step_index":2,"type":"GENERIC","content":"native tool result"}`)
			h.readTurn(t)
			h.event("PreInvocation")

			chat := &tele.Chat{ID: -1001}
			const body = "<details><summary>Read</summary>input.txt</details>"
			internalID := h.bs.MsgIDMap.Allocate()
			var message *tele.Message
			err := h.bs.MessageQueue.Dispatch(h.payload.SessionID, "test:tool-use", func() error {
				var err error
				message, err = helpers.RetrySendRich(h.bs.Bot, chat, body, helpers.RichSendOpts{TopicID: 17})
				if err == nil {
					h.bs.MsgIDMap.Set(internalID, message.ID, h.payload.SessionID)
				}
				return err
			})
			if err != nil {
				t.Fatal(err)
			}
			h.bs.ToolUseMsgs.Store("read", &stores.ToolUseMsgEntry{
				InternalID: internalID, ChatID: chat.ID, TopicID: 17, Body: body, Rich: true, SessionID: h.payload.SessionID,
			})

			if timing == "before-post-tool-use" {
				h.append(t, notice)
				h.readTurn(t)
			}
			h.payload.ToolUseID, h.payload.ToolName, h.payload.Index = "read", "Read", 2
			h.event("PostToolUse")
			progress := h.bs.SessionCounts.AGYProgress(h.payload.SessionID)
			wantResult := stores.AGYToolResult{ID: "read", Tool: "Read", Step: 2}
			if progress.Turn != "0/" || !slices.Equal(progress.Tools, []stores.AGYToolResult{wantResult}) {
				t.Errorf("PostToolUse did not preserve the pending result: %+v", progress)
			}
			if timing == "after-post-tool-use" {
				h.append(t, notice)
			}
			h.readTurn(t)
			if timing == "after-forward-read" {
				h.append(t, notice)
			}
			h.event("PostInvocation")
			h.checkNotices(t)
			if progress.Turn != "0/" || len(progress.Tools) != 0 {
				t.Errorf("PostInvocation did not consume the result in the user turn: %+v", progress)
			}
			if _, exists := h.bs.ToolUseMsgs.Get("read"); exists {
				t.Error("tool message entry was retained")
			}
			if _, exists := h.bs.MsgIDMap.Get(internalID); exists {
				t.Error("tool message ID mapping was retained")
			}
			for _, call := range h.server.Calls() {
				if call.Method != "editMessageText" {
					continue
				}
				rich, _ := call.Params["rich_message"].(map[string]interface{})
				html, _ := rich["html"].(string)
				if fmt.Sprint(call.Params["message_id"]) != fmt.Sprint(message.ID) ||
					fmt.Sprint(call.Params["chat_id"]) != chat.Recipient() || strings.Count(html, "native tool result") != 1 {
					t.Errorf("edit did not target the original tool message with one native result: %+v", call)
				}
			}
			if got := h.server.Count("editMessageText"); got != 1 {
				t.Errorf("PostInvocation edits = %d, want 1", got)
			}

			h.append(t, `{"step_index":4,"type":"PLANNER_RESPONSE","content":"foreground reply"}`)
			h.readTurn(t)
			h.event("Stop")
			h.event("Stop")
			h.checkNotices(t, agyEventNotice{"Stop", "foreground reply"})
			if got := h.server.Count("editMessageText"); got != 1 {
				t.Errorf("edits after repeated Stop = %d, want 1", got)
			}
		})
	}
}
