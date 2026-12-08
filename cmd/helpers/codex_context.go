package helpers

import (
	"encoding/json"
	"os"
)

type codexContextModel struct {
	Name     string `json:"model"`
	Provider string `json:"model_provider_id"`
}

// ReadCodexContextUsage reads the most recent usable request snapshot from a registered rollout.
func ReadCodexContextUsage(transcriptPath string) (ContextUsage, bool) {
	file, err := os.Open(transcriptPath)
	if err != nil {
		return ContextUsage{}, false
	}
	defer file.Close()

	reader, err := newBackwardLineReader(file)
	if err != nil {
		return ContextUsage{}, false
	}
	var snapshot ContextUsage
	var latestModel codexContextModel
	var latestWindow int
	end := reader.pos
	for end-reader.pos-int64(len(reader.buf)) < 8<<20 {
		line, ok := reader.next()
		if !ok {
			break
		}
		var record struct {
			Type    string `json:"type"`
			Payload struct {
				codexContextModel
				Type           string            `json:"type"`
				Window         int               `json:"model_context_window"`
				ToModel        string            `json:"to_model"`
				ThreadSettings codexContextModel `json:"thread_settings"`
				Info           json.RawMessage   `json:"info"`
			} `json:"payload"`
		}
		if json.Unmarshal([]byte(line), &record) != nil {
			continue
		}
		p := record.Payload
		var model codexContextModel
		switch record.Type {
		case "compacted":
			if snapshot.WindowSize == 0 {
				return ContextUsage{}, false
			}
		case "turn_context":
			model = p.codexContextModel
		case "event_msg":
			switch p.Type {
			case "token_count":
				if snapshot.WindowSize == 0 {
					snapshot = codexTokenSnapshot(p.Info)
					if snapshot.WindowSize > 0 && latestWindow > 0 && snapshot.WindowSize != latestWindow {
						return ContextUsage{}, false
					}
				}
			case "task_started":
				if snapshot.WindowSize == 0 && latestWindow == 0 {
					latestWindow = p.Window
				}
			case "thread_settings_applied":
				model = p.ThreadSettings
			case "context_compacted", "thread_rolled_back":
				if snapshot.WindowSize == 0 {
					return ContextUsage{}, false
				}
			case "model_reroute":
				if p.ToModel == "" {
					if snapshot.WindowSize > 0 && latestModel.Name == "" {
						return snapshot, true
					}
					return ContextUsage{}, false
				}
				model.Name = p.ToModel
			}
		}
		if model.Name == "" {
			continue
		}
		if snapshot.WindowSize == 0 {
			if latestModel.Name == "" {
				latestModel = model
			}
			continue
		}
		if latestModel.Name != "" && (latestModel.Name != model.Name ||
			latestModel.Provider != "" && model.Provider != "" && latestModel.Provider != model.Provider) {
			return ContextUsage{}, false
		}
		return snapshot, true
	}
	if snapshot.WindowSize > 0 && latestModel.Name == "" {
		return snapshot, true
	}
	return ContextUsage{}, false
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
