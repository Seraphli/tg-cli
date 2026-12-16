package api

import (
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strconv"

	"github.com/Seraphli/tg-cli/cmd/handlers"
	"github.com/Seraphli/tg-cli/cmd/helpers"
	"github.com/Seraphli/tg-cli/cmd/stores"
	"github.com/Seraphli/tg-cli/cmd/types"
	"github.com/Seraphli/tg-cli/internal/logger"
	"github.com/Seraphli/tg-cli/internal/telegram"
	"github.com/gotd/td/tg"
)

func lookupPageEntry(w http.ResponseWriter, r *http.Request, pages *stores.PageCacheStore, msgID int) *stores.PageEntry {
	var entry *stores.PageEntry
	query, err := url.ParseQuery(r.URL.RawQuery)
	if err != nil {
		http.Error(w, "invalid query", http.StatusBadRequest)
		return nil
	}
	if query.Has("chat_id") {
		chatID, err := strconv.ParseInt(query.Get("chat_id"), 10, 64)
		if err != nil || chatID == 0 {
			http.Error(w, "invalid chat_id", http.StatusBadRequest)
			return nil
		}
		entry, _ = pages.Get(chatID, msgID)
	} else {
		var ambiguous bool
		entry, ambiguous = pages.FindUniqueMessage(msgID)
		if ambiguous {
			http.Error(w, "ambiguous msg_id: chat_id is required", http.StatusConflict)
			return nil
		}
	}
	if entry == nil {
		http.Error(w, "page entry not found", http.StatusNotFound)
	}
	return entry
}

func registerPagination(mux *http.ServeMux, bs *types.BotState) {
	mux.HandleFunc("/callback", func(w http.ResponseWriter, r *http.Request) {
		msgIDStr := r.URL.Query().Get("msg_id")
		pageStr := r.URL.Query().Get("page")
		msgID, err := strconv.Atoi(msgIDStr)
		if err != nil {
			http.Error(w, "invalid msg_id", 400)
			return
		}
		pageNum, err := strconv.Atoi(pageStr)
		if err != nil {
			http.Error(w, "invalid page", 400)
			return
		}
		entry := lookupPageEntry(w, r, bs.Pages, msgID)
		if entry == nil {
			return
		}
		msg := telegram.MessageAt(entry.ChatID, msgID)
		if entry.TopicID > 0 {
			msg.ReplyTo = &tg.MessageReplyHeader{ForumTopic: true, ReplyToMsgID: entry.TopicID}
		}
		err = handlers.EditPage(bs, msg, entry, pageNum)
		switch {
		case errors.Is(err, handlers.ErrPageExpired), errors.Is(err, helpers.ErrPermissionPageExpired):
			http.Error(w, "page entry not found", http.StatusNotFound)
			return
		case errors.Is(err, handlers.ErrPageOutOfRange):
			http.Error(w, "page out of range", http.StatusBadRequest)
			return
		case err != nil:
			logger.Error(fmt.Sprintf("Callback edit failed: %v", err))
			http.Error(w, "edit failed: "+err.Error(), http.StatusInternalServerError)
			return
		}
		logger.Info(fmt.Sprintf("Callback page turn: msg_id=%d page=%d/%d cli=%q context_pct=%d agent=%q", msgID, pageNum, len(entry.Chunks), entry.CLICommand, entry.ContextUsedPct, entry.AgentName))
		w.WriteHeader(200)
		w.Write([]byte("OK"))
	})
}
