package config

import (
	"encoding/hex"
	"encoding/json"
	"errors"
	"math"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"time"
)

type NameRoute struct {
	ChatID        int64  `json:"chatId"`
	TopicID       int    `json:"topicId,omitempty"`
	ToolNotifyOff bool   `json:"toolNotifyOff,omitempty"`
	Title         string `json:"title,omitempty"` // chat title: stored at bind time, by the startup fill, overwritten by new_chat_title
}

type Credentials struct {
	BotToken     string       `json:"botToken"`
	PairingAllow PairingAllow `json:"pairingAllow"`
	Port         int          `json:"port"`
	APIToken     string       `json:"apiToken,omitempty"`
	APIID        *int         `json:"api_id,omitempty"`
	APIHash      *string      `json:"api_hash,omitempty"`
}

// TelegramApp resolves application credentials without persisting defaults.
func (c Credentials) TelegramApp() (int, string, error) {
	if c.APIID == nil && c.APIHash == nil {
		return 2040, "b18441a1ff607e10a989891a5462e627", nil
	}
	if c.APIID == nil || c.APIHash == nil {
		return 0, "", errors.New("api_id and api_hash must be set together")
	}
	if *c.APIID <= 0 || *c.APIID > math.MaxInt32 {
		return 0, "", errors.New("invalid api_id")
	}
	var raw [16]byte
	if len(*c.APIHash) != hex.EncodedLen(len(raw)) {
		return 0, "", errors.New("invalid api_hash")
	}
	if _, err := hex.Decode(raw[:], []byte(*c.APIHash)); err != nil {
		return 0, "", errors.New("invalid api_hash")
	}
	return *c.APIID, *c.APIHash, nil
}

// Routes is routes.json: the session bindings.
type Routes struct {
	NameRouteMap  map[string]NameRoute `json:"nameRouteMap,omitempty"`
	ForumTopics   map[string]int       `json:"forumTopics,omitempty"` // "<chat id>|<session name>" -> forum topic (thread) id; independent of the current route
	MailboxChatID int64                `json:"mailboxChatId,omitempty"`
}

type PairingAllow struct {
	IDs           []string `json:"ids"`
	DefaultChatID string   `json:"defaultChatId"`
}

var ConfigDir string // Set by root command PersistentPreRun

func GetConfigDir() string {
	if ConfigDir != "" {
		return ConfigDir
	}
	home, _ := os.UserHomeDir()
	return filepath.Join(home, ".tg-cli")
}

// UpgradeFlagPath returns the path of the upgrade-in-progress sentinel file.
func UpgradeFlagPath() string {
	return filepath.Join(GetConfigDir(), "upgrading")
}

// UpgradeFlagActive returns true if an upgrade sentinel exists and was written within the last 60 seconds.
func UpgradeFlagActive() bool {
	data, err := os.ReadFile(UpgradeFlagPath())
	if err != nil {
		return false
	}
	ts, err := strconv.ParseInt(strings.TrimSpace(string(data)), 10, 64)
	if err != nil {
		return false
	}
	return time.Now().Unix()-ts < 60
}

func ensureConfigDir() error {
	dir := GetConfigDir()
	return os.MkdirAll(dir, 0755)
}

type AppConfig struct {
	WhisperPath         string   `json:"whisperPath"`
	ModelPath           string   `json:"modelPath"`
	Language            string   `json:"language"`
	FFmpegPath          string   `json:"ffmpegPath"`
	WhisperPrompt       string   `json:"whisperPrompt"`
	VoicePrefix         string   `json:"voicePrefix"`
	ToolNotifyList      []string `json:"toolNotifyList,omitempty"`
	ToolNotifyEnabled   *bool    `json:"toolNotifyEnabled,omitempty"`
	ClaudeCommand       string   `json:"claudeCommand"`
	DefaultSessionName  string   `json:"defaultSessionName"`
	DefaultWorkDir      string   `json:"defaultWorkDir"`
	VoiceEngine         string   `json:"voiceEngine"`
	SherpaOnnxPath      string   `json:"sherpaOnnxPath"`
	SenseVoiceModelPath string   `json:"senseVoiceModelPath"`
	VoiceRetainCount    int      `json:"voiceRetainCount,omitempty"`
	VoiceAPIBaseURL     string   `json:"voiceApiBaseUrl,omitempty"`
	VoiceAPIKey         string   `json:"voiceApiKey,omitempty"`
	VoiceAPIModel       string   `json:"voiceApiModel,omitempty"`
	CWDSource           string   `json:"cwdSource,omitempty"`
	PaginationMaxRunes  int      `json:"paginationMaxRunes,omitempty"`
	ToolLineMaxRunes    int      `json:"toolLineMaxRunes,omitempty"`
	NotifyFormat        string   `json:"notifyFormat,omitempty"` // "html" (default) or "raw"
	DisplayName         string   `json:"displayName,omitempty"`
	UsageSource         string   `json:"usageSource,omitempty"` // "tmux" (default) or "api"
	ToolNotifyCompact   bool     `json:"toolNotifyCompact,omitempty"`
	CompactToolMaxLen   int      `json:"compactToolMaxLen,omitempty"` // compact tool-line character (rune) budget; default 50
	StreamThrottleMs    int      `json:"streamThrottleMs,omitempty"`  // min ms between TG edits of a streaming message; default 1000
	RichMaxRunes        int      `json:"richMaxRunes,omitempty"`      // max rune count for a rich message body; default 30000 (headroom under 32768)
	// MessageArchiveEnabled toggles the SQLite message archive. Pointer so an absent key defaults to
	// ENABLED (mirrors ToolNotifyEnabled).
	MessageArchiveEnabled *bool `json:"messageArchiveEnabled,omitempty"`
	// BusyIndicator toggles the per-chat busy status message. Pointer so an absent key defaults to
	// ENABLED (mirrors MessageArchiveEnabled).
	BusyIndicator *bool `json:"busyIndicator,omitempty"`
}

// ArchiveEnabled reports whether the SQLite message archive is on. Absent (nil) or true both mean on.
func (c AppConfig) ArchiveEnabled() bool {
	return c.MessageArchiveEnabled == nil || *c.MessageArchiveEnabled
}

// BusyIndicatorEnabled reports whether the busy status indicator is on. Absent (nil) defaults to on.
func (c AppConfig) BusyIndicatorEnabled() bool {
	return c.BusyIndicator == nil || *c.BusyIndicator
}

// MessageDBPath is the path of the SQLite message archive database.
func MessageDBPath() string {
	return filepath.Join(GetConfigDir(), "messages.db")
}

type appConfigSnapshot struct {
	cfg     AppConfig
	path    string
	hasFile bool
	mtime   time.Time
}

// appConfigCache stores the last loaded config and its file identity for dynamic reload support.
var appConfigCache atomic.Pointer[appConfigSnapshot]

func GetConfigPath() string {
	return filepath.Join(GetConfigDir(), "config.json")
}

func loadAppConfigFromDisk(path string) (AppConfig, error) {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0755); err != nil {
		return AppConfig{}, err
	}
	data, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return AppConfig{
			FFmpegPath:         "ffmpeg",
			VoicePrefix:        "🗣️",
			ClaudeCommand:      "claude",
			DefaultSessionName: "tg-cli",
			DefaultWorkDir:     filepath.Join(dir, "workspace"),
			VoiceEngine:        "whisper",
			RichMaxRunes:       30000,
		}, nil
	}
	if err != nil {
		return AppConfig{}, err
	}
	var cfg AppConfig
	if err := json.Unmarshal(data, &cfg); err != nil {
		return AppConfig{}, err
	}
	if cfg.FFmpegPath == "" {
		cfg.FFmpegPath = "ffmpeg"
	}
	if cfg.VoicePrefix == "" {
		cfg.VoicePrefix = "🗣️"
	}
	if cfg.ClaudeCommand == "" {
		cfg.ClaudeCommand = "claude"
	}
	if cfg.DefaultSessionName == "" {
		cfg.DefaultSessionName = "tg-cli"
	}
	if cfg.DefaultWorkDir == "" {
		cfg.DefaultWorkDir = filepath.Join(dir, "workspace")
	}
	if cfg.VoiceEngine == "" {
		cfg.VoiceEngine = "whisper"
	}
	if cfg.VoiceRetainCount == 0 {
		cfg.VoiceRetainCount = 5
	}
	if cfg.CWDSource == "" {
		cfg.CWDSource = "tmux"
	}
	if cfg.RichMaxRunes == 0 {
		cfg.RichMaxRunes = 30000 // headroom under the 32768 API limit for header and tag markup
	}
	return cfg, nil
}

// LoadAppConfig returns config from cache if available and file unchanged, otherwise loads from disk.
func LoadAppConfig() (AppConfig, error) {
	path := GetConfigPath()
	info, statErr := os.Stat(path)
	if cached := appConfigCache.Load(); cached != nil && cached.path == path {
		switch {
		case statErr == nil:
			if cached.hasFile && info.ModTime().Equal(cached.mtime) {
				return cached.cfg, nil
			}
		case os.IsNotExist(statErr):
			if !cached.hasFile {
				return cached.cfg, nil
			}
		default:
			return cached.cfg, nil
		}
	}
	cfg, err := loadAppConfigFromDisk(path)
	if err != nil {
		return cfg, err
	}
	storeAppConfigSnapshot(path, cfg, info)
	return cfg, nil
}

func storeAppConfigSnapshot(path string, cfg AppConfig, info os.FileInfo) {
	snapshot := &appConfigSnapshot{cfg: cfg, path: path, hasFile: info != nil}
	if info != nil {
		snapshot.mtime = info.ModTime()
	}
	appConfigCache.Store(snapshot)
}

// ReloadAppConfig clears the cache and reloads config from disk.
func ReloadAppConfig() (AppConfig, error) {
	appConfigCache.Store(nil)
	return LoadAppConfig()
}

// UpdateAppConfigCache updates the in-memory cache with the given config.
func UpdateAppConfigCache(cfg AppConfig) {
	path := GetConfigPath()
	info, _ := os.Stat(path)
	storeAppConfigSnapshot(path, cfg, info)
}

// MigrateChat changes oldID to newID in every route and in the default chat. The two files are two changes: if the
// second fails the first stays, and the next send to the old id raises the same migration again.
func MigrateChat(oldID, newID int64) (bool, error) {
	var changed bool
	storeMu.Lock()
	defer storeMu.Unlock()
	routesErr := routesStore.update(func(r *Routes) bool {
		for k, v := range r.NameRouteMap {
			if v.ChatID == oldID {
				v.ChatID = newID
				r.NameRouteMap[k] = v
				changed = true
			}
		}
		return changed
	})
	credsErr := credsStore.update(func(c *Credentials) bool {
		if c.PairingAllow.DefaultChatID != strconv.FormatInt(oldID, 10) {
			return false
		}
		changed = true
		c.PairingAllow.DefaultChatID = strconv.FormatInt(newID, 10)
		return true
	})
	return changed, errors.Join(routesErr, credsErr)
}

// ForumTopicKey is the ForumTopics key for a session name in a group.
func ForumTopicKey(chatID int64, name string) string {
	return strconv.FormatInt(chatID, 10) + "|" + name
}

// SetChatTitle stores title in every route whose chat id is chatID (new_chat_title service message).
func SetChatTitle(chatID int64, title string) error {
	return UpdateRoutes(func(r *Routes) bool {
		changed := false
		for k, v := range r.NameRouteMap {
			if v.ChatID == chatID && v.Title != title {
				v.Title = title
				r.NameRouteMap[k] = v
				changed = true
			}
		}
		return changed
	})
}

// FillEmptyTitles sets titles[chat id] on every route whose title is still empty. It changes the CURRENT routes, so
// a change made while the caller fetched the titles is kept.
func FillEmptyTitles(titles map[int64]string) error {
	return UpdateRoutes(func(r *Routes) bool {
		changed := false
		for k, v := range r.NameRouteMap {
			if t := titles[v.ChatID]; v.Title == "" && t != "" {
				v.Title = t
				r.NameRouteMap[k] = v
				changed = true
			}
		}
		return changed
	})
}

func SaveAppConfig(cfg AppConfig) error {
	path := GetConfigPath()
	if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
		return err
	}
	data, err := json.MarshalIndent(cfg, "", "  ")
	if err != nil {
		return err
	}
	if err := os.WriteFile(path, data, 0644); err != nil {
		return err
	}
	info, _ := os.Stat(path)
	storeAppConfigSnapshot(path, cfg, info)
	return nil
}
