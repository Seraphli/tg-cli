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
	"github.com/Seraphli/tg-cli/cmd/hooks"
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

// Validate the outbound request only. tgfake acknowledges sends without Telegram's rendered blocks.
func validateOutboundHeader(t *testing.T, text, backend, native, marker, usage, wantFailure string) {
	t.Helper()
	cmd := exec.Command("bash", "-ec", `source ../tests/common/context_usage.sh; context_validate "$@"`,
		"validator", backend, native, marker, "", usage)
	cmd.Env = append(os.Environ(), "E2E_CONTEXT_EVIDENCE="+t.TempDir())
	cmd.Stdin = strings.NewReader(text)
	out, err := cmd.CombinedOutput()
	if (err != nil) != (wantFailure != "") || !strings.Contains(string(out), wantFailure) {
		t.Fatalf("shared header validator: %v, expected failure %q: %s", err, wantFailure, out)
	}
}

func TestCodexRuntimeSwitch(t *testing.T) {
	target := incidentPane(t, 20)
	rig := newHookRigAt(t, "codex", target)
	home := t.TempDir()
	t.Setenv("CODEX_HOME", t.TempDir())
	sessions := filepath.Join(home, "sessions", "2026", "12", "23")
	if err := os.MkdirAll(sessions, 0700); err != nil {
		t.Fatal(err)
	}
	catalog := `{"models":[{"slug":"gpt-6.3-astra","display_name":"GPT-6.3-Astra"}]}`
	if err := os.WriteFile(filepath.Join(home, "models_cache.json"), []byte(catalog), 0600); err != nil {
		t.Fatal(err)
	}
	file, err := os.CreateTemp(sessions, "rollout-*.jsonl")
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	rig.bs.SessionState.Add(rigSession, target, "/work", file.Name())
	rig.bs.SessionState.SetBackend(rigSession, "codex")
	p := helpers.HookPayload{SessionID: rigSession, TmuxTarget: target, Backend: "codex"}
	check := func(t *testing.T, records, summary, context, model, permission string) {
		t.Helper()
		if _, err := fmt.Fprintln(file, records); err != nil {
			t.Fatal(err)
		}
		nd := hooks.EventNotification(rig.bs, &p, "Stop", "/work", "", "Review complete.")
		if id, err := deliverEventNotification(rig.bs, 1, rigSession, nd, 0); err != nil || id == 0 {
			t.Fatalf("Stop delivery: id=%d err=%v", id, err)
		}
		calls := rig.tg.Calls()
		stop := notificationRequest(t, calls[len(calls)-1], true, 30000)
		card := helpers.FinalizeRichHTMLWithID(notify.BuildPermissionText(notify.PermissionData{
			CWD: "/work", TmuxTarget: p.TmuxTarget, ToolName: "Bash", Runtime: nd.Runtime,
		}), 42)
		checkHeader := func(text, prefix, content string) {
			t.Helper()
			header, body, ok := strings.Cut(text, "</details>")
			if !ok || !strings.Contains(header, "<summary>📋 "+prefix+summary+"</summary>") ||
				!strings.Contains(header, "🤖 Model: "+model+"<br>🔒 Permission Mode: "+permission+"<br>") ||
				strings.Contains(header, "📊 Context:") != (prefix != "") || strings.Contains(body, "🔒") ||
				!strings.Contains(body, content) {
				t.Fatalf("expected %s, permission %s, got %s", model, permission, text)
			}
		}
		checkHeader(stop, context, "Review complete.")
		checkHeader(card, "", "🔧 Tool: Bash")
		validateOutboundHeader(t, stop, "codex", file.Name(), "Review complete.", strings.TrimSpace(strings.TrimPrefix(context, "C:")), "")
	}
	const settings = `{"type":"event_msg","payload":{"type":"thread_settings_applied","thread_settings":{"model":"gpt-6.2-sol","reasoning_effort":"xhigh","service_tier":"priority","approval_policy":"never"}}}`
	const turn = `{"type":"turn_context","payload":{"model":"gpt-6.2-sol","effort":"xhigh","approval_policy":"never","sandbox_policy":{"type":"workspace-write"}}}`
	const start = `{"type":"event_msg","payload":{"type":"task_started"}}`
	const reroute = `{"type":"event_msg","payload":{"type":"model_reroute","to_model":"gpt-6"}}`
	const title = "gpt-6.2-sol xH ⚡️"
	const expanded = "gpt-6.2-sol · Effort: xhigh · Tier: priority"
	t.Run("priority_after_reroute", func(t *testing.T) {
		check(t, strings.Join([]string{settings, turn, reroute, start, turn}, "\n"), title, "", expanded, "never · Sandbox: workspace-write")
	})
	t.Run("new_task_without_context", func(t *testing.T) {
		check(t, strings.Join([]string{settings, turn, start}, "\n"), title, "", expanded, "never")
	})
	check(t, `{"type":"event_msg","payload":{"type":"thread_settings_applied","thread_settings":{"model":"gpt-6.3-astra","service_tier":"priority"}}}
{"type":"turn_context","payload":{"model":"gpt-6.3-astra","effort":"xhigh","approval_policy":"never","sandbox_policy":{"type":"workspace-write"}}}
{"type":"event_msg","payload":{"type":"token_count","info":{"model_context_window":1048576,"last_token_usage":{"total_tokens":469800}}}}`,
		"GPT-6.3-Astra xH ⚡️", "C:44% (469.8k/1.0M) ", "GPT-6.3-Astra · Effort: xhigh · Tier: priority", "never · Sandbox: workspace-write")
	check(t, `{"type":"event_msg","payload":{"type":"thread_settings_applied","thread_settings":{"model":"gpt-6","reasoning_effort":"high","service_tier":"default","approval_policy":"on-request","permission_profile":{"type":"managed"}}}}`,
		"gpt-6 H", "", "gpt-6 · Effort: high · Tier: default", "on-request")
	check(t, `{"type":"turn_context","payload":{"model":"gpt-6","effort":"medium","approval_policy":"on-request","sandbox_policy":{"type":"read-only"}}}`,
		"gpt-6 M", "", "gpt-6 · Effort: medium · Tier: default", "on-request · Sandbox: read-only")
}

func TestResumeHeaderOnly(t *testing.T) {
	target := incidentPane(t, 20)
	useCCSnapshotDir(t)
	writeCCStatusModel(t, "claude-sonnet-5", "Sonnet 5")
	command := helpers.GetPaneCLICommand(target)
	path := filepath.Join(t.TempDir(), "history.jsonl")
	if err := os.WriteFile(path, []byte(`{"type":"assistant","message":{"content":[{"type":"text","text":"Prior answer from history."}]}}`+"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	for _, format := range []string{"rich", "raw", "legacy"} {
		t.Run(format, func(t *testing.T) {
			rig := newHookRigAt(t, "cc", target)
			pagingConfig(t, `{}`)
			want := []string{"sendRichMessage"}
			switch format {
			case "raw":
				pagingConfig(t, `{"notifyFormat":"raw"}`)
				want = []string{"sendMessage"}
			case "legacy":
				rig.tg.On("sendRichMessage", func(map[string]any) tgfake.Reply { return tgfake.Reply{Err: notificationRichRejected} })
				want = append(want, "sendMessage")
			}
			payload := map[string]any{"source": "resume", "transcript_path": path, "model": "claude-opus-4-6", "permission_mode": "bypassPermissions"}
			rig.post("SessionStart", payload)
			drainNotificationQueues(rig)
			if got := rig.tg.Methods(); !reflect.DeepEqual(got, want) {
				t.Fatalf("resume delivery %v, want %v", got, want)
			}
			text := notificationRequest(t, rig.tg.Calls()[len(want)-1], format == "rich", 4096)
			if !strings.HasPrefix(text, "🟢 Session Started") || !strings.Contains(text, "📟 "+target) ||
				!strings.Contains(text, "🤖 Model: claude-opus-4-6") || !strings.Contains(text, "🔒 Permission Mode: bypass") ||
				command == "" || !strings.Contains(text, "🖥 "+command) || strings.Contains(text, "Prior answer from history.") {
				t.Fatalf("missing startup fields or prior prose leaked: %s", text)
			}
			if format == "rich" {
				hook, err := json.Marshal(payload)
				if err != nil {
					t.Fatal(err)
				}
				validateOutboundHeader(t, text, "startup", string(hook), "", "", "")
				stale := strings.Replace(text, "📋 claude-opus-4-6", "📋 Session", 1)
				validateOutboundHeader(t, stale, "startup", string(hook), "", "", "summary mismatch")
				if !strings.Contains(text, "<summary>📋 claude-opus-4-6</summary>") || !strings.HasSuffix(text, "</details>") {
					t.Fatalf("expected header-only rich resume: %s", text)
				}
			} else if !strings.HasSuffix(text, "🖥 "+command) || strings.Contains(text, "\n\n") {
				t.Fatalf("unexpected resume body: %s", text)
			}
			payload["source"] = "compact"
			rig.post("SessionStart", payload)
			drainNotificationQueues(rig)
			if got := rig.tg.Methods(); !reflect.DeepEqual(got, want) {
				t.Fatalf("compact added a startup notification: %v", got)
			}
		})
	}
}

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

func switchToolRuntime(t *testing.T, rig *hookRig, model string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "rollout.jsonl")
	if err := os.WriteFile(path, []byte(fmt.Sprintf(`{"type":"turn_context","payload":{"model":%q,"effort":"high"}}`, model)), 0600); err != nil {
		t.Fatal(err)
	}
	rig.bs.SessionState.Add(rigSession, "%900", "/work", path)
	rig.bs.SessionState.SetBackend(rigSession, "codex")
}

func TestToolRuntimePageSwitch(t *testing.T) {
	rig := newHookRig(t, "codex")
	rig.bs.ReactionTracker = stores.NewReactionTrackerStore()
	pagingConfig(t, `{"notifyFormat":"raw","paginationMaxRunes":600,"richMaxRunes":6200,"toolNotifyEnabled":true,"toolNotifyList":["Bash"]}`)
	switchToolRuntime(t, rig, "gpt-6")
	args := strings.Repeat("a", 1600)
	rig.post("PreToolUse", map[string]any{"tool_name": "Bash", "tool_use_id": "check", "tool_input": map[string]string{"command": args}})
	drainNotificationQueues(rig)
	const id = pagingRecorderIDBase + 1
	entry, ok := rig.bs.Pages.Get(1, id)
	if !ok || !entry.RawMode || len(entry.Chunks) < 2 {
		t.Fatal("no paged raw tool message")
	}
	switchToolRuntime(t, rig, "gpt-6.2-sol")
	const original = "🤖 Model: gpt-6 · Effort: high"
	text, _, _, _, err := handlers.PreviewPage(entry, 2, false)
	if err != nil || !strings.Contains(text, original) || !strings.HasSuffix(text, entry.Chunks[1]) {
		t.Fatalf("raw second page: %s, %v", text, err)
	}
	msg := telegram.MessageAt(1, id)
	if err := handlers.EditPage(rig.bs, msg, entry, 2); err != nil {
		t.Fatal(err)
	}
	result := strings.Repeat("7", 16000)
	rig.post("PostToolUse", map[string]any{"tool_name": "Bash", "tool_use_id": "check", "tool_response": result})
	drainNotificationQueues(rig)
	entry, ok = rig.bs.Pages.Get(1, id)
	calls := rig.tg.Calls()
	edit := calls[len(calls)-1]
	if !ok || entry.CurrentPage != 1 || !entry.Rich || len(entry.Chunks) < 3 || edit.Method != "editMessageText" ||
		!strings.Contains(notificationRequest(t, edit, true, 6200), original) || !strings.Contains(entry.Source.Raw, args) || !strings.Contains(entry.Source.Raw, result) {
		t.Fatal("raw tool result lost the original model, command or output")
	}
	next := *entry
	next.CurrentPage = 2
	start := entry.Source.Ends[0]
	text, _, err = helpers.LegacyNotificationPageView(&next)
	if err != nil || !strings.Contains(text, original) || next.Source.Raw != entry.Source.Raw || len(next.Chunks) <= len(entry.Chunks) ||
		next.CurrentPage < 2 || next.Source.Ends[next.CurrentPage-2] > start || next.Source.Ends[next.CurrentPage-1] <= start ||
		!strings.Contains(strings.Join(next.Chunks, ""), args) || strings.Count(strings.Join(next.Chunks, ""), "7") != len(result) {
		t.Fatalf("legacy reflow lost selected range at byte %d or changed the header or output: %v", start, err)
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
