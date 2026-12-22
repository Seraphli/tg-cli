package stores

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"github.com/Seraphli/tg-cli/internal/config"
	"github.com/Seraphli/tg-cli/internal/injector"
	"github.com/Seraphli/tg-cli/internal/logger"
)

// SessionInfo holds the tmux target, working directory, project dir, and agent name for a CC session.
type SessionInfo struct {
	TmuxTarget          string
	CWD                 string
	ProjectDir          string
	TranscriptPath      string
	Name                string
	Backend             string
	RouteLine           string // the "Route resolved" line last written for this session; not persisted (SessionEntry and save() stay as they are)
	codexActionRequired bool   // the current native warning episode has been observed; runtime only
	ccPromptID          string
	ccPermission        string
}

// SessionEntry is the JSON-serializable form of SessionInfo.
type SessionEntry struct {
	TmuxTarget     string `json:"tmux_target"`
	CWD            string `json:"cwd"`
	ProjectDir     string `json:"project_dir,omitempty"`
	TranscriptPath string `json:"transcript_path,omitempty"`
	Backend        string `json:"backend,omitempty"`
	Name           string `json:"name,omitempty"`
}

// SessionStateStore tracks active CC sessions and their associated info.
type SessionStateStore struct {
	mu           sync.RWMutex
	saveMu       sync.Mutex
	sessions     map[string]SessionInfo // session_id -> SessionInfo
	pendingNames map[string]string      // tmuxTarget -> name (preserved across remove/add)
	configDir    string
	// GetPaneCWD retrieves the CWD for a tmux target; injected to avoid circular imports.
	GetPaneCWD func(target string) string
}

// NewSessionStateStore creates an empty SessionStateStore with the given config directory.
func NewSessionStateStore(configDir string) *SessionStateStore {
	return &SessionStateStore{
		sessions:     make(map[string]SessionInfo),
		pendingNames: make(map[string]string),
		configDir:    configDir,
	}
}

// Add registers or updates a session entry.
func (s *SessionStateStore) Add(sessionID, tmuxTarget, cwd, transcriptPath string) {
	s.mu.Lock()
	// Remove stale sessions using the same pane but different session IDs, preserving name
	staleName := ""
	for id, info := range s.sessions {
		if info.TmuxTarget == tmuxTarget && id != sessionID {
			if info.Name != "" {
				staleName = info.Name
			}
			delete(s.sessions, id)
		}
	}
	// Consume pending name from Remove() if no stale name found
	if staleName == "" {
		if pn, ok := s.pendingNames[tmuxTarget]; ok {
			staleName = pn
		}
	}
	delete(s.pendingNames, tmuxTarget)
	// If session already exists with a CWD, preserve it to avoid drift from cd commands
	if existing, ok := s.sessions[sessionID]; ok && existing.CWD != "" {
		existing.TmuxTarget = tmuxTarget
		if existing.ProjectDir == "" && transcriptPath != "" {
			existing.ProjectDir = filepath.Dir(transcriptPath)
		}
		if transcriptPath != "" {
			existing.TranscriptPath = transcriptPath
		}
		// Preserve name from existing entry
		s.sessions[sessionID] = existing
		s.mu.Unlock()
		s.save()
		return
	}
	// First registration: prefer tmux pane CWD as it reflects the launch directory
	if s.GetPaneCWD != nil {
		if tmuxCWD := s.GetPaneCWD(tmuxTarget); tmuxCWD != "" {
			cwd = tmuxCWD
		}
	}
	projectDir := ""
	if transcriptPath != "" {
		projectDir = filepath.Dir(transcriptPath)
	}
	s.sessions[sessionID] = SessionInfo{TmuxTarget: tmuxTarget, CWD: cwd, ProjectDir: projectDir, TranscriptPath: transcriptPath, Name: staleName,
		codexActionRequired: s.sessions[sessionID].codexActionRequired,
		ccPromptID:          s.sessions[sessionID].ccPromptID,
		ccPermission:        s.sessions[sessionID].ccPermission}
	s.mu.Unlock()
	s.save()
}

// RegisterAGY adopts the native conversation ID while keeping the pane's name and bindings.
func (s *SessionStateStore) RegisterAGY(id, target, cwd, transcript string) error {
	s.mu.Lock()
	info, exists := s.sessions[id]
	if exists && info.TmuxTarget == target && info.Backend == "agy" &&
		(cwd == "" || info.CWD == cwd) && (transcript == "" || info.TranscriptPath == transcript) {
		s.mu.Unlock()
		return nil
	}
	for prior, priorInfo := range s.sessions {
		if prior == id || priorInfo.TmuxTarget != target {
			continue
		}
		if err := config.UpdateRoutes(func(routes *config.Routes) bool {
			route, found := routes.NameRouteMap[prior]
			if !found {
				return false
			}
			if _, alreadyBound := routes.NameRouteMap[id]; !alreadyBound {
				routes.NameRouteMap[id] = route
			}
			delete(routes.NameRouteMap, prior)
			return true
		}); err != nil {
			s.mu.Unlock()
			return err
		}
		if info.Name == "" {
			info.Name = priorInfo.Name
		}
		delete(s.sessions, prior)
	}
	if info.Name == "" {
		info.Name = s.pendingNames[target]
	}
	delete(s.pendingNames, target)
	info.TmuxTarget, info.Backend = target, "agy"
	if cwd != "" {
		info.CWD = cwd
	}
	if transcript != "" {
		info.TranscriptPath, info.ProjectDir = transcript, filepath.Dir(transcript)
	}
	s.sessions[id] = info
	s.mu.Unlock()
	return s.save()
}

// SetBackend updates the backend field for an existing session.
func (s *SessionStateStore) SetBackend(sessionID, backend string) {
	s.mu.Lock()
	if info, ok := s.sessions[sessionID]; ok {
		info.Backend = backend
		s.sessions[sessionID] = info
	}
	s.mu.Unlock()
}

// NoteRouteLine stores the "Route resolved" line written for the session and reports whether line is new, that is,
// differs from the stored one. An empty line forgets the stored one (the session has no route now).
func (s *SessionStateStore) NoteRouteLine(sessionID, line string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	info, ok := s.sessions[sessionID]
	if !ok || info.RouteLine == line {
		return false
	}
	info.RouteLine = line
	s.sessions[sessionID] = info
	return line != ""
}

// NoteCodexActionRequired observes a readable Codex title and reports entry into a new warning episode.
func (s *SessionStateStore) NoteCodexActionRequired(sessionID, target string, required bool) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	info, ok := s.sessions[sessionID]
	if !ok || info.TmuxTarget != target || info.codexActionRequired == required {
		return false
	}
	info.codexActionRequired = required
	s.sessions[sessionID] = info
	return required
}

// Remove deletes a session entry, preserving the name for the next Add on the same pane.
func (s *SessionStateStore) Remove(sessionID string) error {
	s.mu.Lock()
	if info, ok := s.sessions[sessionID]; ok && info.Name != "" {
		s.pendingNames[info.TmuxTarget] = info.Name
	}
	delete(s.sessions, sessionID)
	s.mu.Unlock()
	return s.save()
}

// ClearPendingName removes any preserved name for the given tmux target.
func (s *SessionStateStore) ClearPendingName(tmuxTarget string) {
	s.mu.Lock()
	delete(s.pendingNames, tmuxTarget)
	s.mu.Unlock()
}

// save persists the current session map to disk.
func (s *SessionStateStore) save() error {
	s.saveMu.Lock()
	defer s.saveMu.Unlock()
	s.mu.RLock()
	data := make(map[string]SessionEntry, len(s.sessions))
	for sid, info := range s.sessions {
		data[sid] = SessionEntry{TmuxTarget: info.TmuxTarget, CWD: info.CWD, ProjectDir: info.ProjectDir, TranscriptPath: info.TranscriptPath, Backend: info.Backend, Name: info.Name}
	}
	s.mu.RUnlock()
	path := filepath.Join(s.configDir, "sessions.json")
	return config.WriteJSONFile(path, data, 0644)
}

// LoadFromFile restores sessions from the persisted file.
func (s *SessionStateStore) LoadFromFile() {
	path := filepath.Join(s.configDir, "sessions.json")
	b, err := os.ReadFile(path)
	if err != nil {
		return
	}
	var data map[string]SessionEntry
	if err := json.Unmarshal(b, &data); err != nil {
		return
	}
	// Deduplicate by TmuxTarget: keep only the latest entry per pane
	seen := make(map[string]string) // TmuxTarget → sessionID
	for sid, entry := range data {
		if prev, ok := seen[entry.TmuxTarget]; ok {
			delete(data, prev)
		}
		seen[entry.TmuxTarget] = sid
	}
	s.mu.Lock()
	for sid, entry := range data {
		// A restored pane may already have raised its warning. Wait for a readable normal title before rearming it.
		s.sessions[sid] = SessionInfo{TmuxTarget: entry.TmuxTarget, CWD: entry.CWD, ProjectDir: entry.ProjectDir, TranscriptPath: entry.TranscriptPath, Backend: entry.Backend, Name: entry.Name, codexActionRequired: true}
	}
	s.mu.Unlock()
	s.save()
}

// ValidateAlive removes sessions whose tmux pane no longer exists.
func (s *SessionStateStore) ValidateAlive() {
	s.mu.Lock()
	for sid, info := range s.sessions {
		target, err := injector.ParseTarget(info.TmuxTarget)
		if err != nil || !injector.SessionExists(target) {
			delete(s.sessions, sid)
			logger.Info(fmt.Sprintf("Removed stale session: %s -> %s", sid, info.TmuxTarget))
		}
	}
	s.mu.Unlock()
	s.save()
}

// All returns a snapshot copy of all sessions.
func (s *SessionStateStore) All() map[string]SessionInfo {
	s.mu.RLock()
	defer s.mu.RUnlock()
	cp := make(map[string]SessionInfo, len(s.sessions))
	for k, v := range s.sessions {
		cp[k] = v
	}
	return cp
}

// LookupTarget returns a session ID and a copy of its info from the same lookup.
// A bare pane ID prefers the managed socket and can match an exact legacy entry.
func (s *SessionStateStore) LookupTarget(target string) (string, *SessionInfo) {
	if target == "" {
		return "", nil
	}
	preferred := target
	if strings.HasPrefix(target, "%") && !strings.Contains(target, "@") {
		if socket, err := injector.ManagedSocket(); err == nil {
			preferred = injector.FormatTarget(injector.TmuxTarget{PaneID: target, Socket: socket})
		}
	}

	s.mu.RLock()
	defer s.mu.RUnlock()
	var legacyID string
	var legacyInfo *SessionInfo
	for sid, info := range s.sessions {
		if info.TmuxTarget == preferred {
			return sid, &info
		}
		if info.TmuxTarget == target {
			legacyID, legacyInfo = sid, &info
		}
	}
	return legacyID, legacyInfo
}

// FindByTarget returns the session ID for a given tmux target.
func (s *SessionStateStore) FindByTarget(target string) (string, bool) {
	sid, info := s.LookupTarget(target)
	return sid, info != nil
}

// FindInfoByTarget returns a copy of the session info for a given tmux target.
func (s *SessionStateStore) FindInfoByTarget(target string) *SessionInfo {
	_, info := s.LookupTarget(target)
	return info
}

// FindUniqueByCWD returns the matching session and reports whether the CWD is ambiguous.
func (s *SessionStateStore) FindUniqueByCWD(cwd string) (string, *SessionInfo, bool) {
	if cwd == "" {
		return "", nil, false
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	var matchID string
	var match *SessionInfo
	for sid, info := range s.sessions {
		if info.CWD == cwd {
			if match != nil {
				return "", nil, true
			}
			matchID, match = sid, &info
		}
	}
	return matchID, match, false
}

// SetName sets the agent name for the session with the given sessionID.
func (s *SessionStateStore) SetName(sessionID, name string) (bool, string) {
	s.mu.Lock()
	info, ok := s.sessions[sessionID]
	if !ok {
		s.mu.Unlock()
		return false, "session not found"
	}
	if name != "" {
		for sid, other := range s.sessions {
			if sid != sessionID && other.Name == name {
				target, parseErr := injector.ParseTarget(other.TmuxTarget)
				if parseErr != nil || !injector.SessionExists(target) {
					logger.Info(fmt.Sprintf("setName: auto-cleaned dead session %s (target=%s) holding name '%s'", sid[:8], other.TmuxTarget, name))
					delete(s.sessions, sid)
					continue
				}
				s.mu.Unlock()
				return false, fmt.Sprintf("name '%s' already used by session %s", name, sid[:8])
			}
		}
	}
	info.Name = name
	s.sessions[sessionID] = info
	s.mu.Unlock()
	s.save()
	return true, ""
}

// FindByName returns the SessionInfo for the first active session with matching name.
func (s *SessionStateStore) FindByName(name string) *SessionInfo {
	s.mu.RLock()
	defer s.mu.RUnlock()
	for _, info := range s.sessions {
		if info.Name == name {
			cp := info
			return &cp
		}
	}
	return nil
}

// ObserveCCPrompt replaces the prompt on submit or reset. Late events cannot change it.
func (s *SessionStateStore) ObserveCCPrompt(sessionID, promptID, mode string, submit bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	info, ok := s.sessions[sessionID]
	if !ok || (!submit && (promptID == "" || promptID != info.ccPromptID || mode == "")) {
		return
	}
	if promptID != info.ccPromptID || promptID == "" {
		info.ccPromptID, info.ccPermission = promptID, ""
	}
	if promptID != "" && mode != "" {
		info.ccPermission = mode
	}
	s.sessions[sessionID] = info
}

func (info SessionInfo) CCPermission(promptID string) string {
	if promptID != "" && promptID == info.ccPromptID {
		return info.ccPermission
	}
	return ""
}

// FindInfoByID returns the SessionInfo for a session ID.
func (s *SessionStateStore) FindInfoByID(sessionID string) *SessionInfo {
	s.mu.RLock()
	defer s.mu.RUnlock()
	info, ok := s.sessions[sessionID]
	if !ok {
		return nil
	}
	cp := info
	return &cp
}
