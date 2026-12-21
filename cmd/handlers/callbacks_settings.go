package handlers

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/Seraphli/tg-cli/cmd/helpers"
	"github.com/Seraphli/tg-cli/cmd/stores"
	"github.com/Seraphli/tg-cli/cmd/types"
	"github.com/Seraphli/tg-cli/internal/config"
	"github.com/Seraphli/tg-cli/internal/injector"
	"github.com/Seraphli/tg-cli/internal/logger"
	"github.com/Seraphli/tg-cli/internal/markdown"
	"github.com/Seraphli/tg-cli/internal/notify"
	"github.com/Seraphli/tg-cli/internal/telegram"
	"github.com/gotd/td/constant"
	"github.com/gotd/td/tg"
)

func registerSourceCallbacks(bs *types.BotState, bot *telegram.Client, h handlerTable) {
	// "cwd" callback: update CWDSource setting
	h.add("cwd", func(c *incoming) error {
		source := c.data // "tmux" or "payload"
		cfg, err := config.LoadAppConfig()
		if err != nil {
			return c.answer("❌ Failed to load config", false)
		}
		cfg.CWDSource = source
		if err := config.SaveAppConfig(cfg); err != nil {
			return c.answer("❌ Failed to save", false)
		}
		logger.Info(fmt.Sprintf("CWDSource updated to: %s", source))
		if IsSettingsMenu(bs, c.chatID, c.msg.ID) {
			sel := &tg.ReplyInlineMarkup{}
			btnTmux := helpers.Button("📟 tmux", "cwd", "tmux")
			btnPayload := helpers.Button("📦 payload", "cwd", "payload")
			sel = helpers.Keyboard(helpers.Row(btnTmux, btnPayload))
			appendBackButton(sel)
			helpers.RetryEdit(bot, c.msg, fmt.Sprintf("🔧 CWD source: %s\n\n✅ Saved. Select source:", source), helpers.SendOpts{HTML: true, Markup: sel})
		} else {
			helpers.RetryEdit(bot, c.msg, fmt.Sprintf("✅ CWD source set to: %s", source), helpers.SendOpts{HTML: true})
		}
		return c.answer("✅ Saved: "+source, false)
	})

	// "usage_src" callback: update UsageSource setting and fetch usage
	h.add("usage_src", func(c *incoming) error {
		source := c.data
		cfg, _ := config.LoadAppConfig()
		cfg.UsageSource = source
		config.SaveAppConfig(cfg)
		fetchKb := &tg.ReplyInlineMarkup{}
		appendDeleteButton(fetchKb)
		helpers.RetryEdit(bot, c.msg, fmt.Sprintf("📊 Usage source → <b>%s</b>\n⏳ Fetching...", source), helpers.SendOpts{HTML: true, Markup: fetchKb})
		if source == "api" {
			return handleUsageCommandAPI(bs, c, c.msg)
		}
		return handleUsageCommandTmux(bs, c, c.msg, helpers.FetchUsageTmux)
	})
}

func registerToolSettingsCallbacks(bs *types.BotState, bot *telegram.Client, h handlerTable) {
	h.add("verbose", func(c *incoming) error {
		cfg, err := config.LoadAppConfig()
		if err != nil {
			return c.answer("❌ Failed to load config", false)
		}
		action := c.data
		if action == "toggle" {
			enabled := cfg.ToolNotifyEnabled == nil || *cfg.ToolNotifyEnabled
			newEnabled := !enabled
			cfg.ToolNotifyEnabled = &newEnabled
		} else {
			enabled := action == "on"
			cfg.ToolNotifyEnabled = &enabled
		}
		if err := config.SaveAppConfig(cfg); err != nil {
			return c.answer("❌ Failed to save config", false)
		}
		resultEnabled := cfg.ToolNotifyEnabled != nil && *cfg.ToolNotifyEnabled
		var statusText string
		if resultEnabled {
			statusText = "✅ ON"
		} else {
			statusText = "❌ OFF"
		}
		if IsSettingsMenu(bs, c.chatID, c.msg.ID) {
			showSettingsToolNotify(bot, bs, c.msg)
			return c.answer("Saved: "+statusText, false)
		}
		menu := &tg.ReplyInlineMarkup{}
		btnOn := helpers.Button("✅ ON", "verbose", "on")
		btnOff := helpers.Button("❌ OFF", "verbose", "off")
		menu = helpers.Keyboard(helpers.Row(btnOn, btnOff))
		helpers.RetryEdit(c.bot, c.msg, fmt.Sprintf("🔧 Tool Notifications: %s\n\nSelect to toggle:", statusText), helpers.SendOpts{Markup: menu})
		return c.answer("Saved: "+statusText, false)
	})

	h.add("tool_compact", func(c *incoming) error {
		cfg, err := config.LoadAppConfig()
		if err != nil {
			return c.answer("❌ Failed to load config", false)
		}
		cfg.ToolNotifyCompact = !cfg.ToolNotifyCompact
		if err := config.SaveAppConfig(cfg); err != nil {
			return c.answer("❌ Failed to save config", false)
		}
		statusText := "OFF"
		if cfg.ToolNotifyCompact {
			statusText = "ON"
		}
		if IsSettingsMenu(bs, c.chatID, c.msg.ID) {
			showSettingsToolNotify(bot, bs, c.msg)
			return c.answer("Compact: "+statusText, false)
		}
		return c.answer("Compact: "+statusText, false)
	})

	h.add("tools_toggle", func(c *incoming) error {
		toolName := c.data
		cfg, err := config.LoadAppConfig()
		if err != nil {
			return c.answer("❌ Failed to load config", false)
		}
		// Toggle tool in list
		found := false
		var newList []string
		for _, t := range cfg.ToolNotifyList {
			if t == toolName {
				found = true
				continue // remove
			}
			newList = append(newList, t)
		}
		if !found {
			newList = append(newList, toolName)
		}
		cfg.ToolNotifyList = newList
		if err := config.SaveAppConfig(cfg); err != nil {
			return c.answer("❌ Failed to save", false)
		}
		menu := buildToolsMenu(cfg.ToolNotifyList)
		if IsSettingsMenu(bs, c.chatID, c.msg.ID) {
			appendBackButton(menu)
		}
		helpers.RetryEdit(c.bot, c.msg, "🔧 Select tools for notifications:\n(Click to toggle)", helpers.SendOpts{Markup: menu})
		var action string
		if found {
			action = "OFF"
		} else {
			action = "ON"
		}
		return c.answer(toolName+": "+action, false)
	})

	h.add("tools_toggle_all", func(c *incoming) error {
		cfg, err := config.LoadAppConfig()
		if err != nil {
			return c.answer("❌ Failed to load config", false)
		}
		// Toggle: if all selected, clear; otherwise select all
		allTools := builtinTools
		allSelected := len(cfg.ToolNotifyList) >= len(allTools)
		if allSelected {
			toolSet := make(map[string]bool, len(cfg.ToolNotifyList))
			for _, t := range cfg.ToolNotifyList {
				toolSet[t] = true
			}
			for _, t := range allTools {
				if !toolSet[t] {
					allSelected = false
					break
				}
			}
		}
		if allSelected {
			cfg.ToolNotifyList = nil
		} else {
			cfg.ToolNotifyList = make([]string, len(allTools))
			copy(cfg.ToolNotifyList, allTools)
		}
		if err := config.SaveAppConfig(cfg); err != nil {
			return c.answer("❌ Failed to save", false)
		}
		menu := buildToolsMenu(cfg.ToolNotifyList)
		if IsSettingsMenu(bs, c.chatID, c.msg.ID) {
			appendBackButton(menu)
		}
		helpers.RetryEdit(c.bot, c.msg, "🔧 Select tools for notifications:\n(Click to toggle)", helpers.SendOpts{Markup: menu})
		action := "All ON"
		if len(cfg.ToolNotifyList) == 0 {
			action = "All OFF"
		}
		return c.answer(action, false)
	})

	h.add("tools_route_toggle", func(c *incoming) error {
		key := c.data
		var route config.NameRoute
		found := false
		if err := config.UpdateRoutes(func(routes *config.Routes) bool {
			if route, found = routes.NameRouteMap[key]; !found {
				return false
			}
			route.ToolNotifyOff = !route.ToolNotifyOff
			routes.NameRouteMap[key] = route
			return true
		}); err != nil {
			return c.answer("❌ Failed to save", false)
		}
		if !found {
			return c.answer("❌ Route not found", false)
		}
		status := "ON"
		if route.ToolNotifyOff {
			status = "OFF"
		}
		if IsSettingsMenu(bs, c.chatID, c.msg.ID) {
			showSettingsToolNotify(bot, bs, c.msg)
			return c.answer("Tool notify: "+status, false)
		}
		label := "✅ Tool Notify: ON"
		if route.ToolNotifyOff {
			label = "⬜ Tool Notify: OFF"
		}
		menu := &tg.ReplyInlineMarkup{}
		btn := helpers.Button(label, "tools_route_toggle", key)
		menu = helpers.Keyboard(helpers.Row(btn))
		helpers.RetryEdit(c.bot, c.msg, "🔧 Tool notification for this group:", helpers.SendOpts{Markup: menu})
		return c.answer("Tool notify: "+status, false)
	})
}

func registerSettingsCallbacks(bs *types.BotState, bot *telegram.Client, h handlerTable) {
	h.add("voice", func(c *incoming) error {
		data := c.data
		cfg, err := config.LoadAppConfig()
		if err != nil {
			return c.answer("❌ Failed to load config", false)
		}
		if strings.HasPrefix(data, "engine:") {
			engine := strings.TrimPrefix(data, "engine:")
			if engine == "sensevoice" {
				helpers.RetryEdit(bot, c.msg, "⏳ Checking sensevoice dependencies...", helpers.SendOpts{HTML: true})
				sherpaPath, err := helpers.EnsureSherpaOnnx()
				if err != nil {
					helpers.RetryEdit(bot, c.msg, fmt.Sprintf("❌ sherpa-onnx: %s", markdown.EscapeHTML(err.Error())), helpers.SendOpts{HTML: true})
					return c.answer("", false)
				}
				cfg.SherpaOnnxPath = sherpaPath
				modelPath, err := helpers.EnsureSenseVoiceModel()
				if err != nil {
					helpers.RetryEdit(bot, c.msg, fmt.Sprintf("❌ SenseVoice model: %s", markdown.EscapeHTML(err.Error())), helpers.SendOpts{HTML: true})
					return c.answer("", false)
				}
				cfg.SenseVoiceModelPath = modelPath
			}
			if engine == "whisper" {
				whisperPath := cfg.WhisperPath
				if whisperPath == "" {
					for _, name := range []string{"whisper-cli", "whisper-cpp", "whisper"} {
						if p, err := exec.LookPath(name); err == nil {
							whisperPath = p
							break
						}
					}
				}
				if whisperPath == "" {
					helpers.RetryEdit(bot, c.msg, "❌ whisper.cpp not found. Install: `yay -S whisper.cpp-cuda`", helpers.SendOpts{HTML: true})
					return c.answer("", false)
				}
				cfg.WhisperPath = whisperPath
				helpers.RetryEdit(bot, c.msg, "⏳ Checking whisper model...", helpers.SendOpts{HTML: true})
				modelPath, err := helpers.EnsureWhisperModel()
				if err != nil {
					helpers.RetryEdit(bot, c.msg, fmt.Sprintf("❌ Whisper model: %s", markdown.EscapeHTML(err.Error())), helpers.SendOpts{HTML: true})
					return c.answer("", false)
				}
				cfg.ModelPath = modelPath
			}
			if engine == "api" {
				if cfg.VoiceAPIBaseURL == "" {
					return c.answer("❌ Run `tg-cli voice` to configure the API engine first", false)
				}
			}
			cfg.VoiceEngine = engine
			if err := config.SaveAppConfig(cfg); err != nil {
				return c.answer("❌ Failed to save", false)
			}
			text := buildVoiceText(cfg)
			menu := buildVoiceMenu(engine, cfg.VoiceAPIBaseURL != "")
			if IsSettingsMenu(bs, c.chatID, c.msg.ID) {
				appendBackButton(menu)
			}
			helpers.RetryEdit(c.bot, c.msg, text, helpers.SendOpts{Markup: menu})
			logger.Info(fmt.Sprintf("Voice engine changed to: %s", engine))
			return c.answer("✅ Engine: "+engine, false)
		}
		if strings.HasPrefix(data, "lang:") {
			lang := strings.TrimPrefix(data, "lang:")
			if lang == "auto" {
				cfg.Language = ""
			} else {
				cfg.Language = lang
			}
			if err := config.SaveAppConfig(cfg); err != nil {
				return c.answer("❌ Failed to save", false)
			}
			engine := cfg.VoiceEngine
			if engine == "" {
				engine = "whisper"
			}
			text := buildVoiceText(cfg)
			menu := buildVoiceMenu(engine, cfg.VoiceAPIBaseURL != "")
			if IsSettingsMenu(bs, c.chatID, c.msg.ID) {
				appendBackButton(menu)
			}
			helpers.RetryEdit(c.bot, c.msg, text, helpers.SendOpts{Markup: menu})
			logger.Info(fmt.Sprintf("Voice language changed to: %s", lang))
			return c.answer("✅ Language: "+lang, false)
		}
		if strings.HasPrefix(data, "model:") {
			modelName := strings.TrimPrefix(data, "model:")
			var selected helpers.VoiceModelInfo
			found := false
			for _, m := range helpers.WhisperModels {
				if m.Name == modelName {
					selected = m
					found = true
					break
				}
			}
			if !found {
				return c.answer("❌ Unknown model", false)
			}
			helpers.RetryEdit(bot, c.msg, fmt.Sprintf("⏳ Checking whisper model %s...", markdown.EscapeHTML(selected.Name)), helpers.SendOpts{HTML: true})
			modelsDir := filepath.Join(config.GetConfigDir(), "models")
			home, _ := os.UserHomeDir()
			systemModelsDir := filepath.Join(home, ".local", "share", "whisper.cpp", "models")
			var modelPath string
			if helpers.FileExists(filepath.Join(modelsDir, selected.Filename)) {
				modelPath = filepath.Join(modelsDir, selected.Filename)
			} else if helpers.FileExists(filepath.Join(systemModelsDir, selected.Filename)) {
				modelPath = filepath.Join(systemModelsDir, selected.Filename)
			} else {
				modelPath = filepath.Join(systemModelsDir, selected.Filename)
				modelURL := fmt.Sprintf("https://huggingface.co/ggerganov/whisper.cpp/resolve/main/%s", selected.Filename)
				if err := os.MkdirAll(systemModelsDir, 0755); err != nil {
					helpers.RetryEdit(bot, c.msg, fmt.Sprintf("❌ Failed to create dir: %s", markdown.EscapeHTML(err.Error())), helpers.SendOpts{HTML: true})
					return c.answer("", false)
				}
				if err := helpers.DownloadFile(modelPath, modelURL); err != nil {
					helpers.RetryEdit(bot, c.msg, fmt.Sprintf("❌ Download failed: %s", markdown.EscapeHTML(err.Error())), helpers.SendOpts{HTML: true})
					return c.answer("", false)
				}
			}
			cfg.ModelPath = modelPath
			if err := config.SaveAppConfig(cfg); err != nil {
				return c.answer("❌ Failed to save", false)
			}
			engine := cfg.VoiceEngine
			if engine == "" {
				engine = "whisper"
			}
			text := buildVoiceText(cfg)
			menu := buildVoiceMenu(engine, cfg.VoiceAPIBaseURL != "")
			if IsSettingsMenu(bs, c.chatID, c.msg.ID) {
				appendBackButton(menu)
			}
			helpers.RetryEdit(c.bot, c.msg, text, helpers.SendOpts{Markup: menu})
			logger.Info(fmt.Sprintf("Whisper model changed to: %s path=%s", selected.Name, modelPath))
			return c.answer("✅ Model: "+selected.Name, false)
		}
		return c.answer("", false)
	})

	h.add("cron_delete", func(c *incoming) error {
		jobID := c.data
		if bs.CronJobs.Remove(jobID) {
			c.answer("✅ Job deleted", false)
			logger.Info(fmt.Sprintf("Cron job deleted via TG: id=%s", jobID[:8]))
			jobs := bs.CronJobs.All()
			if len(jobs) == 0 {
				if IsSettingsMenu(bs, c.chatID, c.msg.ID) {
					menu := &tg.ReplyInlineMarkup{}
					appendBackButton(menu)
					return helpers.RetryEdit(c.bot, c.msg, "⏰ <b>Cron Jobs</b>\n\nNo cron jobs configured.", helpers.SendOpts{HTML: true, Markup: menu})
				}
				return helpers.RetryEdit(c.bot, c.msg, "📋 No cron jobs configured.")
			}
			var text strings.Builder
			text.WriteString("📋 <b>Cron Jobs</b>\n\n")
			markup := &tg.ReplyInlineMarkup{}
			var rows []tg.KeyboardInlineButtonRow
			for _, j := range jobs {
				modeIcon := "🖥️"
				if j.Mode == "inject" {
					modeIcon = "💉"
				}
				onceTag := ""
				if j.Once {
					onceTag = " [once]"
				}
				agentInfo := ""
				if j.AgentName != "" {
					agentInfo = fmt.Sprintf(" → %s", j.AgentName)
				}
				lastRunStr := "never"
				if !j.LastRun.IsZero() {
					lastRunStr = helpers.RelativeTime(j.LastRun)
				}
				nameStr := ""
				if j.Name != "" {
					nameStr = fmt.Sprintf(" <b>%s</b>", j.Name)
				}
				text.WriteString(fmt.Sprintf("%s <code>%s</code>%s%s%s\n📅 %s | Last: %s\n📝 %s\n\n",
					modeIcon, j.ID[:8], nameStr, onceTag, agentInfo, j.Schedule, lastRunStr, j.Prompt))
				btnLabel := "🗑 " + j.ID[:8]
				if j.Name != "" {
					btnLabel = "🗑 " + j.Name
				}
				rows = append(rows, helpers.Row(helpers.Button(btnLabel, "cron_delete", j.ID)))
			}
			fullText := text.String()
			chunks := helpers.SplitBody(fullText, 3900)
			if len(chunks) <= 1 {
				markup = helpers.Keyboard(rows...)
				if IsSettingsMenu(bs, c.chatID, c.msg.ID) {
					appendBackButton(markup)
				}
				return helpers.RetryEdit(c.bot, c.msg, fullText, helpers.SendOpts{HTML: true, Markup: markup})
			}
			kb := helpers.BuildPageKeyboardWithExtra(1, len(chunks), rows)
			if IsSettingsMenu(bs, c.chatID, c.msg.ID) {
				appendBackButton(kb)
			}
			sent, err := helpers.RetrySend(bot, c.chatID, chunks[0]+fmt.Sprintf("\n\n📄 1/%d", len(chunks)), helpers.SendOpts{TopicID: c.topicID, HTML: true, Markup: kb})
			if err != nil {
				return err
			}
			bs.Pages.Store(c.chatID, sent, "", &stores.PageEntry{TopicID: c.topicID, Chunks: chunks, PermRows: rows})
			return nil
		}
		c.answer("❌ Job not found", false)
		return nil
	})

	h.add("mailbox_bind", func(c *incoming) error {
		chatID := c.chatID
		if err := config.UpdateRoutes(func(routes *config.Routes) bool {
			routes.MailboxChatID = chatID
			return true
		}); err != nil {
			return c.answer("❌ Failed to save", false)
		}
		logger.Info(fmt.Sprintf("Mailbox group bound: chat=%d", chatID))
		if IsSettingsMenu(bs, c.chatID, c.msg.ID) {
			menu := helpers.Keyboard(helpers.Row(helpers.Button("✅ Bound (click to unbind)", "mailbox_unbind")))
			appendBackButton(menu)
			helpers.RetryEdit(c.bot, c.msg, fmt.Sprintf("📬 <b>Mailbox Group</b>\nStatus: ✅ Bound as mailbox group\nChat ID: %d", chatID), helpers.SendOpts{HTML: true, Markup: menu})
			return c.answer("✅ Bound", false)
		}
		c.answer("✅ Bound", false)
		menu := helpers.Keyboard(helpers.Row(helpers.Button("✅ Bound (click to unbind)", "mailbox_unbind")))
		return helpers.RetryEdit(c.bot, c.msg, fmt.Sprintf("📬 Mailbox Group\nStatus: ✅ Bound as mailbox group\nChat ID: %d", chatID), helpers.SendOpts{Markup: menu})
	})

	h.add("mailbox_unbind", func(c *incoming) error {
		if err := config.UpdateRoutes(func(routes *config.Routes) bool {
			routes.MailboxChatID = 0
			return true
		}); err != nil {
			return c.answer("❌ Failed to save", false)
		}
		logger.Info("Mailbox group unbound")
		if IsSettingsMenu(bs, c.chatID, c.msg.ID) {
			chatID := c.chatID
			menu := helpers.Keyboard(helpers.Row(helpers.Button("📬 Bind as mailbox group", "mailbox_bind")))
			appendBackButton(menu)
			helpers.RetryEdit(c.bot, c.msg, fmt.Sprintf("📬 <b>Mailbox Group</b>\nStatus: Not bound\nChat ID: %d", chatID), helpers.SendOpts{HTML: true, Markup: menu})
			return c.answer("Unbound", false)
		}
		c.answer("Unbound", false)
		chatID := c.chatID
		menu := helpers.Keyboard(helpers.Row(helpers.Button("📬 Bind as mailbox group", "mailbox_bind")))
		return helpers.RetryEdit(c.bot, c.msg, fmt.Sprintf("📬 Mailbox Group\nStatus: Not bound\nChat ID: %d", chatID), helpers.SendOpts{Markup: menu})
	})

	h.add("settings", func(c *incoming) error {
		// Answer first: a submenu render can take seconds and Telegram's callback timeout would leave the click without a reaction.
		c.answer("", false)
		RenderSettingsSubmenu(bs, c.msg, c.data)
		return nil
	})

	h.add("settings_perm", func(c *incoming) error {
		action := c.data
		val, ok := bs.SettingsMenuMsgs.Load(stores.MessageKey(c.chatID, c.msg.ID))
		if !ok {
			return c.answer("❌ Session expired", false)
		}
		tmuxStr, _ := val.(string)
		target, err := injector.ParseTarget(tmuxStr)
		if err != nil {
			return c.answer("❌ Invalid target", false)
		}
		if action == "status" {
			mode, _, err := helpers.DetectPermMode(target)
			if err != nil {
				return c.answer(fmt.Sprintf("❌ %v", err), false)
			}
			return c.answer(fmt.Sprintf("Current: %s", mode), false)
		}
		finalMode, err := helpers.SwitchPermMode(target, action)
		if err != nil {
			return c.answer(fmt.Sprintf("❌ %v", err), false)
		}
		menu := buildPermSubMenu(finalMode, helpers.DetectBackend(tmuxStr) == "agy")
		bs.SettingsMenuMsgs.Store(stores.MessageKey(c.chatID, c.msg.ID), tmuxStr)
		appendBackButton(menu)
		helpers.RetryEdit(bot, c.msg, fmt.Sprintf("🔒 <b>Permission Mode</b>\n📟 %s\nCurrent: %s", notify.FormatPaneID(tmuxStr), finalMode), helpers.SendOpts{HTML: true, Markup: menu})
		return c.answer("✅ "+finalMode, false)
	})

	h.add("settings_displayname", func(c *incoming) error {
		if c.data == "set" {
			helpers.RetryEdit(bot, c.msg, "👤 <b>Display Name</b>\n\nReply to this message with your desired display name:", helpers.SendOpts{HTML: true})
			bs.SettingsMenuMsgs.Store(stores.MessageKey(c.chatID, c.msg.ID), "displayname")
			return c.answer("Reply with name", false)
		}
		return c.answer("", false)
	})

	h.add("settings_bind", func(c *incoming) error {
		sessions := bs.SessionState.All()
		if len(sessions) == 0 {
			return c.answer("No active sessions", false)
		}
		// Answer first: a supergroup needs a getChat request before the edit.
		c.answer("", false)
		chat := c.chatID
		title := c.title
		topicID := c.topicID
		forum := false
		if constant.TDLibPeerID(chat).IsChannel() {
			chatInfo, err := helpers.FetchChatInfo(bot, chat)
			if err != nil {
				helpers.RetryEdit(bot, c.msg, "❌ "+markdown.EscapeHTML(err.Error()), helpers.SendOpts{HTML: true})
				return nil
			}
			forum = chatInfo.IsForum
			title = chatInfo.Title
		}
		sel := &tg.ReplyInlineMarkup{}
		var rows []tg.KeyboardInlineButtonRow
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
			items = append(items, BindMenuItem{Key: key, Label: label})
			rows = append(rows, helpers.Row(helpers.Button(fmt.Sprintf("🔗 %d: %s%s", idx, label, cwdStr), "bind_select", fmt.Sprintf("%d", idx))))
			idx++
		}
		if len(items) == 0 {
			helpers.RetryEdit(bot, c.msg, "❌ No named sessions to bind. Name a session first with /bot_name.", helpers.SendOpts{HTML: true})
			return nil
		}
		sel = helpers.Keyboard(rows...)
		appendBackButton(sel)
		bs.BindMenuItems.Store(stores.MessageKey(c.chatID, c.msg.ID), BindMenuContext{Items: items, ChatID: chat, TopicID: topicID, Forum: forum, Title: title})
		helpers.RetryEdit(bot, c.msg, "Select a session to bind to this group:", helpers.SendOpts{HTML: true, Markup: sel})
		return nil
	})
}
