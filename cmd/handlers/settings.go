package handlers

import (
	"fmt"
	"strings"

	"github.com/Seraphli/tg-cli/cmd/helpers"
	"github.com/Seraphli/tg-cli/cmd/stores"
	"github.com/Seraphli/tg-cli/cmd/types"
	"github.com/Seraphli/tg-cli/internal/config"
	"github.com/Seraphli/tg-cli/internal/injector"
	"github.com/Seraphli/tg-cli/internal/markdown"
	"github.com/Seraphli/tg-cli/internal/notify"
	"github.com/Seraphli/tg-cli/internal/telegram"
	"github.com/gotd/td/tg"
)

// buildVoiceText builds the voice settings display text.
func buildVoiceText(cfg config.AppConfig) string {
	engine := cfg.VoiceEngine
	if engine == "" {
		engine = "whisper"
	}
	lang := cfg.Language
	if lang == "" {
		lang = "auto"
	}
	text := fmt.Sprintf("🎙 Voice Settings\nEngine: %s", engine)
	if engine == "whisper" {
		model := helpers.CurrentWhisperModelName()
		if model == "" {
			model = "none"
		}
		text += fmt.Sprintf("\nModel: %s", model)
	}
	if engine == "api" {
		baseURL := cfg.VoiceAPIBaseURL
		if baseURL == "" {
			baseURL = "none"
		}
		model := cfg.VoiceAPIModel
		if model == "" {
			model = "none"
		}
		text += fmt.Sprintf("\nBase URL: %s\nModel: %s", baseURL, model)
	}
	text += fmt.Sprintf("\nLanguage: %s", lang)
	return text
}

// buildVoiceMenu builds the voice settings inline keyboard. The api engine button is only
// shown when apiConfigured (cfg.VoiceAPIBaseURL != "") — run `tg-cli voice` to configure it first.
func buildVoiceMenu(engine string, apiConfigured bool) *tg.ReplyInlineMarkup {
	menu := &tg.ReplyInlineMarkup{}
	btnWhisper := helpers.Button("🔊 whisper", "voice", "engine:whisper")
	btnSenseVoice := helpers.Button("🔊 sensevoice", "voice", "engine:sensevoice")
	btnLangAuto := helpers.Button("🌐 auto", "voice", "lang:auto")
	btnLangZh := helpers.Button("🇨🇳 zh", "voice", "lang:zh")
	btnLangEn := helpers.Button("🇺🇸 en", "voice", "lang:en")
	btnLangJa := helpers.Button("🇯🇵 ja", "voice", "lang:ja")
	engineRow := []tg.KeyboardInlineButton{btnWhisper, btnSenseVoice}
	if apiConfigured {
		engineRow = append(engineRow, helpers.Button("🔊 api", "voice", "engine:api"))
	}
	rows := []tg.KeyboardInlineButtonRow{
		helpers.Row(engineRow...),
	}
	if engine == "" || engine == "whisper" {
		rows = append(rows,
			helpers.Row(
				helpers.Button("tiny", "voice", "model:tiny"),
				helpers.Button("base", "voice", "model:base"),
				helpers.Button("small", "voice", "model:small"),
			),
			helpers.Row(
				helpers.Button("medium", "voice", "model:medium"),
				helpers.Button("turbo", "voice", "model:large-v3-turbo"),
				helpers.Button("large", "voice", "model:large-v3"),
			),
		)
	}
	rows = append(rows, helpers.Row(btnLangAuto, btnLangZh, btnLangEn, btnLangJa))
	menu = helpers.Keyboard(rows...)
	return menu
}

func buildSettingsTopText() string {
	return "⚙️ <b>Bot Settings</b>\nSelect a category:"
}

func buildSettingsTopMenu() *tg.ReplyInlineMarkup {
	menu := helpers.Keyboard(
		helpers.Row(
			helpers.Button("🔒 Permission", "settings", "perm"),
			helpers.Button("🎤 Voice", "settings", "voice"),
		),
		helpers.Row(
			helpers.Button("📂 CWD", "settings", "cwd"),
			helpers.Button("🔔 Tool Notify", "settings", "toolnotify"),
		),
		helpers.Row(
			helpers.Button("🗺 Routes", "settings", "routes"),
			helpers.Button("📬 Mailbox", "settings", "mailbox"),
		),
		helpers.Row(
			helpers.Button("📊 Status", "settings", "status"),
			helpers.Button("⏰ Cron", "settings", "cron"),
		),
		helpers.Row(
			helpers.Button("👤 Display Name", "settings", "displayname"),
		),
	)
	appendDeleteButton(menu)
	return menu
}

func appendBackButton(menu *tg.ReplyInlineMarkup) {
	back := helpers.Button("⬅️ Back", "settings", "main")
	del := helpers.Button("🗑 Delete", "del")
	menu.Rows = append(menu.Rows, helpers.Row(back, del))
}

// appendDeleteButton appends a 🗑 Delete row (Unique "del").
func appendDeleteButton(menu *tg.ReplyInlineMarkup) {
	btn := helpers.Button("🗑 Delete", "del")
	menu.Rows = append(menu.Rows, helpers.Row(btn))
}

// SendSettingsMenu sends the top-level settings menu to chat (topic topicID, 0 = no topic), records it in
// SettingsMenuMsgs, and returns the sent message ID.
func SendSettingsMenu(bs *types.BotState, chat int64, topicID int) (int, error) {
	sent, err := helpers.RetrySend(bs.Bot, chat, buildSettingsTopText(), helpers.SendOpts{TopicID: topicID, Markup: buildSettingsTopMenu(), HTML: true})
	if err != nil {
		return 0, err
	}
	bs.SettingsMenuMsgs.Store(stores.MessageKey(chat, sent), true)
	return sent, nil
}

// IsSettingsMenu reports whether the given message ID is a settings menu message.
func IsSettingsMenu(bs *types.BotState, chatID int64, msgID int) bool {
	_, ok := bs.SettingsMenuMsgs.Load(stores.MessageKey(chatID, msgID))
	return ok
}

// RenderSettingsSubmenu renders the given settings sub-menu onto msg and reports
// whether data matched a known sub-menu.
func RenderSettingsSubmenu(bs *types.BotState, msg *tg.Message, data string) bool {
	switch data {
	case "main":
		helpers.RetryEdit(bs.Bot, msg, buildSettingsTopText(), helpers.SendOpts{HTML: true, Markup: buildSettingsTopMenu()})
	case "voice":
		showSettingsVoice(bs.Bot, bs, msg)
	case "cwd":
		showSettingsCwd(bs.Bot, bs, msg)
	case "toolnotify":
		showSettingsToolNotify(bs.Bot, bs, msg)
	case "perm":
		showSettingsPerm(bs.Bot, bs, msg)
	case "routes":
		showSettingsRoutes(bs.Bot, bs, msg)
	case "mailbox":
		showSettingsMailbox(bs.Bot, bs, msg)
	case "status":
		showSettingsStatus(bs.Bot, bs, msg)
	case "cron":
		showSettingsCron(bs.Bot, bs, msg)
	case "displayname":
		showSettingsDisplayName(bs.Bot, bs, msg)
	default:
		return false
	}
	return true
}

func buildPermSubMenu(currentMode string, isAGY ...bool) *tg.ReplyInlineMarkup {
	menu := &tg.ReplyInlineMarkup{}
	modes := []struct{ label, data string }{
		{"Default", "default"},
		{"Plan", "plan"},
		{"Accept edits", "acceptEdits"},
		{"Auto", "auto"},
		{"Bypass", "bypass"},
	}
	if len(isAGY) > 0 && isAGY[0] {
		modes = []struct{ label, data string }{{"Default", "default"}, {"Accept edits", "acceptEdits"}, {"Plan", "plan"}}
	}
	var row1, row2 []tg.KeyboardInlineButton
	for i, m := range modes {
		label := m.label
		if m.data == currentMode {
			label = "✅ " + label
		}
		btn := helpers.Button(label, "settings_perm", m.data)
		if i < 3 {
			row1 = append(row1, btn)
		} else {
			row2 = append(row2, btn)
		}
	}
	rows := []tg.KeyboardInlineButtonRow{helpers.Row(row1...)}
	if len(row2) > 0 {
		rows = append(rows, helpers.Row(row2...))
	}
	menu = helpers.Keyboard(rows...)
	return menu
}

// showSettingsVoice displays the voice settings sub-menu in the settings message.
func showSettingsVoice(bot *telegram.Client, bs *types.BotState, msg *tg.Message) {
	cfg, err := config.LoadAppConfig()
	if err != nil {
		helpers.RetryEdit(bot, msg, "❌ Failed to load config", helpers.SendOpts{HTML: true})
		return
	}
	engine := cfg.VoiceEngine
	if engine == "" {
		engine = "whisper"
	}
	text := buildVoiceText(cfg)
	menu := buildVoiceMenu(engine, cfg.VoiceAPIBaseURL != "")
	appendBackButton(menu)
	helpers.RetryEdit(bot, msg, text, helpers.SendOpts{HTML: true, Markup: menu})
}

func buildCwdMenu() *tg.ReplyInlineMarkup {
	menu := &tg.ReplyInlineMarkup{}
	btnTmux := helpers.Button("📟 tmux CWD", "cwd", "tmux")
	btnPayload := helpers.Button("📦 payload CWD", "cwd", "payload")
	menu = helpers.Keyboard(helpers.Row(btnTmux, btnPayload))
	return menu
}

// showSettingsCwd displays the CWD source settings sub-menu in the settings message.
func showSettingsCwd(bot *telegram.Client, bs *types.BotState, msg *tg.Message) {
	cfg, err := config.LoadAppConfig()
	if err != nil {
		helpers.RetryEdit(bot, msg, "❌ Failed to load config", helpers.SendOpts{HTML: true})
		return
	}
	current := cfg.CWDSource
	if current == "" {
		current = "tmux"
	}
	menu := buildCwdMenu()
	appendBackButton(menu)
	helpers.RetryEdit(bot, msg, fmt.Sprintf("📂 <b>CWD Source</b>\nCurrent: %s\n\nSelect source for working directory:", current), helpers.SendOpts{HTML: true, Markup: menu})
}

// showSettingsToolNotify displays the tool notification settings sub-menu in the settings message.
func showSettingsToolNotify(bot *telegram.Client, bs *types.BotState, msg *tg.Message) {
	cfg, err := config.LoadAppConfig()
	if err != nil {
		helpers.RetryEdit(bot, msg, "❌ Failed to load config", helpers.SendOpts{HTML: true})
		return
	}
	enabled := cfg.ToolNotifyEnabled == nil || *cfg.ToolNotifyEnabled
	menu := &tg.ReplyInlineMarkup{}
	var rows []tg.KeyboardInlineButtonRow
	var controlRow []tg.KeyboardInlineButton
	var textParts []string
	textParts = append(textParts, "🔔 <b>Tool Notifications</b>")
	if telegram.ChatID(msg.PeerID) < 0 {
		routes, _ := config.LoadRoutes()
		routeFound := false
		for key, route := range routes.NameRouteMap {
			if route.ChatID == telegram.ChatID(msg.PeerID) {
				routeFound = true
				// Shorten label to fit alongside other buttons in one row
				label := "✅ Forward: ON"
				if route.ToolNotifyOff {
					label = "⬜ Forward: OFF"
				}
				controlRow = append(controlRow, helpers.Button(label, "tools_route_toggle", key))
				if route.ToolNotifyOff {
					textParts = append(textParts, "Forward: ⬜ OFF — Forward tool notifications to this group")
				} else {
					textParts = append(textParts, "Forward: ✅ ON — Forward tool notifications to this group")
				}
				break
			}
		}
		if !routeFound {
			textParts = append(textParts, "💡 No route bound to this group")
		}
	}
	globalLabel := "✅ Global: ON"
	if !enabled {
		globalLabel = "⬜ Global: OFF"
	}
	globalStatus := "✅ ON"
	if !enabled {
		globalStatus = "⬜ OFF"
	}
	controlRow = append(controlRow, helpers.Button(globalLabel, "verbose", "toggle"))
	textParts = append(textParts, "Global: "+globalStatus+" — Master switch for all tool notifications")
	compactLabel := "⬜ Compact: OFF"
	compactStatus := "⬜ OFF"
	if cfg.ToolNotifyCompact {
		compactLabel = "✅ Compact: ON"
		compactStatus = "✅ ON"
	}
	controlRow = append(controlRow, helpers.Button(compactLabel, "tool_compact", "toggle"))
	textParts = append(textParts, "Compact: "+compactStatus+" — Merge tool calls into one message")
	// Place all control buttons on a single row
	rows = append(rows, helpers.Row(controlRow...))
	toolsMenu := buildToolsMenu(cfg.ToolNotifyList)
	rows = append(rows, toolsMenu.Rows...)
	menu = helpers.Keyboard(rows...)
	appendBackButton(menu)
	if len(cfg.ToolNotifyList) > 0 {
		textParts = append(textParts, "Tools: "+strings.Join(cfg.ToolNotifyList, ", "))
	} else {
		textParts = append(textParts, "Tools: (none selected)")
	}
	helpers.RetryEdit(bot, msg, strings.Join(textParts, "\n"), helpers.SendOpts{HTML: true, Markup: menu})
}

// showSettingsPerm displays the permission mode settings sub-menu in the settings message.
// Resolves the tmux target from active sessions (works for both private and group chats).
func showSettingsPerm(bot *telegram.Client, bs *types.BotState, msg *tg.Message) {
	var tmuxStr string
	if telegram.ChatID(msg.PeerID) < 0 {
		str, _, err := resolveGroupTarget(bs, telegram.ChatID(msg.PeerID), topicOf(msg))
		if err != nil {
			menu := &tg.ReplyInlineMarkup{}
			appendBackButton(menu)
			errMsg := "💡 No active sessions found."
			if err.Error() == "multiple sessions bound" {
				errMsg = "💡 Multiple sessions bound to this group. Reply to a notification message to target a specific session."
			}
			helpers.RetryEdit(bot, msg, "🔒 <b>Permission Mode</b>\n\n"+errMsg, helpers.SendOpts{HTML: true, Markup: menu})
			return
		}
		tmuxStr = str
	} else {
		sessions := bs.SessionState.All()
		if len(sessions) == 0 {
			menu := &tg.ReplyInlineMarkup{}
			appendBackButton(menu)
			helpers.RetryEdit(bot, msg, "🔒 <b>Permission Mode</b>\n\n💡 No active sessions found.", helpers.SendOpts{HTML: true, Markup: menu})
			return
		}
		if len(sessions) > 1 {
			menu := &tg.ReplyInlineMarkup{}
			appendBackButton(menu)
			helpers.RetryEdit(bot, msg, "🔒 <b>Permission Mode</b>\n\n💡 Multiple sessions active. Reply to a notification message to target a specific session.", helpers.SendOpts{HTML: true, Markup: menu})
			return
		}
		for _, info := range sessions {
			tmuxStr = info.TmuxTarget
		}
	}
	target, err := injector.ParseTarget(tmuxStr)
	if err != nil {
		menu := &tg.ReplyInlineMarkup{}
		appendBackButton(menu)
		helpers.RetryEdit(bot, msg, fmt.Sprintf("🔒 <b>Permission Mode</b>\n\n❌ Invalid target: %v", err), helpers.SendOpts{HTML: true, Markup: menu})
		return
	}
	mode, _, err := helpers.DetectPermMode(target)
	if err != nil {
		menu := &tg.ReplyInlineMarkup{}
		appendBackButton(menu)
		helpers.RetryEdit(bot, msg, fmt.Sprintf("🔒 <b>Permission Mode</b>\n\n❌ Detect mode failed: %v", err), helpers.SendOpts{HTML: true, Markup: menu})
		return
	}
	menu := buildPermSubMenu(mode, helpers.DetectBackend(tmuxStr) == "agy")
	bs.SettingsMenuMsgs.Store(stores.MessageKey(telegram.ChatID(msg.PeerID), msg.ID), tmuxStr)
	appendBackButton(menu)
	helpers.RetryEdit(bot, msg, fmt.Sprintf("🔒 <b>Permission Mode</b>\n📟 %s\nCurrent: %s", notify.FormatPaneID(tmuxStr), mode), helpers.SendOpts{HTML: true, Markup: menu})
}

func buildRoutesSections(bs *types.BotState) []string {
	routes, _ := config.LoadRoutes()
	sessions := bs.SessionState.All()
	var sections []string
	if len(routes.NameRouteMap) > 0 {
		var lines []string
		lines = append(lines, "📋 Agent routes:")
		for name, route := range routes.NameRouteMap {
			chatName := fmt.Sprintf("%d", route.ChatID)
			if route.Title != "" {
				chatName = fmt.Sprintf("%s (%d)", markdown.EscapeHTML(route.Title), route.ChatID)
			}
			topicStr := ""
			if route.TopicID != 0 {
				topicStr = fmt.Sprintf(", topic=#%d", route.TopicID)
			}
			paneID := ""
			if info := bs.SessionState.FindByName(name); info != nil {
				paneID = " (" + notify.FormatPaneID(info.TmuxTarget) + ")"
			}
			lines = append(lines, fmt.Sprintf("  %s%s → %s%s", markdown.EscapeHTML(name), paneID, chatName, topicStr))
		}
		sections = append(sections, strings.Join(lines, "\n"))
	}
	var unnamedLines []string
	for _, info := range sessions {
		if info.Name != "" {
			continue
		}
		label := notify.FormatPaneID(info.TmuxTarget)
		unnamedLines = append(unnamedLines, fmt.Sprintf("  %s → %s", label, notify.CompressPath(info.CWD)))
	}
	if len(unnamedLines) > 0 {
		sections = append(sections, "📟 Unnamed sessions:\n"+strings.Join(unnamedLines, "\n"))
	}
	return sections
}

// showSettingsRoutes displays the route bindings sub-menu in the settings message.
func showSettingsRoutes(bot *telegram.Client, bs *types.BotState, msg *tg.Message) {
	sections := buildRoutesSections(bs)
	routes, _ := config.LoadRoutes()
	menu := &tg.ReplyInlineMarkup{}
	var rows []tg.KeyboardInlineButtonRow
	var keys []string
	idx := 1
	for name := range routes.NameRouteMap {
		keys = append(keys, name)
		rows = append(rows, helpers.Row(helpers.Button(fmt.Sprintf("🗑 Unbind: %s", name), "unbind_select", fmt.Sprintf("%d", idx))))
		idx++
	}
	if telegram.ChatID(msg.PeerID) < 0 {
		sessions := bs.SessionState.All()
		if len(sessions) > 0 {
			rows = append(rows, helpers.Row(helpers.Button("🔗 Bind session to this group", "settings_bind", "")))
		}
	}
	menu.Rows = rows
	appendBackButton(menu)
	if len(keys) > 0 {
		bs.UnbindMenuItems.Store(stores.MessageKey(telegram.ChatID(msg.PeerID), msg.ID), keys)
	}
	var text string
	if len(sections) == 0 {
		text = "🗺 <b>Routes</b>\nNo active route bindings or sessions."
	} else {
		text = "🗺 <b>Routes</b>\n" + strings.Join(sections, "\n\n")
	}
	helpers.RetryEdit(bot, msg, text, helpers.SendOpts{HTML: true, Markup: menu})
}

func buildMailboxContent(chatID int64, routes config.Routes) (string, *tg.ReplyInlineMarkup) {
	menu := &tg.ReplyInlineMarkup{}
	if chatID < 0 {
		if routes.MailboxChatID == chatID {
			menu = helpers.Keyboard(helpers.Row(helpers.Button("✅ Bound (click to unbind)", "mailbox_unbind")))
			return fmt.Sprintf("📬 <b>Mailbox Group</b>\nStatus: ✅ Bound as mailbox group\nChat ID: %d", chatID), menu
		}
		if routes.MailboxChatID != 0 {
			menu = helpers.Keyboard(helpers.Row(helpers.Button("📬 Re-bind to this group", "mailbox_bind")))
			return fmt.Sprintf("📬 <b>Mailbox Group</b>\nStatus: Bound to another group (%d)\nChat ID: %d", routes.MailboxChatID, chatID), menu
		}
		menu = helpers.Keyboard(helpers.Row(helpers.Button("📬 Bind as mailbox group", "mailbox_bind")))
		return fmt.Sprintf("📬 <b>Mailbox Group</b>\nStatus: No mailbox group set\nChat ID: %d", chatID), menu
	}
	if routes.MailboxChatID != 0 {
		return fmt.Sprintf("📬 <b>Mailbox</b>\nBound to chat %d", routes.MailboxChatID), menu
	}
	return "📬 <b>Mailbox</b>\nNo mailbox group bound. Open /bot_settings → 📬 Mailbox in a group to bind it.", menu
}

// showSettingsMailbox displays the mailbox binding settings sub-menu in the settings message.
func showSettingsMailbox(bot *telegram.Client, bs *types.BotState, msg *tg.Message) {
	routes, _ := config.LoadRoutes()
	text, menu := buildMailboxContent(telegram.ChatID(msg.PeerID), routes)
	appendBackButton(menu)
	helpers.RetryEdit(bot, msg, text, helpers.SendOpts{HTML: true, Markup: menu})
}

// showSettingsStatus displays the bot status sub-menu in the settings message.
func showSettingsStatus(bot *telegram.Client, bs *types.BotState, msg *tg.Message) {
	creds, _ := config.LoadCredentials()
	paired := len(creds.PairingAllow.IDs) > 0 || creds.PairingAllow.DefaultChatID != ""
	statusLine := "❌ Not paired"
	if paired {
		statusLine = "✅ Paired and running"
	}
	menu := &tg.ReplyInlineMarkup{}
	appendBackButton(menu)
	helpers.RetryEdit(bot, msg, fmt.Sprintf("📊 <b>Status</b>\nBot: %s", statusLine), helpers.SendOpts{HTML: true, Markup: menu})
}

func buildCronContent(jobs []*stores.CronJob) (string, []tg.KeyboardInlineButtonRow) {
	var text strings.Builder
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
	return text.String(), rows
}

// showSettingsCron displays the cron jobs sub-menu in the settings message.
func showSettingsCron(bot *telegram.Client, bs *types.BotState, msg *tg.Message) {
	jobs := bs.CronJobs.All()
	menu := &tg.ReplyInlineMarkup{}
	if len(jobs) == 0 {
		appendBackButton(menu)
		helpers.RetryEdit(bot, msg, "⏰ <b>Cron Jobs</b>\nNo cron jobs configured.", helpers.SendOpts{HTML: true, Markup: menu})
		return
	}
	body, rows := buildCronContent(jobs)
	menu = helpers.Keyboard(rows...)
	appendBackButton(menu)
	helpers.RetryEdit(bot, msg, "⏰ <b>Cron Jobs</b>\n\n"+body, helpers.SendOpts{HTML: true, Markup: menu})
}

func showSettingsDisplayName(bot *telegram.Client, bs *types.BotState, msg *tg.Message) {
	cfg, err := config.LoadAppConfig()
	if err != nil {
		helpers.RetryEdit(bot, msg, "❌ Failed to load config", helpers.SendOpts{HTML: true})
		return
	}
	current := cfg.DisplayName
	if current == "" {
		current = "(not set)"
	}
	menu := helpers.Keyboard(helpers.Row(helpers.Button("✏️ Set Name", "settings_displayname", "set")))
	appendBackButton(menu)
	helpers.RetryEdit(bot, msg, fmt.Sprintf("👤 <b>Display Name</b>\nCurrent: %s\n\nClick \"Set Name\" then reply to set your display name.", current), helpers.SendOpts{HTML: true, Markup: menu})
}
