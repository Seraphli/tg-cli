package handlers

import (
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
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

func terminalInputPane(t *testing.T, command string) (injector.TmuxTarget, string) {
	t.Helper()
	dir := t.TempDir()
	socket := filepath.Join(dir, "tmux.sock")
	recorder := filepath.Join(dir, command)
	keys := filepath.Join(dir, "keys.txt")
	cat, err := exec.LookPath("cat")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(cat, recorder); err != nil {
		t.Fatal(err)
	}
	out, err := exec.Command("tmux", "-u", "-S", socket, "-f", "/dev/null", "new-session", "-d", "-P", "-F", "#{pane_id}",
		"sh", "-c", `stty raw -echo && exec "$1" > "$2"`, "record-keys", recorder, keys).CombinedOutput()
	if err != nil {
		t.Fatalf("start terminal recorder: %v: %s", err, out)
	}
	t.Cleanup(func() { _ = exec.Command("tmux", "-S", socket, "kill-server").Run() })
	target := injector.TmuxTarget{PaneID: strings.TrimSpace(string(out)), Socket: socket}
	deadline := time.Now().Add(3 * time.Second)
	for helpers.GetPaneCommand(injector.FormatTarget(target)) != command {
		if time.Now().After(deadline) {
			t.Fatalf("terminal recorder did not become foreground command %q", command)
		}
		time.Sleep(10 * time.Millisecond)
	}
	return target, keys
}

func TestPlainTerminalClassification(t *testing.T) {
	target, _ := terminalInputPane(t, "terminal")
	tmuxTarget := injector.FormatTarget(target)
	sessions := stores.NewSessionStateStore(t.TempDir())
	pending := stores.NewPendingWaitStore()
	hooks := stores.NewHookRunningStateStore()
	if !helpers.IsPlainTerminal(sessions, pending, hooks, tmuxTarget) {
		t.Fatal("unregistered ordinary terminal should be eligible")
	}

	const sessionID = "terminal-session"
	sessions.Add(sessionID, tmuxTarget, "/work", "")
	if !helpers.IsPlainTerminal(sessions, pending, hooks, tmuxTarget) {
		t.Fatal("recovered ordinary terminal should be eligible")
	}
	for _, backend := range []string{"cc", "codex", "pi", "agy"} {
		t.Run("stored "+backend, func(t *testing.T) {
			sessions.SetBackend(sessionID, backend)
			if helpers.IsPlainTerminal(sessions, pending, hooks, tmuxTarget) {
				t.Errorf("stored %s session treated as a plain terminal", backend)
			}
		})
	}
	sessions.SetBackend(sessionID, "")

	pending.Register(&stores.PendingWaitEntry{UUID: "approval", TmuxTarget: tmuxTarget, MsgID: 42})
	if helpers.IsPlainTerminal(sessions, pending, hooks, tmuxTarget) {
		t.Error("terminal with an unresolved approval treated as plain")
	}
	pending.Remove("approval")
	hooks.SetRunning(tmuxTarget)
	if helpers.IsPlainTerminal(sessions, pending, hooks, tmuxTarget) {
		t.Error("terminal with a running hook treated as plain")
	}
	hooks.SetIdle(tmuxTarget)
	hooks.SetBusyState(tmuxTarget, stores.BusyApproval, "")
	if helpers.IsPlainTerminal(sessions, pending, hooks, tmuxTarget) {
		t.Error("terminal with an active approval state treated as plain")
	}
	hooks.SetBusyState(tmuxTarget, stores.BusyIdle, "")
	hooks.RecordCCActivity(tmuxTarget)
	if helpers.IsPlainTerminal(sessions, pending, hooks, tmuxTarget) {
		t.Error("terminal with recent model output treated as plain")
	}
	hooks.ClearCCActivity(tmuxTarget)
	if err := injector.TmuxCmd(target, "kill-pane", "-t", target.PaneID).Run(); err != nil {
		t.Fatal(err)
	}
	if helpers.IsPlainTerminal(sessions, pending, hooks, tmuxTarget) {
		t.Error("missing pane treated as plain")
	}

	for _, command := range []string{"claude", "codex", "pi", "agy"} {
		t.Run("foreground "+command, func(t *testing.T) {
			pane, _ := terminalInputPane(t, command)
			paneTarget := injector.FormatTarget(pane)
			sessions.Add("legacy-"+command, paneTarget, "/work", "")
			if helpers.IsPlainTerminal(sessions, pending, hooks, paneTarget) {
				t.Errorf("live %s with an empty stored backend treated as a plain terminal", command)
			}
		})
	}
}

func TestInjectTerminalTextReceipt(t *testing.T) {
	for _, fail := range []bool{false, true} {
		name := "success"
		if fail {
			name = "tmux failure"
		}
		t.Run(name, func(t *testing.T) {
			target, keys := terminalInputPane(t, "terminal")
			tmuxTarget := injector.FormatTarget(target)
			s := tgfake.New(t)
			bot := s.Bot(t)
			tracker := stores.NewReactionTrackerStore()
			tracker.RecordPending(bot, tmuxTarget, -10042, 701)
			receipt := stores.ReactionEntry{ChatID: -10042, MsgID: 702}

			if fail {
				if err := injector.TmuxCmd(target, "kill-pane", "-t", target.PaneID).Run(); err != nil {
					t.Fatal(err)
				}
			}
			err := injectTerminalText(bot, target, "terminal input", receipt)
			want := [][]interface{}{
				{map[string]interface{}{"type": "emoji", "emoji": "✍"}},
			}
			if fail {
				if err == nil || !strings.Contains(err.Error(), "set-buffer failed:") {
					t.Fatalf("expected the tmux error, got %v", err)
				}
			} else {
				if err != nil {
					t.Fatal(err)
				}
				want = append(want, []interface{}{})
				deadline := time.Now().Add(time.Second)
				for {
					got, err := os.ReadFile(keys)
					if err != nil {
						t.Fatal(err)
					}
					if string(got) == "terminal input\r" {
						break
					}
					if time.Now().After(deadline) {
						t.Fatalf("terminal keys = %q, want one unmodified input and Enter", got)
					}
					time.Sleep(10 * time.Millisecond)
				}
			}

			var reactions [][]interface{}
			for _, call := range s.Calls()[1:] {
				if call.Method != "setMessageReaction" || call.Params["chat_id"] != float64(receipt.ChatID) || call.Params["message_id"] != float64(receipt.MsgID) {
					t.Fatalf("unexpected Telegram action: %+v", call)
				}
				reaction, ok := call.Params["reaction"].([]interface{})
				if !ok {
					t.Fatalf("unexpected reaction payload: %+v", call)
				}
				reactions = append(reactions, reaction)
			}
			if !reflect.DeepEqual(reactions, want) {
				t.Errorf("reactions = %+v, want %+v", reactions, want)
			}
			if got := tracker.TakeReactions(tmuxTarget); !reflect.DeepEqual(got, []stores.ReactionEntry{{ChatID: -10042, MsgID: 701}}) {
				t.Errorf("other pending receipt changed: %+v", got)
			}
		})
	}
}

func TestPlainTerminalAttachmentReplyKeepsLegacyInjection(t *testing.T) {
	for _, kind := range []string{"transcription", "photo", "document"} {
		t.Run(kind, func(t *testing.T) {
			setupTestConfig(t, config.AppConfig{})
			target, keys := terminalInputPane(t, "terminal")
			tmuxTarget := injector.FormatTarget(target)
			s := tgfake.New(t)
			bot := s.Bot(t)
			bs := &types.BotState{
				Bot:             bot,
				SessionState:    stores.NewSessionStateStore(t.TempDir()),
				MergeBuffers:    stores.NewMergeBufferStore(t.TempDir()),
				ReactionTracker: stores.NewReactionTrackerStore(),
				PendingWait:     stores.NewPendingWaitStore(),
				StopCooldown:    stores.NewStopCooldownStore(),
				HookRunning:     stores.NewHookRunningStateStore(),
				InjectQueue:     stores.NewInjectQueueStore(t.TempDir()),
				InjectConfirm:   stores.NewInjectConfirmStore(),
			}
			bs.SessionState.Add("terminal-session", tmuxTarget, t.TempDir(), "")
			if !helpers.IsPlainTerminal(bs.SessionState, bs.PendingWait, bs.HookRunning, tmuxTarget) {
				t.Fatal("the fixture must qualify for direct text input")
			}

			const previousID, messageID = 701, 702
			chat := &tele.Chat{ID: -10042, Type: tele.ChatSuperGroup}
			bs.ReactionTracker.RecordPending(bot, tmuxTarget, chat.ID, previousID)
			notice := "Previous result\n📟 " + tmuxTarget
			msg := &tele.Message{
				ID: messageID, Chat: chat, Sender: &tele.User{ID: 1},
				ReplyTo: &tele.Message{ID: 40, Chat: chat, Text: notice},
			}
			ctx := bot.NewContext(tele.Update{Message: msg})
			const caption = "attachment caption"
			const voicePrefix, transcript = "Voice:", "spoken reply"
			payload := voicePrefix + " " + transcript
			if kind != "transcription" {
				originalUploadsDir := uploadsDir
				uploadsDir = t.TempDir()
				t.Cleanup(func() { uploadsDir = originalUploadsDir })
				s.On("getFile", func(map[string]interface{}) tgfake.Reply {
					return tgfake.Reply{Err: "Bad Request: file unavailable"}
				})
				msg.Caption = caption
				if kind == "photo" {
					msg.Photo = &tele.Photo{File: tele.File{FileID: kind}}
				} else {
					msg.Document = &tele.Document{File: tele.File{FileID: kind}, FileName: kind}
				}
				payload = caption + "\n[download failed] " + kind + ": telegram: Bad Request: file unavailable (400)"
			}
			wantPrompt := "> Previous result\n> 📟 " + tmuxTarget + "\n\n" + payload
			wantKeys := "\x15" + wantPrompt + "\r"

			done := make(chan error, 1)
			go func() {
				if kind == "transcription" {
					done <- processUserInput(bs, ctx, bot, transcript, true, voicePrefix)
					return
				}
				done <- processMedia(bs, []mediaItem{{ctx: ctx, fileID: kind, fileName: kind, label: kind}})
			}()
			deadline := time.Now().Add(5 * time.Second)
			for {
				recorded, _ := os.ReadFile(keys)
				if string(recorded) == wantKeys {
					// Confirm only after the recorder has received the complete quoted input and Enter.
					bs.InjectConfirm.NotifyUserPromptSubmit(tmuxTarget, wantPrompt)
					if err := <-done; err != nil {
						t.Fatalf("attachment reply: %v", err)
					}
					break
				}
				select {
				case err := <-done:
					t.Fatalf("attachment reply finished before receiving legacy keys: got %q, want %q (error %v)", recorded, wantKeys, err)
				default:
				}
				if time.Now().After(deadline) {
					err := <-done
					t.Fatalf("legacy keys = %q, want %q (error %v)", recorded, wantKeys, err)
				}
				time.Sleep(10 * time.Millisecond)
			}

			var downloadRequests int
			var acknowledgements, cleared []float64
			var replies []string
			for _, call := range s.Calls() {
				switch call.Method {
				case "getFile":
					downloadRequests++
				case "sendMessage":
					replies = append(replies, callText(call))
				case "setMessageReaction":
					if call.Params["chat_id"] != float64(chat.ID) {
						t.Fatalf("reaction requested for another chat: %+v", call)
					}
					id := call.Params["message_id"].(float64)
					switch reaction := call.Params["reaction"]; {
					case reflect.DeepEqual(reaction, []interface{}{map[string]interface{}{"type": "emoji", "emoji": "✍"}}):
						acknowledgements = append(acknowledgements, id)
					case reflect.DeepEqual(reaction, []interface{}{}):
						cleared = append(cleared, id)
					default:
						t.Fatalf("unexpected reaction: %+v", call)
					}
				}
			}
			wantIDs := []float64{previousID, messageID}
			if !reflect.DeepEqual(acknowledgements, wantIDs) || !reflect.DeepEqual(cleared, wantIDs) {
				t.Errorf("legacy receipts acknowledged %v and cleared %v, want %v for both", acknowledgements, cleared, wantIDs)
			}
			if kind == "transcription" {
				if downloadRequests != 0 || len(replies) != 0 {
					t.Errorf("transcription downloads = %d, replies = %q, want neither", downloadRequests, replies)
				}
			} else if downloadRequests != 1 || len(replies) != 1 ||
				!strings.Contains(replies[0], "Download failed:") || !strings.Contains(replies[0], "The rest of the message went in.") {
				t.Errorf("failed download requests = %d, replies = %q, want one request and a caption delivery notice", downloadRequests, replies)
			}
		})
	}
}
