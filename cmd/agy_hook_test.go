package cmd

import (
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/Seraphli/tg-cli/cmd/helpers"
)

func TestForwardAGYHookUsesPaneCWD(t *testing.T) {
	if _, err := exec.LookPath("tmux"); err != nil {
		t.Skip("tmux not installed")
	}
	dir := t.TempDir()
	old, current := filepath.Join(dir, "old"), filepath.Join(dir, "current")
	for _, workspace := range []string{old, current} {
		if err := os.Mkdir(workspace, 0700); err != nil {
			t.Fatal(err)
		}
	}
	socket := filepath.Join(dir, "tmux.sock")
	t.Cleanup(func() { _ = exec.Command("tmux", "-S", socket, "kill-server").Run() })
	pane, err := exec.Command("tmux", "-S", socket, "-f", "/dev/null", "new-session",
		"-d", "-P", "-F", "#{pane_id}", "-c", current, "sleep 60").CombinedOutput()
	if err != nil {
		t.Fatalf("start isolated tmux: %v: %s", err, pane)
	}
	target := strings.TrimSpace(string(pane)) + "@" + socket

	type hookRequest struct {
		path    string
		payload helpers.HookPayload
	}
	var mu sync.Mutex
	var requests []hookRequest
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		payload, _, err := helpers.ParseHookPayload(r)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		mu.Lock()
		requests = append(requests, hookRequest{path: r.URL.Path, payload: *payload})
		mu.Unlock()
		w.WriteHeader(http.StatusOK)
	}))
	defer server.Close()
	port := server.Listener.Addr().(*net.TCPAddr).Port

	const id = "12345678-1234-4234-8234-123456789abc"
	transcript := filepath.Join(dir, "transcript.jsonl")
	if err := os.WriteFile(transcript, []byte(`{"step_index":4,"type":"USER_INPUT","content":"previous prompt"}
{"step_index":15,"type":"PLANNER_RESPONSE","content":"foreground reply"}
{"step_index":16,"type":"SYSTEM_MESSAGE","content":"background task completed"}
`), 0600); err != nil {
		t.Fatal(err)
	}
	notice := filepath.Join(dir, "notice.jsonl")
	if err := os.WriteFile(notice, []byte(`{"step_index":4,"type":"USER_INPUT","content":"resumed prompt"}
{"step_index":5,"type":"SYSTEM_MESSAGE","content":"resumption notice"}
`), 0600); err != nil {
		t.Fatal(err)
	}
	for i, tc := range []struct {
		input        agyHookPayload
		expectedTurn string
	}{
		{agyHookPayload{Event: "PreInvocation", ConversationID: id, CWD: old, WorkspacePaths: []string{old, current}}, ""},
		{agyHookPayload{Event: "Stop", ConversationID: id, CWD: old, WorkspacePaths: []string{old}, FullyIdle: true}, ""},
		{agyHookPayload{Event: "Stop", ConversationID: id, CWD: old, Transcript: transcript}, "16/"},
		{agyHookPayload{Event: "PreInvocation", ConversationID: id, CWD: old, Transcript: notice}, "4/"},
		{agyHookPayload{Event: "Stop", ConversationID: id, CWD: old, Transcript: notice, FullyIdle: true}, "4/"},
	} {
		input := tc.input
		body, err := json.Marshal(input)
		if err != nil {
			t.Fatal(err)
		}
		if err := forwardAGYHook(body, target, port); err != nil {
			t.Fatalf("forward %s: %v", input.Event, err)
		}
		mu.Lock()
		count := len(requests)
		var got hookRequest
		if count == i+1 {
			got = requests[i]
		}
		mu.Unlock()
		if count != i+1 {
			t.Fatalf("after %s: got %d forwarded requests, want %d", input.Event, count, i+1)
		}
		p := got.payload
		if p.TurnID != tc.expectedTurn {
			t.Errorf("%s TurnID = %q, want %q", input.Event, p.TurnID, tc.expectedTurn)
		}
		if got.path != "/hook/"+input.Event || p.HookEventName != input.Event ||
			p.Backend != "agy" || p.SessionID != id || p.TmuxTarget != target || p.CWD != current ||
			p.Project != "current" || p.Final != input.FullyIdle {
			t.Fatalf("unexpected %s forwarding to %s: %+v", input.Event, got.path, p)
		}
	}
}
