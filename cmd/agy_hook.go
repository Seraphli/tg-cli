package cmd

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"path/filepath"
	"strings"
	"time"

	"github.com/Seraphli/tg-cli/cmd/helpers"
)

type agyHookPayload struct {
	Event          string           `json:"hookEventName"`
	ConversationID string           `json:"conversationId"`
	Transcript     string           `json:"transcriptPath"`
	WorkspacePaths []string         `json:"workspacePaths"`
	CWD            string           `json:"cwd"`
	UserInput      string           `json:"lastUserInput"`
	Termination    string           `json:"terminationReason"`
	FullyIdle      bool             `json:"fullyIdle"`
	Error          string           `json:"error"`
	Step           int              `json:"stepIdx"`
	Tool           *helpers.AGYTool `json:"toolCall"`
}

func forwardAGYHook(data []byte, target string, port int) error {
	if !strings.Contains(target, "@") {
		return nil
	}
	var raw agyHookPayload
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}
	if !helpers.ValidAGYID(raw.ConversationID) {
		return nil
	}
	found := false
	for _, event := range agyEvents {
		if raw.Event == event {
			found = true
			break
		}
	}
	if !found {
		return nil
	}
	cwd := helpers.GetPaneCWD(target)
	if len(raw.WorkspacePaths) > 0 {
		if cwd != "" {
			want, _ := helpers.CanonicalAGYWorkDir(cwd)
			workspace, _ := helpers.CanonicalAGYWorkDir(raw.WorkspacePaths[0])
			if want != "" && workspace != "" && want != workspace {
				return nil
			}
		} else {
			cwd = raw.WorkspacePaths[0]
		}
	}
	if cwd == "" {
		cwd = raw.CWD
	}
	payload := helpers.HookPayload{
		HookEventName: raw.Event, Backend: "agy", SessionID: raw.ConversationID, TmuxTarget: target,
		CWD: cwd, Project: filepath.Base(cwd), TranscriptPath: raw.Transcript,
		Prompt: raw.UserInput, StopReason: raw.Termination, Error: raw.Error, Final: raw.FullyIdle, Index: raw.Step,
	}
	if turn, _, err := helpers.ReadAGYTurn(raw.Transcript); err == nil && turn.Kind != "" {
		payload.TurnID = turn.Identity()
	}
	if raw.Tool != nil {
		payload.ToolName, payload.ToolInput = helpers.NormalizeAGYTool(*raw.Tool)
		payload.ToolUseID = raw.Tool.ID
	}
	body, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	url := fmt.Sprintf("http://127.0.0.1:%d/hook/%s", port, raw.Event)
	client := &http.Client{Timeout: 2 * time.Second}
	resp, err := client.Post(url, "application/json", bytes.NewReader(body))
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("Antigravity hook forwarding: HTTP %d", resp.StatusCode)
	}
	return nil
}
