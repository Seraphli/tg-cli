package hooks

import (
	"testing"

	"github.com/Seraphli/tg-cli/cmd/helpers"
	"github.com/Seraphli/tg-cli/cmd/stores"
	"github.com/Seraphli/tg-cli/cmd/types"
)

func TestCCDisplayPromptRuntime(t *testing.T) {
	bs := &types.BotState{SessionState: stores.NewSessionStateStore(t.TempDir()), Streams: stores.NewStreamStore(),
		MessageQueue: stores.NewSessionEventStore(), CompactTools: stores.NewCompactToolStore()}
	bs.SessionState.Add("cc-session", "%3", "/work", "")
	cb := Callbacks{ResolveChat: func(*types.BotState, string) (int64, int) { return 1, 0 }}
	p := helpers.HookPayload{Backend: "cc", SessionID: "cc-session", Delta: "Checking the files."}
	for _, turn := range []struct{ prompt, mode, want string }{{"first", `"bypassPermissions"`, "bypass"}, {"next", "", ""}} {
		p.PromptID, p.PermissionMode = turn.prompt, []byte(turn.mode)
		handleUserPromptSubmit(bs, cb, &p)
		p.MessageID, p.PermissionMode = "reply-"+turn.prompt, nil
		handleMessageDisplay(bs, cb, &p, nil)
		entry := bs.Streams.Session(p.SessionID).Msgs[p.MessageID]
		if entry == nil || entry.Runtime.PermissionMode != turn.want {
			t.Fatalf("prompt %s expected mode %q, stream entry: %+v", turn.prompt, turn.want, entry)
		}
	}
}
