package api

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/Seraphli/tg-cli/cmd/stores"
	"github.com/Seraphli/tg-cli/cmd/types"
	"github.com/Seraphli/tg-cli/internal/config"
	tele "gopkg.in/telebot.v3"
)

func TestFileSendRouting(t *testing.T) {
	const agy, unbound = "%3@/test/managed.sock", "%4@/test/managed.sock"
	const foreign, unknown = "%3@/test/foreign.sock", "%99@/test/managed.sock"
	const defaultChat, siblingChat = "-1001", "-1002"
	dir, oldConfigDir := t.TempDir(), config.ConfigDir
	config.ConfigDir = dir
	t.Cleanup(func() { config.ConfigDir = oldConfigDir })
	file, shared, unique := filepath.Join(dir, "document.txt"), filepath.Join(dir, "shared"), filepath.Join(dir, "sibling")
	if err := os.WriteFile(file, []byte("test document\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := config.SaveCredentials(config.Credentials{PairingAllow: config.PairingAllow{DefaultChatID: defaultChat}}); err != nil {
		t.Fatal(err)
	}
	if err := config.SaveRoutes(config.Routes{NameRouteMap: map[string]config.NameRoute{
		"agy": {ChatID: -1001, TopicID: 17}, "shared": {ChatID: -1002, TopicID: 18}, "sibling": {ChatID: -1002, TopicID: 21},
	}}); err != nil {
		t.Fatal(err)
	}
	sessions := stores.NewSessionStateStore(dir)
	sessions.Add("agy", agy, shared, "")
	sessions.SetBackend("agy", "agy")
	sessions.Add("unbound", unbound, dir, "")
	sessions.Add("shared", "%5@/test/managed.sock", shared, "")
	sessions.Add("sibling", "%6@/test/managed.sock", unique, "")
	for _, tc := range []struct {
		name, target, cwd, chat, thread, err string
		async                                bool
	}{
		{"default_topic", agy, unique, defaultChat, "17", "", false},
		{"unbound", unbound, unique, defaultChat, "", "", false},
		{"foreign_socket", foreign, "", "", "", "no session found for target " + foreign, true},
		{"unknown_target", unknown, unique, "", "", "no session found for target " + unknown, true},
		{"unique_cwd", "", unique, siblingChat, "21", "", false},
		{"no_matching_cwd", "", filepath.Join(dir, "unregistered"), defaultChat, "", "", false},
		{"ambiguous_cwd", "", shared, "", "", "multiple sessions match cwd: " + shared, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			uploads := make(chan [2]string, 4)
			telegram := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if filepath.Base(r.URL.Path) != "sendDocument" || r.ParseMultipartForm(1<<20) != nil {
					http.Error(w, "expected a multipart document upload", http.StatusBadRequest)
					return
				}
				defer r.MultipartForm.RemoveAll()
				uploads <- [2]string{r.FormValue("chat_id"), r.FormValue("message_thread_id")}
				io.WriteString(w, `{"ok":true,"result":{"message_id":1,"chat":{"id":1}}}`)
			}))
			defer telegram.Close()
			bot, err := tele.NewBot(tele.Settings{Token: "test", URL: telegram.URL, Client: telegram.Client(), Offline: true})
			if err != nil {
				t.Fatal(err)
			}
			mux := http.NewServeMux()
			registerFile(mux, &types.BotState{Bot: bot, SessionState: sessions})
			body, err := json.Marshal(map[string]any{"file_path": file, "tmux_target": tc.target, "cwd": tc.cwd, "async": tc.async})
			if err != nil {
				t.Fatal(err)
			}
			w := httptest.NewRecorder()
			mux.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/file/send", bytes.NewReader(body)))
			var result struct {
				OK    bool   `json:"ok"`
				Error string `json:"error"`
			}
			if err := json.Unmarshal(w.Body.Bytes(), &result); err != nil || w.Code != http.StatusOK || result.OK != (tc.err == "") || result.Error != tc.err {
				t.Fatalf("POST /file/send = %d %s, want error %q", w.Code, w.Body.String(), tc.err)
			}
			if tc.err != "" {
				select {
				case got := <-uploads:
					t.Fatalf("rejected file was uploaded to %v", got)
				case <-time.After(25 * time.Millisecond):
				}
			} else if len(uploads) != 1 {
				t.Fatalf("got %d uploads, want exactly one", len(uploads))
			} else if got, want := <-uploads, [2]string{tc.chat, tc.thread}; got != want {
				t.Fatalf("upload chat and topic = %v, want %v", got, want)
			}
		})
	}
}
