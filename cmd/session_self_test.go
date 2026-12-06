package cmd

import "testing"

func TestFindSessionSelfWithAGYSocket(t *testing.T) {
	sessions := []sessionLookupItem{
		{ID: "agy", Target: "%1", SelfTarget: "%1@/tmp/tmux-1000/managed"},
		{ID: "codex", Target: "%1@/tmp/tmux-1000/other"},
		{ID: "legacy", Target: "%2"},
	}
	for target, want := range map[string]string{
		"%1@/tmp/tmux-1000/managed": "agy",
		"%1@/tmp/tmux-1000/other":   "codex",
		"%1@/tmp/tmux-1000/unknown": "",
		"%2@/tmp/tmux-1000/managed": "",
		"%1":                        "agy",
		"":                          "",
	} {
		got := ""
		if session := findSessionSelf(sessions, target); session != nil {
			got = session.ID
		}
		if got != want {
			t.Errorf("target %q: got %q, want %q", target, got, want)
		}
	}
	sessions = append(sessions, sessionLookupItem{ID: "exact", Target: "%1@/tmp/tmux-1000/managed"})
	if got := findSessionSelf(sessions, "%1@/tmp/tmux-1000/managed"); got == nil || got.ID != "exact" {
		t.Fatalf("expected the exact registered target to win, got %+v", got)
	}
}
