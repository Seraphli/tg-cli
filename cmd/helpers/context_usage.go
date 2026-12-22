package helpers

import (
	"encoding/json"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/Seraphli/tg-cli/cmd/stores"
	"github.com/Seraphli/tg-cli/internal/notify"
)

type ContextUsage struct {
	Percent    float64 `json:"percent"`
	UsedTokens int     `json:"used_tokens"`
	WindowSize int     `json:"window_size"`
	Official   bool    `json:"official,omitempty"`
}

type contextSnapshot struct {
	Model   json.RawMessage `json:"model,omitempty"`
	Backend string          `json:"backend"`
	ContextUsage
	Runtime   notify.RuntimeInfo `json:"runtime,omitzero"`
	RuntimeAt time.Time          `json:"runtime_at,omitzero"`
}

var contextSessionID = regexp.MustCompile(`^[a-zA-Z0-9_-]+$`)
var agyTokenOverride = regexp.MustCompile(`^([0-9]+(?:\.[0-9]+)?)([kKmM%]?)$`)

func contextSnapshotPath(sessionID string) (string, error) {
	if !contextSessionID.MatchString(sessionID) {
		return "", fmt.Errorf("invalid context snapshot session ID")
	}
	return filepath.Join(os.TempDir(), "tg-cli", "context", sessionID+".json"), nil
}

// WriteContextSnapshot replaces the session snapshot atomically.
func WriteContextSnapshot(sessionID, backend string, usage ContextUsage) error {
	return writeContextSnapshot(sessionID, backend, usage, time.Time{}, nil)
}

// WriteAGYStatus records native metadata even when the statusline has no usage.
func WriteAGYStatus(sessionID string, usage ContextUsage, runtime notify.RuntimeInfo) error {
	return writeContextSnapshot(sessionID, "agy", usage, time.Time{}, &runtime)
}

// WriteAGYContextEstimate publishes an estimate only when no official value covers this turn.
func WriteAGYContextEstimate(sessionID string, usage ContextUsage, since time.Time) error {
	usage.Official = false
	return writeContextSnapshot(sessionID, "agy", usage, since, nil)
}

func writeContextSnapshot(sessionID, backend string, usage ContextUsage, preserveOfficialSince time.Time, runtime *notify.RuntimeInfo) error {
	path, err := contextSnapshotPath(sessionID)
	if err != nil {
		return err
	}
	metadataOnly := runtime != nil && usage == (ContextUsage{})
	if !metadataOnly && (usage.UsedTokens < 0 || usage.WindowSize <= 0 || usage.Percent < 0 ||
		math.IsNaN(usage.Percent) || math.IsInf(usage.Percent, 0)) {
		return fmt.Errorf("invalid context usage")
	}
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0755); err != nil {
		return err
	}
	// Rename replaces the data inode, so all writers lock a separate, stable file.
	lock, err := os.OpenFile(path+".lock", os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return err
	}
	defer lock.Close()
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX); err != nil {
		return err
	}
	snapshot := contextSnapshot{Backend: backend, ContextUsage: usage}
	observed := time.Now()
	if backend == "agy" {
		old, updated, valid := readContextSnapshot(sessionID)
		if old.Backend == "agy" {
			if valid && !preserveOfficialSince.IsZero() && old.Official && !updated.Before(preserveOfficialSince) {
				return nil
			}
			if metadataOnly && valid {
				snapshot.ContextUsage, observed = old.ContextUsage, updated
			}
			snapshot.Runtime, snapshot.RuntimeAt = old.Runtime, old.RuntimeAt
		}
		if runtime != nil {
			snapshot.Runtime, snapshot.RuntimeAt = *runtime, time.Now()
		}
	}
	f, err := os.CreateTemp(dir, ".context-*.json")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	writeErr := json.NewEncoder(f).Encode(snapshot)
	closeErr := f.Close()
	if writeErr != nil {
		return writeErr
	}
	if closeErr != nil {
		return closeErr
	}
	// A filesystem's automatic mtime can lag time.Now inside the same clock tick.
	// Stamp the snapshot before publishing it so Stop can compare nanoseconds.
	if err := os.Chtimes(f.Name(), observed, observed); err != nil {
		return err
	}
	return os.Rename(f.Name(), path)
}

// HasAGYOfficialContextSince reports whether an official snapshot covers the given turn start.
func HasAGYOfficialContextSince(sessionID string, since time.Time) bool {
	usage, observed, ok := ReadContextSnapshotAt(sessionID)
	return ok && usage.Official && !observed.Before(since)
}

// AGYOverrideThreshold converts a configured token count or percentage into tokens.
func AGYOverrideThreshold(value string, windowSize int) int {
	match := agyTokenOverride.FindStringSubmatch(strings.TrimSpace(value))
	if match == nil {
		return 0
	}
	amount, err := strconv.ParseFloat(match[1], 64)
	if err != nil {
		return 0
	}
	switch strings.ToLower(match[2]) {
	case "k":
		amount *= 1000
	case "m":
		amount *= 1000000
	case "%":
		amount = math.Floor(amount / 100 * float64(windowSize))
	}
	if amount < 1 || amount >= float64(math.MaxInt) || amount != math.Trunc(amount) ||
		(windowSize > 0 && amount > float64(windowSize)) {
		return 0
	}
	return int(amount)
}

// ReadContextSnapshot reads local usage for a session.
func ReadContextSnapshot(sessionID string) (ContextUsage, bool) {
	usage, _, ok := ReadContextSnapshotAt(sessionID)
	return usage, ok
}

// ReadContextSnapshotAt returns the update time of the snapshot it reads.
func ReadContextSnapshotAt(sessionID string) (ContextUsage, time.Time, bool) {
	snapshot, observed, ok := readContextSnapshot(sessionID)
	return snapshot.ContextUsage, observed, ok
}

func readContextSnapshot(sessionID string) (contextSnapshot, time.Time, bool) {
	path, err := contextSnapshotPath(sessionID)
	if err != nil {
		return contextSnapshot{}, time.Time{}, false
	}
	f, err := os.Open(path)
	if err != nil {
		return contextSnapshot{}, time.Time{}, false
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return contextSnapshot{}, time.Time{}, false
	}
	var fields struct {
		contextSnapshot
		LegacyLabel string `json:"label"`
		ccContextSnapshot
		ContextTokens float64 `json:"context_tokens"`
		ContextWindow float64 `json:"context_window"`
		ReserveTokens float64 `json:"reserve_tokens"`
	}
	if err := json.NewDecoder(f).Decode(&fields); err != nil {
		return contextSnapshot{}, time.Time{}, false
	}
	switch fields.Backend {
	case "pi":
		window := fields.ContextWindow - fields.ReserveTokens
		if window > 0 {
			percent := int(fields.ContextTokens / window * 100)
			fields.ContextUsage = ContextUsage{Percent: float64(percent), UsedTokens: int(fields.ContextTokens), WindowSize: int(window)}
			return fields.contextSnapshot, info.ModTime(), true
		}
	case "agy":
		usage := fields.ContextUsage
		if usage.WindowSize > 0 && usage.UsedTokens >= 0 && usage.Percent >= 0 {
			// Older AGY snapshots encoded provenance in their display label.
			if fields.LegacyLabel == "Context window" || fields.LegacyLabel == "Auto-compact" {
				fields.Official = true
			}
			return fields.contextSnapshot, info.ModTime(), true
		}
		fields.ContextUsage = ContextUsage{}
		return fields.contextSnapshot, time.Time{}, false
	case "", "cc":
		usage, ok := fields.ccContextSnapshot.usage()
		fields.ContextUsage = usage
		return fields.contextSnapshot, info.ModTime(), ok
	}
	return contextSnapshot{}, time.Time{}, false
}

type CCModel struct {
	ID          string `json:"id"`
	DisplayName string `json:"display_name"`
}

// ReadCCHeaderContext matches the selected raw ID independently of usage validity.
func ReadCCHeaderContext(sessionID, raw string) (ContextUsage, string, bool) {
	snap, _, ok := readContextSnapshot(sessionID)
	var model CCModel
	if raw != "" && (snap.Backend == "" || snap.Backend == "cc") &&
		json.Unmarshal(snap.Model, &model) == nil && model.ID == raw {
		if name := strings.TrimSpace(model.DisplayName); name != "" {
			return snap.ContextUsage, name, ok
		}
	}
	return snap.ContextUsage, raw, ok
}

// ReadSessionContextUsage resolves usage from the registered backend and transcript.
func ReadSessionContextUsage(sessionID string, info *stores.SessionInfo) (ContextUsage, bool) {
	usage, _, ok := ReadSessionContext(sessionID, info)
	return usage, ok
}

// ReadSessionContext returns runtime evidence independently of usage validity.
func ReadSessionContext(sessionID string, info *stores.SessionInfo) (ContextUsage, notify.RuntimeInfo, bool) {
	if info != nil && info.Backend == "codex" && info.TranscriptPath != "" {
		return readCodexContext(info.TranscriptPath)
	}
	snapshot, _, ok := readContextSnapshot(sessionID)
	if info != nil && info.Backend == "agy" && snapshot.Backend == "agy" {
		return snapshot.ContextUsage, snapshot.Runtime, ok
	}
	return snapshot.ContextUsage, notify.RuntimeInfo{}, ok
}

// ReadContextUsage provides the original integer view of local usage.
func ReadContextUsage(sessionID string) (usedPct int, usedTokens int, windowSize int, ok bool) {
	usage, ok := ReadContextSnapshot(sessionID)
	return int(usage.Percent), usage.UsedTokens, usage.WindowSize, ok
}

type ccContextSnapshot struct {
	WindowSize          int      `json:"context_window_size"`
	UsedPercentage      *float64 `json:"used_percentage"`
	RemainingPercentage *float64 `json:"remaining_percentage"`
	TotalInputTokens    *int     `json:"total_input_tokens"`
	CurrentUsage        *struct {
		InputTokens              int `json:"input_tokens"`
		CacheCreationInputTokens int `json:"cache_creation_input_tokens"`
		CacheReadInputTokens     int `json:"cache_read_input_tokens"`
	} `json:"current_usage"`
}

func (c ccContextSnapshot) usage() (ContextUsage, bool) {
	var used int
	if c.TotalInputTokens != nil {
		used = *c.TotalInputTokens
	} else if c.CurrentUsage != nil {
		used = c.CurrentUsage.InputTokens + c.CurrentUsage.CacheCreationInputTokens + c.CurrentUsage.CacheReadInputTokens
	}
	if c.WindowSize <= 0 || used <= 0 {
		return ContextUsage{}, false
	}
	var percent float64
	switch {
	case c.UsedPercentage != nil:
		percent = *c.UsedPercentage
	case c.RemainingPercentage != nil:
		percent = 100 - *c.RemainingPercentage
	default:
		return ContextUsage{}, false
	}
	if percent < 0 || percent > 100 {
		return ContextUsage{}, false
	}
	return ContextUsage{Percent: percent, UsedTokens: used, WindowSize: c.WindowSize}, true
}
