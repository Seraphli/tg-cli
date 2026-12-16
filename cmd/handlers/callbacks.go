package handlers

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"

	"github.com/Seraphli/tg-cli/cmd/helpers"
	"github.com/Seraphli/tg-cli/cmd/hooks"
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

// BuildMergeNotifyText builds the merge notification text with title, status line, and collected items.
func BuildMergeNotifyText(status string, items []string) string {
	var b strings.Builder
	b.WriteString("📎 <b>Merge mode</b>\n")
	b.WriteString(status)
	if len(items) > 0 {
		b.WriteString("\n──────\n")
		for _, item := range items {
			b.WriteString(markdown.EscapeHTML(item))
			b.WriteString("\n")
		}
		b.WriteString("──────")
	}
	return b.String()
}

// ParseMergeItems extracts collected message items from existing merge notification text.
// Parses content between "──────" delimiters.
func ParseMergeItems(text string) []string {
	parts := strings.SplitN(text, "──────", 3)
	if len(parts) < 2 {
		return nil
	}
	content := strings.TrimSpace(parts[1])
	if content == "" {
		return nil
	}
	lines := strings.Split(content, "\n")
	var items []string
	for _, line := range lines {
		if line != "" {
			items = append(items, line)
		}
	}
	return items
}

var (
	ErrPageExpired    = errors.New("page expired")
	ErrPageOutOfRange = errors.New("page out of range")
)

// buildPageView renders the selected page in both formats using the same boundaries.
func buildPageView(entry *stores.PageEntry) (rich, legacy string, markup *tg.ReplyInlineMarkup) {
	page, total := entry.CurrentPage, len(entry.Chunks)
	if entry.Header != "" {
		var text string
		if entry.Collapsed {
			text = entry.CollapsedText
			if text == "" {
				text, _, _ = strings.Cut(entry.Header, "\n")
			}
		} else {
			text = helpers.CollapsiblePageHTML(entry, entry.Chunks[page-1])
		}
		return text, text, helpers.CollapsiblePageMarkup(entry)
	}
	if entry.IsPermissionPage() {
		text, markup := helpers.PermissionPageView(entry)
		return text, text, markup
	}
	if entry.PermRows != nil {
		text := entry.Chunks[page-1] + fmt.Sprintf("\n\n📄 %d/%d", page, total)
		return text, text, helpers.BuildPageKeyboardWithExtra(page, total, entry.PermRows)
	}
	nd := notify.NotificationData{
		Event: entry.Event, Project: entry.Project, CWD: entry.CWD,
		Body: entry.Chunks[page-1], TmuxTarget: entry.TmuxTarget, ToolName: entry.ToolName,
		CLICommand: entry.CLICommand, AgentName: entry.AgentName, Backend: entry.Backend,
		ContextUsedPct: -1, Page: page, TotalPages: total,
		CronJobID: entry.CronJobID, CronName: entry.CronName, CronNoHeader: entry.CronNoHeader,
		SendFrom: entry.SendFrom, SendNoHeader: entry.SendNoHeader, DeliveryStatus: entry.DeliveryStatus,
	}
	if entry.ContextWindowSize > 0 {
		nd.ContextUsedPct = entry.ContextUsedPct
		nd.ContextUsedTokens = entry.ContextUsedTokens
		nd.ContextWindowSize = entry.ContextWindowSize
	}
	rich = notify.BuildNotificationText(nd)
	legacy = rich
	if len(entry.LegacyChunks) == total {
		nd.Body = entry.LegacyChunks[page-1]
		legacy = notify.BuildNotificationText(nd)
	}
	if entry.Event == "Cron" || entry.Event == "SessionSend" {
		rich = helpers.InsertRichHr(rich)
	}
	return rich, legacy, helpers.BuildPageKeyboardWithExtra(page, total, entry.PermRows)
}

// repageLegacy preserves the selected raw position while replacing the page boundaries.
func repageLegacy(entry *stores.PageEntry) error {
	page, total := entry.CurrentPage, len(entry.Chunks)
	source := entry.Source
	var err error
	if entry.Header == CaptureHeader {
		err = rebuildCapturePages(entry, helpers.PageLegacy, 0)
	} else {
		err = helpers.BuildCollapsiblePages(entry, helpers.PageLegacy, 0)
	}
	if err != nil {
		return err
	}
	switch {
	case page == total && (page > 1 || entry.Header == CaptureHeader):
		entry.CurrentPage = len(entry.Chunks)
	case page == 1:
		entry.CurrentPage = 1
	default:
		start := source.Ends[page-2]
		entry.CurrentPage = sort.Search(len(entry.Source.Ends), func(i int) bool {
			return entry.Source.Ends[i] > start
		}) + 1
	}
	return nil
}

// PreviewPage renders the requested page or collapse view without editing the message or its cache.
func PreviewPage(entry *stores.PageEntry, page int, collapsed bool) (string, *tg.ReplyInlineMarkup, int, int, error) {
	if page < 1 || page > len(entry.Chunks) {
		return "", nil, 0, 0, ErrPageOutOfRange
	}
	next := *entry
	next.CurrentPage, next.Collapsed = page, collapsed
	if next.Source != nil && next.Header == "" && !next.IsPermissionPage() {
		if !next.Rich {
			text, markup, err := helpers.LegacyNotificationPageView(&next)
			return text, markup, next.CurrentPage, len(next.Chunks), err
		}
		text, markup, err := helpers.NotificationPageView(&next, helpers.PageRich)
		return text, markup, next.CurrentPage, len(next.Chunks), err
	}
	text, legacy, markup := buildPageView(&next)
	if next.RawMode || next.Rich {
		return text, markup, page, len(next.Chunks), nil
	}
	var err error
	if next.IsPermissionPage() {
		text, markup, err = helpers.LegacyPermissionPageView(&next)
	} else {
		text, markup, err = legacyPageView(&next, legacy, markup)
	}
	if err != nil {
		return "", nil, 0, 0, err
	}
	return text, markup, next.CurrentPage, len(next.Chunks), nil
}

func legacyPageView(entry *stores.PageEntry, text string, markup *tg.ReplyInlineMarkup) (string, *tg.ReplyInlineMarkup, error) {
	err := helpers.CheckLegacyPageHTML(text)
	if err == nil || entry.Source == nil {
		return text, markup, err
	}
	if err := repageLegacy(entry); err != nil {
		return "", nil, err
	}
	_, text, markup = buildPageView(entry)
	return text, markup, nil
}

// EditPage sends a page turn from Telegram or the HTTP callback.
func EditPage(bs *types.BotState, msg *tg.Message, entry *stores.PageEntry, page int) error {
	if msg == nil || msg.PeerID == nil || telegram.ChatID(msg.PeerID) != entry.ChatID {
		return ErrPageExpired
	}
	if page < 1 || page > len(entry.Chunks) {
		return ErrPageOutOfRange
	}
	if entry.IsPermissionPage() {
		if !entry.MatchesPermissionPage(telegram.ChatID(msg.PeerID), topicOf(msg), entry.SessionID) {
			return ErrPageExpired
		}
		return helpers.NavigatePermissionPage(bs, msg.ID, entry, page)
	}
	return editPageQueued(bs, msg, entry, page, false)
}

func editPageQueued(bs *types.BotState, msg *tg.Message, entry *stores.PageEntry, page int, collapsed bool) error {
	key := entry.SessionID
	if key == "" {
		key = fmt.Sprintf("page-chat:%d", entry.ChatID)
	}
	return bs.MessageQueue.Dispatch(key, "msg:page", func() error {
		current, ok := bs.Pages.Get(telegram.ChatID(msg.PeerID), msg.ID)
		if !ok || current.IsPermissionPage() || current.SessionID != entry.SessionID || current.TopicID != entry.TopicID {
			return ErrPageExpired
		}
		next := *current
		if page == 0 {
			if current.Header == "" {
				return ErrPageExpired
			}
			page = current.CurrentPage
			if page < 1 || page > len(current.Chunks) {
				page = 1
			}
		}
		if page < 1 || page > len(current.Chunks) {
			return ErrPageOutOfRange
		}
		next.CurrentPage, next.Collapsed = page, collapsed
		if err := deliverPageEdit(bs.Bot, msg, &next); err != nil {
			return err
		}
		bs.Pages.Replace(telegram.ChatID(msg.PeerID), msg.ID, current, &next)
		return nil
	})
}

func deliverPageEdit(bot *telegram.Client, msg *tg.Message, entry *stores.PageEntry) error {
	if entry.Source != nil && entry.Header == "" {
		_, err := helpers.EditNotificationPage(bot, msg, entry, false)
		return err
	}
	rich, legacy, markup := buildPageView(entry)
	if entry.RawMode {
		err := helpers.RetryEdit(bot, msg, rich, helpers.SendOpts{Markup: markup})
		return err
	}
	if entry.Rich {
		var delivery helpers.RichDelivery
		err := helpers.RetryEditRich(bot, msg, rich, helpers.RichSendOpts{
			Markup: markup, SkipEntityDetection: entry.PermRows != nil || entry.Header != "",
			LegacyHTML: legacy, Delivery: &delivery,
		})
		if err == nil {
			entry.Rich = !delivery.Legacy
			return nil
		}
		if !errors.Is(err, helpers.ErrLegacyPageLimit) {
			return err
		}
	}
	legacy, markup, err := legacyPageView(entry, legacy, markup)
	if err != nil {
		return err
	}
	if err := helpers.RetryEdit(bot, msg, legacy, helpers.SendOpts{Markup: markup, HTML: true}); err != nil {
		return err
	}
	entry.Rich = false
	return nil
}

// askMarkupLabels flattens an inline keyboard's button labels (row-major). Used to inspect the ✅
// prefix on selected AskUserQuestion options from tests.
func askMarkupLabels(m *tg.ReplyInlineMarkup) []string {
	var labels []string
	for _, row := range m.Rows {
		for _, b := range row.Buttons {
			labels = append(labels, b.Text)
		}
	}
	return labels
}

// ToggleAskAndReedit toggles an option and updates only the delivered action card's keyboard.
// It returns the displayed labels and any error from editing the keyboard.
func ToggleAskAndReedit(bs *types.BotState, editMsg *tg.Message, snap stores.EntrySnapshot, qIdx, optIdx int) ([]string, error) {
	if qIdx < 0 || qIdx >= len(snap.Questions) || optIdx < 0 || optIdx >= len(snap.Questions[qIdx].OptionLabels) {
		return nil, errors.New("invalid question option")
	}
	questions, err := bs.PendingWait.ToggleQuestionOption(snap.UUID, qIdx, optIdx)
	if err != nil {
		return nil, err
	}
	newMarkup := helpers.RebuildAskMarkup(questions, snap.MsgText)
	editErr := helpers.RetryFreezeEdit(bs.Bot, editMsg, "", newMarkup)
	return askMarkupLabels(newMarkup), editErr
}

// audioExt derives a file extension for an Audio/Document media file from its filename or MIME type,
// falling back to "bin" when neither yields anything usable.
func audioExt(fileName, mime string) string {
	if fileName != "" {
		if e := strings.TrimPrefix(filepath.Ext(fileName), "."); e != "" {
			return e
		}
	}
	if idx := strings.LastIndex(mime, "/"); idx != -1 && idx+1 < len(mime) {
		return mime[idx+1:]
	}
	return "bin"
}

// RegisterCallbackHandlers registers all Telegram inline button callback handlers.
func RegisterCallbackHandlers(bs *types.BotState) handlerTable {
	h := handlerTable{}
	bs.Bot.Dispatcher.OnBotCallbackQuery(func(ctx context.Context, _ tg.Entities, q *tg.UpdateBotCallbackQuery) error {
		m, err := bs.Bot.ReadMessage(ctx, telegram.ChatID(q.Peer), q.MsgID, q.QueryID)
		if err != nil && !errors.Is(err, telegram.ErrMessageMissing) {
			return err
		}
		return h.DispatchCallback(ctx, bs.Bot, q, m)
	})

	bot := bs.Bot
	registerAGYHistory(bs, h)
	h.add("p", func(c *incoming) error {
		pageNum, err := strconv.Atoi(c.data)
		if err != nil {
			return c.answer("", false)
		}
		msg := c.msg
		if msg == nil || msg.PeerID == nil {
			return c.answer("Page expired", false)
		}
		entry, ok := bs.Pages.Get(telegram.ChatID(msg.PeerID), msg.ID)
		if !ok || entry.TopicID != c.topicID {
			return c.answer("Page expired", false)
		}
		err = EditPage(bs, msg, entry, pageNum)
		switch {
		case errors.Is(err, ErrPageExpired), errors.Is(err, helpers.ErrPermissionPageExpired):
			return c.answer("Page expired", false)
		case err != nil && !errors.Is(err, ErrPageOutOfRange):
			logger.Debug(fmt.Sprintf("edit page error: %v", err))
		}
		return c.answer("", false)
	})

	// "ce" callback: collapse or expand a capture or forward.
	h.add("ce", func(c *incoming) error {
		msg := c.msg
		if msg == nil || msg.PeerID == nil {
			return c.answer("Expired", false)
		}
		entry, ok := bs.Pages.Get(telegram.ChatID(msg.PeerID), msg.ID)
		if !ok || entry.TopicID != c.topicID || entry.IsPermissionPage() || entry.Header == "" {
			return c.answer("Expired", false)
		}
		err := editPageQueued(bs, msg, entry, 0, c.data == "c")
		if errors.Is(err, ErrPageExpired) {
			return c.answer("Expired", false)
		}
		if err != nil {
			logger.Debug(fmt.Sprintf("ce edit error: %v", err))
		}
		return c.answer("", false)
	})

	// "del" callback: delete the transient message the button sits on
	h.add("del", func(c *incoming) error {
		msgID := c.msg.ID
		if err := bot.Delete(bot.Context, c.chatID, msgID); err != nil {
			logger.Info(fmt.Sprintf("del callback: delete failed msg_id=%d", msgID))
			return c.answer("⚠️ Can't delete (>48h)", false)
		}
		logger.Info(fmt.Sprintf("del callback: deleted msg_id=%d", msgID))
		return c.answer("", false)
	})

	h.add("perm", func(c *incoming) error {
		msg := c.msg
		if msg == nil || msg.PeerID == nil || telegram.ChatID(msg.PeerID) == 0 {
			return c.answer("Expired", false)
		}
		snap, ok := bs.PendingWait.FindByMessageSnapshot(msg.ID, telegram.ChatID(msg.PeerID), topicOf(msg))
		if !ok || snap.Resolved || snap.ToolName == "AskUserQuestion" {
			return c.answer("Expired", false)
		}
		decision := c.data
		if snap.Backend == "agy" {
			if c.senderID == 0 ||
				(!pairing.IsAllowed(strconv.FormatInt(c.senderID, 10)) && !pairing.IsAllowed(strconv.FormatInt(telegram.ChatID(msg.PeerID), 10))) {
				return c.answer("Not paired", false)
			}
			if err := hooks.DecideAGYPermission(bs, snap, decision); err != nil {
				if errors.Is(err, helpers.ErrAGYApprovalExpired) {
					return c.answer("Expired", false)
				}
				return c.answer(err.Error(), false)
			}
		} else if decision == "cancel" {
			if doCancelPerm(bs, snap) == "" {
				return c.answer("Expired", false)
			}
		} else if _, err := doDecidePerm(bs, snap, decision); err != nil {
			if err.Error() == "session disconnected" {
				return c.answer("⚠️ Session disconnected", false)
			}
			return c.answer("Expired or invalid", false)
		}
		if decision == "cancel" {
			return c.answer("❌ Cancelled", false)
		}
		if strings.HasPrefix(decision, "s") {
			decision = "Always Allow"
		}
		return c.answer("✅ "+decision, false)
	})

	h.add("tool", func(c *incoming) error {
		parts := strings.SplitN(c.data, "|", 2)
		if len(parts) < 2 {
			return c.answer("Invalid data", false)
		}
		toolName := parts[0]
		switch toolName {
		case "AskUserQuestion":
			msg := c.msg
			if msg == nil || msg.PeerID == nil {
				return c.answer("Expired", false)
			}
			snap, ok := bs.PendingWait.FindByMessageSnapshot(msg.ID, telegram.ChatID(msg.PeerID), topicOf(msg))
			if !ok || snap.ToolName != "AskUserQuestion" {
				return c.answer("Expired", false)
			}
			// Check session alive before processing tool response
			if snap.TmuxTarget != "" && !checkSessionAlive(bs, snap.TmuxTarget) {
				return c.answer("⚠️ Session disconnected", false)
			}
			if snap.Resolved {
				return c.answer("Already answered", false)
			}
			if parts[1] == "cancel" {
				helpers.DoCancelAsk(bot, bs.PendingWait, bs.PendingMsgStore, snap)
				return c.answer("❌ Cancelled", false)
			} else if parts[1] == "chat" {
				if err := helpers.DoChatAsk(bot, bs.PendingWait, bs.ReactionTracker, bs.PendingMsgStore, snap); err != nil {
					return c.answer("❌ "+err.Error(), false)
				}
				return c.answer("Chat mode", false)
			} else if parts[1] == "submit" {
				// Get current questions from store for building answers
				questions, hasQ := bs.PendingWait.GetQuestions(snap.UUID)
				if !hasQ {
					return c.answer("Expired", false)
				}
				snap.Questions = questions
				if err := helpers.DoRespondAsk(bot, bs.PendingWait, bs.ReactionTracker, bs.PendingMsgStore, snap, helpers.BuildAnswers(questions), ""); err != nil {
					return c.answer("❌ "+err.Error(), false)
				}
				return c.answer("✅ Submitted", false)
			} else {
				question, option, found := strings.Cut(parts[1], ":")
				qIdx, qErr := strconv.Atoi(question)
				optIdx, optErr := strconv.Atoi(option)
				if !found || qErr != nil || qIdx < 0 || qIdx >= len(snap.Questions) {
					return c.answer("Invalid question", false)
				}
				if optErr != nil || optIdx < 0 || optIdx >= len(snap.Questions[qIdx].OptionLabels) {
					return c.answer("Invalid option", false)
				}
				if snap.Questions[qIdx].MultiSelect {
					// Toggle option + rich-aware re-edit (Fix 15). Shared with /test/callback via
					// ToggleAskAndReedit so the ✅ checkmark path is E2E-tested.
					logger.Info(fmt.Sprintf("AskUserQuestion multiSelect toggle: msg_id=%d q=%d opt=%d label=%s", c.msg.ID, qIdx, optIdx, snap.Questions[qIdx].OptionLabels[optIdx]))
					// labels==nil only when the store toggle failed (entry expired); a transient re-edit error
					// is non-fatal (matches the pre-refactor behavior of ignoring the edit error).
					if labels, _ := ToggleAskAndReedit(bs, msg, snap, qIdx, optIdx); labels == nil {
						return c.answer("Expired", false)
					}
					return c.answer("Toggled", false)
				} else {
					// Select option — use store method for atomic update
					questions, err := bs.PendingWait.SelectQuestionOption(snap.UUID, qIdx, optIdx)
					if err != nil {
						return c.answer("Expired", false)
					}
					if len(questions) == 1 {
						snap.Questions = questions
						if err := helpers.DoRespondAsk(bot, bs.PendingWait, bs.ReactionTracker, bs.PendingMsgStore, snap, helpers.BuildAnswers(questions), ""); err != nil {
							return c.answer("❌ "+err.Error(), false)
						}
						return c.answer("✅ Selected", false)
					}
					logger.Info(fmt.Sprintf("AskUserQuestion option selected: msg_id=%d q=%d opt=%d label=%s", c.msg.ID, qIdx, optIdx, snap.Questions[qIdx].OptionLabels[optIdx]))
					newMarkup := helpers.RebuildAskMarkup(questions, snap.MsgText)
					helpers.RetryFreezeEdit(bot, msg, "", newMarkup)
					return c.answer("Selected", false)
				}
			}
		}
		return c.answer("", false)
	})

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
	h.add("agy_perm", func(c *incoming) error {
		return c.answer("Expired", false)
	})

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

	h.add("merge_submit", func(c *incoming) error {
		chatID := c.chatID
		key := stores.MergeKey(chatID)
		buf, ok := bs.MergeBuffers.Finish(key)
		itemCount := 0
		if buf != nil {
			itemCount = len(buf.Items)
		}
		logger.Info(fmt.Sprintf("Merge submit: key=%s found=%v items=%d", key, ok, itemCount))
		if !ok {
			// Buffer expired — parse items from existing message text
			items := ParseMergeItems(c.msg.Message)
			c.answer("⚠️ Buffer expired", false)
			return helpers.RetryEdit(c.bot, c.msg, BuildMergeNotifyText("⚠️ Buffer expired", items), helpers.SendOpts{HTML: true})
		}
		if len(buf.Items) == 0 {
			c.answer("⚠️ No messages collected", false)
			return helpers.RetryEdit(c.bot, c.msg, BuildMergeNotifyText("⚠️ No messages collected", nil), helpers.SendOpts{HTML: true})
		}
		merged := strings.Join(buf.Items, "\n")
		if err := safeInjectText(bs, buf.TmuxTarget, merged); err != nil {
			c.answer("❌ Injection failed", false)
			return helpers.RetryEdit(c.bot, c.msg, BuildMergeNotifyText(fmt.Sprintf("❌ Injection failed: %v", err), buf.Items), helpers.SendOpts{HTML: true})
		}
		logger.Info(fmt.Sprintf("Merge submitted: target=%s items=%d text=%s", buf.TmuxTarget, len(buf.Items), merged))
		recordPending(bs, buf.TmuxTarget, chatID, c.msg.ID)
		c.answer(fmt.Sprintf("✅ Submitted %d messages", len(buf.Items)), false)
		return helpers.RetryEdit(c.bot, c.msg, BuildMergeNotifyText(fmt.Sprintf("✅ Submitted (%d messages)", len(buf.Items)), buf.Items), helpers.SendOpts{HTML: true})
	})

	h.add("merge_cancel", func(c *incoming) error {
		chatID := c.chatID
		key := stores.MergeKey(chatID)
		logger.Info(fmt.Sprintf("Merge cancel: key=%s", key))
		buf, ok := bs.MergeBuffers.Finish(key)
		var items []string
		if ok && buf != nil {
			items = buf.Items
		} else {
			items = ParseMergeItems(c.msg.Message)
		}
		c.answer("Cancelled", false)
		return helpers.RetryEdit(c.bot, c.msg, BuildMergeNotifyText("❌ Cancelled", items), helpers.SendOpts{HTML: true})
	})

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

	// "vretry" callback: a per-engine retry button on the voice status message in its failed state.
	// Payload is "<engine>|<replyToID>|<threadID>", captured at failure time so the original routing is
	// restored. The handler edits that same status message in place through the retry.
	h.add("vretry", func(c *incoming) error {
		// A6: clear the client spinner BEFORE the (possibly minutes-long) transcription behind the
		// handler-level FIFO queue (audio_status.go).
		c.answer("", false)
		parts := strings.SplitN(c.data, "|", 4)
		if len(parts) < 3 {
			err := helpers.ClearKeyboard(bot, c.msg, "❌ Invalid retry data.")
			return err
		}
		engine := parts[0]
		replyToID, _ := strconv.Atoi(parts[1])
		threadID, _ := strconv.Atoi(parts[2])
		// Read the original voice from the status and retain its routing
		// coordinates, even if the current binding has since changed.
		v := c.reply
		if v == nil || messageKind(v) == "photo" {
			return helpers.ClearKeyboard(bot, c.msg, "❌ Original audio unavailable, please resend.")
		}
		fileID, name, mime, err := mediaFile(v)
		if err != nil {
			return helpers.ClearKeyboard(bot, c.msg, "❌ Original audio unavailable, please resend.")
		}
		ext := audioExt(name, mime)
		if messageKind(v) == "voice" {
			ext = "ogg"
		}
		original := &incoming{bot: bot, msg: v, chatID: c.chatID, senderID: c.senderID, topicID: threadID}
		if len(parts) == 4 {
			original.audioRoute = parts[3]
		}
		if replyToID > 0 {
			original.reply, err = bot.ReadMessage(bot.Context, c.chatID, replyToID, 0)
			if err != nil {
				return helpers.ClearKeyboard(bot, c.msg, "❌ Original message unavailable.")
			}
		}
		logger.Info(fmt.Sprintf("vretry: retrying with forced engine=%s", engine))
		cfg, _ := config.LoadAppConfig()
		return handleAudioTranscription(bs, original, bot, fileID, ext, cfg.VoicePrefix, engine, c.msg)
	})

	h.add("upgrade", func(c *incoming) error {
		tmuxTarget := c.data
		logger.Info(fmt.Sprintf("Upgrade callback: target=%s", tmuxTarget))
		if helpers.IsSessionRunning(bs.HookRunning, tmuxTarget) {
			return c.answer("⚠️ Session is busy. Wait for idle before upgrading.", false)
		}
		helpers.RetryEdit(bot, c.msg, fmt.Sprintf("🔄 Upgrading CC...\n📟 %s", notify.FormatPaneID(tmuxTarget)), helpers.SendOpts{HTML: true})
		go func() {
			if err := doUpgradeSession(bs, tmuxTarget); err != nil {
				logger.Error(fmt.Sprintf("doUpgradeSession failed: %v", err))
				helpers.RetryEdit(bot, c.msg, fmt.Sprintf("❌ Upgrade failed: %s\n📟 %s", err.Error(), notify.FormatPaneID(tmuxTarget)), helpers.SendOpts{HTML: true})
				return
			}
			helpers.RetryEdit(bot, c.msg, fmt.Sprintf("✅ CC restarted\n📟 %s", notify.FormatPaneID(tmuxTarget)), helpers.SendOpts{HTML: true})
		}()
		return c.answer("", false)
	})
	registerRewindCallbacks(bs, h)
	registerMediaCallbacks(bs, h)
	registerBusyInterruptCallback(bs, h)
	return h
}
