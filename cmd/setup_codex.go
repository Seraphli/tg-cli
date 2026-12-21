package cmd

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/Seraphli/tg-cli/internal/notify"
)

// InstallCodexHooks registers the tg-cli Codex hooks in CODEX_HOME/hooks.json and
// enables the stable `hooks` feature in config.toml (migrating the legacy experimental
// `codex_hooks` flag). It is idempotent: existing tg-cli hook entries are replaced, and
// the config.toml hooks/codex_hooks line is rewritten in place. home is the user home dir
// (used only when CODEX_HOME is unset); hookCommand is the "<bin> hook --port <port>"
// string substituted for the HOOK_CMD placeholder. Reused by both `tg-cli setup` and
// `tg-cli service upgrade` so the two stay consistent.
func InstallCodexHooks(home, hookCommand string) error {
	codexHome := os.Getenv("CODEX_HOME")
	if codexHome == "" {
		codexHome = filepath.Join(home, ".codex")
	}
	if err := os.MkdirAll(codexHome, 0755); err != nil {
		return fmt.Errorf("create codex home: %w", err)
	}
	codexHooksPath := filepath.Join(codexHome, "hooks.json")
	// Read template and replace HOOK_CMD placeholder
	codexTemplate := strings.ReplaceAll(string(codexConfigJSON), "HOOK_CMD", hookCommand)
	// Read existing hooks.json if present
	var codexHooks map[string]interface{}
	if data, err := os.ReadFile(codexHooksPath); err == nil {
		json.Unmarshal(data, &codexHooks)
	}
	if codexHooks == nil {
		codexHooks = make(map[string]interface{})
	}
	// Snapshot the existing hooks before merging so we can report what actually changed.
	oldCodexHooksJSON, _ := json.Marshal(codexHooks["hooks"])
	// Parse our template
	var ourCodexHooks map[string]interface{}
	json.Unmarshal([]byte(codexTemplate), &ourCodexHooks)
	// Merge: for each event, remove existing tg-cli entries, add ours
	if ourHooksMap, ok := ourCodexHooks["hooks"].(map[string]interface{}); ok {
		existingHooksMap, _ := codexHooks["hooks"].(map[string]interface{})
		if existingHooksMap == nil {
			existingHooksMap = make(map[string]interface{})
		}
		for event, ourEntries := range ourHooksMap {
			existing, _ := existingHooksMap[event].([]interface{})
			ourList, _ := ourEntries.([]interface{})
			existingHooksMap[event] = syncTGCliHookGroups(existing, ourList, "codex")
		}
		codexHooks["hooks"] = existingHooksMap
	}
	newCodexHooksJSON, _ := json.Marshal(codexHooks["hooks"])
	codexData, _ := json.MarshalIndent(codexHooks, "", "  ")
	if string(oldCodexHooksJSON) == string(newCodexHooksJSON) {
		fmt.Printf("Codex hooks already up-to-date (%s)\n", codexHooksPath)
	} else {
		if err := os.WriteFile(codexHooksPath, codexData, 0644); err != nil {
			return fmt.Errorf("write codex hooks: %w", err)
		}
		var oldCH, newCH map[string]interface{}
		json.Unmarshal(oldCodexHooksJSON, &oldCH)
		json.Unmarshal(newCodexHooksJSON, &newCH)
		if events := changedHookEvents(oldCH, newCH); len(events) > 0 {
			fmt.Printf("Codex hooks updated (%s): %s\n", codexHooksPath, strings.Join(events, ", "))
			for _, event := range events {
				if event == notify.PostCompactEvent {
					fmt.Println("Use /hooks in Codex to trust the tg-cli PostCompact hook.")
					break
				}
			}
		} else {
			fmt.Printf("Codex hooks updated (%s)\n", codexHooksPath)
		}
	}
	// Enable the stable `hooks` feature in config.toml. Codex renamed the old
	// experimental `codex_hooks` flag to `hooks` (now stable, default-on).
	// Remove any existing hooks / codex_hooks line at the line level (tolerant
	// of spacing and `= false`), then add `hooks = true` — fully idempotent.
	codexConfigPath := filepath.Join(codexHome, "config.toml")
	configContent, _ := os.ReadFile(codexConfigPath)
	configStr := string(configContent)
	hooksLineRe := regexp.MustCompile(`(?m)^[ \t]*(codex_)?hooks[ \t]*=.*\n?`)
	newConfig := hooksLineRe.ReplaceAllString(configStr, "")
	if strings.Contains(newConfig, "[features]") {
		newConfig = strings.Replace(newConfig, "[features]", "[features]\nhooks = true", 1)
	} else {
		newConfig += "\n[features]\nhooks = true\n"
	}
	if newConfig != configStr {
		if err := os.WriteFile(codexConfigPath, []byte(newConfig), 0644); err != nil {
			return fmt.Errorf("write codex config: %w", err)
		}
		fmt.Println("Codex hooks feature enabled in config.toml")
	}
	return nil
}

func uninstallCodexHooks(home string) {
	// Uninstall: remove tg-cli entries from CODEX_HOME/hooks.json
	codexUninstallHome := os.Getenv("CODEX_HOME")
	if codexUninstallHome == "" {
		codexUninstallHome = filepath.Join(home, ".codex")
	}
	codexHooksPath := filepath.Join(codexUninstallHome, "hooks.json")
	if data, err := os.ReadFile(codexHooksPath); err == nil {
		var codexHooks map[string]interface{}
		if json.Unmarshal(data, &codexHooks) == nil {
			if hooksMap, ok := codexHooks["hooks"].(map[string]interface{}); ok {
				for event, entries := range hooksMap {
					if list, ok := entries.([]interface{}); ok {
						hooksMap[event] = syncTGCliHookGroups(list, nil, "codex")
					}
				}
				codexHooks["hooks"] = hooksMap
				codexData, _ := json.MarshalIndent(codexHooks, "", "  ")
				os.WriteFile(codexHooksPath, codexData, 0644)
				fmt.Printf("Codex hooks uninstalled from %s\n", codexHooksPath)
			}
		}
	}
}
