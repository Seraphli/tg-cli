package helpers

import (
	"errors"
	"fmt"
	"os/exec"
	"regexp"
	"strings"

	"github.com/Seraphli/tg-cli/internal/injector"
	"github.com/Seraphli/tg-cli/internal/logger"
)

// ErrCredentialUnavailable is returned when credentials are missing or inaccessible.
var ErrCredentialUnavailable = errors.New("credential unavailable")

// knownUsageKeys lists the well-known top-level keys in the usage API response.
var knownUsageKeys = map[string]bool{
	"five_hour": true, "seven_day": true,
	"seven_day_sonnet": true, "extra_usage": true,
}

// ReadSessionCCVersion reads the CC current version from the tmux pane.
// CC TUI shows "current: X.Y.Z · latest: A.B.C" near the bottom when update is available.
// Returns empty if not found.
func ReadSessionCCVersion(tmuxTarget string) string {
	target, err := injector.ParseTarget(tmuxTarget)
	if err != nil {
		return ""
	}
	content, err := injector.CapturePane(target)
	if err != nil {
		return ""
	}
	lines := strings.Split(content, "\n")
	checkLines := lines
	if len(lines) > 5 {
		checkLines = lines[len(lines)-5:]
	}
	re := regexp.MustCompile(`current:\s*([\d.]+)`)
	for _, line := range checkLines {
		if m := re.FindStringSubmatch(line); len(m) == 2 {
			return m[1]
		}
	}
	return ""
}

// GetInstalledCCVersion returns the version of the installed CC binary.
func GetInstalledCCVersion() string {
	out, err := exec.Command("claude", "--version").Output()
	if err != nil {
		return ""
	}
	// Output: "2.1.89 (Claude Code)"
	parts := strings.Fields(strings.TrimSpace(string(out)))
	if len(parts) > 0 {
		return parts[0]
	}
	return ""
}

// knownTools is the set of named tool categories. Tools not in this set are classified as "Other".
var knownTools = map[string]bool{
	"Edit": true, "Write": true, "Bash": true, "Read": true,
	"Glob": true, "Grep": true, "Agent": true, "WebFetch": true,
	"WebSearch": true, "MCP": true, "Skill": true,
	"TaskCreate": true, "TaskUpdate": true, "TaskGet": true,
	"TaskList": true, "TaskStop": true, "TaskOutput": true,
	"NotebookEdit": true, "EnterPlanMode": true, "ExitPlanMode": true,
	"EnterWorktree": true, "ExitWorktree": true,
}

// ShouldNotifyTool checks if the user has configured notifications for the given tool name.
func ShouldNotifyTool(toolName string, toolNotifyEnabled *bool, toolNotifyList []string) bool {
	if toolNotifyEnabled != nil && !*toolNotifyEnabled {
		return false
	}
	displayName := toolName
	if strings.HasPrefix(toolName, "mcp__") {
		displayName = "MCP"
	}
	for _, t := range toolNotifyList {
		if t == displayName {
			return true
		}
	}
	// Unknown tools fall through to "Other" category
	if !knownTools[displayName] {
		for _, t := range toolNotifyList {
			if t == "Other" {
				return true
			}
		}
	}
	return false
}

// LogVersion logs a version check result.
func LogVersion(target, current, latest string) {
	logger.Info(fmt.Sprintf("CC version update detected: target=%s current=%s latest=%s", target, current, latest))
}
