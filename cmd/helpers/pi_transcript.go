package helpers

import (
	"bufio"
	"encoding/json"
	"os"
	"strings"
)

// ParsePiTranscript parses pi v3 JSONL transcript format.
// pi v3 format: a header line {"type":"session",...} followed by
// {"type":"message","message":{"role":"user/assistant/toolResult","content":...,"stopReason":"..."}} lines.
// user content is EITHER a plain string OR an array of {"type":"text","text":"..."} blocks.
// assistant content is an array of typed blocks: "text" (field text), "thinking" (skipped),
// and "toolCall" (fields name + arguments). toolResult roles are skipped (mirrors codex skipping tool results).
// Assistant stopReason is one of {stop, length, toolUse, error, aborted}; a TERMINAL stopReason is any of
// {stop, length, error, aborted} (NOT toolUse). The parser emits all message entries regardless of stopReason;
// latest-assistant-text extraction for the delivery path lives elsewhere (delivery is live streaming).
func ParsePiTranscript(f *os.File, noTools bool, filteredTools map[string]bool, formatToolDetail func(string, map[string]interface{}) string) []TranscriptLogEntry {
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
			Timestamp string          `json:"timestamp"`
			Message   json.RawMessage `json:"message"`
		}
		if json.Unmarshal([]byte(line), &raw) != nil {
			continue
		}
		// Skip the session header and any non-message line.
		if raw.Type != "message" {
			continue
		}
		var msg struct {
			Role       string          `json:"role"`
			Content    json.RawMessage `json:"content"`
			StopReason string          `json:"stopReason"`
		}
		if json.Unmarshal(raw.Message, &msg) != nil {
			continue
		}
		if msg.Role == "user" {
			// content is EITHER a plain string OR an array of {"type":"text","text":...} blocks.
			var contentStr string
			if json.Unmarshal(msg.Content, &contentStr) == nil {
				if contentStr != "" {
					entries = append(entries, TranscriptLogEntry{Type: "user", Timestamp: raw.Timestamp, Text: contentStr})
				}
				continue
			}
			var contentArr []struct {
				Type string `json:"type"`
				Text string `json:"text"`
			}
			if json.Unmarshal(msg.Content, &contentArr) != nil {
				continue
			}
			var parts []string
			for _, c := range contentArr {
				if c.Type == "text" && c.Text != "" {
					parts = append(parts, c.Text)
				}
			}
			if len(parts) > 0 {
				entries = append(entries, TranscriptLogEntry{Type: "user", Timestamp: raw.Timestamp, Text: strings.Join(parts, "\n")})
			}
		} else if msg.Role == "assistant" {
			var contentBlocks []struct {
				Type      string          `json:"type"`
				Text      string          `json:"text"`
				Name      string          `json:"name"`
				Arguments json.RawMessage `json:"arguments"`
			}
			if json.Unmarshal(msg.Content, &contentBlocks) != nil {
				continue
			}
			var textParts []string
			toolName := ""
			toolDetail := ""
			for _, b := range contentBlocks {
				switch b.Type {
				case "text":
					if b.Text != "" {
						textParts = append(textParts, b.Text)
					}
				case "thinking":
					// Skip reasoning blocks entirely.
				case "toolCall":
					// Use the first toolCall for the tool/tool_detail fields. Item B: call the formatToolDetail
					// callback the way the CC and codex parsers do (this parser previously took the callback but
					// NEVER invoked it, hardcoding the raw arguments JSON). Unmarshal the arguments OBJECT and
					// pass it with the tool name normalised to the canonical CC name (NormalizePiToolName), so
					// the CC-keyed formatters render a clean detail (e.g. the bash command) instead of raw JSON.
					// entry.Tool keeps pi's ACTUAL lowercase name (O2 — the session-log label reflects what pi
					// ran; --no-tools filtering, keyed on CC names, is unchanged).
					if toolName == "" {
						toolName = b.Name
						var argMap map[string]interface{}
						if json.Unmarshal(b.Arguments, &argMap) == nil {
							toolDetail = formatToolDetail(NormalizePiToolName(b.Name), argMap)
						}
					}
				}
			}
			if len(textParts) == 0 && toolName == "" {
				continue
			}
			// When no_tools=true: skip an entry that is only a filtered tool call (no text).
			if noTools && toolName != "" && filteredTools[toolName] && len(textParts) == 0 {
				continue
			}
			entries = append(entries, TranscriptLogEntry{
				Type:       "assistant",
				Timestamp:  raw.Timestamp,
				Text:       strings.Join(textParts, "\n"),
				Tool:       toolName,
				ToolDetail: toolDetail,
			})
		}
		// role == "toolResult" (and any other role) is skipped, mirroring codex which skips tool results.
	}
	return entries
}
