package api

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"

	"github.com/Seraphli/tg-cli/cmd/helpers"
	"github.com/Seraphli/tg-cli/cmd/stores"
	"github.com/Seraphli/tg-cli/cmd/types"
	"github.com/Seraphli/tg-cli/internal/logger"
	"github.com/Seraphli/tg-cli/internal/telegram"
)

func registerFile(mux *http.ServeMux, bs *types.BotState) {
	bot := bs.Bot
	mux.HandleFunc("/file/send", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			FilePath   string `json:"file_path"`
			Caption    string `json:"caption"`
			TmuxTarget string `json:"tmux_target"`
			CWD        string `json:"cwd"`
			Async      bool   `json:"async"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			logger.Info("[File] rejected: invalid request body")
			w.Header().Set("Content-Type", "application/json")
			json.NewEncoder(w).Encode(map[string]any{"ok": false, "error": "invalid request"})
			return
		}
		info, err := os.Stat(req.FilePath)
		if err != nil {
			logger.Info(fmt.Sprintf("[File] rejected: %s — file not found", req.FilePath))
			w.Header().Set("Content-Type", "application/json")
			json.NewEncoder(w).Encode(map[string]any{"ok": false, "error": fmt.Sprintf("file not found: %s", req.FilePath)})
			return
		}
		if !info.Mode().IsRegular() {
			logger.Info(fmt.Sprintf("[File] rejected: %s — not a regular file", req.FilePath))
			w.Header().Set("Content-Type", "application/json")
			json.NewEncoder(w).Encode(map[string]any{"ok": false, "error": "not a regular file"})
			return
		}
		if info.Size() > 50*1024*1024 {
			logger.Info(fmt.Sprintf("[File] rejected: %s — too large (%d bytes, max 50MB)", req.FilePath, info.Size()))
			w.Header().Set("Content-Type", "application/json")
			json.NewEncoder(w).Encode(map[string]any{"ok": false, "error": fmt.Sprintf("file too large: %d bytes (max 50MB for Telegram)", info.Size())})
			return
		}
		var sid string
		var session *stores.SessionInfo
		var routeError string
		if req.TmuxTarget != "" {
			sid, session = bs.SessionState.LookupTarget(req.TmuxTarget)
			if session == nil {
				routeError = fmt.Sprintf("no session found for target %s", req.TmuxTarget)
			}
		} else {
			var ambiguous bool
			sid, session, ambiguous = bs.SessionState.FindUniqueByCWD(req.CWD)
			if ambiguous {
				routeError = fmt.Sprintf("multiple sessions match cwd: %s", req.CWD)
			}
		}
		if routeError != "" {
			logger.Info(fmt.Sprintf("[File] rejected: %s — %s", req.FilePath, routeError))
			w.Header().Set("Content-Type", "application/json")
			json.NewEncoder(w).Encode(map[string]any{"ok": false, "error": routeError})
			return
		}
		chatID, topicID := helpers.ResolveSessionChat(bs.SessionState, sid, session)
		if chatID == 0 {
			logger.Info(fmt.Sprintf("[File] rejected: %s — no target chat resolved", req.FilePath))
			w.Header().Set("Content-Type", "application/json")
			json.NewEncoder(w).Encode(map[string]any{"ok": false, "error": "no target chat resolved"})
			return
		}
		w.Header().Set("Content-Type", "application/json")
		fileName := filepath.Base(req.FilePath)
		src, err := os.Open(req.FilePath)
		if err != nil {
			json.NewEncoder(w).Encode(map[string]any{"ok": false, "error": "cannot open file"})
			return
		}
		opened, e := src.Stat()
		if e != nil || !opened.Mode().IsRegular() || !os.SameFile(info, opened) {
			src.Close()
			json.NewEncoder(w).Encode(map[string]any{"ok": false, "error": "file changed"})
			return
		}
		ext := strings.ToLower(filepath.Ext(fileName))
		photo := ext == ".jpg" || ext == ".jpeg" || ext == ".png" || ext == ".gif" || ext == ".webp"
		id, err := bot.Prepare(r.Context(), telegram.PendingSend{ChatID: chatID, TopicID: topicID, MediaLimit: 50 << 20, Payload: telegram.Payload{FileName: fileName, Photo: photo, Text: req.Caption}}, src)
		src.Close()
		if err != nil {
			json.NewEncoder(w).Encode(map[string]any{"ok": false, "error": "cannot stage file"})
			return
		}
		if req.Async {
			bot.SendAsync(func() {
				_, err := helpers.SendPrepared(bot, id, nil)
				var pending *telegram.PendingError
				if err != nil && !errors.As(err, &pending) {
					logger.Error(fmt.Sprintf("Telegram file send failed chat=%d", chatID))
					helpers.RetrySend(bot, chatID, fmt.Sprintf("❌ send-file failed: %s", fileName), helpers.SendOpts{TopicID: topicID})
				}
			})
			json.NewEncoder(w).Encode(map[string]any{"ok": true, "message": fmt.Sprintf("queued: %s", fileName)})
			return
		}
		if _, err := helpers.SendPrepared(bot, id, nil); err != nil {
			reason := "telegram send failed"
			if errors.As(err, new(*telegram.PendingError)) {
				reason = "telegram delivery pending"
			}
			json.NewEncoder(w).Encode(map[string]any{"ok": false, "error": reason})
			return
		}
		json.NewEncoder(w).Encode(map[string]any{"ok": true, "message": fmt.Sprintf("File sent: %s", fileName)})
	})
}
