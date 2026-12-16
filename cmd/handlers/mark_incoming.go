package handlers

import (
	"time"

	"github.com/Seraphli/tg-cli/cmd/helpers"
)

// markIncoming bumps the FloatMarker for (chatID, topic) on ENTRY only. An incoming message that
// lands below a pre-existing status is a legitimate re-float trigger, so the entry Mark stays.
func markIncoming(m *helpers.FloatMarkerStore, chatID int64, topic int, now func() time.Time, next func() error) error {
	m.Mark(chatID, topic, now())
	return next()
}
