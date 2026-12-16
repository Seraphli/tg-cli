package stores

import (
	"sync"
	"sync/atomic"
)

// msgIDEntry maps an internal message id to the delivered TG message id and its owning session.
type msgIDEntry struct {
	tgMsgID   int
	sessionID string
	randomID  int64
	business  string
	publish   func(bool)
	edit      func(int)
	retired   bool
}

// MsgIDMap resolves an internal message id (allocated on the Hook FIFO via Allocate) to the delivered
// TG message id. The internal-id -> (TG-msg-id, sessionID) MAP is written AND read AND deleted ONLY by
// Message-FIFO ops (INV4/INV5); Allocate is an atomic counter bump that NEVER touches the map, so it is
// safe to call on the Hook FIFO.
type MsgIDMap struct {
	mu      sync.RWMutex
	entries map[int64]msgIDEntry
	next    atomic.Int64
}

func NewMsgIDMap() *MsgIDMap {
	return &MsgIDMap{entries: make(map[int64]msgIDEntry)}
}

// Allocate returns a fresh, monotonically increasing internal id. Atomic counter bump ONLY — it does
// NOT touch the map, so it is safe to call from the Hook FIFO (INV4).
func (m *MsgIDMap) Allocate() int64 {
	return m.next.Add(1)
}

// Set records the delivered TG message id (and owning session) for an internal id. Message FIFO only.
func (m *MsgIDMap) Set(internalID int64, tgMsgID int, sessionID string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.entries[internalID] = msgIDEntry{tgMsgID: tgMsgID, sessionID: sessionID}
}

// Get returns the delivered TG message id for an internal id, and whether a mapping exists. Message FIFO only.
func (m *MsgIDMap) Get(internalID int64) (int, bool) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	e, ok := m.entries[internalID]
	return e.tgMsgID, ok && e.tgMsgID > 0
}

// Delete removes the mapping for a single internal id. Message FIFO only.
func (m *MsgIDMap) Delete(internalID int64) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if e, ok := m.entries[internalID]; ok && e.randomID != 0 && e.edit != nil {
		e.retired = true
		m.entries[internalID] = e
		return
	}
	delete(m.entries, internalID)
}

// DeleteSession removes all mappings owned by a session (called on SessionEnd). Message FIFO only.
func (m *MsgIDMap) DeleteSession(sessionID string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for id, e := range m.entries {
		if e.sessionID == sessionID {
			delete(m.entries, id)
		}
	}
}

// Await binds an unresolved write to this process's existing FIFO entry.
func (m *MsgIDMap) Await(id, randomID int64, session, business string, publish func(bool)) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.entries[id] = msgIDEntry{randomID: randomID, sessionID: session, business: business, publish: publish}
}

// DeferEdit keeps only the latest result until an exact receipt arrives.
func (m *MsgIDMap) DeferEdit(id int64, session string, edit func(int)) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	e, ok := m.entries[id]
	if !ok || e.sessionID != session || e.randomID == 0 {
		return false
	}
	e.edit = edit
	m.entries[id] = e
	return true
}

func (m *MsgIDMap) Confirm(id, randomID int64, session, business string, msgID int, rich bool) {
	m.mu.Lock()
	e, ok := m.entries[id]
	if !ok || e.randomID != randomID || e.sessionID != session || e.business != business {
		m.mu.Unlock()
		return
	}
	m.entries[id] = msgIDEntry{tgMsgID: msgID, sessionID: session}
	m.mu.Unlock()
	e.publish(rich)
	if e.edit != nil {
		e.edit(msgID)
	}
	if e.retired {
		m.Delete(id)
	}
}
