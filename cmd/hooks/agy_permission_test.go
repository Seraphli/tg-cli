package hooks

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/Seraphli/tg-cli/cmd/helpers"
	"github.com/Seraphli/tg-cli/cmd/stores"
	"github.com/Seraphli/tg-cli/cmd/types"
	"github.com/Seraphli/tg-cli/internal/config"
	"github.com/Seraphli/tg-cli/internal/injector"
	"github.com/Seraphli/tg-cli/internal/notify"
	"github.com/Seraphli/tg-cli/internal/tgfake"
	tele "gopkg.in/telebot.v3"
)

type permissionAPIStub struct {
	watch               func(context.Context, func(helpers.AGYNativeStep) error) error
	mu                  sync.Mutex
	step                helpers.AGYNativeStep
	stepErr             error
	actionErr           error
	beforeDecisionReply func()
	reads               int
	decisions           []bool
	cancels             int
}

func (a *permissionAPIStub) Step(string, int) (helpers.AGYNativeStep, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.reads++
	step := a.step
	if step.Permission != nil {
		permission := *step.Permission
		step.Permission = &permission
	}
	return step, a.stepErr
}

func (a *permissionAPIStub) WatchStep(ctx context.Context, session string, index int, onStep func(helpers.AGYNativeStep) error) error {
	if a.watch != nil {
		return a.watch(ctx, onStep)
	}
	for {
		step, err := a.Step(session, index)
		if err != nil {
			return err
		}
		if err := onStep(step); err != nil {
			return err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(100 * time.Millisecond):
		}
	}
}

func (a *permissionAPIStub) Decide(_ string, _ helpers.AGYNativeStep, allow bool) error {
	a.mu.Lock()
	if a.actionErr != nil {
		err := a.actionErr
		a.mu.Unlock()
		return err
	}
	a.decisions = append(a.decisions, allow)
	a.step.Status = "CORTEX_STEP_STATUS_DONE"
	a.step.Permission = nil
	a.mu.Unlock()
	if a.beforeDecisionReply != nil {
		a.beforeDecisionReply()
	}
	return nil
}

func (a *permissionAPIStub) Cancel(string) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.actionErr != nil {
		return a.actionErr
	}
	a.cancels++
	a.step.Status = "CORTEX_STEP_STATUS_DONE"
	a.step.Permission = nil
	return nil
}

func newPermissionTest(t *testing.T) (*types.BotState, *tgfake.Server, *permissionAPIStub, helpers.HookPayload, injector.TmuxTarget) {
	t.Helper()
	return newPermissionTestAt(t, injector.TmuxTarget{PaneID: "%91", Socket: "/tmp/tg-cli-permission-unit.sock"})
}

func newPermissionTestAt(t *testing.T, target injector.TmuxTarget) (*types.BotState, *tgfake.Server, *permissionAPIStub, helpers.HookPayload, injector.TmuxTarget) {
	t.Helper()
	previousConfigDir := config.ConfigDir
	config.ConfigDir = t.TempDir()
	t.Cleanup(func() { config.ConfigDir = previousConfigDir })
	if err := config.SaveAppConfig(config.AppConfig{RichMaxRunes: 40000}); err != nil {
		t.Fatal(err)
	}
	server := tgfake.New(t)
	for _, method := range []string{"sendRichMessage", "sendMessage"} {
		server.On(method, func(map[string]interface{}) tgfake.Reply {
			return tgfake.Reply{Result: map[string]interface{}{"message_id": 9001}}
		})
	}
	bs := &types.BotState{
		Pages:           stores.NewPageCacheStore(),
		Bot:             server.Bot(t),
		SessionState:    stores.NewSessionStateStore(t.TempDir()),
		PendingWait:     stores.NewPendingWaitStore(),
		PendingMsgStore: stores.NewPendingMsgStore(),
		MessageQueue:    stores.NewSessionEventStore(),
	}
	p := helpers.HookPayload{
		SessionID: "native-session", TmuxTarget: injector.FormatTarget(target),
		ToolUseID: "native-tool", ToolName: "Bash", Index: 4,
		ToolInput: json.RawMessage(`{"command":"touch from-hook"}`),
	}
	bs.SessionState.Add(p.SessionID, p.TmuxTarget, t.TempDir(), "")
	bs.SessionState.SetBackend(p.SessionID, "agy")
	api := &permissionAPIStub{step: helpers.AGYNativeStep{
		TrajectoryID: "native-trajectory", Index: p.Index, ToolID: p.ToolUseID,
		Status: "CORTEX_STEP_STATUS_WAITING",
		Permission: &helpers.AGYNativePermission{
			Action: "unsandboxed", Target: "touch from-native", Description: "Create a native marker",
		},
	}}
	original := openAGYPermissionAPI
	openAGYPermissionAPI = func(got injector.TmuxTarget) (agyPermissionAPI, string, error) {
		if got != target {
			return nil, "", fmt.Errorf("wrong approval target: %+v", got)
		}
		return api, "1234", nil
	}
	t.Cleanup(func() { openAGYPermissionAPI = original })
	return bs, server, api, p, target
}

func waitPermissionTest(t *testing.T, condition func() bool) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for !condition() {
		if time.Now().After(deadline) {
			t.Fatal("approval condition was not reached")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func drainPermissionMessages(t *testing.T, bs *types.BotState, session string) {
	t.Helper()
	if err := bs.MessageQueue.Dispatch(session, "test:approval-drain", func() error { return nil }); err != nil {
		t.Fatal(err)
	}
}

func registerPermissionTest(t *testing.T, bs *types.BotState, api *permissionAPIStub, p helpers.HookPayload, target injector.TmuxTarget) stores.EntrySnapshot {
	t.Helper()
	id, err := registerAGYPermission(bs, p, "1234", api.step, &tele.Chat{ID: -1001}, 17, target)
	if err != nil || id == "" {
		t.Fatalf("register approval: id=%q err=%v", id, err)
	}
	drainPermissionMessages(t, bs, p.SessionID)
	snap, ok := bs.PendingWait.GetSnapshot(id)
	if !ok || snap.MsgID == 0 {
		t.Fatal("approval card was not sent")
	}
	return snap
}

func runPermissionObserver(t *testing.T, bs *types.BotState, p helpers.HookPayload, target injector.TmuxTarget) <-chan struct{} {
	t.Helper()
	done := make(chan struct{})
	go func() {
		defer close(done)
		observeAGYPermission(bs, p, &tele.Chat{ID: -1001}, 17, target)
	}()
	t.Cleanup(func() {
		bs.SessionState.Remove(p.SessionID)
		select {
		case <-done:
		case <-time.After(2 * time.Second):
			t.Error("approval observer did not stop after the session ended")
		}
		drainPermissionMessages(t, bs, p.SessionID)
	})
	return done
}

func TestWatchAGYPermissionWaitsForNativePolicy(t *testing.T) {
	bs, server, api, p, target := newPermissionTest(t)
	api.stepErr = helpers.ErrAGYStepUnavailable
	runPermissionObserver(t, bs, p, target)
	// Reproduce a policy result arriving after the former four-second window.
	time.Sleep(4200 * time.Millisecond)
	if len(bs.PendingWait.FindBySessionSnapshots(p.SessionID)) != 0 || server.Count("sendRichMessage") != 0 {
		t.Fatal("PreToolUse created an approval before native policy requested it")
	}
	api.mu.Lock()
	api.stepErr = nil
	api.mu.Unlock()
	waitPermissionTest(t, func() bool {
		snap, ok := bs.PendingWait.FindByTmuxTarget(p.TmuxTarget)
		return ok && snap.MsgID != 0
	})
	drainPermissionMessages(t, bs, p.SessionID)
	if n := server.Count("sendRichMessage"); n != 1 {
		t.Fatalf("got %d approval cards, want one", n)
	}
	call := server.Calls()[0]
	rich, ok := call.Params["rich_message"].(map[string]interface{})
	if !ok || rich["skip_entity_detection"] != true {
		t.Fatalf("approval did not disable rich entity detection: %+v", call.Params)
	}
	body := fmt.Sprint(rich["html"])
	for _, want := range []string{"touch from-native", "Create a native marker", "touch from-hook", "Action: unsandboxed"} {
		if !strings.Contains(body, want) {
			t.Errorf("approval body missing %q: %q", want, body)
		}
	}
	assertPermissionButtons(t, call.Params, `{"inline_keyboard":[[{"text":"Allow","callback_data":"\fperm|allow"},{"text":"Deny","callback_data":"\fperm|deny"}],[{"text":"❌ Cancel","callback_data":"\fperm|cancel"}]]}`)
	if fmt.Sprint(call.Params["message_thread_id"]) != "17" {
		t.Fatalf("approval sent to the wrong topic: %+v", call.Params)
	}
}

func TestWatchAGYPermissionNoCardForNativeGrantedTool(t *testing.T) {
	bs, server, api, p, target := newPermissionTest(t)
	api.step.Status, api.step.Permission = "CORTEX_STEP_STATUS_RUNNING", nil
	done := runPermissionObserver(t, bs, p, target)
	waitPermissionTest(t, func() bool {
		api.mu.Lock()
		defer api.mu.Unlock()
		return api.reads > 0
	})
	api.mu.Lock()
	api.step.Status, api.step.ToolID = "CORTEX_STEP_STATUS_DONE", ""
	api.mu.Unlock()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("completed native tool kept an approval observer")
	}
	if len(bs.PendingWait.FindBySessionSnapshots(p.SessionID)) != 0 || server.Count("sendRichMessage") != 0 {
		t.Fatal("native granted tool prompted again")
	}
}

func TestWatchAGYPermissionStopsAtNativeTerminalStep(t *testing.T) {
	for _, status := range []string{"DONE", "ERROR", "CANCELED"} {
		t.Run(status, func(t *testing.T) {
			bs, server, api, p, target := newPermissionTest(t)
			api.step.Status, api.step.Permission = "CORTEX_STEP_STATUS_RUNNING", nil
			done := runPermissionObserver(t, bs, p, target)
			waitPermissionTest(t, func() bool {
				api.mu.Lock()
				defer api.mu.Unlock()
				return api.reads > 0
			})
			select {
			case <-done:
				t.Fatal("running native tool lost its approval observer")
			default:
			}
			api.mu.Lock()
			readsBeforeTerminal := api.reads
			// Native terminal steps can retain the original tool call identity.
			api.step.Status = "CORTEX_STEP_STATUS_" + status
			api.mu.Unlock()
			terminalAt := time.Now()
			stopped := false
			select {
			case <-done:
				stopped = true
			case <-time.After(900 * time.Millisecond):
			}
			stopElapsed := time.Since(terminalAt)
			api.mu.Lock()
			readsAtStop := api.reads
			api.mu.Unlock()
			// Leave the session alive for two more observer ticks.
			time.Sleep(800 * time.Millisecond)
			api.mu.Lock()
			readsAfterWait, toolID := api.reads, api.step.ToolID
			api.mu.Unlock()
			drainPermissionMessages(t, bs, p.SessionID)
			pending := len(bs.PendingWait.FindBySessionSnapshots(p.SessionID))
			cards := server.Count("sendRichMessage")
			sessionMatches := agyPermissionSessionMatches(bs, p.SessionID, p.TmuxTarget)
			t.Logf("status=%s stopped=%v elapsed=%s reads=%d/%d/%d tool_id=%q session_matches=%v pending=%d cards=%d",
				status, stopped, stopElapsed, readsBeforeTerminal, readsAtStop, readsAfterWait, toolID, sessionMatches, pending, cards)
			if !stopped {
				t.Errorf("terminal native step kept an approval observer beyond two ticks")
			}
			if readsAfterWait != readsAtStop {
				t.Errorf("terminal native step was still polled: reads grew from %d to %d", readsAtStop, readsAfterWait)
			}
			if toolID != p.ToolUseID || !sessionMatches {
				t.Fatal("terminal observation changed the tool identity or ended the session")
			}
			if pending != 0 || cards != 0 {
				t.Fatal("terminal native tool created an approval")
			}
		})
	}
}

func TestWatchAGYPermissionStream(t *testing.T) {
	for _, mode := range []string{"reconnect", "session", "resolved"} {
		t.Run(mode, func(t *testing.T) {
			bs, server, api, p, target := newPermissionTest(t)
			waiting := api.step
			running := waiting
			running.Status, running.Permission = "CORTEX_STEP_STATUS_RUNNING", nil
			ready, answer := make(chan struct{}), make(chan struct{})
			release := make(chan struct{})
			defer close(release)
			attempts := 0
			api.watch = func(ctx context.Context, emit func(helpers.AGYNativeStep) error) error {
				attempts++
				if attempts == 1 {
					if err := emit(running); err != nil {
						return err
					}
					close(ready)
					if mode == "session" {
						select {
						case <-ctx.Done():
							return ctx.Err()
						case <-release:
							return helpers.ErrAGYApprovalExpired
						}
					}
					select {
					case <-ctx.Done():
						return ctx.Err()
					case <-time.After(1100 * time.Millisecond):
					}
					return errors.New("stream disconnected")
				}
				if err := emit(waiting); err != nil {
					return err
				}
				select {
				case <-ctx.Done():
					return ctx.Err()
				case <-release:
					return helpers.ErrAGYApprovalExpired
				case <-answer:
				}
				if err := emit(waiting); err != nil {
					return err
				}
				if err := emit(running); err != nil {
					return err
				}
				select {
				case <-ctx.Done():
					return ctx.Err()
				case <-release:
					return helpers.ErrAGYApprovalExpired
				}
			}
			done := runPermissionObserver(t, bs, p, target)
			select {
			case <-ready:
			case <-time.After(time.Second):
				t.Fatal("no initial step")
			}
			if mode == "session" {
				bs.SessionState.Remove(p.SessionID)
			} else {
				var snap *stores.EntrySnapshot
				waitPermissionTest(t, func() bool {
					snap, _ = bs.PendingWait.FindByTmuxTarget(p.TmuxTarget)
					return snap != nil && snap.MsgID != 0
				})
				if mode == "resolved" {
					if err := DecideAGYPermission(bs, *snap, "allow"); err != nil {
						t.Fatal(err)
					}
				} else {
					close(answer)
				}
			}
			select {
			case <-done:
			case <-time.After(2 * time.Second):
				t.Fatal("subscription did not stop")
			}
			drainPermissionMessages(t, bs, p.SessionID)
			cards, reads := 1, 0
			if mode == "session" {
				cards = 0
			}
			if mode == "resolved" {
				reads = 1
			}
			if attempts != 1+cards || api.reads != reads || server.Count("sendRichMessage") != cards ||
				server.Count("editMessageText") != cards {
				t.Fatalf("attempts=%d reads=%d methods=%v", attempts, api.reads, server.Methods())
			}
		})
	}
}

func TestWatchAGYPermissionNativeHandledFirst(t *testing.T) {
	bs, server, api, p, target := newPermissionTest(t)
	done := runPermissionObserver(t, bs, p, target)
	var snap *stores.EntrySnapshot
	waitPermissionTest(t, func() bool {
		snap, _ = bs.PendingWait.FindByTmuxTarget(p.TmuxTarget)
		return snap != nil && snap.MsgID != 0
	})
	api.mu.Lock()
	api.step.Status, api.step.Permission = "CORTEX_STEP_STATUS_RUNNING", nil
	api.mu.Unlock()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("native decision did not close the approval observer")
	}
	drainPermissionMessages(t, bs, p.SessionID)
	closed, _ := bs.PendingWait.GetSnapshot(snap.UUID)
	if !closed.Resolved || server.Count("editMessageText") != 1 {
		t.Fatal("native decision left the Telegram card active")
	}
	if err := DecideAGYPermission(bs, *snap, "allow"); !errors.Is(err, helpers.ErrAGYApprovalExpired) {
		t.Fatalf("old button returned %v, want expired", err)
	}
	if len(api.decisions) != 0 || api.cancels != 0 {
		t.Fatal("old button changed native state")
	}
	assertAGYFrozenPermission(t, server.Calls()[1].Params, *snap, "Allow", "Deny")
}

func TestDecideAGYPermissionOnce(t *testing.T) {
	for _, decision := range []string{"allow", "deny", "cancel"} {
		t.Run(decision, func(t *testing.T) {
			bs, server, api, p, target := newPermissionTest(t)
			snap := registerPermissionTest(t, bs, api, p, target)
			start := make(chan struct{})
			results := make(chan error, 2)
			for i := 0; i < 2; i++ {
				go func() {
					<-start
					results <- DecideAGYPermission(bs, snap, decision)
				}()
			}
			close(start)
			var succeeded int
			for i := 0; i < 2; i++ {
				if err := <-results; err == nil {
					succeeded++
				} else if !errors.Is(err, helpers.ErrAGYApprovalExpired) {
					t.Fatalf("decision error: %v", err)
				}
			}
			if succeeded != 1 {
				t.Fatalf("%d decisions succeeded, want one", succeeded)
			}
			if decision == "cancel" {
				if api.cancels != 1 || len(api.decisions) != 0 {
					t.Fatalf("cancel calls=%d, decisions=%v", api.cancels, api.decisions)
				}
			} else if len(api.decisions) != 1 || api.decisions[0] != (decision == "allow") || api.cancels != 0 {
				t.Fatalf("cancel calls=%d, decisions=%v", api.cancels, api.decisions)
			}
			drainPermissionMessages(t, bs, p.SessionID)
			if server.Count("editMessageText") != 1 {
				t.Fatal("approval was not frozen exactly once")
			}
			labels := map[string][]string{
				"allow":  {"✅ Allow", "Deny"},
				"deny":   {"Allow", "✅ Deny"},
				"cancel": {"❌ Cancelled"},
			}
			assertAGYFrozenPermission(t, server.Calls()[1].Params, snap, labels[decision]...)
		})
	}
}

func TestInterruptAGYUsesNativeCancelForApproval(t *testing.T) {
	target, keys := newAGYInterruptPane(t, agyInterruptCompacting)
	bs, _, api, p, _ := newPermissionTestAt(t, target)
	snap := registerPermissionTest(t, bs, api, p, target)
	interrupted, err := InterruptAGY(bs, target)
	if err != nil || !interrupted || api.cancels != 1 || len(api.decisions) != 0 {
		t.Fatalf("interrupt=%v err=%v cancels=%d decisions=%v", interrupted, err, api.cancels, api.decisions)
	}
	current, _ := bs.PendingWait.GetSnapshot(snap.UUID)
	if !current.Resolved {
		t.Fatal("native cancellation left the approval active")
	}
	drainPermissionMessages(t, bs, p.SessionID)
	assertAGYInterruptKeys(t, target, keys, "")
}

const agyInterruptComposer = "────────────────────\n>\n────────────────────\n"
const agyInterruptCompacting = "⣽  Compacting conversation… (0s · esc to cancel)\n" +
	agyInterruptComposer + "esc to cancel    DeepSeek Flash\n"

func TestInterruptAGYChecksCurrentComposer(t *testing.T) {
	for _, tc := range []struct {
		name, screen, keys string
	}{
		{"compacting", agyInterruptCompacting, "\x1b"},
		{"working", "⣷  Generating...\n" + agyInterruptComposer + "esc to cancel    DeepSeek Flash\n", "\x1b"},
		{"idle after historical compaction", "⣽  Compacting conversation… (0s · esc to cancel)\n\n" +
			agyInterruptComposer + "? for shortcuts    DeepSeek Flash\n", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			target, keys := newAGYInterruptPane(t, tc.screen)
			bs := &types.BotState{PendingWait: stores.NewPendingWaitStore()}
			interrupted, err := InterruptAGY(bs, target)
			if err != nil || interrupted != (tc.keys != "") {
				t.Fatalf("interrupt=%v, err=%v, want input %q", interrupted, err, tc.keys)
			}
			assertAGYInterruptKeys(t, target, keys, tc.keys)
		})
	}
}

func newAGYInterruptPane(t *testing.T, screen string) (injector.TmuxTarget, string) {
	t.Helper()
	dir := t.TempDir()
	socket, keys := filepath.Join(dir, "tmux.sock"), filepath.Join(dir, "keys")
	recorder, screenPath := filepath.Join(dir, "agy"), filepath.Join(dir, "screen")
	cat, err := exec.LookPath("cat")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(cat, recorder); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(screenPath, []byte(strings.ReplaceAll(screen, "\n", "\r\n")), 0600); err != nil {
		t.Fatal(err)
	}
	out, err := exec.Command("tmux", "-u", "-S", socket, "-f", "/dev/null", "new-session", "-d", "-x", "100", "-y", "20",
		"-P", "-F", "#{pane_id}", "sh", "-c", `stty raw -echo && "$1" "$2" && exec "$1" > "$3"`,
		"record-keys", recorder, screenPath, keys).CombinedOutput()
	if err != nil {
		t.Fatalf("start isolated AGY interrupt recorder: %v: %s", err, out)
	}
	t.Cleanup(func() { _ = exec.Command("tmux", "-S", socket, "kill-server").Run() })
	target := injector.TmuxTarget{PaneID: strings.TrimSpace(string(out)), Socket: socket}
	waitPermissionTest(t, func() bool { return helpers.GetPaneCommand(injector.FormatTarget(target)) == "agy" })
	return target, keys
}

func assertAGYInterruptKeys(t *testing.T, target injector.TmuxTarget, keysPath, want string) {
	t.Helper()
	// A marker after the interrupt makes the absence or count of Escape bytes observable.
	const marker = "end of samples"
	if err := injector.SendKeys(target, "-l", "--", marker); err != nil {
		t.Fatal(err)
	}
	var keys []byte
	waitPermissionTest(t, func() bool {
		var err error
		keys, err = os.ReadFile(keysPath)
		if err != nil {
			t.Fatal(err)
		}
		return strings.HasSuffix(string(keys), marker)
	})
	if string(keys) != want+marker {
		t.Fatalf("interruption sent %q (% x), want %q before marker", strings.TrimSuffix(string(keys), marker), keys, want)
	}
}

func TestDecideAGYPermissionRejectsChangedNativeIdentity(t *testing.T) {
	for _, change := range []string{"process", "process before connection", "connection", "environment", "session", "trajectory", "step", "tool", "resource", "handled", "gone"} {
		t.Run(change, func(t *testing.T) {
			bs, server, api, p, target := newPermissionTest(t)
			snap := registerPermissionTest(t, bs, api, p, target)
			switch change {
			case "process":
				openAGYPermissionAPI = func(injector.TmuxTarget) (agyPermissionAPI, string, error) { return api, "5678", nil }
			case "process before connection":
				openAGYPermissionAPI = func(injector.TmuxTarget) (agyPermissionAPI, string, error) {
					return nil, "5678", errors.New("native HTTP port is not available")
				}
			case "connection":
				openAGYPermissionAPI = func(injector.TmuxTarget) (agyPermissionAPI, string, error) {
					return nil, "1234", helpers.ErrAGYNoConnection
				}
			case "environment":
				openAGYPermissionAPI = func(injector.TmuxTarget) (agyPermissionAPI, string, error) {
					return nil, "", fmt.Errorf("%w: the native process disappeared while reading its environment", helpers.ErrAGYApprovalExpired)
				}
			case "session":
				bs.SessionState.Add("another-session", p.TmuxTarget, t.TempDir(), "")
			case "trajectory":
				api.step.TrajectoryID = "another-trajectory"
			case "step":
				api.step.Index++
			case "tool":
				api.step.ToolID = "another-tool"
			case "resource":
				api.step.Permission.Target = "another-resource"
			case "handled":
				api.step.Status, api.step.ToolID, api.step.Permission = "CORTEX_STEP_STATUS_DONE", "", nil
			case "gone":
				api.stepErr = helpers.ErrAGYStepUnavailable
			}
			if err := DecideAGYPermission(bs, snap, "allow"); !errors.Is(err, helpers.ErrAGYApprovalExpired) {
				t.Fatalf("changed %s returned %v, want expired", change, err)
			}
			if err := DecideAGYPermission(bs, snap, "allow"); !errors.Is(err, helpers.ErrAGYApprovalExpired) {
				t.Fatalf("replayed %s returned %v, want expired", change, err)
			}
			drainPermissionMessages(t, bs, p.SessionID)
			closed, _ := bs.PendingWait.GetSnapshot(snap.UUID)
			if !closed.Resolved || server.Count("editMessageText") != 1 || len(api.decisions) != 0 || api.cancels != 0 {
				t.Fatal("stale card was not frozen without a native mutation")
			}
			assertAGYFrozenPermission(t, server.Calls()[1].Params, snap, "❌ Cancelled")
		})
	}
}

func TestDecideAGYPermissionAPIErrorKeepsRetryableCard(t *testing.T) {
	bs, _, api, p, target := newPermissionTest(t)
	snap := registerPermissionTest(t, bs, api, p, target)
	api.actionErr = errors.New("native API request failed")
	if err := DecideAGYPermission(bs, snap, "allow"); err == nil || !strings.Contains(err.Error(), "native API request failed") {
		t.Fatalf("callback lost the actionable API error: %v", err)
	}
	current, _ := bs.PendingWait.GetSnapshot(snap.UUID)
	if current.Resolved {
		t.Fatal("failed request closed the retryable approval")
	}
	api.actionErr = nil
	if err := DecideAGYPermission(bs, snap, "allow"); err != nil {
		t.Fatal(err)
	}
	drainPermissionMessages(t, bs, p.SessionID)
	if len(api.decisions) != 1 {
		t.Fatalf("got %d native decisions after retry", len(api.decisions))
	}
}

func TestWatchAGYPermissionWithoutConnectionIsSilent(t *testing.T) {
	bs, server, _, p, target := newPermissionTest(t)
	openAGYPermissionAPI = func(injector.TmuxTarget) (agyPermissionAPI, string, error) {
		return nil, "", helpers.ErrAGYNoConnection
	}
	for _, toolID := range []string{"first-tool", "second-tool"} {
		p.ToolUseID = toolID
		observeAGYPermission(bs, p, &tele.Chat{ID: -1001}, 17, target)
	}
	drainPermissionMessages(t, bs, p.SessionID)
	if server.Count("sendRichMessage") != 0 || len(bs.PendingWait.FindBySessionSnapshots(p.SessionID)) != 0 {
		t.Fatal("a tool without a native connection created a Telegram message or pending approval")
	}
}

func TestWatchAGYPermissionCardSendFailureLeavesNoPendingCard(t *testing.T) {
	bs, server, _, p, target := newPermissionTest(t)
	reject := func(map[string]interface{}) tgfake.Reply {
		return tgfake.Reply{Err: "Bad Request: invalid approval topic"}
	}
	server.On("sendRichMessage", reject)
	server.On("sendMessage", reject)
	done := runPermissionObserver(t, bs, p, target)
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("observer kept waiting after Telegram rejected the card")
	}
	drainPermissionMessages(t, bs, p.SessionID)
	if server.Count("sendRichMessage") != 1 || server.Count("sendMessage") != 1 || len(bs.PendingWait.FindBySessionSnapshots(p.SessionID)) != 0 {
		t.Fatal("rejected card left pending state or retried either send method")
	}
}

func TestWatchAGYPermissionAPIErrorIsSilentAndRecovers(t *testing.T) {
	bs, server, api, p, target := newPermissionTest(t)
	api.stepErr = errors.New("native API response unavailable")
	runPermissionObserver(t, bs, p, target)
	waitPermissionTest(t, func() bool {
		api.mu.Lock()
		defer api.mu.Unlock()
		return api.reads >= 3
	})
	drainPermissionMessages(t, bs, p.SessionID)
	if server.Count("sendRichMessage") != 0 {
		t.Fatal("observer sent a Telegram message while native queries failed")
	}
	api.mu.Lock()
	api.stepErr = nil
	api.mu.Unlock()
	waitPermissionTest(t, func() bool {
		snap, ok := bs.PendingWait.FindByTmuxTarget(p.TmuxTarget)
		return ok && snap.MsgID != 0
	})
	drainPermissionMessages(t, bs, p.SessionID)
	if server.Count("sendRichMessage") != 1 {
		t.Fatal("recovered API did not deliver exactly one native approval")
	}
}

func assertAGYFrozenPermission(t *testing.T, params map[string]interface{}, snap stores.EntrySnapshot, labels ...string) {
	t.Helper()
	if fmt.Sprint(params["message_id"]) != fmt.Sprint(snap.MsgID) || fmt.Sprint(params["chat_id"]) != fmt.Sprint(snap.ChatID) {
		t.Fatalf("freeze edit changed message coordinates: %+v", params)
	}
	if rich, ok := params["rich_message"].(map[string]interface{}); ok {
		if rich["html"] != helpers.FinalizeRichHTMLWithID(snap.MsgText, 0) || rich["skip_entity_detection"] != true {
			t.Fatalf("freeze edit changed rich content: %+v", rich)
		}
	} else if params["text"] != snap.MsgText || params["parse_mode"] != "HTML" {
		t.Fatalf("freeze edit changed legacy content: %+v", params)
	}
	want := `{"inline_keyboard":[[{"text":"❌ Cancelled","callback_data":"\fperm|noop"}]]}`
	if len(labels) == 2 {
		want = fmt.Sprintf(`{"inline_keyboard":[[{"text":%q,"callback_data":"\fperm|allow"},{"text":%q,"callback_data":"\fperm|deny"}]]}`, labels[0], labels[1])
	}
	assertPermissionButtons(t, params, want)
}

func TestFinalAGYPermissionHookUsesMatchingNativeResult(t *testing.T) {
	for _, tc := range []struct {
		name    string
		results []helpers.AGYCompletedPermission
		labels  []string
	}{
		{"allow", []helpers.AGYCompletedPermission{{Resource: helpers.AGYPermissionResource{Action: "unsandboxed", Target: "touch from-native"}, Allow: true}}, []string{"✅ Allow", "Deny"}},
		{"deny", []helpers.AGYCompletedPermission{{Resource: helpers.AGYPermissionResource{Action: "unsandboxed", Target: "touch from-native"}, Allow: false}}, []string{"Allow", "✅ Deny"}},
		{"ambiguous cancellation", nil, []string{"Allow", "Deny"}},
		{"other resource", []helpers.AGYCompletedPermission{{Resource: helpers.AGYPermissionResource{Action: "unsandboxed", Target: "touch elsewhere"}, Allow: false}}, []string{"Allow", "Deny"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			bs, server, api, p, target := newPermissionTest(t)
			snap := registerPermissionTest(t, bs, api, p, target)
			api.step.Status, api.step.Permission = "CORTEX_STEP_STATUS_CANCELED", nil
			api.step.CompletedPermissions = tc.results
			finishAGYPermission(bs, p.SessionID, p.ToolUseID)
			waitPermissionTest(t, func() bool { return server.Count("editMessageText") == 1 })
			drainPermissionMessages(t, bs, p.SessionID)
			assertAGYFrozenPermission(t, server.Calls()[1].Params, snap, tc.labels...)
			if len(api.decisions) != 0 || api.cancels != 0 {
				t.Fatal("terminal Hook mutated native state")
			}
		})
	}
}

func TestFinalAGYPermissionHookDoesNotStealButtonResult(t *testing.T) {
	bs, server, api, p, target := newPermissionTest(t)
	snap := registerPermissionTest(t, bs, api, p, target)
	actionStarted, releaseAction := make(chan struct{}), make(chan struct{})
	defer func() {
		select {
		case <-releaseAction:
		default:
			close(releaseAction)
		}
	}()
	api.beforeDecisionReply = func() {
		close(actionStarted)
		<-releaseAction
	}
	decided := make(chan error, 1)
	go func() { decided <- DecideAGYPermission(bs, snap, "deny") }()
	select {
	case <-actionStarted:
	case <-time.After(time.Second):
		t.Fatal("button did not reach the native action")
	}
	hookReturned := make(chan struct{})
	go func() {
		finishAGYPermission(bs, p.SessionID, p.ToolUseID)
		close(hookReturned)
	}()
	select {
	case <-hookReturned:
	case <-time.After(time.Second):
		t.Fatal("terminal Hook blocked behind native action")
	}
	waitPermissionTest(t, func() bool {
		api.mu.Lock()
		defer api.mu.Unlock()
		return api.reads == 2
	})
	if current, _ := bs.PendingWait.GetSnapshot(snap.UUID); current.Resolved {
		t.Fatal("terminal Hook stole the decision")
	}
	close(releaseAction)
	if err := <-decided; err != nil {
		t.Fatalf("valid native button lost its result: %v", err)
	}
	drainPermissionMessages(t, bs, p.SessionID)
	if server.Count("editMessageText") != 1 || len(api.decisions) != 1 || api.decisions[0] {
		t.Fatal("competing terminal Hook changed the decision or edit count")
	}
	assertAGYFrozenPermission(t, server.Calls()[1].Params, snap, "Allow", "✅ Deny")
}

func TestAGYPermissionEarlyDecisionFreezesRichWithLegacyFallback(t *testing.T) {
	bs, server, api, p, target := newPermissionTest(t)
	server.On("sendRichMessage", func(_ map[string]interface{}) tgfake.Reply {
		snap, ok := bs.PendingWait.FindByTmuxTarget(p.TmuxTarget)
		if !ok || snap.MsgID != 0 {
			t.Error("pending approval was not visible before send receipt")
		} else if err := DecideAGYPermission(bs, *snap, "allow"); err != nil {
			t.Errorf("early native decision: %v", err)
		}
		return tgfake.Reply{Result: map[string]interface{}{"message_id": 9001, "chat": map[string]interface{}{"id": -1001}}}
	})
	server.On("editMessageText", func(params map[string]interface{}) tgfake.Reply {
		if params["rich_message"] != nil {
			return tgfake.Reply{Err: "Bad Request: can't parse rich message"}
		}
		return tgfake.Reply{Result: map[string]interface{}{"message_id": 9001, "chat": map[string]interface{}{"id": -1001}}}
	})
	snap := registerPermissionTest(t, bs, api, p, target)
	waitPermissionTest(t, func() bool { return server.Count("editMessageText") >= 2 })
	drainPermissionMessages(t, bs, p.SessionID)
	calls := server.Calls()
	if len(calls) != 3 || calls[1].Method != "editMessageText" || calls[2].Method != "editMessageText" || len(api.decisions) != 1 {
		t.Fatalf("early decision reached unexpected methods: %v", server.Methods())
	}
	for _, call := range calls[1:] {
		assertAGYFrozenPermission(t, call.Params, snap, "✅ Allow", "Deny")
	}
}

func assertPermissionButtons(t *testing.T, params map[string]interface{}, wantJSON string) {
	t.Helper()
	type button struct {
		Text         string `json:"text"`
		CallbackData string `json:"callback_data"`
	}
	var got, want struct {
		Rows [][]button `json:"inline_keyboard"`
	}
	if err := json.Unmarshal([]byte(wantJSON), &want); err != nil {
		t.Fatalf("decode expected approval keyboard: %v", err)
	}
	var gotJSON []byte
	switch markup := params["reply_markup"].(type) {
	case map[string]interface{}:
		var err error
		gotJSON, err = json.Marshal(markup)
		if err != nil {
			t.Fatalf("encode rich approval keyboard: %v", err)
		}
	case string:
		gotJSON = []byte(markup)
	default:
		t.Fatalf("unexpected approval keyboard type: %T", markup)
	}
	if err := json.Unmarshal(gotJSON, &got); err != nil {
		t.Fatalf("decode approval keyboard: %v", err)
	}
	if len(got.Rows) != len(want.Rows) {
		t.Fatalf("approval keyboard has %d rows, want %d", len(got.Rows), len(want.Rows))
	}
	for rowIndex, wantRow := range want.Rows {
		gotRow := got.Rows[rowIndex]
		if len(gotRow) != len(wantRow) {
			t.Fatalf("approval keyboard row %d has %d buttons, want %d", rowIndex, len(gotRow), len(wantRow))
		}
		for buttonIndex, wantButton := range wantRow {
			if gotButton := gotRow[buttonIndex]; gotButton != wantButton {
				t.Errorf("approval keyboard row %d button %d = %+v, want %+v", rowIndex, buttonIndex, gotButton, wantButton)
			}
		}
	}
}

func TestAGYPermissionCardFallback(t *testing.T) {
	bs, server, api, p, target := newPermissionTest(t)
	p.CWD, p.Project = "/stale/path", "Project<&"
	if err := bs.SessionState.RegisterAGY(p.SessionID, p.TmuxTarget, "/current/CWD<&", ""); err != nil {
		t.Fatal(err)
	}
	bs.SessionState.SetName(p.SessionID, "card-agent")
	p.ToolInput = json.RawMessage(`{"toolSummary":"Check <path>","BypassSandbox":true}`)
	server.On("sendRichMessage", func(map[string]interface{}) tgfake.Reply {
		return tgfake.Reply{Err: "Bad Request: chat does not support rich messages"}
	})
	snap := registerPermissionTest(t, bs, api, p, target)
	calls := server.Calls()
	if len(calls) != 2 || calls[0].Method != "sendRichMessage" || calls[1].Method != "sendMessage" {
		t.Fatalf("unexpected approval fallback methods: %v", server.Methods())
	}
	legacy := calls[1].Params
	if legacy["text"] != snap.MsgText || legacy["parse_mode"] != "HTML" || fmt.Sprint(legacy["message_thread_id"]) != "17" || snap.Rich {
		t.Fatalf("fallback changed body, format, or routing: %+v", legacy)
	}
	assertPermissionButtons(t, legacy, `{"inline_keyboard":[[{"text":"Allow","callback_data":"\fperm|allow"},{"text":"Deny","callback_data":"\fperm|deny"}],[{"text":"❌ Cancel","callback_data":"\fperm|cancel"}]]}`)
	for _, want := range []string{"card-agent", "CWD&lt;&amp;", "agy", "Check &lt;path&gt;", "command: touch from-native", "BypassSandbox: true"} {
		if !strings.Contains(snap.MsgText, want) {
			t.Errorf("approval body missing %q: %q", want, snap.MsgText)
		}
	}
	if strings.Count(snap.MsgText, "touch from-native") != 1 || strings.Contains(snap.MsgText, p.CWD) {
		t.Errorf("approval used duplicate native target or stale cwd: %q", snap.MsgText)
	}
}

func TestAGYPermissionCardPublishesPagesBeforeDeferredEdit(t *testing.T) {
	bs, server, api, p, target := newPermissionTest(t)
	p.ToolInput, _ = json.Marshal(map[string]string{"command": strings.Repeat("界🛠<&", 6000)})
	seen := make(chan stores.EntrySnapshot, 1)
	server.On("sendRichMessage", func(map[string]interface{}) tgfake.Reply {
		snap, ok := bs.PendingWait.FindByTmuxTarget(p.TmuxTarget)
		if !ok {
			return tgfake.Reply{Err: "Bad Request: missing pending entry"}
		}
		bs.PendingWait.ResolveIfUnresolved(snap.UUID, stores.WaitEvent{Type: "cancel"})
		bs.PendingMsgStore.EditOrDefer(snap.UUID, func(msgID int, chatID int64, body string, _ int) {
			published, _ := bs.PendingWait.GetSnapshot(snap.UUID)
			page, ok := bs.Pages.Get(chatID, msgID)
			if published.MsgID != msgID || published.MsgText != body || !ok || len(page.PermRows) != 2 {
				published.MsgID = 0
			}
			seen <- published
		})
		return tgfake.Reply{Result: map[string]interface{}{"message_id": 9001, "chat": map[string]interface{}{"id": -1001}}}
	})
	snap := registerPermissionTest(t, bs, api, p, target)
	select {
	case published := <-seen:
		if !published.Rich || !published.Resolved || published.MsgID != snap.MsgID {
			t.Fatalf("deferred edit saw unpublished state: %+v", published)
		}
	case <-time.After(time.Second):
		t.Fatal("send did not drain deferred edit")
	}
	page, ok := bs.Pages.Get(snap.ChatID, snap.MsgID)
	if !ok || !page.Rich || page.Event != "PermissionRequest" || page.CurrentPage != 1 || len(page.Chunks) < 2 || len(page.PermRows) != 2 {
		t.Fatalf("missing paginated approval state: %+v", page)
	}
	if snap.MsgText != page.Chunks[0]+fmt.Sprintf("\n\n📄 1/%d", len(page.Chunks)) {
		t.Fatal("stored first page differs from the logical sent body")
	}
	for _, chunk := range page.Chunks {
		if utf8.RuneCountInString(chunk) > 29952 || !utf8.ValidString(chunk) {
			t.Fatal("approval page exceeded its body budget or split a Unicode rune")
		}
		if strings.Contains(strings.NewReplacer("&amp;", "", "&lt;", "", "&gt;", "").Replace(chunk), "&") {
			t.Fatal("approval page split an escaped entity")
		}
	}
	var recovered strings.Builder
	for i, chunk := range page.Chunks {
		recovered.WriteString(chunk)
		text := helpers.FinalizeRichHTML(chunk + fmt.Sprintf("\n\n📄 %d/%d", i+1, len(page.Chunks)))
		if len(text) > 32000 || utf8.RuneCountInString(text) > 30000 {
			t.Fatalf("final approval page %d exceeds its budget", i+1)
		}
	}
	if page.Source == nil || recovered.String() != page.Source.Raw {
		t.Fatal("approval chunks did not retain the complete source")
	}
}

func TestAGYPermissionLongCardFallsBackBeforePublishing(t *testing.T) {
	bs, server, api, p, target := newPermissionTest(t)
	command := strings.Repeat(strings.Repeat("审批<&>", 72)+"\n\n", 48) + "approval-tail"
	p.ToolInput, _ = json.Marshal(map[string]string{"command": command})
	server.On("sendRichMessage", func(map[string]interface{}) tgfake.Reply {
		return tgfake.Reply{Err: "Bad Request: chat does not support rich messages"}
	})
	snap := registerPermissionTest(t, bs, api, p, target)
	page, ok := bs.Pages.Get(snap.ChatID, snap.MsgID)
	if !ok || page.Rich || snap.Rich || page.Source == nil || len(page.Chunks) < 2 || page.CurrentPage != 1 {
		t.Fatalf("actual legacy approval was not published: rich=%v", snap.Rich)
	}
	calls := server.Calls()
	if len(calls) != 2 || calls[1].Method != "sendMessage" || calls[1].Params["text"] != snap.MsgText {
		t.Fatalf("fallback did not publish the accepted body: %v", server.Methods())
	}
	for i := 2; i <= len(page.Chunks); i++ {
		if err := helpers.NavigatePermissionPage(bs, snap.MsgID, page, i); err != nil {
			t.Fatal(err)
		}
	}
	calls = server.Calls()
	for i, call := range calls[1:] {
		body, _ := call.Params["text"].(string)
		if body == "" || utf8.RuneCountInString(body) > 4096 || call.Params["parse_mode"] != "HTML" ||
			strings.Contains(body, "<details>") || strings.Contains(body, "<br>") {
			t.Fatalf("approval page %d was not bounded legacy HTML", i+1)
		}
	}
	if !strings.Contains(fmt.Sprint(calls[len(calls)-1].Params["text"]), "approval-tail") {
		t.Fatal("last legacy approval page lost its command tail")
	}
	if err := DecideAGYPermission(bs, snap, "deny"); err != nil {
		t.Fatal(err)
	}
	drainPermissionMessages(t, bs, snap.SessionID)
	calls = server.Calls()
	if len(api.decisions) != 1 || api.decisions[0] || calls[len(calls)-1].Params["text"] != calls[len(calls)-2].Params["text"] {
		t.Fatal("native denial failed to freeze the current legacy page exactly once")
	}
}

func TestAGYPermissionPagesKeepNativeDecisionOnEveryPage(t *testing.T) {
	bs, server, api, p, target := newPermissionTest(t)
	p.ToolInput, _ = json.Marshal(map[string]string{"command": strings.Repeat("界🛠<&", 6000)})
	snap := registerPermissionTest(t, bs, api, p, target)
	page, ok := bs.Pages.Get(snap.ChatID, snap.MsgID)
	if !ok || !page.MatchesPermissionPage(snap.ChatID, snap.TopicID, snap.SessionID) {
		t.Fatalf("missing approval page coordinates: %+v", page)
	}
	if err := helpers.NavigatePermissionPage(bs, snap.MsgID, page, 2); err != nil {
		t.Fatal(err)
	}
	if err := DecideAGYPermission(bs, snap, "deny"); err != nil {
		t.Fatal(err)
	}
	if err := helpers.NavigatePermissionPage(bs, snap.MsgID, page, 1); err != nil {
		t.Fatal(err)
	}
	calls := server.Calls()
	if len(calls) != 4 || len(api.decisions) != 1 || api.decisions[0] {
		t.Fatalf("unexpected page edits or native denial: calls=%v decisions=%v", server.Methods(), api.decisions)
	}
	if fmt.Sprint(calls[1].Params["rich_message"]) != fmt.Sprint(calls[2].Params["rich_message"]) {
		t.Fatal("native decision replaced the page being viewed")
	}
	for _, call := range calls[2:] {
		if fmt.Sprint(call.Params["message_id"]) != fmt.Sprint(snap.MsgID) || fmt.Sprint(call.Params["chat_id"]) != fmt.Sprint(snap.ChatID) {
			t.Fatalf("native denial edited a different message: %+v", call.Params)
		}
		raw, _ := json.Marshal(call.Params["reply_markup"])
		var markup tele.ReplyMarkup
		if err := json.Unmarshal(raw, &markup); err != nil {
			t.Fatal(err)
		}
		rows := markup.InlineKeyboard
		if len(rows) != 2 || len(rows[0]) != 2 || rows[0][0].Text != "Allow" || rows[0][1].Text != "✅ Deny" {
			t.Fatalf("native denial did not preserve the frozen controls and navigation: %s", raw)
		}
	}
}

func TestAGYPermissionFreezeQueuedBeforeOtherChatSendsSameMessageID(t *testing.T) {
	bs, server, api, p, target := newPermissionTest(t)
	p.ToolInput, _ = json.Marshal(map[string]string{"command": strings.Repeat("native first ", 3000) + "native last"})
	snap := registerPermissionTest(t, bs, api, p, target)
	page, ok := bs.Pages.Get(snap.ChatID, snap.MsgID)
	if !ok || len(page.Chunks) < 2 {
		t.Fatalf("missing paginated native approval: %+v", page)
	}
	lastPage := len(page.Chunks)
	if err := helpers.NavigatePermissionPage(bs, snap.MsgID, page, lastPage); err != nil {
		t.Fatal(err)
	}
	before := server.Calls()[1]
	const otherChatID, otherSession, otherUUID = -1002, "other-session", "other-approval"
	func() {
		release := make(chan struct{})
		defer close(release)
		bs.MessageQueue.DispatchAsync(snap.SessionID, "test:hold-before-freeze", func() error {
			<-release
			return nil
		})
		if err := DecideAGYPermission(bs, snap, "deny"); err != nil {
			t.Fatal(err)
		}
		bs.PendingWait.Register(&stores.PendingWaitEntry{UUID: otherUUID})
		err := bs.MessageQueue.Dispatch(otherSession, "test:second-approval-send", func() error {
			result := sendPermissionCard(bs, otherSession, otherUUID, &tele.Chat{ID: otherChatID}, 18, notify.PermissionData{
				ToolName:  "Bash",
				ToolInput: map[string]interface{}{"command": strings.Repeat("other first ", 3000) + "other last"},
			}, "")
			if result.MainErr != nil {
				return result.MainErr
			}
			if result.ChatID != otherChatID || result.MsgID != snap.MsgID {
				return fmt.Errorf("second approval sent to chat %d message %d", result.ChatID, result.MsgID)
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
		if server.Count("editMessageText") != 1 {
			t.Fatalf("freeze edited before the later send: %v", server.Methods())
		}
	}()
	drainPermissionMessages(t, bs, snap.SessionID)

	calls := server.Calls()
	if len(calls) != 4 || calls[2].Method != "sendRichMessage" || calls[3].Method != "editMessageText" {
		t.Fatalf("expected navigation, later send and then FIFO freeze: %v", server.Methods())
	}
	freeze := calls[3].Params
	if fmt.Sprint(freeze["chat_id"]) != fmt.Sprint(snap.ChatID) ||
		fmt.Sprint(freeze["message_id"]) != fmt.Sprint(snap.MsgID) ||
		fmt.Sprint(freeze["rich_message"]) != fmt.Sprint(before.Params["rich_message"]) ||
		!strings.Contains(fmt.Sprint(freeze["rich_message"]), "native last") {
		t.Fatalf("freeze did not keep the native approval's last page: %+v", freeze)
	}
	raw, err := json.Marshal(freeze["reply_markup"])
	if err != nil {
		t.Fatal(err)
	}
	var markup tele.ReplyMarkup
	if err := json.Unmarshal(raw, &markup); err != nil {
		t.Fatal(err)
	}
	rows := markup.InlineKeyboard
	if len(rows) != 2 || len(rows[0]) != 2 || rows[0][1].Text != "✅ Deny" ||
		len(rows[1]) != 2 || rows[1][0].Text != "◀️" || rows[1][1].Text != fmt.Sprintf("%d/%d", lastPage, lastPage) {
		t.Fatalf("freeze did not keep decision and navigation: %s", raw)
	}
	other, ok := bs.Pages.Get(otherChatID, snap.MsgID)
	if !ok || len(other.Chunks) < 2 || other.CurrentPage != 1 || other.PermRows[0][1].Text != "Deny" {
		t.Fatalf("native freeze changed the later approval: %+v", other)
	}
	if err := helpers.NavigatePermissionPage(bs, snap.MsgID, other, len(other.Chunks)); err != nil {
		t.Fatal(err)
	}
	after := server.Calls()[4].Params
	if fmt.Sprint(after["chat_id"]) != fmt.Sprint(otherChatID) ||
		fmt.Sprint(after["message_id"]) != fmt.Sprint(snap.MsgID) ||
		!strings.Contains(fmt.Sprint(after["rich_message"]), "other last") {
		t.Fatalf("later approval did not navigate to its own last page: %+v", after)
	}
}

func TestPermissionCardKeepsCCSuggestion(t *testing.T) {
	bs, server, _, p, _ := newPermissionTest(t)
	bs.PendingWait.Register(&stores.PendingWaitEntry{UUID: "cc"})
	err := bs.MessageQueue.Dispatch(p.SessionID, "test:cc-permission", func() error {
		result := sendPermissionCard(bs, p.SessionID, "cc", &tele.Chat{ID: -1001}, 17, notify.PermissionData{
			ToolName:       "Bash",
			SuggestionDesc: "Match command prefix",
		}, "Always Allow")
		return result.MainErr
	})
	if err != nil {
		t.Fatal(err)
	}
	calls := server.Calls()
	if len(calls) != 1 || calls[0].Method != "sendRichMessage" {
		t.Fatalf("unexpected approval methods: %v", server.Methods())
	}
	assertPermissionButtons(t, calls[0].Params, `{"inline_keyboard":[[{"text":"Allow","callback_data":"\fperm|allow"},{"text":"Deny","callback_data":"\fperm|deny"}],[{"text":"Always Allow","callback_data":"\fperm|sAll"}],[{"text":"❌ Cancel","callback_data":"\fperm|cancel"}]]}`)
	if !strings.Contains(fmt.Sprint(calls[0].Params["rich_message"]), "Match command prefix") {
		t.Fatal("CC approval lost its suggested scope")
	}
}

func TestPermissionLastPagePreservesLiteralArchiveMarker(t *testing.T) {
	bs, server, _, p, _ := newPermissionTest(t)
	bs.PendingWait.Register(&stores.PendingWaitEntry{UUID: "cc"})
	const marker = "literal-START-tgcli-archive-id-literal-END"
	input := strings.Repeat("中文审批通过占位文字 <&>\n\n", 900) + marker
	result := sendPermissionCard(bs, p.SessionID, "cc", &tele.Chat{ID: -1001}, 17, notify.PermissionData{
		ToolName:  "Bash",
		ToolInput: map[string]interface{}{"command": input},
	}, "")
	if result.MainErr != nil {
		t.Fatal(result.MainErr)
	}
	page, ok := bs.Pages.Get(result.ChatID, result.MsgID)
	if !ok || len(page.Chunks) < 2 || page.Source == nil || !strings.Contains(page.Source.Raw, marker) {
		t.Fatal("expected the literal marker in the source of a multi-page permission card")
	}
	if err := helpers.NavigatePermissionPage(bs, result.MsgID, page, len(page.Chunks)); err != nil {
		t.Fatal(err)
	}
	calls := server.Calls()
	if len(calls) != 2 || calls[0].Method != "sendRichMessage" || calls[1].Method != "editMessageText" {
		t.Fatalf("expected send and final page edit, got %v", server.Methods())
	}
	edit := calls[1].Params
	if fmt.Sprint(edit["chat_id"]) != fmt.Sprint(result.ChatID) || fmt.Sprint(edit["message_id"]) != fmt.Sprint(result.MsgID) {
		t.Fatalf("final page edited chat %v message %v, want chat %d message %d", edit["chat_id"], edit["message_id"], result.ChatID, result.MsgID)
	}
	payload, ok := edit["rich_message"].(map[string]interface{})
	if !ok {
		t.Fatal("final page did not use rich HTML")
	}
	body, _ := payload["html"].(string)
	if !strings.Contains(body, marker) {
		t.Fatalf("delivered final page lost %q", marker)
	}
}
