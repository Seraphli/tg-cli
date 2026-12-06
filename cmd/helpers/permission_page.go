package helpers

import (
	"errors"
	"fmt"

	"github.com/Seraphli/tg-cli/cmd/stores"
	"github.com/Seraphli/tg-cli/cmd/types"
	tele "gopkg.in/telebot.v3"
)

var ErrPermissionPageExpired = errors.New("permission page expired")

// NavigatePermissionPage edits the approval message on its session's Message FIFO.
// The caller supplies the original coordinates so a replaced cache slot cannot redirect the edit.
func NavigatePermissionPage(bs *types.BotState, msgID int, entry *stores.PageEntry, page int) error {
	return bs.MessageQueue.Dispatch(entry.SessionID, "msg:page-permission", func() error {
		current, ok := bs.Pages.Get(entry.ChatID, msgID)
		if !ok || !current.MatchesPermissionPage(entry.ChatID, entry.TopicID, entry.SessionID) {
			return ErrPermissionPageExpired
		}
		if page < 1 || page > len(current.Chunks) {
			return fmt.Errorf("page %d out of range", page)
		}
		if err := editPermissionPage(bs.Bot, msgID, current, page, current.PermRows); err != nil {
			return err
		}
		bs.Pages.UpdatePermissionPage(entry.ChatID, msgID, current, page, current.PermRows)
		return nil
	})
}

func editPermissionPage(bot *tele.Bot, msgID int, entry *stores.PageEntry, page int, rows []tele.Row) error {
	total := len(entry.Chunks)
	text := entry.Chunks[page-1] + fmt.Sprintf("\n\n📄 %d/%d", page, total)
	markup := BuildPageKeyboardWithExtra(page, total, rows)
	msg := &tele.Message{ID: msgID, Chat: &tele.Chat{ID: entry.ChatID}}
	_, err := RetryFreezeEditAuto(bot, msg, entry.Rich, text, markup)
	return err
}
