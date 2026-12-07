package handlers

import (
	"errors"
	"fmt"
	"strconv"

	"github.com/Seraphli/tg-cli/cmd/helpers"
	"github.com/Seraphli/tg-cli/cmd/types"
	"github.com/Seraphli/tg-cli/internal/injector"
	"github.com/Seraphli/tg-cli/internal/pairing"
	tele "gopkg.in/telebot.v3"
)

func registerBusyInterruptCallback(bs *types.BotState) {
	bs.Bot.Handle(&tele.InlineButton{Unique: "busy_interrupt"}, func(c tele.Context) error {
		return handleBusyInterrupt(bs, c)
	})
}

func handleBusyInterrupt(bs *types.BotState, c tele.Context) error {
	const expired = "This Working message has expired."
	if c.Callback() == nil {
		return nil
	}
	respond := func(text string) error { return c.Respond(&tele.CallbackResponse{Text: text}) }
	msg := c.Message()
	if msg == nil || msg.Chat == nil || c.Sender() == nil || msg.ID <= 0 {
		return respond(expired)
	}
	if !pairing.IsAllowed(strconv.FormatInt(c.Sender().ID, 10)) && !pairing.IsAllowed(strconv.FormatInt(msg.Chat.ID, 10)) {
		return respond("❌ Not paired.")
	}
	key := fmt.Sprintf("%d:%d", msg.Chat.ID, msg.ThreadID)
	if !bs.BusyStatus.TryBeginAction(key) {
		return respond("Status is updating. Try again.")
	}
	defer bs.BusyStatus.EndAction(key)
	entry, ok := bs.BusyStatus.Get(msg.Chat.ID, msg.ThreadID)
	if !ok || entry.MsgID != msg.ID || entry.SessionID == "" {
		return respond(expired)
	}
	owner := bs.SessionState.FindInfoByID(entry.SessionID)
	if owner == nil {
		return respond(expired)
	}
	sessionID, tmuxTarget := entry.SessionID, owner.TmuxTarget
	stillOwner := func() bool {
		return ownsBusyInterrupt(bs, sessionID, tmuxTarget, msg.Chat.ID, msg.ThreadID)
	}
	if !stillOwner() {
		return respond(expired)
	}
	target, err := injector.ParseTarget(tmuxTarget)
	if err != nil {
		return respond(fmt.Sprintf("❌ Escape failed: %v", err))
	}
	sent, err := interruptSession(bs, target, helpers.InterruptOwner{SessionID: sessionID, StillOwner: stillOwner})
	if errors.Is(err, helpers.ErrInterruptOwnerExpired) {
		return respond(expired)
	}
	if err != nil {
		return respond(fmt.Sprintf("❌ Escape failed: %v", err))
	}
	// Consume before responding: another click cannot send a second Escape while the native pane
	// is still cancelling. The busy loop deletes this message through its existing retry path.
	entry.SessionID = ""
	bs.BusyStatus.Update(entry)
	if !sent {
		return respond("💤 Agent is idle, nothing sent.")
	}
	return respond("⏹ Escape sent")
}

func ownsBusyInterrupt(bs *types.BotState, sessionID, target string, chatID int64, topicID int) bool {
	sessions := bs.SessionState.All()
	owner, ok := sessions[sessionID]
	if !ok || owner.TmuxTarget != target {
		return false
	}
	chat, _, topic := helpers.ResolveChat(bs.SessionState, target)
	if chat == nil || chat.ID != chatID || topic != topicID {
		return false
	}
	for id, session := range sessions {
		if id == sessionID {
			continue
		}
		chat, _, topic := helpers.ResolveChat(bs.SessionState, session.TmuxTarget)
		if chat != nil && chat.ID == chatID && topic == topicID {
			return false
		}
	}
	return true
}
