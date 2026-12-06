package stores

import (
	"testing"
)

// TestPageEntry_RoundtripExtendedFields verifies the extended PageEntry fields
// (CLICommand, AgentName, Backend, ContextUsed*) are preserved through Store → Get.
// This guards against regression of Bug 1 where pagination callbacks rebuilt
// NotificationData without these fields, causing context% to reset to 0% on page turn.
func TestPageEntry_RoundtripExtendedFields(t *testing.T) {
	store := NewPageCacheStore()
	const chatID = 12345
	entry := &PageEntry{
		Chunks:            []string{"page1", "page2", "page3"},
		Event:             "ToolUse",
		Project:           "test-proj",
		CWD:               "/tmp/test",
		TmuxTarget:        "%42",
		CLICommand:        "claude --model sonnet",
		AgentName:         "worker",
		Backend:           "cc",
		ContextUsedPct:    42,
		ContextUsedTokens: 84000,
		ContextWindowSize: 200000,
	}
	store.Store(chatID, 101, "sess-abc", entry)
	got, ok := store.Get(chatID, 101)
	if !ok {
		t.Fatal("entry not found after Store")
	}
	if got.CLICommand != "claude --model sonnet" {
		t.Errorf("CLICommand: got %q, want %q", got.CLICommand, "claude --model sonnet")
	}
	if got.AgentName != "worker" {
		t.Errorf("AgentName: got %q, want %q", got.AgentName, "worker")
	}
	if got.Backend != "cc" {
		t.Errorf("Backend: got %q, want %q", got.Backend, "cc")
	}
	if got.ContextUsedPct != 42 {
		t.Errorf("ContextUsedPct: got %d, want 42", got.ContextUsedPct)
	}
	if got.ContextUsedTokens != 84000 {
		t.Errorf("ContextUsedTokens: got %d, want 84000", got.ContextUsedTokens)
	}
	if got.ContextWindowSize != 200000 {
		t.Errorf("ContextWindowSize: got %d, want 200000", got.ContextWindowSize)
	}
	if len(got.Chunks) != 3 || got.Chunks[1] != "page2" {
		t.Errorf("Chunks mismatch: %v", got.Chunks)
	}
}

func TestPageCacheSeparatesChatsWithSameMessageID(t *testing.T) {
	const chatA, chatB, msgID = -1001234567890, -1009876543210, 42
	store := NewPageCacheStore()
	first := &PageEntry{Chunks: []string{"first", "first page two"}, ChatID: chatB, SessionID: "old", CurrentPage: 1}
	store.Store(chatA, msgID, "session-a", first)
	store.Store(chatB, msgID, "session-b", &PageEntry{Chunks: []string{"second"}, CurrentPage: 1})

	pageA, ok := store.Get(chatA, msgID)
	if !ok || pageA == first || pageA.ChatID != chatA || pageA.SessionID != "session-a" || pageA.Chunks[0] != "first" {
		t.Fatalf("unexpected first chat snapshot: %+v", pageA)
	}
	if first.ChatID != chatB || first.SessionID != "old" {
		t.Fatalf("Store changed the caller's entry: %+v", first)
	}
	pageB, ok := store.Get(chatB, msgID)
	if !ok || pageB.ChatID != chatB || pageB.SessionID != "session-b" || pageB.Chunks[0] != "second" {
		t.Fatalf("unexpected second chat snapshot: %+v", pageB)
	}
	if store.UpdatePermissionPage(chatB, msgID, pageA, 2, nil) {
		t.Fatal("an approval snapshot from another chat updated this chat")
	}
	if !store.UpdatePermissionPage(chatA, msgID, pageA, 2, nil) {
		t.Fatal("failed to update the approval snapshot in its own chat")
	}
	if current, _ := store.Get(chatA, msgID); current.CurrentPage != 2 || pageA.CurrentPage != 1 {
		t.Fatal("update did not publish a separate snapshot for the first chat")
	}
	if current, _ := store.Get(chatB, msgID); current != pageB || current.CurrentPage != 1 {
		t.Fatal("first chat update changed the second chat")
	}

	store.CleanupSession("session-a")
	if _, ok := store.Get(chatA, msgID); ok {
		t.Fatal("first session's page survived cleanup")
	}
	if current, _ := store.Get(chatB, msgID); current != pageB {
		t.Fatal("first session cleanup removed the second chat's page")
	}
	store.CleanupSession("session-b")
	if _, ok := store.Get(chatB, msgID); ok {
		t.Fatal("second session's page survived cleanup")
	}
}

func TestPageCacheCleanupPreservesReassignedMessage(t *testing.T) {
	const chatID, msgID = -1001234567890, 17
	store := NewPageCacheStore()
	store.Store(chatID, msgID, "old", &PageEntry{Event: "PermissionRequest"})
	prev, _ := store.Get(chatID, msgID)
	store.Store(chatID, msgID, "new", &PageEntry{Event: "Usage"})

	if store.UpdatePermissionPage(chatID, msgID, prev, 2, nil) {
		t.Fatal("an old approval snapshot updated the reassigned page")
	}
	store.CleanupSession("old")
	if current, ok := store.Get(chatID, msgID); !ok || current.SessionID != "new" {
		t.Fatalf("old session cleanup removed the reassigned page: %+v", current)
	}
	store.CleanupSession("new")
	if _, ok := store.Get(chatID, msgID); ok {
		t.Fatal("current session cleanup did not remove the reassigned page")
	}
}

func TestPageCacheDoesNotStoreZeroCoordinates(t *testing.T) {
	store := NewPageCacheStore()
	store.Store(0, 17, "", &PageEntry{})
	store.Store(-1001234567890, 0, "", &PageEntry{})
	if _, ok := store.Get(0, 17); ok {
		t.Fatal("page registered with a zero chat ID")
	}
	if _, ok := store.Get(-1001234567890, 0); ok {
		t.Fatal("page registered with a zero message ID")
	}
}
