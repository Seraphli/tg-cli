package helpers

import (
	"errors"

	"github.com/gotd/td/tg"
)

var ErrInterruptOwnerExpired = errors.New("interrupt owner expired")

// InterruptOwner ties a status button to the session and route that created it.
type InterruptOwner struct {
	SessionID  string
	StillOwner func() bool
}

// BusyInterruptKeyboard attaches a busy-only interrupt to the status message's stored owner.
func BusyInterruptKeyboard() *tg.ReplyInlineMarkup {
	return Keyboard(Row(Button("⏹ Interrupt", "busy_interrupt")))
}
