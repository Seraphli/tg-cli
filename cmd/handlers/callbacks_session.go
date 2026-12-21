package handlers

import (
	"fmt"
	"path/filepath"
	"strconv"
	"strings"
	"sync"

	"github.com/Seraphli/tg-cli/cmd/helpers"
	"github.com/Seraphli/tg-cli/cmd/stores"
	"github.com/Seraphli/tg-cli/cmd/types"
	"github.com/Seraphli/tg-cli/internal/config"
	"github.com/Seraphli/tg-cli/internal/injector"
	"github.com/Seraphli/tg-cli/internal/logger"
	"github.com/Seraphli/tg-cli/internal/markdown"
	"github.com/Seraphli/tg-cli/internal/notify"
	"github.com/Seraphli/tg-cli/internal/telegram"
	"github.com/gotd/td/tg"
)

func registerNameCallback(bs *types.BotState, bot *telegram.Client, h handlerTable) {
	// namesPendingSession tracks session name inputs (msgID -> sessionID)
	var namesPendingSession sync.Map
	h.add("names", func(c *incoming) error {
		sessionID := c.data
		info, ok := bs.SessionState.All()[sessionID]
		if !ok {
			return c.answer("Session not found", false)
		}
		helpers.RetryEdit(bot, c.msg, fmt.Sprintf("Session: %s\nReply with the new name for this session.", notify.FormatPaneID(info.TmuxTarget)), helpers.SendOpts{HTML: true})
		namesPendingSession.Store(stores.MessageKey(c.chatID, c.msg.ID), sessionID)
		return c.answer("Reply with name", false)
	})
}

func registerResumeCallback(bs *types.BotState, bot *telegram.Client, h handlerTable) {
	h.add("resume", func(c *incoming) error {
		sessionID := c.data
		targetPtr, err := helpers.ExtractTmuxTargetFromText(c.msg.Message)
		if err != nil || targetPtr == nil {
			return c.answer("No tmux target found", false)
		}
		if !checkSessionAlive(bs, injector.FormatTarget(*targetPtr)) {
			return c.answer("⚠️ Session disconnected", false)
		}
		if helpers.DetectBackend(injector.FormatTarget(*targetPtr)) == "agy" {
			c.answer("", false)
			if err := helpers.RestartAGY(bs.SessionState, *targetPtr, sessionID); err != nil {
				return c.replyText("❌ " + err.Error())
			}
			return c.replyText("✅ Antigravity conversation resumed.")
		}
		if err := helpers.QueuedInject(bs.SessionEvents, bs.SessionState, *targetPtr, "/resume "+sessionID); err != nil {
			logger.Error(fmt.Sprintf("resume inject failed: target=%s session=%s err=%v", injector.FormatTarget(*targetPtr), sessionID, err))
			return c.answer("❌ Injection failed", false)
		}
		logger.Info(fmt.Sprintf("Resume injected: target=%s session=%s", injector.FormatTarget(*targetPtr), sessionID))
		// Rebuild keyboard with ✅ on selected button
		markup := &tg.ReplyInlineMarkup{}
		var rows []tg.KeyboardInlineButtonRow
		for _, row := range c.msg.ReplyMarkup.(*tg.ReplyInlineMarkup).Rows {
			var btns []tg.KeyboardInlineButton
			for _, btn := range row.Buttons {
				cb, ok := btn.Type.(*tg.InlineButtonTypeCallback)
				if !ok {
					continue
				}
				data := string(cb.Data)
				label := btn.Text
				// Extract per-button session ID from callback data (\f<unique>|<sessionID>)
				btnSessionID := sessionID
				if idx := strings.Index(data, "|"); idx != -1 {
					btnSessionID = data[idx+1:]
				}
				if btnSessionID == sessionID && !strings.HasPrefix(label, "✅") {
					label = "✅ " + label
				}
				btns = append(btns, helpers.Button(label, "resume", btnSessionID))
			}
			rows = append(rows, helpers.Row(btns...))
		}
		markup = helpers.Keyboard(rows...)
		if err := helpers.RetryEdit(bot, c.msg, c.msg.Message, helpers.SendOpts{Markup: markup}); err != nil {
			logger.Debug(fmt.Sprintf("resume edit markup error: %v", err))
		}
		recordPending(bs, injector.FormatTarget(*targetPtr), c.chatID, c.msg.ID)
		return c.answer("✅ Resuming", false)
	})
}

func registerBindingCallbacks(bs *types.BotState, bot *telegram.Client, h handlerTable) {
	h.add("bind_select", func(c *incoming) error {
		// Answer first: a forum bind makes a createForumTopic request before the edit.
		c.answer("", false)
		data := strings.TrimSpace(c.data)
		num, err := strconv.Atoi(data)
		if err != nil {
			helpers.RetryEdit(bot, c.msg, "❌ Invalid selection.", helpers.SendOpts{HTML: true})
			return nil
		}
		val, ok := bs.BindMenuItems.LoadAndDelete(stores.MessageKey(c.chatID, c.msg.ID))
		if !ok {
			helpers.RetryEdit(bot, c.msg, "❌ Menu expired. Send /bot_bind again.", helpers.SendOpts{HTML: true})
			return nil
		}
		ctx := val.(BindMenuContext)
		if ctx.ChatID != c.chatID || ctx.TopicID != c.topicID {
			return c.answer("Expired", false)
		}
		idx := num - 1
		if idx < 0 || idx >= len(ctx.Items) {
			helpers.RetryEdit(bot, c.msg, "❌ Selection out of range.", helpers.SendOpts{HTML: true})
			return nil
		}
		item := ctx.Items[idx]
		topicID := ctx.TopicID
		head := "✅ Bound to this chat."
		if ctx.Forum {
			route, err := helpers.BindForumTopic(bot, item.Key, ctx.ChatID, ctx.Title)
			if err != nil {
				helpers.RetryEdit(bot, c.msg, "❌ "+markdown.EscapeHTML(err.Error()), helpers.SendOpts{HTML: true})
				return nil
			}
			topicID = route.TopicID
			head = "✅ Bound to topic."
			logger.Info(fmt.Sprintf("Route bound (menu, forum topic): key=%s → chat=%d topic=%d", item.Key, ctx.ChatID, topicID))
		} else {
			if err := config.UpdateRoutes(func(routes *config.Routes) bool {
				routes.NameRouteMap[item.Key] = config.NameRoute{ChatID: ctx.ChatID, TopicID: ctx.TopicID, Title: ctx.Title}
				return true
			}); err != nil {
				helpers.RetryEdit(bot, c.msg, fmt.Sprintf("❌ Failed to save binding: %s", markdown.EscapeHTML(err.Error())), helpers.SendOpts{HTML: true})
				return nil
			}
			bot.TrackRoute(ctx.ChatID)
			logger.Info(fmt.Sprintf("Route bound (menu): key=%s → chat=%d topic=%d", item.Key, ctx.ChatID, ctx.TopicID))
		}
		topicStr := ""
		if topicID != 0 {
			topicStr = fmt.Sprintf(", topic=%d", topicID)
		}
		if IsSettingsMenu(bs, c.chatID, c.msg.ID) {
			showSettingsRoutes(bot, bs, c.msg)
			return nil
		}
		helpers.RetryEdit(bot, c.msg, fmt.Sprintf("%s\n🏷 %s → %d%s", head, markdown.EscapeHTML(item.Label), ctx.ChatID, topicStr), helpers.SendOpts{HTML: true})
		return nil
	})

	h.add("unbind_select", func(c *incoming) error {
		data := strings.TrimSpace(c.data)
		num, err := strconv.Atoi(data)
		if err != nil {
			helpers.RetryEdit(bot, c.msg, "❌ Invalid selection.", helpers.SendOpts{HTML: true})
			return c.answer("", false)
		}
		val, ok := bs.UnbindMenuItems.LoadAndDelete(stores.MessageKey(c.chatID, c.msg.ID))
		if !ok {
			helpers.RetryEdit(bot, c.msg, "❌ Menu expired. Send /bot_unbind again.", helpers.SendOpts{HTML: true})
			return c.answer("", false)
		}
		keys := val.([]string)
		idx := num - 1
		if idx < 0 || idx >= len(keys) {
			helpers.RetryEdit(bot, c.msg, "❌ Selection out of range.", helpers.SendOpts{HTML: true})
			return c.answer("", false)
		}
		name := keys[idx]
		if err := config.UpdateRoutes(func(routes *config.Routes) bool {
			delete(routes.NameRouteMap, name)
			return true
		}); err != nil {
			helpers.RetryEdit(bot, c.msg, fmt.Sprintf("❌ Failed to save: %s", markdown.EscapeHTML(err.Error())), helpers.SendOpts{HTML: true})
			return c.answer("", false)
		}
		logger.Info(fmt.Sprintf("Route unbound (menu/name): name=%s", name))
		if IsSettingsMenu(bs, c.chatID, c.msg.ID) {
			showSettingsRoutes(bot, bs, c.msg)
			return c.answer("", false)
		}
		helpers.RetryEdit(bot, c.msg, fmt.Sprintf("✅ Unbound agent name route: %s", markdown.EscapeHTML(name)), helpers.SendOpts{HTML: true})
		return c.answer("", false)
	})
}

func registerLaunchCallback(bs *types.BotState, bot *telegram.Client, h handlerTable) {
	h.add("bot_new", func(c *incoming) error {
		data := c.data
		msgID := c.msg.ID
		val, ok := bs.LaunchPending.Load(stores.MessageKey(c.chatID, msgID))
		if !ok {
			return c.answer("❌ Expired", false)
		}
		state := val.(*LaunchState)
		if state.ChatID != c.chatID || state.TopicID != c.topicID {
			return c.answer("❌ Expired", false)
		}
		cfg, err := config.LoadAppConfig()
		if err != nil {
			return c.answer("❌ Failed to load config", false)
		}
		switch {
		case data == "session_agy":
			if state.Step == "session" && state.Command == "" {
				state.Command = "agy"
				if err := writeLaunchState(state); err != nil {
					return c.answer("❌ Failed to save session choice", false)
				}
				text, menu := launchNameView(state, cfg.DefaultSessionName)
				c.answer("", false)
				err := helpers.RetryEdit(bot, c.msg, text, helpers.SendOpts{HTML: true, Markup: menu})
				return err
			}
		case data == "session_default":
			state.SessionName = cfg.DefaultSessionName
			helpers.RetryEdit(c.bot, c.msg, fmt.Sprintf("📦 Session name\n✅ %s", state.SessionName))
			bs.LaunchPending.Delete(stores.MessageKey(c.chatID, msgID))
			if state.WorkDir == "" {
				AskWorkDir(bs, c.bot, state.ChatID, state)
			} else {
				go ExecuteLaunch(bs, c.bot, state.ChatID, state)
			}
		case data == "dir_select":
			state.WorkDir = state.BrowsePath
			helpers.RetryEdit(c.bot, c.msg, fmt.Sprintf("📂 Working directory\n✅ %s", state.WorkDir))
			bs.LaunchPending.Delete(stores.MessageKey(c.chatID, msgID))
			go ExecuteLaunch(bs, c.bot, state.ChatID, state)
		case data == "cd_up":
			parent := filepath.Dir(state.BrowsePath)
			if parent != state.BrowsePath {
				state.BrowsePath = parent
				state.DirPage = 0
			}
			RefreshDirBrowser(c.bot, c.msg, state)
		case strings.HasPrefix(data, "cd:"):
			idx, err := strconv.Atoi(strings.TrimPrefix(data, "cd:"))
			if err == nil {
				dirs, _ := ListSubDirs(state.BrowsePath, state.ShowHidden)
				if idx >= 0 && idx < len(dirs) {
					state.BrowsePath = filepath.Join(state.BrowsePath, dirs[idx])
					state.DirPage = 0
				}
			}
			RefreshDirBrowser(c.bot, c.msg, state)
		case data == "toggle_hidden":
			state.ShowHidden = !state.ShowHidden
			state.DirPage = 0
			RefreshDirBrowser(c.bot, c.msg, state)
		case data == "page_prev":
			if state.DirPage > 0 {
				state.DirPage--
			}
			RefreshDirBrowser(c.bot, c.msg, state)
		case data == "page_next":
			state.DirPage++
			RefreshDirBrowser(c.bot, c.msg, state)
		case data == "page_noop":
			// no-op
		case data == "cancel":
			helpers.RetryEdit(c.bot, c.msg, "❌ Launch cancelled.")
			bs.LaunchPending.Delete(stores.MessageKey(c.chatID, msgID))
			DeleteLaunchState(state.UUID)
			logger.Info(fmt.Sprintf("bot_new: cancel pressed msg_id=%d uuid=%s", msgID, state.UUID))
		}
		return c.answer("", false)
	})
}
