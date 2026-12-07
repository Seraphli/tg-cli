package cmd

import (
	"bufio"
	"encoding/json"
	"fmt"
	"html"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Seraphli/tg-cli/cmd/handlers"
	"github.com/Seraphli/tg-cli/cmd/helpers"
	"github.com/Seraphli/tg-cli/cmd/stores"
	"github.com/Seraphli/tg-cli/internal/config"
	"github.com/Seraphli/tg-cli/internal/injector"
	"github.com/Seraphli/tg-cli/internal/markdown"
	"github.com/Seraphli/tg-cli/internal/tgfake"
	tele "gopkg.in/telebot.v3"
)

func TestSendVersionNotification_BoundedName(t *testing.T) {
	rig := newHookRig(t, "cc")
	const target = "%900"
	name := strings.Repeat("名<&>", 10000)
	if ok, reason := rig.bs.SessionState.SetName(rigSession, name); !ok {
		t.Fatal(reason)
	}
	if err := config.SaveRoutes(config.Routes{NameRouteMap: map[string]config.NameRoute{
		rigSession: {ChatID: 1, TopicID: 7},
	}}); err != nil {
		t.Fatal(err)
	}
	sendVersionNotification(rig.bs, target, "2.0.0", "2.0.1")
	calls := rig.tg.Calls()
	if len(calls) != 1 || calls[0].Method != "sendRichMessage" || fmt.Sprint(calls[0].Params["message_thread_id"]) != "7" {
		t.Fatalf("version notification did not reach its original topic: %v", rig.tg.Methods())
	}
	body := notificationRequest(t, calls[0], true, 4096)
	wantName := markdown.EscapeRich(string([]rune(name)[:127]) + "…")
	markup, err := json.Marshal(calls[0].Params["reply_markup"])
	if err != nil {
		t.Fatal(err)
	}
	var controls tele.ReplyMarkup
	if err := json.Unmarshal(markup, &controls); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(body, "📟 "+target+" ("+wantName+")") ||
		!strings.Contains(body, "<b>2.0.0</b> → <b>2.0.1</b>") ||
		len(controls.InlineKeyboard) != 1 || len(controls.InlineKeyboard[0]) != 1 ||
		controls.InlineKeyboard[0][0].Text != "🔄 Upgrade" || controls.InlineKeyboard[0][0].Data != "\fupgrade|"+target {
		t.Fatal("version notification lost its bounded name, versions, pane, or Upgrade button")
	}
}

// TestScanCustomCommandsFrontmatter tests the YAML frontmatter parsing logic
// used in scanCustomCommands. Since that function hardcodes ~/.claude/commands/,
// we replicate the parsing logic here with temp files.
func TestScanCustomCommandsFrontmatter(t *testing.T) {
	// parseDesc replicates the file-parsing logic from scanCustomCommands
	parseDesc := func(path, defaultDesc string) string {
		desc := defaultDesc
		f, err := os.Open(path)
		if err != nil {
			return desc
		}
		defer f.Close()
		scanner := bufio.NewScanner(f)
		if scanner.Scan() {
			line := strings.TrimSpace(scanner.Text())
			if line == "---" {
				// YAML frontmatter: scan until closing --- and extract description
				for scanner.Scan() {
					fmLine := strings.TrimSpace(scanner.Text())
					if fmLine == "---" {
						break
					}
					if strings.HasPrefix(fmLine, "description:") {
						desc = helpers.TruncateStr(strings.TrimSpace(strings.TrimPrefix(fmLine, "description:")), 200)
					}
				}
			} else {
				line = strings.TrimLeft(line, "# ")
				if len(line) > 0 {
					desc = helpers.TruncateStr(line, 200)
				}
			}
		}
		return desc
	}

	tmpDir := t.TempDir()

	tests := []struct {
		name        string
		content     string
		defaultDesc string
		expected    string
	}{
		{
			name:        "frontmatter with description",
			content:     "---\ndescription: My test description\n---\nBody content here\n",
			defaultDesc: "default",
			expected:    "My test description",
		},
		{
			name:        "frontmatter without description field",
			content:     "---\ntitle: Something\nauthor: me\n---\nBody\n",
			defaultDesc: "default",
			expected:    "default",
		},
		{
			name:        "heading first line no frontmatter",
			content:     "# My Heading\nSome body text\n",
			defaultDesc: "default",
			expected:    "My Heading",
		},
		{
			name:        "plain first line no frontmatter",
			content:     "Just a plain line\nMore content\n",
			defaultDesc: "default",
			expected:    "Just a plain line",
		},
	}

	for i, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			path := filepath.Join(tmpDir, strings.ReplaceAll(tt.name, " ", "_")+string(rune('0'+i))+".md")
			if err := os.WriteFile(path, []byte(tt.content), 0644); err != nil {
				t.Fatalf("failed to write temp file: %v", err)
			}
			got := parseDesc(path, tt.defaultDesc)
			if got != tt.expected {
				t.Errorf("got %q, want %q", got, tt.expected)
			}
		})
	}
}

// TestQuoteOriginalMessage tests the blockquote formatting logic used in processUserInput.
func TestQuoteOriginalMessage(t *testing.T) {
	tests := []struct {
		name     string
		text     string
		expected string // expected quoted result (before the \n\n separator)
	}{
		{"single line", "hello world", "> hello world"},
		{"multi line", "line1\nline2\nline3", "> line1\n> line2\n> line3"},
		{"empty text", "", ""},
		{"long text no truncation", strings.Repeat("a", 600), "> " + strings.Repeat("a", 600)},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// Replicate the quote logic from processUserInput
			if tt.text == "" {
				if tt.expected != "" {
					t.Errorf("expected empty but got %q", tt.expected)
				}
				return
			}
			quoted := tt.text
			var lines []string
			for _, line := range strings.Split(quoted, "\n") {
				lines = append(lines, "> "+line)
			}
			result := strings.Join(lines, "\n")
			if result != tt.expected {
				t.Errorf("got %q, want %q", result, tt.expected)
			}
		})
	}
}

// callBodies returns the JSON bodies of the requests the fake Telegram got for one method, in order.
func callBodies(tg *tgfake.Server, method string) (bodies []string) {
	for _, c := range tg.Calls() {
		if body, _ := json.Marshal(c.Params); c.Method == method {
			bodies = append(bodies, string(body))
		}
	}
	return bodies
}

// pasteOf is what the recorder pane shows for one injected group.
func pasteOf(text string) string { return "^[[200~" + text + "^[[201~\n" }

// TestDeliverInjectQueue_SlashCommandInjectedAlone: the queue of the 2026-11-20 incident, [/compact, /compact,
// wake-up prompt], was joined into ONE input and the wake-up prompt was swallowed by the slash command. A slash
// command is injected alone, and in a Force mode the later items are held (back in the queue, in order) until the
// session is idle, because Claude Code runs a queued slash command only at the turn end: a later Force flush in the
// same turn (the agent's next tool call) must not inject them either. Every undelivered item is listed in exactly
// one "⏳ Queued" message, also when the user sends one more message while the flush runs (it queues itself with a
// Queued message of its own); the idle flush edits that message to "✅ Injected", so no ⏳ stays for a delivered item.
func TestDeliverInjectQueue_SlashCommandInjectedAlone(t *testing.T) {
	if _, err := exec.LookPath("tmux"); err != nil {
		t.Skip("tmux not installed")
	}
	const wake, late = "You just woke up. Read the sleep-state document.", "/usage"
	rig := newHookRig(t, "cc")
	bs := rig.bs
	bs.ReactionTracker = stores.NewReactionTrackerStore()
	// A private tmux server. Its pane records every byte the injector sends (ESC shown as ^[) and echoes each
	// received line with the "❯ " prefix, so the pane scan of SafeInjectText confirms a paste like a real prompt.
	orig, server := injector.ServerName, fmt.Sprintf("tgcli-test-%d", os.Getpid())
	injector.ServerName = server
	t.Cleanup(func() { exec.Command("tmux", "-L", server, "kill-server").Run(); injector.ServerName = orig })
	rec := filepath.Join(t.TempDir(), "rec")
	recorder := fmt.Sprintf(`printf '\033[?2004h'; cat -v | tee %s | sed -u 's/^/❯ /'`, rec)
	if err := injector.NewSessionCmd("-d", "-s", "rec", "-x", "80", "-y", "24", recorder).Run(); err != nil {
		t.Fatal(err)
	}
	panes, err := injector.ListPanes("rec")
	if err != nil {
		t.Fatal(err)
	}
	target := panes[0]
	bs.SessionState.Add("sess-slash-t2", target, "/work", "")
	if err := config.SaveRoutes(config.Routes{NameRouteMap: map[string]config.NameRoute{"sess-slash-t2": {ChatID: 1}}}); err != nil {
		t.Fatal(err)
	}
	// The three messages were queued while the agent was busy: one "⏳ Queued" message holds them.
	queued, err := helpers.RetrySendRich(bs.Bot, &tele.Chat{ID: 1}, "⏳ Queued [a] (3)", helpers.RichSendOpts{})
	if err != nil {
		t.Fatal(err)
	}
	for _, text := range []string{"/compact", "/compact", wake} {
		bs.InjectQueue.Enqueue(target, stores.InjectItem{Text: text})
	}
	bs.InjectQueue.SetNotifyMsg(target, bs.InjectQueue.GetInjectID(target), stores.InjectQueueNotice{ChatID: 1, MsgID: queued.ID})
	pasted := func() string { got, _ := os.ReadFile(rec); return string(got) }
	check := func(after string) {
		t.Helper()
		if got := pasted(); got != pasteOf("/compact") {
			t.Fatalf("after %s the pane received %q, want exactly one /compact paste", after, got)
		}
		if queue := bs.InjectQueue.GetTexts(target); !slices.Equal(queue, []string{"/compact", wake, late}) {
			t.Fatalf("after %s the queue is %q, want [/compact, wake-up, late message] as three separate items", after, queue)
		}
	}
	// While the first flush injects the /compact the user sends one more message: the agent is busy, so it queues
	// itself and posts a "⏳ Queued" message of its own.
	flushed := make(chan struct{})
	go func() { deliverInjectQueue(bs, target, "", stores.InjectModeQueuedCommand); close(flushed) }()
	waitUntil(t, 3*time.Second, func() bool { return !bs.InjectQueue.HasItems(target) }) // the flush took the three items
	bs.InjectQueue.Enqueue(target, stores.InjectItem{Text: late})
	helpers.NotifyQueued(bs.Bot, bs.InjectQueue, &tele.Chat{ID: 1}, 0, target, target)
	<-flushed
	check("the first flush")
	deliverInjectQueue(bs, target, "", stores.InjectModeQueuedCommand)
	check("the second Force flush")
	sent, edited := callBodies(rig.tg, "sendRichMessage"), callBodies(rig.tg, "editMessageText")
	if len(sent) != 2 || len(edited) != 2 || !strings.Contains(edited[1], "⏳ Queued") || !strings.Contains(edited[1], wake) || !strings.Contains(edited[1], late) || strings.Count(edited[1], "/compact") != 1 {
		t.Fatalf("Telegram got the messages %q and the edits %q, want the late message's Queued message edited to list the three held items and no second one", sent, edited)
	}
	if !strings.Contains(edited[0], "(1 of 3)") || strings.Count(edited[0], "/compact") != 1 || strings.Contains(edited[0], "⏳") {
		t.Fatalf("the old message was edited to %q, want it to list only the delivered /compact", edited[0])
	}
	deliverInjectQueue(bs, target, "", stores.InjectModeIdle) // the Stop-routed or idle-ticker flush
	if got, want := pasted(), pasteOf("/compact")+pasteOf("/compact")+pasteOf(wake)+pasteOf(late); got != want {
		t.Fatalf("after the idle flush the pane received %q, want %q", got, want)
	}
	edited = callBodies(rig.tg, "editMessageText")
	if len(edited) != 3 || !strings.Contains(edited[2], "✅ Injected") || !strings.Contains(edited[2], "(3)") || strings.Contains(edited[2], "⏳") {
		t.Fatalf("the Queued message was edited to %q, want \"✅ Injected (3)\" with no ⏳", edited)
	}
}

// TestDeliverInjectQueue_MediaItemWaitsForIdle: while the agent works the user sends a text and then a picture message
// (two files and a caption). A Force flush (a tool boundary of the same turn) injects the text but never the picture
// message, however often it runs: the paths and the caption stay ONE queued item, listed in one "⏳ Queued" message that
// no Force flush touches again; the idle flush pastes the item as ONE message and edits that message to "✅ Injected".
func TestDeliverInjectQueue_MediaItemWaitsForIdle(t *testing.T) {
	const media = "📎 /tmp/a.jpg /tmp/b.jpg\nwhat is wrong here"
	rig := newHookRig(t, "cc")
	bs := rig.bs
	bs.ReactionTracker = stores.NewReactionTrackerStore()
	target, rec := newMediaQueueRecorder(t)
	bs.SessionState.Add("sess-media", target, "/work", "")
	if err := config.SaveRoutes(config.Routes{NameRouteMap: map[string]config.NameRoute{"sess-media": {ChatID: 1}}}); err != nil {
		t.Fatal(err)
	}
	bs.HookRunning.SetBusyState(target, stores.BusyWorking, "")
	if err := handlers.InjectMessage(bs, target, "text A", nil); err != nil {
		t.Fatal(err)
	}
	if err := handlers.InjectMessage(bs, target, "what is wrong here", []string{"/tmp/a.jpg", "/tmp/b.jpg"}); err != nil {
		t.Fatal(err)
	}
	pasted := func() string { got, _ := os.ReadFile(rec); return string(got) }
	paste := func(text string) string { return "^[[200~" + text + "^[[201~" }
	if pasted() != "" || bs.InjectQueue.ItemCount(target) != 2 {
		t.Fatalf("the busy agent got %q and the queue holds %d items, want nothing pasted and both messages queued", pasted(), bs.InjectQueue.ItemCount(target))
	}
	textA := "^U" + paste("text A") + "\n"
	check := func(after string) {
		t.Helper()
		if got := pasted(); got != textA {
			t.Fatalf("after %s the pane received %q, want only the text %q", after, got, textA)
		}
		if queue := bs.InjectQueue.GetTexts(target); !slices.Equal(queue, []string{media}) || !bs.InjectQueue.HeadHasPaths(target) {
			t.Fatalf("after %s the queue is %q, want the picture message as ONE item", after, queue)
		}
		if sent, edited := len(callBodies(rig.tg, "sendRichMessage")), len(callBodies(rig.tg, "editMessageText")); sent != 2 || edited != 2 {
			t.Fatalf("after %s Telegram got %d messages and %d edits, want the first Queued message edited to the delivered text and one new Queued message for the picture message", after, sent, edited)
		}
	}
	deliverInjectQueue(bs, target, "", stores.InjectModeQueuedCommand)
	check("the first Force flush")
	deliverInjectQueue(bs, target, "", stores.InjectModeQueuedCommand)
	check("the second Force flush")
	bs.HookRunning.SetBusyState(target, stores.BusyIdle, "")
	deliverInjectQueue(bs, target, "", stores.InjectModeIdle)
	want := textA + "^U" + paste("/tmp/a.jpg") + paste(" /tmp/b.jpg") + paste("\nwhat is wrong here") + "\n"
	waitUntil(t, 3*time.Second, func() bool { return len(pasted()) >= len(want) })
	if got := pasted(); got != want {
		t.Fatalf("after the idle flush the pane received %q, want %q", got, want)
	}
	edited := callBodies(rig.tg, "editMessageText")
	if bs.InjectQueue.HasItems(target) || len(edited) != 3 || !strings.Contains(edited[2], "✅ Injected") || !strings.Contains(edited[2], "📎 /tmp/a.jpg /tmp/b.jpg") {
		t.Fatalf("the queue has items: %v, the edits are %q, want an empty queue and the last edit \"✅ Injected\" with the files", bs.InjectQueue.HasItems(target), edited)
	}
}

func newMediaQueueRecorder(t *testing.T) (string, string) {
	t.Helper()
	if _, err := exec.LookPath("tmux"); err != nil {
		t.Skip("tmux not installed")
	}
	// A private tmux server. Its pane records every byte the injector sends (ESC shown as ^[, Ctrl-U as ^U) and shows them
	// after a "❯ " prompt that comes back after every Enter, so the pane scan of SafeInjectText confirms the first paste of
	// each injection like a real prompt.
	orig, server := injector.ServerName, fmt.Sprintf("tgcli-test-media-%d", os.Getpid())
	injector.ServerName = server
	t.Cleanup(func() {
		socket, _ := exec.Command("tmux", "-L", server, "display-message", "-p", "#{socket_path}").Output()
		exec.Command("tmux", "-L", server, "kill-server").Run()
		os.Remove(strings.TrimSpace(string(socket))) // kill-server leaves the socket file behind
		injector.ServerName = orig
	})
	rec := filepath.Join(t.TempDir(), "rec")
	recorder := fmt.Sprintf(`printf '\033[?2004h'; stty -icanon -echo; cat -v | tee %s | perl -e '$|=1; print "❯ "; while (sysread(STDIN, $c, 1)) { print $c; print "❯ " if $c eq "\n" }'`, rec)
	if err := injector.NewSessionCmd("-d", "-s", "rec", "-x", "80", "-y", "24", recorder).Run(); err != nil {
		t.Fatal(err)
	}
	waitUntil(t, 3*time.Second, func() bool { _, err := os.Stat(rec); return err == nil })
	panes, err := injector.ListPanes("rec")
	if err != nil {
		t.Fatal(err)
	}
	return panes[0], rec
}

func TestDeliverInjectQueue_ReceiptPages(t *testing.T) {
	for _, tc := range []struct {
		name                                    string
		length                                  int
		partial, g2, legacyPreview, failDetails bool
	}{
		{name: "short"},
		{name: "long original topic", length: 3000},
		{name: "partly injected with G2", length: 1100, partial: true, g2: true},
		{name: "partly injected with legacy preview", length: 1100, partial: true, legacyPreview: true},
		{name: "details fail after partial injection", length: 3000, partial: true, failDetails: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			target, rec := newMediaQueueRecorder(t)
			rig := newHookRigAt(t, "cc", target)
			bs := rig.bs
			bs.ReactionTracker = stores.NewReactionTrackerStore()
			bind := func(chatID int64, topicID int) {
				t.Helper()
				if err := config.SaveRoutes(config.Routes{NameRouteMap: map[string]config.NameRoute{
					rigSession: {ChatID: chatID, TopicID: topicID},
				}}); err != nil {
					t.Fatal(err)
				}
			}
			bind(1, 17)
			items := []stores.InjectItem{{Text: "first <&>"}}
			if tc.length > 0 {
				items = append(items, stores.InjectItem{
					Text:  "caption\n" + strings.Repeat("界<&>", tc.length) + "\ntgcli-archive-id\ncaption tail",
					Paths: []string{"/tmp/first.png", "/tmp/second<&>.png"},
				}, stores.InjectItem{Text: "third <&>"})
			}
			if tc.partial {
				items[0].Receipt = &stores.ReactionEntry{ChatID: 1, MsgID: 101}
				pane, err := injector.ParseTarget(target)
				if err != nil {
					t.Fatal(err)
				}
				rig.tg.On("setMessageReaction", func(map[string]any) tgfake.Reply {
					// The first group was confirmed. Remove this test pane so
					// the media group's initial tmux operation fails.
					if err := injector.TmuxCmd(pane, "kill-pane", "-t", pane.PaneID).Run(); err != nil {
						t.Errorf("close isolated recorder: %v", err)
					}
					return tgfake.Reply{Result: true}
				})
			}
			for _, item := range items {
				bs.InjectQueue.Enqueue(target, item)
			}
			if tc.legacyPreview {
				rig.tg.On("sendRichMessage", func(map[string]any) tgfake.Reply {
					return tgfake.Reply{Err: "Bad Request: rich preview rejected"}
				})
			}
			helpers.NotifyQueued(bs.Bot, bs.InjectQueue, &tele.Chat{ID: 1}, 17, target, target)
			_, id, notice := bs.InjectQueue.Preview(target)
			if id == "" || notice.MsgID == 0 || notice.ChatID != 1 || notice.TopicID != 17 || notice.Legacy != tc.legacyPreview {
				t.Fatalf("unexpected original queue preview: %q %+v", id, notice)
			}
			previewCalls := len(rig.tg.Calls())
			bind(2, 27)
			reply := tgfake.Reply{Result: map[string]any{
				"message_id": notice.MsgID, "chat": map[string]any{"id": notice.ChatID},
			}}
			if tc.g2 {
				rig.tg.On("editMessageText", func(p map[string]any) tgfake.Reply {
					if p["rich_message"] != nil {
						return tgfake.Reply{Err: "Bad Request: rich receipt rejected"}
					}
					return reply
				})
			}
			if tc.failDetails {
				reject := func(map[string]any) tgfake.Reply { return tgfake.Reply{Err: "Bad Request: detail rejected"} }
				rig.tg.On("sendRichMessage", reject)
				rig.tg.On("sendMessage", reject)
			}

			deliverInjectQueue(bs, target, "", stores.InjectModeIdle)
			pasted, err := os.ReadFile(rec)
			if err != nil {
				t.Fatal(err)
			}
			wantSubmissions := len(items)
			receiptHead := fmt.Sprintf("✅ Injected [%s] (%d)", id, len(items))
			wantDetails := make([]string, len(items))
			for i, item := range items {
				wantDetails[i] = item.Display()
			}
			var wantQueue []string
			if tc.partial {
				wantSubmissions = 1
				receiptHead = fmt.Sprintf("⚠️ Partly injected [%s] (1 of 3)", id)
				wantQueue = slices.Clone(wantDetails[1:])
				wantDetails[0] = "✅ " + wantDetails[0]
				for i := 1; i < len(wantDetails); i++ {
					wantDetails[i] = "❌ " + wantDetails[i]
				}
			}
			if got := strings.Count(string(pasted), "^[[201~\n"); got != wantSubmissions {
				t.Fatalf("terminal submissions = %d, want %d", got, wantSubmissions)
			}
			if queue, _, preview := bs.InjectQueue.Preview(target); !slices.Equal(queue, wantQueue) || preview.MsgID != 0 {
				t.Fatalf("remaining queue has %d items, want %d, preview = %+v", len(queue), len(wantQueue), preview)
			}

			var edits, detailCalls int
			var details strings.Builder
			for _, call := range rig.tg.Calls()[previewCalls:] {
				if call.Method == "setMessageReaction" {
					continue
				}
				if fmt.Sprint(call.Params["chat_id"]) != "1" {
					t.Fatalf("%s used the changed chat: %v", call.Method, call.Params["chat_id"])
				}
				body, legacy := call.Params["text"].(string)
				if legacy {
					if err := helpers.CheckLegacyPageHTML(body); err != nil {
						t.Fatal(err)
					}
				} else {
					body = call.Params["rich_message"].(map[string]any)["html"].(string)
					if err := helpers.CheckRichPageHTML(body, 0); err != nil {
						t.Fatal(err)
					}
					body = strings.ReplaceAll(body, "<br>", "\n")
				}
				body = html.UnescapeString(body)
				if call.Method == "editMessageText" {
					if fmt.Sprint(call.Params["message_id"]) != fmt.Sprint(notice.MsgID) {
						t.Fatalf("receipt edited message %v, want %d", call.Params["message_id"], notice.MsgID)
					}
					if tc.g2 && !legacy {
						continue // Rejected rich edit, followed by one accepted summary.
					}
					if legacy != (tc.g2 || tc.legacyPreview) {
						t.Fatalf("unexpected receipt edit format, legacy = %t", legacy)
					}
					edits++
					want := receiptHead + "\n📟 " + target
					if tc.length == 0 {
						want += "\n──────\n" + wantDetails[0] + "\n──────"
					}
					if body != want {
						t.Fatalf("receipt edit has %d bytes, want %q", len(body), want)
					}
					continue
				}
				if fmt.Sprint(call.Params["message_thread_id"]) != "17" {
					t.Fatalf("details used the changed topic: %v", call.Params["message_thread_id"])
				}
				detailCalls++
				if tc.failDetails {
					continue
				}
				if legacy != (tc.g2 || tc.legacyPreview) {
					t.Fatalf("unexpected format for page %d, legacy = %t", detailCalls, legacy)
				}
				wantHeader := fmt.Sprintf("%s (page %d)\n📟 %s\n──────\n", receiptHead, detailCalls, target)
				if !strings.HasPrefix(body, wantHeader) || !strings.HasSuffix(body, "\n──────") {
					t.Fatalf("detail page %d has an incorrect header or separator", detailCalls)
				}
				details.WriteString(strings.TrimSuffix(strings.TrimPrefix(body, wantHeader), "\n──────"))
			}
			if edits != 1 {
				t.Fatalf("accepted edits = %d, want 1", edits)
			}
			switch {
			case tc.length == 0:
				if detailCalls != 0 {
					t.Fatalf("short receipt sent %d details", detailCalls)
				}
			case tc.failDetails:
				if detailCalls == 0 || rig.tg.Count("sendMessage") != 1 {
					t.Fatalf("expected a rejected detail page, calls = %v", rig.tg.Methods())
				}
			default:
				want := strings.Join(wantDetails, "\n")
				if details.String() != want || detailCalls < 2 {
					t.Fatalf("details contain %d of %d bytes across %d pages", details.Len(), len(want), detailCalls)
				}
			}
		})
	}
}

func TestNotifyQueued_LegacyPreviewFollowsTopic(t *testing.T) {
	rig := newHookRig(t, "cc")
	const target = "%900"
	chat := &tele.Chat{ID: 1}
	iq := rig.bs.InjectQueue
	iq.Enqueue(target, stores.InjectItem{Text: "tgcli-archive-id\n" + strings.Repeat("界<&>", 3500)})
	rig.tg.On("sendRichMessage", func(map[string]any) tgfake.Reply {
		return tgfake.Reply{Err: "Bad Request: rich preview rejected"}
	})
	rig.tg.On("sendMessage", func(p map[string]any) tgfake.Reply {
		msgID, topicID := 9001, 18
		if fmt.Sprint(p["message_thread_id"]) == "27" {
			msgID, topicID = 9002, 27
		}
		return tgfake.Reply{Result: map[string]any{
			"message_id": msgID, "message_thread_id": topicID, "chat": map[string]any{"id": 1},
		}}
	})
	helpers.NotifyQueued(rig.bs.Bot, iq, chat, 17, target, target)
	_, id, first := iq.Preview(target)
	if first != (stores.InjectQueueNotice{ChatID: 1, TopicID: 18, MsgID: 9001, Legacy: true}) {
		t.Fatalf("stored preview coordinates and format = %+v", first)
	}
	iq.Enqueue(target, stores.InjectItem{Text: "later"})
	helpers.NotifyQueued(rig.bs.Bot, iq, chat, 18, target, target)
	helpers.NotifyQueued(rig.bs.Bot, iq, chat, 27, target, target)
	_, currentID, currentPreview := iq.Preview(target)
	if currentID != id || currentPreview != (stores.InjectQueueNotice{ChatID: 1, TopicID: 27, MsgID: 9002, Legacy: true}) {
		t.Fatalf("after routing change the batch is %q, preview %+v", currentID, currentPreview)
	}
	wantMethods := []string{"sendRichMessage", "sendMessage", "editMessageText", "sendRichMessage", "sendMessage"}
	if methods := rig.tg.Methods(); !slices.Equal(methods, wantMethods) {
		t.Fatalf("preview calls = %v, want %v", methods, wantMethods)
	}
	for _, call := range rig.tg.Calls() {
		body, legacy := call.Params["text"].(string)
		if legacy {
			if err := helpers.CheckLegacyPageHTML(body); err != nil {
				t.Fatal(err)
			}
		} else {
			body = call.Params["rich_message"].(map[string]any)["html"].(string)
			if err := helpers.CheckRichPageHTML(body, 0); err != nil {
				t.Fatal(err)
			}
		}
		if !strings.Contains(body, "… (") || !strings.Contains(body, "items, truncated)") {
			t.Fatalf("%s did not retain the preview truncation marker", call.Method)
		}
		if !strings.Contains(html.UnescapeString(body), "tgcli-archive-id") {
			t.Fatalf("%s did not retain the literal archive marker", call.Method)
		}
		if call.Method == "editMessageText" && (!legacy || fmt.Sprint(call.Params["message_id"]) != "9001") {
			t.Fatalf("same-topic legacy preview edited in the wrong format or message: %+v", call.Params)
		}
	}
}

func TestSendInjectReceiptPages_G2PreservesAcceptedPrefix(t *testing.T) {
	rig := newHookRig(t, "cc")
	const head = "✅ Injected [receipt] (1)"
	reply := tgfake.Reply{Result: map[string]any{"message_id": 9001, "chat": map[string]any{"id": 1}}}
	rig.tg.On("sendRichMessage", func(p map[string]any) tgfake.Reply {
		body := p["rich_message"].(map[string]any)["html"].(string)
		if strings.HasPrefix(body, head+" (page 1)") {
			return reply
		}
		return tgfake.Reply{Err: "Bad Request: rich detail rejected"}
	})
	source := "first " + strings.Repeat("首<&>", 2400) + "\nsecond " + strings.Repeat("尾<&>", 2400) + "\nreceipt tail"
	err := sendInjectReceiptPages(rig.bs.Bot, &tele.Chat{ID: 1}, 19, source, head,
		func(title, body string) string { return title + "\n" + markdown.EscapeHTML(body) }, helpers.PageRich, 0)
	if err != nil {
		t.Fatal(err)
	}
	if rich, legacy := rig.tg.Count("sendRichMessage"), rig.tg.Count("sendMessage"); rich != 2 || legacy < 2 {
		t.Fatalf("expected the second rich page to require a smaller legacy suffix: %v", rig.tg.Methods())
	}
	var got strings.Builder
	page := 1
	for i, call := range rig.tg.Calls() {
		if fmt.Sprint(call.Params["message_thread_id"]) != "19" {
			t.Fatalf("page %d lost its topic: %v", page, call.Params["message_thread_id"])
		}
		if i == 1 { // The rejected rich page did not reach the chat.
			continue
		}
		body, legacy := call.Params["text"].(string)
		if legacy {
			if err := helpers.CheckLegacyPageHTML(body); err != nil {
				t.Fatal(err)
			}
		} else {
			body = call.Params["rich_message"].(map[string]any)["html"].(string)
			body = strings.ReplaceAll(body, "<br>", "\n")
		}
		title, content, ok := strings.Cut(body, "\n")
		if !ok || title != fmt.Sprintf("%s (page %d)", head, page) {
			t.Fatalf("page %d has incorrect heading %q", page, title)
		}
		got.WriteString(html.UnescapeString(content))
		page++
	}
	if got.String() != source {
		t.Fatalf("delivered source differs from the original (%d of %d bytes)", got.Len(), len(source))
	}
}
