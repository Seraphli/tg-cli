package helpers

import (
	"encoding/json"
	"fmt"
	"strings"

	"github.com/Seraphli/tg-cli/cmd/stores"
	"github.com/Seraphli/tg-cli/cmd/types"
	"github.com/Seraphli/tg-cli/internal/logger"
	tele "gopkg.in/telebot.v3"
)

// CanonicalToolInput returns a stable sorted-key JSON string for correlation.
// Unmarshals to map[string]any (encoding/json sorts map keys on marshal) then re-marshals.
// Non-object inputs (arrays, scalars) are returned as compact raw JSON.
func CanonicalToolInput(raw json.RawMessage) string {
	if len(raw) == 0 {
		return ""
	}
	var obj map[string]any
	if err := json.Unmarshal(raw, &obj); err == nil {
		b, _ := json.Marshal(obj)
		return string(b)
	}
	// Non-object: return compacted raw
	b, err := json.Marshal(json.RawMessage(raw))
	if err != nil {
		return string(raw)
	}
	return string(b)
}

// FormatAnswers joins answer values into a short single-line string for display.
func FormatAnswers(answers map[string]string) string {
	var parts []string
	for _, v := range answers {
		parts = append(parts, v)
	}
	return strings.Join(parts, " / ")
}

// FreezeWaitEntryOnDesktop edits the stored TG message for a pending entry using the bot.
// Takes an EntrySnapshot to avoid data races. B.8: the STATE (BuildFrozenMarkup + ResolveIfUnresolved)
// stays on the Hook FIFO; the EditOrDefer callback ONLY captures the coords and enqueues a msg:freeze-edit
// op onto the Message FIFO that performs the actual freeze edit I/O (INV2) — for BOTH the immediate
// (coords already known) AND the deferred (SetAndDrain) paths. The freeze SEMANTICS are unchanged: still
// exactly-once (ResolveIfUnresolved CAS) and still both PendingMsgStore paths.
func FreezeWaitEntryOnDesktop(bs *types.BotState, snap stores.EntrySnapshot, label string) {
	bot, messageQueue, pendingWait, pendingMsgStore := bs.Bot, bs.MessageQueue, bs.PendingWait, bs.PendingMsgStore
	if snap.ToolName != "AskUserQuestion" {
		if snap.Backend == "agy" {
			return
		}
		if won, _, _ := pendingWait.ResolveIfUnresolved(snap.UUID, stores.WaitEvent{Type: "cancel"}); won {
			FreezePermissionEdit(bs, snap, label, true)
		}
		return
	}
	frozenMarkup := BuildFrozenMarkup(snap.Questions, label)
	if frozenMarkup == nil {
		return
	}
	won, _, _ := pendingWait.ResolveIfUnresolved(snap.UUID, stores.WaitEvent{Type: "cancel"})
	if !won {
		return
	}
	capturedLabel := label
	capturedMarkup := frozenMarkup
	capturedRich := snap.Rich
	capturedSession := snap.SessionID
	pendingMsgStore.EditOrDefer(snap.UUID, func(msgID int, chatID int64, editMsgText string, topicID int) {
		// I/O-only callback: capture the resolved coords and enqueue msg:freeze-edit onto the Message FIFO
		// (INV2). Fire-and-forget — no returned msg_id is reused, so DispatchAsync in Hook-FIFO order.
		editMsgTextCaptured := editMsgText
		messageQueue.DispatchAsync(capturedSession, "msg:freeze-edit", func() error {
			editMsg := &tele.Message{ID: msgID, Chat: &tele.Chat{ID: chatID}}
			_, err := RetryFreezeEditAuto(bot, editMsg, capturedRich, editMsgTextCaptured, capturedMarkup)
			if err != nil {
				logger.Error(fmt.Sprintf("FreezeWaitEntry: EDIT failed msg_id=%d label=%s err=%v", msgID, capturedLabel, err))
			} else {
				logger.Info(fmt.Sprintf("FreezeWaitEntry: EDIT completed msg_id=%d label=%s", msgID, capturedLabel))
			}
			return nil
		})
	})
}

// FreezePermissionEdit publishes the result of a successful permission CAS.
// Approval pages use the Message FIFO. Desktop and AGY callers also queue single-page edits.
// An edit deferred during send reads the format after the sender publishes it.
func FreezePermissionEdit(bs *types.BotState, snap stores.EntrySnapshot, label string, queueSinglePage bool) {
	if bs.PendingMsgStore == nil {
		return
	}
	suggestionLabel, _ := ParseSuggestionLabel(snap.PermSuggestions)
	bs.PendingMsgStore.EditOrDefer(snap.UUID, func(msgID int, chatID int64, body string, topicID int) {
		rich := snap.Rich
		if current, ok := bs.PendingWait.GetSnapshot(snap.UUID); ok {
			rich = current.Rich
		}
		permissionPage := func() (*stores.PageEntry, bool) {
			if bs.Pages == nil {
				return nil, false
			}
			entry, ok := bs.Pages.Get(chatID, msgID)
			return entry, ok && entry.MatchesPermissionPage(chatID, topicID, snap.SessionID)
		}
		_, paginated := permissionPage()
		edit := func() error {
			var err error
			if paginated {
				entry, ok := permissionPage()
				if !ok {
					return ErrPermissionPageExpired
				}
				rows := frozenPermRows(label, suggestionLabel)
				if !bs.Pages.UpdatePermissionPage(chatID, msgID, entry, entry.CurrentPage, rows) {
					return ErrPermissionPageExpired
				}
				err = editPermissionPage(bs.Bot, msgID, entry, entry.CurrentPage, rows)
			} else {
				msg := &tele.Message{ID: msgID, Chat: &tele.Chat{ID: chatID}}
				_, err = RetryFreezeEditAuto(bs.Bot, msg, rich, body, BuildFrozenPermMarkup(label, suggestionLabel))
			}
			if err != nil {
				logger.Error(fmt.Sprintf("FreezeWaitEntry: EDIT failed msg_id=%d label=%s err=%v", msgID, label, err))
			} else {
				logger.Info(fmt.Sprintf("FreezeWaitEntry: EDIT completed msg_id=%d label=%s", msgID, label))
			}
			return err
		}
		if paginated || queueSinglePage {
			bs.MessageQueue.DispatchAsync(snap.SessionID, "msg:freeze-permission", edit)
		} else {
			_ = edit()
		}
	})
}
