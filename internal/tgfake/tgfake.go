// Package tgfake scripts native Telegram RPCs for offline business tests.
package tgfake

import (
	"context"
	"fmt"
	"io"
	"maps"
	"reflect"
	"sync"
	"testing"
	"time"

	"github.com/Seraphli/tg-cli/internal/telegram"
	"github.com/gotd/td/bin"
	"github.com/gotd/td/tg"
	"github.com/gotd/td/tgerr"
)

type Reply struct {
	Result     any
	Err        string
	RetryAfter int
	Drop       bool
}

type Call struct {
	Method  string
	Params  map[string]any
	Request bin.Encoder
}

type Server struct {
	mu      sync.Mutex
	calls   []Call
	script  map[string]func(map[string]any) Reply
	next    int
	Delay   time.Duration
	offline map[int]*tg.Message
}

var _ tg.Invoker = (*Server)(nil)

func newServer() *Server       { return &Server{script: map[string]func(map[string]any) Reply{}, next: 9000} }
func New(t *testing.T) *Server { t.Helper(); return newServer() }
func Offline(ctx context.Context, dir string) (*telegram.Client, *Server, error) {
	s := newServer()
	s.offline = make(map[int]*tg.Message)
	c, e := s.client(ctx, dir)
	return c, s, e
}

func (s *Server) client(ctx context.Context, dir string) (*telegram.Client, error) {
	b := telegram.NewClient(ctx, dir, 777000, tg.NewUpdateDispatcher())
	b.Client = tg.NewClient(b.Debug().Handle(s))
	b.Username = "test_bot"
	return b, b.OpenPending(ctx)
}

func (s *Server) Bot(t *testing.T) *telegram.Client {
	t.Helper()
	b, e := s.client(t.Context(), t.TempDir())
	if e != nil {
		t.Fatal(e)
	}
	t.Cleanup(func() { b.ClosePending() })
	return b
}

func (s *Server) On(method string, f func(map[string]any) Reply) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.script[method] = f
}

func (s *Server) Calls() []Call {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]Call(nil), s.calls...)
}

func (s *Server) Count(method string) int {
	n := 0
	for _, c := range s.Calls() {
		if c.Method == method {
			n++
		}
	}
	return n
}

func (s *Server) Methods() []string {
	var out []string
	for _, c := range s.Calls() {
		out = append(out, c.Method)
	}
	return out
}

func Sent(id int) Reply { return Reply{Result: &tg.UpdateShortSentMessage{ID: id}} }
func Channel(id int64, title string, forum bool) Reply {
	return Reply{Result: &tg.MessagesChats{Chats: []tg.ChatClass{&tg.Channel{ID: -id - 1000000000000, AccessHash: 42, Title: title, Forum: forum, Megagroup: true}}}}
}

func Messages(items ...tg.MessageClass) Reply {
	return Reply{Result: &tg.MessagesChannelMessages{Messages: items}}
}

func (s *Server) Invoke(ctx context.Context, in bin.Encoder, out bin.Decoder) error {
	method, p := telegram.RequestFields(ctx, in)
	business := method != ""
	switch a := in.(type) {
	case *tg.MessagesSendMessageRequest:
		p["entities"] = a.Entities
	case *tg.MessagesEditMessageRequest:
		p["entities"] = a.Entities
		if method == "editMessageReplyMarkup" && a.Message == "" {
			delete(p, "text")
		}
	}

	var fallback any
	switch a := in.(type) {
	case *tg.UsersGetUsersRequest:
		method = "users.getUsers"
		id := a.ID[0].(*tg.InputUser).UserID
		p["user_id"] = id
		fallback = &tg.UserClassVector{Elems: []tg.UserClass{&tg.User{ID: id, AccessHash: 13}}}
	case *tg.ChannelsGetChannelsRequest:
		method = "getChat"
		id := telegram.ChatID(&tg.PeerChannel{ChannelID: a.ID[0].(*tg.InputChannel).ChannelID})
		p["chat_id"] = id
		fallback = Channel(id, "", true).Result
	case *tg.MessagesGetChatsRequest:
		method = "getChat"
		p["chat_id"] = -a.ID[0]
		fallback = &tg.MessagesChats{Chats: []tg.ChatClass{&tg.Chat{ID: a.ID[0]}}}
	case *tg.ChannelsGetFullChannelRequest:
		method = "channels.getFullChannel"
		fallback = &tg.MessagesChatFull{FullChat: &tg.ChannelFull{ID: a.Channel.(*tg.InputChannel).ChannelID, Pts: 1}}
	case *tg.UpdatesGetChannelDifferenceRequest:
		method = "updates.getChannelDifference"
		p["pts"] = a.Pts
		fallback = &tg.UpdatesChannelDifferenceEmpty{Final: true, Pts: a.Pts}
	case *tg.UpdatesGetStateRequest:
		method = "updates.getState"
		fallback = &tg.UpdatesState{Pts: 1, Date: int(time.Now().Unix()), Seq: 1}
	case *tg.UpdatesGetDifferenceRequest:
		method = "updates.getDifference"
		p["pts"] = a.Pts
		fallback = &tg.UpdatesDifferenceEmpty{Date: a.Date, Seq: 1}
	case *tg.ChannelsGetMessagesRequest:
		method = "getMessages"
		p["message_id"] = a.ID[0].(interface{ GetID() int }).GetID()
	case *tg.MessagesGetMessagesRequest:
		method = "getMessages"
		p["message_id"] = a.ID[0].(interface{ GetID() int }).GetID()
	case *tg.UploadSaveFilePartRequest:
		method = "upload.saveFilePart"
		fallback = &tg.BoolTrue{}
	case *tg.UploadSaveBigFilePartRequest:
		method = "upload.saveBigFilePart"
		fallback = &tg.BoolTrue{}
	case *tg.UploadGetFileRequest:
		method = "getFile"
		switch loc := a.Location.(type) {
		case *tg.InputDocumentFileLocation:
			p["file_id"] = fmt.Sprint(loc.ID)
		case *tg.InputPhotoFileLocation:
			p["file_id"] = fmt.Sprint(loc.ID)
		}
	case *tg.MessagesEditMessageRequest:
		fallback = &tg.Updates{}
	case *tg.MessagesSetBotCallbackAnswerRequest, *tg.MessagesSetTypingRequest:
		fallback = &tg.BoolTrue{}
	case *tg.MessagesDeleteMessagesRequest, *tg.ChannelsDeleteMessagesRequest:
		fallback = &tg.MessagesAffectedMessages{Pts: 1, PtsCount: 1}
	case *tg.MessagesSendReactionRequest:
		fallback = &tg.Updates{}
	case *tg.BotsSetBotCommandsRequest:
		method = "setMyCommands"
		fallback = &tg.BoolTrue{}
	}
	if method == "" {
		return fmt.Errorf("unsupported request %T", in)
	}
	// Preserve the top-level request even if the caller retries with a fresh peer.
	copyReq := reflect.New(reflect.TypeOf(in).Elem())
	copyReq.Elem().Set(reflect.ValueOf(in).Elem())
	s.mu.Lock()
	f := s.script[method]
	if business || f != nil || fallback == nil {
		s.calls = append(s.calls, Call{method, maps.Clone(p), copyReq.Interface().(bin.Encoder)})
	}
	if f == nil {
		switch in.(type) {
		case *tg.MessagesSendMessageRequest, *tg.MessagesSendMediaRequest:
			s.next++
			fallback = &tg.UpdateShortSentMessage{ID: s.next}
		}
	}
	if s.offline != nil && method == "getMessages" {
		if m := s.offline[p["message_id"].(int)]; m != nil {
			fallback = Messages(m).Result
		}
	}
	s.mu.Unlock()
	if business && s.Delay > 0 {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(s.Delay):
		}
	}
	reply := Reply{Result: fallback}
	if f != nil {
		reply = f(p)
	}
	if reply.Drop {
		return io.ErrUnexpectedEOF
	}
	if reply.RetryAfter > 0 {
		return tgerr.New(420, fmt.Sprintf("FLOOD_WAIT_%d", reply.RetryAfter))
	}
	if reply.Err != "" {
		return tgerr.New(400, reply.Err)
	}
	if s.offline != nil {
		s.mu.Lock()
		switch a := in.(type) {
		case *tg.MessagesSendMessageRequest:
			sent, ok := reply.Result.(*tg.UpdateShortSentMessage)
			if !ok || sent == nil {
				s.mu.Unlock()
				return fmt.Errorf("offline send response %T", reply.Result)
			}
			id := sent.ID
			m := Text(telegram.InputChat(a.Peer), id, 0, a.Message)
			m.Out = true
			m.ReplyMarkup = a.ReplyMarkup
			if r, ok := a.ReplyTo.(*tg.InputReplyToMessage); ok {
				m.ReplyTo = &tg.MessageReplyHeader{ForumTopic: true, ReplyToMsgID: r.ReplyToMsgID, ReplyToTopID: r.TopMsgID}
			}
			s.offline[id] = m
		case *tg.MessagesEditMessageRequest:
			if old := s.offline[a.ID]; old != nil {
				m := *old
				m.ReplyMarkup = a.ReplyMarkup
				if a.Message != "" {
					m.Message = a.Message
				}
				s.offline[a.ID] = &m
			}
		}
		s.mu.Unlock()
	}
	dst, src := reflect.ValueOf(out).Elem(), reflect.ValueOf(reply.Result)
	if src.IsValid() && src.Kind() == reflect.Pointer && !src.IsNil() {
		if src.Elem().Type() == dst.Type() {
			dst.Set(src.Elem())
			return nil
		}
		if dst.NumField() == 1 && dst.Field(0).Kind() == reflect.Interface && src.Type().AssignableTo(dst.Field(0).Type()) {
			dst.Field(0).Set(src)
			return nil
		}
	}
	return fmt.Errorf("%s result %T does not fit %T", method, reply.Result, out)
}

func Updated() Reply { return Reply{Result: &tg.Updates{}} }
func Deleted() Reply { return Reply{Result: &tg.MessagesAffectedMessages{Pts: 1, PtsCount: 1}} }

type Buttons struct {
	InlineKeyboard [][]struct {
		Text string `json:"text"`
		Data string `json:"callback_data"`
	} `json:"inline_keyboard"`
}

func Text(chat int64, id, topic int, text string) *tg.Message {
	m := telegram.MessageAt(chat, id)
	m.FromID = &tg.PeerUser{UserID: 1}
	m.Message = text
	if topic != 0 {
		m.ReplyTo = &tg.MessageReplyHeader{ForumTopic: true, ReplyToMsgID: topic}
	}
	return m
}

func Deliver(b *telegram.Client, m tg.MessageClass) {
	if err := b.Dispatcher.Handle(b.Context, &tg.Updates{Updates: []tg.UpdateClass{&tg.UpdateNewMessage{Message: m}}}); err != nil {
		panic(err)
	}
}

func Query(m *tg.Message, data string) *tg.UpdateBotCallbackQuery {
	q := &tg.UpdateBotCallbackQuery{UserID: 1, QueryID: 1, Data: []byte(data)}
	if m != nil {
		q.Peer, q.MsgID = m.PeerID, m.ID
		m.ReplyMarkup = &tg.ReplyInlineMarkup{Rows: []tg.KeyboardInlineButtonRow{{Buttons: []tg.KeyboardInlineButton{{Text: "Test", Type: &tg.InlineButtonTypeCallback{Data: q.Data}}}}}}
	}
	return q
}

// MatchesHTML checks the actual wire body and entity positions against the expected rendered page.
func MatchesHTML(params map[string]any, html string) bool {
	text, entities, err := telegram.ParseHTML(html)
	return err == nil && params["text"] == text && reflect.DeepEqual(params["entities"], entities)
}

func Plain(html string) string {
	text, _, err := telegram.ParseHTML(html)
	if err != nil {
		panic(err)
	}
	return text
}
