package telegram

import (
	"context"
	"errors"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/gotd/td/constant"
	"github.com/gotd/td/telegram/message/entity"
	"github.com/gotd/td/telegram/message/html"
	"github.com/gotd/td/tg"
	"github.com/gotd/td/tgerr"
)

func MessageAt(chatID int64, id int) *tg.Message {
	n := constant.TDLibPeerID(chatID)
	m := &tg.Message{ID: id}
	switch {
	case n.IsChannel():
		m.PeerID = &tg.PeerChannel{ChannelID: n.ToPlain()}
	case n.IsUser():
		m.PeerID = &tg.PeerUser{UserID: n.ToPlain()}
	case n.IsChat():
		m.PeerID = &tg.PeerChat{ChatID: n.ToPlain()}
	}
	return m
}

func ParseHTML(text string) (string, []tg.MessageEntityClass, error) {
	var b entity.Builder
	if err := html.HTML(strings.NewReader(text), &b, html.Options{}); err != nil {
		return "", nil, ErrRejected
	}
	body, entities := b.Complete()
	return body, entities, nil
}

func (c *Client) sendOnce(ctx context.Context, p PendingSend) (u tg.UpdatesClass, err error) {
	v := p.Payload
	var reply tg.InputReplyToClass
	if v.ReplyID > 0 {
		r := &tg.InputReplyToMessage{ReplyToMsgID: v.ReplyID}
		if p.TopicID > 0 && v.ReplyID != p.TopicID {
			r.SetTopMsgID(p.TopicID)
		}
		reply = r
	} else if p.TopicID > 0 {
		reply = &tg.InputReplyToMessage{ReplyToMsgID: p.TopicID}
	}
	var media tg.InputMediaClass
	if v.Media != "" {
		media, err = c.upload(ctx, p)
		if err != nil {
			return nil, err
		}
	}
	req := &tg.MessagesSendMessageRequest{Message: v.Text, RandomID: p.RandomID, Silent: v.Silent, NoWebpage: v.NoWebpage, ReplyTo: reply}
	if v.Markup != nil {
		req.SetReplyMarkup(v.Markup)
	}
	if v.Rich {
		req.Message = ""
		req.SetRichMessage(&tg.InputRichMessageHTML{HTML: v.Text, Noautolink: v.NoAutolink})
	} else if v.HTML {
		req.Message, req.Entities, err = ParseHTML(v.Text)
		if err != nil {
			return nil, err
		}
	}
	req.SetFlags()
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	err = c.WithPeer(ctx, p.ChatID, func(peer tg.InputPeerClass) error {
		if e := c.CheckClaim(ctx, p.RandomID); e != nil {
			return e
		}
		var e error
		if media != nil {
			mediaReq := &tg.MessagesSendMediaRequest{Peer: peer, Media: media, Message: v.Text, ReplyTo: reply, RandomID: p.RandomID, Silent: v.Silent}
			mediaReq.SetFlags()
			u, e = c.MessagesSendMedia(ctx, mediaReq)
		} else {
			req.Peer = peer
			u, e = c.MessagesSendMessage(ctx, req)
		}
		return e
	})
	return u, err
}

func (c *Client) Edit(ctx context.Context, chatID int64, req *tg.MessagesEditMessageRequest) error {
	if req.ID <= 0 {
		return ErrRejected
	}
	req.SetFlags()
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	return c.WithPeer(ctx, chatID, func(peer tg.InputPeerClass) error {
		req.Peer = peer
		u, err := c.MessagesEditMessage(ctx, req)
		if u != nil && c.OnSentUpdates != nil {
			c.OnSentUpdates(u)
		}
		return err
	})
}

func WaitUntil(ctx context.Context, until time.Time) error {
	for {
		left := time.Until(until)
		if left <= 0 {
			return ctx.Err()
		}
		select {
		case <-time.After(min(5*time.Second, left)):
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

var rpcName = regexp.MustCompile(`^[A-Z]+(_[A-Z]+)*$`)

// gotd derives Type from untrusted text and removes numeric components.
// Accept only a complete protocol name, optionally followed by its argument.
func safeRPCName(rpc *tgerr.Error) string {
	name := rpc.Type
	if len(name) > 64 || !rpcName.MatchString(name) {
		return ""
	}
	if rpc.Message != name && (rpc.Argument < 0 || rpc.Message != name+"_"+strconv.Itoa(rpc.Argument)) {
		return ""
	}
	return name
}

// ErrorKind returns the short user-facing category without RPC diagnostics.
func ErrorKind(err error) string {
	category, _ := errorFields(err)
	return category
}

func ErrorCategory(err error) string {
	category, rpc := errorFields(err)
	if rpc == nil {
		return category
	}
	category += " rpc=" + strconv.Itoa(rpc.Code)
	if name := safeRPCName(rpc); name != "" {
		category += "/" + name
	}
	return category
}

func errorFields(err error) (string, *tgerr.Error) {
	var startup startupError
	if errors.As(err, &startup) {
		return startup.Error(), nil
	}
	rpc, _ := tgerr.As(err)
	switch {
	case err == nil:
		return "missing_receipt", nil
	case errors.Is(err, context.DeadlineExceeded):
		return "timeout", nil
	case errors.Is(err, context.Canceled):
		return "canceled", nil
	case tgerr.Is(err, "RANDOM_ID_DUPLICATE"):
		return "duplicate", rpc
	case ContentRejected(err):
		return "content", rpc
	case tgerr.Is(err, "FLOOD_WAIT", "FLOOD_PREMIUM_WAIT"):
		return "flood", rpc
	case tgerr.Is(err, "CHAT_WRITE_FORBIDDEN", "CHANNEL_PRIVATE", "CHAT_ADMIN_REQUIRED", "USER_IS_BLOCKED"):
		return "permission", rpc
	case errors.Is(err, ErrRejected), errors.Is(err, ErrMessageMissing), errors.Is(err, errInvalidPeer):
		return "rejected", rpc
	case rpc != nil:
		return "rpc", rpc
	}
	return "transport", nil
}

func IsRejected(err error) bool {
	rpc, ok := tgerr.As(err)
	return errors.Is(err, ErrRejected) || errors.Is(err, errInvalidPeer) || errors.Is(err, ErrMessageMissing) || ok && rpc.Code >= 400 && rpc.Code < 500 && rpc.Code != 420 && rpc.Code != 429
}

// Delete accepts an ambiguous RPC only when an exact read proves absence.
func (c *Client) Delete(ctx context.Context, chatID int64, msgID int) error {
	if chatID == 0 || msgID <= 0 {
		return ErrRejected
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	ctx = context.WithValue(ctx, deleteChat{}, chatID)
	ids := []int{msgID}
	var err error
	if constant.TDLibPeerID(chatID).IsChannel() {
		err = c.WithPeer(ctx, chatID, func(peer tg.InputPeerClass) error {
			a, e := c.ChannelsDeleteMessages(ctx, &tg.ChannelsDeleteMessagesRequest{Channel: inputChannel(peer), ID: ids})
			if a != nil && c.feedback != nil {
				c.enqueue(feedback{channel: constant.TDLibPeerID(chatID).ToPlain(), affected: a})
			}
			return e
		})
	} else {
		var a *tg.MessagesAffectedMessages
		a, err = c.MessagesDeleteMessages(ctx, &tg.MessagesDeleteMessagesRequest{Revoke: true, ID: ids})
		if a != nil && c.feedback != nil {
			c.enqueue(feedback{affected: a})
		}
	}
	if err != nil && c.MessageAbsent(ctx, chatID, msgID) {
		return nil
	}
	return err
}
