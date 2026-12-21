package helpers

import (
	"fmt"
	"strings"

	"github.com/Seraphli/tg-cli/cmd/stores"
	"github.com/Seraphli/tg-cli/internal/injector"
	"github.com/Seraphli/tg-cli/internal/logger"
	"github.com/Seraphli/tg-cli/internal/telegram"
	"github.com/gotd/td/tg"
)

// ErrInjectNotConfirmed is returned when inject confirmation fails (CapturePane miss + channel timeout).
var ErrInjectNotConfirmed = fmt.Errorf("inject not confirmed")

// DoRespondAsk responds to AskUserQuestion: resolve via ResolveIfUnresolved + EditOrDefer.
// Uses the snapshot of the resolved action card.
// EditFunc uses PendingMsgStore-provided msgID and chatID parameters.
func DoRespondAsk(
	bot *telegram.Client,
	pendingWait *stores.PendingWaitStore,
	reactionTracker *stores.ReactionTrackerStore,
	pendingMsgStore *stores.PendingMsgStore,
	snap stores.EntrySnapshot,
	answers map[string]string,
	frozenLabel string,
) error {
	uuid, msgID := snap.UUID, snap.MsgID
	waitEntry, wok := pendingWait.Get(uuid)
	if !wok {
		cleanupAskState(bot, pendingWait, msgID, uuid, "wait entry missing")
		return fmt.Errorf("hook dead (stale pending)")
	}
	ccOutput := BuildAskCCOutput(waitEntry.Payload, answers)
	// Pre-build frozen markup before CAS using snap.Questions
	var frozenMarkup *tg.ReplyInlineMarkup
	if len(snap.Questions) > 0 {
		frozenMarkup = BuildFrozenMarkup(snap.Questions, frozenLabel, snap.MsgText)
		reactionTracker.RecordPending(bot, snap.TmuxTarget, snap.ChatID, msgID)
	}
	won, _, _ := pendingWait.ResolveIfUnresolved(uuid, stores.WaitEvent{
		Type:   "answer",
		Output: ccOutput,
	})
	if !won {
		return nil
	}
	if frozenMarkup != nil && pendingMsgStore != nil {
		capturedMarkup := frozenMarkup
		capturedLabel := frozenLabel
		pendingMsgStore.EditOrDefer(uuid, func(eID int, chatID int64, body string, _ int) {
			editMsg := telegram.MessageAt(chatID, eID)
			err := RetryFreezeEdit(bot, editMsg, "", capturedMarkup)
			if err != nil {
				logger.Error(fmt.Sprintf("DoRespondAsk: EDIT failed msg_id=%d label=%s err=%v", eID, capturedLabel, err))
			} else {
				logger.Info(fmt.Sprintf("DoRespondAsk: EDIT completed msg_id=%d label=%s", eID, capturedLabel))
			}
		})
	} else if frozenMarkup != nil {
		// Fallback: direct edit using snap coordinates
		editMsg := telegram.MessageAt(snap.ChatID, snap.MsgID)
		RetryFreezeEdit(bot, editMsg, "", frozenMarkup)
	}
	logger.Info(fmt.Sprintf("AskUserQuestion responded: msg_id=%d uuid=%s answers=%v", msgID, uuid, answers))
	return nil
}

// DoCancelAsk cancels an AskUserQuestion: ResolveIfUnresolved + ESC + EditOrDefer.
// Uses the snapshot of the resolved action card.
// EditFunc uses PendingMsgStore-provided msgID and chatID parameters.
func DoCancelAsk(
	bot *telegram.Client,
	pendingWait *stores.PendingWaitStore,
	pendingMsgStore *stores.PendingMsgStore,
	snap stores.EntrySnapshot,
) string {
	uuid, msgID := snap.UUID, snap.MsgID
	// Pre-build frozen markup before CAS using snap.Questions
	var frozenMarkup *tg.ReplyInlineMarkup
	if len(snap.Questions) > 0 {
		frozenMarkup = BuildFrozenMarkup(snap.Questions, "❌ Cancelled", snap.MsgText)
		if snap.TmuxTarget != "" {
			if target, err := injector.ParseTarget(snap.TmuxTarget); err == nil {
				injector.SendKeys(target, "Escape")
			}
		} else if target, err := ExtractTmuxTargetFromText(snap.MsgText); err == nil {
			injector.SendKeys(*target, "Escape")
		}
	}
	won, _, _ := pendingWait.ResolveIfUnresolved(uuid, stores.WaitEvent{Type: "cancel"})
	if won && frozenMarkup != nil {
		if pendingMsgStore != nil {
			capturedMarkup := frozenMarkup
			pendingMsgStore.EditOrDefer(uuid, func(eID int, eChatID int64, body string, _ int) {
				editMsg := telegram.MessageAt(eChatID, eID)
				err := RetryFreezeEdit(bot, editMsg, "", capturedMarkup)
				if err != nil {
					logger.Error(fmt.Sprintf("DoCancelAsk: EDIT failed msg_id=%d err=%v", eID, err))
				} else {
					logger.Info(fmt.Sprintf("DoCancelAsk: EDIT completed msg_id=%d", eID))
				}
			})
		} else {
			editMsg := telegram.MessageAt(snap.ChatID, snap.MsgID)
			RetryFreezeEdit(bot, editMsg, "", frozenMarkup)
		}
	}
	logger.Info(fmt.Sprintf("AskUserQuestion cancelled: msg_id=%d uuid=%s", msgID, uuid))
	return uuid
}

// DoChatAsk handles chat mode for AskUserQuestion: ResolveIfUnresolved + EditOrDefer.
// Uses the snapshot of the resolved action card.
// EditFunc uses PendingMsgStore-provided msgID and chatID parameters.
func DoChatAsk(
	bot *telegram.Client,
	pendingWait *stores.PendingWaitStore,
	reactionTracker *stores.ReactionTrackerStore,
	pendingMsgStore *stores.PendingMsgStore,
	snap stores.EntrySnapshot,
) error {
	uuid, msgID := snap.UUID, snap.MsgID
	waitEntry, wok := pendingWait.Get(uuid)
	if !wok {
		cleanupAskState(bot, pendingWait, msgID, uuid, "wait entry missing on chat button")
		return fmt.Errorf("question expired")
	}
	answers := map[string]string{"__chat": "true"}
	ccOutput := BuildAskCCOutput(waitEntry.Payload, answers)
	// Pre-build frozen markup before CAS using snap.Questions
	var frozenMarkup *tg.ReplyInlineMarkup
	if len(snap.Questions) > 0 {
		frozenMarkup = BuildFrozenMarkup(snap.Questions, "💬 Chat mode selected", snap.MsgText)
		reactionTracker.RecordPending(bot, snap.TmuxTarget, snap.ChatID, msgID)
	}
	won, _, _ := pendingWait.ResolveIfUnresolved(uuid, stores.WaitEvent{
		Type:   "answer",
		Output: ccOutput,
	})
	if !won {
		return nil
	}
	if frozenMarkup != nil && pendingMsgStore != nil {
		capturedMarkup := frozenMarkup
		pendingMsgStore.EditOrDefer(uuid, func(eID int, chatID int64, body string, _ int) {
			editMsg := telegram.MessageAt(chatID, eID)
			err := RetryFreezeEdit(bot, editMsg, "", capturedMarkup)
			if err != nil {
				logger.Error(fmt.Sprintf("DoChatAsk: EDIT failed msg_id=%d err=%v", eID, err))
			} else {
				logger.Info(fmt.Sprintf("DoChatAsk: EDIT completed msg_id=%d", eID))
			}
		})
	} else if frozenMarkup != nil {
		// Fallback: direct edit using snap coordinates
		editMsg := telegram.MessageAt(snap.ChatID, snap.MsgID)
		RetryFreezeEdit(bot, editMsg, "", frozenMarkup)
	}
	logger.Info(fmt.Sprintf("AskUserQuestion chat mode: msg_id=%d uuid=%s", msgID, uuid))
	return nil
}

// CheckSessionAlive checks if a tmux session still exists; calls cleanDead if dead.
func CheckSessionAlive(tmuxTarget string, cleanDead func(string)) bool {
	target, err := injector.ParseTarget(tmuxTarget)
	if err != nil {
		return false
	}
	if injector.SessionExists(target) {
		return true
	}
	cleanDead(tmuxTarget)
	return false
}

// cleanupAskState cleans up bot memory state and freezes TG buttons.
// Uses GetSnapshot(uuid) to look up entry data.
func cleanupAskState(
	bot *telegram.Client,
	pendingWait *stores.PendingWaitStore,
	msgID int,
	uuid string,
	reason string,
) {
	snap, ok := pendingWait.GetSnapshot(uuid)
	if !ok {
		logger.Info(fmt.Sprintf("Stale pending cleanup: msg_id=%d uuid=%s reason=%s (entry not found)", msgID, uuid, reason))
		return
	}
	if !snap.Resolved && len(snap.Questions) > 0 {
		editMsg := telegram.MessageAt(snap.ChatID, snap.MsgID)
		RetryFreezeEdit(bot, editMsg, "", BuildFrozenMarkup(snap.Questions, "❌ Cancelled", snap.MsgText))
	}
	logger.Info(fmt.Sprintf("Stale pending cleanup: msg_id=%d uuid=%s reason=%s", msgID, uuid, reason))
}

// ExtractTmuxTargetFromText extracts tmux target from notification text.
func ExtractTmuxTargetFromText(text string) (*injector.TmuxTarget, error) {
	for _, line := range strings.Split(text, "\n") {
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, "📟 ") {
			raw := strings.TrimPrefix(line, "📟 ")
			target, err := injector.ParseTarget(raw)
			if err != nil {
				return nil, err
			}
			return &target, nil
		}
	}
	return nil, fmt.Errorf("no tmux target found")
}
