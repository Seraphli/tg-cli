package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"hash/fnv"
	"io"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Seraphli/tg-cli/cmd/handlers"
	"github.com/Seraphli/tg-cli/cmd/helpers"
	"github.com/Seraphli/tg-cli/cmd/stores"
	"github.com/Seraphli/tg-cli/cmd/types"
	"github.com/Seraphli/tg-cli/internal/config"
	"github.com/Seraphli/tg-cli/internal/injector"
	"github.com/Seraphli/tg-cli/internal/logger"
	"github.com/Seraphli/tg-cli/internal/telegram"
	"github.com/gotd/td/bin"
	"github.com/gotd/td/fileid"
	gotd "github.com/gotd/td/telegram"
	"github.com/gotd/td/tg"
	"github.com/gotd/td/tgerr"
)

// testUpdateSeq generates monotonic synthetic ids for /test/update (seeded high to avoid
// colliding with real Telegram msg_ids in tests).
var testUpdateSeq int64 = 900000000

func testButtons(markup tg.ReplyMarkupClass) []map[string]string {
	var buttons []map[string]string
	if kb, ok := markup.(*tg.ReplyInlineMarkup); ok && kb != nil {
		for _, row := range kb.Rows {
			for _, b := range row.Buttons {
				if c, ok := b.Type.(*tg.InlineButtonTypeCallback); ok {
					unique, data, _ := strings.Cut(strings.TrimPrefix(string(c.Data), "\f"), "|")
					buttons = append(buttons, map[string]string{"text": b.Text, "unique": unique, "data": data})
				}
			}
		}
	}
	return buttons
}

func markupUniques(markup *tg.ReplyInlineMarkup) []string {
	var out []string
	for _, b := range testButtons(markup) {
		out = append(out, b["unique"])
	}
	return out
}

func testTopic(m *tg.Message) int {
	if r, ok := m.ReplyTo.(*tg.MessageReplyHeader); ok && r.ForumTopic {
		if r.ReplyToTopID != 0 {
			return r.ReplyToTopID
		}
		return r.ReplyToMsgID
	}
	return 0
}

func RegisterTestEndpoints(mux *http.ServeMux, bs *types.BotState) {
	b := bs.Bot
	forum, _ := strconv.ParseInt(os.Getenv("E2E_FORUM_CHAT_ID"), 10, 64)
	run := os.Getenv("E2E_RUN_ID")
	var sources, topics, queries sync.Map
	owned := func(chat int64, topic int) bool {
		_, ok := topics.Load(topic)
		return b.Native == nil || chat == forum && forum < -1000000000000 && ok
	}
	callbacks := handlers.RegisterCallbackHandlers(bs)
	readSource := func(ctx context.Context, chat int64, id int) (*tg.Message, error) {
		ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
		defer cancel()
		m, err := b.ReadMessage(ctx, chat, id, 0)
		if err != nil || m == nil || !owned(chat, testTopic(m)) {
			return nil, err
		}
		sources.Store(stores.MessageKey(chat, id), m)
		return m, nil
	}
	read := func(ctx context.Context, chat int64, id int) *tg.Message {
		m, _ := readSource(ctx, chat, id)
		return m
	}
	if b.Native != nil {
		// Enforce isolation at the outbound boundary, including automatic replies and retries.
		next := b.Client.Invoker()
		b.Client = tg.NewClient(gotd.InvokeFunc(func(ctx context.Context, in bin.Encoder, out bin.Decoder) error {
			var readErr error
			known := func(chat int64, id, topic int) bool {
				if chat != forum || id <= 0 {
					return false
				}
				src, ok := sources.Load(stores.MessageKey(chat, id))
				m, _ := src.(*tg.Message)
				if !ok {
					m, readErr = readSource(ctx, chat, id)
				}
				return m != nil && owned(chat, testTopic(m)) && (topic == 0 || testTopic(m) == topic)
			}
			allowed := true
			switch x := in.(type) {
			case *tg.MessagesSendMessageRequest, *tg.MessagesSendMediaRequest, *tg.MessagesSetTypingRequest:
				_, fields := telegram.RequestFields(ctx, in)
				chat, _ := fields["chat_id"].(int64)
				topic, _ := fields["message_thread_id"].(int)
				allowed = owned(chat, topic)
				if reply, ok := fields["reply_to_message_id"].(int); ok && reply != topic {
					allowed = allowed && known(chat, reply, topic)
				}
			case *tg.MessagesSetBotCallbackAnswerRequest:
				_, allowed = queries.LoadAndDelete(x.QueryID)
			case *tg.MessagesEditMessageRequest:
				allowed = known(telegram.InputChat(x.Peer), x.ID, 0)
			case *tg.MessagesSendReactionRequest:
				allowed = known(telegram.InputChat(x.Peer), x.MsgID, 0)
			case *tg.BotsSetBotCommandsRequest, *tg.MessagesDeleteMessagesRequest:
				allowed = false
			case *tg.ChannelsDeleteMessagesRequest:
				ch, ok := x.Channel.(*tg.InputChannel)
				allowed = ok && len(x.ID) == 1 && known(telegram.ChatID(&tg.PeerChannel{ChannelID: ch.ChannelID}), x.ID[0], 0)
			case *tg.MessagesCreateForumTopicRequest:
				allowed = run != "" && telegram.InputChat(x.Peer) == forum && strings.HasPrefix(x.Title, run)
				ctx = telegram.Control(ctx)
			case *tg.MessagesEditForumTopicRequest:
				allowed = owned(telegram.InputChat(x.Peer), x.TopicID)
			case *tg.MessagesDeleteTopicHistoryRequest:
				allowed = owned(telegram.InputChat(x.Peer), x.TopMsgID)
			}
			if !allowed {
				if readErr != nil && !errors.Is(readErr, telegram.ErrMessageMissing) {
					logger.Warn("test isolation read: " + telegram.ErrorCategory(readErr))
					return readErr
				}
				return tgerr.New(403, "CHAT_WRITE_FORBIDDEN")
			}
			err := next.Invoke(ctx, in, out)
			if create, ok := in.(*tg.MessagesCreateForumTopicRequest); ok && err == nil {
				// The route binding command and the control endpoint can both create topics.
				if updates, ok := out.(*tg.UpdatesBox).Updates.(interface{ GetUpdates() []tg.UpdateClass }); ok {
					for _, update := range updates.GetUpdates() {
						if mapping, ok := update.(*tg.UpdateMessageID); ok && mapping.RandomID == create.RandomID && mapping.ID > 0 {
							topics.Store(mapping.ID, true)
						}
					}
				}
			}
			return err
		}))
	}
	if b.Native != nil || bs.Port != 0 {
		b.Readback = read
	}
	mux.HandleFunc("/test/telegram", func(w http.ResponseWriter, r *http.Request) {
		result, err := controlTelegram(r, b, forum, run, &topics, &sources, owned)
		w.Header().Set("Content-Type", "application/json")
		response := map[string]any{"ok": err == nil, "result": result}
		if err != nil {
			response["error"] = telegram.ErrorCategory(err)
			if wait, ok := tgerr.AsFloodWait(err); ok {
				response["error"] = "FLOOD_WAIT"
				response["retry_after"] = int(wait.Seconds())
				response["parameters"] = map[string]any{"retry_after": int(wait.Seconds())}
			}
		}
		json.NewEncoder(w).Encode(response)
	})
	mux.HandleFunc("/test/callback", func(w http.ResponseWriter, r *http.Request) {
		msgIDStr := r.URL.Query().Get("msg_id")
		unique := r.URL.Query().Get("unique")
		data := r.URL.Query().Get("data")
		msgID, err := strconv.Atoi(msgIDStr)
		if err != nil {
			http.Error(w, "invalid msg_id", http.StatusBadRequest)
			return
		}
		logger.Info(fmt.Sprintf("Test callback: msg_id=%d unique=%s data=%s", msgID, unique, data))
		w.Header().Set("Content-Type", "application/json")

		switch unique {
		case "ce", "p":
			entry := lookupPageEntry(w, r, bs.Pages, msgID)
			if entry == nil {
				return
			}
			pageNum := entry.CurrentPage
			if unique == "p" {
				pageNum, _ = strconv.Atoi(data)
				if pageNum < 1 || pageNum > len(entry.Chunks) {
					json.NewEncoder(w).Encode(map[string]interface{}{
						"status": "invalid_page", "msg_id": msgID, "page": pageNum, "total": len(entry.Chunks),
					})
					return
				}
			} else {
				if entry.Header == "" || len(entry.Chunks) == 0 {
					http.Error(w, "page entry not found", http.StatusNotFound)
					return
				}
				if pageNum < 1 || pageNum > len(entry.Chunks) {
					pageNum = 1
				}
			}
			collapsed := unique == "ce" && data == "c"
			text, markup, page, total, err := handlers.PreviewPage(entry, pageNum, collapsed)
			if err != nil {
				http.Error(w, "render failed: "+err.Error(), http.StatusInternalServerError)
				return
			}
			result := map[string]interface{}{
				"status": "ok", "msg_id": msgID, "unique": unique, "text": text, "buttons": markupUniques(markup),
			}
			if unique == "ce" {
				result["data"], result["collapsed"] = data, collapsed
			} else {
				result["page"], result["total_pages"] = page, total
			}
			json.NewEncoder(w).Encode(result)
		case "del":
			chatID, _ := strconv.ParseInt(r.URL.Query().Get("chat_id"), 10, 64)
			err := bs.Bot.Delete(r.Context(), chatID, msgID)
			if err != nil {
				logger.Info(fmt.Sprintf("del callback: delete failed msg_id=%d err=%v", msgID, err))
				json.NewEncoder(w).Encode(map[string]interface{}{"status": "error", "msg_id": msgID, "error": err.Error()})
				return
			}
			logger.Info(fmt.Sprintf("del callback: deleted msg_id=%d", msgID))
			json.NewEncoder(w).Encode(map[string]interface{}{"status": "deleted", "msg_id": msgID})
		case "settings":
			chatID, _ := strconv.ParseInt(r.URL.Query().Get("chat_id"), 10, 64)
			msg := telegram.MessageAt(chatID, msgID)
			status := "ok"
			if !handlers.RenderSettingsSubmenu(bs, msg, data) {
				status = "unknown_submenu"
			}
			json.NewEncoder(w).Encode(map[string]interface{}{"status": status, "msg_id": msgID, "unique": "settings", "data": data})
		case "tool":
			// AskUserQuestion multiSelect toggle via the SAME callback re-edit path (Fix 15). data="q:opt".
			// Returns the resulting button labels so tests can assert the ✅ prefix on the toggled option.
			snap, ok := bs.PendingWait.FindByMsgIDSnapshot(msgID)
			if !ok || snap.ToolName != "AskUserQuestion" {
				json.NewEncoder(w).Encode(map[string]interface{}{"status": "expired", "msg_id": msgID})
				return
			}
			qo := strings.SplitN(data, ":", 2)
			if len(qo) < 2 {
				json.NewEncoder(w).Encode(map[string]interface{}{"status": "invalid_data", "msg_id": msgID})
				return
			}
			qIdx, _ := strconv.Atoi(qo[0])
			optIdx, _ := strconv.Atoi(qo[1])
			editMsg := telegram.MessageAt(snap.ChatID, msgID)
			labels, editErr := handlers.ToggleAskAndReedit(bs, editMsg, snap, qIdx, optIdx)
			if labels == nil {
				json.NewEncoder(w).Encode(map[string]interface{}{"status": "expired", "msg_id": msgID})
				return
			}
			resp := map[string]interface{}{"status": "ok", "msg_id": msgID, "unique": "tool", "labels": labels}
			if editErr != nil {
				// The store toggle succeeded but the re-edit failed — this is the Fix 15 regression signal.
				resp["status"] = "edit_error"
				resp["error"] = editErr.Error()
			}
			json.NewEncoder(w).Encode(resp)
		default:
			json.NewEncoder(w).Encode(map[string]interface{}{
				"status": "ok",
				"msg_id": msgID,
				"unique": unique,
				"data":   data,
			})
		}
	})

	mux.HandleFunc("/test/page_entry", func(w http.ResponseWriter, r *http.Request) {
		msgIDStr := r.URL.Query().Get("msg_id")
		msgID, err := strconv.Atoi(msgIDStr)
		if err != nil {
			http.Error(w, "invalid msg_id", http.StatusBadRequest)
			return
		}
		entry := lookupPageEntry(w, r, bs.Pages, msgID)
		if entry == nil {
			return
		}
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]interface{}{
			"exists":       true,
			"msg_id":       msgID,
			"chunks":       len(entry.Chunks),
			"header":       entry.Header,
			"collapsed":    entry.Collapsed,
			"current_page": entry.CurrentPage,
			"raw_mode":     entry.RawMode,
			"rich":         entry.Rich,
		})
	})

	mux.HandleFunc("/test/capture_message", func(w http.ResponseWriter, r *http.Request) {
		// Accept both GET (with --data-urlencode via curl -G) and POST JSON
		var target, content string
		if r.Method == http.MethodPost {
			body, err := io.ReadAll(r.Body)
			if err != nil {
				http.Error(w, "read body failed", http.StatusBadRequest)
				return
			}
			var req map[string]string
			if err := json.Unmarshal(body, &req); err != nil {
				http.Error(w, "invalid JSON", http.StatusBadRequest)
				return
			}
			target = req["target"]
			content = req["content"]
		} else {
			target = r.URL.Query().Get("target")
			content = r.URL.Query().Get("content")
		}
		if target == "" {
			http.Error(w, "target required", http.StatusBadRequest)
			return
		}
		chat, topicID := helpers.ResolveChat(bs.SessionState, target)
		if !owned(chat, topicID) || chat == 0 {
			http.Error(w, "target not found", http.StatusNotFound)
			return
		}
		if content == "" {
			// Capture live pane content
			t, err := injector.ParseTarget(target)
			if err != nil {
				http.Error(w, fmt.Sprintf("invalid target: %v", err), http.StatusBadRequest)
				return
			}
			content, err = injector.CapturePane(t)
			if err != nil {
				http.Error(w, fmt.Sprintf("capture failed: %v", err), http.StatusInternalServerError)
				return
			}
		}
		sent, err := handlers.SendCaptureReply(bs.Bot, chat, topicID, bs.Pages, content, false)
		if err != nil {
			http.Error(w, fmt.Sprintf("send failed: %v", err), http.StatusInternalServerError)
			return
		}
		chatID := chat
		entry, _ := bs.Pages.Get(chatID, sent)
		m := read(r.Context(), chatID, sent)
		if m == nil {
			http.Error(w, "missing capture", 502)
			return
		}
		buttons := testButtons(m.ReplyMarkup)
		var chunks int
		var currentPage int
		if entry != nil {
			chunks = len(entry.Chunks)
			currentPage = entry.CurrentPage
		}
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]interface{}{
			"msg_id":       sent,
			"chat_id":      chatID,
			"chunks":       chunks,
			"current_page": currentPage,
			"buttons":      buttons,
		})
	})

	mux.HandleFunc("/test/config/compact", func(w http.ResponseWriter, r *http.Request) {
		cfg, err := config.LoadAppConfig()
		if err != nil {
			json.NewEncoder(w).Encode(map[string]interface{}{"status": "error", "error": err.Error()})
			return
		}
		cfg.ToolNotifyCompact = !cfg.ToolNotifyCompact
		if err := config.SaveAppConfig(cfg); err != nil {
			json.NewEncoder(w).Encode(map[string]interface{}{"status": "error", "error": err.Error()})
			return
		}
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]interface{}{
			"status":  "ok",
			"compact": cfg.ToolNotifyCompact,
		})
	})

	mux.HandleFunc("/test/settings_message", func(w http.ResponseWriter, r *http.Request) {
		chatID, err := strconv.ParseInt(r.URL.Query().Get("chat_id"), 10, 64)
		if err != nil {
			http.Error(w, "invalid chat_id", http.StatusBadRequest)
			return
		}
		topic, _ := strconv.Atoi(r.URL.Query().Get("topic_id"))
		if !owned(chatID, topic) {
			http.Error(w, "invalid topic", 400)
			return
		}
		sent, err := handlers.SendSettingsMenu(bs, chatID, topic)
		if err != nil {
			http.Error(w, fmt.Sprintf("send failed: %v", err), http.StatusInternalServerError)
			return
		}
		m := read(r.Context(), chatID, sent)
		if m == nil {
			http.Error(w, "missing settings", 502)
			return
		}
		buttons := testButtons(m.ReplyMarkup)
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]interface{}{"msg_id": sent, "chat_id": chatID, "buttons": buttons})
	})

	mux.HandleFunc("/test/update", func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			http.Error(w, "read body failed", http.StatusBadRequest)
			return
		}
		var req struct {
			ChatID       int64  `json:"chat_id"`
			ChatType     string `json:"chat_type"`
			TopicID      int    `json:"topic_id"`
			SenderID     int64  `json:"sender_id"`
			Text         string `json:"text"`
			ReplyToMsgID int    `json:"reply_to_msg_id"`
			ReplyToText  string `json:"reply_to_text"`
			TopicMessage bool   `json:"topic_message"`
			MsgID        int    `json:"msg_id"`
			Caption      string `json:"caption"`
			AlbumID      string `json:"media_group_id"`
			Photo        *struct {
				FileID string `json:"file_id"`
			} `json:"photo"`
			Document *struct {
				FileID   string `json:"file_id"`
				FileName string `json:"file_name"`
			} `json:"document"`
			Audio *struct {
				FileID   string `json:"file_id"`
				FileName string `json:"file_name"`
			} `json:"audio"`
			Voice *struct {
				FileID string `json:"file_id"`
			} `json:"voice"`
		}
		if err := json.Unmarshal(body, &req); err != nil {
			http.Error(w, "invalid JSON", http.StatusBadRequest)
			return
		}
		if !owned(req.ChatID, req.TopicID) {
			http.Error(w, "invalid topic", 400)
			return
		}
		synthID := atomic.AddInt64(&testUpdateSeq, 1)
		if req.MsgID == 0 {
			req.MsgID = int(synthID)
		}
		msg := telegram.MessageAt(req.ChatID, req.MsgID)
		msg.FromID = &tg.PeerUser{UserID: req.SenderID}
		msg.Message = req.Text
		if req.TopicID != 0 || req.ReplyToMsgID != 0 {
			h := &tg.MessageReplyHeader{ForumTopic: req.TopicID != 0, ReplyToMsgID: req.ReplyToMsgID, ReplyToTopID: req.TopicID}
			if h.ReplyToMsgID == 0 {
				h.ReplyToMsgID = req.TopicID
				h.ReplyToTopID = 0
			}
			msg.ReplyTo = h
		}
		if req.Photo != nil || req.Document != nil || req.Audio != nil || req.Voice != nil {
			source := read(r.Context(), req.ChatID, req.MsgID)
			if source == nil || testTopic(source) != req.TopicID || source.Media == nil {
				http.Error(w, "missing media", 400)
				return
			}
			msg.Media = source.Media
			msg.Message = req.Caption
			if req.AlbumID != "" {
				hash := fnv.New64a()
				hash.Write([]byte(req.AlbumID))
				msg.GroupedID = int64(hash.Sum64())
			}
		}
		logger.Info(fmt.Sprintf("Test update: synth_id=%d msg_id=%d chat=%d type=%s sender=%d has_doc=%t", synthID, req.MsgID, req.ChatID, req.ChatType, req.SenderID, req.Document != nil))
		go func() {
			if err := b.Dispatcher.Handle(b.Context, &tg.Updates{Updates: []tg.UpdateClass{&tg.UpdateNewChannelMessage{Message: msg}}}); err != nil {
				logger.Warn("test update: " + telegram.ErrorCategory(err))
			}
		}()
		json.NewEncoder(w).Encode(map[string]any{"ok": true, "synth_id": synthID})
	})
	mux.HandleFunc("/test/raw-callback", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Unique string `json:"unique"`
			Data   string `json:"data"`
			ChatID int64  `json:"chat_id"`
			MsgID  int    `json:"msg_id"`
			Topic  int    `json:"topic_id"`
			Sender int64  `json:"sender_id"`
		}
		if json.NewDecoder(r.Body).Decode(&req) != nil || !owned(req.ChatID, req.Topic) {
			http.Error(w, "invalid callback", 400)
			return
		}
		src, ok := sources.Load(stores.MessageKey(req.ChatID, req.MsgID))
		if !ok {
			src = read(r.Context(), req.ChatID, req.MsgID)
		}
		m, _ := src.(*tg.Message)
		if m == nil || testTopic(m) != req.Topic {
			http.Error(w, "missing source", 409)
			return
		}
		data := "\f" + req.Unique
		if req.Data != "" {
			data += "|" + req.Data
		}
		q := &tg.UpdateBotCallbackQuery{Peer: m.PeerID, UserID: req.Sender, MsgID: m.ID, QueryID: atomic.AddInt64(&testUpdateSeq, 1), Data: []byte(data)}
		queries.Store(q.QueryID, true)
		logger.Info(fmt.Sprintf("Test raw-callback: synth_id=%d unique=%s chat=%d msg_id=%d sender=%d", q.QueryID, req.Unique, req.ChatID, q.MsgID, req.Sender))
		go func() {
			defer queries.Delete(q.QueryID)
			if err := callbacks.DispatchCallback(b.Context, b, q, m); err != nil {
				logger.Warn("test callback: " + telegram.ErrorCategory(err))
			}
		}()
		json.NewEncoder(w).Encode(map[string]any{"ok": true, "synth_id": q.QueryID})
	})
}

func controlTelegram(r *http.Request, b *telegram.Client, forum int64, run string, topics, sources *sync.Map, owned func(int64, int) bool) (any, error) {
	if r.Method != "POST" || b.Native == nil || forum >= -1000000000000 || run == "" {
		return nil, telegram.ErrRejected
	}
	ctx := telegram.Control(r.Context())
	method := r.URL.Query().Get("method")
	var p map[string]any
	if strings.HasPrefix(r.Header.Get("Content-Type"), "multipart/form-data") {
		r.Body = http.MaxBytesReader(nil, r.Body, 52<<20)
		if err := r.ParseMultipartForm(2 << 20); err != nil {
			return nil, err
		}
		defer r.MultipartForm.RemoveAll()
		p = map[string]any{}
		for key, v := range r.MultipartForm.Value {
			p[key] = v[0]
		}
	} else {
		d := json.NewDecoder(io.LimitReader(r.Body, 1<<20))
		d.UseNumber()
		if err := d.Decode(&p); err != nil {
			return nil, err
		}
	}
	if fmt.Sprint(p["chat_id"]) != strconv.FormatInt(forum, 10) {
		return nil, telegram.ErrRejected
	}
	topic, _ := strconv.Atoi(fmt.Sprint(p["message_thread_id"]))
	id, _ := strconv.Atoi(fmt.Sprint(p["message_id"]))
	text, _ := p["text"].(string)
	if method == "createForumTopic" {
		name, _ := p["name"].(string)
		if !strings.HasPrefix(name, run) {
			return nil, telegram.ErrRejected
		}
		root, err := helpers.CreateForumTopic(b, forum, name)
		if err != nil || root <= 0 {
			return nil, telegram.ErrRejected
		}
		topics.Store(root, true)
		return map[string]any{"message_thread_id": root, "name": name}, nil
	}
	if !owned(forum, topic) {
		return nil, telegram.ErrRejected
	}
	peer, err := b.ResolvePeer(ctx, forum)
	if err != nil {
		return nil, err
	}
	switch method {
	case "closeForumTopic":
		req := &tg.MessagesEditForumTopicRequest{Peer: peer, TopicID: topic}
		req.SetClosed(true)
		_, err = b.MessagesEditForumTopic(ctx, req)
		return err == nil, err
	case "deleteForumTopic":
		for {
			a, err := b.MessagesDeleteTopicHistory(ctx, &tg.MessagesDeleteTopicHistoryRequest{Peer: peer, TopMsgID: topic})
			if err != nil && !tgerr.Is(err, "TOPIC_ID_INVALID") {
				return nil, err
			}
			if err != nil || a.Offset == 0 {
				break
			}
		}
		for attempt := 0; attempt < 20; attempt++ {
			result, e := b.MessagesGetForumTopicsByID(ctx, &tg.MessagesGetForumTopicsByIDRequest{Peer: peer, Topics: []int{topic}})
			if e == nil {
				for _, t := range result.Topics {
					if deleted, ok := t.(*tg.ForumTopicDeleted); ok && deleted.ID == topic && b.MessageAbsent(ctx, forum, topic) {
						topics.Delete(topic)
						return true, nil
					}
				}
			}
			if err := telegram.WaitUntil(ctx, time.Now().Add(250*time.Millisecond)); err != nil {
				return nil, err
			}
		}
		return nil, telegram.ErrMessageMissing
	case "editMessageText", "readMessage":
		before, e := b.ReadMessage(ctx, forum, id, 0)
		if e != nil || testTopic(before) != topic {
			return nil, telegram.ErrMessageMissing
		}
		if method == "readMessage" {
			return telegram.MessageFields(before), nil
		}
		if method == "editMessageText" {
			if err = b.Edit(ctx, forum, &tg.MessagesEditMessageRequest{ID: id, Message: text}); err != nil && !tgerr.Is(err, "MESSAGE_NOT_MODIFIED") {
				return nil, err
			}
		}
	case "sendMessage", "sendDocument", "sendVoice", "sendPhoto":
		payload := telegram.Payload{Text: text, NoFloat: true}
		var src io.Reader
		if method != "sendMessage" {
			key := strings.ToLower(strings.TrimPrefix(method, "send"))
			f, header, e := r.FormFile(key)
			if e != nil {
				return nil, e
			}
			defer f.Close()
			src = f
			payload.FileName = header.Filename
			payload.Photo = key == "photo"
			payload.Voice = key == "voice"
			payload.Text, _ = p["caption"].(string)
		}
		random, err := b.Prepare(ctx, telegram.PendingSend{ChatID: forum, TopicID: topic, Payload: payload, MediaLimit: 50 << 20}, src)
		if err != nil {
			return nil, err
		}
		id, err = b.SendPrepared(ctx, random)
		if err != nil {
			return nil, err
		}
		if err = b.Finish(ctx, random, id); err != nil {
			return nil, err
		}
	default:
		return nil, telegram.ErrRejected
	}
	m, err := b.ReadMessage(ctx, forum, id, 0)
	if err != nil || testTopic(m) != topic {
		return nil, telegram.ErrMessageMissing
	}
	sources.Store(stores.MessageKey(forum, id), m)
	result := telegram.MessageFields(m)
	if m.Media != nil {
		ref, e := telegram.MediaID(m)
		if e != nil {
			return nil, e
		}
		value, e := fileid.EncodeFileID(ref)
		if e != nil {
			return nil, e
		}
		file := map[string]any{"file_id": value}
		result["caption"] = m.Message
		if doc, ok := m.Media.(*tg.MessageMediaDocument); ok {
			if document, ok := doc.Document.(*tg.Document); ok {
				for _, a := range document.Attributes {
					if f, ok := a.(*tg.DocumentAttributeFilename); ok {
						file["file_name"] = f.FileName
					}
				}
			}
		}
		switch m.Media.(type) {
		case *tg.MessageMediaPhoto:
			result["photo"] = []any{file}
		case *tg.MessageMediaDocument:
			if method == "sendVoice" {
				result["voice"] = file
			} else {
				result["document"] = file
			}
		}
	}
	return result, nil
}
