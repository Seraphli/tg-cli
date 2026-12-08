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
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/Seraphli/tg-cli/cmd/helpers"
	"github.com/spf13/cobra"
)

const (
	agyTitleGroupPattern = `tg-cli-[a-f0-9]{16}`
	agyTitleHexPattern   = `(?:[a-f0-9]{2})*`
)

var (
	agyTitleGroup = regexp.MustCompile(`^` + agyTitleGroupPattern + `$`)
	agyTitleHex   = regexp.MustCompile(`^` + agyTitleHexPattern + `$`)
	agyTitleState = regexp.MustCompile(`^[a-z_]+$`)
)

var StatuslineCmd = newStatuslineCommand()

func newStatuslineCommand() *cobra.Command {
	var backend string
	command := &cobra.Command{
		Use:   "statusline",
		Short: "Process a Claude Code or Antigravity statusline",
		RunE: func(cmd *cobra.Command, args []string) error {
			switch backend {
			case "cc":
				return runStatusline(cmd, args)
			case "agy":
				return runAGYStatusline(cmd, args)
			case "agy-footer":
				return runAGYFooter(cmd, args)
			default:
				return fmt.Errorf("unknown statusline backend %q (expected cc, agy or agy-footer)", backend)
			}
		},
	}
	command.Flags().StringVar(&backend, "backend", "cc", "Statusline backend (cc, agy or agy-footer)")
	return command
}

// NormalizeStatuslineArgs accepts the exact callback cached by older AGY processes.
func NormalizeStatuslineArgs(args []string) []string {
	if len(args) == 4 && args[0] == "agy-title" && args[1] == "--" &&
		agyTitleGroup.MatchString(args[2]) && agyTitleHex.MatchString(args[3]) {
		return []string{"statusline", "--backend", "agy", "--", args[2], args[3]}
	}
	return args
}

func runStatusline(cmd *cobra.Command, args []string) error {
	raw, err := io.ReadAll(os.Stdin)
	if err != nil {
		return err
	}
	// Write raw input to stdout for pipeline chaining
	os.Stdout.Write(raw)

	var payload struct {
		SessionID     string          `json:"session_id"`
		ContextWindow json.RawMessage `json:"context_window"`
		RateLimits    json.RawMessage `json:"rate_limits"`
	}
	if err := json.Unmarshal(raw, &payload); err != nil {
		return nil
	}
	if payload.SessionID == "" {
		return nil
	}

	dir := filepath.Join(os.TempDir(), "tg-cli", "context")
	if err := os.MkdirAll(dir, 0755); err != nil {
		return err
	}
	saveData := map[string]interface{}{}
	if payload.ContextWindow != nil {
		var fields map[string]interface{}
		if json.Unmarshal(payload.ContextWindow, &fields) == nil && fields != nil {
			saveData = fields
		}
	}
	if len(payload.RateLimits) > 0 && string(payload.RateLimits) != "null" {
		var rl map[string]interface{}
		if json.Unmarshal(payload.RateLimits, &rl) == nil && len(rl) > 0 {
			saveData["rate_limits"] = rl
		}
	}
	out, _ := json.Marshal(saveData)
	return os.WriteFile(filepath.Join(dir, payload.SessionID+".json"), out, 0644)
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
	payload.publishContext()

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
	if mode := payload.titleMode(); mode != "" {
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
