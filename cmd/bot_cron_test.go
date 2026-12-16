package cmd

import (
	"encoding/json"
	"fmt"
	"html"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Seraphli/tg-cli/cmd/handlers"
	"github.com/Seraphli/tg-cli/cmd/helpers"
	"github.com/Seraphli/tg-cli/cmd/stores"
	"github.com/Seraphli/tg-cli/internal/config"
	"github.com/Seraphli/tg-cli/internal/injector"
	"github.com/Seraphli/tg-cli/internal/telegram"
	"github.com/Seraphli/tg-cli/internal/tgfake"
	"github.com/gotd/td/tg"
)

// TestCheckAndRunCronJobs_OnceJobInjectedOnceWhileFIFOBlocked: the 2026-11-20 incident. A once job (schedule 1m,
// inject, /compact) is due while the session's hook queue is blocked (a Stop job waiting on Telegram). The 30 s
// ticker must not start the job again while its first run still waits: one run, one "inject:safe" in the queue.
func TestCheckAndRunCronJobs_OnceJobInjectedOnceWhileFIFOBlocked(t *testing.T) {
	bs := newHookRig(t, "cc").bs
	const sid = "sess-cron"
	// A nonexistent tmux socket: when the blocked run is released its injection fails and never reaches a real pane.
	bs.SessionState.Add(sid, "%1@/tmp/tg-cli-test-none", "/work", "")
	bs.SessionState.SetName(sid, "sleeper")
	bs.CronJobs = stores.NewCronJobStore(t.TempDir())
	t0 := time.Now()
	bs.CronJobs.Add(&stores.CronJob{ID: "a6fc63c9-job", Name: "sleep-now-sleeper", Mode: "inject", Schedule: "1m", Once: true,
		Prompt: "/compact", AgentName: "sleeper", NoHeader: true, CreatedAt: t0.Add(-time.Minute)})
	release := make(chan struct{})
	unblock := sync.OnceFunc(func() { close(release) })
	defer unblock()
	bs.SessionEvents.DispatchAsync(sid, "block", func() error { <-release; return nil })
	for k := 0; k < 8; k++ { // ticks every 30 s of job time, up to the 210 s of the incident
		checkAndRunCronJobs(bs, t0.Add(time.Duration(k)*30*time.Second))
		time.Sleep(50 * time.Millisecond) // the run goroutine registers its inject and sets LastRun
	}
	if depth := bs.SessionEvents.QueueDepth(sid); depth != 1 {
		t.Fatalf("%d injections wait in the session queue, want 1", depth)
	}
	unblock()
	waitUntil(t, 3*time.Second, func() bool { return len(bs.CronJobs.All()) == 0 })
}

func TestExecuteInjectJob_FailureShowsOriginalPrompt(t *testing.T) {
	for _, tc := range []struct {
		name, prompt         string
		noHeader, rejectRich bool
	}{
		{name: "slash", prompt: "/new", noHeader: true},
		{name: "multiline-fallback", prompt: "Review tgcli-archive-id <ticket> & **notes**\n\n\n\t- Keep `code` literal.", rejectRich: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			const agent = "cron-agent"
			target := "%1@" + filepath.Join(t.TempDir(), "missing.sock")
			rig := newHookRigAt(t, "cc", target)
			rig.bs.SessionState.SetName(rigSession, agent)
			if err := config.SaveRoutes(config.Routes{NameRouteMap: map[string]config.NameRoute{agent: {ChatID: 1}}}); err != nil {
				t.Fatal(err)
			}

			wantCalls := 1
			if tc.rejectRich {
				rig.tg.On("sendRichMessage", func(map[string]interface{}) tgfake.Reply {
					return tgfake.Reply{Err: "RICH_MESSAGE_INVALID"}
				})
				wantCalls = 2
			}
			job := &stores.CronJob{ID: "ac65777c-job", Name: "scheduled prompt", AgentName: agent, Prompt: tc.prompt, NoHeader: tc.noHeader}
			executeInjectJob(job, rig.bs)

			calls := rig.tg.Calls()
			if len(calls) != wantCalls || calls[0].Method != "sendRichMessage" || (tc.rejectRich && calls[1].Method != "sendMessage") {
				t.Fatalf("unexpected Telegram requests: %+v", calls)
			}
			assertPrompt := func(method, body string) {
				t.Helper()
				before, block, opened := strings.Cut(body, "<pre><code>")
				encoded, after, closed := strings.Cut(block, "</code></pre>")
				if !opened || !closed || !strings.Contains(before, "Agent: "+agent) || !strings.Contains(before, "Prompt:") {
					t.Errorf("%s missing Agent or Prompt block: %q", method, body)
					return
				}
				if decoded := html.UnescapeString(encoded); decoded != tc.prompt {
					t.Errorf("%s Prompt = %q, want %q", method, decoded, tc.prompt)
				}
				_, errorText, _ := strings.Cut(after, "Error:")
				if !strings.Contains(errorText, "clear input failed:") {
					t.Errorf("%s missing tmux error after Prompt: %q", method, body)
				}
			}
			rich, _ := calls[0].Params["rich_message"].(map[string]interface{})
			richBody, _ := rich["html"].(string)
			assertPrompt(calls[0].Method, richBody)
			if tc.rejectRich {
				fallbackBody, _ := calls[1].Params["text"].(string)
				if !strings.Contains(fallbackBody, "Agent: "+agent) || !strings.Contains(fallbackBody, "Prompt:") || !strings.Contains(fallbackBody, tc.prompt) || !strings.Contains(fallbackBody, "clear input failed:") || len(calls[1].Params["entities"].([]tg.MessageEntityClass)) == 0 {
					t.Fatal("fallback lost prompt, entities or error")
				}
			}
		})
	}
}

func TestExecuteInjectJob_PagesStayLegacyAfterInitialFallback(t *testing.T) {
	const agent, chatID, topicID, msgID = "cron-agent", 1, 71, 9001
	target := "%1@" + filepath.Join(t.TempDir(), "missing.sock")
	rig := newHookRigAt(t, "cc", target)
	rig.bs.SessionState.SetName(rigSession, agent)
	if err := config.SaveAppConfig(config.AppConfig{RichMaxRunes: 450}); err != nil {
		t.Fatal(err)
	}
	if err := config.SaveRoutes(config.Routes{NameRouteMap: map[string]config.NameRoute{
		agent: {ChatID: chatID, TopicID: topicID},
	}}); err != nil {
		t.Fatal(err)
	}
	rig.tg.On("sendRichMessage", func(map[string]interface{}) tgfake.Reply {
		return tgfake.Reply{Err: "RICH_MESSAGE_INVALID"}
	})
	prompt := "First line <ticket> & **notes**\n\n\t" + strings.Repeat("中文🙂<&>\n", 40) + "\nLast prompt line."
	job := &stores.CronJob{ID: "ac65777c-job", Name: "scheduled prompt", AgentName: agent, Prompt: prompt}
	executeInjectJob(job, rig.bs)

	calls := rig.tg.Calls()
	if len(calls) != 2 || calls[0].Method != "sendRichMessage" || calls[1].Method != "sendMessage" {
		t.Fatalf("initial requests = %v, want a rich attempt and an HTML fallback", rig.tg.Methods())
	}
	entry, ok := rig.bs.Pages.Get(chatID, msgID)
	if !ok || entry.Rich || entry.CurrentPage != 1 || entry.TopicID != topicID ||
		len(entry.Chunks) < 2 || len(entry.Chunks) != len(entry.LegacyChunks) {
		t.Fatal("initial fallback did not store page 1 in the delivered format with paired chunks")
	}
	first := calls[1].Params
	if fmt.Sprint(first["message_thread_id"]) != fmt.Sprint(topicID) || first["reply_markup"] == nil {
		t.Fatal("initial fallback lost the topic or keyboard")
	}
	msg := telegram.MessageAt(chatID, msgID)
	var delivered strings.Builder
	for i, chunk := range entry.LegacyChunks {
		page := i + 1
		params := first
		if page > 1 {
			start := len(rig.tg.Calls())
			if err := handlers.EditPage(rig.bs, msg, entry, page); err != nil {
				t.Fatal(err)
			}
			edits := rig.tg.Calls()[start:]
			if len(edits) != 1 || edits[0].Method != "editMessageText" || edits[0].Params["rich_message"] != nil {
				t.Fatalf("page %d did not edit directly as HTML", page)
			}
			params = edits[0].Params
		}
		body, _ := params["text"].(string)
		if helpers.CheckLegacyPageHTML(body) != nil ||
			!strings.HasSuffix(body, tgfake.Plain(chunk)) || !strings.Contains(body, fmt.Sprintf("(%d/%d)", page, len(entry.Chunks))) {
			t.Fatalf("page %d lost its body, page number, or HTML format", page)
		}
		delivered.WriteString(chunk)
	}
	body := delivered.String()
	var decoded strings.Builder
	for _, fragment := range strings.Split(body, "<pre><code>")[1:] {
		code, _, _ := strings.Cut(fragment, "</code></pre>")
		decoded.WriteString(html.UnescapeString(code))
	}
	if decoded.String() != prompt || strings.Index(body, "Error:") <= strings.LastIndex(body, "</code></pre>") ||
		!strings.Contains(body, "clear input failed:") {
		t.Fatal("paginated fallback did not preserve the full literal prompt before its injection error")
	}
	if err := handlers.EditPage(rig.bs, msg, entry, 1); err != nil {
		t.Fatal(err)
	}
	calls = rig.tg.Calls()
	last := calls[len(calls)-1].Params
	if last["text"] != first["text"] || !reflect.DeepEqual(last["reply_markup"], first["reply_markup"]) ||
		fmt.Sprint(last["message_id"]) != fmt.Sprint(msgID) {
		t.Fatal("returning to page 1 changed its body, keyboard, or message ID")
	}
}

func TestExecuteInjectJob_AGYCompactQueuesWithoutHeaderOrInjectedNotice(t *testing.T) {
	for _, tc := range []struct {
		name, screen, pendingTool string
		state                     helpers.AGYInputState
	}{
		{name: "working", screen: "⣷  Generating...\n" + strings.Replace(agyQueueComposer(""), "? for shortcuts", "esc to cancel", 1), state: helpers.AGYWorking},
		{name: "compacting", screen: "⣽  Compacting conversation… (0s · esc to cancel)\n" + agyQueueComposer(""), state: helpers.AGYCompacting},
		{name: "pending question", screen: agyQueueComposer(""), state: helpers.AGYEmpty, pendingTool: "AskUserQuestion"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rig, target, keys, _ := newAGYQueueReceiptRig(t, tc.screen, tc.state)
			if tc.pendingTool != "" {
				rig.bs.PendingWait.Register(&stores.PendingWaitEntry{UUID: "pending", TmuxTarget: target, ToolName: tc.pendingTool})
			}
			job := &stores.CronJob{ID: "a6fc63c9-job", Name: "scheduled compaction", Prompt: "/compact keep the decision", AgentName: "agy-receipts"}
			executeInjectJob(job, rig.bs)
			if items := rig.bs.InjectQueue.Flush(target); len(items) != 1 || items[0].Text != job.Prompt {
				t.Fatalf("Cron did not queue the original compact command: %+v", items)
			}
			if data, err := os.ReadFile(keys); err != nil || len(data) != 0 {
				t.Fatalf("queued Cron command reached the pane: %q, err=%v", data, err)
			}
			if tc.pendingTool != "" {
				if snap, ok := rig.bs.PendingWait.GetSnapshot("pending"); !ok || snap.Resolved {
					t.Fatal("Cron compact resolved the pending question")
				}
			}
			var html string
			richCalls := 0
			for _, call := range rig.tg.Calls() {
				if call.Method == "sendRichMessage" {
					richCalls++
					rich, _ := call.Params["rich_message"].(map[string]interface{})
					html, _ = rich["html"].(string)
				}
			}
			if richCalls != 1 {
				t.Fatalf("queued Cron compact sent %d rich notices, want 1", richCalls)
			}
			if !strings.HasPrefix(html, "⏳ Queued") || !strings.Contains(html, job.Prompt) ||
				strings.Contains(html, "⏰ Cron") || strings.Contains(html, "✅ Injected") ||
				strings.Contains(html, "Inject failed") {
				t.Fatalf("queued Cron compact reported the wrong notice: %q", html)
			}
		})
	}
}

func TestCheckAndRunCronJobs_AGYCompactOnceKeepsPromptAndNotificationName(t *testing.T) {
	rig, target, keys, dir := newAGYQueueReceiptRig(t, agyQueueComposer(""), helpers.AGYEmpty)
	bs := rig.bs
	pane, _ := injector.ParseTarget(target)
	seedAGYRestoreState(t, bs, dir, pane, map[string]stores.SessionEntry{
		restoreAGYLiveID: {TmuxTarget: pane.PaneID, CWD: dir, Backend: "agy", Name: "agy-receipts"},
	})
	if err := restoreSessionState(bs, pane.Socket); err != nil {
		t.Fatal(err)
	}
	bs.CronJobs = stores.NewCronJobStore(t.TempDir())
	now := time.Now()
	job := &stores.CronJob{
		ID: "a6fc63c9-job", Name: "scheduled compaction", Prompt: "/compact keep the decision", TmuxTarget: target,
		Mode: "inject", Schedule: "1m", Once: true, CreatedAt: now.Add(-time.Minute),
	}
	if err := bs.CronJobs.Add(job); err != nil {
		t.Fatal(err)
	}
	checkAndRunCronJobs(bs, now)
	waitUntil(t, 3*time.Second, func() bool { data, _ := os.ReadFile(keys); return string(data) == job.Prompt })
	paintAGYQueuePane(t, target, agyQueueComposer(job.Prompt))
	waitUntil(t, 3*time.Second, func() bool { data, _ := os.ReadFile(keys); return string(data) == job.Prompt+"\r" })
	checkAndRunCronJobs(bs, now.Add(2*time.Minute))
	bs.InjectConfirm.NotifyUserPromptSubmit(target, job.Prompt)
	waitUntil(t, 3*time.Second, func() bool { return bs.CronJobs.Get(job.ID) == nil })
	checkAndRunCronJobs(bs, now.Add(3*time.Minute))
	if data, err := os.ReadFile(keys); err != nil || string(data) != job.Prompt+"\r" {
		t.Fatalf("one-shot Cron changed or duplicated the command: %q, err=%v", data, err)
	}
	body, err := json.Marshal(rig.tg.Calls())
	if err != nil {
		t.Fatal(err)
	}
	if rig.tg.Count("sendRichMessage") != 1 || !strings.Contains(string(body), "Injected") || !strings.Contains(string(body), job.Name) {
		t.Fatalf("successful Cron notification lost its job name or result: %s", body)
	}
}
