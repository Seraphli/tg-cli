package handlers

import (
	"fmt"
	"strconv"
	"strings"

	"github.com/Seraphli/tg-cli/cmd/helpers"
	"github.com/Seraphli/tg-cli/cmd/stores"
	"github.com/Seraphli/tg-cli/cmd/types"
	"github.com/Seraphli/tg-cli/internal/config"
	"github.com/Seraphli/tg-cli/internal/injector"
	"github.com/Seraphli/tg-cli/internal/logger"
	"github.com/Seraphli/tg-cli/internal/markdown"
	"github.com/Seraphli/tg-cli/internal/notify"
	"github.com/Seraphli/tg-cli/internal/pairing"
	"github.com/Seraphli/tg-cli/internal/telegram"
	"github.com/gotd/td/constant"
	"github.com/gotd/td/tg"
)

// BindMenuItem describes a session entry for the bind selection menu.
type BindMenuItem struct {
	Key   string // name or sessionID
	Label string
}

// BindMenuContext holds the context for an active bind selection menu.
type BindMenuContext struct {
	Items   []BindMenuItem
	ChatID  int64
	TopicID int
	Forum   bool   // forum supergroup: only named sessions are listed and a bind gives the session its own topic
	Title   string // title of the chat the menu was opened in, stored with the route
}

func registerBindingCommands(bs *types.BotState, bot *telegram.Client, commands handlerTable) {
	commands.add("/bot_pair", func(c *incoming) error {
		userID := strconv.FormatInt(c.senderID, 10)
		chatID := strconv.FormatInt(c.chatID, 10)
		if pairing.IsAllowed(userID) || pairing.IsAllowed(chatID) {
			return c.replyText("Already paired.")
		}
		code := pairing.CreatePairingRequest(userID, chatID)
		return c.replyText(fmt.Sprintf("Pairing code: %s\n\nEnter this code in the bot terminal to approve.\n\nCode expires in 10 minutes.", code))
	})

	commands.add("/bot_bind", func(c *incoming) error {
		userID := strconv.FormatInt(c.senderID, 10)
		chatIDStr := strconv.FormatInt(c.chatID, 10)
		if !pairing.IsAllowed(userID) && !pairing.IsAllowed(chatIDStr) {
			return c.replyText("❌ Not paired. Use /bot_pair first.")
		}
		chatID := c.chatID
		topicID := c.topicID
		helpers.DiscoverAGYSessions(bs.SessionState)

		// Mode 1: /bot_bind <name> — bind by name
		name := strings.TrimSpace(c.payload)
		if name != "" {
			if err := config.UpdateRoutes(func(routes *config.Routes) bool {
				routes.NameRouteMap[name] = config.NameRoute{ChatID: chatID, TopicID: topicID, Title: c.title}
				return true
			}); err != nil {
				return c.replyText(fmt.Sprintf("❌ Failed to save binding: %v", err))
			}
			bot.TrackRoute(chatID)
			topicStr := ""
			if topicID != 0 {
				topicStr = fmt.Sprintf(", topic=%d", topicID)
			}
			logger.Info(fmt.Sprintf("Route bound: name=%s → chat=%d topic=%d by user=%s", name, chatID, topicID, userID))
			return replyCommandResult(c, fmt.Sprintf("✅ Bound to this chat.\n🏷 %s → %d%s", name, chatID, topicStr))
		}

		// Mode 2: reply to notification — bind session from replied message
		if c.reply != nil && !isTopicRootReply(c.msg) {
			targetPtr, err := extractReplyTarget(c.reply)
			if err != nil || targetPtr == nil {
				return c.replyText("❌ No tmux session info (📟) found in the replied message.")
			}
			tmuxStr := injector.FormatTarget(*targetPtr)
			sid, found := bs.SessionState.FindByTarget(tmuxStr)
			if !found {
				return c.replyText("❌ Session not found for that pane.")
			}
			info := bs.SessionState.FindInfoByTarget(tmuxStr)
			// Use name if available, otherwise session ID
			key := sid
			keyLabel := fmt.Sprintf("session:%s", sid[:8])
			if info != nil && info.Name != "" {
				key = info.Name
				keyLabel = info.Name
			}
			if err := config.UpdateRoutes(func(routes *config.Routes) bool {
				routes.NameRouteMap[key] = config.NameRoute{ChatID: chatID, TopicID: topicID, Title: c.title}
				return true
			}); err != nil {
				return c.replyText(fmt.Sprintf("❌ Failed to save binding: %v", err))
			}
			bot.TrackRoute(chatID)
			topicStr := ""
			if topicID != 0 {
				topicStr = fmt.Sprintf(", topic=%d", topicID)
			}
			logger.Info(fmt.Sprintf("Route bound: key=%s → chat=%d topic=%d by user=%s", key, chatID, topicID, userID))
			return replyCommandResult(c, fmt.Sprintf("✅ Bound to this chat.\n🏷 %s → %d%s", keyLabel, chatID, topicStr))
		}

		// Mode 3: no args, no reply — show session list buttons
		sessions := bs.SessionState.All()
		if len(sessions) == 0 {
			return c.replyText("No active sessions to bind.")
		}
		forum := false
		if constant.TDLibPeerID(c.chatID).IsChannel() {
			chatInfo, err := helpers.FetchChatInfo(bot, chatID)
			if err != nil {
				return c.replyText("❌ " + err.Error())
			}
			forum = chatInfo.IsForum
		}
		sel := &tg.ReplyInlineMarkup{}
		var rows []tg.KeyboardInlineButtonRow
		var lines []string
		var items []BindMenuItem
		idx := 1
		for sid, info := range sessions {
			if forum && info.Name == "" {
				continue
			}
			key := sid
			label := fmt.Sprintf("session:%s", sid[:8])
			if info.Name != "" {
				key = info.Name
				label = info.Name
			}
			cwdStr := ""
			if info.CWD != "" {
				cwdStr = " " + notify.CompressPath(info.CWD)
			}
			lines = append(lines, fmt.Sprintf("  %d. %s%s", idx, label, cwdStr))
			items = append(items, BindMenuItem{Key: key, Label: label})
			rows = append(rows, helpers.Row(helpers.Button(fmt.Sprintf("🔗 %d: %s", idx, label), "bind_select", fmt.Sprintf("%d", idx))))
			idx++
		}
		if len(items) == 0 {
			return c.replyText("❌ No named sessions to bind. Name a session first with /bot_name.")
		}
		sel = helpers.Keyboard(rows...)
		sent, err := helpers.RetrySend(bot, c.chatID, fmt.Sprintf("Select a session to bind to this chat:\n%s", strings.Join(lines, "\n")), helpers.SendOpts{TopicID: c.topicID, ReplyID: c.msg.ID, Markup: sel})
		if err == nil {
			bs.BindMenuItems.Store(stores.MessageKey(c.chatID, sent), BindMenuContext{Items: items, ChatID: chatID, TopicID: topicID, Forum: forum, Title: c.title})
		}
		return err
	})

	commands.add("/bot_unbind", func(c *incoming) error {
		userID := strconv.FormatInt(c.senderID, 10)
		chatIDStr := strconv.FormatInt(c.chatID, 10)
		if !pairing.IsAllowed(userID) && !pairing.IsAllowed(chatIDStr) {
			return c.replyText("❌ Not paired.")
		}
		// Mode 1: reply to notification — unbind session from replied message
		if c.reply != nil && !isTopicRootReply(c.msg) {
			targetPtr, err := extractReplyTarget(c.reply)
			if err != nil || targetPtr == nil {
				return c.replyText("❌ No tmux session info (📟) found in the replied message.")
			}
			tmuxStr := injector.FormatTarget(*targetPtr)
			sid, found := bs.SessionState.FindByTarget(tmuxStr)
			if !found {
				return c.replyText("❌ Session not found for that pane.")
			}
			info := bs.SessionState.FindInfoByTarget(tmuxStr)
			// Try unbind by name first, then by session ID
			var unboundKey string
			if err := config.UpdateRoutes(func(routes *config.Routes) bool {
				if info != nil && info.Name != "" {
					if _, ok := routes.NameRouteMap[info.Name]; ok {
						delete(routes.NameRouteMap, info.Name)
						unboundKey = info.Name
					}
				}
				if unboundKey == "" {
					if _, ok := routes.NameRouteMap[sid]; ok {
						delete(routes.NameRouteMap, sid)
						unboundKey = fmt.Sprintf("session:%s", sid[:8])
					}
				}
				return unboundKey != ""
			}); err != nil {
				return c.replyText(fmt.Sprintf("❌ Failed to save: %v", err))
			}
			if unboundKey == "" {
				return c.replyText("❌ No route binding found for this session.")
			}
			logger.Info(fmt.Sprintf("Route unbound (reply): key=%s by user=%s", unboundKey, userID))
			return c.replyText(fmt.Sprintf("✅ Unbound: %s", unboundKey))
		}
		// With arg: direct delete
		name := strings.TrimSpace(c.payload)
		if name != "" {
			found := false
			if err := config.UpdateRoutes(func(routes *config.Routes) bool {
				_, found = routes.NameRouteMap[name]
				delete(routes.NameRouteMap, name)
				return found
			}); err != nil {
				return c.replyText(fmt.Sprintf("❌ Failed to save: %v", err))
			}
			if !found {
				return c.replyText(fmt.Sprintf("❌ No route binding found for name: %s", name))
			}
			logger.Info(fmt.Sprintf("Route unbound (name): name=%s by user=%s", name, userID))
			return c.replyText(fmt.Sprintf("✅ Unbound agent name: %s", name))
		}
		// No arg: show inline buttons listing NameRouteMap entries
		routes, err := config.LoadRoutes()
		if err != nil {
			return c.replyText(fmt.Sprintf("❌ Failed to load config: %v", err))
		}
		if len(routes.NameRouteMap) == 0 {
			return c.replyText("No agent name route bindings to unbind.")
		}
		sel := &tg.ReplyInlineMarkup{}
		var rows []tg.KeyboardInlineButtonRow
		var lines []string
		var keys []string
		idx := 1
		for n, route := range routes.NameRouteMap {
			topicStr := ""
			if route.TopicID != 0 {
				topicStr = fmt.Sprintf(" topic=%d", route.TopicID)
			}
			lines = append(lines, fmt.Sprintf("  %d. %s → %d%s", idx, n, route.ChatID, topicStr))
			keys = append(keys, n)
			rows = append(rows, helpers.Row(helpers.Button(fmt.Sprintf("🗑 %d: %s", idx, n), "unbind_select", fmt.Sprintf("%d", idx))))
			idx++
		}
		sel = helpers.Keyboard(rows...)
		sent, err := helpers.RetrySend(bot, c.chatID, "Select a route to unbind:\n"+strings.Join(lines, "\n"), helpers.SendOpts{TopicID: c.topicID, ReplyID: c.msg.ID, Markup: sel})
		if err == nil {
			bs.UnbindMenuItems.Store(stores.MessageKey(c.chatID, sent), keys)
		}
		return err
	})

	commands.add("/bot_name", func(c *incoming) error {
		userID := strconv.FormatInt(c.senderID, 10)
		chatIDStr := strconv.FormatInt(c.chatID, 10)
		if !pairing.IsAllowed(userID) && !pairing.IsAllowed(chatIDStr) {
			return c.replyText("❌ Not paired.")
		}
		name := strings.TrimSpace(c.payload)
		if name == "" {
			return c.replyText("❌ Usage: /bot_name <name>")
		}
		helpers.DiscoverAGYSessions(bs.SessionState)
		// Resolve session: from replied message or single active session
		var sessionID string
		if c.reply != nil && !isTopicRootReply(c.msg) {
			targetPtr, err := extractReplyTarget(c.reply)
			if err != nil || targetPtr == nil {
				return c.replyText("❌ No tmux session info (📟) found in the replied message.")
			}
			sid, found := bs.SessionState.FindByTarget(injector.FormatTarget(*targetPtr))
			if !found {
				return c.replyText("❌ Session not found for that pane.")
			}
			sessionID = sid
		} else {
			sessions := bs.SessionState.All()
			if len(sessions) == 0 {
				return c.replyText("❌ No active sessions found.")
			}
			if len(sessions) > 1 {
				return c.replyText("❌ Multiple active sessions. Reply to a notification to target a specific session.")
			}
			for sid := range sessions {
				sessionID = sid
			}
		}
		ok, errMsg := bs.SessionState.SetName(sessionID, name)
		if !ok {
			return c.replyText(fmt.Sprintf("❌ Failed to set name: %s", errMsg))
		}
		bs.InjectQueue.ClearDeadTargets(injector.TargetExists)
		logger.Info(fmt.Sprintf("Session name set: session=%s name=%s by user=%s", sessionID, name, userID))
		return c.replyText(fmt.Sprintf("✅ Session named: %s", name))
	})

	commands.add("/bot_names", func(c *incoming) error {
		userID := strconv.FormatInt(c.senderID, 10)
		chatIDStr := strconv.FormatInt(c.chatID, 10)
		if !pairing.IsAllowed(userID) && !pairing.IsAllowed(chatIDStr) {
			return c.replyText("❌ Not paired.")
		}
		sessions := bs.SessionState.All()
		if len(sessions) == 0 {
			return c.replyText("No active sessions.")
		}
		sel := &tg.ReplyInlineMarkup{}
		var rows []tg.KeyboardInlineButtonRow
		var lines []string
		for sid, info := range sessions {
			label := notify.FormatPaneID(info.TmuxTarget)
			rawNameTag := ""
			escapedNameTag := ""
			if info.Name != "" {
				rawNameTag = " [" + info.Name + "]"
				escapedNameTag = " [" + markdown.EscapeHTML(info.Name) + "]"
			}
			lines = append(lines, fmt.Sprintf("  %s%s → %s", markdown.EscapeHTML(label), escapedNameTag, markdown.EscapeHTML(notify.CompressPath(info.CWD))))
			rows = append(rows, helpers.Row(helpers.Button(label+rawNameTag, "names", sid)))
		}
		sel = helpers.Keyboard(rows...)
		appendDeleteButton(sel)
		_, err := helpers.RetrySend(bot, c.chatID, "Select a session to name:\n"+strings.Join(lines, "\n"), helpers.SendOpts{TopicID: c.topicID, HTML: true, Markup: sel})
		return err
	})
}
