package handlers

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Seraphli/tg-cli/cmd/helpers"
	"github.com/Seraphli/tg-cli/cmd/stores"
	"github.com/Seraphli/tg-cli/cmd/types"
	"github.com/Seraphli/tg-cli/internal/config"
	"github.com/Seraphli/tg-cli/internal/injector"
	"github.com/Seraphli/tg-cli/internal/tgfake"
	tele "gopkg.in/telebot.v3"
)

func scriptCommandFlood(s *tgfake.Server, beforeFlood func()) <-chan time.Time {
	requestTimes := make(chan time.Time, 2)
	s.On("sendMessage", func(_ map[string]interface{}) tgfake.Reply {
		switch s.Count("sendMessage") {
		case 1:
			requestTimes <- time.Now()
			if beforeFlood != nil {
				beforeFlood()
			}
			return tgfake.Reply{RetryAfter: 1}
		case 2:
			requestTimes <- time.Now()
		}
		return tgfake.Reply{Result: map[string]int{"message_id": 9001}}
	})
	return requestTimes
}

func assertCommandFloodReplies(t *testing.T, s *tgfake.Server, requestTimes <-chan time.Time, msg *tele.Message, wantText string) {
	t.Helper()
	var sends []tgfake.Call
	for _, call := range s.Calls() {
		if call.Method == "sendMessage" {
			sends = append(sends, call)
		}
	}
	if len(sends) != 2 {
		t.Fatalf("got %d sendMessage requests, want 2", len(sends))
	}
	first, second := <-requestTimes, <-requestTimes
	if delay := second.Sub(first); delay < time.Second {
		t.Errorf("reply retried after %v, want at least 1s", delay)
	}
	for i, send := range sends {
		if callText(send) != wantText || send.Params["chat_id"] != strconv.FormatInt(msg.Chat.ID, 10) ||
			send.Params["reply_to_message_id"] != strconv.Itoa(msg.ID) {
			t.Errorf("sendMessage request %d = %v, want %q replying to message %d in chat %d",
				i+1, send.Params, wantText, msg.ID, msg.Chat.ID)
		}
	}
}

func TestBindConfirmationFloodRetry(t *testing.T) {
	t.Setenv("TMUX_TMPDIR", t.TempDir())
	const server = "command-reply"
	if out, err := exec.Command("tmux", "-L", server, "-f", "/dev/null", "new-session", "-d", "sleep 60").CombinedOutput(); err != nil {
		t.Fatalf("start bind test tmux: %v: %s", err, out)
	}
	t.Cleanup(func() { _ = exec.Command("tmux", "-L", server, "kill-server").Run() })
	previous := injector.ServerName
	injector.ServerName = server
	t.Cleanup(func() { injector.ServerName = previous })

	for _, tc := range []struct {
		name    string
		command string
		replyTo *tele.Message
	}{
		{name: "by name", command: "/bot_bind alpha"},
		{name: "reply to notification", command: "/bot_bind", replyTo: &tele.Message{ID: 625, Chat: forumChat, Text: "📟 main:1.0"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, bot, _ := forumBindEnv(t)
			msg := &tele.Message{
				ID: 700, Chat: forumChat, Sender: &tele.User{ID: 1},
				ThreadID: 77, TopicMessage: true, Text: tc.command, ReplyTo: tc.replyTo,
			}
			want := config.NameRoute{ChatID: msg.Chat.ID, TopicID: msg.ThreadID, Title: msg.Chat.Title}
			updated := want
			updated.Title = "Saved after command"
			requestTimes := scriptCommandFlood(s, func() {
				err := config.UpdateRoutes(func(routes *config.Routes) bool {
					if got := routes.NameRouteMap["alpha"]; got != want {
						t.Errorf("route before confirmation = %+v, want %+v", got, want)
						return false
					}
					routes.NameRouteMap["alpha"] = updated
					return true
				})
				if err != nil {
					t.Errorf("update route before reply retry: %v", err)
				}
			})

			bot.ProcessUpdate(tele.Update{Message: msg})

			assertCommandFloodReplies(t, s, requestTimes, msg,
				fmt.Sprintf("✅ Bound to this chat.\n🏷 alpha → %d, topic=%d", msg.Chat.ID, msg.ThreadID))
			wantRoute(t, "alpha", updated)
		})
	}
}

func TestAGYInterruptConfirmationFloodRetry(t *testing.T) {
	dir := t.TempDir()
	socket := filepath.Join(dir, "tmux.sock")
	keysPath := filepath.Join(dir, "keys")
	cat, err := exec.LookPath("cat")
	if err != nil {
		t.Fatal(err)
	}
	// Give the key recorder the foreground command name expected by ReadAGYView.
	recorder := filepath.Join(dir, "agy")
	if err := os.Symlink(cat, recorder); err != nil {
		t.Fatal(err)
	}
	const captureKeys = `stty raw -echo &&
		printf '⣷  Generating...\r\n────────────\r\n>\r\n────────────\r\nesc to cancel\r\n' &&
		exec "$1" > "$2"`
	out, err := exec.Command("tmux", "-u", "-S", socket, "-f", "/dev/null", "new-session", "-d",
		"-P", "-F", "#{pane_id}", "sh", "-c", captureKeys, "record-keys", recorder, keysPath).CombinedOutput()
	if err != nil {
		t.Fatalf("start interrupt test tmux: %v: %s", err, out)
	}
	t.Cleanup(func() { _ = exec.Command("tmux", "-S", socket, "kill-server").Run() })
	target := injector.TmuxTarget{PaneID: strings.TrimSpace(string(out)), Socket: socket}
	deadline := time.Now().Add(5 * time.Second)
	for {
		view, err := helpers.ReadAGYView(target)
		if err == nil && view.State == helpers.AGYWorking {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("pane never reached AGYWorking: view=%+v err=%v", view, err)
		}
		time.Sleep(20 * time.Millisecond)
	}

	s := tgfake.New(t)
	bot := s.Bot(t)
	bs := &types.BotState{
		Bot: bot, SessionState: stores.NewSessionStateStore(t.TempDir()),
		PendingWait: stores.NewPendingWaitStore(),
	}
	if err := bs.SessionState.RegisterAGY("1dbb224a-cd21-40c5-8262-942840246729", injector.FormatTarget(target), dir, ""); err != nil {
		t.Fatal(err)
	}
	msg := &tele.Message{ID: 701, Chat: forumChat, Text: "/t", ThreadID: 77, TopicMessage: true}
	ctx := bot.NewContext(tele.Update{Message: msg})
	requestTimes := scriptCommandFlood(s, nil)

	if err := handleInterruptCommand(bs, ctx, target); err != nil {
		t.Fatalf("interrupt command: %v", err)
	}

	assertCommandFloodReplies(t, s, requestTimes, msg, "⏹ Escape sent")
	deadline = time.Now().Add(time.Second)
	for {
		keys, err := os.ReadFile(keysPath)
		if err != nil {
			t.Fatal(err)
		}
		if len(keys) > 0 || time.Now().After(deadline) {
			if string(keys) != "\x1b" {
				t.Errorf("recorded keys = %q, want exactly one Escape byte", keys)
			}
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func TestCommandReplyDoesNotRetryBadRequest(t *testing.T) {
	s := tgfake.New(t)
	s.On("sendMessage", func(_ map[string]interface{}) tgfake.Reply {
		return tgfake.Reply{Err: "Bad Request: reply message not found"}
	})
	bot := s.Bot(t)
	ctx := bot.NewContext(tele.Update{Message: &tele.Message{ID: 702, Chat: forumChat}})

	err := replyCommandResult(ctx, "confirmation")

	var apiErr *tele.Error
	if !errors.As(err, &apiErr) || apiErr.Code != 400 {
		t.Errorf("reply error = %v, want HTTP 400", err)
	}
	if count := s.Count("sendMessage"); count != 1 {
		t.Errorf("sendMessage count = %d, want 1", count)
	}
}

func commandPermissionPane(t *testing.T, screen string) (injector.TmuxTarget, string, func(string)) {
	t.Helper()
	dir := t.TempDir()
	socket, keysPath := filepath.Join(dir, "tmux.sock"), filepath.Join(dir, "keys")
	cat, err := exec.LookPath("cat")
	if err != nil {
		t.Fatal(err)
	}
	recorder, screenPath := filepath.Join(dir, "agy"), filepath.Join(dir, "screen.txt")
	if err := os.Symlink(cat, recorder); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(screenPath, []byte(strings.ReplaceAll(screen, "\n", "\r\n")), 0600); err != nil {
		t.Fatal(err)
	}
	const captureKeys = `stty raw -echo && "$1" "$2" && exec "$1" > "$3"`
	out, err := exec.Command("tmux", "-u", "-S", socket, "-f", "/dev/null", "new-session", "-d", "-x", "140", "-y", "40",
		"-P", "-F", "#{pane_id}", "sh", "-c", captureKeys, "record-keys", recorder, screenPath, keysPath).CombinedOutput()
	if err != nil {
		t.Fatalf("start permission test pane: %v: %s", err, out)
	}
	t.Cleanup(func() { _ = exec.Command("tmux", "-S", socket, "kill-server").Run() })
	target := injector.TmuxTarget{PaneID: strings.TrimSpace(string(out)), Socket: socket}
	deadline := time.Now().Add(3 * time.Second)
	for helpers.GetPaneCommand(injector.FormatTarget(target)) != "agy" {
		if time.Now().After(deadline) {
			t.Fatal("permission key recorder did not start")
		}
		time.Sleep(10 * time.Millisecond)
	}
	paint := func(screen string) {
		t.Helper()
		out, err := injector.TmuxCmd(target, "display-message", "-p", "-t", target.PaneID, "#{pane_tty}").Output()
		if err != nil {
			t.Fatal(err)
		}
		terminal, err := os.OpenFile(strings.TrimSpace(string(out)), os.O_WRONLY, 0)
		if err != nil {
			t.Fatal(err)
		}
		_, writeErr := terminal.WriteString("\x1b[2J\x1b[H" + strings.ReplaceAll(screen, "\n", "\r\n"))
		closeErr := terminal.Close()
		if writeErr != nil || closeErr != nil {
			t.Fatalf("paint isolated pane: write=%v close=%v", writeErr, closeErr)
		}
	}
	return target, keysPath, paint
}

func TestPermCommandFloodRetriesOnlyReply(t *testing.T) {
	rule := strings.Repeat("─", 60)
	defaultScreen := rule + "\n>\n" + rule + "\n? for shortcuts    Test Model\n"
	planScreen := rule + "\n> Plan mode: research & plan only (shift+tab to cycle)\n" + rule + "\n? for shortcuts    plan · Test Model\n"
	approvalScreen := "Command\n" + rule + "\nRequesting permission for:\n  touch /tmp/approval.marker\n" +
		"🔓 Allow sandbox bypass for command execution?\n> 1. Yes, run command\n  2. Yes, and always allow in this conversation\n" +
		"  3. Yes, and always allow\n  4. No, cancel\n  ↑/↓ Navigate · tab Amend\nesc to cancel\n"
	for _, tc := range []struct {
		name, command, screen, afterFlood, want string
	}{
		{"status", "/bot_perm_status", defaultScreen, planScreen, "🔐 Current mode: default"},
		{"status unavailable", "/bot_perm_status", approvalScreen, defaultScreen, "❌ Detect mode failed: Antigravity mode is unavailable while its input box is closed"},
		{"switch success", "/bot_perm_plan", planScreen, defaultScreen, "🔐 Switched to plan mode"},
		{"switch blocked by approval", "/bot_perm_plan", approvalScreen, planScreen, "❌ Switch failed: wait for an empty Antigravity input box and resolve any open approval before switching"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			target, keysPath, paint := commandPermissionPane(t, tc.screen)
			s := tgfake.New(t)
			bot := s.Bot(t)
			msg := &tele.Message{ID: 703, Chat: forumChat, Text: tc.command, ThreadID: 77, TopicMessage: true}
			ctx := bot.NewContext(tele.Update{Message: msg})
			// Change the pane after the action: repeating detection/switching would
			// change the response or emit BTab instead of retrying the original reply.
			requestTimes := scriptCommandFlood(s, func() { paint(tc.afterFlood) })
			if err := handlePermCommand(ctx, target); err != nil {
				t.Fatalf("permission reply: %v", err)
			}
			assertCommandFloodReplies(t, s, requestTimes, msg, tc.want)
			keys, err := os.ReadFile(keysPath)
			if err != nil {
				t.Fatal(err)
			}
			if len(keys) != 0 {
				t.Fatalf("reply retry emitted extra keys: %q", keys)
			}
		})
	}
}

func TestPermCommandDoesNotRetryBadRequest(t *testing.T) {
	rule := strings.Repeat("─", 60)
	target, _, _ := commandPermissionPane(t, rule+"\n>\n"+rule+"\n? for shortcuts    Test Model\n")
	s := tgfake.New(t)
	s.On("sendMessage", func(_ map[string]interface{}) tgfake.Reply {
		return tgfake.Reply{Err: "Bad Request: reply message not found"}
	})
	bot := s.Bot(t)
	ctx := bot.NewContext(tele.Update{Message: &tele.Message{ID: 704, Chat: forumChat, Text: "/bot_perm_status"}})
	err := handlePermCommand(ctx, target)
	var apiErr *tele.Error
	if !errors.As(err, &apiErr) || apiErr.Code != 400 || s.Count("sendMessage") != 1 {
		t.Fatalf("permission bad request: err=%v sends=%d", err, s.Count("sendMessage"))
	}
}
