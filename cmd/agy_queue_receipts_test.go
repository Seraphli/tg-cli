package cmd

import (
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
	"github.com/Seraphli/tg-cli/internal/config"
	"github.com/Seraphli/tg-cli/internal/injector"
	"github.com/Seraphli/tg-cli/internal/tgfake"
)

func agyQueueComposer(text string) string {
	rule := strings.Repeat("─", 52)
	return rule + "\n> " + text + "\n" + rule + "\n? for shortcuts    Test Model\n"
}

func newAGYQueueReceiptRig(t *testing.T, screen string, state helpers.AGYInputState) (*hookRig, string, string, string) {
	t.Helper()
	rig := newHookRig(t, "agy")
	rig.bs.ReactionTracker = stores.NewReactionTrackerStore()
	dir := t.TempDir()
	rig.bs.InjectQueue = stores.NewInjectQueueStore(dir)
	socket, keys := filepath.Join(dir, "tmux.sock"), filepath.Join(dir, "keys")
	recorder, screenPath := filepath.Join(dir, "agy"), filepath.Join(dir, "screen")
	cat, err := exec.LookPath("cat")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(cat, recorder); err != nil {
		t.Fatal(err)
	}
	// Raw mode disables the terminal's LF-to-CRLF conversion.
	rawScreen := strings.ReplaceAll(strings.ReplaceAll(screen, "\r\n", "\n"), "\n", "\r\n")
	if err := os.WriteFile(screenPath, []byte(rawScreen), 0600); err != nil {
		t.Fatal(err)
	}
	out, err := exec.Command("tmux", "-u", "-S", socket, "-f", "/dev/null", "new-session", "-d", "-x", "140", "-y", "45", "-P", "-F", "#{pane_id}",
		"sh", "-c", `stty raw -echo && "$1" "$2" && exec "$1" > "$3"`, "record-keys", recorder, screenPath, keys).CombinedOutput()
	if err != nil {
		t.Fatalf("start isolated AGY queue recorder: %v: %s", err, out)
	}
	t.Cleanup(func() { _ = exec.Command("tmux", "-S", socket, "kill-server").Run() })
	target := injector.TmuxTarget{PaneID: strings.TrimSpace(string(out)), Socket: socket}
	tmux := injector.FormatTarget(target)
	for deadline := time.Now().Add(3 * time.Second); ; {
		view, viewErr := helpers.ReadAGYView(target)
		command, commandErr := injector.GetPaneCommand(target)
		if viewErr == nil && commandErr == nil && command == "agy" && view.State == state {
			break
		}
		if time.Now().After(deadline) {
			snapshot, captureErr := injector.TmuxCmd(target, "capture-pane", "-p", "-t", target.PaneID).CombinedOutput()
			t.Fatalf("AGY queue recorder not ready: state=%v, want %v, read error=%v, command=%q, command error=%v, capture error=%v\nLast raw pane snapshot:\n%s",
				view.State, state, viewErr, command, commandErr, captureErr, snapshot)
		}
		time.Sleep(time.Millisecond)
	}
	rig.bs.SessionState.Add("agy-receipts", tmux, dir, "")
	rig.bs.SessionState.SetBackend("agy-receipts", "agy")
	rig.bs.SessionState.SetName("agy-receipts", "agy-receipts")
	if err := config.SaveRoutes(config.Routes{NameRouteMap: map[string]config.NameRoute{"agy-receipts": {ChatID: 1}}}); err != nil {
		t.Fatal(err)
	}
	return rig, tmux, keys, dir
}

func agyQueueReceiptItems() []stores.InjectItem {
	items := []stores.InjectItem{{Text: "first"}, {Text: "second"}, {Text: "picture caption", Paths: []string{"picture.png"}}, {Text: "later"}}
	for i := range items {
		items[i].Receipt = &stores.ReactionEntry{ChatID: 1, MsgID: 101 + i}
		items[i].ChatID, items[i].TopicID = 1, 17
		items[i].EnqueuedAt = time.Date(2026, 12, 1, 10, 0, i, 0, time.UTC)
	}
	return items
}

const restoreAGYLiveID = "11111111-1111-4111-8111-111111111111"

func seedAGYRestoreState(t *testing.T, bs *BotState, dir string, pane injector.TmuxTarget, entries map[string]stores.SessionEntry) {
	t.Helper()
	t.Setenv("TMUX_TMPDIR", dir)
	if err := injector.TmuxCmd(pane, "select-pane", "-t", pane.PaneID, "-T", "[tg-cli-agy:idle:"+restoreAGYLiveID+"]").Run(); err != nil {
		t.Fatal(err)
	}
	if err := config.WriteJSONFile(filepath.Join(dir, "sessions.json"), entries, 0600); err != nil {
		t.Fatal(err)
	}
	bs.SessionState, bs.InjectQueue = stores.NewSessionStateStore(dir), stores.NewInjectQueueStore(dir)
}

func TestRestoreAGYTargets(t *testing.T) {
	t.Run("owned", func(t *testing.T) {
		rig, target, _, dir := newAGYQueueReceiptRig(t, agyQueueComposer(""), helpers.AGYEmpty)
		bs := rig.bs
		pane, _ := injector.ParseTarget(target)
		pendingID := "agy-pane-" + pane.PaneID
		legacy := stores.SessionEntry{TmuxTarget: pane.PaneID, Backend: "agy", CWD: dir, Name: "work", TranscriptPath: filepath.Join(dir, "transcript.jsonl")}
		seedAGYRestoreState(t, bs, dir, pane, map[string]stores.SessionEntry{restoreAGYLiveID: legacy})
		if err := config.SaveRoutes(config.Routes{NameRouteMap: map[string]config.NameRoute{
			"work": {ChatID: -1001, TopicID: 17}, pendingID: {ChatID: -1002, TopicID: 19},
		}}); err != nil {
			t.Fatal(err)
		}
		items := agyQueueReceiptItems()[1:3]
		bs.InjectQueue.ReEnqueue(pane.PaneID, items[1:])
		bs.InjectQueue.ReEnqueue(target, items[:1])
		bs.InjectQueue = stores.NewInjectQueueStore(dir)
		if err := restoreSessionState(bs, pane.Socket); err != nil {
			t.Fatal(err)
		}
		if got, _, _ := bs.InjectQueue.FlushWithNotice(target); !reflect.DeepEqual(got, items) || bs.InjectQueue.HasItems(pane.PaneID) {
			t.Fatalf("restored queue lost or reordered messages: got %+v, want %+v", got, items)
		}
		id, info := bs.SessionState.LookupTarget(target)
		chat, _, topic := helpers.ResolveChat(bs.SessionState, target)
		if id != restoreAGYLiveID || info == nil || info.Name != legacy.Name || info.CWD != legacy.CWD ||
			info.TranscriptPath != legacy.TranscriptPath || chat == nil || chat.ID != -1001 || topic != 17 {
			t.Fatalf("restored session or route changed: id=%s info=%+v chat=%v topic=%d", id, info, chat, topic)
		}
		bs.SessionState, bs.InjectQueue = stores.NewSessionStateStore(dir), stores.NewInjectQueueStore(dir)
		if err := restoreSessionState(bs, pane.Socket); err != nil {
			t.Fatal(err)
		}
		if got, _, _ := bs.InjectQueue.FlushWithNotice(target); len(got) != 0 || bs.InjectQueue.HasItems(pane.PaneID) {
			t.Fatalf("restart restored previously consumed messages: %+v", got)
		}

		legacy.Name = "pending"
		seedAGYRestoreState(t, bs, dir, pane, map[string]stores.SessionEntry{pendingID: legacy})
		if err := restoreSessionState(bs, pane.Socket); err != nil {
			t.Fatal(err)
		}
		if id, err := helpers.RegisterAGYPane(bs.SessionState, pane); id != restoreAGYLiveID || err != nil {
			t.Fatalf("register native session = %s, %v", id, err)
		}
		info = bs.SessionState.FindInfoByID(restoreAGYLiveID)
		chat, _, topic = helpers.ResolveChat(bs.SessionState, target)
		if info == nil || info.Name != legacy.Name || bs.SessionState.FindInfoByID(pendingID) != nil || chat == nil || chat.ID != -1002 || topic != 19 {
			t.Fatalf("native registration lost the pending session name or binding: info=%+v chat=%v topic=%d", info, chat, topic)
		}
	})
	t.Run("stale", func(t *testing.T) {
		rig, target, _, dir := newAGYQueueReceiptRig(t, agyQueueComposer(""), helpers.AGYEmpty)
		bs := rig.bs
		pane, _ := injector.ParseTarget(target)
		socket := filepath.Join(dir, "foreign.sock")
		out, err := exec.Command("tmux", "-S", socket, "-f", "/dev/null", "new-session", "-d", "-P", "-F", "#{pane_id}", "sh").CombinedOutput()
		if err != nil {
			t.Fatalf("start foreign tmux: %v: %s", err, out)
		}
		t.Cleanup(func() { _ = exec.Command("tmux", "-S", socket, "kill-server").Run() })
		if got := strings.TrimSpace(string(out)); got != pane.PaneID {
			t.Fatalf("isolated panes must have the same ID: %s != %s", got, pane.PaneID)
		}
		foreign := injector.FormatTarget(injector.TmuxTarget{PaneID: pane.PaneID, Socket: socket})
		const staleID = "22222222-2222-4222-8222-222222222222"
		seedAGYRestoreState(t, bs, dir, pane, map[string]stores.SessionEntry{
			staleID: {TmuxTarget: pane.PaneID, Backend: "agy"}, "foreign": {TmuxTarget: foreign, Backend: "cc"},
		})
		bs.InjectQueue.Enqueue(pane.PaneID, stores.InjectItem{Text: "old conversation"})
		bs.InjectQueue.Enqueue(foreign, stores.InjectItem{Text: "other socket"})
		bs.InjectQueue = stores.NewInjectQueueStore(dir)
		if err := restoreSessionState(bs, pane.Socket); err != nil {
			t.Fatal(err)
		}
		if got, _, _ := bs.InjectQueue.FlushWithNotice(target); len(got) != 0 || bs.InjectQueue.HasItems(pane.PaneID) || bs.SessionState.FindInfoByID(staleID) != nil {
			t.Fatalf("stale conversation or its pending input survived startup: %+v", got)
		}
		if got := bs.InjectQueue.Flush(foreign); len(got) != 1 || got[0].Text != "other socket" || bs.SessionState.FindInfoByTarget(foreign) == nil {
			t.Fatalf("startup lost another socket's session or input: %+v", got)
		}
	})
}

func TestDeliverInjectQueue_AGYRequeuePreservesReceiptItems(t *testing.T) {
	for _, pending := range []bool{false, true} {
		t.Run(fmt.Sprintf("pending=%v", pending), func(t *testing.T) {
			screen, state := "⣷  Generating...\n"+strings.Replace(agyQueueComposer(""), "? for shortcuts", "esc to cancel", 1), helpers.AGYWorking
			if pending {
				screen, state = "Choose a native action\n> 1. Continue\n  4. Cancel\n", helpers.AGYUnknown
			}
			rig, target, keys, dir := newAGYQueueReceiptRig(t, screen, state)
			bs := rig.bs
			if pending {
				bs.PendingWait.Register(&stores.PendingWaitEntry{UUID: "native-approval", TmuxTarget: target, ToolName: "Bash"})
			}
			original := agyQueueReceiptItems()
			bs.InjectQueue.ReEnqueue(target, original)
			var mu sync.Mutex
			mu.Lock()
			var once sync.Once
			unlock := func() { once.Do(mu.Unlock) }
			defer unlock()
			bs.HookSessionLocks.Store("agy-receipts", &mu)
			done := make(chan struct{})
			go func() { deliverInjectQueue(bs, target, "", stores.InjectModeQueuedCommand); close(done) }()
			waitUntil(t, 3*time.Second, func() bool { return !bs.InjectQueue.HasItems(target) })
			newer := stores.InjectItem{Text: "new arrival", Receipt: &stores.ReactionEntry{ChatID: 1, MsgID: 105}, ChatID: 1, TopicID: 17}
			bs.InjectQueue.Enqueue(target, newer)
			unlock()
			select {
			case <-done:
			case <-time.After(3 * time.Second):
				t.Fatal("requeue did not finish")
			}
			restored := stores.NewInjectQueueStore(dir)
			restored.Load()
			items := restored.Flush(target)
			if len(items) != len(original)+1 || !reflect.DeepEqual(items[:len(original)], original) || items[len(original)].Text != newer.Text || !reflect.DeepEqual(items[len(original)].Receipt, newer.Receipt) {
				t.Fatalf("requeue lost original items, order, receipt or time after reload: %+v", items)
			}
			if rig.tg.Count("setMessageReaction") != 0 {
				t.Fatal("requeued group cleared a receipt")
			}
			if data, err := os.ReadFile(keys); err != nil || len(data) != 0 {
				t.Fatalf("requeued group reached the pane: %q, err=%v", data, err)
			}
		})
	}
}

func TestDeliverInjectQueue_AGYReceiptGroups(t *testing.T) {
	for _, outcome := range []string{"confirmed", "unconfirmed", "prepaste-error"} {
		t.Run(outcome, func(t *testing.T) {
			screen, state := agyQueueComposer(""), helpers.AGYEmpty
			if outcome == "prepaste-error" {
				screen, state = "You are currently not signed in.\nSelect login method:\n> Google OAuth\n", helpers.AGYLogin
			}
			rig, target, keys, _ := newAGYQueueReceiptRig(t, screen, state)
			bs := rig.bs
			original := agyQueueReceiptItems()
			bs.InjectQueue.ReEnqueue(target, original)
			legacy := stores.ReactionEntry{ChatID: 1, MsgID: 199}
			bs.ReactionTracker.RecordPending(nil, target, legacy.ChatID, legacy.MsgID)
			rig.tg.On("setMessageReaction", func(p map[string]interface{}) tgfake.Reply {
				data, _ := os.ReadFile(keys)
				if !strings.HasSuffix(string(data), "\r") {
					t.Error("receipt cleared before the merged group was submitted")
				}
				v, ok := bs.HookSessionLocks.Load("agy-receipts")
				if !ok || !v.(*sync.Mutex).TryLock() {
					t.Error("receipt HTTP call ran under the session lock")
				} else {
					v.(*sync.Mutex).Unlock()
				}
				return tgfake.Reply{Result: true}
			})
			done := make(chan struct{})
			go func() { deliverInjectQueue(bs, target, "", stores.InjectModeQueuedCommand); close(done) }()
			if outcome != "prepaste-error" {
				const merged = "first\nsecond"
				waitUntil(t, 3*time.Second, func() bool { data, _ := os.ReadFile(keys); return string(data) == merged })
				tmux, _ := injector.ParseTarget(target)
				tty, err := injector.TmuxCmd(tmux, "display-message", "-p", "-t", tmux.PaneID, "#{pane_tty}").Output()
				if err != nil {
					t.Fatal(err)
				}
				pane, err := os.OpenFile(strings.TrimSpace(string(tty)), os.O_WRONLY, 0)
				if err != nil {
					t.Fatal(err)
				}
				_, err = pane.WriteString("\x1b[2J\x1b[H" + agyQueueComposer(merged))
				pane.Close()
				if err != nil {
					t.Fatal(err)
				}
				waitUntil(t, 3*time.Second, func() bool { data, _ := os.ReadFile(keys); return string(data) == merged+"\r" })
				prompt := merged
				if outcome == "unconfirmed" {
					prompt = "another model prompt"
				}
				bs.InjectConfirm.NotifyUserPromptSubmit(target, prompt)
			}
			select {
			case <-done:
			case <-time.After(3 * time.Second):
				t.Fatal("queue delivery did not finish")
			}
			var cleared []int
			for _, call := range rig.tg.Calls() {
				if call.Method == "setMessageReaction" {
					t.Logf("receipt HTTP request: %+v", call.Params)
					cleared = append(cleared, int(call.Params["message_id"].(float64)))
					if reaction, ok := call.Params["reaction"].([]interface{}); !ok || len(reaction) != 0 {
						t.Errorf("unexpected reaction request: %+v", call.Params)
					}
				}
			}
			var wantCleared []int
			if outcome == "confirmed" {
				wantCleared = []int{101, 102}
			}
			if !reflect.DeepEqual(cleared, wantCleared) {
				t.Errorf("cleared receipts = %v, want %v", cleared, wantCleared)
			}
			if tracked := bs.ReactionTracker.TakeReactions(target); !reflect.DeepEqual(tracked, []stores.ReactionEntry{legacy}) {
				t.Errorf("delivery cleared another target-tracked receipt: %+v", tracked)
			}
			wantQueue := original[2:]
			if outcome == "prepaste-error" {
				wantQueue = original
			}
			if items := bs.InjectQueue.Flush(target); !reflect.DeepEqual(items, wantQueue) {
				t.Errorf("later/failed groups lost their receipts: %+v, want %+v", items, wantQueue)
			}
		})
	}
}

func paintAGYQueuePane(t *testing.T, target, screen string) {
	t.Helper()
	tmux, err := injector.ParseTarget(target)
	if err != nil {
		t.Fatal(err)
	}
	tty, err := injector.TmuxCmd(tmux, "display-message", "-p", "-t", tmux.PaneID, "#{pane_tty}").Output()
	if err != nil {
		t.Fatal(err)
	}
	pane, err := os.OpenFile(strings.TrimSpace(string(tty)), os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer pane.Close()
	if _, err := pane.WriteString("\x1b[2J\x1b[H" + strings.ReplaceAll(screen, "\n", "\r\n")); err != nil {
		t.Fatal(err)
	}
}

func TestFlushInjectQueue_AGYCompactingReceipts(t *testing.T) {
	const compact = "/compact keep the decision"
	const caption = "keep this caption"
	const path = "photo.png"
	compacting := "⣽  Compacting conversation… (0s · esc to cancel)\n" + agyQueueComposer("")
	rig, target, keys, _ := newAGYQueueReceiptRig(t, compacting, helpers.AGYCompacting)
	bs := rig.bs
	items := []stores.InjectItem{
		{Text: compact, Receipt: &stores.ReactionEntry{ChatID: 1, MsgID: 101}},
		{Text: caption, Paths: []string{path}, Receipt: &stores.ReactionEntry{ChatID: 1, MsgID: 102}},
	}
	bs.InjectQueue.ReEnqueue(target, items)
	flushInjectQueue(bs, target, "")
	assertKeys := func(want string) {
		t.Helper()
		waitUntil(t, 3*time.Second, func() bool { data, _ := os.ReadFile(keys); return string(data) == want })
	}
	assertKeys("")
	if bs.InjectQueue.ItemCount(target) != 2 || rig.tg.Count("setMessageReaction") != 0 {
		t.Fatal("active compaction claimed the queue or cleared receipts")
	}

	flush := func(callers int) <-chan struct{} {
		paintAGYQueuePane(t, target, agyQueueComposer(""))
		waitUntil(t, time.Second, func() bool { return helpers.AGYInputReady(target) })
		done := make(chan struct{})
		go func() {
			var wg sync.WaitGroup
			for i := 0; i < callers; i++ {
				wg.Go(func() { flushInjectQueue(bs, target, "") })
			}
			wg.Wait()
			close(done)
		}()
		return done
	}
	awaitFlush := func(done <-chan struct{}) {
		t.Helper()
		select {
		case <-done:
		case <-time.After(3 * time.Second):
			t.Fatal("queue delivery did not finish")
		}
	}
	checkCleared := func(want []int) {
		t.Helper()
		var cleared []int
		for _, call := range rig.tg.Calls() {
			if call.Method == "setMessageReaction" {
				if call.Params["chat_id"] != float64(1) || len(call.Params["reaction"].([]interface{})) != 0 {
					t.Fatalf("unexpected receipt request: %+v", call.Params)
				}
				cleared = append(cleared, int(call.Params["message_id"].(float64)))
			}
		}
		if !reflect.DeepEqual(cleared, want) {
			t.Fatalf("cleared receipts = %v, want %v", cleared, want)
		}
	}

	done := flush(2)
	assertKeys(compact)
	paintAGYQueuePane(t, target, agyQueueComposer(compact))
	assertKeys(compact + "\r")
	paintAGYQueuePane(t, target, compacting)
	tmux, err := injector.ParseTarget(target)
	if err != nil {
		t.Fatal(err)
	}
	waitUntil(t, time.Second, func() bool { view, _ := helpers.ReadAGYView(tmux); return view.State == helpers.AGYCompacting })
	bs.InjectConfirm.NotifyUserPromptSubmit(target, compact)
	awaitFlush(done)
	checkCleared([]int{101})
	if !bs.InjectQueue.HasItems(target) || !bs.InjectQueue.HeadHasPaths(target) {
		t.Fatal("the media item was lost during command compaction")
	}
	assertKeys(compact + "\r")

	bs.HookRunning.SetBusyState(target, stores.BusyIdle, "")
	done = flush(2)
	pasted := compact + "\r" + path + "\n" + caption
	assertKeys(pasted)
	paintAGYQueuePane(t, target, "1 media attached (photo.png)\n"+agyQueueComposer(caption))
	assertKeys(pasted + "\r")
	bs.InjectConfirm.NotifyUserPromptSubmit(target, caption)
	awaitFlush(done)
	checkCleared([]int{101, 102})
	if bs.InjectQueue.HasItems(target) {
		t.Fatal("confirmed queue entries were retained")
	}
	assertKeys(pasted + "\r")
}
