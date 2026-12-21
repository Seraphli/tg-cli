package cmd

import (
	"fmt"
	"io"
	"path/filepath"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/Seraphli/tg-cli/cmd/helpers"
	"github.com/Seraphli/tg-cli/cmd/stores"
	"github.com/Seraphli/tg-cli/internal/config"
	"github.com/Seraphli/tg-cli/internal/injector"
	"github.com/Seraphli/tg-cli/internal/logger"
	"github.com/Seraphli/tg-cli/internal/markdown"
	"github.com/Seraphli/tg-cli/internal/notify"
	"github.com/Seraphli/tg-cli/internal/pairing"
	"github.com/Seraphli/tg-cli/internal/telegram"
	"github.com/gotd/td/tg"
	"gopkg.in/natefinch/lumberjack.v2"
)

var typingLogWriter io.Writer

func initTypingLog(configDir string) {
	typingLogWriter = &lumberjack.Logger{
		Filename:   filepath.Join(configDir, "typing.log"),
		MaxSize:    5,
		MaxBackups: 3,
		Compress:   false,
	}
}

func typingLog(format string, args ...interface{}) {
	if typingLogWriter == nil {
		return
	}
	ts := time.Now().Format(time.RFC3339)
	msg := fmt.Sprintf(format, args...)
	typingLogWriter.Write([]byte(fmt.Sprintf("[%s] %s\n", ts, msg)))
}

// sendTypingForTarget sends typing action for a specific session target.
// Returns the chatID key used (for dedup tracking), or 0 if not sent.
func sendTypingForTarget(bot *telegram.Client, info stores.SessionInfo, routes *config.Routes, sentChats map[int64]bool) int64 {
	if info.Name != "" {
		if route, ok := routes.NameRouteMap[info.Name]; ok {
			key := route.ChatID*1000 + int64(route.TopicID)
			if sentChats != nil && sentChats[key] {
				return 0
			}
			err := typing(bot, route.ChatID, route.TopicID)
			if err != nil {
				typingLog("Typing send failed: chat=%d topic=%d target=%s err=%v", route.ChatID, route.TopicID, info.TmuxTarget, telegram.ErrorCategory(err))
				return 0
			}
			typingLog("Typing sent: chat=%d topic=%d target=%s", route.ChatID, route.TopicID, info.TmuxTarget)
			return key
		}
	}
	// Unbound session — use default chat
	defaultChatIDStr := pairing.GetDefaultChatID()
	if defaultChatIDStr == "" {
		return 0
	}
	chatID, _ := strconv.ParseInt(defaultChatIDStr, 10, 64)
	if chatID == 0 {
		return 0
	}
	if sentChats != nil && sentChats[chatID] {
		return 0
	}
	err := typing(bot, chatID, 0)
	if err != nil {
		typingLog("Typing send failed: chat=%d target=%s err=%v", chatID, info.TmuxTarget, telegram.ErrorCategory(err))
		return 0
	}
	typingLog("Typing sent: chat=%d target=%s", chatID, info.TmuxTarget)
	return chatID
}

// restoreSessionState brings persisted AGY targets and queues onto the managed socket before serving requests.
func restoreSessionState(bs *BotState, managedSocket string) error {
	bs.SessionState.LoadFromFile()
	bs.InjectQueue.Load()
	for id, info := range bs.SessionState.All() {
		pane := info.TmuxTarget
		if info.Backend != "agy" || !strings.HasPrefix(pane, "%") || strings.Contains(pane, "@") {
			continue
		}
		target := injector.FormatTarget(injector.TmuxTarget{PaneID: pane, Socket: managedSocket})
		var reason string
		switch {
		case managedSocket == "":
			reason = "managed tmux socket unavailable"
		case helpers.GetPaneCommand(target) != "agy":
			reason = "managed pane is absent or is not running Antigravity"
		default:
			_, liveID := helpers.AGYTitleState(helpers.GetPaneTitle(target))
			if id != "agy-pane-"+pane && (!helpers.ValidAGYID(id) || liveID != id) {
				reason = "live Antigravity conversation ID does not match"
			}
		}
		if reason != "" {
			target = ""
		}
		// Write the queue first so the persisted legacy session can retry an interrupted migration.
		if err := bs.InjectQueue.RestoreTargetKey(pane, target); err != nil {
			return fmt.Errorf("restore Antigravity queue for %s: %w", pane, err)
		}
		if reason == "" {
			if err := bs.SessionState.RegisterAGY(id, target, "", ""); err != nil {
				return fmt.Errorf("restore Antigravity session target %s: %w", target, err)
			}
		} else {
			if err := bs.SessionState.Remove(id); err != nil {
				return fmt.Errorf("remove stale Antigravity session target %s: %w", pane, err)
			}
			bs.SessionState.ClearPendingName(pane)
			logger.Info(fmt.Sprintf("Removed legacy Antigravity session: %s -> %s (%s)", id, pane, reason))
		}
	}
	bs.SessionState.ValidateAlive()
	cleanStaleRoutes(bs)
	bs.InjectQueue.ClearDeadTargets(injector.TargetExists)
	return nil
}

// cleanStaleRoutes is a no-op. Routes are permanent — never delete NameRouteMap entries automatically.
// Users manage routes via /bot_bind and /bot_unbind.
func cleanStaleRoutes(bs *BotState) {
	// Routes are permanent — never delete NameRouteMap entries automatically.
	// Users manage routes via /bot_bind and /bot_unbind.
}

// checkSessionVersion checks a single session for CC version updates.
func checkSessionVersion(bs *BotState, tmuxTarget string) {
	time.Sleep(2 * time.Second)
	_, found := bs.SessionState.FindByTarget(tmuxTarget)
	if !found {
		return
	}
	current := helpers.ReadSessionCCVersion(tmuxTarget)
	if current == "" {
		return
	}
	latest := helpers.GetInstalledCCVersion()
	if latest == "" || current == latest {
		return
	}
	notifyKey := current + "→" + latest
	if prev, ok := bs.VersionNotified.Load(tmuxTarget); ok && prev.(string) == notifyKey {
		return
	}
	bs.VersionNotified.Store(tmuxTarget, notifyKey)
	logger.Info(fmt.Sprintf("CC version update detected: target=%s current=%s latest=%s", tmuxTarget, current, latest))
	sendVersionNotification(bs, tmuxTarget, current, latest)
}

func sendVersionNotification(bs *BotState, tmuxTarget, current, latest string) {
	chat, topicID := helpers.ResolveChat(bs.SessionState, tmuxTarget)
	if chat == 0 {
		return
	}
	sel := helpers.Keyboard(helpers.Row(
		helpers.Button("🔄 Upgrade", "upgrade", tmuxTarget),
	))
	paneLabel := notify.FormatPaneID(tmuxTarget)
	if info := bs.SessionState.FindInfoByTarget(tmuxTarget); info != nil && info.Name != "" {
		name := info.Name
		if utf8.RuneCountInString(name) > 128 {
			name = string([]rune(name)[:127]) + "…"
		}
		paneLabel += " (" + name + ")"
	}
	// Escape dynamic fields; text uses only <b> and plain content valid in both rich and legacy HTML
	text := fmt.Sprintf("🆕 CC update available\n📟 %s\n\n<b>%s</b> → <b>%s</b>",
		markdown.EscapeRich(paneLabel), markdown.EscapeRich(current), markdown.EscapeRich(latest))
	helpers.RetrySendRich(bs.Bot, chat, text, helpers.RichSendOpts{
		TopicID:    topicID,
		Markup:     sel,
		LegacyHTML: text,
	})
}

func typing(b *telegram.Client, id int64, topic int) error {
	return b.WithPeer(b.Context, id, func(peer tg.InputPeerClass) error {
		r := &tg.MessagesSetTypingRequest{Peer: peer, Action: &tg.SendMessageTypingAction{}}
		if topic > 0 {
			r.SetTopMsgID(topic)
		}
		ok, err := b.MessagesSetTyping(b.Context, r)
		if err == nil && !ok {
			return telegram.ErrRejected
		}
		return err
	})
}
