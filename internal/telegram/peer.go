package telegram

import (
	"context"
	"errors"

	"github.com/gotd/td/constant"
	"github.com/gotd/td/tg"
	"github.com/gotd/td/tgerr"
)

func ChatID(peer tg.PeerClass) int64 {
	var id constant.TDLibPeerID
	switch p := peer.(type) {
	case *tg.PeerChannel:
		id.Channel(p.ChannelID)
	case *tg.PeerChat:
		id.Chat(p.ChatID)
	case *tg.PeerUser:
		id.User(p.UserID)
	}
	return int64(id)
}

func (c *Client) ResolvePeer(ctx context.Context, chatID int64) (tg.InputPeerClass, error) {
	return c.resolvePeer(ctx, chatID, false)
}

var errInvalidPeer = errors.New("invalid or unavailable Telegram peer")

func (c *Client) resolvePeer(ctx context.Context, chatID int64, refresh bool) (tg.InputPeerClass, error) {
	id := constant.TDLibPeerID(chatID)
	n := id.ToPlain()
	switch {
	case id.IsChat():
		return &tg.InputPeerChat{ChatID: n}, nil
	case id.IsUser():
		hash, _, err := c.Storage.GetUserAccessHash(ctx, c.BotID, n)
		if err != nil {
			return nil, err
		}
		if hash == 0 || refresh {
			users, err := c.UsersGetUsers(ctx, []tg.InputUserClass{&tg.InputUser{UserID: n}})
			if err != nil {
				return nil, err
			}
			if len(users) != 1 {
				return nil, errInvalidPeer
			}
			u, ok := users[0].(*tg.User)
			if !ok || u == nil || u.Min || u.Deleted || u.ID != n || u.AccessHash == 0 {
				return nil, errInvalidPeer
			}
			hash = u.AccessHash
			if err := c.Storage.SetUserAccessHash(ctx, c.BotID, n, hash); err != nil {
				return nil, err
			}
		}
		return &tg.InputPeerUser{UserID: n, AccessHash: hash}, nil
	case id.IsChannel():
		hash, _, err := c.Storage.GetChannelAccessHash(ctx, c.BotID, n)
		if err != nil {
			return nil, err
		}
		if hash == 0 || refresh {
			ch, err := c.fetchChannel(ctx, n, 0)
			if err != nil {
				return nil, err
			}
			hash = ch.AccessHash
		}
		return &tg.InputPeerChannel{ChannelID: n, AccessHash: hash}, nil
	}
	return nil, errInvalidPeer
}

func (c *Client) fetchChannel(ctx context.Context, id, hash int64) (*tg.Channel, error) {
	result, err := c.ChannelsGetChannels(ctx, []tg.InputChannelClass{&tg.InputChannel{ChannelID: id, AccessHash: hash}})
	if err != nil {
		return nil, err
	}
	if len(result.GetChats()) != 1 {
		return nil, errInvalidPeer
	}
	ch, ok := result.GetChats()[0].(*tg.Channel)
	if !ok || ch == nil || ch.Min || ch.ID != id || ch.AccessHash == 0 {
		return nil, errInvalidPeer
	}
	return ch, c.Storage.SetChannelAccessHash(ctx, c.BotID, id, ch.AccessHash)
}

func (c *Client) ChatInfo(ctx context.Context, chatID int64) (title string, forum bool, err error) {
	id := constant.TDLibPeerID(chatID)
	if id.IsChannel() {
		n := id.ToPlain()
		hash, _, err := c.Storage.GetChannelAccessHash(ctx, c.BotID, n)
		if err != nil {
			return "", false, err
		}
		ch, err := c.fetchChannel(ctx, n, hash)
		if hash != 0 && tgerr.Is(err, "CHANNEL_INVALID", "PEER_ID_INVALID") {
			ch, err = c.fetchChannel(ctx, n, 0)
		}
		if err != nil {
			return "", false, err
		}
		return ch.Title, ch.Forum, nil
	}
	if id.IsChat() {
		chats, err := c.MessagesGetChats(ctx, []int64{id.ToPlain()})
		if err != nil {
			return "", false, err
		}
		for _, item := range chats.GetChats() {
			if ch, ok := item.(*tg.Chat); ok && ch != nil && ch.ID == id.ToPlain() {
				return ch.Title, false, nil
			}
		}
		return "", false, errInvalidPeer
	}
	_, err = c.ResolvePeer(ctx, chatID)
	return "", false, err
}

// WithPeer retries only an explicit rejection of the target. A write must
// allocate its random ID outside fn and keep it unchanged on the retry.
func (c *Client) WithPeer(ctx context.Context, chatID int64, fn func(tg.InputPeerClass) error) error {
	peer, err := c.ResolvePeer(ctx, chatID)
	if err != nil {
		return err
	}
	err = fn(peer)
	id := constant.TDLibPeerID(chatID)
	if (id.IsChannel() && tgerr.Is(err, "CHANNEL_INVALID", "PEER_ID_INVALID")) || (id.IsUser() && tgerr.Is(err, "USER_ID_INVALID", "PEER_ID_INVALID")) {
		peer, err = c.resolvePeer(ctx, chatID, true)
		if err == nil {
			return fn(peer)
		}
	}
	return err
}

func inputChannel(peer tg.InputPeerClass) *tg.InputChannel {
	p := peer.(*tg.InputPeerChannel)
	return &tg.InputChannel{ChannelID: p.ChannelID, AccessHash: p.AccessHash}
}

var ErrMessageMissing = errors.New("Telegram message unavailable")

// ReadMessage accepts only a result at the requested coordinates.
func (c *Client) ReadMessage(ctx context.Context, chatID int64, id int, queryID int64) (*tg.Message, error) {
	if constant.TDLibPeerID(chatID).ToPlain() == 0 || id <= 0 {
		return nil, ErrMessageMissing
	}
	result, err := c.readExact(ctx, chatID, id, queryID)
	if tgerr.Is(err, "MESSAGE_ID_INVALID", "MSG_ID_INVALID", "QUERY_ID_INVALID", "CHANNEL_PRIVATE") {
		return nil, ErrMessageMissing
	}
	if err != nil {
		return nil, err
	}
	if messages, ok := result.AsModified(); ok {
		for _, item := range messages.GetMessages() {
			if msg, ok := item.(*tg.Message); ok && msg.ID == id && ChatID(msg.PeerID) == chatID {
				return msg, nil
			}
		}
	}
	return nil, ErrMessageMissing
}

func (c *Client) MessageAbsent(ctx context.Context, chatID int64, id int) bool {
	result, err := c.readExact(ctx, chatID, id, 0)
	if err != nil || result == nil {
		return false
	}
	messages, ok := result.AsModified()
	if !ok || len(messages.GetMessages()) != 1 {
		return false
	}
	m, ok := messages.GetMessages()[0].(*tg.MessageEmpty)
	return ok && m.ID == id && (m.PeerID == nil || ChatID(m.PeerID) == chatID)
}

func (c *Client) readExact(ctx context.Context, chatID int64, id int, queryID int64) (tg.MessagesMessagesClass, error) {
	ids := []tg.InputMessageClass{&tg.InputMessageID{ID: id}}
	if queryID != 0 {
		ids[0] = &tg.InputMessageCallbackQuery{ID: id, QueryID: queryID}
	}
	var result tg.MessagesMessagesClass
	var err error
	if constant.TDLibPeerID(chatID).IsChannel() {
		err = c.WithPeer(ctx, chatID, func(peer tg.InputPeerClass) error {
			var e error
			result, e = c.ChannelsGetMessages(ctx, &tg.ChannelsGetMessagesRequest{Channel: inputChannel(peer), ID: ids})
			return e
		})
	} else {
		result, err = c.MessagesGetMessages(ctx, ids)
	}
	return result, err
}
