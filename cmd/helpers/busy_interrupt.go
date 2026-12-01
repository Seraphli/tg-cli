package helpers

import tele "gopkg.in/telebot.v3"

// BusyInterruptKeyboard attaches a busy-only interrupt to the status message's stored owner.
func BusyInterruptKeyboard() *tele.ReplyMarkup {
	kb := &tele.ReplyMarkup{}
	kb.Inline(kb.Row(kb.Data("⏹ Interrupt", "busy_interrupt")))
	return kb
}
