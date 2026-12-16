package helpers

import (
	"encoding/json"
	"fmt"
	"path/filepath"
	"strings"
	"time"

	"github.com/Seraphli/tg-cli/cmd/stores"
	"github.com/Seraphli/tg-cli/internal/notify"
	"github.com/gotd/td/tg"
)

func Button(text, unique string, data ...string) tg.KeyboardInlineButton {
	payload := "\f" + unique
	if len(data) > 0 && data[0] != "" {
		payload += "|" + data[0]
	}
	return tg.KeyboardInlineButton{Text: text, Type: &tg.InlineButtonTypeCallback{Data: []byte(payload)}}
}

func Row(buttons ...tg.KeyboardInlineButton) tg.KeyboardInlineButtonRow {
	return tg.KeyboardInlineButtonRow{Buttons: buttons}
}
func Keyboard(rows ...tg.KeyboardInlineButtonRow) *tg.ReplyInlineMarkup {
	if len(rows) == 0 {
		return nil
	}
	return &tg.ReplyInlineMarkup{Rows: rows}
}

// BuildPageKeyboard returns a ReplyMarkup with ◀️ N/M ▶️ inline buttons.
// Callback data format: \fp|<pageNum> (where pageNum is the 1-based page number as string).
func BuildPageKeyboard(currentPage, totalPages int) *tg.ReplyInlineMarkup {
	return BuildPageKeyboardWithExtra(currentPage, totalPages, nil)
}

// BuildPageKeyboardWithExtra returns page navigation buttons plus optional extra rows
// (e.g. permission Allow/Deny buttons).
func BuildPageKeyboardWithExtra(currentPage, totalPages int, extraRows []tg.KeyboardInlineButtonRow) *tg.ReplyInlineMarkup {
	var allRows []tg.KeyboardInlineButtonRow
	allRows = append(allRows, extraRows...)
	// Page navigation row
	var pageRow []tg.KeyboardInlineButton
	if currentPage > 1 {
		pageRow = append(pageRow, Button("◀️", "p", fmt.Sprintf("%d", currentPage-1)))
	}
	pageRow = append(pageRow, Button(fmt.Sprintf("%d/%d", currentPage, totalPages), "p", fmt.Sprintf("%d", currentPage)))
	if currentPage < totalPages {
		pageRow = append(pageRow, Button("▶️", "p", fmt.Sprintf("%d", currentPage+1)))
	}
	allRows = append(allRows, Row(pageRow...))
	return Keyboard(allRows...)
}

// RebuildAskMarkup builds the active keyboard for both full and numbered question cards.
func RebuildAskMarkup(questions []stores.QuestionMeta, body string) *tg.ReplyInlineMarkup {
	rows := askOptionRows(questions, body)
	if len(questions) > 1 || len(questions) == 1 && questions[0].MultiSelect {
		rows = append(rows, Row(Button("📤 Submit", "tool", "AskUserQuestion|submit")))
	}
	rows = append(rows, Row(Button("💬 Chat about this", "tool", "AskUserQuestion|chat")))
	rows = append(rows, Row(Button("❌ Cancel", "tool", "AskUserQuestion|cancel")))
	return Keyboard(rows...)
}

// BuildFrozenMarkup shows a terminal status or retains the options and their selected state.
func BuildFrozenMarkup(questions []stores.QuestionMeta, footer, body string) *tg.ReplyInlineMarkup {
	if footer != "" {
		return Keyboard(Row(Button(footer, "tool", "noop")))
	}
	return Keyboard(askOptionRows(questions, body)...)
}

func askOptionRows(questions []stores.QuestionMeta, body string) []tg.KeyboardInlineButtonRow {
	numbered := strings.HasPrefix(body, notify.QuestionChoicesTitle+"\n")
	var rows []tg.KeyboardInlineButtonRow
	for qIdx, q := range questions {
		pair := len(questions) == 1 && !q.MultiSelect
		for optIdx, label := range q.OptionLabels {
			display := notify.QuestionOptionDisplayLabel(label)
			if numbered {
				display = fmt.Sprintf("Q%d.%d %s", qIdx+1, optIdx+1, display)
			} else if len(questions) > 1 {
				display = fmt.Sprintf("Q%d: %s", qIdx+1, display)
			}
			if q.MultiSelect && q.SelectedOptions[optIdx] || !q.MultiSelect && q.SelectedOption == optIdx {
				display = "✅ " + display
			}
			button := Button(display, "tool", fmt.Sprintf("AskUserQuestion|%d:%d", qIdx, optIdx))
			if pair && optIdx%2 == 1 {
				rows[len(rows)-1].Buttons = append(rows[len(rows)-1].Buttons, button)
			} else {
				rows = append(rows, Row(button))
			}
		}
	}
	return rows
}

// BuildFrozenPermMarkup creates frozen markup for PermissionRequest showing the selected decision.
func BuildFrozenPermMarkup(selectedDecision string, suggestionLabel string) *tg.ReplyInlineMarkup {
	return Keyboard(frozenPermRows(selectedDecision, suggestionLabel)...)
}

func frozenPermRows(selectedDecision string, suggestionLabel string) []tg.KeyboardInlineButtonRow {
	if strings.Contains(selectedDecision, "Cancel") {
		return []tg.KeyboardInlineButtonRow{Row(Button("❌ Cancelled", "perm", "noop"))}
	}

	allowLabel := "Allow"
	denyLabel := "Deny"
	if selectedDecision == "allow" {
		allowLabel = "✅ Allow"
	} else if selectedDecision == "deny" {
		denyLabel = "✅ Deny"
	}

	rows := []tg.KeyboardInlineButtonRow{Row(
		Button(allowLabel, "perm", "allow"),
		Button(denyLabel, "perm", "deny"),
	)}

	if suggestionLabel != "" {
		label := suggestionLabel
		if selectedDecision == "sAll" || strings.HasPrefix(selectedDecision, "s") {
			label = "✅ " + suggestionLabel
		}
		rows = append(rows, Row(Button(label, "perm", "sAll")))
	}

	return rows
}

// BuildAnswers builds a map of question text to selected answer label.
func BuildAnswers(questions []stores.QuestionMeta) map[string]string {
	answers := make(map[string]string)
	for _, q := range questions {
		if q.MultiSelect {
			var selected []string
			for oi := 0; oi < q.NumOptions; oi++ {
				if q.SelectedOptions[oi] {
					selected = append(selected, q.OptionLabels[oi])
				}
			}
			answers[q.QuestionText] = strings.Join(selected, ", ")
		} else if q.SelectedOption >= 0 {
			answers[q.QuestionText] = q.OptionLabels[q.SelectedOption]
		}
	}
	return answers
}

// BuildResumeKeyboard builds an inline keyboard with one button per session.
func BuildResumeKeyboard(sessions []SessionListEntry) *tg.ReplyInlineMarkup {
	var rows []tg.KeyboardInlineButtonRow
	for i, s := range sessions {
		label := fmt.Sprintf("%d • %s", i+1, RelativeTime(s.Modified))
		rows = append(rows, Row(Button(label, "resume", s.SessionID)))
	}
	return Keyboard(rows...)
}

// RelativeTime formats a time as a human-readable relative string.
func RelativeTime(t time.Time) string {
	d := time.Since(t)
	switch {
	case d < time.Hour:
		return fmt.Sprintf("%dm ago", int(d.Minutes()))
	case d < 24*time.Hour:
		return fmt.Sprintf("%dh ago", int(d.Hours()))
	default:
		return fmt.Sprintf("%dd ago", int(d.Hours()/24))
	}
}

// ParseSuggestionLabel parses suggestions and returns a short button label and a detailed description.
func ParseSuggestionLabel(suggestionsRaw json.RawMessage) (btnLabel string, description string) {
	var suggestions []json.RawMessage
	json.Unmarshal(suggestionsRaw, &suggestions)
	if len(suggestions) == 0 {
		return "", ""
	}
	var descs []string
	for _, s := range suggestions {
		var sug struct {
			Type         string   `json:"type"`
			Tool         string   `json:"tool"`
			AllowPattern string   `json:"allow_pattern"`
			Mode         string   `json:"mode"`
			Directories  []string `json:"directories"`
			Rules        []struct {
				ToolName    string `json:"toolName"`
				RuleContent string `json:"ruleContent"`
			} `json:"rules"`
		}
		json.Unmarshal(s, &sug)
		var desc string
		switch sug.Type {
		case "addDirectories":
			dir := ""
			if len(sug.Directories) > 0 {
				dir = filepath.Base(sug.Directories[len(sug.Directories)-1])
			}
			desc = "allow access to " + dir + "/"
		case "addRules":
			var ruleParts []string
			for _, r := range sug.Rules {
				rc := strings.ReplaceAll(r.RuleContent, "//", "/")
				if strings.Contains(rc, " ") {
					rc = "*"
				}
				if rc != "*" {
					// Show only the last meaningful path component + glob (e.g., ".tg-cli/**")
					parts := strings.Split(rc, "/")
					for i := len(parts) - 1; i >= 0; i-- {
						if parts[i] != "" && parts[i] != "**" && parts[i] != "*" {
							rc = parts[i] + "/" + strings.Join(parts[i+1:], "/")
							break
						}
					}
				}
				if rc != "*" {
					ruleParts = append(ruleParts, rc)
				}
			}
			if len(ruleParts) > 0 {
				desc = "don't ask again for: " + strings.Join(ruleParts, ", ")
			} else {
				desc = "don't ask again"
			}
		case "toolAlwaysAllow":
			desc = "always allow " + sug.Tool
		case "setMode":
			desc = "switch to " + sug.Mode + " mode"
		default:
			toolName := sug.Tool
			allowPattern := sug.AllowPattern
			if toolName == "" && len(sug.Rules) > 0 {
				toolName = sug.Rules[0].ToolName
				if allowPattern == "" {
					allowPattern = sug.Rules[0].RuleContent
				}
			}
			if allowPattern != "" {
				allowPattern = strings.ReplaceAll(allowPattern, "//", "/")
			}
			desc = "always allow"
			if toolName != "" {
				desc += " " + toolName
			}
			if allowPattern != "" && allowPattern != "*" {
				if strings.Contains(allowPattern, " ") {
					allowPattern = "*"
				}
				if allowPattern != "*" {
					desc += " (" + allowPattern + ")"
				}
			}
		}
		descs = append(descs, desc)
	}
	return "Always Allow", strings.Join(descs, "; ")
}
