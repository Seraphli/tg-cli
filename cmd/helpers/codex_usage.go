package helpers

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"
)

const defaultCodexAPIURL = "https://chatgpt.com/backend-api/wham/usage"

// CodexWindow holds usage data for a single rate-limit window.
type CodexWindow struct {
	UsedPercent        float64 `json:"used_percent"`
	LimitWindowSeconds int     `json:"limit_window_seconds"`
	ResetAt            int64   `json:"reset_at"`
}

// CodexRateLimit holds the primary and secondary usage windows for Codex.
type CodexRateLimit struct {
	PrimaryWindow   *CodexWindow `json:"primary_window"`
	SecondaryWindow *CodexWindow `json:"secondary_window"`
}

// CodexUsageResponse is the top-level Codex usage API response.
type CodexUsageResponse struct {
	RateLimit CodexRateLimit `json:"rate_limit"`
}

// readCodexToken reads the Codex access token and account ID from auth.json.
func readCodexToken(codexHome string) (accessToken, accountID string, err error) {
	if codexHome == "" {
		codexHome = os.Getenv("CODEX_HOME")
	}
	if codexHome == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", "", err
		}
		codexHome = filepath.Join(home, ".codex")
	}
	authPath := filepath.Join(codexHome, "auth.json")
	data, err := os.ReadFile(authPath)
	if err != nil {
		if os.IsNotExist(err) {
			return "", "", fmt.Errorf("%w: %s", ErrCredentialUnavailable, err)
		}
		return "", "", fmt.Errorf("cannot read Codex auth file: %w", err)
	}
	var auth struct {
		AuthMode string `json:"auth_mode"`
		Tokens   struct {
			AccessToken string `json:"access_token"`
			AccountID   string `json:"account_id"`
		} `json:"tokens"`
	}
	if err := json.Unmarshal(data, &auth); err != nil {
		return "", "", fmt.Errorf("cannot parse Codex auth file: %w", err)
	}
	if auth.AuthMode != "chatgpt" {
		return "", "", fmt.Errorf("%w: auth_mode is %q, expected chatgpt", ErrCredentialUnavailable, auth.AuthMode)
	}
	if auth.Tokens.AccessToken == "" {
		return "", "", fmt.Errorf("%w: Codex access token is empty", ErrCredentialUnavailable)
	}
	return auth.Tokens.AccessToken, auth.Tokens.AccountID, nil
}

// FetchCodexUsage fetches Codex usage from the ChatGPT backend API.
// Uses in-memory cache; apiURL overrides the default endpoint when non-empty.
func FetchCodexUsage(cache *UsageCacheEntry, apiURL string) (string, *UsageCacheEntry, error) {
	if cache != nil && time.Since(cache.FetchedAt) < 60*time.Second {
		formatted, err := formatCodexUsage(cache.Data)
		return formatted, cache, err
	}
	token, accountID, err := readCodexToken("")
	if err != nil {
		return "", cache, err
	}
	if apiURL == "" {
		apiURL = defaultCodexAPIURL
	}
	req, err := http.NewRequest("GET", apiURL, nil)
	if err != nil {
		return "", cache, fmt.Errorf("build Codex request: %w", err)
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("User-Agent", "codex-cli")
	if accountID != "" {
		req.Header.Set("ChatGPT-Account-Id", accountID)
	}
	client := &http.Client{Timeout: 15 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		return "", cache, fmt.Errorf("Codex API request failed: %w", err)
	}
	defer resp.Body.Close()
	bodyBytes, err := io.ReadAll(resp.Body)
	if err != nil {
		return "", cache, fmt.Errorf("read Codex response: %w", err)
	}
	if resp.StatusCode == http.StatusUnauthorized {
		return "", cache, fmt.Errorf("Codex token expired, restart Codex CLI to re-login")
	}
	if resp.StatusCode != http.StatusOK {
		return "", cache, fmt.Errorf("Codex API error: %d", resp.StatusCode)
	}
	newCache := &UsageCacheEntry{Data: bodyBytes, FetchedAt: time.Now()}
	formatted, err := formatCodexUsage(bodyBytes)
	return formatted, newCache, err
}

// formatCodexUsage parses the Codex usage API JSON and returns a formatted message.
func formatCodexUsage(data []byte) (string, error) {
	var resp CodexUsageResponse
	if err := json.Unmarshal(data, &resp); err != nil {
		return "", fmt.Errorf("parse Codex response: %w", err)
	}
	var sb strings.Builder
	sb.WriteString("📊 Codex Usage\n")
	for _, w := range []*CodexWindow{resp.RateLimit.PrimaryWindow, resp.RateLimit.SecondaryWindow} {
		if w == nil {
			continue
		}
		label := codexWindowLabel(w.LimitWindowSeconds)
		resetTime := formatCodexResetTime(w.ResetAt)
		sb.WriteString(fmt.Sprintf("\n%s: %d%% used\n⏰ Resets %s\n", label, int(w.UsedPercent), resetTime))
	}
	result := strings.TrimRight(sb.String(), "\n")
	if result == "📊 Codex Usage" {
		return "", fmt.Errorf("no Codex usage data in response")
	}
	return result, nil
}

// codexWindowLabel converts a limit window duration in seconds to a human-readable label.
func codexWindowLabel(limitSeconds int) string {
	if limitSeconds <= 21600 {
		return "Current session"
	}
	if limitSeconds <= 604800 {
		return "Current week"
	}
	return fmt.Sprintf("%ds window", limitSeconds)
}
