package handlers

import (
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
	if c.Callback() == nil {
		return nil
	}
	respond := func(text string) error { return c.Respond(&tele.CallbackResponse{Text: text}) }
	msg := c.Message()
	if msg == nil || msg.Chat == nil || c.Sender() == nil || msg.ID <= 0 {
		return respond("This Working message has expired.")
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
		return respond("This Working message has expired.")
	}
	sessions := bs.SessionState.All()
	owner, ok := sessions[entry.SessionID]
	if !ok {
		return respond("This Working message has expired.")
	}
	chat, _, topic := helpers.ResolveChat(bs.SessionState, owner.TmuxTarget)
	if chat == nil || chat.ID != msg.Chat.ID || topic != msg.ThreadID {
		return respond("This Working message has expired.")
	}
	for sid, info := range sessions {
		if sid == entry.SessionID {
			continue
		}
		chat, _, topic := helpers.ResolveChat(bs.SessionState, info.TmuxTarget)
		if chat != nil && chat.ID == msg.Chat.ID && topic == msg.ThreadID {
			return respond("This Working message has expired.")
		}
	}
	target, err := injector.ParseTarget(owner.TmuxTarget)
	if err != nil {
		return respond(fmt.Sprintf("❌ Escape failed: %v", err))
	}
	sent, err := interruptSession(bs, target)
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
