package stores

import (
	"sync"

	"github.com/Seraphli/tg-cli/internal/notify"
	"github.com/gotd/td/tg"
)

// CustomCmd represents a user-defined custom command.
type CustomCmd struct {
	Desc   string
	CCName string
}

// CCBuiltinCommands maps CC slash command names to descriptions.
var CCBuiltinCommands = map[string]string{
	"clear":          "Clear conversation history",
	"compact":        "Compact conversation",
	"config":         "Open config",
	"context":        "Visualize context usage",
	"copy":           "Copy last response to clipboard",
	"cost":           "Show token usage stats",
	"debug":          "Debug current session",
	"doctor":         "Check installation health",
	"exit":           "Exit REPL",
	"export":         "Export conversation to file",
	"fast":           "Toggle fast mode",
	"help":           "Show help",
	"init":           "Initialize project CLAUDE.md",
	"mcp":            "Manage MCP servers",
	"memory":         "Edit CLAUDE.md memory",
	"model":          "Switch AI model",
	"permissions":    "View/update permissions",
	"plan":           "Enter plan mode",
	"rename":         "Rename current session",
	"rewind":         "Go back to an earlier message (Claude Code, codex, pi)",
	"stats":          "Show usage stats",
	"status":         "Show status",
	"statusline":     "Configure status line",
	"tasks":          "List background tasks",
	"teleport":       "Resume remote session",
	"theme":          "Change color theme",
	"todos":          "List TODO items",
	"usage":          "Show plan usage limits",
	"vim":            "Toggle vim mode",
	"terminal_setup": "Configure terminal",
}

// PageSource preserves the original text and each page's exclusive UTF-8 byte end.
type PageSource struct {
	Raw  string
	Ends []int
}

// PageEntry holds the paginated content and metadata for a sent message.
type PageEntry struct {
	Chunks            []string // rich body chunks, or raw chunks for literal captures and forwards
	LegacyChunks      []string // legacy BODY chunks paired 1:1 with Chunks; empty = fall back to rich
	Event             string
	Project           string
	CWD               string
	TmuxTarget        string
	PermRows          []tg.KeyboardInlineButtonRow // extra keyboard rows, including permission controls
	RawMode           bool                         // true = plain text, no HTML parse mode
	Rich              bool                         // true = message was sent as rich (Bot API 10.1), false = legacy HTML
	ChatID            int64
	TopicID           int
	SessionID         string
	ToolName          string
	CLICommand        string
	AgentName         string
	Backend           string
	Runtime           notify.RuntimeInfo
	ContextUsedPct    int // -1 means no data
	ContextUsedTokens int
	ContextWindowSize int
	// Cron/SessionSend header fields for page-2 rebuild (Event=="Cron"/"SessionSend").
	CronJobID      string
	CronName       string
	CronNoHeader   bool
	SendFrom       string
	SendNoHeader   bool
	DeliveryStatus string      // SessionSend soft-delivery annotation: "" | "unconfirmed" | "submit_failed"
	Header         string      // non-empty = collapsible message; stores the header prefix (@ forward, pane capture, etc.)
	Collapsed      bool        // current collapse state
	CurrentPage    int         // last viewed page (1-based); used to restore on expand
	CollapsedText  string      // pane capture: the text shown while collapsed (header and last lines, HTML-escaped); "" = the first line of Header
	Source         *PageSource // immutable source and boundaries for format changes
}

// IsPermissionPage identifies the shared approval card among paginated messages.
func (e *PageEntry) IsPermissionPage() bool {
	return e.Event == "PermissionRequest"
}

// MatchesPermissionPage checks the coordinates that own an approval card.
func (e *PageEntry) MatchesPermissionPage(chatID int64, topicID int, sessionID string) bool {
	return e.IsPermissionPage() && e.ChatID == chatID && e.TopicID == topicID && e.SessionID == sessionID
}

// NewNotificationPageEntry preserves the metadata selected for the initial render.
func NewNotificationPageEntry(data notify.NotificationData, chunks []string, rich bool) *PageEntry {
	return &PageEntry{
		Chunks: chunks, Event: data.Event, Project: data.Project, CWD: data.CWD,
		TmuxTarget: data.TmuxTarget, Rich: rich, RawMode: !rich,
		ToolName: data.ToolName, CLICommand: data.CLICommand, AgentName: data.AgentName, Backend: data.Backend,
		ContextUsedPct: data.ContextUsedPct, ContextUsedTokens: data.ContextUsedTokens,
		ContextWindowSize: data.ContextWindowSize, Runtime: data.Runtime,
	}
}

type pageKey struct {
	chatID int64
	msgID  int
}

// MessageKey scopes an inline menu to its Telegram chat.
func MessageKey(chatID int64, msgID int) pageKey { return pageKey{chatID: chatID, msgID: msgID} }

// PageCacheStore stores paginated message entries indexed by Telegram chat and message ID.
type PageCacheStore struct {
	mu       sync.RWMutex
	entries  map[pageKey]*PageEntry
	sessions map[string][]pageKey
}

// NewPageCacheStore creates an empty PageCacheStore.
func NewPageCacheStore() *PageCacheStore {
	return &PageCacheStore{
		entries:  make(map[pageKey]*PageEntry),
		sessions: make(map[string][]pageKey),
	}
}

// Store publishes a snapshot for the given chat and message ID and optional session ID.
// Callers must leave rows, chunks and source immutable.
func (pc *PageCacheStore) Store(chatID int64, msgID int, sessionID string, entry *PageEntry) {
	if chatID == 0 || msgID == 0 {
		return
	}
	key := pageKey{chatID: chatID, msgID: msgID}
	snapshot := *entry
	snapshot.ChatID = chatID
	if sessionID != "" {
		snapshot.SessionID = sessionID
	}
	pc.mu.Lock()
	defer pc.mu.Unlock()
	pc.entries[key] = &snapshot
	if sessionID != "" {
		pc.sessions[sessionID] = append(pc.sessions[sessionID], key)
	}
}

// Get retrieves the entry for a chat and message ID.
func (pc *PageCacheStore) Get(chatID int64, msgID int) (*PageEntry, bool) {
	pc.mu.RLock()
	defer pc.mu.RUnlock()
	e, ok := pc.entries[pageKey{chatID: chatID, msgID: msgID}]
	return e, ok
}

// FindUniqueMessage returns an entry for a legacy message-only lookup, or reports ambiguity.
func (pc *PageCacheStore) FindUniqueMessage(msgID int) (entry *PageEntry, ambiguous bool) {
	pc.mu.RLock()
	defer pc.mu.RUnlock()
	for key, candidate := range pc.entries {
		if key.msgID != msgID {
			continue
		}
		if entry != nil {
			return nil, true
		}
		entry = candidate
	}
	return entry, false
}

// Replace publishes a copy only while the previous snapshot still occupies the cache slot.
// Callers must leave rows, chunks and source immutable.
func (pc *PageCacheStore) Replace(chatID int64, msgID int, previous, next *PageEntry) bool {
	key := pageKey{chatID: chatID, msgID: msgID}
	pc.mu.Lock()
	defer pc.mu.Unlock()
	if previous == nil || pc.entries[key] != previous {
		return false
	}
	snapshot := *next
	snapshot.ChatID = previous.ChatID
	snapshot.SessionID = previous.SessionID
	pc.entries[key] = &snapshot
	return true
}

// UpdatePermissionPage publishes a copy when the approval page still occupies the cache slot.
func (pc *PageCacheStore) UpdatePermissionPage(chatID int64, msgID int, previous *PageEntry, page int, rows []tg.KeyboardInlineButtonRow) bool {
	if previous == nil {
		return false
	}
	next := *previous
	next.CurrentPage = page
	next.PermRows = rows
	return pc.Replace(chatID, msgID, previous, &next)
}

// CleanupSession removes all entries associated with a session ID.
func (pc *PageCacheStore) CleanupSession(sessionID string) {
	pc.mu.Lock()
	defer pc.mu.Unlock()
	for _, key := range pc.sessions[sessionID] {
		if entry := pc.entries[key]; entry != nil && entry.SessionID == sessionID {
			delete(pc.entries, key)
		}
	}
	delete(pc.sessions, sessionID)
}
