package cmd

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"
	"time"
	"unicode"

	"github.com/Seraphli/tg-cli/cmd/helpers"
	"github.com/Seraphli/tg-cli/internal/notify"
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

func (p agyStatuslinePayload) publishContext(mode string) notify.RuntimeInfo {
	var model struct {
		ID          string `json:"id"`
		DisplayName string `json:"display_name"`
		Effort      string `json:"effort"`
	}
	_ = json.Unmarshal(p.Model, &model)
	runtime := notify.RuntimeInfo{Model: agyFooterField(model.DisplayName), Effort: agyFooterField(model.Effort), PermissionMode: mode}
	if runtime.Model == "" {
		runtime.Model = agyFooterField(model.ID)
	}
	if mode == "accept-edits" {
		runtime.PermissionMode = "acceptEdits"
	}
	if helpers.ValidAGYID(p.ConversationID) {
		usage, _ := p.contextUsage(os.Getenv(agyAutoCompactOverride))
		_ = helpers.WriteAGYStatus(p.ConversationID, usage, runtime)
	}
	return runtime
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
	runtime := payload.publishContext(payload.titleMode())
	name := runtime.Model
	if name == "" {
		name = "Antigravity"
	}
	parts := []string{name}
	if runtime.Effort != "" {
		parts = append(parts, runtime.Effort)
	}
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

const (
	agyTitleGroupPattern = `tg-cli-[a-f0-9]{16}`
	agyTitleHexPattern   = `(?:[a-f0-9]{2})*`
)

// NormalizeStatuslineArgs accepts the exact callback cached by older AGY processes.
func NormalizeStatuslineArgs(args []string) []string {
	if len(args) == 4 && args[0] == "agy-title" && args[1] == "--" &&
		agyTitleGroup.MatchString(args[2]) && agyTitleHex.MatchString(args[3]) {
		return []string{"statusline", "--backend", "agy", "--", args[2], args[3]}
	}
	return args
}

func runAGYStatusline(cmd *cobra.Command, args []string) error {
	if err := cobra.ExactArgs(2)(cmd, args); err != nil {
		return err
	}
	if !agyTitleGroup.MatchString(args[0]) || !agyTitleHex.MatchString(args[1]) {
		return fmt.Errorf("invalid AGY statusline installation or original command")
	}
	data, err := io.ReadAll(io.LimitReader(cmd.InOrStdin(), 1<<20))
	if err != nil {
		return err
	}
	var payload agyStatuslinePayload
	if err := json.Unmarshal(data, &payload); err != nil {
		return err
	}
	mode := payload.titleMode()
	payload.publishContext(mode)

	prior, _ := hex.DecodeString(args[1])
	title := "Antigravity"
	if len(prior) != 0 {
		ctx, cancel := context.WithTimeout(cmd.Context(), time.Second)
		defer cancel()
		process := exec.CommandContext(ctx, "sh", "-c", string(prior))
		process.Stdin = bytes.NewReader(data)
		if out, err := process.Output(); err == nil && strings.TrimSpace(string(out)) != "" {
			title = strings.Join(strings.Fields(string(out)), " ")
		}
	}
	if mode != "" {
		title += " [tg-cli-agy-mode:" + mode + "]"
	}
	if !helpers.ValidAGYID(payload.ConversationID) {
		payload.ConversationID = ""
	}
	if !agyTitleState.MatchString(payload.AgentState) {
		payload.AgentState = "unknown"
	}
	fmt.Fprintf(cmd.OutOrStdout(), "%s [tg-cli-agy:%s:%s]\n", title, payload.AgentState, payload.ConversationID)
	return nil
}

func (p agyStatuslinePayload) titleMode() string {
	if len(p.CycleMode) != 0 {
		var mode string
		if err := json.Unmarshal(p.CycleMode, &mode); err == nil {
			switch mode {
			case "plan", "accept-edits", "default":
				return mode
			}
		}
		return ""
	}
	if p.AgentState == "idle" {
		return "default"
	}
	if !helpers.ValidAGYID(p.ConversationID) {
		return ""
	}
	title := helpers.GetPaneTitle(detectTmuxTarget())
	if _, id := helpers.AGYTitleState(title); id == p.ConversationID {
		return helpers.AGYTitleMode(title)
	}
	return ""
}
