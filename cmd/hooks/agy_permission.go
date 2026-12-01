package hooks

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/Seraphli/tg-cli/cmd/helpers"
	"github.com/Seraphli/tg-cli/cmd/stores"
	"github.com/Seraphli/tg-cli/cmd/types"
	"github.com/Seraphli/tg-cli/internal/injector"
	"github.com/Seraphli/tg-cli/internal/logger"
	tele "gopkg.in/telebot.v3"
)

func agyPermissionObject(input json.RawMessage) string {
	var args struct {
		Path    string `json:"file_path"`
		Command string `json:"command"`
	}
	_ = json.Unmarshal(input, &args)
	if args.Path != "" {
		return args.Path
	}
	return args.Command
}

func agyDialogMatches(target injector.TmuxTarget, view helpers.AGYView, session, object string) bool {
	if view.State != helpers.AGYPermission || object == "" {
		return false
	}
	_, actualID := helpers.AGYTitleState(helpers.GetPaneTitle(injector.FormatTarget(target)))
	normal := func(s string) string { return strings.Join(strings.Fields(s), "") }
	return actualID == session && strings.Contains(normal(view.ToolAction), normal(object))
}

func watchAGYPermission(bs *types.BotState, p *helpers.HookPayload, chat *tele.Chat, topic int) {
	obj := agyPermissionObject(p.ToolInput)
	if chat == nil || p.ToolUseID == "" || obj == "" {
		return
	}
	target, err := injector.ParseTarget(p.TmuxTarget)
	if err != nil {
		return
	}
	go func() {
		deadline := time.Now().Add(4 * time.Second)
		for time.Now().Before(deadline) {
			view, _ := helpers.ReadAGYView(target)
			if agyDialogMatches(target, view, p.SessionID, obj) {
				if _, pending := bs.PendingWait.FindByTmuxTarget(p.TmuxTarget); pending {
					return
				}
				var nonce [12]byte
				if _, err := rand.Read(nonce[:]); err != nil {
					return
				}
				id := hex.EncodeToString(nonce[:])
				payload, _ := json.Marshal(p)
				bs.PendingWait.Register(&stores.PendingWaitEntry{
					UUID: id, SessionID: p.SessionID, TmuxTarget: p.TmuxTarget, ToolName: p.ToolName,
					ToolUseID: p.ToolUseID, ToolInputCanonical: helpers.CanonicalToolInput(p.ToolInput),
					Payload: payload, ChatID: chat.ID, TopicID: topic,
				})
				bs.MessageQueue.DispatchAsync(p.SessionID, "msg:agy-permission", func() error {
					snap, ok := bs.PendingWait.GetSnapshot(id)
					if !ok || snap.Resolved {
						return nil
					}
					kb := &tele.ReplyMarkup{}
					kb.Inline(kb.Row(kb.Data("Allow", "agy_perm", id, "allow"), kb.Data("Deny", "agy_perm", id, "deny")))
					body := fmt.Sprintf("🔐 Antigravity approval\n📟 %s\n%s", p.TmuxTarget, view.ToolAction)
					sent, err := helpers.RetrySend(bs.Bot, chat, body, &tele.SendOptions{ThreadID: topic, ReplyMarkup: kb})
					if err != nil {
						return err
					}
					bs.PendingWait.BackfillMsgID(id, sent.ID, chat.ID, topic, body)
					bs.PendingMsgStore.SetAndDrain(id, sent.ID, chat.ID, body, topic)
					logger.Info(fmt.Sprintf("Antigravity approval sent: chat=%d topic=%d msg_id=%d tool_use_id=%s", chat.ID, topic, sent.ID, p.ToolUseID))
					return nil
				})
				waitForAGYDialogClose(bs, id, target, p.SessionID, obj)
				return
			}
			time.Sleep(100 * time.Millisecond)
		}
	}()
}

func waitForAGYDialogClose(bs *types.BotState, id string, target injector.TmuxTarget, session, obj string) {
	ticker := time.NewTicker(400 * time.Millisecond)
	defer ticker.Stop()
	for range ticker.C {
		snap, ok := bs.PendingWait.GetSnapshot(id)
		if !ok || snap.Resolved {
			return
		}
		view, _ := helpers.ReadAGYView(target)
		if !agyDialogMatches(target, view, session, obj) {
			freezeAGYApproval(bs, snap, "Approval closed")
			return
		}
	}
}

func finishAGYPermission(bs *types.BotState, session, toolID string) {
	for _, snap := range bs.PendingWait.FindBySessionSnapshots(session) {
		if toolID == "" || snap.ToolUseID == toolID {
			freezeAGYApproval(bs, snap, "Approval closed")
		}
	}
}

func DecideAGYPermission(bs *types.BotState, snap stores.EntrySnapshot, decision string) error {
	target, err := injector.ParseTarget(snap.TmuxTarget)
	if err != nil {
		return err
	}
	return injector.WithInjectLock(target, func() error {
		current, ok := bs.PendingWait.GetSnapshot(snap.UUID)
		if !ok || current.Resolved || current.ToolUseID != snap.ToolUseID {
			return fmt.Errorf("Antigravity approval has expired")
		}
		var payload helpers.HookPayload
		if err := json.Unmarshal(snap.Payload, &payload); err != nil {
			return err
		}
		object := agyPermissionObject(payload.ToolInput)
		view, err := helpers.ReadAGYView(target)
		if err != nil || !agyDialogMatches(target, view, snap.SessionID, object) {
			freezeAGYApproval(bs, snap, "Approval closed")
			return fmt.Errorf("Antigravity approval has expired")
		}
		if decision == "cancel" {
			if err := injector.SendKeys(target, "Escape"); err != nil {
				return err
			}
			freezeAGYApproval(bs, snap, "Cancelled")
			return nil
		}
		selection, key, label := "1. Yes", "Up", "Allowed"
		if decision == "deny" {
			selection, key, label = "2. No", "Down", "Denied"
		} else if decision != "allow" {
			return fmt.Errorf("invalid Antigravity approval decision")
		}
		if !strings.HasPrefix(view.Selection, selection) {
			if err := injector.SendKeys(target, key); err != nil {
				return err
			}
			for attempt := 0; attempt < 5; attempt++ {
				time.Sleep(60 * time.Millisecond)
				view, err = helpers.ReadAGYView(target)
				if err != nil || !agyDialogMatches(target, view, snap.SessionID, object) {
					return fmt.Errorf("Antigravity approval has expired")
				}
				if strings.HasPrefix(view.Selection, selection) {
					break
				}
			}
		}
		if !strings.HasPrefix(view.Selection, selection) {
			return fmt.Errorf("Antigravity approval option did not change")
		}
		if err := injector.SendKeys(target, "Enter"); err != nil {
			return err
		}
		freezeAGYApproval(bs, snap, label)
		logger.Info(fmt.Sprintf("Antigravity approval decided: session=%s tool_use_id=%s decision=%s", snap.SessionID, snap.ToolUseID, decision))
		return nil
	})
}

func freezeAGYApproval(bs *types.BotState, snap stores.EntrySnapshot, label string) {
	won, _, _ := bs.PendingWait.ResolveIfUnresolved(snap.UUID, stores.WaitEvent{Type: "cancel"})
	if !won {
		return
	}
	bs.PendingMsgStore.EditOrDefer(snap.UUID, func(id int, chatID int64, body string, _ int) {
		bs.MessageQueue.DispatchAsync(snap.SessionID, "msg:agy-approval-close", func() error {
			msg := &tele.Message{ID: id, Chat: &tele.Chat{ID: chatID}}
			empty := &tele.ReplyMarkup{InlineKeyboard: [][]tele.InlineButton{}}
			_, err := helpers.RetryEdit(bs.Bot, msg, body+"\n"+label, empty)
			return err
		})
	})
}

func InterruptAGY(bs *types.BotState, target injector.TmuxTarget) (bool, error) {
	if snap, ok := bs.PendingWait.FindByTmuxTarget(injector.FormatTarget(target)); ok {
		err := DecideAGYPermission(bs, *snap, "cancel")
		return err == nil, err
	}
	sent := false
	err := injector.WithInjectLock(target, func() error {
		view, err := helpers.ReadAGYView(target)
		if err != nil || (view.State != helpers.AGYWorking && view.State != helpers.AGYPermission) {
			return err
		}
		sent = true
		return injector.SendKeys(target, "Escape")
	})
	return sent, err
}
