package api

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/Seraphli/tg-cli/cmd/stores"
	"github.com/Seraphli/tg-cli/cmd/types"
)

func TestPermissionDecideAPIRejectsAGYAndAmbiguousMessage(t *testing.T) {
	bs := &types.BotState{PendingWait: stores.NewPendingWaitStore()}
	mux := http.NewServeMux()
	registerPermission(mux, bs)
	bs.PendingWait.Register(&stores.PendingWaitEntry{UUID: "agy", Backend: "agy", MsgID: 42, ChatID: -1001, ToolName: "Bash"})

	check := func() {
		t.Helper()
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/permission/decide?msg_id=42&decision=sAll", nil))
		if w.Code != http.StatusNotFound {
			t.Fatalf("permission API returned %d, want %d: %s", w.Code, http.StatusNotFound, w.Body)
		}
	}
	check()
	bs.PendingWait.Register(&stores.PendingWaitEntry{UUID: "cc", MsgID: 42, ChatID: -1002, ToolName: "Bash"})
	check()
	for _, id := range []string{"agy", "cc"} {
		if snapshot, _ := bs.PendingWait.GetSnapshot(id); snapshot.Resolved {
			t.Fatalf("local API resolved pending card %s", id)
		}
	}
}
