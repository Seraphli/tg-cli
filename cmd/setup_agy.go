package cmd

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/Seraphli/tg-cli/cmd/helpers"
	"github.com/Seraphli/tg-cli/internal/config"
	"github.com/spf13/cobra"
)

var agyEvents = []string{"SessionStart", "PreInvocation", "PostInvocation", "PreToolUse", "PostToolUse", "Stop"}
var agyTitleWrapper = regexp.MustCompile(`^.+ agy-title -- (tg-cli-[a-f0-9]+) "([a-f0-9]*)"$`)
var agyTitleState = regexp.MustCompile(`^[a-z_]+$`)

func agyShellArg(value string) string {
	return "'" + strings.ReplaceAll(value, "'", "'\\"+"''") + "'"
}

func readAGYConfig(path string) (map[string]json.RawMessage, error) {
	object := make(map[string]json.RawMessage)
	data, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return object, nil
	}
	if err != nil {
		return nil, err
	}
	if err = json.Unmarshal(data, &object); err != nil || object == nil {
		return nil, fmt.Errorf("%s must be a JSON object: %v", path, err)
	}
	return object, nil
}

func writeAGYConfig(path string, object map[string]json.RawMessage) error {
	data, err := json.MarshalIndent(object, "", "  ")
	if err != nil {
		return err
	}
	data = append(data, '\n')
	if current, err := os.ReadFile(path); err == nil && bytes.Equal(data, current) {
		return nil
	}
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0700); err != nil {
		return err
	}
	file, err := os.CreateTemp(dir, ".tg-cli-agy-*")
	if err != nil {
		return err
	}
	defer os.Remove(file.Name())
	_, err = file.Write(data)
	if closeErr := file.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return err
	}
	return os.Rename(file.Name(), path)
}

func agyJSON(value interface{}) json.RawMessage {
	data, _ := json.Marshal(value)
	return data
}

func configureAGY(home, binary string, port int, uninstall bool) error {
	dir := helpers.AGYConfigDir(home)
	if _, err := exec.LookPath("agy"); err != nil {
		if _, err := os.Stat(dir); os.IsNotExist(err) {
			return nil
		}
	}
	hookFile := filepath.Join(dir, "hooks.json")
	shared := filepath.Join(home, ".gemini", "config")
	if _, err := os.Stat(filepath.Join(shared, ".migrated")); err == nil {
		hookFile = filepath.Join(shared, "hooks.json")
	}
	settingsFile := filepath.Join(dir, "settings.json")
	onboardingFile := filepath.Join(dir, "cache", "onboarding.json")
	hooks, err := readAGYConfig(hookFile)
	if err != nil {
		return err
	}
	settings, err := readAGYConfig(settingsFile)
	if err != nil {
		return err
	}
	title := make(map[string]json.RawMessage)
	if raw := settings["title"]; len(raw) != 0 {
		if err := json.Unmarshal(raw, &title); err != nil || title == nil {
			return fmt.Errorf("%s: title must be a JSON object", settingsFile)
		}
	}
	var original string
	if raw := title["command"]; len(raw) != 0 {
		if err := json.Unmarshal(raw, &original); err != nil {
			return fmt.Errorf("%s: title.command must be a string", settingsFile)
		}
	}
	digest := sha256.Sum256([]byte(filepath.Clean(config.GetConfigDir())))
	group := fmt.Sprintf("tg-cli-%x", digest[:8])
	wrapped := agyTitleWrapper.FindStringSubmatch(original)
	if uninstall {
		if _, ownsHooks := hooks[group]; ownsHooks {
			delete(hooks, group)
			if err := writeAGYConfig(hookFile, hooks); err != nil {
				return err
			}
		}
		if len(wrapped) == 0 || wrapped[1] != group {
			return nil
		}
		decoded, err := hex.DecodeString(wrapped[2])
		if err != nil {
			return err
		}
		if len(decoded) == 0 {
			delete(title, "command")
		} else {
			title["command"] = agyJSON(string(decoded))
		}
		if len(title) == 0 {
			delete(settings, "title")
		} else {
			settings["title"] = agyJSON(title)
		}
		return writeAGYConfig(settingsFile, settings)
	}

	onboarding, err := readAGYConfig(onboardingFile)
	if err != nil {
		return err
	}
	if len(onboarding["onboardingComplete"]) == 0 {
		for _, key := range []string{"consumerOnboardingComplete", "enterpriseOnboardingComplete", "onboardingComplete"} {
			if len(onboarding[key]) == 0 {
				onboarding[key] = agyJSON(true)
			}
		}
		if err := writeAGYConfig(onboardingFile, onboarding); err != nil {
			return err
		}
	}
	hookCommand := agyShellArg(binary) + " --config-dir " + agyShellArg(config.GetConfigDir()) +
		" hook --port " + strconv.Itoa(port) + " --backend agy"
	entries := map[string]interface{}{"enabled": true}
	for _, event := range agyEvents {
		commands := []map[string]interface{}{{"type": "command", "command": hookCommand, "timeout": 5}}
		if event == "PreToolUse" || event == "PostToolUse" {
			entries[event] = []map[string]interface{}{{"matcher": "", "hooks": commands}}
		} else {
			entries[event] = commands
		}
	}
	hooks[group] = agyJSON(entries)
	if err := writeAGYConfig(hookFile, hooks); err != nil {
		return err
	}
	if len(wrapped) == 0 {
		title["command"] = agyJSON(fmt.Sprintf("%s agy-title -- %s \"%x\"", agyShellArg(binary), group, original))
		settings["title"] = agyJSON(title)
		return writeAGYConfig(settingsFile, settings)
	}
	return nil
}

var AGYTitleCmd = &cobra.Command{
	Use:    "agy-title -- <installation> <original-command>",
	Hidden: true,
	Args:   cobra.ExactArgs(2),
	RunE: func(cmd *cobra.Command, args []string) error {
		data, err := io.ReadAll(io.LimitReader(cmd.InOrStdin(), 1<<20))
		if err != nil {
			return err
		}
		var state struct {
			State string `json:"agent_state"`
			ID    string `json:"conversation_id"`
		}
		if err := json.Unmarshal(data, &state); err != nil {
			return err
		}
		prior, err := hex.DecodeString(args[1])
		if err != nil {
			return err
		}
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
		if !helpers.ValidAGYID(state.ID) {
			state.ID = ""
		}
		if !agyTitleState.MatchString(state.State) {
			state.State = "unknown"
		}
		fmt.Fprintf(cmd.OutOrStdout(), "%s [tg-cli-agy:%s:%s]\n", title, state.State, state.ID)
		return nil
	},
}
