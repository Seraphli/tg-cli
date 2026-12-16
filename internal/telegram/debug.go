package telegram

import (
	"context"
	"encoding/json"
	"fmt"
	"net/url"
	"regexp"
	"strings"
	"time"

	"github.com/Seraphli/tg-cli/internal/logger"
	"github.com/gotd/td/bin"
	gotd "github.com/gotd/td/telegram"
	"github.com/gotd/td/tg"
	"github.com/gotd/td/tgerr"
)

func RichBlocksText(blocks []tg.PageBlockClass) string {
	var lines []string
	for _, b := range blocks {
		if s := richText(b); s != "" {
			lines = append(lines, s)
		}
	}
	return strings.Join(lines, "\n")
}

func richText(v any) string {
	var lines []string
	switch x := v.(type) {
	case *tg.TextPlain:
		return x.Text
	case *tg.TextCustomEmoji:
		return x.Alt
	case *tg.TextConcat:
		var s strings.Builder
		for _, t := range x.Texts {
			s.WriteString(richText(t))
		}
		return s.String()
	case *tg.PageBlockDetails:
		return strings.Trim(richText(x.Title)+"\n"+RichBlocksText(x.Blocks), "\n")
	case *tg.PageBlockList:
		for _, item := range x.Items {
			lines = append(lines, "• "+richText(item))
		}
	case *tg.PageBlockOrderedList:
		for i, item := range x.Items {
			label, _ := item.GetNum()
			if label == "" {
				label = fmt.Sprintf("%d.", max(x.Start, 1)+i)
			}
			lines = append(lines, label+" "+richText(item))
		}
	case *tg.PageBlockTable:
		if title := richText(x.Title); title != "" {
			lines = append(lines, title)
		}
		for _, row := range x.Rows {
			var cells []string
			for _, cell := range row.Cells {
				cells = append(cells, richText(cell.Text))
			}
			lines = append(lines, strings.Join(cells, " | "))
		}
	case interface{ GetText() tg.RichTextClass }:
		return richText(x.GetText())
	case interface{ GetBlocks() []tg.PageBlockClass }:
		return RichBlocksText(x.GetBlocks())
	}
	return strings.Join(lines, "\n")
}

type operation struct{}
type deleteChat struct{}
type controlKey struct{}

func MarkOperation(ctx context.Context, method string) context.Context {
	return context.WithValue(ctx, operation{}, method)
}

func Control(ctx context.Context) context.Context { return context.WithValue(ctx, controlKey{}, true) }

func markupFields(k tg.ReplyMarkupClass) any {
	kb, ok := k.(*tg.ReplyInlineMarkup)
	if !ok || kb == nil {
		return nil
	}
	rows := []any{}
	for _, row := range kb.Rows {
		buttons := []any{}
		for _, b := range row.Buttons {
			if v, ok := b.Type.(*tg.InlineButtonTypeCallback); ok {
				buttons = append(buttons, map[string]any{"text": b.Text, "callback_data": string(v.Data)})
			}
		}
		rows = append(rows, buttons)
	}
	return map[string]any{"inline_keyboard": rows}
}

func InputChat(peer tg.InputPeerClass) int64 {
	switch p := peer.(type) {
	case *tg.InputPeerUser:
		return p.UserID
	case *tg.InputPeerChat:
		return -p.ChatID
	case *tg.InputPeerChannel:
		return ChatID(&tg.PeerChannel{ChannelID: p.ChannelID})
	}
	return 0
}

// RequestFields deliberately excludes the raw request, auth data and files.
func RequestFields(ctx context.Context, in bin.Encoder) (string, map[string]any) {
	p := map[string]any{}
	method := ""
	if a, ok := in.(interface{ GetPeer() tg.InputPeerClass }); ok {
		p["chat_id"] = InputChat(a.GetPeer())
	}
	var markup tg.ReplyMarkupClass
	var reply tg.InputReplyToClass
	var rich tg.InputRichMessageClass
	switch a := in.(type) {
	case *tg.MessagesSendMessageRequest:
		method = "sendMessage"
		markup, rich, reply = a.ReplyMarkup, a.RichMessage, a.ReplyTo
		p["text"] = a.Message
		if a.Silent {
			p["disable_notification"] = true
		}
		if a.NoWebpage {
			p["disable_web_page_preview"] = true
		}
		if rich != nil {
			method = "sendRichMessage"
		}
	case *tg.MessagesEditMessageRequest:
		method = "editMessageText"
		markup, rich = a.ReplyMarkup, a.RichMessage
		p["message_id"] = a.ID
		p["text"] = a.Message
		if name, ok := ctx.Value(operation{}).(string); ok {
			method = name
			if name == "editMessageCaption" {
				p["caption"] = a.Message
			}
		}
	case *tg.MessagesSendMediaRequest:
		method = "sendDocument"
		reply, markup = a.ReplyTo, a.ReplyMarkup
		p["caption"] = a.Message
		switch m := a.Media.(type) {
		case *tg.InputMediaUploadedPhoto:
			method = "sendPhoto"
		case *tg.InputMediaUploadedDocument:
			for _, attr := range m.Attributes {
				if v, ok := attr.(*tg.DocumentAttributeAudio); ok {
					method = "sendAudio"
					if v.Voice {
						method = "sendVoice"
					}
				}
			}
		}
	case *tg.MessagesSetTypingRequest:
		method = "sendChatAction"
		p["action"] = "typing"
		if a.TopMsgID > 0 {
			p["message_thread_id"] = a.TopMsgID
		}
	case *tg.MessagesSetBotCallbackAnswerRequest:
		method = "answerCallbackQuery"
		p["callback_query_id"] = fmt.Sprint(a.QueryID)
		p["text"] = a.Message
		p["show_alert"] = a.Alert
	case *tg.MessagesSendReactionRequest:
		method = "setMessageReaction"
		p["message_id"] = a.MsgID
		items := []any{}
		for _, r := range a.Reaction {
			if v, ok := r.(*tg.ReactionEmoji); ok {
				items = append(items, map[string]any{"type": "emoji", "emoji": v.Emoticon})
			}
		}
		p["reaction"] = items
	case *tg.MessagesDeleteMessagesRequest:
		if len(a.ID) == 1 {
			method = "deleteMessage"
			p["message_id"] = a.ID[0]
			p["chat_id"] = ctx.Value(deleteChat{})
		}
	case *tg.ChannelsDeleteMessagesRequest:
		if ch, ok := a.Channel.(*tg.InputChannel); ok && len(a.ID) == 1 {
			method = "deleteMessage"
			p["message_id"] = a.ID[0]
			p["chat_id"] = ChatID(&tg.PeerChannel{ChannelID: ch.ChannelID})
		}
	case *tg.MessagesCreateForumTopicRequest:
		method = "createForumTopic"
		p["name"] = a.Title
	}
	if v, ok := rich.(*tg.InputRichMessageHTML); ok {
		p["rich_message"] = map[string]any{"html": v.HTML, "skip_entity_detection": v.Noautolink}
		delete(p, "text")
	}
	if v := markupFields(markup); v != nil {
		p["reply_markup"] = v
	}
	if r, ok := reply.(*tg.InputReplyToMessage); ok {
		p["message_thread_id"] = r.ReplyToMsgID
		if r.TopMsgID != 0 {
			p["message_thread_id"] = r.TopMsgID
		}
		p["reply_to_message_id"] = r.ReplyToMsgID
	}
	return method, p
}

func blockFields(blocks []tg.PageBlockClass) []map[string]any {
	var result []map[string]any
	for _, b := range blocks {
		v := map[string]any{"type": fmt.Sprintf("%T", b), "text": richText(b)}
		if d, ok := b.(*tg.PageBlockDetails); ok {
			v["title"] = richText(d.Title)
			v["blocks"] = blockFields(d.Blocks)
			v["open"] = d.Open
		}
		result = append(result, v)
	}
	return result
}

func MessageFields(m *tg.Message) map[string]any {
	result := map[string]any{"message_id": m.ID, "chat": map[string]any{"id": ChatID(m.PeerID)}, "text": m.Message}
	if r, ok := m.ReplyTo.(*tg.MessageReplyHeader); ok && r.ForumTopic {
		topic := r.ReplyToTopID
		if topic == 0 {
			topic = r.ReplyToMsgID
		}
		result["message_thread_id"] = topic
	}
	if v := markupFields(m.ReplyMarkup); v != nil {
		result["reply_markup"] = v
	}
	if len(m.RichMessage.Blocks) > 0 {
		result["rich_message"] = map[string]any{"blocks": blockFields(m.RichMessage.Blocks)}
		result["text"] = RichBlocksText(m.RichMessage.Blocks)
	}
	if len(m.Entities) > 0 {
		var entities []map[string]any
		for _, e := range m.Entities {
			entities = append(entities, map[string]any{"type": fmt.Sprintf("%T", e), "offset": e.GetOffset(), "length": e.GetLength()})
		}
		result["entities"] = entities
	}
	return result
}

func sentCoordinate(chat int64, random int64, reply tg.InputReplyToClass, u tg.UpdatesClass) int {
	p := PendingSend{ChatID: chat, RandomID: random}
	if r, ok := reply.(*tg.InputReplyToMessage); ok {
		p.Payload.ReplyID = r.ReplyToMsgID
		p.TopicID = r.TopMsgID
		if p.TopicID == 0 {
			p.TopicID = r.ReplyToMsgID
			if id := receipt(p, u); id > 0 {
				return id
			}
			p.TopicID = 0
		}
	}
	return receipt(p, u)
}

func rpcResult(in bin.Encoder, out bin.Decoder, chat int64) (any, int) {
	switch v := out.(type) {
	case *tg.BoolBox:
		_, ok := v.Bool.(*tg.BoolTrue)
		return ok, 0
	case *tg.MessagesAffectedMessages:
		return map[string]any{"type": "MessagesAffectedMessages", "pts": v.Pts, "pts_count": v.PtsCount}, 0
	case *tg.UpdatesBox:
		u := v.Updates
		id := 0
		edit := false
		switch a := in.(type) {
		case *tg.MessagesEditMessageRequest:
			id = a.ID
			edit = true
		case *tg.MessagesSendMessageRequest:
			id = sentCoordinate(chat, a.RandomID, a.ReplyTo, u)
		case *tg.MessagesSendMediaRequest:
			id = sentCoordinate(chat, a.RandomID, a.ReplyTo, u)
		default:
			return map[string]any{"type": strings.TrimPrefix(fmt.Sprintf("%T", u), "*tg.")}, 0
		}
		if id <= 0 {
			return nil, 0
		}
		if batch, ok := u.(interface{ GetUpdates() []tg.UpdateClass }); ok {
			for _, a := range batch.GetUpdates() {
				var m tg.MessageClass
				switch x := a.(type) {
				case *tg.UpdateEditChannelMessage:
					if edit {
						m = x.Message
					}
				case *tg.UpdateEditMessage:
					if edit {
						m = x.Message
					}
				case *tg.UpdateNewChannelMessage:
					if !edit {
						m = x.Message
					}
				case *tg.UpdateNewMessage:
					if !edit {
						m = x.Message
					}
				}
				if msg, ok := m.(*tg.Message); ok && msg.ID == id && ChatID(msg.PeerID) == chat && (edit || msg.Out) {
					return MessageFields(msg), id
				}
			}
		}
		if !edit {
			return map[string]any{"message_id": id}, id
		}
		return nil, id
	}
	return nil, 0
}

var sensitive = regexp.MustCompile(`(?i)\b[0-9]{4,}(?::|%3a|\\+u003a)[a-z0-9_-]{5,}|https?(?::|%3a|\\+u003a)[^"\s]*`)

// Redact the receipt's string values before JSON encoding. The maps and
// slices here belong to the receipt, never to the RPC request or response.
func redactReceipt(v any, secrets *strings.Replacer) any {
	switch x := v.(type) {
	case string:
		return sensitive.ReplaceAllString(secrets.Replace(x), "[redacted]")
	case map[string]any:
		for k, item := range x {
			x[k] = redactReceipt(item, secrets)
		}
	case []any:
		for i, item := range x {
			x[i] = redactReceipt(item, secrets)
		}
	case []map[string]any:
		for _, item := range x {
			redactReceipt(item, secrets)
		}
	}
	return v
}

func (c *Client) Debug(secrets ...string) gotd.Middleware {
	var pairs []string
	for _, secret := range secrets {
		if secret != "" {
			for _, form := range []string{secret, url.QueryEscape(secret), strings.ReplaceAll(secret, ":", `\u003a`), strings.ReplaceAll(secret, ":", `\u003A`)} {
				pairs = append(pairs, form, "[redacted]")
			}
		}
	}
	scrub := strings.NewReplacer(pairs...)
	return gotd.MiddlewareFunc(func(next tg.Invoker) gotd.InvokeFunc {
		return func(ctx context.Context, in bin.Encoder, out bin.Decoder) error {
			if !logger.IsDebugMode() {
				return next.Invoke(ctx, in, out)
			}
			method, p := RequestFields(ctx, in)
			if method == "" {
				return next.Invoke(ctx, in, out)
			}
			start := time.Now()
			err := next.Invoke(ctx, in, out)
			event := map[string]any{"method": method, "request": p, "ok": err == nil, "start": float64(start.UnixNano()) / 1e9, "end": float64(time.Now().UnixNano()) / 1e9}
			if c.Native == nil {
				event["simulated"] = true
			}
			if ctx.Value(controlKey{}) == true {
				event["control"] = true
			}
			if err != nil {
				category, rpc := errorFields(err)
				event["error"] = category
				if rpc != nil {
					event["error_code"] = rpc.Code
					if name := safeRPCName(rpc); name != "" {
						event["error"] = name
					}
				}
				if wait, ok := tgerr.AsFloodWait(err); ok {
					event["retry_after"] = int(wait.Seconds())
				}
			} else {
				chat, _ := p["chat_id"].(int64)
				result, id := rpcResult(in, out, chat)
				event["result"] = result
				if id > 0 && c.Readback != nil && event["control"] != true {
					if m := c.Readback(ctx, chat, id); m != nil {
						event["readback"] = MessageFields(m)
					}
				}
			}
			redactReceipt(event, scrub)
			if data, e := json.Marshal(event); e == nil {
				logger.Debug("TG API: " + string(data))
			}
			return err
		}
	})
}
