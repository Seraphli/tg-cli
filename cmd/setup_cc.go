package cmd

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/Seraphli/tg-cli/internal/config"
)

func applyClaudeSettingsMigrations(settings map[string]interface{}) []string {
	var changed []string
	if v, ok := settings["skipAutoPermissionPrompt"]; !ok || v != true {
		settings["skipAutoPermissionPrompt"] = true
		changed = append(changed, "skipAutoPermissionPrompt")
	}
	return changed
}

func MigrateClaudeSettings(settingsPath string) error {
	if err := os.MkdirAll(filepath.Dir(settingsPath), 0755); err != nil {
		return fmt.Errorf("create settings dir: %w", err)
	}
	var settings map[string]interface{}
	data, err := os.ReadFile(settingsPath)
	if err == nil {
		if err := json.Unmarshal(data, &settings); err != nil {
			return fmt.Errorf("invalid JSON in %s: %w", settingsPath, err)
		}
	} else if !os.IsNotExist(err) {
		return fmt.Errorf("read settings %s: %w", settingsPath, err)
	}
	if settings == nil {
		settings = make(map[string]interface{})
	}
	changedKeys := applyClaudeSettingsMigrations(settings)
	if len(changedKeys) == 0 {
		fmt.Println("Claude settings already up-to-date")
		return nil
	}
	out, err := json.MarshalIndent(settings, "", "  ")
	if err != nil {
		return err
	}
	if err := os.WriteFile(settingsPath, out, 0644); err != nil {
		return err
	}
	fmt.Printf("Claude settings: updated %s\n", strings.Join(changedKeys, ", "))
	return nil
}

// mergeCCHooks merges the embedded cc.json hook entries into settings["hooks"], replacing this
// instance's tg-cli hook entries (matched by --config-dir per config.ConfigDir) while preserving
// user-added non-tg-cli entries and other instances' tg-cli entries. Hooks only (not permissions/
// statusLine). hookCommand is substituted for the HOOK_CMD placeholder.
func mergeCCHooks(settings map[string]interface{}, hookCommand string) {
	hooks, ok := settings["hooks"].(map[string]interface{})
	if !ok {
		hooks = make(map[string]interface{})
	}
	ccTemplate := strings.ReplaceAll(string(ccConfigJSON), "HOOK_CMD", hookCommand)
	var ccConfig map[string]interface{}
	json.Unmarshal([]byte(ccTemplate), &ccConfig)
	if ccHooks, ok := ccConfig["hooks"].(map[string]interface{}); ok {
		for event, ourEntries := range ccHooks {
			existing, _ := hooks[event].([]interface{})
			ourList, _ := ourEntries.([]interface{})
			hooks[event] = syncTGCliHookGroups(existing, ourList, "cc")
		}
	}
	settings["hooks"] = hooks
}

// InstallCCHooks syncs the tg-cli CC hooks from the embedded cc.json template into the given
// Claude settings.json, replacing this instance's tg-cli hook entries while preserving user-added
// and other-instance hooks. Idempotent. Reused by `tg-cli setup` (via mergeCCHooks) and
// `tg-cli service upgrade` so the two stay consistent.
func InstallCCHooks(settingsPath, hookCommand string) error {
	if err := os.MkdirAll(filepath.Dir(settingsPath), 0755); err != nil {
		return fmt.Errorf("create settings dir: %w", err)
	}
	var settings map[string]interface{}
	if data, err := os.ReadFile(settingsPath); err == nil {
		if err := json.Unmarshal(data, &settings); err != nil {
			return fmt.Errorf("invalid JSON in %s: %w", settingsPath, err)
		}
	} else if !os.IsNotExist(err) {
		return fmt.Errorf("read settings %s: %w", settingsPath, err)
	}
	if settings == nil {
		settings = make(map[string]interface{})
	}
	// Snapshot the hooks before merging (mergeCCHooks mutates settings["hooks"] in place). Compare at
	// the hooks level rather than the whole file: MarshalIndent would reformat unrelated keys, so a
	// full-file byte compare would falsely read as "changed".
	oldHooksJSON, _ := json.Marshal(settings["hooks"])
	mergeCCHooks(settings, hookCommand)
	newHooks, _ := settings["hooks"].(map[string]interface{})
	newHooksJSON, _ := json.Marshal(newHooks)
	if string(oldHooksJSON) == string(newHooksJSON) {
		fmt.Printf("CC hooks already up-to-date (%s)\n", settingsPath)
		return nil
	}
	out, err := json.MarshalIndent(settings, "", "  ")
	if err != nil {
		return err
	}
	if err := os.WriteFile(settingsPath, out, 0644); err != nil {
		return fmt.Errorf("write settings: %w", err)
	}
	var oldHooks map[string]interface{}
	json.Unmarshal(oldHooksJSON, &oldHooks)
	if events := changedHookEvents(oldHooks, newHooks); len(events) > 0 {
		fmt.Printf("CC hooks updated (%s): %s\n", settingsPath, strings.Join(events, ", "))
	} else {
		fmt.Printf("CC hooks updated (%s)\n", settingsPath)
	}
	return nil
}

func configureCCSettings(home, hookBin, hookCommand string) {
	settingsPath := filepath.Join(home, ".claude", "settings.json")
	if setupSettingsFlag != "" {
		settingsPath = setupSettingsFlag
	}
	// Require --settings when --config-dir is non-default to prevent polluting production hooks
	defaultSettingsPath := filepath.Join(home, ".claude", "settings.json")
	if settingsPath == defaultSettingsPath && config.ConfigDir != "" && config.ConfigDir != filepath.Join(home, ".tg-cli") {
		fmt.Fprintf(os.Stderr, "Error: --config-dir %s requires --settings to specify the target CC settings file.\n", config.ConfigDir)
		fmt.Fprintf(os.Stderr, "Without --settings, hooks would be written to production %s with test parameters.\n", defaultSettingsPath)
		os.Exit(1)
	}
	var settings map[string]interface{}
	if _, err := os.Stat(settingsPath); err == nil {
		backupPath := settingsPath + ".backup"
		data, _ := os.ReadFile(settingsPath)
		os.WriteFile(backupPath, data, 0644)
		fmt.Printf("Backed up settings to %s\n", backupPath)
		json.Unmarshal(data, &settings)
	}
	if settings == nil {
		settings = make(map[string]interface{})
	}
	// Parse CC hooks config template (needed for permissions/statusLine blocks below)
	ccTemplate := strings.ReplaceAll(string(ccConfigJSON), "HOOK_CMD", hookCommand)
	var ccConfig map[string]interface{}
	json.Unmarshal([]byte(ccTemplate), &ccConfig)
	// Merge hooks: install uses shared helper; uninstall removes this instance's tg-cli entries
	if !setupUninstallFlag {
		mergeCCHooks(settings, hookCommand)
	} else {
		hooks, ok := settings["hooks"].(map[string]interface{})
		if !ok {
			hooks = make(map[string]interface{})
		}
		if ccHooks, ok := ccConfig["hooks"].(map[string]interface{}); ok {
			for event := range ccHooks {
				existing, _ := hooks[event].([]interface{})
				hooks[event] = syncTGCliHookGroups(existing, nil, "cc")
			}
		}
		settings["hooks"] = hooks
	}
	// Manage permissions
	if ccPerms, ok := ccConfig["permissions"].(map[string]interface{}); ok {
		if allowPerms, ok := ccPerms["allow"].([]interface{}); ok && len(allowPerms) > 0 {
			perms, _ := settings["permissions"].(map[string]interface{})
			if perms == nil {
				perms = make(map[string]interface{})
			}
			if setupUninstallFlag {
				// Remove tg-cli permissions
				if existing, ok := perms["allow"].([]interface{}); ok {
					filtered := []interface{}{}
					for _, p := range existing {
						ps, _ := p.(string)
						isTgCli := false
						for _, allowed := range allowPerms {
							as, _ := allowed.(string)
							if ps == as {
								isTgCli = true
								break
							}
						}
						if !isTgCli {
							filtered = append(filtered, p)
						}
					}
					if len(filtered) > 0 {
						perms["allow"] = filtered
					} else {
						delete(perms, "allow")
					}
				}
				if len(perms) == 0 {
					delete(settings, "permissions")
				} else {
					settings["permissions"] = perms
				}
			} else {
				// Add tg-cli permissions (idempotent)
				existing, _ := perms["allow"].([]interface{})
				for _, allowed := range allowPerms {
					as, _ := allowed.(string)
					found := false
					for _, p := range existing {
						if ps, _ := p.(string); ps == as {
							found = true
							break
						}
					}
					if !found {
						existing = append(existing, as)
					}
				}
				perms["allow"] = existing
				settings["permissions"] = perms
			}
		}
	}
	// Register statusLine command so CC statusbar shows context window usage
	var statusLineCmd string
	if config.ConfigDir != "" {
		statusLineCmd = fmt.Sprintf("%s --config-dir %s statusline", hookBin, config.ConfigDir)
	} else {
		statusLineCmd = fmt.Sprintf("%s statusline", hookBin)
	}
	if setupUninstallFlag {
		// Remove tg-cli statusline from statusLine config
		if existing, ok := settings["statusLine"].(map[string]interface{}); ok {
			if cmd, ok := existing["command"].(string); ok {
				prefix := statusLineCmd + " | "
				if strings.HasPrefix(cmd, prefix) {
					existing["command"] = strings.TrimPrefix(cmd, prefix)
					settings["statusLine"] = existing
				} else if cmd == statusLineCmd {
					delete(settings, "statusLine")
				}
			}
		}
	} else {
		existing, ok := settings["statusLine"].(map[string]interface{})
		if !ok {
			// No existing statusLine — set ours directly
			settings["statusLine"] = map[string]interface{}{
				"type":    "command",
				"command": statusLineCmd,
			}
		} else if cmd, ok := existing["command"].(string); ok {
			if !strings.Contains(cmd, "tg-cli statusline") {
				// Prepend our command and pipe to existing
				existing["command"] = statusLineCmd + " | " + cmd
				settings["statusLine"] = existing
			}
			// If already contains tg-cli statusline: skip (idempotent)
		}
	}
	if !setupUninstallFlag {
		applyClaudeSettingsMigrations(settings)
	}
	data, err := json.MarshalIndent(settings, "", "  ")
	if err != nil {
		fmt.Fprintf(os.Stderr, "Failed to marshal settings: %v\n", err)
		os.Exit(1)
	}
	if err := os.WriteFile(settingsPath, data, 0644); err != nil {
		fmt.Fprintf(os.Stderr, "Failed to write settings: %v\n", err)
		os.Exit(1)
	}
	// Configure tool notifications (skip during uninstall)
	if !setupUninstallFlag {
		configureToolNotifications()
	}
	instanceDesc := "default"
	if config.ConfigDir != "" {
		instanceDesc = config.ConfigDir
	}
	if setupUninstallFlag {
		fmt.Printf("Hooks uninstalled from %s\n", settingsPath)
		fmt.Printf("Removed hooks for instance: %s\n", instanceDesc)
	} else {
		fmt.Printf("Hooks installed to %s\n", settingsPath)
		fmt.Printf("Hook command: %s\n", hookCommand)
	}
	// Install skill docs
	cmdDir := filepath.Join(home, ".claude", "commands", "tg-cli")
	os.MkdirAll(cmdDir, 0755)
	cronDocPath := filepath.Join(cmdDir, "cron.md")
	if err := os.WriteFile(cronDocPath, cronSkillDoc, 0644); err != nil {
		fmt.Fprintf(os.Stderr, "Warning: failed to install skill doc: %v\n", err)
	} else {
		fmt.Printf("Skill doc installed: %s\n", cronDocPath)
	}
	agentDocPath := filepath.Join(cmdDir, "agent.md")
	if err := os.WriteFile(agentDocPath, agentSkillDoc, 0644); err != nil {
		fmt.Fprintf(os.Stderr, "Warning: failed to install agent skill doc: %v\n", err)
	} else {
		fmt.Printf("Skill doc installed: %s\n", agentDocPath)
	}
}
