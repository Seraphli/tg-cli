package stores

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/Seraphli/tg-cli/internal/config"
	"github.com/Seraphli/tg-cli/internal/logger"
)

// InjectItem represents a queued message to inject when CC becomes idle: a text, or (Paths set) a media item, the
// files of one picture/file message with its caption, which only an idle-mode flush pastes.
type InjectItem struct {
	Text       string         `json:"text"`
	Paths      []string       `json:"paths,omitempty"`
	Receipt    *ReactionEntry `json:"receipt,omitempty"`
	ChatID     int64          `json:"chat_id"`
	TopicID    int            `json:"topic_id"`
	EnqueuedAt time.Time      `json:"enqueued_at"`
}

// Display is how the item reads in the "⏳ Queued" and "✅ Injected" messages: its text, and for a media item the
// line "📎 <paths joined by a space>" in front of the text.
func (it InjectItem) Display() string {
	if len(it.Paths) == 0 {
		return it.Text
	}
	line := "📎 " + strings.Join(it.Paths, " ")
	if it.Text == "" {
		return line
	}
	return line + "\n" + it.Text
}

// InjectQueueNotice identifies the delivered preview of a queue batch.
type InjectQueueNotice struct {
	ChatID  int64
	TopicID int
	MsgID   int
	Legacy  bool
}

// InjectQueueStore manages per-target inject queues for when CC is busy.
type InjectQueueStore struct {
	mu         sync.Mutex
	queues     map[string][]InjectItem
	notifyMsgs map[string]InjectQueueNotice
	injectIDs  map[string]string
	held       map[string]bool // targets whose later items were held after a slash command (SetHeld); in memory only
	turnEnds   map[string]int  // per target: turn ends seen (ClearHeld); in memory only
	configDir  string
}

// NewInjectQueueStore creates an empty InjectQueueStore with the given config directory.
func NewInjectQueueStore(configDir string) *InjectQueueStore {
	return &InjectQueueStore{
		queues:     make(map[string][]InjectItem),
		notifyMsgs: make(map[string]InjectQueueNotice),
		injectIDs:  make(map[string]string),
		held:       make(map[string]bool),
		turnEnds:   make(map[string]int),
		configDir:  configDir,
	}
}

// Enqueue adds an item to the queue for the given tmux target.
func (iq *InjectQueueStore) Enqueue(tmuxTarget string, item InjectItem) {
	iq.mu.Lock()
	defer iq.mu.Unlock()
	item.EnqueuedAt = time.Now()
	iq.queues[tmuxTarget] = append(iq.queues[tmuxTarget], item)
	// Generate inject ID on first enqueue for this target
	if _, ok := iq.injectIDs[tmuxTarget]; !ok {
		iq.injectIDs[tmuxTarget] = fmt.Sprintf("%x", time.Now().UnixNano()%0xFFFFFF)
	}
	iq.saveLocked()
}

// SetHeld marks the target as held: a slash command was injected in a Force mode, so no Force-mode flush may
// inject later items (the put-back items of that flush, or items queued afterwards) until an idle-mode flush
// runs. Flush clears the mark; so does the end of the turn (ClearHeld). endsBefore is the TurnEnds value the flush
// read before it injected: when a turn ended meanwhile (a Stop that lands during the injection), the slash command
// belongs to a turn that is over and nothing is held.
func (iq *InjectQueueStore) SetHeld(tmuxTarget string, endsBefore int) {
	iq.mu.Lock()
	defer iq.mu.Unlock()
	if iq.turnEnds[tmuxTarget] == endsBefore {
		iq.held[tmuxTarget] = true
	}
}

// ClearHeld ends the held state of the target (the turn ended, or the session ended) and counts the end.
func (iq *InjectQueueStore) ClearHeld(tmuxTarget string) {
	iq.mu.Lock()
	defer iq.mu.Unlock()
	delete(iq.held, tmuxTarget)
	iq.turnEnds[tmuxTarget]++
}

// TurnEnds returns how many turn ends (ClearHeld calls) the target has seen.
func (iq *InjectQueueStore) TurnEnds(tmuxTarget string) int {
	iq.mu.Lock()
	defer iq.mu.Unlock()
	return iq.turnEnds[tmuxTarget]
}

// Held reports whether the target is held (see SetHeld).
func (iq *InjectQueueStore) Held(tmuxTarget string) bool {
	iq.mu.Lock()
	defer iq.mu.Unlock()
	return iq.held[tmuxTarget]
}

// GetInjectID returns the inject ID for the given tmux target.
func (iq *InjectQueueStore) GetInjectID(tmuxTarget string) string {
	iq.mu.Lock()
	defer iq.mu.Unlock()
	return iq.injectIDs[tmuxTarget]
}

// ReEnqueue prepends items back to the front of the queue for the given target.
func (iq *InjectQueueStore) ReEnqueue(tmuxTarget string, items []InjectItem) {
	iq.mu.Lock()
	defer iq.mu.Unlock()
	iq.queues[tmuxTarget] = append(items, iq.queues[tmuxTarget]...)
	if _, ok := iq.injectIDs[tmuxTarget]; !ok {
		iq.injectIDs[tmuxTarget] = fmt.Sprintf("%x", time.Now().UnixNano()%0xFFFFFF)
	}
	iq.saveLocked()
}

// Flush removes and returns all queued items for the given tmux target.
func (iq *InjectQueueStore) Flush(tmuxTarget string) []InjectItem {
	items, _, _ := iq.FlushWithNotice(tmuxTarget)
	return items
}

// FlushWithNotice takes the items, ID and delivered preview of the same batch.
func (iq *InjectQueueStore) FlushWithNotice(tmuxTarget string) ([]InjectItem, string, InjectQueueNotice) {
	iq.mu.Lock()
	defer iq.mu.Unlock()
	items := iq.queues[tmuxTarget]
	injectID, notice := iq.injectIDs[tmuxTarget], iq.notifyMsgs[tmuxTarget]
	delete(iq.queues, tmuxTarget)
	delete(iq.notifyMsgs, tmuxTarget)
	delete(iq.injectIDs, tmuxTarget)
	delete(iq.held, tmuxTarget)
	iq.saveLocked()
	return items, injectID, notice
}

// PurgeMatching removes queued items for the given tmux target whose text contains any of the
// provided markers. Returns the number of items removed. Used on @ channel close to drop stale
// forwards/replies that would otherwise be flushed into the pane after the channel is gone.
func (iq *InjectQueueStore) PurgeMatching(tmuxTarget string, markers ...string) int {
	iq.mu.Lock()
	defer iq.mu.Unlock()
	items := iq.queues[tmuxTarget]
	if len(items) == 0 {
		return 0
	}
	kept := make([]InjectItem, 0, len(items))
	removed := 0
	for _, it := range items {
		match := false
		for _, m := range markers {
			if m != "" && strings.Contains(it.Text, m) {
				match = true
				break
			}
		}
		if match {
			removed++
			continue
		}
		kept = append(kept, it)
	}
	if removed == 0 {
		return 0
	}
	if len(kept) == 0 {
		delete(iq.queues, tmuxTarget)
		delete(iq.injectIDs, tmuxTarget)
		delete(iq.notifyMsgs, tmuxTarget)
		delete(iq.held, tmuxTarget)
	} else {
		iq.queues[tmuxTarget] = kept
	}
	iq.saveLocked()
	return removed
}

// HasItems reports whether the queue for a tmux target is non-empty.
func (iq *InjectQueueStore) HasItems(tmuxTarget string) bool {
	iq.mu.Lock()
	defer iq.mu.Unlock()
	return len(iq.queues[tmuxTarget]) > 0
}

// HeadHasPaths reports whether the first queued item of the target is a media item.
func (iq *InjectQueueStore) HeadHasPaths(tmuxTarget string) bool {
	iq.mu.Lock()
	defer iq.mu.Unlock()
	q := iq.queues[tmuxTarget]
	return len(q) > 0 && len(q[0].Paths) > 0
}

// ClearTarget drops the inject queue AND the notify/inject-id metadata for a tmux target whose pane is
// confirmed dead. Deletes all three maps even when the queue is empty (a metadata-only leftover must not
// survive a target death). Returns the number of QUEUED ITEMS dropped (0 when only metadata was cleared).
// Logs each dropped item (target + text preview + reason) plus a summary count — only when items were
// actually dropped.
func (iq *InjectQueueStore) ClearTarget(tmuxTarget string) int {
	iq.mu.Lock()
	delete(iq.held, tmuxTarget)
	items := iq.queues[tmuxTarget]
	_, hadNotify := iq.notifyMsgs[tmuxTarget]
	_, hadID := iq.injectIDs[tmuxTarget]
	if len(items) == 0 && !hadNotify && !hadID {
		iq.mu.Unlock()
		return 0
	}
	delete(iq.queues, tmuxTarget)
	delete(iq.notifyMsgs, tmuxTarget)
	delete(iq.injectIDs, tmuxTarget)
	iq.saveLocked()
	iq.mu.Unlock()
	for _, it := range items {
		preview := it.Text
		if len(preview) > 80 {
			preview = preview[:80]
		}
		logger.Info(fmt.Sprintf("InjectQueue.ClearTarget: dropped orphaned item target=%s text=%q reason=target-dead", tmuxTarget, preview))
	}
	if len(items) > 0 {
		logger.Info(fmt.Sprintf("InjectQueue.ClearTarget: cleared %d item(s) for dead target=%s", len(items), tmuxTarget))
	}
	return len(items)
}

// ClearDeadTargets clears the queue+metadata for every QUEUED target whose pane is no longer alive.
// SessionState-independent: reaps orphans left by removal paths that bypass CleanDeadSession
// (startup ValidateAlive, SetName auto-clean) and by a queue persisted for a target that died while the
// bot was down. Returns total items cleared.
func (iq *InjectQueueStore) ClearDeadTargets(sessionExists func(target string) bool) int {
	iq.mu.Lock()
	targets := make([]string, 0, len(iq.queues))
	for t := range iq.queues {
		targets = append(targets, t)
	}
	iq.mu.Unlock()
	total := 0
	for _, t := range targets {
		if !sessionExists(t) {
			total += iq.ClearTarget(t)
		}
	}
	return total
}

// SetNotifyMsg records a delivered preview while its batch is still queued.
func (iq *InjectQueueStore) SetNotifyMsg(tmuxTarget, injectID string, notice InjectQueueNotice) {
	iq.mu.Lock()
	defer iq.mu.Unlock()
	if len(iq.queues[tmuxTarget]) == 0 || iq.injectIDs[tmuxTarget] != injectID {
		return
	}
	iq.notifyMsgs[tmuxTarget] = notice
}

// ItemCount returns the number of queued items for the given tmux target.
func (iq *InjectQueueStore) ItemCount(tmuxTarget string) int {
	iq.mu.Lock()
	defer iq.mu.Unlock()
	return len(iq.queues[tmuxTarget])
}

// QueueStatus returns a map of target → item count for all non-empty queues.
func (iq *InjectQueueStore) QueueStatus() map[string]int {
	iq.mu.Lock()
	defer iq.mu.Unlock()
	result := make(map[string]int)
	for target, items := range iq.queues {
		if len(items) > 0 {
			result[target] = len(items)
		}
	}
	return result
}

// GetTexts returns the display text (InjectItem.Display) of all queued items for the given tmux target.
func (iq *InjectQueueStore) GetTexts(tmuxTarget string) []string {
	texts, _, _ := iq.Preview(tmuxTarget)
	return texts
}

// Preview reads the current display texts, ID and delivered preview together.
func (iq *InjectQueueStore) Preview(tmuxTarget string) ([]string, string, InjectQueueNotice) {
	iq.mu.Lock()
	defer iq.mu.Unlock()
	items := iq.queues[tmuxTarget]
	texts := make([]string, len(items))
	for i, item := range items {
		texts[i] = item.Display()
	}
	return texts, iq.injectIDs[tmuxTarget], iq.notifyMsgs[tmuxTarget]
}

// RestoreTargetKey migrates a persisted queue during startup, or drops it if newTarget is empty.
func (iq *InjectQueueStore) RestoreTargetKey(oldTarget, newTarget string) error {
	iq.mu.Lock()
	defer iq.mu.Unlock()
	oldItems, found := iq.queues[oldTarget]
	if !found {
		return nil
	}
	newItems, hadNew := iq.queues[newTarget]
	if newTarget != "" {
		merged := make([]InjectItem, 0, len(oldItems)+len(newItems))
		old, next := oldItems, newItems
		for len(old) > 0 && len(next) > 0 {
			if old[0].EnqueuedAt.After(next[0].EnqueuedAt) {
				merged = append(merged, next[0])
				next = next[1:]
			} else {
				merged = append(merged, old[0])
				old = old[1:]
			}
		}
		merged = append(merged, old...)
		iq.queues[newTarget] = append(merged, next...)
	}
	delete(iq.queues, oldTarget)
	if err := iq.saveLocked(); err != nil {
		iq.queues[oldTarget] = oldItems
		if newTarget != "" {
			if hadNew {
				iq.queues[newTarget] = newItems
			} else {
				delete(iq.queues, newTarget)
			}
		}
		return err
	}
	return nil
}

func (iq *InjectQueueStore) saveLocked() error {
	type persistData struct {
		Queues map[string][]InjectItem `json:"queues"`
	}
	path := filepath.Join(iq.configDir, "inject-queue.json")
	return config.WriteJSONFile(path, persistData{Queues: iq.queues}, 0644)
}

// Load restores the inject queue from disk.
func (iq *InjectQueueStore) Load() {
	path := filepath.Join(iq.configDir, "inject-queue.json")
	data, err := os.ReadFile(path)
	if err != nil {
		return
	}
	var persist struct {
		Queues map[string][]InjectItem `json:"queues"`
	}
	if json.Unmarshal(data, &persist) == nil && persist.Queues != nil {
		iq.mu.Lock()
		iq.queues = persist.Queues
		iq.mu.Unlock()
		logger.Info(fmt.Sprintf("Inject queue loaded: %d targets", len(persist.Queues)))
	}
}

type InjectConfirmType int

const (
	ConfirmUserPromptSubmit InjectConfirmType = iota
	ConfirmAskAnswered
)

type confirmEntry struct {
	expectedType    InjectConfirmType
	expectedSnippet string
	exactPrompt     bool
	ch              chan bool
}

// InjectConfirmStore manages per-target content-verified inject confirmation. Multiple in-flight
// registrations for the same target are kept in a slice (oldest first) instead of a single slot, so a
// second Register for the same target cannot evict an earlier caller's still-waiting channel.
type InjectConfirmStore struct {
	mu      sync.Mutex
	entries map[string][]*confirmEntry
}

// NewInjectConfirmStore creates an empty InjectConfirmStore.
func NewInjectConfirmStore() *InjectConfirmStore {
	return &InjectConfirmStore{
		entries: make(map[string][]*confirmEntry),
	}
}

// Register creates a confirmation channel for the target with expected type and snippet. Appends to
// the target's slice instead of overwriting, so concurrent in-flight registrations for the same target
// coexist without evicting each other.
func (ic *InjectConfirmStore) Register(tmuxTarget string, expectedType InjectConfirmType, expectedSnippet string) chan bool {
	if len(expectedSnippet) > 50 {
		expectedSnippet = expectedSnippet[:50]
	}
	return ic.register(tmuxTarget, expectedType, expectedSnippet, false)
}

// RegisterExactUserPromptSubmit waits for the complete prompt, ignoring unrelated submissions.
func (ic *InjectConfirmStore) RegisterExactUserPromptSubmit(tmuxTarget, prompt string) chan bool {
	return ic.register(tmuxTarget, ConfirmUserPromptSubmit, prompt, true)
}

func (ic *InjectConfirmStore) register(tmuxTarget string, expectedType InjectConfirmType, expectedSnippet string, exactPrompt bool) chan bool {
	ic.mu.Lock()
	defer ic.mu.Unlock()
	ch := make(chan bool, 1)
	ic.entries[tmuxTarget] = append(ic.entries[tmuxTarget], &confirmEntry{
		expectedType: expectedType, expectedSnippet: expectedSnippet, exactPrompt: exactPrompt, ch: ch,
	})
	return ch
}

// notify scans the target's entries front-to-back (oldest first) for the first entry of expectedType
// whose content matches (via the matches callback); that entry is removed and signaled true. If no
// entry matches by content, the OLDEST entry of expectedType (if any) is removed and signaled false —
// this preserves today's single-entry "content mismatch" behavior exactly when only one entry is
// pending, and gives FIFO resolution for ties (e.g. two entries sharing an identical snippet) because
// the front-to-back scan finds the oldest matching entry first. Exact prompt entries only resolve on a match.
func (ic *InjectConfirmStore) notify(tmuxTarget string, expectedType InjectConfirmType, matches func(*confirmEntry) bool) {
	ic.mu.Lock()
	list := ic.entries[tmuxTarget]
	matchIdx := -1
	oldestOfType := -1
	for i, entry := range list {
		if entry.expectedType != expectedType {
			continue
		}
		if !entry.exactPrompt && oldestOfType == -1 {
			oldestOfType = i
		}
		if matches(entry) {
			matchIdx = i
			break
		}
	}
	idx := matchIdx
	result := true
	if idx == -1 {
		idx = oldestOfType
		result = false
	}
	if idx == -1 {
		ic.mu.Unlock()
		return
	}
	entry := list[idx]
	ic.entries[tmuxTarget] = append(list[:idx], list[idx+1:]...)
	ic.mu.Unlock()
	select {
	case entry.ch <- result:
	default:
	}
}

// NotifyUserPromptSubmit signals confirmation for UserPromptSubmit events with content matching.
func (ic *InjectConfirmStore) NotifyUserPromptSubmit(tmuxTarget, prompt string) {
	ic.notify(tmuxTarget, ConfirmUserPromptSubmit, func(e *confirmEntry) bool {
		if e.exactPrompt {
			return prompt == e.expectedSnippet
		}
		return strings.Contains(prompt, e.expectedSnippet)
	})
}

// NotifyAskAnswered signals confirmation for AskUserQuestion answer events with content matching.
func (ic *InjectConfirmStore) NotifyAskAnswered(tmuxTarget string, answers map[string]string) {
	ic.notify(tmuxTarget, ConfirmAskAnswered, func(e *confirmEntry) bool {
		for _, ans := range answers {
			if strings.Contains(ans, e.expectedSnippet) {
				return true
			}
		}
		return false
	})
}

// Cancel removes the confirmation entry owning ch, without signaling. A no-op if ch is not found for
// tmuxTarget (e.g. it was already resolved by Notify*).
func (ic *InjectConfirmStore) Cancel(tmuxTarget string, ch chan bool) {
	ic.mu.Lock()
	defer ic.mu.Unlock()
	list := ic.entries[tmuxTarget]
	for i, entry := range list {
		if entry.ch == ch {
			ic.entries[tmuxTarget] = append(list[:i], list[i+1:]...)
			return
		}
	}
}

// InjectMode is the delivery mode chosen by the event-driven inject-queue router (R2).
type InjectMode int

const (
	// InjectModeQueuedCommand injects the merged queued text as a CC queued command (Force inject-while-busy).
	// Used on PreToolUse(non-AskUserQuestion) within the window and on the 5s timeout.
	InjectModeQueuedCommand InjectMode = iota
	// InjectModeAskQCustomReply delivers the merged queued text as the AskUserQuestion custom reply.
	// Used on PreToolUse(AskUserQuestion) within the window.
	InjectModeAskQCustomReply
	// InjectModeIdle waits for idle then injects WITHOUT Force. Used on Stop within the window.
	InjectModeIdle
)

// RouteInjectMode is the PURE routing DECISION (R2/R5): given the triggering hook event and tool name,
// it returns the delivery mode. Kept side-effect-free so it is unit-testable without tmux/TG.
//   - "PreToolUse" + tool != "AskUserQuestion" -> queued-command
//   - "PreToolUse" + tool == "AskUserQuestion" -> AskQ-custom-reply
//   - "Stop"                                   -> idle
//   - "" (5s timeout, no subsequent hook)      -> queued-command (case-1 behavior)
func RouteInjectMode(event, toolName string) InjectMode {
	if event == "Stop" {
		return InjectModeIdle
	}
	if event == "PreToolUse" && toolName == "AskUserQuestion" {
		return InjectModeAskQCustomReply
	}
	// PreToolUse(non-AskUserQuestion) and the "" timeout event both map to queued-command.
	return InjectModeQueuedCommand
}

// InjectRouteStore holds the per-target event-driven routing state for the inject queue (R2). It is a
// dedicated sibling of InjectConfirmStore — NOT a reuse of it — so the per-target, type-gated,
// multi-entry delivery-confirmation store is never overwritten/blocked by a routing decision.
//
// Exactly-once semantics: ArmRoute atomically CLAIMs the target. Only ONE pending routing decision may
// exist per target at a time; a second MD-final (they can fire multiple times per turn) or a supplement
// check (R4) that races the first is rejected by the claim. Resolve/Timeout release the claim.
type InjectRouteStore struct {
	mu     sync.Mutex
	routes map[string]*injectRoute
}

type injectRoute struct {
	ch       chan string // receives the triggering hook event ("PreToolUse"/"Stop"); closed/drained on release
	toolName chan string // paired tool name for the event (buffered, 1)
	deadline time.Time
}

// NewInjectRouteStore creates an empty InjectRouteStore.
func NewInjectRouteStore() *InjectRouteStore {
	return &InjectRouteStore{routes: make(map[string]*injectRoute)}
}

// ArmRoute atomically claims a routing window for the target. Returns (eventCh, toolCh, true) to the
// EXACTLY-ONE caller that wins the claim; returns (nil, nil, false) if a window is already armed. The
// winner owns the window and MUST call Release(target) when done (after routing on an event or a timeout).
func (ir *InjectRouteStore) ArmRoute(tmuxTarget string, window time.Duration) (<-chan string, <-chan string, bool) {
	ir.mu.Lock()
	defer ir.mu.Unlock()
	if _, exists := ir.routes[tmuxTarget]; exists {
		return nil, nil, false
	}
	r := &injectRoute{ch: make(chan string, 1), toolName: make(chan string, 1), deadline: time.Now().Add(window)}
	ir.routes[tmuxTarget] = r
	return r.ch, r.toolName, true
}

// IsArmed reports whether a routing window is currently claimed for the target.
func (ir *InjectRouteStore) IsArmed(tmuxTarget string) bool {
	ir.mu.Lock()
	defer ir.mu.Unlock()
	_, ok := ir.routes[tmuxTarget]
	return ok
}

// SignalEvent delivers a subsequent hook event ("PreToolUse"/"Stop") to an armed routing window. Returns
// true if the event was accepted by a waiting window; false if no window is armed or one already received
// an event (only the FIRST subsequent hook routes). Non-blocking.
func (ir *InjectRouteStore) SignalEvent(tmuxTarget, event, toolName string) bool {
	ir.mu.Lock()
	r, ok := ir.routes[tmuxTarget]
	ir.mu.Unlock()
	if !ok {
		return false
	}
	select {
	case r.ch <- event:
		select {
		case r.toolName <- toolName:
		default:
		}
		return true
	default:
		return false
	}
}

// Release removes the routing claim for the target so a subsequent MD-final can arm a fresh window.
func (ir *InjectRouteStore) Release(tmuxTarget string) {
	ir.mu.Lock()
	defer ir.mu.Unlock()
	delete(ir.routes, tmuxTarget)
}
