package helpers

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Seraphli/tg-cli/cmd/stores"
	"github.com/Seraphli/tg-cli/internal/injector"
	"github.com/Seraphli/tg-cli/internal/tgfake"
	tele "gopkg.in/telebot.v3"
)

// This is the four-option command dialog captured by TC7_COMMANDS. It has no
// "2. No" option, so the input parser correctly leaves it as AGYUnknown.
const agyFourOptionApproval = `Command
────────────────────────────────────────────────────────────

Requesting permission for:
   touch /tmp/approval.marker

🔓 Allow sandbox bypass for command execution?
⚠️ Confirm the command is safe to run outside of the sandbox with full network and disk access.

> 1. Yes, run command
  2. Yes, and always allow in this conversation for commands that start with 'touch'
  3. Yes, and always allow for commands that start with 'touch' (Persist to settings.json)
  4. No, cancel

  ↑/↓ Navigate · tab Amend · ctrl+g edit/expand command
esc to cancel    DeepSeek Flash
`

const agyTwoOptionApproval = `File access
────────────────────────────────────────────────────────────

Read: /work/example.txt

Allow access to this file?
> 1. Yes, allow access
  2. No, deny access

  ↑/↓ Navigate
esc to cancel    Test Model
`

func newAGYInputTest(t *testing.T, screen string, state AGYInputState) (SafeInjectTextParams, *tgfake.Server, string, string) {
	t.Helper()
	dir := t.TempDir()
	socket, keys := filepath.Join(dir, "tmux.sock"), filepath.Join(dir, "keys")
	cat, err := exec.LookPath("cat")
	if err != nil {
		t.Fatal(err)
	}
	recorder, screenPath := filepath.Join(dir, "agy"), filepath.Join(dir, "screen.txt")
	if err := os.Symlink(cat, recorder); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(screenPath, []byte(screen), 0600); err != nil {
		t.Fatal(err)
	}
	const recordKeys = `stty raw -echo && "$1" "$2" && exec "$1" > "$3"`
	out, err := exec.Command("tmux", "-u", "-S", socket, "-f", "/dev/null", "new-session", "-d",
		"-x", "140", "-y", "45", "-P", "-F", "#{pane_id}",
		"sh", "-c", recordKeys, "record-keys", recorder, screenPath, keys).CombinedOutput()
	if err != nil {
		t.Fatalf("start isolated input pane: %v: %s", err, out)
	}
	t.Cleanup(func() { _ = exec.Command("tmux", "-S", socket, "kill-server").Run() })
	target := injector.TmuxTarget{PaneID: strings.TrimSpace(string(out)), Socket: socket}
	tmux := injector.FormatTarget(target)
	deadline := time.Now().Add(3 * time.Second)
	for {
		view, err := ReadAGYView(target)
		if err == nil && GetPaneCommand(tmux) == "agy" && view.State == state {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("pane state = %+v, err=%v; want %v", view, err, state)
		}
		time.Sleep(10 * time.Millisecond)
	}
	const chatID, topicID = 42, 17
	server := tgfake.New(t)
	messageReply := func(map[string]interface{}) tgfake.Reply {
		return tgfake.Reply{Result: map[string]interface{}{
			"message_id":        9001,
			"chat":              map[string]interface{}{"id": chatID},
			"message_thread_id": topicID,
		}}
	}
	server.On("sendRichMessage", messageReply)
	server.On("editMessageText", messageReply)
	p := SafeInjectTextParams{
		Bot:             server.Bot(t),
		SessionState:    stores.NewSessionStateStore(t.TempDir()),
		PendingWait:     stores.NewPendingWaitStore(),
		InjectQueue:     stores.NewInjectQueueStore(t.TempDir()),
		InjectConfirm:   stores.NewInjectConfirmStore(),
		StopCooldown:    stores.NewStopCooldownStore(),
		ReactionTracker: stores.NewReactionTrackerStore(),
		HookRunning:     stores.NewHookRunningStateStore(),
		ResolveChat:     func(string) (*tele.Chat, string, int) { return &tele.Chat{ID: chatID}, fmt.Sprint(chatID), topicID },
		FormatPaneID:    func(string) string { return target.PaneID },
	}
	p.SessionState.Add("native-session", tmux, dir, "")
	p.SessionState.SetBackend("native-session", "agy")
	return p, server, tmux, keys
}

func assertNoAGYInput(t *testing.T, keysPath string) {
	t.Helper()
	keys, err := os.ReadFile(keysPath)
	if err != nil {
		t.Fatal(err)
	}
	if len(keys) != 0 {
		t.Fatalf("waiting dialog received input bytes: %q", keys)
	}
}

func assertAGYInput(t *testing.T, keysPath, want string) {
	t.Helper()
	// Allow PasteLocked's one-second delay and the subsequent tmux checks.
	deadline := time.Now().Add(3 * time.Second)
	for {
		keys, err := os.ReadFile(keysPath)
		if err != nil {
			t.Fatal(err)
		}
		if string(keys) == want {
			t.Logf("native input bytes: %q (% x)", keys, keys)
			return
		}
		if len(keys) >= len(want) || time.Now().After(deadline) {
			t.Fatalf("native input bytes = %q (% x), want %q", keys, keys, want)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestAGYNativeManualKeys(t *testing.T) {
	for _, dialog := range []struct {
		name, screen string
		state        AGYInputState
	}{
		{"four_option", agyFourOptionApproval, AGYUnknown},
		{"two_option", agyTwoOptionApproval, AGYPermission},
	} {
		for _, pending := range []bool{false, true} {
			for _, key := range []string{"1", "4", "x", "中", "-", " "} {
				t.Run(fmt.Sprintf("%s/pending=%v/key=%q", dialog.name, pending, key), func(t *testing.T) {
					p, server, target, keys := newAGYInputTest(t, dialog.screen, dialog.state)
					busy := stores.BusyIdle
					if pending {
						p.PendingWait.Register(&stores.PendingWaitEntry{
							UUID: "native-approval", SessionID: "native-session", TmuxTarget: target, ToolName: "Bash", ToolUseID: "native-tool",
						})
						busy = stores.BusyApproval
					}
					p.HookRunning.SetBusyState(target, busy, "")
					p.InjectQueue.Enqueue(target, stores.InjectItem{Text: "the queued model prompt"})
					p.ReactionTracker.RecordPending(p.Bot, target, 42, 91)
					p.ReactionTracker.RecordPending(p.Bot, target, 42, 92)
					queued := false
					p.Requeued = &queued
					result := safeInjectPhase1(p, target, key)
					if result.err != nil || result.ch != nil || result.confirmType != "agy_manual" {
						t.Fatalf("manual input: err=%v, confirmation=%q, channel=%v", result.err, result.confirmType, result.ch)
					}
					if err := safeInjectPhase2(p, target, result); err != nil {
						t.Fatal(err)
					}
					if queued {
						t.Fatal("manual key was queued as a model prompt")
					}
					assertAGYInput(t, keys, key)
					if items := p.InjectQueue.Flush(target); len(items) != 1 || items[0].Text != "the queued model prompt" {
						t.Fatalf("manual input changed the model queue: %+v", items)
					}
					if state, _ := p.HookRunning.GetBusyState(target); state != busy {
						t.Fatalf("manual input changed busy state: %v", state)
					}
					if pending {
						snapshot, ok := p.PendingWait.GetSnapshot("native-approval")
						if !ok || snapshot.Resolved {
							t.Fatal("manual input resolved the native observer's approval")
						}
					}
					if reactions := p.ReactionTracker.TakeReactions(target); len(reactions) != 2 || server.Count("setMessageReaction") != 2 {
						t.Fatal("manual input cleared other message reactions")
					}
				})
			}
		}
	}
}

func TestAGYUnknownManualText(t *testing.T) {
	for _, submit := range []bool{false, true} {
		t.Run(fmt.Sprintf("submit=%v", submit), func(t *testing.T) {
			p, _, target, keys := newAGYInputTest(t, "Choose an unsupported action\n> 1. Continue\n  2. Cancel\n", AGYUnknown)
			const text = "Enter\na manual reply"
			result := safeInjectPhase1(p, target, text, submit)
			if result.err != nil || result.ch != nil || result.confirmType != "agy_manual" {
				t.Fatalf("unknown native input became a model submission: %+v", result)
			}
			want := text
			if submit {
				want += "\r"
			}
			assertAGYInput(t, keys, want)
			if p.InjectQueue.HasItems(target) {
				t.Fatal("unknown native input was queued")
			}
			if state, _ := p.HookRunning.GetBusyState(target); state != stores.BusyIdle {
				t.Fatalf("manual input started a model turn: %v", state)
			}
		})
	}
}

func TestAGYNativeApprovalQueuesUnknownDialogInput(t *testing.T) {
	for _, media := range []bool{false, true} {
		for _, force := range []bool{false, true} {
			t.Run(fmt.Sprintf("media=%v/force=%v", media, force), func(t *testing.T) {
				p, server, target, keys := newAGYInputTest(t, agyFourOptionApproval, AGYUnknown)
				p.PendingWait.Register(&stores.PendingWaitEntry{
					UUID: "native-approval", SessionID: "native-session", TmuxTarget: target, ToolName: "Bash", ToolUseID: "native-tool",
				})
				queued := false
				p.Requeued, p.Force = &queued, force
				item := stores.InjectItem{Text: "after the native approval"}
				if media {
					item.Text = "1"
					item.Paths = []string{filepath.Join(t.TempDir(), "photo.png")}
					item.Receipt = &stores.ReactionEntry{ChatID: 42, MsgID: 91}
				}
				p.RequeueItems = []stores.InjectItem{item, {Text: "the next queued message"}}
				if err := InjectPaths(p, target, item); err != nil {
					t.Fatalf("pending native approval rejected input instead of queueing: %v", err)
				}
				if !queued {
					t.Fatal("pending approval did not mark input as queued")
				}
				items := p.InjectQueue.Flush(target)
				if len(items) != 2 || items[0].Text != item.Text || !reflect.DeepEqual(items[0].Paths, item.Paths) ||
					!reflect.DeepEqual(items[0].Receipt, item.Receipt) || items[1].Text != "the next queued message" {
					t.Fatalf("queue did not preserve content, receipt and order: %+v", items)
				}
				if server.Count("sendRichMessage") != 1 || server.Count("setMessageReaction") != 0 {
					t.Fatalf("unexpected Telegram calls while queueing: %v", server.Methods())
				}
				assertNoAGYInput(t, keys)
			})
		}
	}
}

func TestAGYInputWithoutApprovalKeepsReadinessGuards(t *testing.T) {
	for _, tc := range []struct {
		name   string
		screen string
		state  AGYInputState
		err    error
	}{
		{"login", "You are currently not signed in.\nSelect login method:\n> Google OAuth\n", AGYLogin, ErrAGYLogin},
		{"trust", "Accessing workspace:\n/work/project\nDo you trust the contents of this project?\n> Yes, I trust this folder\n  No, exit\n↑/↓ Navigate · enter Confirm\n", AGYTrust, ErrAGYNotReady},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p, _, target, keys := newAGYInputTest(t, tc.screen, tc.state)
			if err := SafeInjectText(p, target, "a normal message"); !errors.Is(err, tc.err) {
				t.Fatalf("got %v, want %v", err, tc.err)
			}
			if p.InjectQueue.HasItems(target) {
				t.Fatal("unavailable input without approval was queued")
			}
			assertNoAGYInput(t, keys)
		})
	}
}

func TestAGYWorkingAndDraftStillQueueManualKeys(t *testing.T) {
	for _, tc := range []struct {
		name, screen string
		state        AGYInputState
	}{
		{"working", "⣷  Generating...\n" + agyTestInputBox(">", "esc to cancel    Test Model"), AGYWorking},
		{"draft", agyTestInputBox("> an unsent draft", "Test Model"), AGYDraft},
	} {
		for _, pending := range []bool{false, true} {
			for _, force := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s/pending=%v/force=%v", tc.name, pending, force), func(t *testing.T) {
					p, _, target, keys := newAGYInputTest(t, tc.screen, tc.state)
					if pending {
						p.PendingWait.Register(&stores.PendingWaitEntry{
							UUID: "native-approval", SessionID: "native-session", TmuxTarget: target, ToolName: "Bash", ToolUseID: "native-tool",
						})
					}
					queued := false
					p.Requeued, p.Force = &queued, force
					if err := SafeInjectText(p, target, "1"); err != nil {
						t.Fatal(err)
					}
					items := p.InjectQueue.Flush(target)
					if !queued || len(items) != 1 || items[0].Text != "1" {
						t.Fatalf("current composer input was not preserved in queue: %+v", items)
					}
					assertNoAGYInput(t, keys)
				})
			}
		}
	}
}

func TestAGYBackgroundReadinessAndQueue(t *testing.T) {
	idleFooter := "? for shortcuts    " + agyTestTaskFooter
	box := agyTestBackgroundBox
	for _, tc := range []struct {
		name, screen string
		state        AGYInputState
	}{
		{"empty", box(">", agyTestTaskRow, idleFooter), AGYEmpty},
		{"working", "⣷  Generating...\n" + box(">", agyTestTaskRow, "esc to cancel    "+agyTestTaskFooter), AGYWorking},
		{"draft", box("> an unsent draft", agyTestTaskRow, idleFooter), AGYDraft},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// The fake pane uses a raw tty, where LF alone does not reset the column.
			p, server, target, keys := newAGYInputTest(t, strings.ReplaceAll(tc.screen, "\n", "\r\n"), tc.state)
			if ready := AGYInputReady(target); ready != (tc.state == AGYEmpty) {
				t.Fatalf("AGYInputReady = %t; view state = %v", ready, tc.state)
			}
			if tc.state == AGYEmpty {
				return
			}
			for _, item := range []stores.InjectItem{
				{Text: "1"},
				{Text: "the next model prompt"},
				{Text: "image caption", Paths: []string{filepath.Join(t.TempDir(), "photo.png")}},
			} {
				item.Receipt = &stores.ReactionEntry{ChatID: 42, MsgID: 91}
				queued := false
				p.Requeued = &queued
				p.RequeueItems = []stores.InjectItem{item, {Text: "the next queued message"}}
				if err := InjectPaths(p, target, item); err != nil {
					t.Fatalf("queue %q: %v", item.Text, err)
				}
				if items := p.InjectQueue.Flush(target); !queued || !reflect.DeepEqual(items, p.RequeueItems) {
					t.Fatalf("queue %q did not preserve items, order and receipt: %+v", item.Text, items)
				}
			}
			if server.Count("setMessageReaction") != 0 {
				t.Fatalf("queue updated the receipt: %v", server.Methods())
			}
			assertNoAGYInput(t, keys)
		})
	}
}

func TestAGYUnknownDoesNotReceiveMedia(t *testing.T) {
	p, _, target, keys := newAGYInputTest(t, agyFourOptionApproval, AGYUnknown)
	item := stores.InjectItem{Text: "1", Paths: []string{filepath.Join(t.TempDir(), "photo.png")}}
	if err := InjectPaths(p, target, item); !errors.Is(err, ErrAGYNotReady) {
		t.Fatalf("unknown native UI accepted media: %v", err)
	}
	assertNoAGYInput(t, keys)
}

func TestAGYPermissionWithoutPendingQueuesOrdinaryInput(t *testing.T) {
	for _, media := range []bool{false, true} {
		t.Run(fmt.Sprintf("media=%v", media), func(t *testing.T) {
			p, _, target, keys := newAGYInputTest(t, agyTwoOptionApproval, AGYPermission)
			item := stores.InjectItem{Text: "a normal model prompt"}
			if media {
				item.Text = "1"
				item.Paths = []string{filepath.Join(t.TempDir(), "photo.png")}
			}
			queued := false
			p.Requeued = &queued
			if err := InjectPaths(p, target, item); err != nil {
				t.Fatal(err)
			}
			items := p.InjectQueue.Flush(target)
			if !queued || len(items) != 1 || items[0].Text != item.Text || !reflect.DeepEqual(items[0].Paths, item.Paths) {
				t.Fatalf("native permission did not preserve the model queue: %+v", items)
			}
			assertNoAGYInput(t, keys)
		})
	}
}

func TestAGYManualInputRejectsReplacedProcess(t *testing.T) {
	for _, pending := range []bool{false, true} {
		t.Run(fmt.Sprintf("pending=%v", pending), func(t *testing.T) {
			p, _, tmux, keys := newAGYInputTest(t, agyFourOptionApproval, AGYUnknown)
			target, err := injector.ParseTarget(tmux)
			if err != nil {
				t.Fatal(err)
			}
			cat, err := exec.LookPath("cat")
			if err != nil {
				t.Fatal(err)
			}
			out, err := exec.Command("tmux", "-S", target.Socket, "respawn-pane", "-k", "-t", target.PaneID,
				"sh", "-c", `stty raw -echo && exec "$1" > "$2"`, "record-keys", cat, keys).CombinedOutput()
			if err != nil {
				t.Fatalf("replace isolated pane process: %v: %s", err, out)
			}
			deadline := time.Now().Add(time.Second)
			for GetPaneCommand(tmux) != "cat" {
				if time.Now().After(deadline) {
					t.Fatal("replacement cat did not start")
				}
				time.Sleep(10 * time.Millisecond)
			}
			if pending {
				p.PendingWait.Register(&stores.PendingWaitEntry{
					UUID: "native-approval", SessionID: "native-session", TmuxTarget: tmux, ToolName: "Bash", ToolUseID: "native-tool",
				})
			}
			if err := SafeInjectText(p, tmux, "1"); err == nil || err.Error() != "The Antigravity pane is no longer available." {
				t.Fatalf("stale AGY session did not report the replaced pane: %v", err)
			}
			assertNoAGYInput(t, keys)
		})
	}
}

func TestAGYManualInputRetainsSessionAndInjectLocks(t *testing.T) {
	p, _, tmux, keys := newAGYInputTest(t, agyFourOptionApproval, AGYUnknown)
	target, err := injector.ParseTarget(tmux)
	if err != nil {
		t.Fatal(err)
	}
	var sessionMu sync.Mutex
	sessionMu.Lock()
	p.HookSessionLocks = &sync.Map{}
	p.HookSessionLocks.Store("native-session", &sessionMu)
	var sessionRelease sync.Once
	releaseSession := func() { sessionRelease.Do(sessionMu.Unlock) }
	defer releaseSession()
	injectLocked, injectRelease := make(chan struct{}), make(chan struct{})
	var injectReleaseOnce sync.Once
	releaseInject := func() { injectReleaseOnce.Do(func() { close(injectRelease) }) }
	defer releaseInject()
	go func() {
		_ = injector.WithInjectLock(target, func() error {
			close(injectLocked)
			<-injectRelease
			return nil
		})
	}()
	<-injectLocked
	done := make(chan injectResult, 1)
	go func() { done <- safeInjectPhase1(p, tmux, "1") }()
	for _, lock := range []string{"session", "inject"} {
		select {
		case result := <-done:
			t.Fatalf("manual input bypassed %s lock: %+v", lock, result)
		case <-time.After(100 * time.Millisecond):
		}
		assertNoAGYInput(t, keys)
		releaseSession()
	}
	releaseInject()
	select {
	case result := <-done:
		if result.err != nil || result.ch != nil || result.confirmType != "agy_manual" {
			t.Fatalf("manual input after lock release: %+v", result)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("manual input did not finish after releasing both locks")
	}
	assertAGYInput(t, keys, "1")
}

func TestAGYManualInputRechecksLockedPane(t *testing.T) {
	for _, tc := range []struct {
		name, screen string
		state        AGYInputState
	}{
		{"empty", agyTestInputBox(">", "? for shortcuts    Test Model"), AGYEmpty},
		{"working", "⣷  Generating...\n" + agyTestInputBox(">", "esc to cancel    Test Model"), AGYWorking},
		{"draft", agyTestInputBox("> an unsent draft", "Test Model"), AGYDraft},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p, _, tmux, keys := newAGYInputTest(t, agyFourOptionApproval, AGYUnknown)
			target, err := injector.ParseTarget(tmux)
			if err != nil {
				t.Fatal(err)
			}
			locked, release := make(chan struct{}), make(chan struct{})
			var once sync.Once
			unlock := func() { once.Do(func() { close(release) }) }
			defer unlock()
			go func() {
				_ = injector.WithInjectLock(target, func() error {
					close(locked)
					<-release
					return nil
				})
			}()
			<-locked
			done := make(chan error, 1)
			go func() { done <- injectAGYManual(target, "1", true, p.PendingWait) }()
			select {
			case err := <-done:
				t.Fatalf("manual input bypassed inject lock: %v", err)
			case <-time.After(100 * time.Millisecond):
			}
			tty, err := exec.Command("tmux", "-S", target.Socket, "display-message", "-p", "-t", target.PaneID, "#{pane_tty}").Output()
			if err != nil {
				t.Fatal(err)
			}
			pane, err := os.OpenFile(strings.TrimSpace(string(tty)), os.O_WRONLY, 0)
			if err != nil {
				t.Fatal(err)
			}
			_, err = pane.WriteString("\x1b[2J\x1b[H" + tc.screen)
			pane.Close()
			if err != nil {
				t.Fatal(err)
			}
			deadline := time.Now().Add(time.Second)
			for {
				view, err := ReadAGYView(target)
				if err == nil && view.State == tc.state {
					break
				}
				if time.Now().After(deadline) {
					t.Fatalf("replacement view = %+v, err=%v", view, err)
				}
				time.Sleep(10 * time.Millisecond)
			}
			unlock()
			select {
			case err := <-done:
				if !errors.Is(err, ErrAGYNotReady) {
					t.Fatalf("changed pane accepted a stale manual key: %v", err)
				}
			case <-time.After(3 * time.Second):
				t.Fatal("manual input did not finish after releasing inject lock")
			}
			assertNoAGYInput(t, keys)
		})
	}
}

func TestAGYDirectReceiptCompletion(t *testing.T) {
	for _, tc := range []struct {
		name, text string
		submit     bool
		failure    string
	}{
		{"prompt confirmed", "the next prompt", true, ""},
		{"prompt unconfirmed", "the next prompt", true, "confirmation"},
		{"slash submitted", "/help", true, ""},
		{"slash draft missing", "/help", true, "draft"},
		{"slash Enter failed", "/help", true, "enter"},
		{"slash not submitted", "/help", false, ""},
		{"compact confirmed", "/compact", true, ""},
		{"compact arguments confirmed", "/compact keep the decision", true, ""},
		{"compact not submitted", "/compact", false, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p, server, tmux, keys := newAGYInputTest(t, agyTestInputBox(">", "? for shortcuts    Test Model"), AGYEmpty)
			target, err := injector.ParseTarget(tmux)
			if err != nil {
				t.Fatal(err)
			}
			p.Receipt = &stores.ReactionEntry{ChatID: 42, MsgID: 91}
			p.Receipt.Acknowledge(p.Bot)
			legacy := stores.ReactionEntry{ChatID: 42, MsgID: 199}
			p.ReactionTracker.RecordPending(nil, tmux, legacy.ChatID, legacy.MsgID)
			if tc.failure == "enter" {
				realTmux, err := exec.LookPath("tmux")
				if err != nil {
					t.Fatal(err)
				}
				dir := t.TempDir()
				const wrapper = `#!/bin/sh
is_send=false
for arg in "$@"; do
    [ "$arg" = send-keys ] && is_send=true
    last=$arg
done
if [ "$is_send" = true ] && [ "$last" = Enter ]; then
    exit 21
fi
exec "$TG_CLI_TEST_REAL_TMUX" "$@"
`
				if err := os.WriteFile(filepath.Join(dir, "tmux"), []byte(wrapper), 0700); err != nil {
					t.Fatal(err)
				}
				t.Setenv("TG_CLI_TEST_REAL_TMUX", realTmux)
				t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
			}
			done := make(chan error, 1)
			go func() { done <- SafeInjectText(p, tmux, tc.text, tc.submit) }()
			assertAGYInput(t, keys, tc.text)
			if tc.failure != "draft" {
				tty, err := injector.TmuxCmd(target, "display-message", "-p", "-t", target.PaneID, "#{pane_tty}").Output()
				if err != nil {
					t.Fatal(err)
				}
				pane, err := os.OpenFile(strings.TrimSpace(string(tty)), os.O_WRONLY, 0)
				if err != nil {
					t.Fatal(err)
				}
				_, err = pane.WriteString("\x1b[2J\x1b[H" + agyTestInputBox("> "+tc.text, "? for shortcuts    Test Model"))
				pane.Close()
				if err != nil {
					t.Fatal(err)
				}
			}
			compact := IsAGYCompactCommand(tc.text) && tc.submit
			if !IsSlashText(tc.text) || compact {
				assertAGYInput(t, keys, tc.text+"\r")
				prompt := tc.text
				if compact {
					p.InjectConfirm.NotifyUserPromptSubmit(tmux, "explain "+prompt)
					if server.Count("setMessageReaction") != 1 {
						t.Fatal("unrelated prompt cleared the compact receipt")
					}
				}
				if tc.failure == "confirmation" {
					prompt = "another prompt"
				}
				p.InjectConfirm.NotifyUserPromptSubmit(tmux, prompt)
			}
			select {
			case err := <-done:
				if (err != nil) != (tc.failure != "") {
					t.Fatalf("direct input error = %v, failure = %q", err, tc.failure)
				}
				if tc.failure == "enter" && !errors.Is(err, injector.ErrSubmitAfterPaste) {
					t.Fatalf("Enter failure lost its error classification: %v", err)
				}
			case <-time.After(3 * time.Second):
				t.Fatal("direct input waited for an unavailable confirmation")
			}
			wantKeys := tc.text
			if tc.submit && tc.failure != "draft" && tc.failure != "enter" {
				wantKeys += "\r"
			}
			assertAGYInput(t, keys, wantKeys)
			var cleared []int
			for _, call := range server.Calls() {
				if call.Method == "setMessageReaction" {
					if reaction, ok := call.Params["reaction"].([]interface{}); ok && len(reaction) == 0 {
						t.Logf("receipt clear: %+v", call.Params)
						cleared = append(cleared, int(call.Params["message_id"].(float64)))
					}
				}
			}
			var wantCleared []int
			if tc.submit && tc.failure == "" {
				wantCleared = []int{p.Receipt.MsgID}
			}
			if !reflect.DeepEqual(cleared, wantCleared) {
				t.Errorf("cleared receipts = %v, want %v", cleared, wantCleared)
			}
			if tracked := p.ReactionTracker.TakeReactions(tmux); !reflect.DeepEqual(tracked, []stores.ReactionEntry{legacy}) {
				t.Errorf("direct input cleared another target-tracked receipt: %+v", tracked)
			}
			if IsSlashText(tc.text) {
				want := stores.BusyIdle
				if compact {
					want = stores.BusyCompacting
				}
				if state, _ := p.HookRunning.GetBusyState(tmux); state != want {
					t.Fatalf("slash submission busy state = %v, want %v", state, want)
				}
			}
		})
	}
}

func TestIsAGYCompactCommand(t *testing.T) {
	for _, text := range []string{"/compact", "/compact keep the decision", "/compact\tkeep the decision"} {
		if !IsAGYCompactCommand(text) {
			t.Errorf("missed AGY compact command %q", text)
		}
	}
	for _, text := range []string{"", "/compactness", "/compact/file", "/Compact", "/help", "explain /compact", " /compact"} {
		if IsAGYCompactCommand(text) {
			t.Errorf("accepted non-command %q", text)
		}
	}
}

func TestAGYCompactAndMediaQueueInOrder(t *testing.T) {
	for _, tc := range []struct {
		name, screen, pendingTool string
		state                     AGYInputState
	}{
		{name: "working", screen: "⣷  Generating...\n" + agyTestInputBox(">", "esc to cancel    Test Model"), state: AGYWorking},
		{name: "compacting", screen: "⣽  Compacting conversation… (0s · esc to cancel)\n" + agyTestInputBox(">", "Test Model"), state: AGYCompacting},
		{name: "native approval", screen: agyFourOptionApproval, state: AGYUnknown, pendingTool: "Bash"},
		{name: "pending question", screen: agyFourOptionApproval, state: AGYUnknown, pendingTool: "AskUserQuestion"},
		{name: "empty pane with pending question", screen: agyTestInputBox(">", "? for shortcuts    Test Model"), state: AGYEmpty, pendingTool: "AskUserQuestion"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p, server, target, keys := newAGYInputTest(t, strings.ReplaceAll(tc.screen, "\n", "\r\n"), tc.state)
			if tc.pendingTool != "" {
				p.PendingWait.Register(&stores.PendingWaitEntry{UUID: "pending", TmuxTarget: target, ToolName: tc.pendingTool})
			}
			p.Force = true
			var requeued bool
			p.Requeued = &requeued
			p.Receipt = &stores.ReactionEntry{ChatID: 42, MsgID: 91}
			const text = "/compact keep the decision"
			if err := SafeInjectText(p, target, text); err != nil || !requeued {
				t.Fatalf("compact submission was not queued: requeued=%v, err=%v", requeued, err)
			}
			// The compact command must leave a pending question unresolved. Other AGY inputs
			// retain their existing AskUserQuestion behavior.
			if tc.pendingTool == "AskUserQuestion" {
				snap, ok := p.PendingWait.GetSnapshot("pending")
				if !ok || snap.Resolved {
					t.Fatal("compact consumed the pending question")
				}
				assertNoAGYInput(t, keys)
				if items := p.InjectQueue.Flush(target); len(items) != 1 || items[0].Text != text || !reflect.DeepEqual(items[0].Receipt, p.Receipt) {
					t.Fatalf("command and its receipt were not retained: %+v", items)
				}
				return
			}
			photo := stores.InjectItem{Text: "photo caption", Paths: []string{"photo.png"}, Receipt: &stores.ReactionEntry{ChatID: 42, MsgID: 92}}
			requeued = false
			if err := InjectPaths(p, target, photo); err != nil || !requeued {
				t.Fatalf("media submission was not queued: requeued=%v, err=%v", requeued, err)
			}
			items := p.InjectQueue.Flush(target)
			if len(items) != 2 || items[0].Text != text || !reflect.DeepEqual(items[0].Receipt, p.Receipt) ||
				items[1].Text != photo.Text || !reflect.DeepEqual(items[1].Paths, photo.Paths) || !reflect.DeepEqual(items[1].Receipt, photo.Receipt) {
				t.Fatalf("queue lost command, media, order or receipts: %+v", items)
			}
			if server.Count("setMessageReaction") != 0 || server.Count("sendRichMessage") != 1 || server.Count("editMessageText") != 1 {
				t.Fatalf("unexpected Telegram calls while queueing: %v", server.Methods())
			}
			calls := server.Calls()
			if len(calls) != 2 || calls[0].Method != "sendRichMessage" || calls[1].Method != "editMessageText" {
				t.Fatalf("unexpected Telegram call order while queueing: %v", server.Methods())
			}
			if fmt.Sprint(calls[0].Params["chat_id"]) != "42" || fmt.Sprint(calls[0].Params["message_thread_id"]) != "17" {
				t.Fatalf("preview sent to chat %v, topic %v, want chat 42, topic 17", calls[0].Params["chat_id"], calls[0].Params["message_thread_id"])
			}
			if fmt.Sprint(calls[1].Params["chat_id"]) != "42" || fmt.Sprint(calls[1].Params["message_id"]) != "9001" {
				t.Fatalf("preview edited in chat %v, message %v, want chat 42, message 9001", calls[1].Params["chat_id"], calls[1].Params["message_id"])
			}
			assertNoAGYInput(t, keys)
		})
	}
}
