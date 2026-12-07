package api

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/Seraphli/tg-cli/cmd/helpers"
	"github.com/Seraphli/tg-cli/cmd/stores"
	"github.com/Seraphli/tg-cli/cmd/types"
	"github.com/Seraphli/tg-cli/internal/config"
	"github.com/Seraphli/tg-cli/internal/injector"
	"github.com/Seraphli/tg-cli/internal/notify"
	"github.com/Seraphli/tg-cli/internal/tgfake"
)

// TestSessionSendResult covers the four /session/send inject-outcome branches: a nil error and the
// two post-paste "text reached the pane" sentinels are SOFT (200 + delivery status + notify), while
// any other error is HARD (500 + no notify).
func TestSessionSendResult(t *testing.T) {
	tests := []struct {
		name         string
		injErr       error
		wantStatus   int
		wantDelivery string
		wantNotify   bool
	}{
		{"nil success", nil, http.StatusOK, "", true},
		{"inject not confirmed", fmt.Errorf("%w for target=x", helpers.ErrInjectNotConfirmed), http.StatusOK, "unconfirmed", true},
		{"submit after paste", fmt.Errorf("%w: tmux fail", injector.ErrSubmitAfterPaste), http.StatusOK, "submit_failed", true},
		{"hard pre-delivery error", errors.New("parse target failed"), http.StatusInternalServerError, "", false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			status, delivery, doNotify := sessionSendResult(tc.injErr)
			if status != tc.wantStatus || delivery != tc.wantDelivery || doNotify != tc.wantNotify {
				t.Errorf("sessionSendResult(%v) = (%d, %q, %v), want (%d, %q, %v)", tc.injErr, status, delivery, doNotify, tc.wantStatus, tc.wantDelivery, tc.wantNotify)
			}
		})
	}
}

// TestSessionSendBody: delivery_status is omitted when empty (normal-path body byte-identical to the
// historical {"ok":true}) and carried otherwise.
func TestSessionSendBody(t *testing.T) {
	if got := sessionSendBody(""); got != `{"ok":true}` {
		t.Errorf(`sessionSendBody("") = %s, want {"ok":true}`, got)
	}
	if got := sessionSendBody("unconfirmed"); got != `{"ok":true,"delivery_status":"unconfirmed"}` {
		t.Errorf("sessionSendBody(unconfirmed) = %s", got)
	}
	if got := sessionSendBody("submit_failed"); got != `{"ok":true,"delivery_status":"submit_failed"}` {
		t.Errorf("sessionSendBody(submit_failed) = %s", got)
	}
}

// TestSessionSendWatchSkipDecision verifies the CLI --watch skip rule end-to-end from the server body
// builder: sessionSendBody's output decodes to the delivery_status the CLI reads, and a non-empty
// status is exactly when the CLI skips --watch (a soft-delivery command emits no events).
func TestSessionSendWatchSkipDecision(t *testing.T) {
	for _, ds := range []string{"", "unconfirmed", "submit_failed"} {
		body := sessionSendBody(ds)
		var res struct {
			DeliveryStatus string `json:"delivery_status"`
		}
		if err := json.Unmarshal([]byte(body), &res); err != nil {
			t.Fatalf("decode %q: %v", body, err)
		}
		if res.DeliveryStatus != ds {
			t.Errorf("decoded delivery_status = %q, want %q", res.DeliveryStatus, ds)
		}
		skipWatch := res.DeliveryStatus != "" // the CLI's --watch skip rule
		if skipWatch != (ds != "") {
			t.Errorf("skipWatch for %q = %v, want %v", ds, skipWatch, ds != "")
		}
	}
}

func TestSessionSendNotificationFallback(t *testing.T) {
	const name, chatID, msgID = "session-receiver", 1, 9001
	for _, tc := range []struct {
		name, from, text string
		richMax          int
	}{
		{
			name: "long sender", from: strings.Repeat("<&>🙂", 1100) + "sender-tail",
			text: "terminal body **unchanged** <&>", richMax: 200,
		},
		{
			name: "paired pages", from: "sender<&>", richMax: 300,
			text: "first " + strings.Repeat("甲", 140) + "\n\nsecond " + strings.Repeat("乙", 140) +
				"\n\nlast " + strings.Repeat("丙", 140),
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			setPaginationConfig(t, tc.richMax, 0)
			target, keys := startSessionSendRecorder(t)
			tg := tgfake.New(t)
			tg.On("sendRichMessage", func(map[string]interface{}) tgfake.Reply {
				return tgfake.Reply{Err: "Bad Request: chat does not support rich messages"}
			})
			bs := &types.BotState{
				Bot: tg.Bot(t), SessionState: stores.NewSessionStateStore(t.TempDir()),
				SessionEvents: stores.NewSessionEventStore(), MessageQueue: stores.NewSessionEventStore(),
				PendingWait: stores.NewPendingWaitStore(), InjectConfirm: stores.NewInjectConfirmStore(),
				StopCooldown: stores.NewStopCooldownStore(), HookRunning: stores.NewHookRunningStateStore(),
				Pages: stores.NewPageCacheStore(),
			}
			bs.SessionState.Add("api-send", target, t.TempDir(), "")
			bs.SessionState.SetName("api-send", name)
			if err := config.SaveRoutes(config.Routes{NameRouteMap: map[string]config.NameRoute{name: {ChatID: chatID}}}); err != nil {
				t.Fatal(err)
			}
			mux := http.NewServeMux()
			registerSession(mux, bs)
			registerPagination(mux, bs)

			req, err := json.Marshal(map[string]string{"name": name, "from": tc.from, "text": tc.text})
			if err != nil {
				t.Fatal(err)
			}
			w := httptest.NewRecorder()
			mux.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/session/send", bytes.NewReader(req)))
			if w.Code != http.StatusOK || w.Body.String() != `{"ok":true,"delivery_status":"submit_failed"}` {
				t.Fatalf("POST /session/send = %d %s", w.Code, w.Body)
			}
			wantKeys := fmt.Sprintf("\x15---\n💬 Message from agent [%s]\n---\n%s", tc.from, tc.text)
			if data, err := os.ReadFile(keys); err != nil || string(data) != wantKeys {
				t.Fatalf("terminal received %d bytes, want %d original bytes; read error: %v", len(data), len(wantKeys), err)
			}

			calls := tg.Calls()
			if len(calls) != 2 || calls[0].Method != "sendRichMessage" || calls[1].Method != "sendMessage" {
				t.Fatalf("initial requests = %v, want a rich attempt and an HTML fallback", tg.Methods())
			}
			first, _ := calls[1].Params["text"].(string)
			if calls[1].Params["parse_mode"] != "HTML" || helpers.CheckLegacyPageHTML(first) != nil ||
				!strings.Contains(first, "submit failed (likely not executed)") {
				t.Fatal("initial fallback lost its bounded HTML or the delivered status")
			}
			entry, ok := bs.Pages.Get(chatID, msgID)
			if tc.name == "long sender" {
				rich, _ := calls[0].Params["rich_message"].(map[string]interface{})
				want := "💬 CLI Send from " + strings.Repeat("&lt;&amp;&gt;🙂", 32) +
					"...: message too large to render ⚠️ submit failed (likely not executed)"
				if first != want || rich["html"] != want || ok || calls[1].Params["reply_markup"] != nil {
					t.Fatal("oversized sender fallback lost the escaped display name, status, or single-page format")
				}
				return
			}

			if !ok || entry.Rich || entry.CurrentPage != 1 || entry.DeliveryStatus != "submit_failed" ||
				len(entry.LegacyChunks) < 2 || len(entry.LegacyChunks) != len(entry.Chunks) ||
				!strings.HasSuffix(first, entry.LegacyChunks[0]) || !strings.Contains(first, "first ") ||
				calls[1].Params["reply_markup"] == nil {
				t.Fatal("initial fallback did not retain page 1, its markup, status, and paired bodies")
			}
			for _, page := range []int{2, len(entry.Chunks), 1} {
				start := len(tg.Calls())
				path := fmt.Sprintf("/callback?msg_id=%d&chat_id=%d&page=%d", msgID, chatID, page)
				if w := pageRequest(mux, path); w.Code != http.StatusOK {
					t.Fatalf("HTTP edit of page %d = %d %s", page, w.Code, w.Body)
				}
				edits := tg.Calls()[start:]
				if len(edits) != 1 || edits[0].Method != "editMessageText" || edits[0].Params["rich_message"] != nil {
					t.Fatalf("page %d did not edit directly as HTML", page)
				}
				p := edits[0].Params
				want := notify.BuildNotificationText(notify.NotificationData{
					Event: "SessionSend", SendFrom: tc.from, TmuxTarget: target, ContextUsedPct: -1,
					DeliveryStatus: "submit_failed", Page: page, TotalPages: len(entry.Chunks), Body: entry.LegacyChunks[page-1],
				})
				if p["parse_mode"] != "HTML" || p["text"] != want || p["reply_markup"] == nil {
					t.Fatalf("page %d lost its same-index fallback text, status, or keyboard", page)
				}
				if page == 1 && (p["text"] != first || !reflect.DeepEqual(p["reply_markup"], calls[1].Params["reply_markup"])) {
					t.Fatal("returning to page 1 changed the original body or keyboard")
				}
			}
		})
	}
}

func startSessionSendRecorder(t *testing.T) (target, keys string) {
	t.Helper()
	tmux, err := exec.LookPath("tmux")
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	socket, ready, keys := filepath.Join(dir, "tmux.sock"), filepath.Join(dir, "ready"), filepath.Join(dir, "keys")
	out, err := exec.Command(tmux, "-u", "-S", socket, "-f", "/dev/null", "new-session", "-d", "-P", "-F", "#{pane_id}",
		"sh", "-c", `stty raw -echo && : > "$1" && exec cat > "$2"`, "record-keys", ready, keys).CombinedOutput()
	if err != nil {
		t.Fatalf("start isolated session recorder: %v: %s", err, out)
	}
	t.Cleanup(func() { _ = exec.Command(tmux, "-S", socket, "kill-server").Run() })
	for deadline := time.Now().Add(time.Second); ; {
		if _, err := os.Stat(ready); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("session recorder did not become ready")
		}
		time.Sleep(10 * time.Millisecond)
	}

	// Make submit fail after a real paste so the handler reports its soft delivery status.
	const wrapper = `#!/bin/sh
case " $* " in
    *" send-keys "*" C-m ") exit 21 ;;
esac
exec "$TG_CLI_TEST_REAL_TMUX" "$@"
`
	if err := os.WriteFile(filepath.Join(dir, "tmux"), []byte(wrapper), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("TG_CLI_TEST_REAL_TMUX", tmux)
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	return injector.FormatTarget(injector.TmuxTarget{PaneID: strings.TrimSpace(string(out)), Socket: socket}), keys
}
