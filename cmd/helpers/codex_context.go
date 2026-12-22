package helpers

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"

	"github.com/Seraphli/tg-cli/internal/notify"
)

type codexContextModel struct {
	Name     json.RawMessage `json:"model"`
	Provider json.RawMessage `json:"model_provider_id"`
	Approval json.RawMessage `json:"approval_policy"`
}

func (m codexContextModel) matches(other codexContextModel) bool {
	a, b := optionalString(m.Provider), optionalString(other.Provider)
	return optionalString(m.Name) == optionalString(other.Name) && (a == "" || b == "" || a == b)
}

// CodexDisplayName resolves an already attributed rollout model for the header.
func CodexDisplayName(path, raw string) string {
	if raw == "" {
		return raw
	}
	home := os.Getenv("CODEX_HOME")
	path = filepath.Clean(path)
	if ok, _ := filepath.Match("rollout-*.jsonl", filepath.Base(path)); ok && filepath.IsAbs(path) {
		for dir := filepath.Dir(path); dir != filepath.Dir(dir); dir = filepath.Dir(dir) {
			if filepath.Base(dir) == "sessions" {
				home = filepath.Dir(dir)
				break
			}
		}
	}
	if home == "" {
		user, err := os.UserHomeDir()
		if err != nil {
			return raw
		}
		home = filepath.Join(user, ".codex")
	}
	var catalog struct {
		Models []struct {
			Slug        string `json:"slug"`
			DisplayName string `json:"display_name"`
		} `json:"models"`
	}
	data, err := os.ReadFile(filepath.Join(home, "models_cache.json"))
	if err != nil || json.Unmarshal(data, &catalog) != nil {
		return raw
	}
	for _, m := range catalog.Models {
		if m.Slug == raw && strings.TrimSpace(m.DisplayName) != "" {
			return strings.TrimSpace(m.DisplayName)
		}
	}
	return raw
}

// ReadCodexContextUsage reads the most recent usable request snapshot from a registered rollout.
func ReadCodexContextUsage(transcriptPath string) (ContextUsage, bool) {
	usage, _, ok := readCodexContext(transcriptPath)
	return usage, ok
}

func readCodexContext(transcriptPath string) (ContextUsage, notify.RuntimeInfo, bool) {
	var runtime notify.RuntimeInfo
	file, err := os.Open(transcriptPath)
	if err != nil {
		return ContextUsage{}, runtime, false
	}
	defer file.Close()

	reader, err := newBackwardLineReader(file)
	if err != nil {
		return ContextUsage{}, runtime, false
	}
	var snapshot ContextUsage
	var latestModel, request codexContextModel
	var usageDone, runtimeDone, haveTurn, pastStart bool
	var latestWindow int
	end := reader.pos
	for end-reader.pos-int64(len(reader.buf)) < 8<<20 {
		line, ok := reader.next()
		if !ok || end-reader.pos-int64(len(reader.buf)) > 8<<20 {
			break
		}
		var record struct {
			Type    string `json:"type"`
			Payload struct {
				codexContextModel
				Type           string          `json:"type"`
				Window         int             `json:"model_context_window"`
				ToModel        json.RawMessage `json:"to_model"`
				Effort         json.RawMessage `json:"effort"`
				Sandbox        json.RawMessage `json:"sandbox_policy"`
				ThreadSettings json.RawMessage `json:"thread_settings"`
				Info           json.RawMessage `json:"info"`
			} `json:"payload"`
		}
		if json.Unmarshal([]byte(line), &record) != nil {
			continue
		}
		p := record.Payload
		var model codexContextModel
		switch record.Type {
		case "compacted":
			runtimeDone = true
			usageDone = usageDone || snapshot.WindowSize == 0
		case "turn_context":
			model = p.codexContextModel
			if !runtimeDone && !pastStart && !haveTurn {
				// A request owns its approval and sandbox. Only its compatible thread tier can be older.
				request, haveTurn = model, true
				var policy struct{ Type json.RawMessage }
				_ = json.Unmarshal(p.Sandbox, &policy)
				runtime.PermissionMode, runtime.Sandbox = optionalString(model.Approval), optionalString(policy.Type)
				if name := optionalString(model.Name); runtime.Model == "" || runtime.Model == name {
					runtime.Model, runtime.Effort = name, optionalString(p.Effort)
				}
			}
		case "event_msg":
			switch p.Type {
			case "token_count":
				if !usageDone && snapshot.WindowSize == 0 {
					snapshot = codexTokenSnapshot(p.Info)
					if snapshot.WindowSize > 0 && latestWindow > 0 && snapshot.WindowSize != latestWindow {
						snapshot, usageDone = ContextUsage{}, true
					}
				}
			case "task_started":
				pastStart = true
				if snapshot.WindowSize == 0 && latestWindow == 0 {
					latestWindow = p.Window
				}
			case "thread_settings_applied":
				var settings struct {
					codexContextModel
					Effort json.RawMessage `json:"reasoning_effort"`
					Tier   json.RawMessage `json:"service_tier"`
				}
				_ = json.Unmarshal(p.ThreadSettings, &settings)
				model = settings.codexContextModel
				if !runtimeDone {
					// Even a partial settings change supersedes the previous request.
					runtimeDone = true
					name := optionalString(model.Name)
					if !haveTurn {
						runtime.PermissionMode = optionalString(model.Approval)
						if runtime.Model == "" || runtime.Model == name {
							runtime.Model, runtime.Effort = name, optionalString(settings.Effort)
						}
					}
					if runtime.Model == name && (!haveTurn || name != "" && request.matches(model)) {
						runtime.Tier = optionalString(settings.Tier)
					}
				}
			case "context_compacted", "thread_rolled_back":
				runtimeDone = true
				usageDone = usageDone || snapshot.WindowSize == 0
			case "model_reroute":
				model.Name = p.ToModel
				if !runtimeDone && !haveTurn && !pastStart && runtime.Model == "" {
					runtime.Model = optionalString(model.Name)
					runtimeDone = runtime.Model == ""
				}
				if optionalString(model.Name) == "" {
					usageDone = true
				}
			}
		}
		// Usage may need older evidence after this turn's runtime has been resolved, or vice versa.
		if !usageDone && optionalString(model.Name) != "" {
			if snapshot.WindowSize > 0 {
				usageDone = true
				if optionalString(latestModel.Name) != "" && !latestModel.matches(model) {
					snapshot = ContextUsage{}
				}
				latestModel = codexContextModel{}
			} else if optionalString(latestModel.Name) == "" {
				latestModel = model
			}
		}
		if usageDone && runtimeDone {
			break
		}
	}
	if snapshot.WindowSize > 0 && optionalString(latestModel.Name) == "" {
		return snapshot, runtime, true
	}
	return ContextUsage{}, runtime, false
}

func codexTokenSnapshot(raw json.RawMessage) ContextUsage {
	var info struct {
		Window int `json:"model_context_window"`
		Last   struct {
			Total *int `json:"total_tokens"`
		} `json:"last_token_usage"`
	}
	if json.Unmarshal(raw, &info) != nil || info.Window <= 0 || info.Last.Total == nil || *info.Last.Total < 0 {
		return ContextUsage{}
	}
	return ContextUsage{
		Percent:    float64(*info.Last.Total) * 100 / float64(info.Window),
		UsedTokens: *info.Last.Total,
		WindowSize: info.Window,
	}
}
