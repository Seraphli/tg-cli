package helpers

import (
	"bufio"
	"encoding/json"
	"os"
	"strings"
)

// ParseCodexTranscript parses Codex JSONL transcript format.
// Codex format: {"type":"response_item","timestamp":"...","payload":{"type":"message","role":"user/assistant","content":[{"type":"input_text/output_text","text":"..."}]}}
func ParseCodexTranscript(f *os.File, noTools bool, filteredTools map[string]bool, formatToolDetail func(string, map[string]interface{}) string) []TranscriptLogEntry {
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
			Payload   json.RawMessage `json:"payload"`
		}
		if json.Unmarshal([]byte(line), &raw) != nil {
			continue
		}
		if raw.Type != "response_item" {
			continue
		}
		var payload struct {
			Type    string `json:"type"`
			Role    string `json:"role"`
			Content []struct {
				Type  string                 `json:"type"`
				Text  string                 `json:"text"`
				Name  string                 `json:"name"`
				Input map[string]interface{} `json:"input"`
			} `json:"content"`
		}
		if json.Unmarshal(raw.Payload, &payload) != nil {
			continue
		}
		// Handle function_call (tool invocation)
		if payload.Type == "function_call" {
			var fc struct {
				Name      string `json:"name"`
				Arguments string `json:"arguments"`
				CallID    string `json:"call_id"`
			}
			if json.Unmarshal(raw.Payload, &fc) == nil && fc.Name != "" {
				detail := fc.Arguments
				if len(detail) > 200 {
					detail = detail[:200] + "..."
				}
				if noTools && filteredTools[fc.Name] {
					continue
				}
				entries = append(entries, TranscriptLogEntry{
					Type: "assistant", Timestamp: raw.Timestamp,
					Tool: fc.Name, ToolDetail: detail,
				})
			}
			continue
		}
		// Skip function_call_output and reasoning
		if payload.Type == "function_call_output" || payload.Type == "reasoning" {
			continue
		}
		if payload.Type != "message" {
			continue
		}
		if payload.Role != "user" && payload.Role != "assistant" {
			continue
		}
		var textParts []string
		toolName := ""
		toolDetail := ""
		for _, c := range payload.Content {
			if c.Type == "input_text" || c.Type == "output_text" || c.Type == "text" {
				if c.Text != "" {
					textParts = append(textParts, c.Text)
				}
			} else if c.Type == "function_call" {
				if toolName == "" {
					toolName = c.Name
					toolDetail = formatToolDetail(c.Name, c.Input)
				}
			}
		}
		if len(textParts) == 0 && toolName == "" {
			continue
		}
		if noTools && toolName != "" && filteredTools[toolName] && len(textParts) == 0 {
			continue
		}
		entryType := "user"
		if payload.Role == "assistant" {
			entryType = "assistant"
		}
		entries = append(entries, TranscriptLogEntry{
			Type:       entryType,
			Timestamp:  raw.Timestamp,
			Text:       strings.Join(textParts, "\n"),
			Tool:       toolName,
			ToolDetail: toolDetail,
		})
	}
	return entries
}
