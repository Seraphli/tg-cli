package cmd

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Seraphli/tg-cli/cmd/helpers"
	"github.com/Seraphli/tg-cli/cmd/hooks"
	"github.com/Seraphli/tg-cli/cmd/stores"
	"github.com/Seraphli/tg-cli/internal/config"
	"github.com/Seraphli/tg-cli/internal/notify"
	"github.com/Seraphli/tg-cli/internal/tgfake"
)

func postCompactPageTool(rig *hookRig, id, path string) {
	rig.post("PreToolUse", map[string]interface{}{
		"tool_name": "Read", "tool_use_id": id, "tool_input": map[string]string{"file_path": path},
	})
	drainNotificationQueues(rig)
}

func TestCompactToolHeaderBudget(t *testing.T) {
	base := notify.NotificationData{Event: "CompactTool", AgentName: "Agent", Project: "probe", TmuxTarget: "%15",
		Runtime:    notify.RuntimeInfo{Model: "gpt-6", Effort: "high", PermissionMode: "never"},
		CLICommand: strings.Repeat("x", 40000), ContextUsedPct: 25, ContextUsedTokens: 25000, ContextWindowSize: 100000}
	t.Run("merge", func(t *testing.T) {
		nd := base
		nd.Body = notify.BuildCompactToolDetails("Read", json.RawMessage(`{"file_path":"FIRST"}`), "", 0) + "\n" +
			notify.BuildCompactToolDetails("Read", json.RawMessage(`{"file_path":"SECOND"}`), "", 0)
		if !helpers.FitsRichNotification(&nd, 700) {
			t.Fatal("short tool details did not merge")
		}
		raw := base
		if notify.NotificationBodyBudget(&raw, 4000, false) == 0 || raw.CLICommand != "" || raw.Runtime != base.Runtime {
			t.Fatal("raw CLI reduction lost runtime")
		}
		text := helpers.FinalizeRichHTMLWithID(notify.BuildNotificationText(nd), 73)
		header, body, ok := strings.Cut(text, "</details>")
		if !ok || !strings.Contains(header, "[Agent]") || !strings.Contains(header, "<details><summary>📋 C:25%") ||
			!strings.Contains(header, " gpt-6 H</summary>") || !strings.Contains(header, "🔒 Permission Mode: never") ||
			!strings.Contains(header, "🆔 #73") || !strings.Contains(header, "📂 probe") || !strings.Contains(header, "📟 %15") ||
			strings.Contains(text, "🖥") || !strings.Contains(body, "FIRST") || strings.Index(body, "SECOND") <= strings.Index(body, "FIRST") {
			t.Fatalf("lost folded metadata or tool order: %.700q", text)
		}
	})
	t.Run("fallback", func(t *testing.T) {
		nd := base
		nd.Project, nd.Body = strings.Repeat("p", 320), "read file"
		entry, err := helpers.BuildNotificationPages(nd, helpers.PageRich, 300)
		if err != nil {
			t.Fatal(err)
		}
		text, _, err := helpers.NotificationPageView(entry, helpers.PageRich)
		text = helpers.FinalizeRichHTML(text)
		if err != nil || strings.ContainsAny(text, "🤖🔒📋") || strings.Contains(text, "gpt-6") || entry.Runtime != (notify.RuntimeInfo{}) ||
			!strings.Contains(text, "Tool Activity") || !strings.Contains(text, "📟 %15") ||
			!strings.Contains(text, nd.Body) || strings.ContainsAny(text, "📂📊🖥") || strings.Contains(text, "[Agent]") {
			t.Fatalf("invalid minimal notification: %q, %v", text, err)
		}
	})
}

func TestCompactTool_FinalPageBudget(t *testing.T) {
	for _, tc := range []struct {
		name  string
		sizes []int
		want  []string
	}{
		{name: "long first item", sizes: []int{2000, 30}, want: []string{"sendRichMessage", "sendRichMessage"}},
		{name: "accumulated overflow", sizes: []int{140, 140, 140}, want: []string{"sendRichMessage", "editMessageText", "sendRichMessage"}},
		{name: "long first item after overflow", sizes: []int{140, 140, 2000}, want: []string{"sendRichMessage", "editMessageText", "sendRichMessage"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rig := newHookRig(t, "codex")
			rig.bs.ReactionTracker = stores.NewReactionTrackerStore()
			const cap = 700
			pagingConfig(t, `{"toolNotifyCompact":true,"toolNotifyList":["Read"],"richMaxRunes":700}`)
			for i, size := range tc.sizes {
				mark := fmt.Sprintf("DETAIL-%d-TAIL", i+1)
				postCompactPageTool(rig, mark, "entry-"+strings.Repeat(string(rune('甲'+i)), size)+mark)
			}
			calls := rig.tg.Calls()
			if !slices.Equal(rig.tg.Methods(), tc.want) {
				t.Fatalf("Telegram operations were %v, want %v", rig.tg.Methods(), tc.want)
			}
			for _, call := range calls {
				notificationRequest(t, call, true, cap)
			}
			if len(calls) == 3 {
				if fmt.Sprint(calls[1].Params["message_id"]) != "9001" {
					t.Fatal("pending items did not edit the old group before sending the new group")
				}
				old := notificationRequest(t, calls[1], true, cap)
				a, b := strings.LastIndex(old, "DETAIL-1-TAIL"), strings.LastIndex(old, "DETAIL-2-TAIL")
				if a < 0 || b <= a || strings.Contains(old, "DETAIL-3-TAIL") {
					t.Fatal("pending details are missing or reordered in the old group")
				}
			}
			for i, size := range tc.sizes {
				if size < cap {
					continue
				}
				first, msgID := calls[0], 9001
				if i > 0 {
					first, msgID = calls[2], 9003
				}
				if first.Params["reply_markup"] == nil {
					t.Fatal("long tool detail has no page controls")
				}
				pages := notificationPagesFromTelegram(t, rig, 1, msgID, first, true, cap)
				if strings.Count(pages, string(rune('甲'+i))) < size || !strings.Contains(pages, fmt.Sprintf("DETAIL-%d-TAIL", i+1)) {
					t.Fatal("long tool detail did not survive pagination")
				}
			}
		})
	}
}

func TestCompactTool_FloodRetryTakenBeforeOverflow(t *testing.T) {
	rig := newHookRig(t, "codex")
	rig.bs.ReactionTracker = stores.NewReactionTrackerStore()
	pagingConfig(t, `{"toolNotifyCompact":true,"toolNotifyList":["Read"],"richMaxRunes":700}`)
	const chatID, oldMsgID, newMsgID = 1, 101, 102
	oldFirst := strings.Repeat("甲", 140) + "-OLD-FIRST"
	oldPending := strings.Repeat("乙", 140) + "-OLD-PENDING"
	newItem := strings.Repeat("丙", 140) + "-NEW-ITEM"
	var lastID atomic.Int32
	lastID.Store(oldMsgID - 1)
	rig.tg.On("sendRichMessage", func(map[string]any) tgfake.Reply {
		msgID := lastID.Add(1)
		if msgID == newMsgID {
			page, ok := rig.bs.Pages.Get(chatID, oldMsgID)
			if !ok || page.Source == nil || !strings.Contains(page.Source.Raw, oldPending) {
				t.Error("the new group reached Telegram before the original message edit succeeded")
			}
		}
		return tgfake.Sent(int(msgID))
	})
	postCompactPageTool(rig, "one", oldFirst)
	postCompactPageTool(rig, "two", oldPending)
	pending := rig.bs.CompactTools.TakePending(rigSession)
	if pending == nil {
		t.Fatal("the second item did not leave a pending edit for the old group")
	}
	if id, ok := rig.bs.MsgIDMap.Get(pending.InternalID); !ok || id != oldMsgID {
		t.Fatalf("the pending edit targets Telegram message %d, want %d", id, oldMsgID)
	}
	onTicker := func(edit stores.CompactEdit) {
		t.Helper()
		if !rig.bs.MessageQueue.TryDispatchAsync(rigSession, "msg:compact-edit", func() error {
			hooks.EditCompact(rig.bs, rigSession, edit, false)
			return nil
		}) {
			t.Fatal("ticker could not enqueue the edit on the Message FIFO")
		}
		drainNotificationQueues(rig)
	}
	rig.tg.On("editMessageText", func(map[string]any) tgfake.Reply { return tgfake.Reply{RetryAfter: 1} })
	onTicker(*pending)
	afterFlood, ok := rig.bs.CompactTools.Get(rigSession)
	if !ok || !afterFlood.Dirty || afterFlood.FloodUntil.IsZero() {
		t.Fatal("the 429 edit did not schedule its retry")
	}
	rig.tg.On("editMessageText", func(map[string]any) tgfake.Reply {
		return tgfake.Sent(int(oldMsgID))
	})

	// Pause the ticker after TakeDue, let the hook deliver the overflow, then resume the ticker enqueue.
	var due stores.CompactEdit
	waitUntil(t, 3*time.Second, func() bool {
		var ok bool
		due, ok = rig.bs.CompactTools.TakeDue(compactEditWindow)[rigSession]
		return ok
	})
	if due.InternalID != pending.InternalID || due.Seq <= pending.Seq {
		t.Fatalf("got retry for internal message %d at sequence %d, want message %d after sequence %d",
			due.InternalID, due.Seq, pending.InternalID, pending.Seq)
	}
	postCompactPageTool(rig, "three", newItem)
	onTicker(due)

	wantMethods := []string{"sendRichMessage", "editMessageText", "editMessageText", "sendRichMessage"}
	if methods := rig.tg.Methods(); !slices.Equal(methods, wantMethods) {
		t.Fatalf("Telegram operations were %v, want %v after the late retry was enqueued", methods, wantMethods)
	}
	calls := rig.tg.Calls()
	for _, i := range []int{1, 2} {
		if id := fmt.Sprint(calls[i].Params["message_id"]); id != fmt.Sprint(oldMsgID) {
			t.Fatalf("Telegram edit %d targeted message %s, want %d", i, id, oldMsgID)
		}
	}
	first := notificationRequest(t, calls[0], true, 700)
	edited := notificationRequest(t, calls[2], true, 700)
	newBody := notificationRequest(t, calls[3], true, 700)
	firstPos, pendingPos := strings.Index(edited, oldFirst), strings.Index(edited, oldPending)
	if !strings.Contains(first, oldFirst) || strings.Contains(first, "OLD-PENDING") || firstPos < 0 || pendingPos <= firstPos ||
		strings.Contains(edited, "NEW-ITEM") || !strings.Contains(newBody, newItem) || strings.Contains(newBody, "OLD-") {
		t.Fatal("the old message edit or the new group lost, reordered, or mixed tool content")
	}
	current, ok := rig.bs.CompactTools.Get(rigSession)
	if !ok || current.InternalID == pending.InternalID {
		t.Fatal("the new group did not remain open after the late retry")
	}
	if id, ok := rig.bs.MsgIDMap.Get(current.InternalID); !ok || id != newMsgID {
		t.Fatalf("the new group maps to Telegram message %d, want %d", id, newMsgID)
	}
	t.Logf("Telegram accepted original message %d, then its complete edit after the 429, then new message %d; the late retry made no extra request", oldMsgID, newMsgID)
}

func TestCompactTool_LegacyDeliveryAndEdit(t *testing.T) {
	for _, fallbackOnSend := range []bool{true, false} {
		t.Run(fmt.Sprintf("fallback_on_send=%t", fallbackOnSend), func(t *testing.T) {
			const chatID, msgID = 22, 71
			rig := newRoutedHookRig(t, "codex", "%900", chatID)
			rig.bs.ReactionTracker = stores.NewReactionTrackerStore()
			pagingConfig(t, `{"toolNotifyCompact":true,"toolNotifyList":["Read"]}`)

			delivered := tgfake.Sent(int(msgID))
			rig.tg.On("sendRichMessage", func(map[string]interface{}) tgfake.Reply {
				if fallbackOnSend {
					return tgfake.Reply{Err: notificationRichRejected}
				}
				return delivered
			})
			rig.tg.On("sendMessage", func(map[string]interface{}) tgfake.Reply { return delivered })
			rig.tg.On("editMessageText", func(p map[string]interface{}) tgfake.Reply {
				if p["rich_message"] != nil {
					return tgfake.Reply{Err: notificationRichRejected}
				}
				return delivered
			})
			switchToolRuntime(t, rig, "gpt-6")
			postCompactPageTool(rig, "first", "FIRST")
			switchToolRuntime(t, rig, "gpt-6.2-sol")
			initial, ok := rig.bs.CompactTools.Get(rigSession)
			if !ok || initial.ChatID != chatID || initial.Rich == fallbackOnSend {
				t.Fatal("compact tool did not record its actual initial destination and format")
			}
			flush := func() []tgfake.Call {
				t.Helper()
				before := len(rig.tg.Calls())
				pending := rig.bs.CompactTools.TakePending(rigSession)
				if pending == nil || pending.InternalID != initial.InternalID {
					t.Fatal("legacy paging replaced the compact group")
				}
				err := rig.bs.MessageQueue.Dispatch(rigSession, "test:compact-edit", func() error {
					hooks.EditCompact(rig.bs, rigSession, *pending, false)
					return nil
				})
				if err != nil {
					t.Fatal(err)
				}
				return rig.tg.Calls()[before:]
			}
			postCompactPageTool(rig, "long second", strings.Repeat("详", 6000)+"LEGACY-TAIL")
			calls := flush()
			count := 2
			if fallbackOnSend {
				count = 1
			}
			if len(calls) != count || calls[count-1].Params["reply_markup"] == nil ||
				fmt.Sprint(calls[count-1].Params["chat_id"]) != fmt.Sprint(chatID) ||
				fmt.Sprint(calls[count-1].Params["message_id"]) != fmt.Sprint(msgID) {
				t.Fatal("the first legacy edit did not re-page the original compact message")
			}
			if !fallbackOnSend {
				notificationRequest(t, calls[0], true, 30000)
			}
			pages := notificationPagesFromTelegram(t, rig, chatID, msgID, calls[count-1], false, 4096)
			if !strings.Contains(pages, "🤖 Model: gpt-6 · Effort: high") || strings.Contains(pages, "gpt-6.2-sol") {
				t.Fatal("merged tool edit used a newer turn")
			}
			if !strings.Contains(pages, "FIRST") || !strings.Contains(pages, "LEGACY-TAIL") || strings.Count(pages, "详") < 6000 {
				t.Fatal("legacy compact pages lost tool details")
			}
			postCompactPageTool(rig, "third", "THIRD-TAIL")
			if fallbackOnSend {
				prior, _ := rig.bs.Pages.Get(chatID, msgID)
				rig.tg.On("editMessageText", func(map[string]interface{}) tgfake.Reply {
					return tgfake.Reply{RetryAfter: 1}
				})
				flooded := flush()
				if len(flooded) != 1 || flooded[0].Params["rich_message"] != nil {
					t.Fatal("legacy 429 did not yield the Message FIFO after one attempt")
				}
				current, _ := rig.bs.Pages.Get(chatID, msgID)
				if current != prior || len(rig.bs.CompactTools.TakeDue(0)) != 0 {
					t.Fatal("legacy 429 published unsent content or skipped the retry wait")
				}
				rig.tg.On("editMessageText", func(map[string]interface{}) tgfake.Reply { return delivered })
			}
			calls = flush()
			if len(calls) != 1 || !strings.Contains(notificationRequest(t, calls[0], false, 4096), "THIRD-TAIL") {
				t.Fatal("later edits did not use the cached legacy format and viewed range")
			}
		})
	}
}

// compactRig is newHookRig with compact tool notifications on and a transcript that holds 20 Read tool calls;
// read(n) posts the PreToolUse of call n (it reads /tmp/card-NN.txt).
func compactRig(t *testing.T, backend string) (*hookRig, func(n int)) {
	t.Helper()
	rig := newHookRig(t, backend)
	rig.bs.ReactionTracker = stores.NewReactionTrackerStore()
	if err := os.WriteFile(config.GetConfigPath(), []byte(`{"toolNotifyCompact":true,"toolNotifyList":["Read"]}`), 0644); err != nil {
		t.Fatal(err)
	}
	var transcript strings.Builder
	for i := 1; i <= 20; i++ {
		line, _ := json.Marshal(map[string]interface{}{"type": "assistant", "message": map[string]interface{}{"id": fmt.Sprintf("msg-%d", i),
			"content": []map[string]interface{}{{"type": "tool_use", "id": fmt.Sprintf("toolu-%d", i), "name": "Read", "input": map[string]string{"file_path": fmt.Sprintf("/tmp/card-%02d.txt", i)}}}}})
		transcript.Write(line)
		transcript.WriteByte('\n')
	}
	path := filepath.Join(t.TempDir(), "transcript.jsonl")
	if err := os.WriteFile(path, []byte(transcript.String()), 0644); err != nil {
		t.Fatal(err)
	}
	return rig, func(n int) {
		rig.post("PreToolUse", map[string]interface{}{"prompt_id": "P1", "tool_name": "Read", "tool_use_id": fmt.Sprintf("toolu-%d", n),
			"transcript_path": path, "tool_input": map[string]string{"file_path": fmt.Sprintf("/tmp/card-%02d.txt", n)}})
	}
}

// cardsIn counts the tool lines (card-01.txt to card-18.txt) a message body carries.
func cardsIn(body string) (n int) {
	for i := 1; i <= 18; i++ {
		if strings.Contains(body, fmt.Sprintf("card-%02d.txt", i)) {
			n++
		}
	}
	return n
}

// TestCompactToolBurst_OneEditPerWindowFlushedBeforeSentence: the 2026-11-20 burst, 18 tool calls 0.8 s apart,
// then the agent's sentence, with Telegram answering the second edit with a flood wait of 2 s. The compact tool
// message is edited once per 5 s window (not once per line), the pending lines are edited in before the sentence
// goes out below, the edit after the flood wait carries the lines that arrived meanwhile, and the Message FIFO
// is never parked in the flood sleep.
func TestCompactToolBurst_OneEditPerWindowFlushedBeforeSentence(t *testing.T) {
	rig, read := compactRig(t, "cc")
	ctx, cancel := context.WithCancel(context.Background())
	var ticker sync.WaitGroup
	ticker.Go(func() { startStreamLoop(ctx, rig.bs) })
	t.Cleanup(func() { cancel(); ticker.Wait() })
	const sentence = "The eighteen cards are open."
	type event struct {
		kind string // "edit", "flood" or "sentence"
		at   time.Time
		body string
	}
	var mu sync.Mutex
	var events []event
	record := func(kind string, p map[string]interface{}) {
		body, _ := json.Marshal(p)
		events = append(events, event{kind, time.Now(), string(body)})
	}
	ok := tgfake.Sent(int(9001))
	rig.tg.On("editMessageText", func(p map[string]interface{}) tgfake.Reply {
		mu.Lock()
		defer mu.Unlock()
		if edits := len(events); edits == 1 { // the second edit request (the first event is the first edit)
			record("flood", p)
			return tgfake.Reply{RetryAfter: 2}
		}
		record("edit", p)
		return ok
	})
	rig.tg.On("sendRichMessage", func(p map[string]interface{}) tgfake.Reply {
		mu.Lock()
		defer mu.Unlock()
		if body, _ := json.Marshal(p); strings.Contains(string(body), sentence) {
			record("sentence", p)
		}
		return ok
	})
	probed := false
	for n := 1; n <= 18; n++ {
		read(n)
		time.Sleep(800 * time.Millisecond)
		mu.Lock()
		flooding := len(events) > 1 && events[1].kind == "flood" && time.Since(events[1].at) < 2*time.Second
		mu.Unlock()
		if flooding && !probed { // a probe on the Message FIFO during the flood wait must not wait for it
			probed = true
			start := time.Now()
			rig.bs.MessageQueue.Dispatch(rigSession, "probe", func() error { return nil })
			if d := time.Since(start); d > 200*time.Millisecond {
				t.Errorf("the Message FIFO was parked for %v during the flood wait", d)
			}
		}
	}
	time.Sleep(400 * time.Millisecond)
	rig.post("MessageDisplay", map[string]interface{}{"message_id": "m-sentence", "turn_id": "T1", "prompt_id": "P1", "index": 0, "final": true, "delta": sentence})
	waitUntil(t, 5*time.Second, func() bool {
		mu.Lock()
		defer mu.Unlock()
		return events[len(events)-1].kind == "sentence"
	})
	drainNotificationQueues(rig)
	mu.Lock()
	defer mu.Unlock()
	edits := 0
	for _, e := range events {
		if e.kind == "edit" {
			edits++
		}
	}
	if edits > 5 {
		t.Errorf("%d edits for 18 lines, want at most 5", edits)
	}
	last := events[len(events)-2] // the event just before the sentence
	if last.kind != "edit" || cardsIn(last.body) != 18 {
		t.Errorf("before the sentence went out the last event is %s with %d of 18 lines, want an edit with all 18", last.kind, cardsIn(last.body))
	}
	if !probed {
		t.Error("no flood wait was observed")
	}
	for i, e := range events {
		if e.kind != "flood" {
			continue
		}
		next := events[i+1]
		if next.kind != "edit" || next.body == e.body || cardsIn(next.body) <= cardsIn(e.body) || next.at.Sub(e.at) < 1900*time.Millisecond {
			t.Errorf("after the flood wait the next event is %s %v later with %d lines (the flooded edit had %d), want a newer edit after the 2 s wait", next.kind, next.at.Sub(e.at), cardsIn(next.body), cardsIn(e.body))
		}
	}
}

// TestCompactTool_UserPromptSubmitClosesOpenMessage: a user prompt arrives while a compact tool message is open
// and the agent goes on with a tool call without writing text first. The pending line of the old message is
// edited in and the next tool line is a NEW message at the bottom, not an edit of the message above.
func TestCompactTool_UserPromptSubmitClosesOpenMessage(t *testing.T) {
	rig, read := compactRig(t, "cc")
	read(1) // sends message M1
	time.Sleep(300 * time.Millisecond)
	read(2) // pending in M1's window
	rig.post("UserPromptSubmit", map[string]interface{}{"prompt_id": "P1", "prompt": "go on"})
	read(3)
	time.Sleep(time.Second)
	var methods, bodies []string
	for _, c := range rig.tg.Calls() {
		if body, _ := json.Marshal(c.Params); c.Method == "sendRichMessage" || c.Method == "editMessageText" {
			methods, bodies = append(methods, c.Method), append(bodies, string(body))
		}
	}
	if strings.Join(methods, " ") != "sendRichMessage editMessageText sendRichMessage" {
		t.Fatalf("Telegram saw %v, want send M1, edit M1, send M2", methods)
	}
	if !strings.Contains(bodies[0], "card-01.txt") || !strings.Contains(bodies[1], "card-02.txt") || strings.Contains(bodies[1], "card-03.txt") ||
		!strings.Contains(bodies[2], "card-03.txt") || strings.Contains(bodies[2], "card-01.txt") {
		t.Fatalf("wrong lines: M1 %q, edit %q, M2 %q", bodies[0], bodies[1], bodies[2])
	}
}

// TestCompactTool_PendingEditBeforeMessageBelow: an agent makes tool calls, the second line is still inside the 5 s
// window of the compact message, and then a message goes out below: a codex agent's reply, a question a cc agent
// asks the boss, or the notice after a cc compaction (which also ends a held state). The pending
// line is edited into the message above BEFORE the message below is sent.
func TestCompactTool_PendingEditBeforeMessageBelow(t *testing.T) {
	const question = `{"session_id":"sess-late","tmux_target":"%900","backend":"cc","tool_name":"AskUserQuestion","tool_input":{"questions":[{"header":"Card","question":"Which card first?","multiSelect":false,"options":[{"label":"One","description":"card one"},{"label":"Two","description":"card two"}]}]}}`
	cases := []struct {
		name, backend, below string // below: text of the message sent below
		trigger              func(t *testing.T, rig *hookRig)
	}{
		{"reply", "codex", "Both cards are open.", func(t *testing.T, rig *hookRig) {
			rig.post("Stop", map[string]interface{}{"project": "proj", "last_assistant_message": "Both cards are open."})
		}},
		{"question", "cc", "Which card first?", func(t *testing.T, rig *hookRig) {
			ctx, cancel := context.WithCancel(context.Background())
			t.Cleanup(cancel)
			req, _ := http.NewRequestWithContext(ctx, "POST", rig.url+"/pending/connect?uuid=q1", strings.NewReader(question))
			go http.DefaultClient.Do(req)
		}},
		{"compaction", "cc", "Conversation compacted.", func(t *testing.T, rig *hookRig) {
			// A Force flush held later input until the queued /compact ran.
			rig.bs.InjectQueue.SetHeld("%900", 0)
			rig.post("SessionStart", map[string]interface{}{"source": "compact"})
			rig.post("PostCompact", map[string]interface{}{"trigger": "manual"})
		}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			rig, read := compactRig(t, c.backend)
			read(1) // sends message M1
			time.Sleep(300 * time.Millisecond)
			read(2) // pending in M1's window
			c.trigger(t, rig)
			sent := func() (seen []string) {
				for _, c2 := range rig.tg.Calls() {
					body, _ := json.Marshal(c2.Params)
					switch {
					case c2.Method == "editMessageText" && strings.Contains(string(body), "card-02.txt"):
						seen = append(seen, "edit with line 2")
					case strings.Contains(string(body), c.below):
						seen = append(seen, "message below")
					}
				}
				return seen
			}
			waitUntil(t, 8*time.Second, func() bool { return slices.Contains(sent(), "message below") }) // a cc question waits up to 3 s for a new text bubble first
			time.Sleep(300 * time.Millisecond)
			if got := strings.Join(sent(), ", "); got != "edit with line 2, message below" {
				t.Fatalf("Telegram saw %q, want the edit with line 2 before the message below", got)
			}
			// The compaction case sets the held mark, and SessionStart clears it.
			if rig.bs.InjectQueue.Held("%900") {
				t.Fatal("the target is still held after the compaction ended")
			}
		})
	}
}
