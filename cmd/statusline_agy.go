package cmd

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"strings"
	"unicode"

	"github.com/Seraphli/tg-cli/cmd/helpers"
	"github.com/spf13/cobra"
)

const agyAutoCompactOverride = "AGY_CLI_AUTO_COMPACT_OVERRIDE"

type agyStatuslinePayload struct {
	ConversationID string          `json:"conversation_id"`
	AgentState     string          `json:"agent_state"`
	CycleMode      json.RawMessage `json:"cycle_mode"`
	Model          json.RawMessage `json:"model"`
	ContextWindow  json.RawMessage `json:"context_window"`
}

func (p agyStatuslinePayload) contextUsage(override string) (helpers.ContextUsage, bool) {
	var window struct {
		Size      int      `json:"context_window_size"`
		Used      *float64 `json:"used_percentage"`
		Remaining *float64 `json:"remaining_percentage"`
		Tokens    *int     `json:"total_input_tokens"`
	}
	if json.Unmarshal(p.ContextWindow, &window) != nil || window.Size <= 0 {
		return helpers.ContextUsage{}, false
	}
	usage := helpers.ContextUsage{WindowSize: window.Size, Official: true}
	if window.Tokens != nil && *window.Tokens >= 0 {
		usage.UsedTokens = *window.Tokens
		if threshold := helpers.AGYOverrideThreshold(override, window.Size); threshold > 0 {
			usage.WindowSize = threshold
			usage.Percent = 100 * float64(usage.UsedTokens) / float64(threshold)
			return usage, true
		}
	}
	switch {
	case window.Used != nil && *window.Used >= 0:
		usage.Percent = *window.Used
	case window.Remaining != nil && *window.Remaining >= 0 && *window.Remaining <= 100:
		usage.Percent = 100 - *window.Remaining
	case window.Tokens != nil && *window.Tokens >= 0:
		usage.Percent = 100 * float64(usage.UsedTokens) / float64(window.Size)
	default:
		return helpers.ContextUsage{}, false
	}
	return usage, true
}

func (p agyStatuslinePayload) publishContext() {
	if !helpers.ValidAGYID(p.ConversationID) {
		return
	}
	if usage, ok := p.contextUsage(os.Getenv(agyAutoCompactOverride)); ok {
		_ = helpers.WriteContextSnapshot(p.ConversationID, "agy", usage)
	}
}

func runAGYFooter(cmd *cobra.Command, args []string) error {
	if len(args) > 1 || (len(args) == 1 && !agyTitleGroup.MatchString(args[0])) {
		return fmt.Errorf("invalid AGY statusline installation")
	}
	data, err := io.ReadAll(io.LimitReader(cmd.InOrStdin(), 1<<20))
	if err != nil {
		return err
	}
	var payload agyStatuslinePayload
	if err := json.Unmarshal(data, &payload); err != nil {
		return err
	}
	var model struct {
		ID          string `json:"id"`
		DisplayName string `json:"display_name"`
		Effort      string `json:"effort"`
	}
	_ = json.Unmarshal(payload.Model, &model)
	name := agyFooterField(model.DisplayName)
	if name == "" {
		name = agyFooterField(model.ID)
	}
	if name == "" {
		name = "Antigravity"
	}
	parts := []string{name}
	if effort := agyFooterField(model.Effort); effort != "" {
		parts = append(parts, effort)
	}
	payload.publishContext()
	contextField := "Context —"
	if helpers.ValidAGYID(payload.ConversationID) {
		if usage, ok := helpers.ReadContextSnapshot(payload.ConversationID); ok {
			contextField = fmt.Sprintf("Context %d%%", int(usage.Percent))
		}
	}
	_, err = fmt.Fprintln(cmd.OutOrStdout(), strings.Join(append(parts, contextField), " · "))
	return err
}

func agyFooterField(field string) string {
	field = strings.Map(func(r rune) rune {
		if unicode.IsSpace(r) {
			return ' '
		}
		if unicode.IsControl(r) {
			return -1
		}
		return r
	}, field)
	return strings.Join(strings.Fields(field), " ")
}
