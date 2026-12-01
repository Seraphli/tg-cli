package helpers

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestParseAGYView(t *testing.T) {
	rule := strings.Repeat("─", 52)
	box := func(body, footer string) string { return rule + "\n" + body + "\n" + rule + "\n" + footer + "\n" }
	for _, tc := range []struct {
		name, pane, title, mode, draft string
		state                          AGYInputState
	}{
		{"idle", box(">", "? for shortcuts    Test Model"), "Antigravity [tg-cli-agy:idle:]", "default", "", AGYEmpty},
		{"plan", box("> Plan mode: research & plan only (shift+tab to cycle)", "? for shortcuts    plan · Test Model"), "", "plan", "", AGYEmpty},
		{"draft", box("> first line\n  second line", "Test Model"), "", "default", "first line\n  second line", AGYDraft},
		{"exit complete", box("> /exit", "> /exit  Exit\n↑/↓ Navigate · enter Select · tab Complete\nesc to cancel"), "", "default", "/exit", AGYDraft},
		{"working", box(">", "Test Model"), "Antigravity [tg-cli-agy:working:]", "", "", AGYWorking},
		{"separate modal", box(">", "Choices\n> 1. First\n2. Second\n↑/↓ Navigate"), "", "", "", AGYUnknown},
	} {
		t.Run(tc.name, func(t *testing.T) {
			view := ParseAGYView(tc.pane, tc.title)
			if view.State != tc.state || view.Mode != tc.mode || view.Draft != tc.draft {
				t.Fatalf("view = %#v", view)
			}
		})
	}
	trust := ParseAGYView("Accessing workspace:\n/work/alpha\nDo you trust the contents of this project?\nAntigravity CLI requires permission to read, edit, and execute files here.\n> Yes, I trust this folder\n  No, exit\n↑/↓ Navigate · enter Confirm", "")
	if trust.State != AGYTrust || trust.WorkDir != "/work/alpha" {
		t.Fatalf("trust = %#v", trust)
	}
}

func TestAGYTranscriptWaitsForCompleteJSON(t *testing.T) {
	path := filepath.Join(t.TempDir(), "transcript_full.jsonl")
	data := `{"step_index":1,"created_at":"2026-01-01T00:00:00Z","type":"USER_INPUT","content":"<USER_REQUEST>\nTest prompt\n</USER_REQUEST>"}` + "\n" +
		`{"step_index":2,"created_at":"2026-01-01T00:00:01Z","type":"PLANNER_RESPONSE","tool_calls":[{"name":"read_file","args":{"Path":"/work/test.txt"}}]}` + "\n" +
		`{"step_index":3,"type":"GENERIC","content":"Native tool result"}` + "\n" +
		`{"step_index":4,"type":"PLANNER_RESPONSE","content":"Verified`
	if err := os.WriteFile(path, []byte(data), 0600); err != nil {
		t.Fatal(err)
	}
	turn, records, err := ReadAGYTurn(path)
	if err != nil || turn.UserText() != "Test prompt" || len(records) != 2 {
		t.Fatalf("user=%#v records=%#v error=%v", turn, records, err)
	}
	if err := os.WriteFile(path, []byte(data+`"}`+"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	log := ParseAGYTranscript(f, true, map[string]bool{"Read": true}, extractToolParam)
	if len(log) != 2 || log[0].Text != "Test prompt" || log[1].Text != "Verified" {
		t.Fatalf("log = %#v", log)
	}
}
