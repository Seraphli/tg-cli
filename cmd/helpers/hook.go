package helpers

import (
	"encoding/json"
	"io"
	"net/http"
	"strings"

	"github.com/Seraphli/tg-cli/cmd/stores"
	"github.com/Seraphli/tg-cli/internal/notify"
)

// HookPayload represents the CC payload enriched by hook.go.
type HookPayload struct {
	HookEventName        string          `json:"hook_event_name"`
	SessionID            string          `json:"session_id"`
	CWD                  string          `json:"cwd"`
	TranscriptPath       string          `json:"transcript_path"`
	ToolName             string          `json:"tool_name"`
	ToolInput            json.RawMessage `json:"tool_input"`
	PermSuggestions      json.RawMessage `json:"permission_suggestions"`
	TmuxTarget           string          `json:"tmux_target"`
	Project              string          `json:"project"`
	Source               string          `json:"source"`
	LastAssistantMessage string          `json:"last_assistant_message"`
	Error                string          `json:"error"`
	ErrorMessage         string          `json:"error_message"`
	StopReason           string          `json:"stop_reason"`
	AgentID              string          `json:"agent_id"`
	AgentType            string          `json:"agent_type"`
	Backend              string          `json:"backend"`
	Model                json.RawMessage `json:"model,omitempty"`
	ModelName            json.RawMessage `json:"model_name,omitempty"`
	PermissionMode       json.RawMessage `json:"permission_mode,omitempty"`
	ThinkingLevel        json.RawMessage `json:"thinking_level,omitempty"`
	ToolUseID            string          `json:"tool_use_id"`
	ToolResponse         json.RawMessage `json:"tool_response"`
	Prompt               string          `json:"prompt"`
	PromptID             string          `json:"prompt_id"`
	TurnID               string          `json:"turn_id"`
	MessageID            string          `json:"message_id"`
	Index                int             `json:"index"`
	Final                bool            `json:"final"`
	Delta                string          `json:"delta"`

	AGYAutoCompactOverride string             `json:"agy_auto_compact_override,omitempty"`
	AGYRuntime             notify.RuntimeInfo `json:"-"`
}

func optionalString(raw json.RawMessage) string {
	if len(raw) == 0 {
		return ""
	}
	var value string
	_ = json.Unmarshal(raw, &value)
	return strings.TrimSpace(value)
}

// DirectRuntime reads only the event and its session's prompt observation, never files.
func (p *HookPayload) DirectRuntime(info *stores.SessionInfo) notify.RuntimeInfo {
	switch p.Backend {
	case "pi":
		model := optionalString(p.ModelName)
		if model == "" {
			model = optionalString(p.Model)
		}
		return notify.RuntimeInfo{Model: model, Effort: optionalString(p.ThinkingLevel)}
	case "agy":
		return p.AGYRuntime
	case "", "cc":
		mode := optionalString(p.PermissionMode)
		if mode == "bypassPermissions" {
			mode = "bypass"
		}
		if mode == "" && info != nil {
			mode = info.CCPermission(p.PromptID)
		}
		model := optionalString(p.Model)
		if model == "<synthetic>" {
			model = ""
		}
		return notify.RuntimeInfo{Model: model, PermissionMode: mode}
	}
	return notify.RuntimeInfo{}
}

// ParseHookPayload reads and parses the hook payload from an HTTP request body.
func ParseHookPayload(r *http.Request) (*HookPayload, []byte, error) {
	body, err := io.ReadAll(r.Body)
	if err != nil {
		return nil, nil, err
	}
	var p HookPayload
	if err := json.Unmarshal(body, &p); err != nil {
		return nil, body, err
	}
	return &p, body, nil
}
