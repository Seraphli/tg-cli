package handlers

import (
	"errors"
	"fmt"
	"strconv"

	"github.com/Seraphli/tg-cli/cmd/helpers"
	"github.com/Seraphli/tg-cli/cmd/types"
	"github.com/Seraphli/tg-cli/internal/injector"
	"github.com/Seraphli/tg-cli/internal/pairing"
	"github.com/Seraphli/tg-cli/internal/telegram"
)

func registerBusyInterruptCallback(bs *types.BotState, h handlerTable) {
	h.add("busy_interrupt", func(c *incoming) error {
		return handleBusyInterrupt(bs, c)
	})
}

func handleBusyInterrupt(bs *types.BotState, c *incoming) error {
	const expired = "This Working message has expired."
	if c.query == nil {
		return nil
	}
	respond := func(text string) error { return c.answer(text, false) }
	msg := c.msg
	if msg == nil || c.chatID == 0 || c.senderID == 0 || c.query.MsgID != msg.ID || telegram.ChatID(msg.PeerID) != c.chatID || topicOf(msg) != c.topicID || msg.ID <= 0 {
		return respond(expired)
	}
	if !pairing.IsAllowed(strconv.FormatInt(c.senderID, 10)) && !pairing.IsAllowed(strconv.FormatInt(c.chatID, 10)) {
		return respond("❌ Not paired.")
	}
	key := fmt.Sprintf("%d:%d", c.chatID, c.topicID)
	if !bs.BusyStatus.TryBeginAction(key) {
		return respond("Status is updating. Try again.")
	}
	defer bs.BusyStatus.EndAction(key)
	entry, ok := bs.BusyStatus.Get(c.chatID, c.topicID)
	if !ok || entry.MsgID != msg.ID || entry.SessionID == "" {
		return respond(expired)
	}
	owner := bs.SessionState.FindInfoByID(entry.SessionID)
	if owner == nil {
		return respond(expired)
	}
	sessionID, tmuxTarget := entry.SessionID, owner.TmuxTarget
	stillOwner := func() bool {
		return helpers.OwnsExclusiveSessionRoute(bs.SessionState, sessionID, tmuxTarget, c.chatID, c.topicID)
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
	if err := bs.BusyStatus.Update(entry); err != nil {
		return err
	}
	if !sent {
		return respond("💤 Agent is idle, nothing sent.")
	}
	return respond("⏹ Escape sent")
}
