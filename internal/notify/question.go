package notify

import (
	"fmt"
	"strings"

	"github.com/Seraphli/tg-cli/internal/markdown"
)

func BuildQuestionText(data QuestionData) string {
	return buildQuestionText(data, false)
}

// BuildQuestionDescriptionText renders the complete numbered text for a split question.
func BuildQuestionDescriptionText(data QuestionData) string {
	return buildQuestionText(data, true)
}

func buildQuestionText(data QuestionData, numbered bool) string {
	firstLine := "❓ Question"
	if data.AgentName != "" {
		firstLine = "❓ [" + escapeHeaderField(data.AgentName, 128) + "] Question"
	}
	lines := buildHeader(firstLine, HeaderInfo{
		Project: data.Project, CWD: data.CWD, TmuxTarget: data.TmuxTarget,
		CLICommand: data.CLICommand, Runtime: data.Runtime, ContextUsedPct: data.ContextUsedPct,
		ContextUsedTokens: data.ContextUsedTokens, ContextWindowSize: data.ContextWindowSize,
	})
	if len(data.Questions) > 1 || numbered {
		for qIdx, q := range data.Questions {
			multiTag := ""
			if q.MultiSelect {
				multiTag = " (多选)"
			}
			lines = append(lines, "", fmt.Sprintf("<b>Q%d: %s</b>%s", qIdx+1, markdown.EscapeHTML(q.Header), multiTag))
			lines = append(lines, markdown.EscapeHTML(q.Question))
			for i, opt := range q.Options {
				prefix := fmt.Sprintf("%d.", i+1)
				if numbered {
					prefix = fmt.Sprintf("Q%d.%d", qIdx+1, i+1)
				}
				lines = append(lines, prefix+" "+markdown.EscapeHTML(opt.Label))
				if opt.Description != "" {
					lines = append(lines, "  → "+markdown.EscapeHTML(opt.Description))
				}
			}
		}
	} else if len(data.Questions) == 1 {
		q := data.Questions[0]
		if q.Header != "" {
			lines = append(lines, "", "📋 "+markdown.EscapeHTML(q.Header))
		}
		lines = append(lines, "", markdown.EscapeHTML(q.Question))
		for i, opt := range q.Options {
			lines = append(lines, fmt.Sprintf("%d. %s", i+1, markdown.EscapeHTML(opt.Label)))
			if opt.Description != "" {
				lines = append(lines, "  → "+markdown.EscapeHTML(opt.Description))
			}
		}
	} else {
		if data.Header != "" {
			lines = append(lines, "", "📋 "+markdown.EscapeHTML(data.Header))
		}
		lines = append(lines, "", markdown.EscapeHTML(data.Question))
		for i, opt := range data.Options {
			lines = append(lines, fmt.Sprintf("%d. %s", i+1, markdown.EscapeHTML(opt.Label)))
			if opt.Description != "" {
				lines = append(lines, "  → "+markdown.EscapeHTML(opt.Description))
			}
		}
	}
	return strings.Join(lines, "\n")
}

const QuestionChoicesTitle = "❓ Question choices"

// BuildQuestionChoicesText renders bounded previews for the numbered controls.
func BuildQuestionChoicesText(data QuestionData, previewRunes int) string {
	lines := []string{QuestionChoicesTitle, "See the numbered details above."}
	if previewRunes > 0 {
		for i, q := range data.Questions {
			preview := q.Question
			if q.Header != "" {
				preview = q.Header + " — " + preview
			}
			lines = append(lines, fmt.Sprintf("Q%d: %s", i+1, escapeHeaderField(preview, previewRunes)))
		}
	}
	return strings.Join(lines, "\n")
}

// QuestionOptionDisplayLabel keeps the keyboard label readable in both active and frozen cards.
func QuestionOptionDisplayLabel(label string) string {
	return truncateWithEllipsis(strings.Join(strings.Fields(label), " "), 48)
}
