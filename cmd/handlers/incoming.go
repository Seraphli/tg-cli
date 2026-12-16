package handlers

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/Seraphli/tg-cli/cmd/helpers"
	"github.com/Seraphli/tg-cli/cmd/types"
	"github.com/Seraphli/tg-cli/internal/config"
	"github.com/Seraphli/tg-cli/internal/logger"
	"github.com/Seraphli/tg-cli/internal/telegram"
	"github.com/gotd/td/tg"
)

type incoming struct {
	bot              *telegram.Client
	msg, reply       *tg.Message
	senderID, chatID int64
	title            string
	topicID          int
	payload, data    string
	audioRoute       string
	query            *tg.UpdateBotCallbackQuery
	answered         bool
}

type handlerTable map[string]func(*incoming) error

func (h handlerTable) add(key string, fn func(*incoming) error) { h[key] = fn }

func (c *incoming) answer(text string, alert bool) error {
	if c.answered {
		return nil
	}
	c.answered = true
	ok, err := c.bot.MessagesSetBotCallbackAnswer(c.bot.Context, &tg.MessagesSetBotCallbackAnswerRequest{QueryID: c.query.QueryID, Message: text, Alert: alert})
	if err != nil || !ok {
		logger.Warn(fmt.Sprintf("Telegram callback answer failed query=%d", c.query.QueryID))
	}
	// An expired query must never replay a completed action.
	return nil
}

func hasCallback(msg *tg.Message, data []byte) bool {
	if kb, ok := msg.ReplyMarkup.(*tg.ReplyInlineMarkup); ok {
		for _, row := range kb.Rows {
			for _, b := range row.Buttons {
				if cb, ok := b.Type.(*tg.InlineButtonTypeCallback); ok && bytes.Equal(cb.Data, data) {
					return true
				}
			}
		}
	}
	return false
}

// DispatchCallback consumes an exact source message. Read failures never
// select a newer card with a different message ID.
func (h handlerTable) DispatchCallback(ctx context.Context, b *telegram.Client, q *tg.UpdateBotCallbackQuery, source *tg.Message) error {
	key, data, _ := strings.Cut(string(q.Data), "|")
	c := &incoming{bot: b, chatID: telegram.ChatID(q.Peer), senderID: q.UserID, msg: source, query: q, data: data}
	fn := h[strings.TrimPrefix(key, "\f")]
	if fn == nil || !strings.HasPrefix(key, "\f") || source == nil || source.PeerID == nil || c.chatID == 0 || source.ID != q.MsgID || telegram.ChatID(source.PeerID) != c.chatID || !hasCallback(source, q.Data) {
		return c.answer("Expired", false)
	}
	c.topicID = topicOf(source)
	if key == "\fvretry" {
		var err error
		c.reply, err = readReply(ctx, b, source)
		if err != nil && !errors.Is(err, telegram.ErrMessageMissing) {
			return err
		}
	}
	err := fn(c)
	if !c.answered {
		c.answer("", false)
	}
	return accepted(err)
}

func accepted(err error) error {
	var pending *telegram.PendingError
	if errors.As(err, &pending) {
		return nil
	}
	return err
}

func readReply(ctx context.Context, b *telegram.Client, m *tg.Message) (*tg.Message, error) {
	r, ok := m.ReplyTo.(*tg.MessageReplyHeader)
	if !ok || r.ReplyToMsgID <= 0 || isTopicRootReply(m) {
		return nil, nil
	}
	id := telegram.ChatID(m.PeerID)
	if r.ReplyToPeerID != nil && telegram.ChatID(r.ReplyToPeerID) != id {
		return nil, telegram.ErrMessageMissing
	}
	return b.ReadMessage(ctx, id, r.ReplyToMsgID, 0)
}

func serviceMessage(bot *telegram.Client, m *tg.MessageService) error {
	chatID := telegram.ChatID(m.PeerID)
	from, to := chatID, chatID
	switch a := m.Action.(type) {
	case *tg.MessageActionChatEditTitle:
		return config.SetChatTitle(chatID, a.Title)
	case *tg.MessageActionChatMigrateTo:
		to = telegram.ChatID(&tg.PeerChannel{ChannelID: a.ChannelID})
	case *tg.MessageActionChannelMigrateFrom:
		from = telegram.ChatID(&tg.PeerChat{ChatID: a.ChatID})
	default:
		return nil
	}
	if from == to || from == 0 || to == 0 {
		return nil
	}
	changed, err := config.MigrateChat(from, to)
	if err != nil || !changed {
		return err
	}
	bot.TrackRoute(to)
	_, err = helpers.RetrySend(bot, to, fmt.Sprintf("✅ Chat migrated: %d → %d\nAll route bindings updated.", from, to))
	return accepted(err)
}

func messageKind(m *tg.Message) string {
	switch media := m.Media.(type) {
	case *tg.MessageMediaPhoto:
		return "photo"
	case *tg.MessageMediaDocument:
		if doc, ok := media.Document.(*tg.Document); ok {
			for _, attr := range doc.Attributes {
				if audio, ok := attr.(*tg.DocumentAttributeAudio); ok {
					if audio.Voice {
						return "voice"
					}
					return "audio"
				}
			}
			return "document"
		}
		return ""
	case nil, *tg.MessageMediaEmpty, *tg.MessageMediaWebPage:
		if m.Message != "" {
			return "text"
		}
	}
	return ""
}

func (h handlerTable) dispatchMessage(ctx context.Context, bs *types.BotState, e tg.Entities, message tg.MessageClass) error {
	b := bs.Bot
	if service, ok := message.(*tg.MessageService); ok {
		return serviceMessage(b, service)
	}
	m, ok := message.(*tg.Message)
	if !ok || m.Out || m.Post {
		return nil
	}
	c := &incoming{bot: b, msg: m, chatID: telegram.ChatID(m.PeerID), senderID: telegram.ChatID(m.FromID), topicID: topicOf(m)}
	if c.senderID == 0 && c.chatID > 0 {
		c.senderID = c.chatID
	}
	if c.senderID == b.BotID || c.chatID == 0 {
		return nil
	}
	switch p := m.PeerID.(type) {
	case *tg.PeerChannel:
		if ch := e.Channels[p.ChannelID]; ch != nil {
			if ch.Broadcast {
				return nil
			}
			c.title = ch.Title
		}
	case *tg.PeerChat:
		if ch := e.Chats[p.ChatID]; ch != nil {
			c.title = ch.Title
		}
	}
	key := messageKind(m)
	if key == "text" && strings.HasPrefix(m.Message, "/") {
		token := m.Message
		if i := strings.IndexAny(token, " \t\r\n"); i >= 0 {
			c.payload = strings.TrimSpace(token[i:])
			token = token[:i]
		}
		name, username, addressed := strings.Cut(token, "@")
		if addressed && !strings.EqualFold(username, b.Username) {
			return nil
		}
		if len(name) > 1 && bs.CommandStats != nil {
			bs.CommandStats.Record(name[1:])
		}
		if h[name] != nil {
			key = name
		}
	}
	fn := h[key]
	if fn == nil {
		return nil
	}
	var err error
	c.reply, err = readReply(ctx, b, m)
	if err != nil {
		if !errors.Is(err, telegram.ErrMessageMissing) {
			return err
		}
		_, err = helpers.RetrySend(b, c.chatID, "❌ Original message unavailable.", helpers.SendOpts{TopicID: c.topicID, ReplyID: m.ID})
		return accepted(err)
	}
	run := func() error { return accepted(fn(c)) }
	if helpers.FloatMarker != nil {
		return markIncoming(helpers.FloatMarker, c.chatID, c.topicID, time.Now, run)
	}
	return run()
}

func (c *incoming) replyText(text string, markup ...*tg.ReplyInlineMarkup) error {
	o := helpers.SendOpts{TopicID: c.topicID, ReplyID: c.msg.ID}
	if len(markup) > 0 {
		o.Markup = markup[0]
	}
	_, err := helpers.RetrySend(c.bot, c.chatID, text, o)
	return err
}
