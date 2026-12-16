package handlers

import (
	"github.com/Seraphli/tg-cli/internal/telegram"

	"github.com/gotd/td/tg"
)

// The first details block ends the notification header. Its pane reference
// is used for routing, but only the body is quoted in a user's reply.
func richHeaderBody(blocks []tg.PageBlockClass) (header, body string) {
	for i, b := range blocks {
		if _, ok := b.(*tg.PageBlockDetails); ok {
			return telegram.RichBlocksText(blocks[:i+1]), telegram.RichBlocksText(blocks[i+1:])
		}
	}
	return "", telegram.RichBlocksText(blocks)
}

func replyText(m *tg.Message) (string, string) {
	if len(m.RichMessage.Blocks) > 0 {
		return richHeaderBody(m.RichMessage.Blocks)
	}
	return "", m.Message
}
