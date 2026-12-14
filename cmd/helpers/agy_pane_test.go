package helpers

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const agyTestAutoHint = "Auto mode: edits & safe commands auto-approved (shift+tab to cycle)"

func agyTestInputBox(body, footer string) string {
	rule := strings.Repeat("─", 52)
	return rule + "\n" + body + "\n" + rule + "\n" + footer + "\n"
}

const (
	agyTestTaskRow    = "  ● [13:58:24] bash /work/background.sh running"
	agyTestTaskFooter = "DeepSeek Flash · 1 task(s) · /tasks"
)

func agyTestBackgroundBox(body, tasks, footer string) string {
	return strings.TrimSuffix(agyTestInputBox(body, ""), "\n") + tasks + "\n" + strings.Repeat("─", 52) + "\n" + footer + "\n"
}

func TestParseAGYViewBackgroundTasks(t *testing.T) {
	box := agyTestBackgroundBox
	idleFooter := "? for shortcuts    " + agyTestTaskFooter
	busyFooter := "esc to cancel    " + agyTestTaskFooter
	autoHint := "> " + agyTestAutoHint
	for _, tc := range []struct {
		name, pane string
		want       AGYView
	}{
		// Preserve the sampled native viewport's trailing lines, omitting history.
		{"native idle", box(">", agyTestTaskRow, idleFooter), AGYView{State: AGYEmpty, Mode: "default"}},
		{"native busy", "⣷  Generating...\n" + box(">", agyTestTaskRow, busyFooter), AGYView{State: AGYWorking}},
		{"multiple tasks and plan footer", box("> Plan mode: research & plan only (shift+tab to cycle)", agyTestTaskRow+"\n  ● [13:58:25] sleep 20 running", "? for shortcuts\nplan · DeepSeek Flash · 2 task(s) · /tasks"), AGYView{State: AGYEmpty, Mode: "plan"}},
		{"auto hint", box(autoHint, agyTestTaskRow, idleFooter), AGYView{State: AGYEmpty, Mode: "default"}},
		{"multiline draft", box("> first line\n  second line", agyTestTaskRow, idleFooter), AGYView{State: AGYDraft, Mode: "default", Draft: "first line\n  second line"}},
		{"media", "1 media attached (image)\n" + box(autoHint, agyTestTaskRow, idleFooter), AGYView{State: AGYDraft, Mode: "default", Media: true}},
		{"running with time and tip", "⣷  Running command... 8s\n└ Tip: Sample tip\n" + box(">", agyTestTaskRow, busyFooter), AGYView{State: AGYWorking}},
		{"historical spinner", "⣷  Generating...\nPrevious output\n" + box(">", agyTestTaskRow, busyFooter), AGYView{State: AGYEmpty, Mode: "default"}},
		{"current spinner with idle footer", "⣷  Generating...\n" + box(">", agyTestTaskRow, idleFooter), AGYView{State: AGYEmpty, Mode: "default"}},
		{"short confirmation above historical prompt", box("> old prompt", "Confirm? (y/n)", ""), AGYView{}},
		{"short confirmation with task footer", box("> old prompt", "Confirm? (y/n)", idleFooter), AGYView{}},
		{"task-shaped prose without task footer", box("> old prompt", agyTestTaskRow, "? for shortcuts"), AGYView{}},
		{"mixed task rows and prose", box("> old prompt", agyTestTaskRow+"\nConfirm? (y/n)", idleFooter), AGYView{}},
		{"malformed task time", box("> old prompt", "● [13:58] sleep 20 running", idleFooter), AGYView{}},
		{"task footer with extra lines", box("> old prompt", agyTestTaskRow, idleFooter+"\nmenu title\nchoices"), AGYView{}},
		{"task footer with extra rule", box("> old prompt", agyTestTaskRow, idleFooter+"\n"+strings.Repeat("─", 52)), AGYView{}},
		{"two task areas", box("> old prompt", agyTestTaskRow+"\n"+strings.Repeat("─", 52)+"\n"+agyTestTaskRow, idleFooter), AGYView{}},
		{"native four-option approval", box("> old prompt", agyTestTaskRow, idleFooter) + agyFourOptionApproval, AGYView{}},
		{"native two-option approval", box("> old prompt", agyTestTaskRow, idleFooter) + agyTwoOptionApproval, AGYView{State: AGYPermission, ToolAction: "Read: /work/example.txt", Selection: "1. Yes, allow access"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := ParseAGYView(tc.pane); got != tc.want {
				t.Fatalf("view = %#v; want %#v", got, tc.want)
			}
		})
	}
}

func TestParseAGYView(t *testing.T) {
	box := agyTestInputBox
	const checklist = "⡿  1/4 steps · 1 skipped · 1 failed · Running command... 1s\n" +
		"  ⎿  ✓ Prepare\n     ● Review\n     ○ Report\n     – Optional\n     ✗ Check\n"
	const queue = "▸ next request (alt+m to send immediately)\n"
	const contextFooter = "Test Model · Context 2%"
	for _, tc := range []struct {
		name, pane, mode, draft string
		state                   AGYInputState
	}{
		{"idle", box(">", "? for shortcuts    Test Model"), "default", "", AGYEmpty},
		{"auto hint", box("> "+agyTestAutoHint, "? for shortcuts    Test Model"), "default", "", AGYEmpty},
		{"auto hint with a second line", box("> "+agyTestAutoHint+"\n  second line", "? for shortcuts    Test Model"), "default", agyTestAutoHint + "\n  second line", AGYDraft},
		{"auto hint typed as draft", box("> "+agyTestAutoHint, "Test Model"), "default", agyTestAutoHint, AGYDraft},
		{"plan", box("> Plan mode: research & plan only (shift+tab to cycle)", "? for shortcuts    plan · Test Model"), "plan", "", AGYEmpty},
		{"draft", box("> first line\n  second line", "Test Model"), "default", "first line\n  second line", AGYDraft},
		{"exit complete", box("> /exit", "> /exit  Exit\n↑/↓ Navigate · enter Select · tab Complete\nesc to cancel"), "default", "/exit", AGYDraft},
		{"current spinner", "⣷  Generating...\n" + box(">", "esc to cancel    Test Model"), "", "", AGYWorking},
		{"current spinner with tip", "⢿  Running command...\n└ Tip: Sample tip\n" + box(">", "esc to cancel"), "", "", AGYWorking},
		{"current spinner with time", "⣷  Running command... 4s\n" + box(">", "esc to cancel"), "", "", AGYWorking},
		{"current spinner with time and tip", "⣷  Running command... 8s\n└ Tip: Sample tip\n" + box(">", "esc to cancel"), "", "", AGYWorking},
		{"current spinner with combined time", "⣷  Working…\u00a01h2m 3s\n" + box(">", "esc to cancel"), "", "", AGYWorking},
		{"active checklist", checklist + box(">", "esc to cancel    Test Model"), "", "", AGYWorking},
		{"tip and native queue", "⢿  Running command...\n└ Tip: Sample tip\n" + queue + box(">", "  Press up to edit queued messages    Test Model"), "", "", AGYWorking},
		{"queued checklist with context", checklist + queue + box(">", contextFooter), "", "", AGYWorking},
		{"quoted status with context", "    ⣷  Reviewing an old transcript... 13s\n\n" + box(">", contextFooter), "default", "", AGYEmpty},
		{"indented quote next to composer", "  ⣷  Reviewing an old transcript... 13s\n" + box(">", contextFooter), "default", "", AGYEmpty},
		{"completed reply with context", "  Review complete.\n\n" + box(">", contextFooter), "default", "", AGYEmpty},
		{"spinner with idle footer", "⣷  Generating...\n" + box(">", "? for shortcuts    Test Model"), "default", "", AGYEmpty},
		{"spinner with time and tip and idle footer", "⣷  Running command... 4s\n└ Tip: Sample tip\n" + box(">", "? for shortcuts"), "default", "", AGYEmpty},
		{"spinner in history", "⣷  Generating...\nPrevious output\n" + box(">", "esc to cancel    Test Model"), "default", "", AGYEmpty},
		{"spinner in history before output and tip", "⣷  Running command... 4s\nPrevious output\n└ Tip: Sample tip\n" + box(">", "esc to cancel"), "default", "", AGYEmpty},
		{"spinner in draft", box("> first line\n  ⡿  Working...", "esc to cancel    Test Model"), "default", "first line\n  ⡿  Working...", AGYDraft},
		{"spinner with time and tip in draft", box("> first line\n  ⣷  Running command... 4s\n  └ Tip: Sample tip", "esc to cancel"), "default", "first line\n  ⣷  Running command... 4s\n  └ Tip: Sample tip", AGYDraft},
		{"login with Google", "Welcome to the Antigravity CLI. You are currently not signed in.\n" +
			"Select login method:\n> 1. Continue with Google\n  2. Use enterprise SSO\n" +
			"  ↑/↓ Navigate · enter Select", "", "", AGYLogin},
		{"separate modal", box(">", "Choices\n> 1. First\n2. Second\n↑/↓ Navigate"), "", "", AGYUnknown},
	} {
		t.Run(tc.name, func(t *testing.T) {
			view := ParseAGYView(tc.pane)
			if view.State != tc.state || view.Mode != tc.mode || view.Draft != tc.draft {
				t.Fatalf("view = %#v", view)
			}
		})
	}
	media := ParseAGYView("1 media attached (image)\n" + box("> "+agyTestAutoHint, "? for shortcuts    Test Model"))
	if media.State != AGYDraft || media.Draft != "" || !media.Media {
		t.Fatalf("media = %#v", media)
	}
	permission := ParseAGYView("File access\n" + strings.Repeat("─", 52) + "\n\nRead: /work/example.txt\n\nAllow access to this file?\n> 1. Yes, allow access\n  2. No, deny access\n\n  ↑/↓ Navigate\nesc to cancel    Test Model")
	if permission.State != AGYPermission || permission.ToolAction != "Read: /work/example.txt" || permission.Selection != "1. Yes, allow access" {
		t.Fatalf("permission = %#v", permission)
	}
	trust := ParseAGYView("Accessing workspace:\n/work/alpha\nDo you trust the contents of this project?\nAntigravity CLI requires permission to read, edit, and execute files here.\n> Yes, I trust this folder\n  No, exit\n↑/↓ Navigate · enter Confirm")
	if trust.State != AGYTrust || trust.WorkDir != "/work/alpha" {
		t.Fatalf("trust = %#v", trust)
	}
}

func TestParseAGYViewCompacting(t *testing.T) {
	// Sanitized active pane with AGY's native queue and the cancel control on the status line.
	const liveQueued = `────────────────────
> /compact
⣻  Compacting conversation… (31s · esc to cancel)
└ Tip: Press esc to interrupt generation.
▸ queued text (alt+m to send immediately)
────────────────────
>
────────────────────
  Press up to edit queued messages                              auto · Gemini 4 Neon · xhigh
`
	// Trailing lines from isolated AGY 1.5.21, with the native footer also showing cancel.
	const liveNoQueue = `────────────────────────────────────────────────────────────
> /compact
⣽  Compacting conversation… (0s · esc to cancel)
────────────────────────────────────────────────────────────────────────────────────────────────────────────────────
>
────────────────────────────────────────────────────────────────────────────────────────────────────────────────────
esc to cancel                                                                                         DeepSeek Flash
`
	const spinner = "⣻  Compacting conversation… (31s · esc to cancel)\n"
	const tip = "└ Tip: Press esc to interrupt generation.\n"
	const queue = "▸ queued text (alt+m to send immediately)\n"
	const outline = "────────────────────\n"
	const footerCancels = "esc to cancel    Test Model"
	idle := agyTestInputBox(">", "? for shortcuts    Test Model")
	for _, tc := range []struct {
		name, pane string
		want       AGYInputState
	}{
		{"native queued layout", liveQueued, AGYCompacting},
		{"isolated native layout", liveNoQueue, AGYCompacting},
		{"native queue with no tip", strings.Replace(liveQueued, tip, "", 1), AGYCompacting},
		{"multiple native queue rows", strings.Replace(liveQueued, queue, queue+"▸ another item (alt+m to send immediately)\n", 1), AGYCompacting},
		{"inline cancel and no queue or tip", spinner + idle, AGYCompacting},
		{"footer cancel only", "⢿  Compacting conversation...\n" + agyTestInputBox(">", footerCancels), AGYCompacting},
		{"footer cancel and timed status", "⢿  Compacting conversation… (1m 3s)\n" + agyTestInputBox(">", footerCancels), AGYCompacting},
		{"footer cancel with native task list", "⢿  Compacting conversation...\n" + agyTestBackgroundBox(">", agyTestTaskRow, footerCancels+"    "+agyTestTaskFooter), AGYCompacting},
		{"missing cancel", "⣽  Compacting conversation… (31s)\n" + idle, AGYEmpty},
		{"cancel language in tip only", "⣽  Compacting conversation…\n└ Tip: esc to cancel\n" + idle, AGYEmpty},
		{"blank between spinner and tip", strings.Replace(liveQueued, spinner, spinner+"\n", 1), AGYEmpty},
		{"blank between queue and composer", strings.Replace(liveQueued, queue, queue+"\n", 1), AGYEmpty},
		{"rule between spinner and queue", strings.Replace(liveQueued, tip, outline+tip, 1), AGYEmpty},
		{"prompt between spinner and queue", strings.Replace(liveQueued, tip, "> old prompt\n"+tip, 1), AGYEmpty},
		{"body between two native queue rows", strings.Replace(liveQueued, queue, queue+"  Ordinary output\n"+queue, 1), AGYEmpty},
		{"non-native queue prefix", strings.Replace(liveQueued, "▸ queued text", "▶ queued text", 1), AGYEmpty},
		{"non-native queue suffix", strings.Replace(liveQueued, " (alt+m to send immediately)", " (queued)", 1), AGYEmpty},
		{"non-native queue suffix in the middle", strings.Replace(liveQueued, queue, "▸ queued (alt+m to send immediately) text\n", 1), AGYEmpty},
		{"more than one tip", strings.Replace(liveQueued, tip, tip+tip, 1), AGYEmpty},
		{"rendered answer quoting status next to composer", "  " + spinner + idle, AGYEmpty},
		{"quoted status in current prompt", agyTestInputBox("> "+strings.TrimSpace(spinner), footerCancels), AGYDraft},
		{"quoted status in multiline draft", agyTestInputBox("> first line\n  "+strings.TrimSpace(spinner), footerCancels), AGYDraft},
		{"completed layout after an old spinner", spinner + "\n──────────────── Conversation compacted ────────────────\n" +
			"                       3 steps summarized · context 12.6k → ~16.4k (1.2k summary) · took 7s\n\n" + idle, AGYEmpty},
		{"normal generation after an old spinner", spinner + "⣷  Generating...\n" + agyTestInputBox(">", footerCancels), AGYWorking},
		{"native approval above compacting fixture", liveNoQueue + agyTwoOptionApproval, AGYPermission},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if view := ParseAGYView(tc.pane); view.State != tc.want {
				t.Fatalf("view = %#v; want state %v", view, tc.want)
			}
		})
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
