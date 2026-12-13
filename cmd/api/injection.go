package api

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"

	"github.com/Seraphli/tg-cli/cmd/handlers"
	"github.com/Seraphli/tg-cli/cmd/helpers"
	"github.com/Seraphli/tg-cli/cmd/stores"
	"github.com/Seraphli/tg-cli/cmd/types"
	"github.com/Seraphli/tg-cli/internal/injector"
	"github.com/Seraphli/tg-cli/internal/logger"
)

// resolveRequestTarget keeps pane operations and state lookups on the same target.
func resolveRequestTarget(sessions *stores.SessionStateStore, target injector.TmuxTarget) injector.TmuxTarget {
	if target.Socket != "" && strings.HasPrefix(target.PaneID, "%") {
		return target
	}
	if target.Socket == "" {
		_, info := sessions.LookupTarget(target.PaneID)
		if info != nil {
			if registered, err := injector.ParseTarget(info.TmuxTarget); err == nil {
				return registered
			}
		}
	}
	if resolved, err := injector.ResolvePaneTarget(target); err == nil {
		return resolved
	}
	return target
}

func registerInjection(mux *http.ServeMux, bs *types.BotState) {
	mux.HandleFunc("/inject", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "POST required", http.StatusMethodNotAllowed)
			return
		}
		var req struct {
			Target string `json:"target"`
			Text   string `json:"text"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		target, err := injector.ParseTarget(req.Target)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		target = resolveRequestTarget(bs.SessionState, target)
		if !injector.SessionExists(target) {
			http.Error(w, "session not found", http.StatusNotFound)
			return
		}
		tmuxTarget := injector.FormatTarget(target)
		logger.Info(fmt.Sprintf("Inject API: target=%s text=%s", tmuxTarget, req.Text))
		if helpers.IsAGYCompactCommand(req.Text) && helpers.IsAGYTarget(bs.SessionState, tmuxTarget) {
			err = helpers.SafeInjectText(buildSafeInjectParams(bs), tmuxTarget, req.Text)
		} else {
			err = helpers.QueuedInject(bs.SessionEvents, bs.SessionState, target, req.Text)
		}
		if err != nil {
			logger.Error(fmt.Sprintf("Inject API failed: %v", err))
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(`{"ok":true}`))
	})
	mux.HandleFunc("/inject/message", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "POST required", http.StatusMethodNotAllowed)
			return
		}
		var req struct {
			Target    string `json:"target"`
			Text      string `json:"text"`
			ImagePath string `json:"imagePath"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		target, err := injector.ParseTarget(req.Target)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		target = resolveRequestTarget(bs.SessionState, target)
		if !injector.SessionExists(target) {
			http.Error(w, "session not found", http.StatusNotFound)
			return
		}
		tmuxStr := injector.FormatTarget(target)
		logger.Info(fmt.Sprintf("Inject message API: target=%s text=%s image=%s", tmuxStr, req.Text, req.ImagePath))
		var paths []string
		if req.ImagePath != "" {
			paths = []string{req.ImagePath}
		}
		if err := handlers.InjectMessage(bs, tmuxStr, req.Text, paths); err != nil {
			logger.Error(fmt.Sprintf("Inject message API failed: %v", err))
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(`{"ok":true}`))
	})
	mux.HandleFunc("/capture", func(w http.ResponseWriter, r *http.Request) {
		target := r.URL.Query().Get("target")
		if target == "" {
			http.Error(w, "target required", http.StatusBadRequest)
			return
		}
		t, err := injector.ParseTarget(target)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		if !injector.SessionExists(t) {
			http.Error(w, "session not found", http.StatusNotFound)
			return
		}
		content, err := injector.CapturePane(t)
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]string{"content": content})
	})
	mux.HandleFunc("/inject/queue-status", func(w http.ResponseWriter, r *http.Request) {
		status := bs.InjectQueue.QueueStatus()
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]interface{}{"queues": status})
	})

	mux.HandleFunc("/escape", func(w http.ResponseWriter, r *http.Request) {
		target := r.URL.Query().Get("target")
		if target == "" {
			http.Error(w, "target required", http.StatusBadRequest)
			return
		}
		t, err := injector.ParseTarget(target)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		if !injector.SessionExists(t) {
			http.Error(w, "session not found", http.StatusNotFound)
			return
		}
		if err := injector.SendKeys(t, "Escape"); err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]string{"status": "ok"})
	})
}
