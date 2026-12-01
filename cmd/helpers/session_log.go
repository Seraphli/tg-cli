package helpers

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/Seraphli/tg-cli/cmd/stores"
)

func ReadSessionLog(info *stores.SessionInfo, sessionID string, maxLines int, noTools bool) ([]TranscriptLogEntry, error) {
	path := info.TranscriptPath
	if path == "" {
		home, _ := os.UserHomeDir()
		path = filepath.Join(home, ".claude", "projects", ProjectSlug(info.CWD), sessionID+".jsonl")
	}
	file, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	// Tools that are filtered out when no_tools=true (AskUserQuestion is NOT in this list)
	filteredTools := map[string]bool{
		"Bash": true, "Read": true, "Write": true, "Edit": true,
		"Glob": true, "Grep": true, "Agent": true, "WebFetch": true,
		"WebSearch": true, "NotebookEdit": true,
	}
	// formatToolDetail formats human-readable tool details based on tool name and input
	formatToolDetail := func(toolName string, input map[string]interface{}) string {
		truncate := func(s string, n int) string {
			if len(s) > n {
				return s[:n] + "..."
			}
			return s
		}
		switch toolName {
		case "AskUserQuestion":
			// AskUserQuestion input has a "questions" array
			if questions, ok := input["questions"].([]interface{}); ok && len(questions) > 0 {
				var parts []string
				for qi, q := range questions {
					qMap, _ := q.(map[string]interface{})
					if qMap == nil {
						continue
					}
					header, _ := qMap["header"].(string)
					question, _ := qMap["question"].(string)
					line := fmt.Sprintf("Q%d %q: %s", qi+1, header, question)
					if opts, ok := qMap["options"].([]interface{}); ok {
						for i, o := range opts {
							oMap, _ := o.(map[string]interface{})
							if oMap != nil {
								label, _ := oMap["label"].(string)
								line += fmt.Sprintf("\n  %d. %s", i+1, label)
							} else {
								line += fmt.Sprintf("\n  %d. %v", i+1, o)
							}
						}
					}
					parts = append(parts, line)
				}
				return strings.Join(parts, "\n")
			}
			return "AskUserQuestion"
		case "Bash":
			cmd, _ := input["command"].(string)
			desc, _ := input["description"].(string)
			if desc != "" {
				return truncate(cmd, 200) + "\nℹ️ " + desc
			}
			return truncate(cmd, 200)
		case "Edit":
			fp, _ := input["file_path"].(string)
			oldStr, _ := input["old_string"].(string)
			newStr, _ := input["new_string"].(string)
			detail := fp
			if oldStr != "" {
				detail += "\nOld: " + truncate(oldStr, 80)
			}
			if newStr != "" {
				detail += "\nNew: " + truncate(newStr, 80)
			}
			return detail
		case "Write", "Read":
			fp, _ := input["file_path"].(string)
			if fp == "" {
				fp, _ = input["path"].(string) // pi's field is `path`
			}
			return fp
		case "ls": // pi (lowercase, no CC analogue): the listed directory path
			p, _ := input["path"].(string)
			return p
		case "Glob", "Grep":
			pat, _ := input["pattern"].(string)
			return pat
		case "Agent":
			desc, _ := input["description"].(string)
			return truncate(desc, 200)
		default:
			return toolName
		}
	}
	var result []TranscriptLogEntry
	switch info.Backend {
	case "codex":
		result = ParseCodexTranscript(file, noTools, filteredTools, formatToolDetail)
	case "pi":
		result = ParsePiTranscript(file, noTools, filteredTools, formatToolDetail)
	case "agy":
		result = ParseAGYTranscript(file, noTools, filteredTools, formatToolDetail)
	default:
		result = ParseCCTranscript(file, noTools, filteredTools, formatToolDetail)
	}
	if len(result) > maxLines {
		result = result[len(result)-maxLines:]
	}
	return result, nil
}
