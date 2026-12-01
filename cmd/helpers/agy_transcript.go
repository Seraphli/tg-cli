package helpers

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"sort"
	"strings"
)

type AGYTool struct {
	ID   string                 `json:"id"`
	Name string                 `json:"name"`
	Args map[string]interface{} `json:"args"`
}

func NormalizeAGYTool(tool AGYTool) (string, json.RawMessage) {
	name := tool.Name
	switch name {
	case "read_file":
		name = "Read"
	case "run_command":
		name = "Bash"
	case "write_to_file":
		name = "Write"
	case "replace_file_content", "multi_replace_file_content":
		name = "Edit"
	}
	for original, normalized := range map[string]string{"Path": "file_path", "TargetFile": "file_path", "CommandLine": "command"} {
		if value, found := tool.Args[original]; found {
			tool.Args[normalized] = value
		}
	}
	data, _ := json.Marshal(tool.Args)
	return name, data
}

type AGYRecord struct {
	Step      int       `json:"step_index"`
	Timestamp string    `json:"created_at"`
	Kind      string    `json:"type"`
	Content   string    `json:"content"`
	Tools     []AGYTool `json:"tool_calls"`
}

func (r AGYRecord) Identity() string { return fmt.Sprintf("%d/%s", r.Step, r.Timestamp) }

func (r AGYRecord) UserText() string {
	_, text, ok := strings.Cut(r.Content, "<USER_REQUEST>\n")
	if ok {
		text, _, _ = strings.Cut(text, "\n</USER_REQUEST>")
		return text
	}
	return r.Content
}

func readAGYRecords(f io.Reader) ([]AGYRecord, error) {
	reader := bufio.NewReader(f)
	var records []AGYRecord
	for {
		line, err := reader.ReadBytes('\n')
		var record AGYRecord
		if json.Unmarshal(line, &record) == nil && record.Kind != "" {
			records = append(records, record)
		}
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, err
		}
	}
	sort.SliceStable(records, func(i, j int) bool { return records[i].Step < records[j].Step })
	return records, nil
}

func ReadAGYTurn(path string) (AGYRecord, []AGYRecord, error) {
	f, err := os.Open(path)
	if err != nil {
		return AGYRecord{}, nil, err
	}
	defer f.Close()
	reader, err := newBackwardLineReader(f)
	if err != nil {
		return AGYRecord{}, nil, err
	}
	var records []AGYRecord
	for line, ok := reader.next(); ok; line, ok = reader.next() {
		var record AGYRecord
		if json.Unmarshal([]byte(line), &record) != nil || record.Kind == "" {
			continue
		}
		if record.Kind == "USER_INPUT" {
			sort.SliceStable(records, func(i, j int) bool { return records[i].Step < records[j].Step })
			return record, records, nil
		}
		records = append(records, record)
	}
	return AGYRecord{}, nil, nil
}

func ParseAGYTranscript(f *os.File, noTools bool, filtered map[string]bool, detail func(string, map[string]interface{}) string) []TranscriptLogEntry {
	records, _ := readAGYRecords(f)
	var entries []TranscriptLogEntry
	for _, r := range records {
		switch r.Kind {
		case "USER_INPUT":
			entries = append(entries, TranscriptLogEntry{Type: "user", OriginKind: "human", Timestamp: r.Timestamp, Text: r.UserText()})
		case "PLANNER_RESPONSE":
			if strings.TrimSpace(r.Content) != "" {
				entries = append(entries, TranscriptLogEntry{Type: "assistant", Timestamp: r.Timestamp, Text: r.Content})
			}
			for _, call := range r.Tools {
				name, _ := NormalizeAGYTool(call)
				if !noTools || !filtered[name] {
					entries = append(entries, TranscriptLogEntry{Type: "assistant", Timestamp: r.Timestamp, Tool: name, ToolDetail: detail(name, call.Args)})
				}
			}
		}
	}
	return entries
}
