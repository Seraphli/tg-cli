package stores

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"time"
)

// BusyStatusEntry tracks the in-Telegram status message for a (chatID, topicID) route.
type BusyStatusEntry struct {
	BotID       int64     `json:"bot_id"`
	RandomID    int64     `json:"random_id,omitempty"`
	ChatID      int64     `json:"chat_id"`
	TopicID     int       `json:"topic_id"`
	MsgID       int       `json:"msg_id"`
	SessionID   string    `json:"session_id,omitempty"` // empty after the button is consumed or for legacy entries
	StartedAt   time.Time `json:"started_at"`
	SentAt      time.Time `json:"sent_at"`
	LastEditAt  time.Time `json:"last_edit_at"`
	LastFloatAt time.Time `json:"last_float_at"`
	State       BusyState `json:"state"` // the state the message shows
}

// BusyStatusStore persists and manages busy-status messages per (chatID, topicID) route.
// acting serializes outgoing API calls per key so a slow 1s tick never races the next.
type BusyStatusStore struct {
	botID     int64
	mu        sync.Mutex
	entries   map[string]*BusyStatusEntry
	acting    map[string]bool
	configDir string
}

// NewBusyStatusStore creates an empty BusyStatusStore backed by the given config directory.
func NewBusyStatusStore(configDir string) *BusyStatusStore {
	return &BusyStatusStore{
		entries:   make(map[string]*BusyStatusEntry),
		acting:    make(map[string]bool),
		configDir: configDir,
	}
}

func busyKey(chatID int64, topicID int) string {
	return fmt.Sprintf("%d:%d", chatID, topicID)
}

// Reserve atomically checks-and-creates a placeholder entry (MsgID==0, all timestamps zero) for the
// key. Returns (copy, true) when created, (copy, false) when an entry already exists.
// Persists on create.
func (s *BusyStatusStore) Reserve(chatID int64, topicID int) (BusyStatusEntry, bool, error) {
	key := busyKey(chatID, topicID)
	s.mu.Lock()
	if existing, ok := s.entries[key]; ok {
		cp := *existing
		s.mu.Unlock()
		return cp, false, nil
	}
	defer s.mu.Unlock()
	e := BusyStatusEntry{BotID: s.botID, ChatID: chatID, TopicID: topicID}
	err := s.setLocked(key, &e)
	return e, err == nil, err
}

// Get returns a defensive copy of the entry for (chatID, topicID), or zero value + false if absent.
func (s *BusyStatusStore) Get(chatID int64, topicID int) (BusyStatusEntry, bool) {
	key := busyKey(chatID, topicID)
	s.mu.Lock()
	defer s.mu.Unlock()
	e, ok := s.entries[key]
	if !ok {
		return BusyStatusEntry{}, false
	}
	return *e, true
}

// Update overwrites the stored entry for e.ChatID/e.TopicID with a copy of e and persists.
func (s *BusyStatusStore) Update(e BusyStatusEntry) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if e.BotID != 0 && e.BotID != s.botID {
		return errors.New("busy identity mismatch")
	}
	e.BotID = s.botID
	return s.setLocked(busyKey(e.ChatID, e.TopicID), &e)
}

func (s *BusyStatusStore) setLocked(key string, e *BusyStatusEntry) error {
	old := s.entries[key]
	if e == nil {
		delete(s.entries, key)
	} else {
		s.entries[key] = e
	}
	if err := s.saveLocked(); err != nil {
		if old == nil {
			delete(s.entries, key)
		} else {
			s.entries[key] = old
		}
		return err
	}
	return nil
}

func (s *BusyStatusStore) Delete(chatID int64, topicID int) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.setLocked(busyKey(chatID, topicID), nil)
}

// GetAll returns defensive copies of all current entries.
func (s *BusyStatusStore) GetAll() []BusyStatusEntry {
	s.mu.Lock()
	defer s.mu.Unlock()
	result := make([]BusyStatusEntry, 0, len(s.entries))
	for _, e := range s.entries {
		if e.BotID == s.botID {
			result = append(result, *e)
		}
	}
	return result
}

// Clear removes all entries from the store and persists.
func (s *BusyStatusStore) Clear() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	for k, e := range s.entries {
		if e.BotID == s.botID {
			if err := s.setLocked(k, nil); err != nil {
				return err
			}
		}
	}
	return nil
}

// TryBeginAction atomically claims the per-key action slot. Returns false if a claim already
// exists (action in flight); returns true and marks the slot on success. Network I/O must run
// OUTSIDE the store mutex; the caller must defer EndAction on every return path.
func (s *BusyStatusStore) TryBeginAction(key string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.acting[key] {
		return false
	}
	s.acting[key] = true
	return true
}

// EndAction clears the per-key action claim.
func (s *BusyStatusStore) EndAction(key string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.acting, key)
}

func (s *BusyStatusStore) saveLocked() error {
	data, err := json.MarshalIndent(s.entries, "", "  ")
	if err != nil {
		return err
	}
	f, err := os.CreateTemp(s.configDir, ".busy-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	if _, err = f.Write(data); err == nil {
		err = f.Sync()
	}
	closeErr := f.Close()
	if err != nil {
		return err
	}
	if closeErr != nil {
		return closeErr
	}
	return os.Rename(f.Name(), filepath.Join(s.configDir, "busy_status.json"))
}

func (s *BusyStatusStore) Load(botID int64) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if botID <= 0 {
		return errors.New("invalid busy identity")
	}
	data, err := os.ReadFile(filepath.Join(s.configDir, "busy_status.json"))
	if err != nil && !os.IsNotExist(err) {
		return err
	}
	var loaded map[string]*BusyStatusEntry
	if err == nil {
		if err = json.Unmarshal(data, &loaded); err != nil {
			return err
		}
	}
	current := make(map[string]*BusyStatusEntry)
	for _, e := range loaded {
		if e == nil {
			return errors.New("invalid busy entry")
		}
		if e.BotID == 0 {
			e.BotID = botID
		}
		key := busyKey(e.ChatID, e.TopicID)
		if e.BotID != botID {
			key = fmt.Sprintf("%d:%s", e.BotID, key)
		}
		if current[key] != nil {
			return errors.New("duplicate busy entry")
		}
		current[key] = e
	}
	s.botID, s.entries = botID, current
	if len(current) > 0 {
		return s.saveLocked()
	}
	return nil
}
