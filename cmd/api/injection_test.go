package api

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Seraphli/tg-cli/cmd/helpers"
	"github.com/Seraphli/tg-cli/cmd/stores"
	"github.com/Seraphli/tg-cli/cmd/types"
	"github.com/Seraphli/tg-cli/internal/config"
	"github.com/Seraphli/tg-cli/internal/injector"
)

func TestInjectAPIAGYCompactQueuesAndKeepsOtherTextRaw(t *testing.T) {
	oldConfigDir := config.ConfigDir
	config.ConfigDir = t.TempDir()
	t.Cleanup(func() { config.ConfigDir = oldConfigDir })
	dir, oldServer := t.TempDir(), injector.ServerName
	t.Setenv("TMUX_TMPDIR", dir)
	injector.ServerName = "managed"
	t.Cleanup(func() {
		_ = exec.Command("tmux", "-L", "managed", "kill-server").Run()
		injector.ServerName = oldServer
	})
	screen, keys := filepath.Join(dir, "screen"), filepath.Join(dir, "keys")
	recorder := filepath.Join(dir, "agy")
	cat, err := exec.LookPath("cat")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(cat, recorder); err != nil {
		t.Fatal(err)
	}
	rule := strings.Repeat("─", 52)
	frame := "⣽  Compacting conversation… (0s · esc to cancel)\r\n" + rule + "\r\n>\r\n" + rule + "\r\nTest Model\r\n"
	if err := os.WriteFile(screen, []byte(frame), 0600); err != nil {
		t.Fatal(err)
	}
	out, err := injector.GlobalTmuxCmd("-f", "/dev/null", "new-session", "-d", "-x", "140", "-y", "45", "-P", "-F", "#{pane_id}@#{socket_path}",
		"sh", "-c", `stty raw -echo && "$1" "$2" && exec "$1" > "$3"`, "record-keys", recorder, screen, keys).CombinedOutput()
	if err != nil {
		t.Fatalf("start isolated AGY recorder: %v: %s", err, out)
	}
	tmuxTarget := strings.TrimSpace(string(out))
	target, err := injector.ParseTarget(tmuxTarget)
	if err != nil {
		t.Fatal(err)
	}
	for deadline := time.Now().Add(3 * time.Second); ; {
		view, err := helpers.ReadAGYView(target)
		if err == nil && view.State == helpers.AGYCompacting {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("recorder not ready: state=%v, err=%v", view.State, err)
		}
		time.Sleep(10 * time.Millisecond)
	}
	bs := &types.BotState{
		SessionState: stores.NewSessionStateStore(t.TempDir()), SessionEvents: stores.NewSessionEventStore(),
		PendingWait: stores.NewPendingWaitStore(), InjectQueue: stores.NewInjectQueueStore(t.TempDir()),
	}
	bs.SessionState.Add("api-agy", tmuxTarget, dir, "")
	bs.SessionState.SetBackend("api-agy", "agy")
	mux := http.NewServeMux()
	registerInjection(mux, bs)
	post := func(text string) {
		t.Helper()
		body, err := json.Marshal(map[string]string{"target": target.PaneID, "text": text})
		if err != nil {
			t.Fatal(err)
		}
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/inject", bytes.NewReader(body)))
		if w.Code != http.StatusOK || w.Body.String() != `{"ok":true}` || w.Header().Get("Content-Type") != "application/json" {
			t.Fatalf("POST /inject: status=%d, body=%s, headers=%v", w.Code, w.Body, w.Header())
		}
	}
	const command = "/compact keep the decision"
	post(command)
	if items := bs.InjectQueue.Flush(tmuxTarget); len(items) != 1 || items[0].Text != command {
		t.Fatalf("POST /inject lost the queued compact command: %+v", items)
	}
	if data, err := os.ReadFile(keys); err != nil || len(data) != 0 {
		t.Fatalf("queued command reached the pane: %q, err=%v", data, err)
	}
	const ordinary = "/compactness remains on the raw injection path"
	post(ordinary)
	for deadline := time.Now().Add(time.Second); ; {
		data, err := os.ReadFile(keys)
		if err == nil && string(data) == "\x15"+ordinary+"\r" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("ordinary raw injection bytes = %q, err=%v", data, err)
		}
		time.Sleep(10 * time.Millisecond)
	}
	if bs.InjectQueue.HasItems(tmuxTarget) {
		t.Fatal("ordinary raw injection used the compact queue path")
	}
}
