package cmd

import (
	"bufio"
	_ "embed"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"

	"github.com/Seraphli/tg-cli/internal/config"
	"github.com/spf13/cobra"
)

// changedHookEvents compares two hooks maps (event -> entry list) and returns the sorted list of
// event names whose entries differ (added, removed, or modified). Used to report what an upgrade
// actually changed instead of unconditionally claiming "installed".
func changedHookEvents(oldHooks, newHooks map[string]interface{}) []string {
	per := func(h map[string]interface{}) map[string]string {
		out := make(map[string]string)
		for ev, v := range h {
			b, _ := json.Marshal(v)
			out[ev] = string(b)
		}
		return out
	}
	o, n := per(oldHooks), per(newHooks)
	seen := make(map[string]bool)
	var changed []string
	for ev, nv := range n {
		seen[ev] = true
		if o[ev] != nv {
			changed = append(changed, ev)
		}
	}
	for ev := range o {
		if !seen[ev] {
			changed = append(changed, ev)
		}
	}
	sort.Strings(changed)
	return changed
}

// availableTools is the list of tools that can trigger TG notifications.
var availableTools = []string{
	"Edit", "Write", "Bash", "Read", "Glob", "Grep",
	"Agent", "WebFetch", "WebSearch", "MCP", "Skill",
	"TaskCreate", "TaskUpdate", "TaskGet", "TaskList", "TaskStop", "TaskOutput",
	"NotebookEdit", "EnterPlanMode", "ExitPlanMode",
	"EnterWorktree", "ExitWorktree", "Other",
}

//go:embed config/cc.json
var ccConfigJSON []byte

//go:embed config/codex.json
var codexConfigJSON []byte

//go:embed config/pi-extension.ts
var piExtensionTS []byte

//go:embed commands/tg-cli/cron.md
var cronSkillDoc []byte

//go:embed commands/tg-cli/agent.md
var agentSkillDoc []byte

// syncTGCliHookGroups replaces the installed command in its existing slot
// when possible. Codex keys hook trust by group and handler position.
func syncTGCliHookGroups(existing, template []interface{}, backend string) []interface{} {
	var replacement interface{}
	var replacementCommand string
	if len(template) > 0 {
		group := template[0].(map[string]interface{})
		replacement = group["hooks"].([]interface{})[0]
		replacementCommand, _ = replacement.(map[string]interface{})["command"].(string)
	}
	result := make([]interface{}, 0, len(existing)+len(template))
	for _, entry := range existing {
		group, _ := entry.(map[string]interface{})
		handlers, _ := group["hooks"].([]interface{})
		if len(handlers) == 0 {
			result = append(result, entry)
			continue
		}
		kept := make([]interface{}, 0, len(handlers))
		for _, handler := range handlers {
			h, _ := handler.(map[string]interface{})
			command, _ := h["command"].(string)
			owned := command != "" && (command == replacementCommand || isTGCliHookCommand(command, backend))
			if !owned {
				kept = append(kept, handler)
			} else if replacement != nil {
				kept = append(kept, replacement)
				replacement = nil
			}
		}
		if len(kept) != 0 {
			group["hooks"] = kept
			result = append(result, group)
		}
	}
	if replacement != nil {
		result = append(result, template...)
	}
	return result
}

func isTGCliHookCommand(command, backend string) bool {
	prefix, args, found := strings.Cut(command, " hook --port ")
	if !found {
		return false
	}
	bin, dir, _ := strings.Cut(prefix, " --config-dir ")
	if strings.ContainsAny(bin, " \t\r\n|&;") {
		return false
	}
	bin = filepath.Base(bin)
	if !strings.Contains(bin, "tg-cli") {
		return false
	}
	_, commandBackend, explicitBackend := strings.Cut(args, " --backend ")
	if !explicitBackend {
		commandBackend = "cc"
	}
	return backend == commandBackend && (backend == "codex" || dir == config.ConfigDir)
}

var SetupCmd = &cobra.Command{
	Use:   "install",
	Short: "Install hooks and skill docs",
	Run:   runSetup,
}

var setupPortFlag int
var setupUninstallFlag bool
var setupSettingsFlag string

func init() {
	SetupCmd.Flags().IntVar(&setupPortFlag, "port", 0, "HTTP server port (overrides config)")
	SetupCmd.Flags().BoolVar(&setupUninstallFlag, "uninstall", false, "Remove hooks for this instance")
	SetupCmd.Flags().StringVar(&setupSettingsFlag, "settings", "", "Target settings file path (default: ~/.claude/settings.json)")
	SetupCmd.Flags().Bool("agy-statusline", false, "Enable the Antigravity statusline when no custom statusline is configured")
	SetupCmd.Flags().Bool("skip-tmux", false, "Skip tmux hook registration")
	SetupCmd.Flags().String("tmux-server", "", "Tmux server socket name (for -L flag)")
	SetupCmd.Flags().String("tmux-conf", "", "Custom tmux.conf path (default: ~/.tmux.conf)")
}

func runSetup(cmd *cobra.Command, args []string) {
	creds, err := config.LoadCredentials()
	if err != nil {
		fmt.Fprintf(os.Stderr, "Failed to load credentials: %v\n", err)
		os.Exit(1)
	}
	port := setupPortFlag
	if port == 0 {
		port = creds.Port
	}
	if port == 0 {
		port = 12500
	}
	home, _ := os.UserHomeDir()
	var hookBin string
	if config.ConfigDir != "" {
		// Custom instance: use the binary installed under that config dir
		hookBin = filepath.Join(config.ConfigDir, "bin", "tg-cli")
	} else {
		// Default instance: use the service binary
		hookBin = installBinPath()
	}
	if _, err := os.Stat(hookBin); err != nil {
		// Fallback to current executable if service binary not found
		hookBin, _ = os.Executable()
	}
	hookCommand := fmt.Sprintf("%s hook --port %d", hookBin, port)
	if config.ConfigDir != "" {
		hookCommand = fmt.Sprintf("%s --config-dir %s hook --port %d", hookBin, config.ConfigDir, port)
	}
	configureCCSettings(home, hookBin, hookCommand)
	agyStatusline, _ := cmd.Flags().GetBool("agy-statusline")
	if err := configureAGY(home, hookBin, port, setupUninstallFlag, agyStatusline); err != nil {
		fmt.Fprintf(os.Stderr, "Warning: Antigravity setup failed: %v\n", err)
	}
	// Register Codex hooks (write to ~/.codex/hooks.json)
	if !setupUninstallFlag {
		if err := InstallCodexHooks(home, hookCommand); err != nil {
			fmt.Fprintf(os.Stderr, "Warning: codex hooks setup failed: %v\n", err)
		}
		// Install pi extension (write to ~/.pi/agent/extensions/tg-cli.ts)
		if err := InstallPiExtension(home, port); err != nil {
			fmt.Fprintf(os.Stderr, "Warning: pi extension setup failed: %v\n", err)
		}
	} else {
		uninstallCodexHooks(home)
		// Uninstall: remove pi extension (~/.pi/agent/extensions/tg-cli.ts)
		if err := UninstallPiExtension(home); err != nil {
			fmt.Fprintf(os.Stderr, "Warning: pi extension uninstall failed: %v\n", err)
		}
	}
	skipTmux, _ := cmd.Flags().GetBool("skip-tmux")
	if !skipTmux {
		// Register tmux hooks for session lifecycle events
		tmuxServer, _ := cmd.Flags().GetString("tmux-server")
		tmuxConfFlag, _ := cmd.Flags().GetString("tmux-conf")
		tmuxConf := filepath.Join(home, ".tmux.conf")
		if tmuxConfFlag != "" {
			tmuxConf = tmuxConfFlag
		}
		confContent, _ := os.ReadFile(tmuxConf)
		// Remove ALL old tg-cli hook lines from tmux.conf before adding new ones
		var cleanedLines []string
		for _, line := range strings.Split(string(confContent), "\n") {
			if !strings.Contains(line, "tg-cli") {
				cleanedLines = append(cleanedLines, line)
			}
		}
		cleanedConf := strings.TrimRight(strings.Join(cleanedLines, "\n"), "\n")
		os.WriteFile(tmuxConf, []byte(cleanedConf+"\n"), 0644)
		confContent = []byte(cleanedConf)
		for _, event := range []string{"session-created", "session-closed"} {
			hookCmd := fmt.Sprintf("%s tmux-hook --event %s --session '#{hook_session_name}' --port %d", hookBin, event, port)
			hookShell := fmt.Sprintf("run-shell \"%s\"", hookCmd)
			confLine := fmt.Sprintf("set-hook -g %s '%s'", event, hookShell)
			// Always register runtime hook (overwrite any existing), optionally targeting a specific server
			var tmuxArgs []string
			if tmuxServer != "" {
				tmuxArgs = append(tmuxArgs, "-L", tmuxServer)
			}
			tmuxArgs = append(tmuxArgs, "set-hook", "-g", event, hookShell)
			exec.Command("tmux", tmuxArgs...).Run()
			fmt.Printf("tmux hook registered (%s).\n", event)
			// Always append to tmux.conf (old entries already cleaned above)
			f, err := os.OpenFile(tmuxConf, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0644)
			if err == nil {
				f.WriteString("\n# tg-cli tmux lifecycle hook\n" + confLine + "\n")
				f.Close()
				fmt.Printf("tmux hook persisted to %s (%s)\n", tmuxConf, event)
			}
		}
		_ = confContent
	}
}

// configureToolNotifications prompts the user to select which tools trigger TG notifications.
func configureToolNotifications() {
	appCfg, err := config.LoadAppConfig()
	if err != nil {
		fmt.Fprintf(os.Stderr, "Failed to load app config: %v\n", err)
		return
	}
	// Build a set of currently selected tools for quick lookup
	currentSet := make(map[string]bool)
	for _, t := range appCfg.ToolNotifyList {
		currentSet[t] = true
	}
	fmt.Println()
	fmt.Println("Tool notification config (select tools to receive TG notifications):")
	// Print tools in a 3-column layout
	for i, tool := range availableTools {
		fmt.Printf("  [%d] %-10s", i+1, tool)
		if (i+1)%3 == 0 {
			fmt.Println()
		}
	}
	if len(availableTools)%3 != 0 {
		fmt.Println()
	}
	// Default to all tools if no selection configured
	if len(appCfg.ToolNotifyList) == 0 {
		appCfg.ToolNotifyList = append([]string{}, availableTools...)
		for _, t := range availableTools {
			currentSet[t] = true
		}
	}
	fmt.Printf("Current: %s\n", strings.Join(appCfg.ToolNotifyList, ", "))
	fmt.Print("Enter numbers (comma-separated), * for all, or press Enter to keep current: ")
	scanner := bufio.NewScanner(os.Stdin)
	if !scanner.Scan() {
		return
	}
	input := strings.TrimSpace(scanner.Text())
	if input == "" {
		if err := config.SaveAppConfig(appCfg); err != nil {
			fmt.Fprintf(os.Stderr, "Failed to save app config: %v\n", err)
		}
		return
	}
	var selected []string
	if input == "*" {
		selected = append(selected, availableTools...)
	} else {
		for _, part := range strings.Split(input, ",") {
			part = strings.TrimSpace(part)
			n, err := strconv.Atoi(part)
			if err != nil || n < 1 || n > len(availableTools) {
				fmt.Fprintf(os.Stderr, "Invalid selection: %q (skipped)\n", part)
				continue
			}
			selected = append(selected, availableTools[n-1])
		}
	}
	appCfg.ToolNotifyList = selected
	if err := config.SaveAppConfig(appCfg); err != nil {
		fmt.Fprintf(os.Stderr, "Failed to save app config: %v\n", err)
		return
	}
	if len(selected) > 0 {
		fmt.Printf("Tool notifications configured: %s\n", strings.Join(selected, ", "))
	} else {
		fmt.Println("Tool notifications cleared.")
	}
}
