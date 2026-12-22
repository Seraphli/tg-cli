package notify

import (
	"fmt"
	"os"
	"strings"
	"unicode/utf8"

	"github.com/Seraphli/tg-cli/internal/markdown"
)

// PostCompactEvent is the successful compaction event shared by all backends.
const PostCompactEvent = "PostCompact"

// RuntimeInfo holds the session settings observed for a single notification.
type RuntimeInfo struct {
	Model, Effort, Tier, Speed string
	Fast                       string // "on" or "off" for an explicit switch, empty if unknown
	PermissionMode, Sandbox    string
}

type NotificationData struct {
	Event             string
	Project           string
	CWD               string
	Body              string
	TmuxTarget        string
	ToolName          string
	AgentName         string
	Backend           string // "cc" or "codex"
	CLICommand        string
	Runtime           RuntimeInfo
	Page              int // 0 = no pagination
	TotalPages        int
	ContextUsedPct    int // -1 means no data
	ContextWindowSize int
	ContextUsedTokens int
	Finalized         bool
	// Interrupted (Event=="Message", Item 7): this streamed bubble's pi run was truncated by a retryable
	// provider error that pi is auto-retrying on the same turn — render "🔄 Interrupted — retrying…". Takes
	// precedence over Finalized.
	Interrupted bool
	// Cron fields (Event=="Cron"): the cron job identity for the notification header.
	CronJobID    string
	CronName     string
	CronNoHeader bool
	// SessionSend fields (Event=="SessionSend"): the sender identity for the notification header.
	SendFrom     string
	SendNoHeader bool
	// DeliveryStatus (Event=="SessionSend"): "" | "unconfirmed" | "submit_failed". Annotates the
	// header when the CLI inject reached the pane but delivery/submit was not confirmed.
	DeliveryStatus string
}

// DeliveryStatusTag returns the short header suffix appended to a SessionSend notification when the
// CLI inject reached the pane but delivery was not confirmed. Empty for a normal ("") status.
func DeliveryStatusTag(status string) string {
	switch status {
	case "unconfirmed":
		return " ⚠️ delivery unconfirmed"
	case "submit_failed":
		return " ⚠️ submit failed (likely not executed)"
	default:
		return ""
	}
}

// DeliveryStatusWarning returns the full operator-facing warning text for a soft session-send
// delivery status (printed to the CLI stderr). Empty for a normal ("") status.
func DeliveryStatusWarning(status string) string {
	switch status {
	case "unconfirmed":
		return "delivery unconfirmed: keys sent, confirmation did not arrive - do NOT re-send"
	case "submit_failed":
		return "text pasted but submit FAILED - likely NOT executed; check the pane and submit manually - do NOT re-send"
	default:
		return ""
	}
}

type PermissionData struct {
	Project        string
	CWD            string
	TmuxTarget     string
	ToolName       string
	ToolInput      map[string]interface{}
	SuggestionDesc string
	AgentName      string
	CLICommand     string
	Runtime        RuntimeInfo
}

type QuestionOption struct {
	Label       string
	Description string
}

type QuestionEntry struct {
	Header      string
	Question    string
	Options     []QuestionOption
	MultiSelect bool
}

type QuestionData struct {
	Project           string
	CWD               string
	TmuxTarget        string
	Header            string
	Question          string
	Options           []QuestionOption
	Questions         []QuestionEntry
	AgentName         string
	CLICommand        string
	Runtime           RuntimeInfo
	ContextUsedPct    int
	ContextUsedTokens int
	ContextWindowSize int
}

// CompressPath shortens a filesystem path by abbreviating intermediate components to their first character.
func CompressPath(path string) string {
	home, _ := os.UserHomeDir()
	if home != "" && strings.HasPrefix(path, home) {
		path = "~" + path[len(home):]
	}
	sep := string(os.PathSeparator)
	parts := strings.Split(path, sep)
	if len(parts) <= 2 {
		return path
	}
	for i := 1; i < len(parts)-1; i++ {
		if len(parts[i]) > 0 {
			parts[i] = string([]rune(parts[i])[0])
		}
	}
	return strings.Join(parts, sep)
}

// TailPath returns the last n path segments. Short paths (≤n segments) are returned as-is.
func TailPath(path string, n int) string {
	home, _ := os.UserHomeDir()
	if home != "" && strings.HasPrefix(path, home) {
		path = "~" + path[len(home):]
	}
	sep := string(os.PathSeparator)
	parts := strings.Split(path, sep)
	var segments []string
	for _, p := range parts {
		if p != "" {
			segments = append(segments, p)
		}
	}
	if len(segments) <= n {
		return path
	}
	return strings.Join(segments[len(segments)-n:], sep)
}

// HeaderInfo contains common header fields for all notification types.
type HeaderInfo struct {
	Project           string
	CWD               string
	TmuxTarget        string
	CLICommand        string
	Runtime           RuntimeInfo
	ContextUsedPct    int // -1 means no data
	ContextUsedTokens int
	ContextWindowSize int
	SendFrom          string // f29: SessionSend sender identity → the 👤 details line
	SendKind          string // f29 G: SessionSend type ("normal"/"no-header") → the 🏷 details line; "" omits it
}

// escapeHeaderField renders a single line and truncates only between escaped characters.
func escapeHeaderField(value string, limit int) string {
	var out strings.Builder
	remaining := limit
	lastBoundary := 0
	for _, char := range value {
		escaped := string(char)
		switch char {
		case '\r', '\n':
			escaped = " "
		case '&', '<', '>':
			escaped = markdown.EscapeHTML(escaped)
		}
		width := utf8.RuneCountInString(escaped)
		if width > remaining {
			return out.String()[:lastBoundary] + "…"
		}
		out.WriteString(escaped)
		remaining -= width
		if remaining > 0 {
			lastBoundary = out.Len()
		}
	}
	return out.String()
}

// buildHeader generates the common header lines for notifications.
func buildHeader(firstLine string, h HeaderInfo) []string {
	lines := []string{firstLine}
	// f29: the 📂 folder line is now conditional (was unconditional) — an event with no project/CWD
	// (SessionSend, a CWD-less Cron) no longer renders an empty "📂 " line.
	pd := projectDisplay(h.Project, h.CWD)
	if pd != "" {
		lines = append(lines, "📂 "+escapeHeaderField(pd, 320))
	}
	// f29: the sender identity renders as a 👤 line inside the metadata/details block (boss: sender in the
	// collapsible block, not appended to the visible status line).
	if h.SendFrom != "" {
		lines = append(lines, "👤 "+escapeHeaderField(h.SendFrom, 128))
	}
	// f29 G: the SessionSend type (normal / no-header) renders as a 🏷 line, after the 👤 sender and before
	// the 📟 pane line. Only SessionSend populates SendKind, so no other event emits this line.
	if h.SendKind != "" {
		lines = append(lines, "🏷 "+markdown.EscapeHTML(h.SendKind))
	}
	if h.TmuxTarget != "" {
		lines = append(lines, "📟 "+markdown.EscapeHTML(FormatPaneID(h.TmuxTarget)))
	}
	// Only a folder or sender anchors the collapsible metadata block.
	if r := h.Runtime; r != (RuntimeInfo{}) && (pd != "" || h.SendFrom != "") {
		var fields []string
		add := func(label, value string) {
			if value = strings.TrimSpace(value); value != "" {
				value = strings.ReplaceAll(strings.ReplaceAll(value, "\r", " "), "\n", " ")
				// Keep literal separators in values distinct from the field delimiter.
				value = strings.ReplaceAll(markdown.EscapeHTML(value), " · ", " &#183; ")
				fields = append(fields, label+": "+value)
			}
		}
		add("Model", r.Model)
		add("Effort", r.Effort)
		add("Tier", r.Tier)
		add("Speed", r.Speed)
		if r.Fast == "on" || r.Fast == "off" {
			add("Fast", r.Fast)
		}
		if len(fields) > 0 {
			lines = append(lines, "🤖 "+strings.Join(fields, " · "))
			fields = fields[:0]
		}
		add("Permission Mode", r.PermissionMode)
		add("Sandbox", r.Sandbox)
		if len(fields) > 0 {
			lines = append(lines, "🔒 "+strings.Join(fields, " · "))
		}
	}
	if h.ContextUsedPct >= 0 {
		used := float64(h.ContextUsedTokens)
		usedStr := formatTokens(used)
		totalStr := formatTokens(float64(h.ContextWindowSize))
		lines = append(lines, fmt.Sprintf("📊 Context: %d%% (%s/%s)", h.ContextUsedPct, usedStr, totalStr))
	}
	if h.CLICommand != "" {
		cmd := strings.NewReplacer("\r", " ", "\n", " ").Replace(h.CLICommand)
		lines = append(lines, "🖥 "+markdown.EscapeHTML(cmd))
	}
	return lines
}

// FormatPaneID returns the full tmux target string as-is.
func FormatPaneID(tmuxTarget string) string {
	return tmuxTarget
}

func formatTokens(v float64) string {
	if v >= 1_000_000 {
		return fmt.Sprintf("%.1fM", v/1_000_000)
	}
	return fmt.Sprintf("%.1fk", v/1000)
}

// projectDisplay returns a display string for the project: compressed CWD if available, else raw project.
func projectDisplay(project, cwd string) string {
	if cwd != "" {
		return CompressPath(cwd)
	}
	return project
}

func BuildNotificationText(data NotificationData) string {
	var emoji, status, sendKind string
	switch {
	case data.Event == "SessionStart":
		emoji = "🟢"
		status = "Session Started"
	case data.Event == "SessionEnd":
		emoji = "🔴"
		status = "Session Ended"
	case data.Event == "PreToolUse":
		emoji = "💬"
		status = "Update"
	case data.Event == "PostToolUse":
		emoji = "🔧"
		status = "Tool Done"
	case data.Event == "ToolUse":
		emoji = "🔧"
		status = escapeHeaderField(data.ToolName, 128)
		if status == "" {
			status = "Tool Call"
		}
	case data.Event == "CompactTool":
		emoji = "🔧"
		status = "Tool Activity"
	case data.Event == "Cron":
		// DIALECT-NEUTRAL header: emoji + status only. The rich-only <hr/> at the header/body
		// boundary is added separately by helpers.InsertRichHr; NOT here.
		if data.CronNoHeader {
			emoji = "📨"
			status = "Cron (silent)"
		} else {
			emoji = "🔔"
			status = "Cron"
		}
		jobID := data.CronJobID
		if len(jobID) > 8 {
			jobID = jobID[:8]
		}
		if jobID != "" {
			status += " " + jobID
		}
		if data.CronName != "" {
			status += " (" + markdown.EscapeHTML(data.CronName) + ")"
		}
	case data.Event == "SessionSend":
		// DIALECT-NEUTRAL header: emoji + status only. Rich-only <hr/> via helpers.InsertRichHr.
		// f29 G: ONE unified pen glyph on the visible line (NO "(silent)" suffix); the normal/no-header
		// type moved into a 🏷 details line (HeaderInfo.SendKind). U+FE0F (VS16) makes TG render the pen
		// (U+1F58A, text-default) as a color emoji.
		emoji = "🖊️"
		status = "CLI Send"
		if data.SendNoHeader {
			sendKind = "no-header"
		} else {
			sendKind = "normal"
		}
		// f29: the sender moved into the 👤 details line (HeaderInfo.SendFrom); the visible status line
		// no longer carries a " from <agent>" suffix.
		status += DeliveryStatusTag(data.DeliveryStatus)
	case data.Event == "Message":
		switch {
		case data.Interrupted:
			// Item 7: this streamed bubble's pi run was truncated by a retryable provider error (stream cut,
			// overloaded, 429/5xx) and pi is auto-retrying the SAME turn — a complete answer follows in a new
			// bubble below. Mark the truncated bubble so the half-message is not mistaken for a real answer.
			// Distinct from ✅ Task Completed (done), ⏹ Interrupted (ESC abort), and ⚠️ Run Error (Item 3b,
			// retries exhausted). Precedence over Finalized (an errored bubble is never a Stop-relabel target).
			emoji = "🔄"
			status = "Interrupted — retrying…"
		case data.Finalized:
			// f29 F: the turn-FINAL streamed message (Finalized = the relabeled last chunk, position-based
			// per cmd/stream.go) is labeled "Task Completed" to match the Stop-direct-send; earlier bubbles
			// (Finalized=false) stay "💬 Message".
			emoji = "✅"
			status = "Task Completed"
		default:
			emoji = "💬"
			status = "Message"
		}
	case data.Event == "Stop" || data.Event == PostCompactEvent:
		// Both a final reply and a successful compaction use the completed title.
		emoji = "✅"
		status = "Task Completed"
	case data.Event == "AgentInterrupted":
		// pi ESC-abort (stopReason "aborted"): a distinct header with a STOP glyph — NOT the default
		// "✅ Task Completed", which would misreport an interrupted turn as a completed one.
		emoji = "⏹"
		status = "Interrupted"
	case data.Event == "AgentError":
		emoji = "⚠️"
		status = "Run Error"
	case data.Event == "CodexActionRequired":
		emoji = "⚠️"
		status = "Action Required"
	default:
		emoji = "✅"
		status = "Task Completed"
	}
	var statusLine string
	if data.AgentName != "" {
		statusLine = emoji + " [" + escapeHeaderField(data.AgentName, 128) + "] " + status
	} else {
		statusLine = emoji + " " + status
	}
	if data.Page > 0 {
		statusLine += fmt.Sprintf(" (%d/%d)", data.Page, data.TotalPages)
	}
	lines := buildHeader(statusLine, HeaderInfo{
		Project: data.Project, CWD: data.CWD, TmuxTarget: data.TmuxTarget,
		CLICommand: data.CLICommand, Runtime: data.Runtime, ContextUsedPct: data.ContextUsedPct,
		ContextUsedTokens: data.ContextUsedTokens, ContextWindowSize: data.ContextWindowSize,
		SendFrom: data.SendFrom, SendKind: sendKind,
	})
	if data.Body != "" {
		lines = append(lines, "", data.Body)
	}
	return strings.Join(lines, "\n")
}

func HeaderLen(data NotificationData) int {
	d := data
	d.Body = ""
	return utf8.RuneCountInString(BuildNotificationText(d))
}

// NotificationBodyBudget reserves room for pagination and transport formatting.
// It removes optional metadata from the caller's render snapshot only if the transport default is still too small.
func NotificationBodyBudget(data *NotificationData, configured int, rich bool) int {
	const margin = 100
	const minBody = 64
	defaultLimit, transportLimit := 4000, 4096
	if rich {
		defaultLimit, transportLimit = 30000, 32768
	}
	limit := min(configured, transportLimit)
	budget := limit - HeaderLen(*data) - margin
	if limit > 0 && budget >= minBody {
		return budget
	}
	budget = defaultLimit - HeaderLen(*data) - margin
	if budget >= minBody {
		return budget
	}
	for data.ReduceOptionalMetadata() {
		budget = defaultLimit - HeaderLen(*data) - margin
		if budget >= minBody {
			return budget
		}
	}
	data.ToolName = ""
	budget = defaultLimit - HeaderLen(*data) - margin
	if budget < minBody {
		return 0
	}
	return budget
}

// ReduceOptionalMetadata drops the command before the remaining optional fields.
// It reports whether the caller should retry with the smaller header.
func (data *NotificationData) ReduceOptionalMetadata() bool {
	if data.CLICommand != "" {
		data.CLICommand = ""
		return true
	}
	before := *data
	data.ClearOptionalMetadata()
	return *data != before
}

// ClearOptionalMetadata omits ancillary header fields while retaining the status, tool, and pane.
func (data *NotificationData) ClearOptionalMetadata() {
	data.Project, data.CWD, data.CLICommand = "", "", ""
	data.AgentName, data.SendFrom = "", ""
	data.Runtime = RuntimeInfo{}
	data.ContextUsedPct = -1
	data.ContextUsedTokens, data.ContextWindowSize = 0, 0
}

func BuildPermissionText(data PermissionData) string {
	firstLine := "🔐 Permission Request"
	if data.AgentName != "" {
		firstLine = "🔐 [" + escapeHeaderField(data.AgentName, 128) + "] Permission Request"
	}
	lines := buildHeader(firstLine, HeaderInfo{
		Project: data.Project, CWD: data.CWD, TmuxTarget: data.TmuxTarget,
		CLICommand: data.CLICommand, Runtime: data.Runtime, ContextUsedPct: -1,
	})
	lines = append(lines, "", "🔧 Tool: "+escapeHeaderField(data.ToolName, 128))
	// Show key fields from tool_input
	for _, key := range []string{"command", "description", "file_path", "old_string", "new_string", "replace_all", "url", "query", "pattern", "prompt", "BypassSandbox"} {
		if v, ok := data.ToolInput[key]; ok {
			s := fmt.Sprintf("%v", v)
			if key == "old_string" || key == "new_string" {
				lines = append(lines, key+":\n<pre>"+markdown.EscapeHTML(s)+"</pre>")
			} else if key == "description" {
				lines = append(lines, "ℹ️ "+markdown.EscapeHTML(s))
			} else {
				lines = append(lines, key+": "+markdown.EscapeHTML(s))
			}
		}
	}
	if data.SuggestionDesc != "" {
		lines = append(lines, "", "💡 Always Allow: "+markdown.EscapeHTML(data.SuggestionDesc))
	}
	return strings.Join(lines, "\n")
}
