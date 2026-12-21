package handlers

import (
	"strings"

	"github.com/Seraphli/tg-cli/cmd/helpers"
	"github.com/Seraphli/tg-cli/cmd/types"
	"github.com/Seraphli/tg-cli/internal/logger"
	"github.com/Seraphli/tg-cli/internal/telegram"
	"github.com/gotd/td/tg"
)

func agyRewindBoundary(bs *types.BotState, target string) (string, string) {
	id, ok := bs.SessionState.FindByTarget(target)
	if !ok {
		return "", ""
	}
	info := bs.SessionState.FindInfoByID(id)
	if info == nil {
		return "", ""
	}
	turn, _, _ := helpers.ReadAGYTurn(info.TranscriptPath)
	return id, turn.Identity()
}

func finishAGYDraft(bs *types.BotState, notice *tg.Message, key rewindKey, discard bool) {
	bs.RewindMenus.Delete(key)
	text := "✅ Restored prompt sent."
	if discard {
		text = "✅ Restored draft discarded."
	}
	if helpers.ClearKeyboard(bs.Bot, notice, text) != nil {
		logger.Warn("Draft keyboard removal unconfirmed")
	}
}

func handleAGYDraftReply(bs *types.BotState, c *incoming) (bool, error) {
	msg := c.msg
	if c.reply == nil {
		return false, nil
	}
	key := rewindKey{telegram.ChatID(msg.PeerID), c.reply.ID}
	val, ok := bs.RewindMenus.Load(key)
	if !ok {
		return false, nil
	}
	menu := val.(*rewindMenu)
	menu.mu.Lock()
	defer menu.mu.Unlock()
	if menu.Draft == "" || menu.Topic != topicOf(msg) {
		return false, nil
	}
	text := strings.TrimSpace(c.msg.Message)
	if text == "" {
		return true, c.replyText("The edited prompt is empty.")
	}
	if err := helpers.AGYApplyRestoredDraft(menu.Target, menu.Session, menu.Process, menu.Draft, text, false); err != nil {
		return true, c.replyText("❌ " + err.Error())
	}
	finishAGYDraft(bs, c.reply, key, false)
	return true, nil
}
