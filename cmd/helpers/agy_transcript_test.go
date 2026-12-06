package helpers

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestReadAGYTurnSystemWake(t *testing.T) {
	const prior = `{"step_index":4,"created_at":"2026-12-03T05:00:00Z","type":"USER_INPUT","content":"initial prompt"}
{"step_index":15,"type":"PLANNER_RESPONSE","content":"foreground reply"}
{"step_index":16,"created_at":"2026-12-03T05:01:00Z","type":"SYSTEM_MESSAGE","content":"background task completed"}
`
	const reply = `{"step_index":17,"type":"PLANNER_RESPONSE","tool_calls":[{"id":"read","name":"read_file","args":{"Path":"result.txt"}}]}
{"step_index":19,"type":"PLANNER_RESPONSE","content":"background reply"}
`
	for _, tc := range []struct {
		name, suffix, kind, identity string
		steps                        []int
		humans                       []string
	}{
		{"wake", "", "SYSTEM_MESSAGE", "16/2026-12-03T05:01:00Z", nil, []string{"initial prompt"}},
		{"reply", reply, "SYSTEM_MESSAGE", "16/2026-12-03T05:01:00Z", []int{17, 19}, []string{"initial prompt"}},
		{"partial", reply + `{"step_index":20,"type":"USER_INPUT"`, "SYSTEM_MESSAGE", "16/2026-12-03T05:01:00Z", []int{17, 19}, []string{"initial prompt"}},
		{"next-user", reply + `{"step_index":20,"created_at":"2026-12-03T05:02:00Z","type":"USER_INPUT","content":"next prompt"}`, "USER_INPUT", "20/2026-12-03T05:02:00Z", nil, []string{"initial prompt", "next prompt"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "transcript.jsonl")
			if err := os.WriteFile(path, []byte(prior+tc.suffix), 0600); err != nil {
				t.Fatal(err)
			}
			anchor, records, err := ReadAGYTurn(path)
			var steps []int
			for _, record := range records {
				steps = append(steps, record.Step)
			}
			if err != nil || anchor.Kind != tc.kind || anchor.Identity() != tc.identity || !slices.Equal(steps, tc.steps) {
				t.Errorf("turn = %s %s, steps %v, err %v; want %s %s, steps %v", anchor.Kind, anchor.Identity(), steps, err, tc.kind, tc.identity, tc.steps)
			}

			f, err := os.Open(path)
			if err != nil {
				t.Fatal(err)
			}
			defer f.Close()
			var humans []string
			for _, entry := range ParseAGYTranscript(f, true, map[string]bool{"Read": true}, nil) {
				if entry.OriginKind == "human" || entry.Type == "user" {
					humans = append(humans, strings.TrimSpace(entry.Text))
				}
			}
			if !slices.Equal(humans, tc.humans) {
				t.Errorf("human history = %q, want %q", humans, tc.humans)
			}
		})
	}
}

func TestReadAGYTurnCompactCheckpoint(t *testing.T) {
	const transcript = `{"step_index":2,"type":"USER_INPUT","source":"USER_EXPLICIT","status":"DONE","content":"/compact"}
{"step_index":3,"type":"CHECKPOINT","source":"SYSTEM","status":"DONE","content":"old summary"}
{"step_index":6,"created_at":"2026-12-05T01:42:30Z","type":"USER_INPUT","source":"USER_EXPLICIT","status":"DONE","content":"<USER_REQUEST>\n/compact keep PROBE_CHOICE\n</USER_REQUEST>\n<ADDITIONAL_METADATA>\nLocal time\n</ADDITIONAL_METADATA>"}
{"step_index":7,"type":"CHECKPOINT","source":"SYSTEM","status":"DONE","content":"new summary"}
{"step_index":8,"type":"PLANNER_RESPONSE","source":"MODEL","status":"DONE","content":"Kept PROBE_CHOICE."}
`
	path := filepath.Join(t.TempDir(), "transcript.jsonl")
	if err := os.WriteFile(path, []byte(transcript), 0600); err != nil {
		t.Fatal(err)
	}
	anchor, records, err := ReadAGYTurn(path)
	if err != nil {
		t.Fatal(err)
	}
	if anchor.Kind != "USER_INPUT" || anchor.Identity() != "6/2026-12-05T01:42:30Z" ||
		anchor.UserText() != "/compact keep PROBE_CHOICE" {
		t.Errorf("unexpected compact anchor: %+v", anchor)
	}
	if len(records) != 2 {
		t.Fatalf("compact turn records = %+v, want new checkpoint and reply", records)
	}
	checkpoint, reply := records[0], records[1]
	if checkpoint.Step != 7 || checkpoint.Kind != "CHECKPOINT" || checkpoint.Source != "SYSTEM" || checkpoint.Status != "DONE" {
		t.Errorf("unexpected checkpoint: %+v", checkpoint)
	}
	if reply.Step != 8 || reply.Kind != "PLANNER_RESPONSE" || reply.Content != "Kept PROBE_CHOICE." {
		t.Errorf("unexpected reply: %+v", reply)
	}
}

func TestReadAGYTurnInTurnSystemRecords(t *testing.T) {
	const user = `{"step_index":4,"created_at":"2026-12-03T05:00:04Z","type":"USER_INPUT","content":"initial prompt"}` + "\n"
	const notice = `{"step_index":5,"created_at":"2026-12-03T05:00:05Z","type":"SYSTEM_MESSAGE","content":"<SYSTEM_MESSAGE>\n[Message] timestamp=2026-12-03T05:00:05Z sender=system priority=MESSAGE_PRIORITY_LOW content=resumption notice\n</SYSTEM_MESSAGE>"}` + "\n"
	const reply = `{"step_index":6,"type":"PLANNER_RESPONSE","content":"foreground reply"}` + "\n"
	const tool = `{"step_index":5,"type":"PLANNER_RESPONSE","tool_calls":[{"id":"read","name":"read_file"}]}` + "\n"
	const result = `{"step_index":6,"type":"GENERIC","content":"tool result"}` + "\n"
	const toolReply = `{"step_index":8,"type":"PLANNER_RESPONSE","content":"tool reply"}` + "\n"
	const wake = user + `{"step_index":15,"type":"PLANNER_RESPONSE","content":"foreground reply"}
{"step_index":16,"created_at":"2026-12-03T05:00:16Z","type":"SYSTEM_MESSAGE","content":"<SYSTEM_MESSAGE>\n[Message] timestamp=2026-12-03T05:00:16Z sender=example/task-1 priority=MESSAGE_PRIORITY_HIGH content=background task completed\n</SYSTEM_MESSAGE>"}
`
	const wakeReply = `{"step_index":17,"type":"SYSTEM_MESSAGE","content":"another notice"}
{"step_index":18,"type":"PLANNER_RESPONSE","tool_calls":[{"id":"read","name":"read_file"}]}
{"step_index":19,"type":"GENERIC","content":"tool result"}
{"step_index":20,"type":"PLANNER_RESPONSE","content":"background reply"}
`
	const next = `{"step_index":21,"created_at":"2026-12-03T05:00:21Z","type":"USER_INPUT","content":"next prompt"}` + "\n"
	initial := []string{"initial prompt"}
	both := []string{"initial prompt", "next prompt"}
	const userID = "4/2026-12-03T05:00:04Z"
	const wakeID = "16/2026-12-03T05:00:16Z"
	const nextID = "21/2026-12-03T05:00:21Z"
	type testCase struct {
		name, transcript, kind, identity string
		steps                            []int
		humans                           []string
	}
	tests := []testCase{
		{"resume-notice-prefix", user + notice, "USER_INPUT", userID, []int{5}, initial},
		{"resume-notice-reply", user + notice + reply, "USER_INPUT", userID, []int{5, 6}, initial},
		{"notice-after-tool-call", user + tool + `{"step_index":6,"type":"SYSTEM_MESSAGE","content":"notice"}
{"step_index":7,"type":"GENERIC","content":"tool result"}
` + toolReply, "USER_INPUT", userID, []int{5, 6, 7, 8}, initial},
		{"consecutive-system", wake + wakeReply, "SYSTEM_MESSAGE", wakeID, []int{17, 18, 19, 20}, initial},
		{"partial-user", wake + wakeReply + `{"step_index":21,"type":"USER_INPUT"`, "SYSTEM_MESSAGE", wakeID, []int{17, 18, 19, 20}, initial},
		{"next-user", wake + wakeReply + next, "USER_INPUT", nextID, nil, both},
		{"file-start-system", `{"step_index":0,"created_at":"2026-12-03T05:00:00Z","type":"SYSTEM_MESSAGE","content":"initial wake"}
{"step_index":1,"type":"SYSTEM_MESSAGE","content":"another notice"}
{"step_index":2,"type":"PLANNER_RESPONSE","content":"background reply"}
`, "SYSTEM_MESSAGE", "0/2026-12-03T05:00:00Z", []int{1, 2}, nil},
		{"no-anchor", result + toolReply, "", "0/", nil, nil},
		{"system-with-in-turn-notice", wake + `{"step_index":17,"type":"PLANNER_RESPONSE","tool_calls":[{"id":"read","name":"read_file"}]}
{"step_index":18,"type":"GENERIC","content":"tool result"}
{"step_index":19,"type":"SYSTEM_MESSAGE","content":"<SYSTEM_MESSAGE>\n[Message] timestamp=2026-12-03T05:00:19Z sender=example/task-1 priority=MESSAGE_PRIORITY_HIGH content=task completed\n</SYSTEM_MESSAGE>"}
{"step_index":20,"type":"PLANNER_RESPONSE","content":"background reply"}
`, "SYSTEM_MESSAGE", wakeID, []int{17, 18, 19, 20}, initial},
		{"two-resumptions", user + notice + reply + next + "\ninvalid JSON\n" +
			`{"step_index":22,"type":"SYSTEM_MESSAGE","content":"next resumption notice"}`, "USER_INPUT", nextID, []int{22}, both},
	}
	for _, priority := range []string{"LOW", "NORMAL", "HIGH"} {
		sender, content := "system", "status notice"
		if priority == "HIGH" {
			sender, content = "example/task-1", "task completed"
		}
		systemRecord := fmt.Sprintf(`{"step_index":7,"type":"SYSTEM_MESSAGE","content":"<SYSTEM_MESSAGE>\n[Message] timestamp=2026-12-03T05:00:07Z sender=%s priority=MESSAGE_PRIORITY_%s content=%s\n</SYSTEM_MESSAGE>"}`+"\n", sender, priority, content)
		tests = append(tests, testCase{"notice-after-result-" + priority, user + tool + result + systemRecord + toolReply, "USER_INPUT", userID, []int{5, 6, 7, 8}, initial})
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "transcript.jsonl")
			if err := os.WriteFile(path, []byte(tc.transcript), 0600); err != nil {
				t.Fatal(err)
			}
			anchor, records, err := ReadAGYTurn(path)
			var steps []int
			for _, record := range records {
				steps = append(steps, record.Step)
			}
			if err != nil || anchor.Kind != tc.kind || anchor.Identity() != tc.identity || !slices.Equal(steps, tc.steps) || (tc.kind == "" && records != nil) {
				t.Errorf("turn = %s %s, steps %v, err %v; want %s %s, steps %v", anchor.Kind, anchor.Identity(), steps, err, tc.kind, tc.identity, tc.steps)
			}

			f, err := os.Open(path)
			if err != nil {
				t.Fatal(err)
			}
			defer f.Close()
			var humans []string
			for _, entry := range ParseAGYTranscript(f, true, map[string]bool{"Read": true}, nil) {
				if entry.OriginKind == "human" || entry.Type == "user" {
					humans = append(humans, entry.Text)
				}
			}
			if !slices.Equal(humans, tc.humans) {
				t.Errorf("human history = %q, want %q", humans, tc.humans)
			}
		})
	}
}
