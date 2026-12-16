package helpers

import (
	"strings"
	"testing"

	"github.com/Seraphli/tg-cli/internal/telegram"
	"github.com/Seraphli/tg-cli/internal/tgfake"
)

func richFallbackServer(t *testing.T, legacyText *string, okMsgID int) *tgfake.Server {
	srv := tgfake.New(t)
	for _, m := range []string{"sendMessage", "sendRichMessage", "editMessageText"} {
		srv.On(m, func(p map[string]any) tgfake.Reply {
			if p["rich_message"] != nil {
				return tgfake.Reply{Err: "RICH_MESSAGE_INVALID"}
			}
			*legacyText = p["text"].(string)
			return tgfake.Sent(okMsgID)
		})
	}
	return srv
}

// notificationHeader is a rich header that CollapseSessionMeta wraps in <details> and RichifyNewlines
// turns into <br> — so the transformed rich html carries <details>/<br>, but originalHTML must not.
const notificationHeader = "✅ Task Completed\n📂 /path\n📟 %1@s\n🖥 claude"

// E1b (EDIT — the reachable path): RetryFreezeEditRich delegates to RetryEditRich with NO LegacyHTML.
// On a rich 400 the legacy edit must use the PRE-transform html (no <details>, no <br>), else
// parse_mode=HTML would reject it and the fallback 400s too.
func TestRetryEditRich_EmptyLegacy_FallbackUsesOriginalHTML(t *testing.T) {
	var legacyText string
	srv := richFallbackServer(t, &legacyText, 99)

	bot := srv.Bot(t)
	msg := telegram.MessageAt(1, 10)
	markup := Keyboard(Row(Button("OK", "ok")))

	if err := RetryFreezeEditRich(bot, msg, notificationHeader, markup); err != nil {
		t.Fatalf("RetryFreezeEditRich returned error: %v", err)
	}
	if strings.Contains(legacyText, "<details>") || strings.Contains(legacyText, "<br>") {
		t.Errorf("legacy edit fallback contains <details>/<br> (invalid for parse_mode=HTML): %q", legacyText)
	}
	if legacyText != notificationHeader {
		t.Errorf("legacy edit fallback should be the original pre-transform html; got %q want %q", legacyText, notificationHeader)
	}
}

// E1b (SEND): same guarantee for RetrySendRich with empty LegacyHTML.
func TestRetrySendRich_EmptyLegacy_FallbackUsesOriginalHTML(t *testing.T) {
	var legacyText string
	srv := richFallbackServer(t, &legacyText, 88)

	bot := srv.Bot(t)

	if _, err := RetrySendRich(bot, int64(1), notificationHeader, RichSendOpts{}); err != nil {
		t.Fatalf("RetrySendRich returned error: %v", err)
	}
	if strings.Contains(legacyText, "<details>") || strings.Contains(legacyText, "<br>") {
		t.Errorf("legacy send fallback contains <details>/<br>: %q", legacyText)
	}
	if legacyText != notificationHeader {
		t.Errorf("legacy send fallback should be the original pre-transform html; got %q want %q", legacyText, notificationHeader)
	}
}
