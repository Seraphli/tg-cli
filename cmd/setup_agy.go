package cmd

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"

	"github.com/Seraphli/tg-cli/cmd/helpers"
	"github.com/Seraphli/tg-cli/internal/config"
)

var agyEvents = []string{"SessionStart", "PreInvocation", "PostInvocation", "PreToolUse", "PostToolUse", "Stop"}
var agyTitleWrapper = regexp.MustCompile(`^.+ (agy-title|statusline --backend agy) -- (` + agyTitleGroupPattern + `) "(` + agyTitleHexPattern + `)"$`)
var agyFooterWrapper = regexp.MustCompile(`^'(?:[^']|'\\'')+' statusline --backend agy-footer -- (` + agyTitleGroupPattern + `)$`)

func agyInstallGroup() string {
	digest := sha256.Sum256([]byte(filepath.Clean(config.GetConfigDir())))
	return fmt.Sprintf("tg-cli-%x", digest[:8])
}

func agyStatuslineCommand(binary, group, originalHex string) string {
	return fmt.Sprintf("%s statusline --backend agy -- %s \"%s\"", agyShellArg(binary), group, originalHex)
}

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

func configureAGY(home, binary string, port int, uninstall, enableFooter bool) error {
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
	title, original, err := readAGYTitle(settingsFile, settings)
	if err != nil {
		return err
	}
	group := agyInstallGroup()
	wrapped := agyTitleWrapper.FindStringSubmatch(original)
	footerChanged := updateAGYFooter(settings, binary, group, enableFooter, uninstall)
	if uninstall {
		if _, ownsHooks := hooks[group]; ownsHooks {
			delete(hooks, group)
			if err := writeAGYConfig(hookFile, hooks); err != nil {
				return err
			}
		}
		if len(wrapped) != 0 && wrapped[2] == group {
			decoded, err := hex.DecodeString(wrapped[3])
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
		if footerChanged {
			return writeAGYConfig(settingsFile, settings)
		}
		return nil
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
		return writeAGYTitle(settingsFile, settings, title, agyStatuslineCommand(binary, group, hex.EncodeToString([]byte(original))))
	}
	if wrapped[1] == "agy-title" && wrapped[2] == group {
		return writeAGYTitle(settingsFile, settings, title, agyStatuslineCommand(binary, group, wrapped[3]))
	}
	if footerChanged {
		return writeAGYConfig(settingsFile, settings)
	}
	return nil
}

func updateAGYFooter(settings map[string]json.RawMessage, binary, group string, enable, uninstall bool) bool {
	footer := make(map[string]json.RawMessage)
	var prior string
	if raw, exists := settings["statusLine"]; exists {
		if json.Unmarshal(raw, &footer) != nil || json.Unmarshal(footer["command"], &prior) != nil {
			return false
		}
		match := agyFooterWrapper.FindStringSubmatch(prior)
		if len(match) == 0 || match[1] != group {
			return false
		}
		if uninstall {
			delete(settings, "statusLine")
			return true
		}
	} else if !enable || uninstall {
		return false
	} else {
		footer["type"] = agyJSON("command")
	}
	command := fmt.Sprintf("%s statusline --backend agy-footer -- %s", agyShellArg(binary), group)
	if command == prior {
		return false
	}
	footer["command"] = agyJSON(command)
	settings["statusLine"] = agyJSON(footer)
	return true
}

func readAGYTitle(settingsFile string, settings map[string]json.RawMessage) (map[string]json.RawMessage, string, error) {
	title := make(map[string]json.RawMessage)
	if raw := settings["title"]; len(raw) != 0 {
		if err := json.Unmarshal(raw, &title); err != nil || title == nil {
			return nil, "", fmt.Errorf("%s: title must be a JSON object", settingsFile)
		}
	}
	var original string
	if raw := title["command"]; len(raw) != 0 {
		if err := json.Unmarshal(raw, &original); err != nil {
			return nil, "", fmt.Errorf("%s: title.command must be a string", settingsFile)
		}
	}
	return title, original, nil
}

func writeAGYTitle(settingsFile string, settings, title map[string]json.RawMessage, command string) error {
	title["command"] = agyJSON(command)
	settings["title"] = agyJSON(title)
	return writeAGYConfig(settingsFile, settings)
}

func migrateAGYSettings(home, binary string) error {
	settingsFile := filepath.Join(helpers.AGYConfigDir(home), "settings.json")
	settings, err := readAGYConfig(settingsFile)
	if err != nil {
		return err
	}
	title, original, err := readAGYTitle(settingsFile, settings)
	if err != nil {
		return err
	}
	wrapped := agyTitleWrapper.FindStringSubmatch(original)
	group := agyInstallGroup()
	footerChanged := updateAGYFooter(settings, binary, group, false, false)
	if len(wrapped) != 0 && wrapped[1] == "agy-title" && wrapped[2] == group {
		return writeAGYTitle(settingsFile, settings, title, agyStatuslineCommand(binary, group, wrapped[3]))
	}
	if footerChanged {
		return writeAGYConfig(settingsFile, settings)
	}
	return nil
}
