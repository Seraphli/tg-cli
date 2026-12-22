package helpers

import (
	"bufio"
	"encoding/json"
	"os"
	"strings"

	"github.com/Seraphli/tg-cli/internal/notify"
)

// ParseCCTranscript parses Claude Code JSONL transcript format.
func ParseCCTranscript(f *os.File, noTools bool, filteredTools map[string]bool, formatToolDetail func(string, map[string]interface{}) string) []TranscriptLogEntry {
	scanner := bufio.NewScanner(f)
	scanner.Buffer(make([]byte, 1024*1024), 64*1024*1024)
	var entries []TranscriptLogEntry
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}
		var raw struct {
			Type      string          `json:"type"`
			Model     string          `json:"model"`
			Timestamp string          `json:"timestamp"`
			Message   json.RawMessage `json:"message"`
			Origin    struct {
				Kind string `json:"kind"`
			} `json:"origin"`
		}
		if json.Unmarshal([]byte(line), &raw) != nil {
			continue
		}
		// Skip progress and synthetic entries
		if raw.Type == "progress" || raw.Model == "<synthetic>" {
			continue
		}
		if raw.Type == "user" {
			var msg struct {
				Content json.RawMessage `json:"content"`
			}
			if json.Unmarshal(raw.Message, &msg) != nil {
				continue
			}
			// Try string content
			var contentStr string
			if json.Unmarshal(msg.Content, &contentStr) == nil {
				entries = append(entries, TranscriptLogEntry{Type: "user", OriginKind: raw.Origin.Kind, Timestamp: raw.Timestamp, Text: contentStr})
				continue
			}
			// Try array content
			var contentArr []struct {
				Type string `json:"type"`
				Text string `json:"text"`
			}
			if json.Unmarshal(msg.Content, &contentArr) != nil {
				continue
			}
			hasToolResult := false
			for _, c := range contentArr {
				if c.Type == "tool_result" {
					hasToolResult = true
					break
				}
			}
			if noTools && hasToolResult {
				var parts []string
				for _, c := range contentArr {
					if c.Type == "text" && c.Text != "" {
						parts = append(parts, c.Text)
					}
				}
				if len(parts) > 0 {
					entries = append(entries, TranscriptLogEntry{Type: "user", OriginKind: raw.Origin.Kind, Timestamp: raw.Timestamp, Text: strings.Join(parts, "\n")})
				}
				continue
			}
			var parts []string
			for _, c := range contentArr {
				if c.Type == "text" && c.Text != "" {
					parts = append(parts, c.Text)
				}
			}
			if len(parts) > 0 {
				entries = append(entries, TranscriptLogEntry{Type: "user", OriginKind: raw.Origin.Kind, Timestamp: raw.Timestamp, Text: strings.Join(parts, "\n")})
			}
		} else if raw.Type == "assistant" {
			var msg struct {
				Content json.RawMessage `json:"content"`
			}
			if json.Unmarshal(raw.Message, &msg) != nil {
				continue
			}
			// Parse content blocks as raw to handle both text and tool_use
			var contentBlocks []json.RawMessage
			if json.Unmarshal(msg.Content, &contentBlocks) != nil {
				continue
			}
			var textParts []string
			toolName := ""
			toolDetail := ""
			allFilteredTools := true
			hasAnyBlock := false
			for _, block := range contentBlocks {
				var b struct {
					Type  string                 `json:"type"`
					Text  string                 `json:"text"`
					Name  string                 `json:"name"`
					Input map[string]interface{} `json:"input"`
				}
				if json.Unmarshal(block, &b) != nil {
					continue
				}
				hasAnyBlock = true
				if b.Type == "text" && b.Text != "" {
					textParts = append(textParts, b.Text)
					allFilteredTools = false
				} else if b.Type == "tool_use" {
					if !filteredTools[b.Name] {
						allFilteredTools = false
					}
					// Use first tool_use found for tool/tool_detail fields
					if toolName == "" {
						toolName = b.Name
						toolDetail = formatToolDetail(b.Name, b.Input)
					}
				}
			}
			if !hasAnyBlock {
				continue
			}
			// When no_tools=true: skip if ALL blocks are filtered tools (keep if text or AskUserQuestion)
			if noTools && allFilteredTools && len(textParts) == 0 {
				continue
			}
			if len(textParts) > 0 || toolName != "" {
				entries = append(entries, TranscriptLogEntry{
					Type:       "assistant",
					Timestamp:  raw.Timestamp,
					Text:       strings.Join(textParts, "\n"),
					Tool:       toolName,
					ToolDetail: toolDetail,
				})
			}
		}
	}
	return entries
}

// ReadCCRuntime joins an assistant to its enclosing main-session user prompt.
// Tool results can repeat the prompt ID or omit it between assistant messages.
func ReadCCRuntime(path, sessionID, promptID, messageID string) notify.RuntimeInfo {
	if path == "" || sessionID == "" || promptID == "" {
		return notify.RuntimeInfo{}
	}
	f, err := os.Open(path)
	if err != nil {
		return notify.RuntimeInfo{}
	}
	defer f.Close()
	reader, err := newBackwardLineReader(f)
	if err != nil {
		return notify.RuntimeInfo{}
	}
	var result notify.RuntimeInfo
	found := false
	for line, ok := reader.next(); ok; line, ok = reader.next() {
		var record struct {
			Type, SessionID, PromptID    string
			IsSidechain, IsMeta          bool
			Model, Effort, PerTurnEffort json.RawMessage
			Message                      struct {
				ID    string
				Model json.RawMessage
				Usage struct{ Speed json.RawMessage }
			}
		}
		if json.Unmarshal([]byte(line), &record) != nil || record.IsSidechain || record.IsMeta || record.SessionID != sessionID {
			continue
		}
		switch record.Type {
		case "user":
			if record.PromptID == "" {
				var tool struct {
					Message struct{ Content []struct{ Type string } }
				}
				if json.Unmarshal([]byte(line), &tool) == nil && len(tool.Message.Content) > 0 && tool.Message.Content[0].Type == "tool_result" {
					continue
				}
			}
			if record.PromptID != promptID {
				return notify.RuntimeInfo{}
			}
			if found {
				return result
			}
		case "assistant":
			if found || (messageID != "" && record.Message.ID != messageID) || (record.PromptID != "" && record.PromptID != promptID) {
				continue
			}
			model := optionalString(record.Message.Model)
			if model == "<synthetic>" || optionalString(record.Model) == "<synthetic>" {
				continue
			}
			found = true
			result.Model, result.Speed = model, optionalString(record.Message.Usage.Speed)
			result.Effort = optionalString(record.PerTurnEffort)
			if result.Effort == "" {
				result.Effort = optionalString(record.Effort)
			}
		}
	}
	return notify.RuntimeInfo{}
}

// tailBlock is one content block inside a CC transcript assistant message (text/tool_use/thinking).
type tailBlock struct {
	Type string `json:"type"`
	ID   string `json:"id"`
	Text string `json:"text"`
}

// tailLine is the subset of a CC transcript JSONL line's fields TailFindToolUse needs.
type tailLine struct {
	Type    string `json:"type"`
	Message struct {
		ID      string          `json:"id"`
		Content json.RawMessage `json:"content"`
	} `json:"message"`
}

// TailFindToolUse tail-reads transcriptPath backward in tailChunkSize chunks for the line carrying
// tool_use_id==toolUseID, then walks further backward — skipping every line whose top-level "type" is not
// "assistant" (an attachment, a user-role tool_result of an earlier tool call in the same message, an isMeta
// line, a metadata-only line) — to the FIRST assistant-type line, deciding hasText from it (see
// ResolveContentAddressedToolBoundary's doc comment in cmd/stores/session_queue.go for the full three-state
// contract/rationale). os.Open error (incl. transcriptPath=="") -> lineWritten=false (keep retrying).
func TailFindToolUse(transcriptPath, toolUseID string) (messageID, text string, hasText, lineWritten bool) {
	f, err := os.Open(transcriptPath)
	if err != nil {
		return "", "", false, false
	}
	defer f.Close()
	r, err := newBackwardLineReader(f)
	if err != nil {
		return "", "", false, false
	}
	foundTarget := false
	targetMessageID := ""
	for {
		line, ok := r.next()
		if !ok {
			break
		}
		var tl tailLine
		if json.Unmarshal([]byte(line), &tl) != nil {
			continue
		}
		var blocks []tailBlock
		_ = json.Unmarshal(tl.Message.Content, &blocks) // string content (user turns) fails harmlessly -> nil
		if !foundTarget {
			for _, b := range blocks {
				if b.Type == "tool_use" && b.ID == toolUseID {
					foundTarget = true
					targetMessageID = tl.Message.ID
					break
				}
			}
			continue // whether matched or not, keep walking backward for the preceding assistant-type line
		}
		if tl.Type != "assistant" {
			continue // skip every non-assistant line (attachment/tool_result/metadata/isMeta...)
		}
		if tl.Message.ID != targetMessageID {
			return targetMessageID, "", false, true // different assistant turn -> no text belongs to this tool call
		}
		for _, b := range blocks {
			if b.Type == "text" {
				return targetMessageID, b.Text, true, true
			}
		}
		return targetMessageID, "", false, true // same-id tool_use (parallel call) or thinking block -> no text
	}
	if foundTarget {
		return targetMessageID, "", false, true // no preceding assistant-type line exists at all
	}
	return "", "", false, false // toolUseID not found anywhere -> the line has not been written yet
}
