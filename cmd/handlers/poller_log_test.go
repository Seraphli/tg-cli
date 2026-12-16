package handlers

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Seraphli/tg-cli/cmd/types"
	"github.com/Seraphli/tg-cli/internal/logger"
	"github.com/Seraphli/tg-cli/internal/tgfake"
	"github.com/gotd/td/tg"
)

func TestIncomingUpdateLogged(t *testing.T) {
	path := filepath.Join(t.TempDir(), "recv.log")
	logger.Init(path, true)
	t.Cleanup(func() { logger.Init("", false) })
	b := tgfake.New(t).Bot(t)
	Register(&types.BotState{Bot: b})
	if err := b.Dispatcher.Handle(t.Context(), &tg.Updates{Updates: []tg.UpdateClass{&tg.UpdateNewMessage{Message: &tg.Message{Out: true}}, &tg.UpdateUserStatus{UserID: 27}}}); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(path)
	if err != nil || strings.Count(string(data), "TG recv ") != 2 {
		t.Fatalf("missing inbound records: %v %s", err, data)
	}
}
