package stores

import (
	"os/exec"
	"strings"
	"testing"

	"github.com/Seraphli/tg-cli/internal/injector"
)

// TC1: a full-format query must resolve to the session whose socket+pane match
// exactly, never colliding with the same pane id on a different tmux socket.
func TestFindByTargetFullQueryDistinguishesSockets(t *testing.T) {
	s := NewSessionStateStore(t.TempDir())
	s.sessions["sidA"] = SessionInfo{TmuxTarget: "%1@/tmp/tmux-1000/default", Name: "tg-cli"}
	s.sessions["sidB"] = SessionInfo{TmuxTarget: "%1@/tmp/tmux-1000/abi-cap-test"}
	// Loop to defeat Go map iteration randomness — the result must be deterministic.
	for i := 0; i < 50; i++ {
		sid, ok := s.FindByTarget("%1@/tmp/tmux-1000/default")
		if !ok || sid != "sidA" {
			t.Fatalf("FindByTarget(default) iter %d: got (%q,%v), want (sidA,true)", i, sid, ok)
		}
		info := s.FindInfoByTarget("%1@/tmp/tmux-1000/default")
		if info == nil || info.Name != "tg-cli" {
			t.Fatalf("FindInfoByTarget(default) iter %d: got %+v, want Name=tg-cli", i, info)
		}
		sidB, okB := s.FindByTarget("%1@/tmp/tmux-1000/abi-cap-test")
		if !okB || sidB != "sidB" {
			t.Fatalf("FindByTarget(abi-cap-test) iter %d: got (%q,%v), want (sidB,true)", i, sidB, okB)
		}
	}
}

// TC2: a bare query matches the pane on the managed socket.
func TestFindByTargetShortQueryMatchesFullStored(t *testing.T) {
	dir, oldServer := t.TempDir(), injector.ServerName
	t.Setenv("TMUX_TMPDIR", dir)
	injector.ServerName = "managed"
	t.Cleanup(func() {
		_ = exec.Command("tmux", "-L", "managed", "kill-server").Run()
		injector.ServerName = oldServer
	})
	out, err := injector.GlobalTmuxCmd("-f", "/dev/null", "new-session", "-d", "-P", "-F", "#{pane_id}@#{socket_path}", "sh").CombinedOutput()
	if err != nil {
		t.Fatalf("start managed tmux: %v: %s", err, out)
	}
	target := strings.TrimSpace(string(out))
	pane, _, _ := strings.Cut(target, "@")
	s := NewSessionStateStore(dir)
	s.sessions["managed"] = SessionInfo{TmuxTarget: target}
	s.sessions["foreign"] = SessionInfo{TmuxTarget: pane + "@/test/foreign.sock"}
	if sid, info := s.LookupTarget(pane); sid != "managed" || info == nil || info.TmuxTarget != target {
		t.Fatalf("lookup of bare managed pane %s = %s, %+v", pane, sid, info)
	}
}

// TC-S1: scenario of a codex rewind: a new rollout file under the same session id must replace the stored transcript path.
func TestSessionAddReplacesTranscriptPath(t *testing.T) {
	s := NewSessionStateStore(t.TempDir())
	s.Add("s1", "%1@/tmp/tmux-1000/default", "/work", "/a/rollout-1.jsonl")
	s.Add("s1", "%1@/tmp/tmux-1000/default", "/work", "/a/rollout-1_2.jsonl")
	info := s.FindInfoByTarget("%1@/tmp/tmux-1000/default")
	if info == nil || info.TranscriptPath != "/a/rollout-1_2.jsonl" {
		t.Fatalf("TranscriptPath after second Add: got %+v, want /a/rollout-1_2.jsonl", info)
	}
}

// TC3: a full-format query with no matching socket returns not-found.
func TestFindByTargetFullQueryNoMatch(t *testing.T) {
	s := NewSessionStateStore(t.TempDir())
	s.sessions["sidA"] = SessionInfo{TmuxTarget: "%1@/tmp/tmux-1000/default"}
	if sid, ok := s.FindByTarget("%1@/tmp/tmux-1000/nonexistent"); ok || sid != "" {
		t.Fatalf("FindByTarget(nonexistent socket): got (%q,%v), want (\"\",false)", sid, ok)
	}
	if info := s.FindInfoByTarget("%1@/tmp/tmux-1000/nonexistent"); info != nil {
		t.Fatalf("FindInfoByTarget(nonexistent socket): got %+v, want nil", info)
	}
}
