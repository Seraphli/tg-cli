package helpers

import (
	"errors"

	tele "gopkg.in/telebot.v3"
)

var ErrInterruptOwnerExpired = errors.New("interrupt owner expired")

// InterruptOwner ties a status button to the session and route that created it.
type InterruptOwner struct {
	SessionID  string
	StillOwner func() bool
}

// BusyInterruptKeyboard attaches a busy-only interrupt to the status message's stored owner.
func BusyInterruptKeyboard() *tele.ReplyMarkup {
	kb := &tele.ReplyMarkup{}
	kb.Inline(kb.Row(kb.Data("⏹ Interrupt", "busy_interrupt")))
	return kb
}
