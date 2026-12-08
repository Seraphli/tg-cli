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
)

type ContextUsage struct {
	Percent    float64 `json:"percent"`
	UsedTokens int     `json:"used_tokens"`
	WindowSize int     `json:"window_size"`
	Official   bool    `json:"official,omitempty"`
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
	return writeContextSnapshot(sessionID, backend, usage, time.Time{})
}

// WriteAGYContextEstimate publishes an estimate only when no official value covers this turn.
func WriteAGYContextEstimate(sessionID string, usage ContextUsage, since time.Time) error {
	usage.Official = false
	return writeContextSnapshot(sessionID, "agy", usage, since)
}

func writeContextSnapshot(sessionID, backend string, usage ContextUsage, preserveOfficialSince time.Time) error {
	path, err := contextSnapshotPath(sessionID)
	if err != nil {
		return err
	}
	if usage.UsedTokens < 0 || usage.WindowSize <= 0 || usage.Percent < 0 ||
		math.IsNaN(usage.Percent) || math.IsInf(usage.Percent, 0) {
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
	if !preserveOfficialSince.IsZero() && HasAGYOfficialContextSince(sessionID, preserveOfficialSince) {
		return nil
	}
	f, err := os.CreateTemp(dir, ".context-*.json")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	snapshot := struct {
		Backend string `json:"backend"`
		ContextUsage
	}{backend, usage}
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
	observed := time.Now()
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
	path, err := contextSnapshotPath(sessionID)
	if err != nil {
		return ContextUsage{}, time.Time{}, false
	}
	f, err := os.Open(path)
	if err != nil {
		return ContextUsage{}, time.Time{}, false
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return ContextUsage{}, time.Time{}, false
	}
	var fields struct {
		Backend     string `json:"backend"`
		LegacyLabel string `json:"label"`
		ContextUsage
		ccContextSnapshot
		ContextTokens float64 `json:"context_tokens"`
		ContextWindow float64 `json:"context_window"`
		ReserveTokens float64 `json:"reserve_tokens"`
	}
	if err := json.NewDecoder(f).Decode(&fields); err != nil {
		return ContextUsage{}, time.Time{}, false
	}
	switch fields.Backend {
	case "pi":
		window := fields.ContextWindow - fields.ReserveTokens
		if window > 0 {
			percent := int(fields.ContextTokens / window * 100)
			return ContextUsage{Percent: float64(percent), UsedTokens: int(fields.ContextTokens), WindowSize: int(window)}, info.ModTime(), true
		}
	case "agy":
		usage := fields.ContextUsage
		if usage.WindowSize > 0 && usage.UsedTokens >= 0 && usage.Percent >= 0 {
			// Older AGY snapshots encoded provenance in their display label.
			if fields.LegacyLabel == "Context window" || fields.LegacyLabel == "Auto-compact" {
				usage.Official = true
			}
			return usage, info.ModTime(), true
		}
	case "", "cc":
		usage, ok := fields.ccContextSnapshot.usage()
		return usage, info.ModTime(), ok
	}
	return ContextUsage{}, time.Time{}, false
}

// ReadSessionContextUsage resolves usage from the registered backend and transcript.
func ReadSessionContextUsage(sessionID string, info *stores.SessionInfo) (ContextUsage, bool) {
	if info != nil && info.Backend == "codex" && info.TranscriptPath != "" {
		return ReadCodexContextUsage(info.TranscriptPath)
	}
	return ReadContextSnapshot(sessionID)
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
