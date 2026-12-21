package notify

import (
	"encoding/json"
	"fmt"
	"strings"
	"unicode/utf8"

	"github.com/Seraphli/tg-cli/internal/markdown"
)

// buildToolNotifyBody formats the argument body of a tool call (the human-readable args, e.g. the Bash
// command or the Edit old/new blocks) with relevant emojis. Returns (body, parsed): parsed is false
// when tool_input is unparseable (body is then the raw input). Shared by BuildToolNotifyText (which
// wraps it in a 🔧-summary <details>) and BuildCompactToolDetails (Fix 14).
func buildToolNotifyBody(toolName string, toolInput json.RawMessage, cwd string) (string, bool) {
	var fields map[string]interface{}
	if err := json.Unmarshal(toolInput, &fields); err != nil {
		return string(toolInput), false
	}
	var b strings.Builder
	esc := func(v interface{}) string {
		return markdown.EscapeHTML(fmt.Sprintf("%v", v))
	}
	// first returns the first present key's value among aliases, letting a normalised pi tool (CC name, pi
	// field keys) resolve — e.g. Read/Edit/Write use first("file_path", "path") because pi's field is `path`.
	// Symmetric with BuildCompactToolLine's str() fallback (Fix R4 Item 4); the compact one-line summary got
	// the fallback in commit 32bf054 but this details body did not, so a pi Read/Edit/Write rendered no path.
	first := func(keys ...string) (interface{}, bool) {
		for _, key := range keys {
			if v, ok := fields[key]; ok {
				return v, true
			}
		}
		return nil, false
	}
	switch toolName {
	case "Bash":
		if cmd, ok := fields["command"]; ok {
			fmt.Fprintf(&b, "💻 %s", esc(cmd))
		}
		if desc, ok := fields["description"]; ok {
			fmt.Fprintf(&b, "\nℹ️ %s", esc(desc))
		}
		if timeout, ok := fields["timeout"]; ok {
			fmt.Fprintf(&b, "\n⏱️ timeout: %s", esc(timeout))
		}
		if bg, ok := fields["run_in_background"]; ok {
			fmt.Fprintf(&b, "\n🔄 background: %s", esc(bg))
		}
	case "Edit":
		if fp, ok := first("file_path", "path"); ok {
			fmt.Fprintf(&b, "📄 %s", esc(fp))
		}
		if ra, ok := fields["replace_all"]; ok {
			fmt.Fprintf(&b, "\n🔄 replace_all: %s", esc(ra))
		}
		oldStr := ""
		if old, ok := first("old_string", "oldText"); ok {
			oldStr = fmt.Sprintf("%v", old)
		}
		newStr := ""
		if ns, ok := first("new_string", "newText"); ok {
			newStr = fmt.Sprintf("%v", ns)
		}
		if oldStr != "" {
			fmt.Fprintf(&b, "\n\nOld:\n<pre>%s</pre>", markdown.ExpandTabs(esc(oldStr)))
		} else {
			fmt.Fprintf(&b, "\n\nOld: (empty)")
		}
		if newStr != "" {
			fmt.Fprintf(&b, "\n\nNew:\n<pre>%s</pre>", markdown.ExpandTabs(esc(newStr)))
		} else {
			fmt.Fprintf(&b, "\n\nNew: (empty)")
		}
	case "Write":
		if fp, ok := first("file_path", "path"); ok {
			fmt.Fprintf(&b, "📄 %s", esc(fp))
		}
		if content, ok := fields["content"]; ok {
			fmt.Fprintf(&b, "\n\n<pre>%s</pre>", markdown.ExpandTabs(esc(content)))
		}
	case "Read":
		if fp, ok := first("file_path", "path"); ok {
			fmt.Fprintf(&b, "📄 %s", esc(fp))
		}
		if offset, ok := fields["offset"]; ok {
			fmt.Fprintf(&b, "\n📍 offset: %s", esc(offset))
		}
		if limit, ok := fields["limit"]; ok {
			fmt.Fprintf(&b, "\n📏 limit: %s", esc(limit))
		}
	case "Glob":
		if pattern, ok := fields["pattern"]; ok {
			fmt.Fprintf(&b, "🔍 %s", esc(pattern))
		}
		if path, ok := fields["path"]; ok {
			fmt.Fprintf(&b, "\n📂 %s", esc(path))
		}
	case "Grep":
		if pattern, ok := fields["pattern"]; ok {
			fmt.Fprintf(&b, "🔍 %s", esc(pattern))
		}
		if path, ok := fields["path"]; ok {
			fmt.Fprintf(&b, "\n📂 %s", esc(path))
		}
		for _, key := range []string{"output_mode", "glob", "type", "-n", "-B", "-A", "-C", "-i"} {
			if v, ok := fields[key]; ok {
				fmt.Fprintf(&b, "\n%s: %s", key, esc(v))
			}
		}
	case "Agent":
		if desc, ok := fields["description"]; ok {
			fmt.Fprintf(&b, "ℹ️ %s", esc(desc))
		}
		if st, ok := fields["subagent_type"]; ok {
			fmt.Fprintf(&b, "\n🤖 %s", esc(st))
		}
		if model, ok := fields["model"]; ok {
			fmt.Fprintf(&b, "\n🏷️ model: %s", esc(model))
		}
		if bg, ok := fields["run_in_background"]; ok {
			fmt.Fprintf(&b, "\n🔄 background: %s", esc(bg))
		}
		if iso, ok := fields["isolation"]; ok {
			fmt.Fprintf(&b, "\n📦 isolation: %s", esc(iso))
		}
	case "WebFetch":
		if url, ok := fields["url"]; ok {
			fmt.Fprintf(&b, "🌐 %s", esc(url))
		}
		if prompt, ok := fields["prompt"]; ok {
			fmt.Fprintf(&b, "\nℹ️ %s", esc(prompt))
		}
	case "WebSearch":
		if query, ok := fields["query"]; ok {
			fmt.Fprintf(&b, "🔍 %s", esc(query))
		}
	case "AskUserQuestion":
		questions, _ := fields["questions"].([]interface{})
		for qi, q := range questions {
			qMap, _ := q.(map[string]interface{})
			if qMap == nil {
				continue
			}
			if qi > 0 {
				b.WriteString("\n\n")
			}
			header, _ := qMap["header"].(string)
			question, _ := qMap["question"].(string)
			if header != "" {
				fmt.Fprintf(&b, "❓ %s\n", esc(header))
			}
			if question != "" {
				b.WriteString(esc(question))
			}
			options, _ := qMap["options"].([]interface{})
			for oi, o := range options {
				oMap, _ := o.(map[string]interface{})
				if oMap == nil {
					continue
				}
				label, _ := oMap["label"].(string)
				desc, _ := oMap["description"].(string)
				if desc != "" {
					fmt.Fprintf(&b, "\n%d. %s — %s", oi+1, esc(label), esc(desc))
				} else {
					fmt.Fprintf(&b, "\n%d. %s", oi+1, esc(label))
				}
			}
		}
	default:
		// Unknown tool: key: value fallback; complex types use JSON
		for k, v := range fields {
			switch v.(type) {
			case string, float64, bool:
				fmt.Fprintf(&b, "%s: %s\n", k, esc(v))
			default:
				jsonBytes, err := json.MarshalIndent(v, "", "  ")
				if err == nil {
					fmt.Fprintf(&b, "%s:\n<pre>%s</pre>\n", k, markdown.EscapeHTML(string(jsonBytes)))
				} else {
					fmt.Fprintf(&b, "%s: %s\n", k, esc(v))
				}
			}
		}
	}
	return b.String(), true
}

// BuildToolNotifyText formats a full tool call notification: the args body wrapped in a collapsed
// <details> block with a "🔧 <tool>" summary. A no-arg tool (empty body) returns a name-only skeleton
// so the notification is still sent (Fix 13a); unparseable tool_input is displayed as literal text.
func BuildToolNotifyText(toolName string, toolInput json.RawMessage, cwd string) string {
	body, parsed := buildToolNotifyBody(toolName, toolInput, cwd)
	if !parsed {
		return markdown.EscapeHTML(body)
	}
	if body == "" {
		return "🔧 " + markdown.EscapeRich(toolName)
	}
	// Wrap args in a collapsed <details> block; tapping expands to show tool args.
	return fmt.Sprintf("<details><summary>🔧 %s</summary>\n%s\n</details>", markdown.EscapeRich(toolName), body)
}

// BuildCompactToolDetails wraps the compact one-line summary (<=maxLen runes) in a collapsed <details>
// block whose body is the full tool-call args, so the compact rich notification can be expanded to see
// the actual command (Fix 14). A no-arg / unparseable tool has no expandable body → just the summary line.
func BuildCompactToolDetails(toolName string, toolInput json.RawMessage, cwd string, maxLen int) string {
	summary := BuildCompactToolLine(toolName, toolInput, cwd, maxLen)
	body, parsed := buildToolNotifyBody(toolName, toolInput, cwd)
	if !parsed || body == "" {
		return summary
	}
	return "<details><summary>" + summary + "</summary>\n" + body + "\n</details>"
}

// BuildCompactToolLine returns a single-line compact description of a tool call.
// Format: "ToolName: brief_info" (HTML-escaped for use in HTML-mode messages).
// maxLen governs the character (rune) budget for the variable content portion; <=0 defaults to compactMaxLen.
func BuildCompactToolLine(toolName string, toolInput json.RawMessage, cwd string, maxLen int) string {
	if maxLen <= 0 {
		maxLen = compactMaxLen
	}
	var fields map[string]interface{}
	if err := json.Unmarshal(toolInput, &fields); err != nil {
		return markdown.EscapeHTML(toolName)
	}
	// str returns the first present key's value. The fallback list lets a normalised pi tool (CC name, but pi
	// field keys) resolve: e.g. Read/Edit/Write use str("file_path", "path") since pi's field is `path`.
	str := func(keys ...string) string {
		for _, key := range keys {
			if v, ok := fields[key]; ok {
				return fmt.Sprintf("%v", v)
			}
		}
		return ""
	}
	truncate := func(s string, max int) string {
		if utf8.RuneCountInString(s) <= max {
			return s
		}
		limit := max - 1 // reserve 1 rune for "…"
		if limit <= 0 {
			r := []rune(s)
			return string(r[:max])
		}
		pos, runes := 0, 0
		for pos < len(s) && runes < limit {
			_, size := utf8.DecodeRuneInString(s[pos:])
			pos += size
			runes++
		}
		return s[:pos] + "…"
	}
	var emoji string
	switch toolName {
	case "Read":
		emoji = "📖"
	case "Edit":
		emoji = "✏️"
	case "Write":
		emoji = "📝"
	case "Bash":
		emoji = "💻"
	case "ls":
		// pi's `ls` (kept lowercase — no CC analogue; see NormalizePiToolName).
		emoji = "📂"
	case "Glob", "Grep":
		emoji = "🔍"
	case "Agent":
		emoji = "🤖"
	case "WebFetch":
		emoji = "🌐"
	case "WebSearch":
		emoji = "🔎"
	case "Skill":
		emoji = "⚡"
	case "MCP":
		emoji = "🔌"
	case "TaskCreate", "TaskUpdate", "TaskGet", "TaskList", "TaskStop", "TaskOutput":
		emoji = "📋"
	case "NotebookEdit", "EnterPlanMode", "ExitPlanMode", "EnterWorktree", "ExitWorktree":
		emoji = "⚙️"
	default:
		emoji = "🔧"
	}
	var info string
	switch toolName {
	case "Read":
		// Fix 17: compact Read shows only the filename (basename) — the full path is in the collapsed
		// details body. TailPath(...,1) returns the last path segment. pi's field is `path` (fallback).
		info = truncate(TailPath(str("file_path", "path"), 1), maxLen)
	case "Edit", "Write":
		info = truncate(TailPath(str("file_path", "path"), 3), maxLen)
	case "ls":
		// pi `ls` (lowercase): show the listed directory path (field `path`; empty = cwd).
		info = truncate(TailPath(str("path"), 3), maxLen)
	case "Bash":
		info = CompactBashCommand(str("command"), maxLen)
	case "Glob":
		info = truncate(str("pattern"), maxLen)
	case "Grep":
		info = str("pattern")
		if p := str("path"); p != "" {
			info += " in " + TailPath(p, 3)
		}
		info = truncate(info, maxLen)
	case "Agent":
		model := str("model")
		subtype := str("subagent_type")
		desc := str("description")
		var prefix string
		switch {
		case model != "" && subtype != "":
			prefix = "Agent(" + model + "/" + subtype + ")"
		case model != "":
			prefix = "Agent(" + model + ")"
		case subtype != "":
			prefix = "Agent(" + subtype + ")"
		default:
			info = truncate(desc, maxLen)
		}
		if prefix != "" {
			prefixLen := utf8.RuneCountInString(prefix) + 2 // ": " is 2 runes
			remaining := maxLen - prefixLen
			if remaining < 1 {
				remaining = 1
			}
			body := prefix
			if desc != "" {
				body = prefix + ": " + truncate(desc, remaining)
			}
			return emoji + " " + markdown.EscapeHTML(truncate(body, maxLen))
		}
	case "WebFetch":
		info = truncate(str("url"), maxLen)
	case "WebSearch":
		info = truncate(str("query"), maxLen)
	case "Skill":
		info = truncate(str("skill"), maxLen)
	default:
		for k, v := range fields {
			info = fmt.Sprintf("%s=%v", k, v)
			break
		}
		info = truncate(info, maxLen)
	}
	if info == "" {
		return emoji + " " + markdown.EscapeHTML(toolName)
	}
	return emoji + " " + markdown.EscapeHTML(toolName) + ": " + markdown.EscapeHTML(info)
}

// BuildToolResultText formats a tool result for appending to PostToolUse notifications.
// Bash results show stdout and stderr separately; other tools show all fields.
func BuildToolResultText(toolName string, toolResponse json.RawMessage) string {
	if len(toolResponse) == 0 {
		return "✅ Done"
	}
	var strResult string
	if err := json.Unmarshal(toolResponse, &strResult); err == nil {
		return "✅ Result:\n<pre>" + markdown.EscapeHTML(strResult) + "</pre>"
	}
	// pi tool results are an ARRAY of content blocks — [{"type":"text","text":"…"}] (verified in pi 0.84.1
	// transcripts + bot.log). Neither the string unmarshal above nor the map unmarshal below matches an array,
	// so without this branch a pi result falls through to the raw <pre> JSON dump. Join the text blocks and
	// render like the plain-string case. A CC map result (object) fails this array unmarshal and falls through
	// to the map branch unchanged.
	var blocks []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	}
	if err := json.Unmarshal(toolResponse, &blocks); err == nil && len(blocks) > 0 {
		var parts []string
		for _, b := range blocks {
			if b.Type == "text" && b.Text != "" {
				parts = append(parts, b.Text)
			}
		}
		if len(parts) > 0 {
			return "✅ Result:\n<pre>" + markdown.EscapeHTML(strings.Join(parts, "\n")) + "</pre>"
		}
	}
	var fields map[string]interface{}
	if err := json.Unmarshal(toolResponse, &fields); err == nil {
		if toolName == "Bash" {
			var b strings.Builder
			b.WriteString("✅ Result:\n")
			if stdout, ok := fields["stdout"]; ok {
				s := fmt.Sprintf("%v", stdout)
				if s != "" {
					fmt.Fprintf(&b, "<pre>%s</pre>", markdown.EscapeHTML(s))
				}
			}
			if stderr, ok := fields["stderr"]; ok {
				s := fmt.Sprintf("%v", stderr)
				if s != "" {
					fmt.Fprintf(&b, "\nstderr:\n<pre>%s</pre>", markdown.EscapeHTML(s))
				}
			}
			result := b.String()
			if result == "✅ Result:\n" {
				return "✅ Done"
			}
			return result
		}
		if toolName == "AskUserQuestion" {
			var b strings.Builder
			b.WriteString("✅ Result:\n")
			if answers, ok := fields["answers"].(map[string]interface{}); ok {
				for q, a := range answers {
					fmt.Fprintf(&b, "%s → %s\n", markdown.EscapeHTML(fmt.Sprintf("%v", q)), markdown.EscapeHTML(fmt.Sprintf("%v", a)))
				}
			}
			result := b.String()
			if result == "✅ Result:\n" {
				return "✅ Done"
			}
			return result
		}
		var b strings.Builder
		b.WriteString("✅ Result:\n")
		for k, v := range fields {
			switch v.(type) {
			case string, float64, bool:
				fmt.Fprintf(&b, "%s: %s\n", k, markdown.EscapeHTML(fmt.Sprintf("%v", v)))
			default:
				jsonBytes, err := json.MarshalIndent(v, "", "  ")
				if err == nil {
					fmt.Fprintf(&b, "%s:\n<pre>%s</pre>\n", k, markdown.EscapeHTML(string(jsonBytes)))
				} else {
					fmt.Fprintf(&b, "%s: %s\n", k, markdown.EscapeHTML(fmt.Sprintf("%v", v)))
				}
			}
		}
		return b.String()
	}
	return "✅ Result:\n<pre>" + markdown.EscapeHTML(string(toolResponse)) + "</pre>"
}
