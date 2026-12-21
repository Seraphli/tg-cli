package helpers

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// UsageCacheEntry holds cached usage API response.
type UsageCacheEntry struct {
	Data      []byte
	FetchedAt time.Time
}

// formatCodexResetTime formats a Unix timestamp as a local reset time string.
func formatCodexResetTime(unixSec int64) string {
	t := time.Unix(unixSec, 0).Local()
	tz := GetIANATimezone()
	now := time.Now()
	if t.Year() == now.Year() && t.YearDay() == now.YearDay() {
		return t.Format("3pm") + " (" + tz + ")"
	}
	return t.Format("Jan 2, 3pm") + " (" + tz + ")"
}

// MergedUsageOptions holds overridable parameters for FetchMergedUsage.
type MergedUsageOptions struct {
	ClaudeCredsPath string
	ClaudeAPIURL    string
	CodexAPIURL     string
}

// FetchMergedUsage fetches combined Claude and Codex usage, preferring statusline data for Claude.
func FetchMergedUsage(claudeCache *UsageCacheEntry, codexCache *UsageCacheEntry) (string, *UsageCacheEntry, *UsageCacheEntry, error) {
	home, _ := os.UserHomeDir()
	return fetchMergedUsageWith(claudeCache, codexCache, MergedUsageOptions{
		ClaudeCredsPath: filepath.Join(home, ".claude", ".credentials.json"),
	})
}

// FetchMergedUsageWith fetches combined Claude and Codex usage with custom options.
func FetchMergedUsageWith(claudeCache *UsageCacheEntry, codexCache *UsageCacheEntry, opts MergedUsageOptions) (string, *UsageCacheEntry, *UsageCacheEntry, error) {
	return fetchMergedUsageWith(claudeCache, codexCache, opts)
}

// fetchMergedUsageWith is the internal implementation of FetchMergedUsage.
// It prefers statusline context data for Claude usage; falls back to API if unavailable.
func fetchMergedUsageWith(claudeCache *UsageCacheEntry, codexCache *UsageCacheEntry, opts MergedUsageOptions) (string, *UsageCacheEntry, *UsageCacheEntry, error) {
	var claudeSection string
	var claudeErr error

	rl, err := ReadStatuslineRateLimits()
	if err == nil && rl != nil {
		claudeSection = formatStatuslineUsage(rl)
	} else {
		claudeSection, claudeCache, claudeErr = FetchClaudeUsage(claudeCache, opts.ClaudeCredsPath, opts.ClaudeAPIURL)
	}

	codexSection, codexCache, codexErr := FetchCodexUsage(codexCache, opts.CodexAPIURL)

	claudeSkip := claudeErr != nil && errors.Is(claudeErr, ErrCredentialUnavailable)
	codexSkip := codexErr != nil && errors.Is(codexErr, ErrCredentialUnavailable)
	claudeRealErr := claudeErr != nil && !claudeSkip
	codexRealErr := codexErr != nil && !codexSkip

	if claudeSection == "" && codexSection == "" {
		if claudeSkip && codexSkip {
			return "", claudeCache, codexCache, fmt.Errorf("No usage credentials found")
		}
		if claudeRealErr {
			return "", claudeCache, codexCache, claudeErr
		}
		if codexRealErr {
			return "", claudeCache, codexCache, codexErr
		}
		return "", claudeCache, codexCache, fmt.Errorf("No usage credentials found")
	}

	var sb strings.Builder
	if claudeSection != "" {
		sb.WriteString(claudeSection)
	}
	if codexSection != "" {
		if sb.Len() > 0 {
			sb.WriteString("\n\n")
		}
		sb.WriteString(codexSection)
	}
	if claudeSection != "" && codexRealErr {
		sb.WriteString(fmt.Sprintf("\n\n⚠️ Codex: %s", codexErr.Error()))
	}
	if codexSection != "" && claudeRealErr {
		sb.WriteString(fmt.Sprintf("\n\n⚠️ Claude: %s", claudeErr.Error()))
	}
	return sb.String(), claudeCache, codexCache, nil
}

// GetIANATimezone returns the IANA timezone name (e.g., "Asia/Shanghai").
func GetIANATimezone() string {
	link, err := os.Readlink("/etc/localtime")
	if err == nil {
		if idx := strings.Index(link, "zoneinfo/"); idx >= 0 {
			return link[idx+len("zoneinfo/"):]
		}
	}
	zone, _ := time.Now().Zone()
	return zone
}
