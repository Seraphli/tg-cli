package cmd

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/Seraphli/tg-cli/cmd/helpers"
	"github.com/Seraphli/tg-cli/internal/config"
	"github.com/Seraphli/tg-cli/internal/logger"
	"github.com/Seraphli/tg-cli/internal/telegram"
	"github.com/gotd/td/fileid"
)

// registerMailboxAPI registers mailbox HTTP endpoints on the given mux.
func registerMailboxAPI(mux *http.ServeMux, bs *BotState) {
	bot := bs.Bot
	// POST /mailbox/send — send a message from one agent to another (multipart form)
	mux.HandleFunc("/mailbox/send", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		// Parse multipart form (max 20MB)
		r.ParseMultipartForm(20 << 20)
		from := r.FormValue("from")
		to := r.FormValue("to")
		subject := r.FormValue("subject")
		text := r.FormValue("text")
		if from == "" || to == "" || text == "" {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusBadRequest)
			json.NewEncoder(w).Encode(map[string]any{"ok": false, "error": "from, to, text are required"})
			return
		}
		var attachment io.Reader
		var fileName string
		file, header, err := r.FormFile("file")
		if err == nil {
			defer file.Close()
			// Check file size (20MB limit)
			if header.Size > 20<<20 {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusBadRequest)
				json.NewEncoder(w).Encode(map[string]any{
					"ok":    false,
					"error": fmt.Sprintf("file too large: %d bytes (max 20MB)", header.Size),
				})
				return
			}
			attachment = file
			fileName = header.Filename
		}
		msgID := mailbox.send(bot, from, to, subject, text, attachment, fileName)
		if msgID == "" {
			http.Error(w, "mailbox write failed", 500)
			return
		}
		notification := mailboxSource{mailboxMessage: mailboxMessage{
			ID: msgID, From: from, To: to, Subject: subject, Text: text, Timestamp: time.Now(),
		}}
		// Send TG notification to target agent's chat
		targetInfo := bs.SessionState.FindByName(to)
		if targetInfo != nil {
			chat, topicID := helpers.ResolveChat(bs.SessionState, targetInfo.TmuxTarget)
			if chat != 0 {
				notification.firstLine = "📥 Mail Received"
				ids, _, err := sendMailboxChunks(bot, chat, notification, topicID)
				if err != nil && !errors.As(err, new(*telegram.PendingError)) {
					logger.Error("Mailbox receiver notification failed")
				} else if err == nil {
					logger.Info(fmt.Sprintf("Mailbox receiver notify id=%s chunks=%d", msgID, len(ids)))
				}
			}
		}
		// Notify sender's chat
		fromInfo := bs.SessionState.FindByName(from)
		if fromInfo != nil {
			fromChat, fromTopicID := helpers.ResolveChat(bs.SessionState, fromInfo.TmuxTarget)
			if fromChat != 0 {
				notification.firstLine = "📤 Mail Sent"
				ids, _, err := sendMailboxChunks(bot, fromChat, notification, fromTopicID)
				if err != nil && !errors.As(err, new(*telegram.PendingError)) {
					logger.Error("Mailbox sender notification failed")
				} else if err == nil {
					logger.Info(fmt.Sprintf("Mailbox sender notify id=%s chunks=%d", msgID, len(ids)))
				}
			}
		}
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]any{"ok": true, "id": msgID})
	})

	// GET /mailbox/receive?name=<name> — long-poll for all unread messages
	mux.HandleFunc("/mailbox/receive", func(w http.ResponseWriter, r *http.Request) {
		name := r.URL.Query().Get("name")
		if name == "" {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusBadRequest)
			json.NewEncoder(w).Encode(map[string]any{"ok": false, "error": "name required"})
			return
		}
		ch := mailbox.receive(name)
		select {
		case msgs := <-ch:
			// Edit TG messages with read receipts
			mailboxRoutes, _ := config.LoadRoutes()
			for _, msg := range msgs {
				if editTGReadReceipt(bot, msg, mailboxRoutes.MailboxChatID) != nil {
					logger.Warn("Mailbox read receipt failed")
				}
			}

			logger.Info(fmt.Sprintf("Mailbox receive: name=%s count=%d", name, len(msgs)))
			w.Header().Set("Content-Type", "application/json")
			json.NewEncoder(w).Encode(map[string]any{"messages": msgs})
		case <-r.Context().Done():
			mailbox.cancelReceive(name, ch)
			// Abort the poll so upgrading clients retry the GET.
			if config.UpgradeFlagActive() {
				panic(http.ErrAbortHandler)
			}
			w.Header().Set("Content-Type", "application/json")
			json.NewEncoder(w).Encode(map[string]any{"ok": false, "error": "timeout"})
		}
	})

	// GET /mailbox/inbox?name=<name>&limit=<N> — list recent messages for an agent
	mux.HandleFunc("/mailbox/inbox", func(w http.ResponseWriter, r *http.Request) {
		name := r.URL.Query().Get("name")
		if name == "" {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusBadRequest)
			json.NewEncoder(w).Encode(map[string]any{"ok": false, "error": "name required"})
			return
		}
		limit := 20
		if lStr := r.URL.Query().Get("limit"); lStr != "" {
			if n, err := strconv.Atoi(lStr); err == nil && n > 0 {
				limit = n
			}
		}
		messages := mailbox.inbox(name, limit)
		if messages == nil {
			messages = []mailboxMessage{}
		}
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]any{"messages": messages})
	})

	// GET /mailbox/download?id=<msg_id> — download attachment by message ID
	mux.HandleFunc("/mailbox/download", func(w http.ResponseWriter, r *http.Request) {
		msgID := r.URL.Query().Get("id")
		if msgID == "" {
			http.Error(w, "id required", 400)
			return
		}
		mailbox.mu.RLock()
		var found *mailboxMessage
		entries, _ := os.ReadDir(mailbox.dir)
		for _, e := range entries {
			if !strings.HasSuffix(e.Name(), ".jsonl") {
				continue
			}
			f, err := os.Open(filepath.Join(mailbox.dir, e.Name()))
			if err != nil {
				continue
			}
			scanner := bufio.NewScanner(f)
			scanner.Buffer(make([]byte, 4<<20), 4<<20)
			for scanner.Scan() {
				var msg mailboxMessage
				if err := json.Unmarshal(scanner.Bytes(), &msg); err != nil {
					continue
				}
				if msg.ID == msgID {
					found = &msg
					break
				}
			}
			f.Close()
			if found != nil {
				break
			}
		}
		mailbox.mu.RUnlock()
		if found == nil {
			http.Error(w, "message not found", 404)
			return
		}
		if found.FileID == "" {
			http.Error(w, "no attachment", 404)
			return
		}
		id, err := fileid.DecodeFileID(found.FileID)
		if err != nil {
			http.Error(w, "invalid attachment reference", 500)
			return
		}
		var mid int
		if len(found.TGMsgIDs) > 0 {
			mid = found.TGMsgIDs[len(found.TGMsgIDs)-1]
		}
		dir, err := os.MkdirTemp("", "mail-download-")
		if err != nil {
			http.Error(w, "attachment storage unavailable", 500)
			return
		}
		defer os.RemoveAll(dir)
		path := filepath.Join(dir, "attachment")
		if bot.DownloadTo(r.Context(), id, found.FileChatID, mid, path) != nil {
			http.Error(w, "attachment download failed", 500)
			return
		}
		reader, err := os.Open(path)
		if err != nil {
			http.Error(w, "attachment unavailable", 500)
			return
		}
		defer reader.Close()
		// Stream file to response with original filename
		w.Header().Set("Content-Type", "application/octet-stream")
		w.Header().Set("Content-Disposition", fmt.Sprintf("attachment; filename=\"%s\"", found.FileName))
		io.Copy(w, reader)
	})
}
