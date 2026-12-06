package handlers

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Seraphli/tg-cli/cmd/helpers"
	"github.com/Seraphli/tg-cli/cmd/stores"
	"github.com/Seraphli/tg-cli/internal/injector"
	"github.com/Seraphli/tg-cli/internal/tgfake"
	tele "gopkg.in/telebot.v3"
)

func newAGYReceiptInput(t *testing.T, screen string, state helpers.AGYInputState) (*topicRootEnv, string) {
	t.Helper()
	e := newTopicRootEnv(t)
	e.bs.SessionState.SetBackend("sess-troot", "agy")
	e.bs.SessionEvents = stores.NewSessionEventStore()
	target := injector.TmuxTarget{PaneID: e.pane}
	dir := t.TempDir()
	keys, screenPath, recorder := filepath.Join(dir, "keys"), filepath.Join(dir, "screen"), filepath.Join(dir, "agy")
	cat, err := exec.LookPath("cat")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(cat, recorder); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(screenPath, []byte(screen), 0600); err != nil {
		t.Fatal(err)
	}
	out, err := injector.TmuxCmd(target, "respawn-pane", "-k", "-t", e.pane, "sh", "-c",
		`stty raw -echo && "$1" "$2" && exec "$1" > "$3"`, "record-keys", recorder, screenPath, keys).CombinedOutput()
	if err != nil {
		t.Fatalf("start isolated AGY recorder: %v: %s", err, out)
	}
	if !eventually(func() bool {
		view, err := helpers.ReadAGYView(target)
		return err == nil && helpers.GetPaneCommand(e.pane) == "agy" && view.State == state
	}) {
		t.Fatal("AGY recorder did not become ready")
	}
	return e, keys
}

func TestAGYManualInputReceipt(t *testing.T) {
	for _, tc := range []struct {
		text string
		fail bool
	}{{"1", false}, {"4", false}, {"1", true}} {
		t.Run(fmt.Sprintf("key=%s/fail=%v", tc.text, tc.fail), func(t *testing.T) {
			screen, state := "Choose a native action\n> 1. Continue\n  4. Cancel\n", helpers.AGYUnknown
			if tc.fail {
				screen, state = "You are currently not signed in.\nSelect login method:\n> Google OAuth\n", helpers.AGYLogin
			}
			e, keys := newAGYReceiptInput(t, screen, state)
			e.bs.PendingWait.Register(&stores.PendingWaitEntry{
				UUID: "native-approval", SessionID: "sess-troot", TmuxTarget: e.pane, ToolName: "Bash", ToolUseID: "native-tool",
			})
			queued := stores.ReactionEntry{ChatID: forumChat.ID, MsgID: 90}
			e.bs.ReactionTracker.RecordPending(e.bot, e.pane, queued.ChatID, queued.MsgID)
			e.bs.InjectQueue.Enqueue(e.pane, stores.InjectItem{Text: "the queued model prompt"})
			e.s.On("setMessageReaction", func(p map[string]interface{}) tgfake.Reply {
				if reactions, ok := p["reaction"].([]interface{}); ok && len(reactions) == 0 {
					v, ok := e.bs.HookSessionLocks.Load("sess-troot")
					if !ok || !v.(*sync.Mutex).TryLock() {
						t.Error("receipt HTTP call ran under the session lock")
					} else {
						v.(*sync.Mutex).Unlock()
					}
					done := make(chan error, 1)
					go func() { done <- e.bs.SessionEvents.Dispatch("sess-troot", "receipt-test", func() error { return nil }) }()
					select {
					case err := <-done:
						if err != nil {
							t.Error(err)
						}
					case <-time.After(time.Second):
						t.Error("receipt HTTP call blocked the session dispatcher")
					}
				}
				return tgfake.Reply{Result: true}
			})
			msg := topicRootMsg(91, tc.text)
			if err := processUserInput(e.bs, e.bot.NewContext(tele.Update{Message: msg}), e.bot, tc.text, false, ""); err != nil {
				t.Fatal(err)
			}
			clears := 0
			for _, call := range e.s.Calls() {
				if call.Method != "setMessageReaction" {
					continue
				}
				body, _ := json.Marshal(call.Params)
				t.Logf("reaction HTTP request: %s", body)
				if reactions, ok := call.Params["reaction"].([]interface{}); ok && len(reactions) == 0 {
					clears++
					if call.Params["chat_id"] != float64(forumChat.ID) || call.Params["message_id"] != float64(msg.ID) {
						t.Errorf("manual input cleared another message: %s", body)
					}
				}
			}
			wantKeys, wantClears := tc.text, 1
			wantEntries := []stores.ReactionEntry{queued}
			if tc.fail {
				wantKeys, wantClears = "", 0
				if !strings.Contains(strings.Join(e.replies(), "\n"), "Injection failed") {
					t.Error("failed manual input did not report the injection error")
				}
			}
			if clears != wantClears {
				t.Errorf("receipt clears = %d, want %d", clears, wantClears)
			}
			if entries := e.bs.ReactionTracker.TakeReactions(e.pane); !reflect.DeepEqual(entries, wantEntries) {
				t.Errorf("remaining receipts = %+v, want %+v", entries, wantEntries)
			}
			if items := e.bs.InjectQueue.Flush(e.pane); len(items) != 1 || items[0].Text != "the queued model prompt" {
				t.Errorf("manual input changed the model queue: %+v", items)
			}
			if !eventually(func() bool { data, err := os.ReadFile(keys); return err == nil && string(data) == wantKeys }) {
				data, _ := os.ReadFile(keys)
				t.Fatalf("native input bytes = %q, want %q", data, wantKeys)
			}
		})
	}
}

func TestAGYQueuedTextReceiptSurvivesTrackerDrain(t *testing.T) {
	for _, pending := range []bool{false, true} {
		t.Run(fmt.Sprintf("pending=%v", pending), func(t *testing.T) {
			rule := strings.Repeat("─", 52)
			screen, state, text := "⣷  Generating...\n"+rule+"\n>\n"+rule+"\nesc to cancel    Test Model\n", helpers.AGYWorking, "1"
			if pending {
				screen, state, text = "Choose a native action\n> 1. Continue\n  4. Cancel\n", helpers.AGYUnknown, "the next model prompt"
			}
			e, keys := newAGYReceiptInput(t, screen, state)
			if pending {
				e.bs.PendingWait.Register(&stores.PendingWaitEntry{UUID: "native-approval", TmuxTarget: e.pane, ToolName: "Bash"})
			}
			previous := stores.ReactionEntry{ChatID: forumChat.ID, MsgID: 90}
			e.bs.ReactionTracker.RecordPending(e.bot, e.pane, previous.ChatID, previous.MsgID)
			msg := topicRootMsg(91, text)
			if err := processUserInput(e.bs, e.bot.NewContext(tele.Update{Message: msg}), e.bot, text, false, ""); err != nil {
				t.Fatal(err)
			}
			oldTurn := e.bs.ReactionTracker.TakeReactions(e.pane)
			if !reflect.DeepEqual(oldTurn, []stores.ReactionEntry{previous}) {
				t.Errorf("old tool event took queued text receipts: %+v", oldTurn)
			}
			e.bs.ReactionTracker.ApplyClear(e.bot, oldTurn)
			for _, call := range e.s.Calls() {
				if call.Method == "setMessageReaction" && call.Params["message_id"] == float64(msg.ID) {
					body, _ := json.Marshal(call.Params)
					t.Logf("queued message reaction HTTP request: %s", body)
					if reaction, ok := call.Params["reaction"].([]interface{}); !ok || len(reaction) == 0 {
						t.Errorf("old tool event cleared queued text: %s", body)
					}
				}
			}
			items := e.bs.InjectQueue.Flush(e.pane)
			wantReceipt := &stores.ReactionEntry{ChatID: msg.Chat.ID, MsgID: msg.ID}
			if len(items) != 1 || items[0].Text != text || !reflect.DeepEqual(items[0].Receipt, wantReceipt) {
				t.Errorf("queued text lost its original receipt: %+v", items)
			}
			if data, err := os.ReadFile(keys); err != nil || len(data) != 0 {
				t.Fatalf("queued input reached native UI: %q, err=%v", data, err)
			}
		})
	}
}
