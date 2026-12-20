package cmd

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"regexp"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/Seraphli/tg-cli/cmd/handlers"
	"github.com/Seraphli/tg-cli/cmd/helpers"
	"github.com/Seraphli/tg-cli/cmd/stores"
	"github.com/Seraphli/tg-cli/internal/config"
	"github.com/Seraphli/tg-cli/internal/notify"
	"github.com/Seraphli/tg-cli/internal/telegram"
	"github.com/Seraphli/tg-cli/internal/tgfake"
	"github.com/gotd/td/tg"
)

func incidentPane(t *testing.T, argumentSize int) string {
	t.Helper()
	dir := t.TempDir()
	argument := filepath.Join(dir, "argument.txt")
	if err := os.WriteFile(argument, []byte(strings.Repeat("x", argumentSize)), 0600); err != nil {
		t.Fatal(err)
	}
	return privateIncidentPane(t, dir, "/bin/sh", "-c", `exec /usr/bin/python3 -c 'import time; time.sleep(90)' "$(cat "$1")"`, "sh", argument)
}

func privateIncidentPane(t *testing.T, dir string, argv ...string) string {
	t.Helper()
	sock := filepath.Join(dir, "tmux.sock")
	args := []string{"-S", sock, "-f", "/dev/null", "new-session", "-d", "-P", "-F", "#{pane_id} #{pane_pid}", "-c", dir}
	out, err := exec.Command("tmux", append(args, argv...)...).CombinedOutput()
	if err != nil {
		t.Fatalf("private tmux: %v: %s", err, out)
	}
	t.Cleanup(func() { _ = exec.Command("tmux", "-S", sock, "kill-server").Run() })
	pane, pid, _ := strings.Cut(strings.TrimSpace(string(out)), " ")
	for i := 0; i < 100; i++ {
		if argv[0] == "/bin/sh" {
			comm, _ := exec.Command("ps", "-p", pid, "-o", "comm=").Output()
			if strings.TrimSpace(string(comm)) == "python3" {
				return pane + "@" + sock
			}
		} else if _, err := os.Stat(filepath.Join(dir, "ready")); err == nil {
			return pane + "@" + sock
		}
		time.Sleep(20 * time.Millisecond)
	}
	capture, _ := exec.Command("tmux", "-S", sock, "capture-pane", "-p", "-t", pane).CombinedOutput()
	t.Fatalf("private pane pid %s not ready: %s", pid, capture)
	return ""
}

func TestPaneCommandSelection(t *testing.T) {
	const ready = `import time; open("ready","w").close(); time.sleep(90)`
	t.Run("direct", func(t *testing.T) {
		argv := []string{"/usr/bin/python3", "-c", `import subprocess,sys; subprocess.run([sys.executable,"-c",sys.argv[1],"x"*40000+"TOOL"+"-TAIL"])`, ready, "main  tail"}
		target := privateIncidentPane(t, t.TempDir(), argv...)
		if got := helpers.GetPaneCLICommand(target); got != strings.Join(argv, " ") {
			t.Fatalf("wrong direct command: %.300q", got)
		}
	})
	t.Run("wrapper", func(t *testing.T) {
		argv := []string{"/usr/bin/python3", "-c", ready, "foreground-tail"}
		cmd := []string{"/bin/zsh", "-flic", `sleep 90 & /bin/sh -c '"$@" & wait' sh "$@"; :`, "zsh"}
		target := privateIncidentPane(t, t.TempDir(), append(cmd, argv...)...)
		if got := helpers.GetPaneCLICommand(target); got != strings.Join(argv, " ") {
			t.Fatalf("wrong foreground command: %q", got)
		}
	})
}

func pagingConfig(t *testing.T, content string) {
	t.Helper()
	if err := os.WriteFile(config.GetConfigPath(), []byte(content), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := config.ReloadAppConfig(); err != nil {
		t.Fatal(err)
	}
}

func pagingPayload(t *testing.T, call tgfake.Call, rich bool, limit int) string {
	t.Helper()
	text, _ := call.Params["text"].(string)
	if rich {
		rm, _ := call.Params["rich_message"].(map[string]interface{})
		text, _ = rm["html"].(string)
	} else if mode := call.Params["rich_message"]; mode != nil {
		t.Fatalf("raw request has rich content %v", mode)
	}
	if n := utf8.RuneCountInString(text); n == 0 || n > limit {
		t.Fatalf("%s payload has %d runes, want 1..%d", call.Method, n, limit)
	}
	return text
}

func pagingClick(t *testing.T, bs *BotState, call tgfake.Call, messageID, page int) {
	t.Helper()
	var markup tg.ReplyMarkupClass
	var peer tg.InputPeerClass
	switch req := call.Request.(type) {
	case *tg.MessagesSendMessageRequest:
		peer, markup = req.Peer, req.ReplyMarkup
	case *tg.MessagesEditMessageRequest:
		if req.ID != messageID {
			t.Fatalf("page edit targeted %d, want %d", req.ID, messageID)
		}
		peer, markup = req.Peer, req.ReplyMarkup
	default:
		t.Fatalf("unexpected page request %T", req)
	}
	keyboard, ok := markup.(*tg.ReplyInlineMarkup)
	if !ok || keyboard == nil {
		t.Fatalf("page markup is %T, want inline buttons", markup)
	}
	chat := telegram.InputChat(peer)
	if chat != 1 {
		t.Fatalf("page sent to chat %d, want 1", chat)
	}
	want := fmt.Sprintf("\fp|%d", page)
	for _, row := range keyboard.Rows {
		for _, button := range row.Buttons {
			cb, ok := button.Type.(*tg.InlineButtonTypeCallback)
			if !ok || string(cb.Data) != want {
				continue
			}
			m := tgfake.Text(chat, messageID, 0, "")
			m.ReplyMarkup = keyboard
			q := &tg.UpdateBotCallbackQuery{Peer: m.PeerID, MsgID: m.ID, UserID: 1, QueryID: int64(page), Data: cb.Data}
			if err := handlers.RegisterCallbackHandlers(bs).DispatchCallback(bs.Bot.Context, bs.Bot, q, m); err != nil {
				t.Fatal(err)
			}
			return
		}
	}
	t.Fatalf("missing next-page button %q: %v", want, keyboard)
}

// The hook rig allocates IDs for each send and edit, starting just above this base.
// Callback acknowledgements do not consume IDs.
const pagingRecorderIDBase = 9000

// Acknowledgements, body conservation, bounded headers, callback IDs, and send order
// are checked against the same fake Telegram RPC for each isolated tmux incident.
func TestPagingIncident(t *testing.T) {
	t.Setenv("COLUMNS", "80")
	for _, tc := range []struct {
		name string
		raw  bool
		size int
	}{
		{name: "normal", size: 20},
		{name: "rich_257", size: 209},
		{name: "raw_257", raw: true, size: 209},
		{name: "rich_39348", size: 39300},
		{name: "raw_4248", raw: true, size: 4200},
	} {
		t.Run(tc.name, func(t *testing.T) {
			target := incidentPane(t, tc.size)
			rig := newHookRigAt(t, "cc", target)
			bs, tg := rig.bs, rig.tg
			handlers.RegisterCallbackHandlers(bs)
			format, send, limit := "", "sendRichMessage", 30000
			if tc.raw {
				format, send, limit = "raw", "sendMessage", 4000
			}
			configure := func(max int) {
				pagingConfig(t, fmt.Sprintf(`{"notifyFormat":%q,"paginationMaxRunes":%d,"richMaxRunes":%d}`, format, max, max))
			}
			notifyEvent := func(pane, project, body string) int {
				t.Helper()
				return sendEventNotification(bs, int64(1), rigSession, "PreToolUse", project, "", pane, body, "", "Agent", 0)
			}
			command := helpers.GetPaneCLICommand(target)
			if n := utf8.RuneCountInString(command); n != tc.size+48 {
				t.Fatalf("full tmux argv has %d runes, want %d", n, tc.size+48)
			}
			configure(0)
			id := notifyEvent(target, "probe", "A short update.")
			calls := tg.Calls()
			if id != pagingRecorderIDBase+1 || len(calls) != 1 || calls[0].Method != send {
				t.Fatalf("first acknowledgement id=%d, methods=%v", id, tg.Methods())
			}
			text := pagingPayload(t, calls[0], !tc.raw, limit)
			oversized := tc.size > 209
			validHeader := func(text string) bool {
				if oversized {
					return !strings.Contains(text, "🖥") && strings.Contains(text, "📂 probe") && strings.Contains(text, "[Agent]")
				}
				return strings.Contains(text, "🖥 "+command)
			}
			if !validHeader(text) || !strings.Contains(text, target) || !strings.Contains(text, "A short update.") {
				t.Fatalf("incorrect command metadata, route, or body: %q", text)
			}
			if tc.size == 20 {
				return
			}

			configure(650)
			body, pageLimit := strings.Repeat("甲乙丙", 450), 650
			if oversized && tc.raw {
				body, pageLimit = strings.Repeat("甲乙丙", 1800), 4000
			}
			id = notifyEvent(target, "probe", body)
			const pagedID = pagingRecorderIDBase + 2
			entry, ok := bs.Pages.Get(1, id)
			calls = tg.Calls()
			if id != pagedID || len(calls) != 2 || calls[1].Method != send ||
				!ok || len(entry.Chunks) < 2 || len(entry.Chunks) > 12 {
				t.Fatalf("paged acknowledgement id=%d entry=%v", id, ok)
			}
			current := calls[1]
			for i, chunk := range entry.Chunks {
				out := pagingPayload(t, current, !tc.raw, pageLimit)
				if !validHeader(out) || !strings.Contains(out, target) {
					t.Fatalf("page %d lost its snapshot metadata: %q", i+1, out)
				}
				nd := notify.NotificationData{Event: "PreToolUse", Project: "probe", AgentName: "Agent",
					TmuxTarget: target, CLICommand: command, Body: chunk, Page: i + 1, TotalPages: len(entry.Chunks), ContextUsedPct: -1}
				if oversized {
					nd.CLICommand = ""
				}
				want := notify.BuildNotificationText(nd)
				if !tc.raw {
					want = helpers.FinalizeRichHTML(want)
				}
				if out != want {
					t.Fatalf("page %d differs from the frozen render", i+1)
				}
				if i+1 < len(entry.Chunks) {
					start := len(tg.Calls())
					pagingClick(t, bs, current, id, i+2)
					callback := tg.Calls()[start:]
					if len(callback) != 2 || callback[0].Method != "editMessageText" || fmt.Sprint(callback[0].Params["message_id"]) != fmt.Sprint(id) || callback[1].Method != "answerCallbackQuery" {
						t.Fatalf("page %d callback did not edit and acknowledge message %d", i+2, id)
					}
					current = callback[0]
				}
			}
			tags := regexp.MustCompile(`<[^>]+>`)
			if got := tags.ReplaceAllString(strings.Join(entry.Chunks, ""), ""); got != body {
				t.Fatalf("page bodies changed: got %d runes, want %d", utf8.RuneCountInString(got), utf8.RuneCountInString(body))
			}
			if !oversized {
				return
			}

			body = strings.Repeat("甲乙丙", 450)
			configure(1)
			fallbackID := pagedID + (len(entry.Chunks) - 1) + 1
			start := len(tg.Calls())
			laterID := fallbackID
			if tc.raw {
				if got := notifyEvent(target, "probe", body); got != fallbackID {
					t.Fatalf("invalid raw configuration fallback acknowledgement = %d, want %d", got, fallbackID)
				}
				call := tg.Calls()[start:]
				if len(call) != 1 || call[0].Method != send || !strings.Contains(pagingPayload(t, call[0], false, limit), body) || call[0].Params["reply_markup"] != nil {
					t.Fatal("invalid raw configuration did not send the full body as a single message")
				}
				pane := "%1@/" + strings.Repeat("x", 3700)
				start = len(tg.Calls())
				id = notifyEvent(pane, strings.Repeat("目", 320), strings.Repeat("文", 400))
				const rawPageEdits = 1
				rawFallbackID := fallbackID + 1
				laterID = rawFallbackID + rawPageEdits + 1
				entry, ok = bs.Pages.Get(1, id)
				if id != rawFallbackID || !ok || entry.Project != "" || entry.AgentName != "" || entry.TmuxTarget != pane {
					t.Fatalf("raw fallback lost its routing or retained optional data: id=%d entry=%v", id, ok)
				}
				call = tg.Calls()[start:]
				if len(call) != 1 || call[0].Method != send {
					t.Fatalf("raw fallback did not send a first page: %v", tg.Methods())
				}
				start++
				pagingClick(t, bs, call[0], id, 2)
				callback := tg.Calls()[start:]
				if len(callback) != 2 || callback[0].Method != "editMessageText" || fmt.Sprint(callback[0].Params["message_id"]) != fmt.Sprint(id) || callback[1].Method != "answerCallbackQuery" {
					t.Fatalf("raw fallback did not edit and acknowledge message %d", id)
				}
				edited := pagingPayload(t, callback[0], false, limit)
				if !strings.Contains(edited, pane) || strings.Contains(edited, "📂") || strings.Contains(edited, "[Agent]") {
					t.Fatal("raw second page restored optional metadata or lost the route")
				}
				start = len(tg.Calls())
				if got := notifyEvent("%1@/"+strings.Repeat("x", 4100), "probe", body); got != 0 || len(tg.Calls()) != start {
					t.Fatalf("oversized route should fail before transport, got acknowledgement=%d", got)
				}
			} else {
				if got := notifyEvent(target, "probe", body); got != 0 || len(tg.Calls()) != start {
					t.Fatalf("mandatory rich header cannot fit in one rune, got acknowledgement=%d", got)
				}
				configure(650)
			}

			start = len(tg.Calls())
			if got := notifyEvent(target, "probe", "A later update."); got != laterID {
				t.Fatalf("later acknowledgement = %d, want %d", got, laterID)
			}
			call := tg.Calls()[start:]
			if len(call) != 1 || call[0].Method != send || !strings.Contains(pagingPayload(t, call[0], !tc.raw, limit), "A later update.") {
				t.Fatal("same Bot did not deliver the later message")
			}
		})
	}
}

func TestPagingIncidentStreamAndTool(t *testing.T) {
	target := incidentPane(t, 39300)
	rig := newHookRigAt(t, "cc", target)
	rig.bs.ReactionTracker = stores.NewReactionTrackerStore()
	handlers.RegisterCallbackHandlers(rig.bs)
	pagingConfig(t, `{"richMaxRunes":600,"toolNotifyEnabled":true,"toolNotifyList":["Read"]}`)
	const toolUseID = "paging-tool"
	const promptID = "paging-prompt"
	input := map[string]string{"file_path": "/tmp/paging-probe.txt"}
	line, err := json.Marshal(map[string]interface{}{"type": "assistant", "message": map[string]interface{}{"id": "paging-assistant",
		"content": []map[string]interface{}{{"type": "tool_use", "id": toolUseID, "name": "Read", "input": input}}}})
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "transcript.jsonl")
	if err := os.WriteFile(path, append(line, '\n'), 0600); err != nil {
		t.Fatal(err)
	}
	rig.post("PreToolUse", map[string]interface{}{"prompt_id": promptID, "tool_name": "Read", "tool_use_id": toolUseID,
		"transcript_path": path, "tool_input": input})
	drain := func() {
		rig.bs.SessionEvents.Dispatch(rigSession, "test:hooks-drained", func() error { return nil })
		rig.bs.MessageQueue.Dispatch(rigSession, "test:messages-drained", func() error { return nil })
	}
	drain()
	calls := rig.tg.Calls()
	if len(calls) != 1 || calls[0].Method != "sendRichMessage" || !strings.Contains(pagingPayload(t, calls[0], true, 600), "paging-probe.txt") {
		t.Fatalf("tool notification was not delivered: %v", rig.tg.Methods())
	}
	const toolMessageID = pagingRecorderIDBase + 1
	result := strings.Repeat("甲乙丙", 500)
	pagingConfig(t, `{"richMaxRunes":650,"toolNotifyEnabled":true,"toolNotifyList":["Read"]}`)
	rig.post("PostToolUse", map[string]interface{}{"prompt_id": promptID, "tool_name": "Read", "tool_use_id": toolUseID,
		"transcript_path": path, "tool_response": result})
	drain()
	calls = rig.tg.Calls()
	entry, ok := rig.bs.Pages.Get(1, toolMessageID)
	if len(calls) != 2 || calls[1].Method != "editMessageText" || fmt.Sprint(calls[1].Params["message_id"]) != fmt.Sprint(toolMessageID) ||
		!ok || len(entry.Chunks) < 2 || len(entry.Chunks) > 16 {
		t.Fatalf("tool result did not replace the original acknowledged message: %v", rig.tg.Methods())
	}
	combined := strings.Join(entry.Chunks, "")
	for _, part := range []string{"paging-probe.txt", "✅ Result:"} {
		if strings.Count(combined, part) != 1 {
			t.Fatalf("tool chunks lost or duplicated %q", part)
		}
	}
	kept := strings.Map(func(r rune) rune {
		if strings.ContainsRune("甲乙丙", r) {
			return r
		}
		return -1
	}, combined)
	if kept != result {
		t.Fatal("paged tool result changed")
	}
	pagingPayload(t, calls[1], true, 650)
	pagingClick(t, rig.bs, calls[1], toolMessageID, 2)
	callback := rig.tg.Calls()[len(calls):]
	if len(callback) != 2 || callback[0].Method != "editMessageText" || callback[1].Method != "answerCallbackQuery" ||
		fmt.Sprint(callback[0].Params["message_id"]) != fmt.Sprint(toolMessageID) || !strings.Contains(pagingPayload(t, callback[0], true, 650), "Read (2/") {
		t.Fatal("tool second page did not use the original message ID and title")
	}

	pagingConfig(t, `{"richMaxRunes":0}`)
	largeBody := strings.Repeat("甲乙丙", 10100)
	meta := stores.StreamMeta{MessageID: "paging-stream", TmuxTarget: target, ChatID: 1, Project: "probe"}
	rig.bs.Streams.AppendDelta(rigSession, meta, 0, largeBody, true)
	start := len(rig.tg.Calls())
	if !flushSession(rig.bs, rigSession, true, false, flushSync) {
		t.Fatal("stream did not flush")
	}
	gotCalls := rig.tg.Calls()[start:]
	if len(gotCalls) != 3 {
		t.Fatalf("stream delivered %d requests, want 3", len(gotCalls))
	}
	entryStream := rig.bs.Streams.Session(rigSession).Msgs[meta.MessageID]
	const firstStreamID = toolMessageID + 1 + 1 + 1 // Result edit, page edit, first stream send.
	wantStreamIDs := []int{firstStreamID, firstStreamID + 1, firstStreamID + 2}
	var sentIDs []int
	for _, page := range entryStream.SentPages {
		sentIDs = append(sentIDs, page.MessageID)
	}
	if !reflect.DeepEqual(sentIDs, wantStreamIDs) {
		t.Fatalf("stream acknowledgements = %v, want %v", sentIDs, wantStreamIDs)
	}
	var delivered strings.Builder
	for i, call := range gotCalls {
		out := pagingPayload(t, call, true, 30000)
		if !strings.Contains(out, "📂 probe") || strings.Contains(out, "🖥") {
			t.Fatalf("stream chunk %d lost its project or kept the oversized command", i+1)
		}
		if call.Method != "sendRichMessage" || !strings.Contains(out, target) || !strings.Contains(out, fmt.Sprintf("(%d/3)", i+1)) {
			t.Fatalf("stream chunk %d has incorrect route, order or method", i+1)
		}
		delivered.WriteString(strings.Map(func(r rune) rune {
			if strings.ContainsRune("甲乙丙", r) {
				return r
			}
			return -1
		}, out))
	}
	if delivered.String() != largeBody {
		t.Fatal("stream payloads changed or reordered the body")
	}
}
