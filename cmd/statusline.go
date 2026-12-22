package cmd

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"

	"github.com/Seraphli/tg-cli/cmd/helpers"
	"github.com/spf13/cobra"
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

func runStatusline(cmd *cobra.Command, args []string) error {
	raw, err := io.ReadAll(os.Stdin)
	if err != nil {
		return err
	}
	// Write raw input to stdout for pipeline chaining
	os.Stdout.Write(raw)

	var payload struct {
		Model         json.RawMessage `json:"model"`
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
	delete(saveData, "model")
	var model helpers.CCModel
	if json.Unmarshal(payload.Model, &model) == nil && model.ID != "" && model.DisplayName != "" {
		saveData["model"] = model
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
