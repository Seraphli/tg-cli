package hooks

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/Seraphli/tg-cli/cmd/helpers"
	"github.com/Seraphli/tg-cli/cmd/stores"
	"github.com/Seraphli/tg-cli/cmd/types"
	"github.com/Seraphli/tg-cli/internal/injector"
	"github.com/Seraphli/tg-cli/internal/logger"
	"github.com/Seraphli/tg-cli/internal/notify"
	tele "gopkg.in/telebot.v3"
)

type agyPermissionAPI interface {
	WatchStep(context.Context, string, int, func(helpers.AGYNativeStep) error) error
	Step(string, int) (helpers.AGYNativeStep, error)
	Decide(string, helpers.AGYNativeStep, bool) error
	Cancel(string) error
}

// The native process remains responsible for policy and approval scope.
var openAGYPermissionAPI = func(target injector.TmuxTarget) (agyPermissionAPI, string, error) {
	client, pid, err := helpers.OpenAGYClient(target)
	return client, pid, err
}

type agyPermissionPayload struct {
	Hook helpers.HookPayload   `json:"hook"`
	PID  string                `json:"pid"`
	Step helpers.AGYNativeStep `json:"step"`
}

func agyPermissionSessionMatches(bs *types.BotState, session, target string) bool {
	actual, ok := bs.SessionState.FindByTarget(target)
	return ok && actual == session
}

const agyApprovalCancelled = "❌ Cancelled"

func agyApprovalResult(step, original helpers.AGYNativeStep) string {
	if step.TrajectoryID != original.TrajectoryID || step.Index != original.Index ||
		step.ToolID != original.ToolID || original.Permission == nil ||
		(step.Permission != nil && (step.Permission.Action != original.Permission.Action || step.Permission.Target != original.Permission.Target)) {
		return agyApprovalCancelled
	}
	decision := "⌨️ Answered on desktop"
	var matched bool
	for _, completed := range step.CompletedPermissions {
		if completed.Resource.Action != original.Permission.Action || completed.Resource.Target != original.Permission.Target {
			continue
		}
		if matched {
			return "⌨️ Answered on desktop"
		}
		matched = true
		if completed.Allow {
			decision = "allow"
		} else {
			decision = "deny"
		}
	}
	return decision
}

func logAGYPermissionError(p helpers.HookPayload, err error) {
	logger.Warn(fmt.Sprintf("Antigravity approval API: session=%s tool_use_id=%s err=%v", p.SessionID, p.ToolUseID, err))
}

func watchAGYPermission(bs *types.BotState, p *helpers.HookPayload, chat *tele.Chat, topic int) {
	if chat == nil || p.ToolUseID == "" {
		return
	}
	target, err := injector.ParseTarget(p.TmuxTarget)
	if err != nil {
		return
	}
	go observeAGYPermission(bs, *p, chat, topic, target)
}

// PreToolUse precedes native policy evaluation. Observe until that exact step
// finishes or requests permission; do not turn a hook into an approval itself.
func observeAGYPermission(bs *types.BotState, p helpers.HookPayload, chat *tele.Chat, topic int, target injector.TmuxTarget) {
	client, pid, err := openAGYPermissionAPI(target)
	if err != nil {
		logAGYPermissionError(p, err)
		return
	}
	ctx, cancel := context.WithCancel(context.Background())
	updates := make(chan helpers.AGYNativeStep)
	go func() {
		defer close(updates)
		delay := 400 * time.Millisecond
		for ctx.Err() == nil {
			err := client.WatchStep(ctx, p.SessionID, p.Index, func(step helpers.AGYNativeStep) error {
				select {
				case updates <- step:
					delay = 400 * time.Millisecond
					return nil
				case <-ctx.Done():
					return ctx.Err()
				}
			})
			if ctx.Err() != nil || errors.Is(err, helpers.ErrAGYApprovalExpired) || errors.Is(err, helpers.ErrAGYNoConnection) {
				return
			}
			if err != nil && delay == 400*time.Millisecond && !errors.Is(err, helpers.ErrAGYStepUnavailable) {
				logAGYPermissionError(p, err)
			}
			select {
			case <-ctx.Done():
				return
			case <-time.After(delay):
				delay = min(2*delay, 3200*time.Millisecond)
			}
		}
	}()
	defer func() {
		cancel()
		for range updates {
		}
	}()
	ticker := time.NewTicker(400 * time.Millisecond)
	defer ticker.Stop()
	var id string
	for {
		select {
		case <-ticker.C:
			if !agyPermissionSessionMatches(bs, p.SessionID, p.TmuxTarget) {
				if id != "" {
					_ = resolveAGYPermission(bs, id, target, nil, pid, "")
				}
				return
			}
			if id != "" {
				if snap, ok := bs.PendingWait.GetSnapshot(id); !ok || snap.Resolved {
					return
				}
			}
		case step, ok := <-updates:
			if !ok {
				if id != "" {
					_ = resolveAGYPermission(bs, id, target, nil, pid, "")
				}
				return
			}
			if id != "" {
				err = resolveAGYPermission(bs, id, target, &step, pid, "")
				if errors.Is(err, helpers.ErrAGYApprovalExpired) {
					return
				}
				if err != nil {
					logAGYPermissionError(p, err)
				}
				continue
			}
			switch step.Status {
			case "CORTEX_STEP_STATUS_DONE", "CORTEX_STEP_STATUS_ERROR", "CORTEX_STEP_STATUS_CANCELED":
				return
			}
			if step.ToolID != p.ToolUseID || step.Index != p.Index {
				return
			}
			if step.Status == "CORTEX_STEP_STATUS_WAITING" && step.Permission != nil {
				id, err = registerAGYPermission(bs, p, pid, step, chat, topic, target)
				if err != nil {
					logAGYPermissionError(p, err)
				}
				if id == "" {
					return
				}
			}
		}
	}
}

func registerAGYPermission(bs *types.BotState, p helpers.HookPayload, pid string, step helpers.AGYNativeStep, chat *tele.Chat, topic int, target injector.TmuxTarget) (string, error) {
	var id string
	err := injector.WithInjectLock(target, func() error {
		if !agyPermissionSessionMatches(bs, p.SessionID, p.TmuxTarget) {
			return nil
		}
		if _, pending := bs.PendingWait.FindByTmuxTarget(p.TmuxTarget); pending {
			return nil
		}
		var nonce [12]byte
		if _, err := rand.Read(nonce[:]); err != nil {
			return err
		}
		payload, err := json.Marshal(agyPermissionPayload{Hook: p, PID: pid, Step: step})
		if err != nil {
			return err
		}
		id = hex.EncodeToString(nonce[:])
		bs.PendingWait.Register(&stores.PendingWaitEntry{
			UUID: id, Backend: "agy", SessionID: p.SessionID, TmuxTarget: p.TmuxTarget, ToolName: p.ToolName,
			ToolUseID: p.ToolUseID, ToolInputCanonical: helpers.CanonicalToolInput(p.ToolInput),
			Payload: payload, ChatID: chat.ID, TopicID: topic,
		})
		return nil
	})
	if err != nil || id == "" {
		return id, err
	}
	bs.MessageQueue.DispatchAsync(p.SessionID, "msg:agy-permission", func() error {
		snap, ok := bs.PendingWait.GetSnapshot(id)
		if !ok || snap.Resolved {
			return nil
		}
		data := agyPermissionCardData(bs, p, *step.Permission)
		result := sendPermissionCard(bs, p.SessionID, id, chat, topic, data, "")
		if result.MainErr != nil {
			bs.PendingWait.Remove(id)
			bs.PendingMsgStore.Delete(id)
			logAGYPermissionError(p, fmt.Errorf("send approval card: %w", result.MainErr))
			return nil
		}
		bs.PendingWait.BackfillMsgID(id, result.MsgID, result.ChatID, result.TopicID, result.MsgText)
		if edit := bs.PendingMsgStore.SetAndTakeEdit(id, result.MsgID, result.ChatID, result.MsgText, result.TopicID); edit != nil {
			go edit()
		}
		logger.Info(fmt.Sprintf("Antigravity approval sent: chat=%d topic=%d msg_id=%d tool_use_id=%s", result.ChatID, result.TopicID, result.MsgID, p.ToolUseID))
		return nil
	})
	return id, nil
}

func agyPermissionCardData(bs *types.BotState, p helpers.HookPayload, permission helpers.AGYNativePermission) notify.PermissionData {
	var input map[string]interface{}
	json.Unmarshal(p.ToolInput, &input)
	if input == nil {
		input = make(map[string]interface{})
	}
	var targetField string
	switch p.ToolName {
	case "Bash":
		targetField = "command"
	case "Read", "Write", "Edit":
		targetField = "file_path"
	}
	if targetField != "" && permission.Target != "" && (input[targetField] == nil || input[targetField] == "") {
		input[targetField] = permission.Target
	}
	var description []string
	summary, _ := input["description"].(string)
	if summary == "" {
		summary, _ = input["Description"].(string)
	}
	if summary == "" {
		summary, _ = input["toolSummary"].(string)
	}
	if summary != "" && summary != permission.Description {
		description = append(description, summary)
	}
	if permission.Action != "" {
		description = append(description, "Action: "+permission.Action)
	}
	if permission.Target != "" && (targetField == "" || input[targetField] != permission.Target) {
		description = append(description, "Target: "+permission.Target)
	}
	if permission.Description != "" {
		description = append(description, permission.Description)
	}
	if len(description) > 0 {
		input["description"] = strings.Join(description, "\n")
	}
	data := notify.PermissionData{
		Project: p.Project, CWD: p.CWD, TmuxTarget: p.TmuxTarget,
		ToolName: p.ToolName, ToolInput: input, CLICommand: helpers.GetPaneCLICommand(p.TmuxTarget),
	}
	if info := bs.SessionState.FindInfoByTarget(p.TmuxTarget); info != nil {
		data.AgentName = info.Name
		if info.CWD != "" {
			data.CWD = info.CWD
		}
	}
	if data.CLICommand == "" {
		data.CLICommand = "agy"
	}
	return data
}

func finishAGYPermission(bs *types.BotState, session, toolID string) {
	for _, snap := range bs.PendingWait.FindBySessionSnapshots(session) {
		if snap.Backend != "agy" || snap.Resolved || (toolID != "" && snap.ToolUseID != toolID) {
			continue
		}
		target, err := injector.ParseTarget(snap.TmuxTarget)
		if err != nil {
			continue
		}
		// The terminal Hook must return even while a button holds the pane lock.
		go func() {
			err := resolveAGYPermission(bs, snap.UUID, target, nil, "", "")
			if err != nil && !errors.Is(err, helpers.ErrAGYApprovalExpired) {
				logger.Warn(fmt.Sprintf("Antigravity final approval query: session=%s tool_use_id=%s err=%v", session, snap.ToolUseID, err))
			}
		}()
	}
}

func DecideAGYPermission(bs *types.BotState, snap stores.EntrySnapshot, decision string, owner ...helpers.InterruptOwner) error {
	if snap.Backend != "agy" || snap.Resolved {
		return helpers.ErrAGYApprovalExpired
	}
	if decision != "allow" && decision != "deny" && decision != "cancel" {
		return fmt.Errorf("invalid Antigravity approval decision")
	}
	target, err := injector.ParseTarget(snap.TmuxTarget)
	if err != nil {
		return helpers.ErrAGYApprovalExpired
	}
	err = resolveAGYPermission(bs, snap.UUID, target, nil, "", decision, owner...)
	if err == nil {
		logger.Info(fmt.Sprintf("Antigravity approval decided: session=%s tool_use_id=%s decision=%s", snap.SessionID, snap.ToolUseID, decision))
	}
	return err
}

// A Telegram decision holds the pane lock through the native call and the CAS.
// Observations query outside the lock so a slow API read cannot block pane input.
func resolveAGYPermission(bs *types.BotState, id string, target injector.TmuxTarget, observed *helpers.AGYNativeStep, pid, decision string, owner ...helpers.InterruptOwner) error {
	getPending := func() (stores.EntrySnapshot, bool) {
		snap, ok := bs.PendingWait.GetSnapshot(id)
		return snap, ok && !snap.Resolved && snap.Backend == "agy" && snap.TmuxTarget == injector.FormatTarget(target)
	}
	var label string
	var queryErr error
	if decision == "" {
		snap, ok := getPending()
		if !ok {
			return helpers.ErrAGYApprovalExpired
		}
		label, queryErr = agyPermissionOutcome(bs, snap, target, observed, pid, "")
		if label == "" {
			return queryErr
		}
	}
	var snap stores.EntrySnapshot
	var won bool
	err := injector.WithInjectLock(target, func() error {
		if err := validateAGYInterruptOwner(target, owner); err != nil {
			return err
		}
		current, ok := getPending()
		if !ok {
			return helpers.ErrAGYApprovalExpired
		}
		if len(owner) > 0 && current.SessionID != owner[0].SessionID {
			return helpers.ErrInterruptOwnerExpired
		}
		snap = current
		if decision != "" {
			label, queryErr = agyPermissionOutcome(bs, snap, target, nil, "", decision)
		} else if !agyPermissionSessionMatches(bs, snap.SessionID, snap.TmuxTarget) {
			label = agyApprovalCancelled
		}
		if label != "" {
			won, _, _ = bs.PendingWait.ResolveIfUnresolved(id, stores.WaitEvent{Type: "cancel"})
		}
		return queryErr
	})
	if won {
		helpers.FreezePermissionEdit(bs, snap, label, true)
	}
	return err
}

func agyPermissionOutcome(bs *types.BotState, snap stores.EntrySnapshot, target injector.TmuxTarget, observed *helpers.AGYNativeStep, pid, decision string) (string, error) {
	var payload agyPermissionPayload
	if err := json.Unmarshal(snap.Payload, &payload); err != nil || payload.PID == "" ||
		payload.Hook.SessionID != snap.SessionID || payload.Hook.ToolUseID != snap.ToolUseID ||
		payload.Hook.TmuxTarget != snap.TmuxTarget || payload.Hook.Index != payload.Step.Index ||
		payload.Step.ToolID != snap.ToolUseID || payload.Step.TrajectoryID == "" || payload.Step.Permission == nil ||
		!agyPermissionSessionMatches(bs, snap.SessionID, snap.TmuxTarget) {
		return agyApprovalCancelled, helpers.ErrAGYApprovalExpired
	}
	var client agyPermissionAPI
	var step helpers.AGYNativeStep
	var err error
	if pid != "" {
		if observed == nil || pid != payload.PID {
			return agyApprovalCancelled, helpers.ErrAGYApprovalExpired
		}
		step = *observed
	} else {
		client, pid, err = openAGYPermissionAPI(target)
		if (pid != "" && pid != payload.PID) || errors.Is(err, helpers.ErrAGYNoConnection) || errors.Is(err, helpers.ErrAGYApprovalExpired) {
			return agyApprovalCancelled, helpers.ErrAGYApprovalExpired
		}
		if err != nil {
			return "", err
		}
		if pid != payload.PID {
			return agyApprovalCancelled, helpers.ErrAGYApprovalExpired
		}
		step, err = client.Step(snap.SessionID, payload.Step.Index)
	}
	if errors.Is(err, helpers.ErrAGYApprovalExpired) || errors.Is(err, helpers.ErrAGYNoConnection) || errors.Is(err, helpers.ErrAGYStepUnavailable) {
		return agyApprovalCancelled, helpers.ErrAGYApprovalExpired
	}
	if err != nil {
		return "", err
	}
	label := agyApprovalResult(step, payload.Step)
	if step.Status == "CORTEX_STEP_STATUS_WAITING" && step.Permission == nil {
		return agyApprovalCancelled, helpers.ErrAGYApprovalExpired
	}
	if label == agyApprovalCancelled || step.Status != "CORTEX_STEP_STATUS_WAITING" {
		return label, helpers.ErrAGYApprovalExpired
	}
	switch decision {
	case "":
		return "", nil
	case "cancel":
		label = agyApprovalCancelled
		err = client.Cancel(snap.SessionID)
	default:
		label = decision
		err = client.Decide(snap.SessionID, payload.Step, decision == "allow")
	}
	if errors.Is(err, helpers.ErrAGYApprovalExpired) || errors.Is(err, helpers.ErrAGYNoConnection) {
		return agyApprovalCancelled, helpers.ErrAGYApprovalExpired
	}
	if err != nil {
		return "", err
	}
	return label, nil
}

func validateAGYInterruptOwner(target injector.TmuxTarget, owner []helpers.InterruptOwner) error {
	if len(owner) == 0 {
		return nil
	}
	// The title supplies the native session identity before its registration hook arrives.
	_, liveID := helpers.AGYTitleState(helpers.GetPaneTitle(injector.FormatTarget(target)))
	if (liveID != "" && liveID != owner[0].SessionID) || !owner[0].StillOwner() {
		return helpers.ErrInterruptOwnerExpired
	}
	return nil
}

func InterruptAGY(bs *types.BotState, target injector.TmuxTarget, owner ...helpers.InterruptOwner) (bool, error) {
	if snap, ok := bs.PendingWait.FindByTmuxTarget(injector.FormatTarget(target)); ok && snap.Backend == "agy" {
		if len(owner) > 0 && (snap.SessionID != owner[0].SessionID || !owner[0].StillOwner()) {
			return false, helpers.ErrInterruptOwnerExpired
		}
		err := DecideAGYPermission(bs, *snap, "cancel", owner...)
		return err == nil, err
	}
	sent := false
	err := injector.WithInjectLock(target, func() error {
		if err := validateAGYInterruptOwner(target, owner); err != nil {
			return err
		}
		view, err := helpers.ReadAGYView(target)
		if err != nil || (view.State != helpers.AGYWorking && view.State != helpers.AGYCompacting) {
			return err
		}
		sent = true
		return injector.SendKeys(target, "Escape")
	})
	return sent, err
}
