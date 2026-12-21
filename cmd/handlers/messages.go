package handlers

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode/utf16"
	"unicode/utf8"

	"github.com/Seraphli/tg-cli/cmd/helpers"
	"github.com/Seraphli/tg-cli/cmd/stores"
	"github.com/Seraphli/tg-cli/cmd/types"
	"github.com/Seraphli/tg-cli/internal/config"
	"github.com/Seraphli/tg-cli/internal/injector"
	"github.com/Seraphli/tg-cli/internal/logger"
	"github.com/Seraphli/tg-cli/internal/notify"
	"github.com/Seraphli/tg-cli/internal/pairing"
	"github.com/Seraphli/tg-cli/internal/telegram"
	"github.com/Seraphli/tg-cli/internal/voice"
	"github.com/gotd/td/fileid"
	"github.com/gotd/td/tg"
)

func isTopicRootReply(msg *tg.Message) bool {
	r, ok := msg.ReplyTo.(*tg.MessageReplyHeader)
	return ok && r.ForumTopic && r.ReplyToMsgID > 0 && r.ReplyToMsgID == topicOf(msg)
}

// resolveGroupTarget finds the unique bound tmux target for a group/topic chat.
func resolveGroupTarget(bs *types.BotState, chatID int64, topicID int) (string, injector.TmuxTarget, error) {
	routes, _ := config.LoadRoutes()
	var targets []string
	for key, route := range routes.NameRouteMap {
		if route.ChatID != chatID {
			continue
		}
		if route.TopicID != topicID {
			continue
		}
		var tmuxTarget string
		info := bs.SessionState.FindByName(key)
		if info != nil {
			tmuxTarget = info.TmuxTarget
		} else {
			sessionInfo := bs.SessionState.FindInfoByID(key)
			if sessionInfo != nil {
				tmuxTarget = sessionInfo.TmuxTarget
			}
		}
		if tmuxTarget == "" {
			continue
		}
		target, err := injector.ParseTarget(tmuxTarget)
		if err != nil || !injector.SessionExists(target) {
			continue
		}
		normalized := notify.FormatPaneID(tmuxTarget)
		found := false
		for _, t := range targets {
			if notify.FormatPaneID(t) == normalized {
				found = true
				break
			}
		}
		if !found {
			targets = append(targets, tmuxTarget)
		}
	}
	if len(targets) == 0 && topicID != 0 {
		for key, route := range routes.NameRouteMap {
			if route.ChatID != chatID || route.TopicID != 0 {
				continue
			}
			var tmuxTarget string
			info := bs.SessionState.FindByName(key)
			if info != nil {
				tmuxTarget = info.TmuxTarget
			} else {
				sessionInfo := bs.SessionState.FindInfoByID(key)
				if sessionInfo != nil {
					tmuxTarget = sessionInfo.TmuxTarget
				}
			}
			if tmuxTarget == "" {
				continue
			}
			target, err := injector.ParseTarget(tmuxTarget)
			if err != nil || !injector.SessionExists(target) {
				continue
			}
			normalized := notify.FormatPaneID(tmuxTarget)
			found := false
			for _, t := range targets {
				if notify.FormatPaneID(t) == normalized {
					found = true
					break
				}
			}
			if !found {
				targets = append(targets, tmuxTarget)
			}
		}
	}
	if len(targets) == 0 {
		return "", injector.TmuxTarget{}, fmt.Errorf("no targets bound")
	}
	if len(targets) > 1 {
		return "", injector.TmuxTarget{}, fmt.Errorf("multiple sessions bound")
	}
	target, err := injector.ParseTarget(targets[0])
	if err != nil || !injector.SessionExists(target) {
		return "", injector.TmuxTarget{}, fmt.Errorf("session not found")
	}
	return targets[0], target, nil
}

// downloadAudio, transcribeFn and transcribeWithEngineFn are package-level vars so handler tests can
// inject mocks (A3).
var downloadAudio = func(bot *telegram.Client, src *incoming, fileID, ext string) (string, error) {
	path := filepath.Join(os.TempDir(), fmt.Sprintf("tg-cli-voice-%d.%s", time.Now().UnixNano(), filepath.Base(ext)))
	if err := downloadWithRetry(bot, src, fileID, path); err != nil {
		return "", fmt.Errorf("audio download failed: %s", telegram.ErrorKind(err))
	}
	return path, nil
}

var transcribeFn = voice.Transcribe
var transcribeWithEngineFn = voice.TranscribeWithEngine

// processUserInputFn is a package-level var (A3-style seam) so tests can mock the handoff from a
// successful transcription to the shared input-processing path without exercising its full logic.
var processUserInputFn = processUserInput

// mediaFile returns the original Telegram file reference. Inline stripped
// previews have no downloadable location, so exclude them from selection.
func mediaFile(m *tg.Message) (id, name, mime string, err error) {
	ref, err := telegram.MediaID(m)
	if err != nil {
		return "", "", "", err
	}
	id, err = fileid.EncodeFileID(ref)
	if media, ok := m.Media.(*tg.MessageMediaDocument); ok {
		d := media.Document.(*tg.Document)
		for _, attr := range d.Attributes {
			if a, ok := attr.(*tg.DocumentAttributeFilename); ok {
				name = filepath.Base(a.FileName)
			}
		}
		if name == "" || name == "." || name == ".." || name == "/" {
			name = fmt.Sprintf("document_%d", d.ID)
		}
		return id, name, d.MimeType, err
	}
	return id, fmt.Sprintf("photo_%d.jpg", time.Now().UnixNano()), "image/jpeg", err
}

func isAudioDocument(name, mime string) bool {
	if strings.HasPrefix(mime, "audio/") {
		return true
	}
	switch strings.ToLower(strings.TrimPrefix(filepath.Ext(name), ".")) {
	case "mp3", "m4a", "ogg", "oga", "wav", "flac", "opus", "aac", "wma", "webm", "amr", "3gp":
		return true
	}
	return false
}

func restoreSpoilers(text string, entities []tg.MessageEntityClass) string {
	if len(entities) == 0 {
		return text
	}
	runes := []rune(text)
	boundary := map[int]int{0: 0}
	units := 0
	for i, r := range runes {
		units += utf16.RuneLen(r)
		boundary[units] = i + 1
	}
	var spans [][2]int
	for _, entity := range entities {
		if e, ok := entity.(*tg.MessageEntitySpoiler); ok && e.Offset >= 0 && e.Length > 0 {
			start, a := boundary[e.Offset]
			end, b := boundary[e.Offset+e.Length]
			if a && b && end > start {
				spans = append(spans, [2]int{start, end})
			}
		}
	}
	sort.Slice(spans, func(i, j int) bool { return spans[i][0] > spans[j][0] })
	next := len(runes)
	for _, span := range spans {
		start, end := span[0], span[1]
		if end > next {
			continue
		}
		runes = append(runes[:end], append([]rune("||"), runes[end:]...)...)
		runes = append(runes[:start], append([]rune("||"), runes[start:]...)...)
		next = start
	}
	return string(runes)
}

// uploadsDir is where downloadTGFile puts the files Telegram sends and withQuote puts a long quoted message (a
// variable so that a test can point it at a temporary directory).
var uploadsDir = "/tmp/tg-cli/uploads"

// quoteMaxRunes is the Telegram text limit, the size of every legacy message; a rich message holds up to
// RichMaxRunes (30000 by default).
const quoteMaxRunes = 4096

// withQuote returns text led by a quote of the replied-to message quoted: its lines marked with "> " when it
// has at most quoteMaxRunes runes, otherwise one quote line naming a file in dir that holds all of it, so the
// agent reads the file when it needs the whole message. The file is quote_<label>_<local time to the second as
// YYYYMMDD-HHMMSS>.txt; label names the session the reply goes to, so two sessions replied to in the same
// second get two files. When the file cannot be written the quote line says so; text is injected either way.
func withQuote(text, quoted, dir, label string) string {
	n := utf8.RuneCountInString(quoted)
	if n <= quoteMaxRunes {
		var lines []string
		for _, line := range strings.Split(quoted, "\n") {
			lines = append(lines, "> "+line)
		}
		return strings.Join(lines, "\n") + "\n\n" + text
	}
	path := filepath.Join(dir, fmt.Sprintf("quote_%s_%s.txt", label, time.Now().Format("20060102-150405")))
	err := os.MkdirAll(dir, 0755)
	if err == nil {
		err = os.WriteFile(path, []byte(quoted), 0600)
	}
	if err != nil {
		logger.Error(fmt.Sprintf("withQuote: saving the quoted message (%d characters) to %s failed: %v", n, path, err))
		return fmt.Sprintf("> [quoted message, %d characters; saving it to a file failed: %v]\n\n%s", n, err, text)
	}
	return fmt.Sprintf("> [quoted message, %d characters: %s]\n\n%s", n, path, text)
}

// resolveReplyTarget extracts and validates a tmux target from a reply-to notification message (its 📟 line).
func resolveReplyTarget(bs *types.BotState, replyTo *tg.Message) (injector.TmuxTarget, error) {
	targetPtr, err := extractReplyTarget(replyTo)
	if err != nil || targetPtr == nil {
		logger.Debug(fmt.Sprintf("resolveReplyTarget: no target: %v", err))
		return injector.TmuxTarget{}, fmt.Errorf("no target found")
	}
	target := *targetPtr
	if !injector.SessionExists(target) {
		return injector.TmuxTarget{}, fmt.Errorf("session not found")
	}
	tmuxStr := injector.FormatTarget(target)
	if _, found := bs.SessionState.FindByTarget(tmuxStr); !found {
		cwd := helpers.GetPaneCWD(target.PaneID)
		if cwd != "" {
			bs.SessionState.Add("recovered-"+target.PaneID, tmuxStr, cwd, "")
			logger.Info(fmt.Sprintf("Session recovered from reply: tmux=%s cwd=%s", tmuxStr, cwd))
		}
	}
	return target, nil
}

// InjectMessage injects text, and the files at paths when there are any, into a target tmux pane as one message.
func InjectMessage(bs *types.BotState, tmuxTarget string, text string, paths []string) error {
	if len(paths) == 0 {
		return safeInjectText(bs, tmuxTarget, text)
	}
	return helpers.InjectPaths(injectParams(bs), tmuxTarget, stores.InjectItem{Paths: paths, Text: text})
}

// processUserInput handles shared logic for OnText and OnVoice after routing.
// stripBotMention removes a trailing @<botUsername> that Telegram appends to a slash-command's first token
// in groups (e.g. "/reload@mybot arg" -> "/reload arg"), so the literal command reaches the pane. Non-slash
// text and text without the suffix are returned unchanged.
func stripBotMention(text, botUsername string) string {
	if botUsername == "" || !strings.HasPrefix(text, "/") {
		return text
	}
	suffix := "@" + botUsername
	if i := strings.IndexAny(text, " \n\t"); i >= 0 {
		return strings.TrimSuffix(text[:i], suffix) + text[i:]
	}
	return strings.TrimSuffix(text, suffix)
}

// isRestartCommand reports whether text is the /restart command or one of its aliases (/rs, /r), with or
// without the @botname mention Telegram appends to slash commands in groups. It is the single source of
// truth for which slash commands the bot intercepts as a restart. Round-4 Item 6 renamed the old /reload
// to /restart and un-intercepted /reload so the literal reaches the pane for the backend's own hot reload —
// so /reload (and /reload@bot) MUST NOT match here.
func isRestartCommand(text string) bool {
	return text == "/restart" || strings.HasPrefix(text, "/restart@") ||
		text == "/rs" || strings.HasPrefix(text, "/rs@") ||
		text == "/r" || strings.HasPrefix(text, "/r@")
}

func injectTerminalText(bot *telegram.Client, target injector.TmuxTarget, text string, receipt stores.ReactionEntry) error {
	receipt.Acknowledge(bot)
	if err := injector.InjectTextAppend(target, text); err != nil {
		return err
	}
	receipt.Clear(bot)
	return nil
}

func processUserInput(bs *types.BotState, c *incoming, bot *telegram.Client, text string, isVoice bool, voicePrefix string, imagePath ...string) error {
	// Strip the @botname suffix Telegram appends to a slash-command in groups, so the literal command
	// (e.g. /reload — now un-intercepted and owned by the backend's own hot reload) reaches the pane.
	if bot != nil {
		text = stripBotMention(text, bot.Username)
	}
	key := stores.MergeKey(c.chatID)
	if buf := bs.MergeBuffers.Get(key); buf != nil {
		content := text
		if isVoice {
			content = voicePrefix + " " + text
		}
		items, notifyMsgID, chatID, _ := bs.MergeBuffers.AddAndGetInfo(key, content)
		logger.Info(fmt.Sprintf("Merge add: key=%s items=%d text=%s", key, len(items), content))
		if notifyMsgID != 0 {
			preview := BuildMergeNotifyText(fmt.Sprintf("📝 Collecting (%d messages)", len(items)), items)
			menu := &tg.ReplyInlineMarkup{}
			btnSubmit := helpers.Button("📤 Submit", "merge_submit")
			btnCancel := helpers.Button("❌ Cancel", "merge_cancel")
			menu = helpers.Keyboard(helpers.Row(btnSubmit, btnCancel))
			editMsg := telegram.MessageAt(chatID, notifyMsgID)
			helpers.RetryEdit(bot, editMsg, preview, helpers.SendOpts{HTML: true, Markup: menu})
		}
		return nil
	}
	if messageKind(c.msg) == "text" {
		text = restoreSpoilers(text, c.msg.Entities)
	}
	injectionText := text
	if isVoice {
		injectionText = voicePrefix + " " + text
	}
	if c.msg.FwdFrom.Date != 0 {
		return nil
	}
	kind := messageKind(c.msg)
	hasAttachment := isVoice || len(imagePath) > 0 || kind == "voice" || kind == "audio" || kind == "photo" || kind == "document"
	plainTerminal := func(tmuxTarget string) bool {
		return !hasAttachment && helpers.IsPlainTerminal(bs.SessionState, bs.PendingWait, bs.HookRunning, tmuxTarget)
	}
	injectUserInput := func(tmuxTarget string, plain bool) error {
		receipt := stores.ReactionEntry{ChatID: c.chatID, MsgID: c.msg.ID}
		if plain {
			target, err := injector.ParseTarget(tmuxTarget)
			if err != nil {
				return err
			}
			return injectTerminalText(bot, target, injectionText, receipt)
		}
		if len(imagePath) > 0 && strings.TrimSpace(injectionText) != "" && helpers.IsAGYTarget(bs.SessionState, tmuxTarget) {
			receipt.Acknowledge(bot)
			item := stores.InjectItem{Paths: imagePath, Text: injectionText, Receipt: &receipt}
			return helpers.InjectPaths(injectParams(bs), tmuxTarget, item)
		}
		if len(imagePath) == 0 && helpers.IsAGYTarget(bs.SessionState, tmuxTarget) {
			receipt.Acknowledge(bot)
			p := injectParams(bs)
			p.Receipt = &receipt
			return helpers.SafeInjectText(p, tmuxTarget, injectionText)
		}
		recordPending(bs, tmuxTarget, receipt.ChatID, receipt.MsgID)
		return InjectMessage(bs, tmuxTarget, injectionText, imagePath)
	}
	if c.reply == nil || isTopicRootReply(c.msg) {
		if c.chatID >= 0 {
			return nil
		}
		var tmuxStr string
		var err error
		if isVoice && c.audioRoute != "" {
			for sid, info := range bs.SessionState.All() {
				if audioRouteKey(sid, info.TmuxTarget) == c.audioRoute {
					if tmuxStr != "" {
						return c.replyText("❌ Ambiguous original audio target.")
					}
					tmuxStr = info.TmuxTarget
				}
			}
			if tmuxStr == "" {
				return c.replyText("❌ Original audio target unavailable.")
			}
		} else {
			tmuxStr, _, err = resolveGroupTarget(bs, c.chatID, c.topicID)
		}
		if err != nil {
			if err.Error() == "no targets bound" {
				return nil
			}
			if err.Error() == "multiple sessions bound" {
				return c.replyText("❌ Multiple sessions bound to this group. Reply to a specific notification.")
			}
			return c.replyText("❌ tmux session not found.")
		}
		if !checkSessionAlive(bs, tmuxStr) {
			return c.replyText("⚠️ Session is no longer running. Tmux route has been unbound.")
		}
		// Check for @Name prefix to initiate @ channel
		if strings.HasPrefix(text, "@") {
			parts := strings.SplitN(text[1:], " ", 2)
			if len(parts) >= 1 && parts[0] != "" {
				targetName := parts[0]
				initiatorInfo := bs.SessionState.FindInfoByTarget(tmuxStr)
				if initiatorInfo != nil && initiatorInfo.Name != "" {
					targetInfo := bs.SessionState.FindByName(targetName)
					if targetInfo != nil {
						go openAtChannel(bs, initiatorInfo.Name, targetName, 3, 0, text)
						return nil
					}
				}
			}
		}
		// Forward TG message to @ channel targets (initiator auto-forward)
		detectedAtTarget := ""
		initiatorInfo := bs.SessionState.FindInfoByTarget(tmuxStr)
		if initiatorInfo != nil && initiatorInfo.Name != "" {
			atTargets := bs.AtChannels.GetTargets(initiatorInfo.Name)
			if len(atTargets) > 0 {
				cfg, _ := config.LoadAppConfig()
				displayName := cfg.DisplayName
				if displayName == "" {
					displayName = "User"
				}
				initiatorName := initiatorInfo.Name
				for _, peer := range atTargets {
					peerInfo := bs.SessionState.FindByName(peer)
					if peerInfo == nil {
						continue
					}
					recipient := initiatorName
					if detectedAtTarget != "" {
						recipient = detectedAtTarget
					}
					content := fmt.Sprintf("[%s → %s]: %s", displayName, recipient, injectionText)
					instructions := fmt.Sprintf("`%s`(user) sent a message to `%s`.",
						displayName, recipient)
					forwardMsg := helpers.BuildAtMsg(initiatorName, peer, instructions, helpers.BuildAtForwardContent("", content))
					go func(target, msg string) {
						safeInjectText(bs, target, msg)
						peerChat, peerTopicID := helpers.ResolveChat(bs.SessionState, target)
						if peerChat != 0 {
							notifyOpts := helpers.SendOpts{TopicID: peerTopicID}
							helpers.RetrySend(bs.Bot, peerChat, msg, notifyOpts)
						}
					}(peerInfo.TmuxTarget, forwardMsg)
				}
			}
		}
		if err := injectUserInput(tmuxStr, plainTerminal(tmuxStr)); err != nil {
			return c.replyText(fmt.Sprintf("❌ Injection failed: %v", err))
		}
		logger.Info(fmt.Sprintf("Group quick reply: target=%s voice=%v text=%s", tmuxStr, isVoice, text))
		return nil
	}
	replyTo := c.reply
	if val, ok := bs.SettingsMenuMsgs.Load(stores.MessageKey(c.chatID, replyTo.ID)); ok {
		if marker, isStr := val.(string); isStr && marker == "displayname" {
			newName := strings.TrimSpace(c.msg.Message)
			if newName == "" {
				return c.replyText("❌ Name cannot be empty.")
			}
			cfg, err := config.LoadAppConfig()
			if err != nil {
				return c.replyText("❌ Failed to load config.")
			}
			cfg.DisplayName = newName
			if err := config.SaveAppConfig(cfg); err != nil {
				return c.replyText("❌ Failed to save config.")
			}
			bs.SettingsMenuMsgs.Delete(stores.MessageKey(c.chatID, replyTo.ID))
			helpers.RetryEdit(bot, c.reply, fmt.Sprintf("👤 <b>Display Name</b>\n✅ Set to: %s", newName), helpers.SendOpts{HTML: true})
			logger.Info(fmt.Sprintf("Display name set: %s", newName))
			return nil
		}
	}
	if val, ok := bs.LaunchPending.Load(stores.MessageKey(c.chatID, replyTo.ID)); ok {
		state := val.(*LaunchState)
		if state.TopicID != c.topicID {
			return c.replyText("Expired")
		}
		customValue := strings.TrimSpace(c.msg.Message)
		bs.LaunchPending.Delete(stores.MessageKey(c.chatID, replyTo.ID))
		switch state.Step {
		case "session":
			state.SessionName = customValue
			helpers.RetryEdit(c.bot, c.reply, fmt.Sprintf("📦 Session name\n✅ %s", state.SessionName))
			if state.WorkDir == "" {
				AskWorkDir(bs, c.bot, state.ChatID, state)
			} else {
				go ExecuteLaunch(bs, c.bot, state.ChatID, state)
			}
		case "workdir":
			if strings.HasPrefix(customValue, "~") {
				home, _ := os.UserHomeDir()
				customValue = home + customValue[1:]
			}
			state.WorkDir = customValue
			helpers.RetryEdit(c.bot, c.reply, fmt.Sprintf("📂 Working directory\n✅ %s", state.WorkDir))
			go ExecuteLaunch(bs, c.bot, state.ChatID, state)
		}
		return nil
	}
	if snap, ok := bs.PendingWait.FindByMessageSnapshot(replyTo.ID, c.chatID, c.topicID); ok {
		if snap.Backend == "agy" || helpers.IsAGYTarget(bs.SessionState, snap.TmuxTarget) {
			return injectUserInput(snap.TmuxTarget, false)
		}
		switch snap.ToolName {
		default:
			// Any non-AskUserQuestion entry here is a permission request.
			doCancelPerm(bs, snap)
			targetPtr, err := extractReplyTarget(replyTo)
			if err == nil && targetPtr != nil {
				tmuxStr := injector.FormatTarget(*targetPtr)
				if injector.SessionExists(*targetPtr) {
					for i := 0; i < 20; i++ {
						time.Sleep(500 * time.Millisecond)
						if !helpers.IsSessionRunning(bs.HookRunning, tmuxStr) {
							break
						}
					}
					injectUserInput(tmuxStr, false)
					logger.Info(fmt.Sprintf("Permission cancelled via reply + inject: msg_id=%d target=%s voice=%v text=%s", replyTo.ID, tmuxStr, isVoice, text))
				}
			}
			return nil
		case "AskUserQuestion":
			target, err := injector.ParseTarget(snap.TmuxTarget)
			if err != nil || !injector.SessionExists(target) {
				return c.replyText("❌ tmux session not found.")
			}
			if err := injectUserInput(snap.TmuxTarget, false); err != nil {
				logger.Error(fmt.Sprintf("AskUserQuestion safeInject failed: %v", err))
			}
			logger.Info(fmt.Sprintf("AskUserQuestion reply via safeInject: msg_id=%d target=%s voice=%v text=%s", replyTo.ID, snap.TmuxTarget, isVoice, text))
			return nil
		}
	}
	target, err := resolveReplyTarget(bs, c.reply)
	if err != nil {
		return c.replyText("❌ No tmux session info found in the original message.")
	}
	tmuxStr := injector.FormatTarget(target)
	if !checkSessionAlive(bs, tmuxStr) {
		return c.replyText("⚠️ Session is no longer running. Tmux route has been unbound.")
	}
	plain := plainTerminal(tmuxStr)
	_, quote := replyText(replyTo)
	if !plain && quote != "" && (c.chatID < 0) {
		label := target.PaneID
		if info := bs.SessionState.FindInfoByTarget(tmuxStr); info != nil && info.Name != "" {
			label = info.Name
		}
		injectionText = withQuote(injectionText, quote, uploadsDir, label)
	}
	if err := injectUserInput(tmuxStr, plain); err != nil {
		return c.replyText(fmt.Sprintf("❌ Injection failed: %v", err))
	}
	logger.Info(fmt.Sprintf("Injected reply to %s voice=%v text=%s", injector.FormatTarget(target), isVoice, text))
	return nil
}

// RegisterMessageHandlers registers OnText and OnVoice handlers.
func RegisterMessageHandlers(bs *types.BotState, h handlerTable) {
	bs.Bot.Dispatcher.OnNewMessage(func(ctx context.Context, e tg.Entities, u *tg.UpdateNewMessage) error {
		return h.dispatchMessage(ctx, bs, e, u.Message)
	})
	bs.Bot.Dispatcher.OnNewChannelMessage(func(ctx context.Context, e tg.Entities, u *tg.UpdateNewChannelMessage) error {
		return h.dispatchMessage(ctx, bs, e, u.Message)
	})

	bot := bs.Bot
	cfg, _ := config.LoadAppConfig()
	voicePrefix := cfg.VoicePrefix

	h.add("text", func(c *incoming) error {
		userID := strconv.FormatInt(c.senderID, 10)
		chatID := strconv.FormatInt(c.chatID, 10)
		if !pairing.IsAllowed(userID) && !pairing.IsAllowed(chatID) {
			return c.replyText("Not paired. Use /bot_pair first.")
		}
		if handled, err := handleAGYDraftReply(bs, c); handled {
			return err
		}
		if c.reply == nil || isTopicRootReply(c.msg) {
			if c.chatID < 0 {
				isCmd := strings.HasPrefix(c.msg.Message, "/bot_perm_") ||
					c.msg.Message == "/bot_capture" || strings.HasPrefix(c.msg.Message, "/bot_capture@") ||
					c.msg.Message == "/p" || strings.HasPrefix(c.msg.Message, "/p@") ||
					c.msg.Message == "/bot_escape" || strings.HasPrefix(c.msg.Message, "/bot_escape@") ||
					c.msg.Message == "/stop" || strings.HasPrefix(c.msg.Message, "/stop@") ||
					c.msg.Message == "/t" || strings.HasPrefix(c.msg.Message, "/t@") ||
					isRestartCommand(c.msg.Message)
				if isCmd {
					_, target, err := resolveGroupTarget(bs, c.chatID, c.topicID)
					if err != nil {
						if err.Error() == "multiple sessions bound" {
							return c.replyText("❌ Multiple sessions bound to this group. Reply to a specific notification.")
						}
						return c.replyText("❌ tmux session not found.")
					}
					if strings.HasPrefix(c.msg.Message, "/bot_perm_") {
						return handlePermCommand(c, target)
					}
					if c.msg.Message == "/bot_capture" || strings.HasPrefix(c.msg.Message, "/bot_capture@") ||
						c.msg.Message == "/p" || strings.HasPrefix(c.msg.Message, "/p@") {
						return handleCaptureCommand(bs, c, target, false)
					}
					if isRestartCommand(c.msg.Message) {
						return handleRestartCommand(bs, c, target)
					}
					return handleEscapeFamily(bs, c, target)
				}
			}
		} else {
			if strings.HasPrefix(c.msg.Message, "/bot_perm_") {
				target, err := resolveReplyTarget(bs, c.reply)
				if err != nil {
					return c.replyText("❌ No tmux session info found.")
				}
				return handlePermCommand(c, target)
			}
			if c.msg.Message == "/bot_capture" || strings.HasPrefix(c.msg.Message, "/bot_capture@") ||
				c.msg.Message == "/p" || strings.HasPrefix(c.msg.Message, "/p@") {
				target, err := resolveReplyTarget(bs, c.reply)
				if err != nil {
					return c.replyText("❌ No tmux session info found.")
				}
				return handleCaptureCommand(bs, c, target, false)
			}
			if c.msg.Message == "/bot_escape" || strings.HasPrefix(c.msg.Message, "/bot_escape@") ||
				c.msg.Message == "/stop" || strings.HasPrefix(c.msg.Message, "/stop@") ||
				c.msg.Message == "/t" || strings.HasPrefix(c.msg.Message, "/t@") {
				target, err := resolveReplyTarget(bs, c.reply)
				if err != nil {
					return c.replyText("❌ No tmux session info found.")
				}
				return handleEscapeFamily(bs, c, target)
			}
			if isRestartCommand(c.msg.Message) {
				target, err := resolveReplyTarget(bs, c.reply)
				if err != nil {
					return c.replyText("❌ No tmux session info found.")
				}
				return handleRestartCommand(bs, c, target)
			}
		}
		return processUserInput(bs, c, bot, c.msg.Message, false, voicePrefix)
	})

	media := func(c *incoming) error {
		if !pairing.IsAllowed(strconv.FormatInt(c.senderID, 10)) && !pairing.IsAllowed(strconv.FormatInt(c.chatID, 10)) {
			return c.replyText("Not paired. Use /bot_pair first.")
		}
		kind := messageKind(c.msg)
		if c.chatID >= 0 && (kind == "audio" || kind == "voice" && c.reply == nil) {
			return nil
		}
		id, name, mime, err := mediaFile(c.msg)
		if err != nil {
			return c.replyText("❌ Media unavailable.")
		}
		if kind == "voice" {
			return handleAudioTranscription(bs, c, bot, id, "ogg", voicePrefix, "", nil)
		}
		if kind == "audio" || c.chatID < 0 && isAudioDocument(name, mime) {
			return handleAudioTranscription(bs, c, bot, id, audioExt(name, mime), voicePrefix, "", nil)
		}
		item := mediaItem{ctx: c, fileID: id, fileName: name}
		if kind == "document" {
			item.label = name
			if c.msg.GroupedID != 0 {
				item.fileName = fmt.Sprintf("%d_%s", c.msg.ID, name)
			}
		}
		return collectMedia(bs, item)
	}
	for _, kind := range []string{"voice", "audio", "document", "photo"} {
		h.add(kind, media)
	}
}
