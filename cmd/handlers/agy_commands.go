package handlers

import (
	"fmt"

	"github.com/Seraphli/tg-cli/cmd/helpers"
	"github.com/Seraphli/tg-cli/cmd/stores"
	"github.com/Seraphli/tg-cli/cmd/types"
)

func injectAGYCompact(bs *types.BotState, c *incoming, tmuxTarget, text string) error {
	msg := c.msg
	receipt := stores.ReactionEntry{ChatID: c.chatID, MsgID: msg.ID}
	receipt.Acknowledge(bs.Bot)
	p := injectParams(bs)
	p.Receipt = &receipt
	if err := helpers.SafeInjectText(p, tmuxTarget, text); err != nil {
		return c.replyText(fmt.Sprintf("❌ Injection failed: %v", err))
	}
	return nil
}
