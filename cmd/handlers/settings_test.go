package handlers

import (
	"strings"
	"testing"

	"github.com/Seraphli/tg-cli/cmd/helpers"
	"github.com/Seraphli/tg-cli/cmd/stores"
	"github.com/Seraphli/tg-cli/cmd/types"
	"github.com/gotd/td/tg"
)

func TestBuildSettingsTopMenu(t *testing.T) {
	menu := buildSettingsTopMenu()
	if len(menu.Rows) < 4 {
		t.Errorf("expected at least 4 rows, got %d", len(menu.Rows))
	}
	total := 0
	hasDel := false
	for _, row := range menu.Rows {
		total += len(row.Buttons)
		for _, btn := range row.Buttons {
			if buttonKey(btn) == "del" {
				hasDel = true
				continue
			}
			if buttonKey(btn) != "settings" {
				t.Errorf("expected Unique='settings' or 'del', got '%s'", buttonKey(btn))
			}
		}
	}
	if total < 8 {
		t.Errorf("expected at least 8 buttons, got %d", total)
	}
	if !hasDel {
		t.Error("expected a 'del' button in settings top menu")
	}
}

func TestAppendBackButton(t *testing.T) {
	menu := helpers.Keyboard(helpers.Row(helpers.Button("Test", "test", "data")))
	before := len(menu.Rows)
	appendBackButton(menu)
	after := len(menu.Rows)
	if after != before+1 {
		t.Errorf("expected %d rows after append, got %d", before+1, after)
	}
	lastRow := menu.Rows[after-1].Buttons
	if len(lastRow) != 2 {
		t.Fatalf("expected 2 buttons (Back + Delete), got %d", len(lastRow))
	}
	if lastRow[0].Text != "⬅️ Back" {
		t.Errorf("first button should be Back, got %q", lastRow[0].Text)
	}
	if buttonKey(lastRow[1]) != "del" {
		t.Errorf("second button should be del, got Unique=%q", buttonKey(lastRow[1]))
	}
}

func TestBuildPermSubMenu(t *testing.T) {
	menu := buildPermSubMenu("plan")
	found := false
	for _, row := range menu.Rows {
		for _, btn := range row.Buttons {
			if btn.Text == "✅ Plan" {
				found = true
			}
			if btn.Text == "✅ Default" {
				t.Error("Default should not have ✅ when current mode is plan")
			}
		}
	}
	if !found {
		t.Error("Plan button should have ✅ prefix")
	}
	menuAE := buildPermSubMenu("acceptEdits")
	foundAE := false
	for _, row := range menuAE.Rows {
		for _, btn := range row.Buttons {
			if btn.Text == "✅ Accept edits" {
				foundAE = true
			}
		}
	}
	if !foundAE {
		t.Error("Accept edits button should have ✅ prefix when mode is acceptEdits")
	}
}

func TestIsSettingsMenu(t *testing.T) {
	bs := &types.BotState{}
	if IsSettingsMenu(bs, 1, 123) {
		t.Error("should return false for untracked msg")
	}
	bs.SettingsMenuMsgs.Store(stores.MessageKey(1, 123), true)
	if !IsSettingsMenu(bs, 1, 123) {
		t.Error("should return true for tracked msg")
	}
}

func buttonKey(b tg.KeyboardInlineButton) string {
	key, _, _ := strings.Cut(string(b.Type.(*tg.InlineButtonTypeCallback).Data), "|")
	return strings.TrimPrefix(key, "\f")
}

func buttonPayload(b tg.KeyboardInlineButton) string {
	_, data, _ := strings.Cut(string(b.Type.(*tg.InlineButtonTypeCallback).Data), "|")
	return data
}
