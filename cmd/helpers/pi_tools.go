package helpers

// NormalizePiToolName maps a pi tool name (lowercase) onto the canonical CC tool name so the downstream CC
// rendering / knownTools / ShouldNotifyTool logic applies unchanged. It maps ONLY the six pi tools that have
// a CC analogue; `ls` is deliberately LEFT UNCHANGED (lowercase) because pi's `ls` has no CC analogue —
// inventing an "Ls" tool would require a new settings-menu entry AND a migration of every saved
// toolNotifyList, and without that migration ShouldNotifyTool("Ls") returns false (the name misses the list
// and the knownTools guard skips the "Other" fallthrough), silently silencing pi ls notifications that today
// fire via the Other bucket. Unmapped names (incl. ls and any codex/unknown name) pass through untouched.
func NormalizePiToolName(name string) string {
	switch name {
	case "bash":
		return "Bash"
	case "read":
		return "Read"
	case "write":
		return "Write"
	case "edit":
		return "Edit"
	case "grep":
		return "Grep"
	case "find":
		return "Glob"
	default:
		return name
	}
}
