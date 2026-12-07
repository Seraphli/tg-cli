package handlers

import (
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
	tele "gopkg.in/telebot.v3"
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
func buildPageView(entry *stores.PageEntry) (rich, legacy string, markup *tele.ReplyMarkup) {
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
func PreviewPage(entry *stores.PageEntry, page int, collapsed bool) (string, *tele.ReplyMarkup, int, int, error) {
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

func legacyPageView(entry *stores.PageEntry, text string, markup *tele.ReplyMarkup) (string, *tele.ReplyMarkup, error) {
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
func EditPage(bs *types.BotState, msg *tele.Message, entry *stores.PageEntry, page int) error {
	if msg == nil || msg.Chat == nil || msg.Chat.ID != entry.ChatID {
		return ErrPageExpired
	}
	if page < 1 || page > len(entry.Chunks) {
		return ErrPageOutOfRange
	}
	if entry.IsPermissionPage() {
		if !entry.MatchesPermissionPage(msg.Chat.ID, msg.ThreadID, entry.SessionID) {
			return ErrPageExpired
		}
		return helpers.NavigatePermissionPage(bs, msg.ID, entry, page)
	}
	return editPageQueued(bs, msg, entry, page, false)
}

func editPageQueued(bs *types.BotState, msg *tele.Message, entry *stores.PageEntry, page int, collapsed bool) error {
	key := entry.SessionID
	if key == "" {
		key = fmt.Sprintf("page-chat:%d", entry.ChatID)
	}
	return bs.MessageQueue.Dispatch(key, "msg:page", func() error {
		current, ok := bs.Pages.Get(msg.Chat.ID, msg.ID)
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
		bs.Pages.Replace(msg.Chat.ID, msg.ID, current, &next)
		return nil
	})
}

func deliverPageEdit(bot *tele.Bot, msg tele.Editable, entry *stores.PageEntry) error {
	if entry.Source != nil && entry.Header == "" {
		_, err := helpers.EditNotificationPage(bot, msg, entry, false)
		return err
	}
	rich, legacy, markup := buildPageView(entry)
	if entry.RawMode {
		_, err := helpers.RetryEdit(bot, msg, rich, markup)
		return err
	}
	if entry.Rich {
		var delivery helpers.RichDelivery
		_, err := helpers.RetryEditRich(bot, msg, rich, helpers.RichSendOpts{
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
	if _, err := helpers.RetryEdit(bot, msg, legacy, markup, tele.ModeHTML); err != nil {
		return err
	}
	entry.Rich = false
	return nil
}

// askMarkupLabels flattens an inline keyboard's button labels (row-major). Used to inspect the ✅
// prefix on selected AskUserQuestion options from tests.
func askMarkupLabels(m *tele.ReplyMarkup) []string {
	var labels []string
	for _, row := range m.InlineKeyboard {
		for _, b := range row {
			labels = append(labels, b.Text)
		}
	}
	return labels
}

// ToggleAskAndReedit toggles an option and updates only the delivered action card's keyboard.
// It returns the displayed labels and any error from editing the keyboard.
func ToggleAskAndReedit(bs *types.BotState, editMsg tele.Editable, snap stores.EntrySnapshot, qIdx, optIdx int) ([]string, error) {
	if qIdx < 0 || qIdx >= len(snap.Questions) || optIdx < 0 || optIdx >= len(snap.Questions[qIdx].OptionLabels) {
		return nil, errors.New("invalid question option")
	}
	questions, err := bs.PendingWait.ToggleQuestionOption(snap.UUID, qIdx, optIdx)
	if err != nil {
		return nil, err
	}
	newMarkup := helpers.RebuildAskMarkup(questions, snap.MsgText)
	_, editErr := helpers.RetryEdit(bs.Bot, editMsg, newMarkup)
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
func RegisterCallbackHandlers(bs *types.BotState) {
	bot := bs.Bot
	registerAGYHistory(bs)
	bot.Handle(&tele.InlineButton{Unique: "p"}, func(c tele.Context) error {
		pageNum, err := strconv.Atoi(c.Data())
		if err != nil {
			return c.Respond()
		}
		msg := c.Message()
		if msg == nil || msg.Chat == nil {
			return c.Respond(&tele.CallbackResponse{Text: "Page expired"})
		}
		entry, ok := bs.Pages.Get(msg.Chat.ID, msg.ID)
		if !ok {
			return c.Respond(&tele.CallbackResponse{Text: "Page expired"})
		}
		err = EditPage(bs, msg, entry, pageNum)
		switch {
		case errors.Is(err, ErrPageExpired), errors.Is(err, helpers.ErrPermissionPageExpired):
			return c.Respond(&tele.CallbackResponse{Text: "Page expired"})
		case err != nil && !errors.Is(err, ErrPageOutOfRange):
			logger.Debug(fmt.Sprintf("edit page error: %v", err))
		}
		return c.Respond()
	})

	// "ce" callback: collapse or expand a capture or forward.
	bot.Handle(&tele.Btn{Unique: "ce"}, func(c tele.Context) error {
		msg := c.Message()
		if msg == nil || msg.Chat == nil {
			return c.Respond(&tele.CallbackResponse{Text: "Expired"})
		}
		entry, ok := bs.Pages.Get(msg.Chat.ID, msg.ID)
		if !ok || entry.IsPermissionPage() || entry.Header == "" {
			return c.Respond(&tele.CallbackResponse{Text: "Expired"})
		}
		err := editPageQueued(bs, msg, entry, 0, c.Data() == "c")
		if errors.Is(err, ErrPageExpired) {
			return c.Respond(&tele.CallbackResponse{Text: "Expired"})
		}
		if err != nil {
			logger.Debug(fmt.Sprintf("ce edit error: %v", err))
		}
		return c.Respond()
	})

	// "del" callback: delete the transient message the button sits on
	bot.Handle(&tele.InlineButton{Unique: "del"}, func(c tele.Context) error {
		msgID := c.Message().ID
		if err := c.Delete(); err != nil {
			logger.Info(fmt.Sprintf("del callback: delete failed msg_id=%d err=%v", msgID, err))
			return c.Respond(&tele.CallbackResponse{Text: "⚠️ Can't delete (>48h)"})
		}
		logger.Info(fmt.Sprintf("del callback: deleted msg_id=%d", msgID))
		return c.Respond()
	})

	bot.Handle(&tele.InlineButton{Unique: "perm"}, func(c tele.Context) error {
		msg := c.Message()
		if msg == nil || msg.Chat == nil || msg.Chat.ID == 0 {
			return c.Respond(&tele.CallbackResponse{Text: "Expired"})
		}
		snap, ok := bs.PendingWait.FindByMessageSnapshot(msg.ID, msg.Chat.ID, msg.ThreadID)
		if !ok || snap.Resolved || snap.ToolName == "AskUserQuestion" {
			return c.Respond(&tele.CallbackResponse{Text: "Expired"})
		}
		decision := c.Data()
		if snap.Backend == "agy" {
			if c.Sender() == nil ||
				(!pairing.IsAllowed(strconv.FormatInt(c.Sender().ID, 10)) && !pairing.IsAllowed(strconv.FormatInt(msg.Chat.ID, 10))) {
				return c.Respond(&tele.CallbackResponse{Text: "Not paired"})
			}
			if err := hooks.DecideAGYPermission(bs, snap, decision); err != nil {
				if errors.Is(err, helpers.ErrAGYApprovalExpired) {
					return c.Respond(&tele.CallbackResponse{Text: "Expired"})
				}
				return c.Respond(&tele.CallbackResponse{Text: err.Error()})
			}
		} else if decision == "cancel" {
			if doCancelPerm(bs, snap) == "" {
				return c.Respond(&tele.CallbackResponse{Text: "Expired"})
			}
		} else if _, err := doDecidePerm(bs, snap, decision); err != nil {
			if err.Error() == "session disconnected" {
				return c.Respond(&tele.CallbackResponse{Text: "⚠️ Session disconnected"})
			}
			return c.Respond(&tele.CallbackResponse{Text: "Expired or invalid"})
		}
		if decision == "cancel" {
			return c.Respond(&tele.CallbackResponse{Text: "❌ Cancelled"})
		}
		if strings.HasPrefix(decision, "s") {
			decision = "Always Allow"
		}
		return c.Respond(&tele.CallbackResponse{Text: "✅ " + decision})
	})

	bot.Handle(&tele.InlineButton{Unique: "tool"}, func(c tele.Context) error {
		parts := strings.SplitN(c.Data(), "|", 2)
		if len(parts) < 2 {
			return c.Respond(&tele.CallbackResponse{Text: "Invalid data"})
		}
		toolName := parts[0]
		switch toolName {
		case "AskUserQuestion":
			msg := c.Message()
			if msg == nil || msg.Chat == nil {
				return c.Respond(&tele.CallbackResponse{Text: "Expired"})
			}
			snap, ok := bs.PendingWait.FindByMessageSnapshot(msg.ID, msg.Chat.ID, msg.ThreadID)
			if !ok || snap.ToolName != "AskUserQuestion" {
				return c.Respond(&tele.CallbackResponse{Text: "Expired"})
			}
			// Check session alive before processing tool response
			if snap.TmuxTarget != "" && !checkSessionAlive(bs, snap.TmuxTarget) {
				return c.Respond(&tele.CallbackResponse{Text: "⚠️ Session disconnected"})
			}
			if snap.Resolved {
				return c.Respond(&tele.CallbackResponse{Text: "Already answered"})
			}
			if parts[1] == "cancel" {
				helpers.DoCancelAsk(bot, bs.PendingWait, bs.PendingMsgStore, snap)
				return c.Respond(&tele.CallbackResponse{Text: "❌ Cancelled"})
			} else if parts[1] == "chat" {
				if err := helpers.DoChatAsk(bot, bs.PendingWait, bs.ReactionTracker, bs.PendingMsgStore, snap); err != nil {
					return c.Respond(&tele.CallbackResponse{Text: "❌ " + err.Error()})
				}
				return c.Respond(&tele.CallbackResponse{Text: "Chat mode"})
			} else if parts[1] == "submit" {
				// Get current questions from store for building answers
				questions, hasQ := bs.PendingWait.GetQuestions(snap.UUID)
				if !hasQ {
					return c.Respond(&tele.CallbackResponse{Text: "Expired"})
				}
				snap.Questions = questions
				if err := helpers.DoRespondAsk(bot, bs.PendingWait, bs.ReactionTracker, bs.PendingMsgStore, snap, helpers.BuildAnswers(questions), ""); err != nil {
					return c.Respond(&tele.CallbackResponse{Text: "❌ " + err.Error()})
				}
				return c.Respond(&tele.CallbackResponse{Text: "✅ Submitted"})
			} else {
				question, option, found := strings.Cut(parts[1], ":")
				qIdx, qErr := strconv.Atoi(question)
				optIdx, optErr := strconv.Atoi(option)
				if !found || qErr != nil || qIdx < 0 || qIdx >= len(snap.Questions) {
					return c.Respond(&tele.CallbackResponse{Text: "Invalid question"})
				}
				if optErr != nil || optIdx < 0 || optIdx >= len(snap.Questions[qIdx].OptionLabels) {
					return c.Respond(&tele.CallbackResponse{Text: "Invalid option"})
				}
				if snap.Questions[qIdx].MultiSelect {
					// Toggle option + rich-aware re-edit (Fix 15). Shared with /test/callback via
					// ToggleAskAndReedit so the ✅ checkmark path is E2E-tested.
					logger.Info(fmt.Sprintf("AskUserQuestion multiSelect toggle: msg_id=%d q=%d opt=%d label=%s", c.Message().ID, qIdx, optIdx, snap.Questions[qIdx].OptionLabels[optIdx]))
					// labels==nil only when the store toggle failed (entry expired); a transient re-edit error
					// is non-fatal (matches the pre-refactor behavior of ignoring the edit error).
					if labels, _ := ToggleAskAndReedit(bs, msg, snap, qIdx, optIdx); labels == nil {
						return c.Respond(&tele.CallbackResponse{Text: "Expired"})
					}
					return c.Respond(&tele.CallbackResponse{Text: "Toggled"})
				} else {
					// Select option — use store method for atomic update
					questions, err := bs.PendingWait.SelectQuestionOption(snap.UUID, qIdx, optIdx)
					if err != nil {
						return c.Respond(&tele.CallbackResponse{Text: "Expired"})
					}
					if len(questions) == 1 {
						snap.Questions = questions
						if err := helpers.DoRespondAsk(bot, bs.PendingWait, bs.ReactionTracker, bs.PendingMsgStore, snap, helpers.BuildAnswers(questions), ""); err != nil {
							return c.Respond(&tele.CallbackResponse{Text: "❌ " + err.Error()})
						}
						return c.Respond(&tele.CallbackResponse{Text: "✅ Selected"})
					}
					logger.Info(fmt.Sprintf("AskUserQuestion option selected: msg_id=%d q=%d opt=%d label=%s", c.Message().ID, qIdx, optIdx, snap.Questions[qIdx].OptionLabels[optIdx]))
					newMarkup := helpers.RebuildAskMarkup(questions, snap.MsgText)
					helpers.RetryEdit(bot, msg, newMarkup)
					return c.Respond(&tele.CallbackResponse{Text: "Selected"})
				}
			}
		}
		return c.Respond()
	})

	// namesPendingSession tracks session name inputs (msgID -> sessionID)
	var namesPendingSession sync.Map
	bot.Handle(&tele.InlineButton{Unique: "names"}, func(c tele.Context) error {
		sessionID := c.Data()
		info, ok := bs.SessionState.All()[sessionID]
		if !ok {
			return c.Respond(&tele.CallbackResponse{Text: "Session not found"})
		}
		helpers.RetryEdit(bot, c.Message(), fmt.Sprintf("Session: %s\nReply with the new name for this session.", notify.FormatPaneID(info.TmuxTarget)), tele.ModeHTML)
		namesPendingSession.Store(c.Message().ID, sessionID)
		return c.Respond(&tele.CallbackResponse{Text: "Reply with name"})
	})

	// "cwd" callback: update CWDSource setting
	bot.Handle(&tele.InlineButton{Unique: "cwd"}, func(c tele.Context) error {
		source := c.Data() // "tmux" or "payload"
		cfg, err := config.LoadAppConfig()
		if err != nil {
			return c.Respond(&tele.CallbackResponse{Text: "❌ Failed to load config"})
		}
		cfg.CWDSource = source
		if err := config.SaveAppConfig(cfg); err != nil {
			return c.Respond(&tele.CallbackResponse{Text: "❌ Failed to save"})
		}
		logger.Info(fmt.Sprintf("CWDSource updated to: %s", source))
		if IsSettingsMenu(bs, c.Message().ID) {
			sel := &tele.ReplyMarkup{}
			btnTmux := sel.Data("📟 tmux", "cwd", "tmux")
			btnPayload := sel.Data("📦 payload", "cwd", "payload")
			sel.Inline(sel.Row(btnTmux, btnPayload))
			appendBackButton(sel)
			helpers.RetryEdit(bot, c.Message(), fmt.Sprintf("🔧 CWD source: %s\n\n✅ Saved. Select source:", source), sel, tele.ModeHTML)
		} else {
			helpers.RetryEdit(bot, c.Message(), fmt.Sprintf("✅ CWD source set to: %s", source), tele.ModeHTML)
		}
		return c.Respond(&tele.CallbackResponse{Text: "✅ Saved: " + source})
	})

	// "usage_src" callback: update UsageSource setting and fetch usage
	bot.Handle(&tele.Btn{Unique: "usage_src"}, func(c tele.Context) error {
		source := c.Data()
		cfg, _ := config.LoadAppConfig()
		cfg.UsageSource = source
		config.SaveAppConfig(cfg)
		fetchKb := &tele.ReplyMarkup{}
		appendDeleteButton(fetchKb)
		helpers.RetryEdit(bot, c.Message(), fmt.Sprintf("📊 Usage source → <b>%s</b>\n⏳ Fetching...", source), fetchKb, tele.ModeHTML)
		if source == "api" {
			return handleUsageCommandAPI(bs, c, c.Message())
		}
		return handleUsageCommandTmux(bs, c, c.Message(), helpers.FetchUsageTmux)
	})

	bot.Handle(&tele.InlineButton{Unique: "resume"}, func(c tele.Context) error {
		sessionID := c.Data()
		targetPtr, err := helpers.ExtractTmuxTargetFromText(c.Message().Text)
		if err != nil || targetPtr == nil {
			return c.Respond(&tele.CallbackResponse{Text: "No tmux target found"})
		}
		if !checkSessionAlive(bs, injector.FormatTarget(*targetPtr)) {
			return c.Respond(&tele.CallbackResponse{Text: "⚠️ Session disconnected"})
		}
		if helpers.DetectBackend(injector.FormatTarget(*targetPtr)) == "agy" {
			c.Respond()
			if err := helpers.RestartAGY(bs.SessionState, *targetPtr, sessionID); err != nil {
				return c.Reply("❌ " + err.Error())
			}
			return c.Reply("✅ Antigravity conversation resumed.")
		}
		if err := helpers.QueuedInject(bs.SessionEvents, bs.SessionState, *targetPtr, "/resume "+sessionID); err != nil {
			logger.Error(fmt.Sprintf("resume inject failed: target=%s session=%s err=%v", injector.FormatTarget(*targetPtr), sessionID, err))
			return c.Respond(&tele.CallbackResponse{Text: "❌ Injection failed"})
		}
		logger.Info(fmt.Sprintf("Resume injected: target=%s session=%s", injector.FormatTarget(*targetPtr), sessionID))
		// Rebuild keyboard with ✅ on selected button
		markup := &tele.ReplyMarkup{}
		var rows []tele.Row
		for _, row := range c.Message().ReplyMarkup.InlineKeyboard {
			var btns []tele.Btn
			for _, btn := range row {
				label := btn.Text
				// Extract per-button session ID from callback data (\f<unique>|<sessionID>)
				btnSessionID := sessionID
				if idx := strings.Index(btn.Data, "|"); idx != -1 {
					btnSessionID = btn.Data[idx+1:]
				}
				if btnSessionID == sessionID && !strings.HasPrefix(label, "✅") {
					label = "✅ " + label
				}
				btns = append(btns, markup.Data(label, "resume", btnSessionID))
			}
			rows = append(rows, markup.Row(btns...))
		}
		markup.Inline(rows...)
		if _, err := helpers.RetryEdit(bot, c.Message(), c.Message().Text, markup, tele.ModeHTML); err != nil {
			logger.Debug(fmt.Sprintf("resume edit markup error: %v", err))
		}
		recordPending(bs, injector.FormatTarget(*targetPtr), c.Message().Chat.ID, c.Message().ID)
		return c.Respond(&tele.CallbackResponse{Text: "✅ Resuming"})
	})
	bot.Handle(&tele.InlineButton{Unique: "agy_perm"}, func(c tele.Context) error {
		return c.Respond(&tele.CallbackResponse{Text: "Expired"})
	})

	bot.Handle(&tele.InlineButton{Unique: "bind_select"}, func(c tele.Context) error {
		// Answer first: a forum bind makes a createForumTopic request before the edit.
		c.Respond()
		data := strings.TrimSpace(c.Data())
		num, err := strconv.Atoi(data)
		if err != nil {
			helpers.RetryEdit(bot, c.Message(), "❌ Invalid selection.", tele.ModeHTML)
			return nil
		}
		val, ok := bs.BindMenuItems.LoadAndDelete(c.Message().ID)
		if !ok {
			helpers.RetryEdit(bot, c.Message(), "❌ Menu expired. Send /bot_bind again.", tele.ModeHTML)
			return nil
		}
		ctx := val.(BindMenuContext)
		idx := num - 1
		if idx < 0 || idx >= len(ctx.Items) {
			helpers.RetryEdit(bot, c.Message(), "❌ Selection out of range.", tele.ModeHTML)
			return nil
		}
		item := ctx.Items[idx]
		topicID := ctx.TopicID
		head := "✅ Bound to this chat."
		if ctx.Forum {
			route, err := helpers.BindForumTopic(bot, item.Key, ctx.ChatID, ctx.Title)
			if err != nil {
				helpers.RetryEdit(bot, c.Message(), "❌ "+markdown.EscapeHTML(err.Error()), tele.ModeHTML)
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
				helpers.RetryEdit(bot, c.Message(), fmt.Sprintf("❌ Failed to save binding: %s", markdown.EscapeHTML(err.Error())), tele.ModeHTML)
				return nil
			}
			logger.Info(fmt.Sprintf("Route bound (menu): key=%s → chat=%d topic=%d", item.Key, ctx.ChatID, ctx.TopicID))
		}
		topicStr := ""
		if topicID != 0 {
			topicStr = fmt.Sprintf(", topic=%d", topicID)
		}
		if IsSettingsMenu(bs, c.Message().ID) {
			showSettingsRoutes(bot, bs, c.Message())
			return nil
		}
		helpers.RetryEdit(bot, c.Message(), fmt.Sprintf("%s\n🏷 %s → %d%s", head, markdown.EscapeHTML(item.Label), ctx.ChatID, topicStr), tele.ModeHTML)
		return nil
	})

	bot.Handle(&tele.InlineButton{Unique: "unbind_select"}, func(c tele.Context) error {
		data := strings.TrimSpace(c.Data())
		num, err := strconv.Atoi(data)
		if err != nil {
			helpers.RetryEdit(bot, c.Message(), "❌ Invalid selection.", tele.ModeHTML)
			return c.Respond()
		}
		val, ok := bs.UnbindMenuItems.LoadAndDelete(c.Message().ID)
		if !ok {
			helpers.RetryEdit(bot, c.Message(), "❌ Menu expired. Send /bot_unbind again.", tele.ModeHTML)
			return c.Respond()
		}
		keys := val.([]string)
		idx := num - 1
		if idx < 0 || idx >= len(keys) {
			helpers.RetryEdit(bot, c.Message(), "❌ Selection out of range.", tele.ModeHTML)
			return c.Respond()
		}
		name := keys[idx]
		if err := config.UpdateRoutes(func(routes *config.Routes) bool {
			delete(routes.NameRouteMap, name)
			return true
		}); err != nil {
			helpers.RetryEdit(bot, c.Message(), fmt.Sprintf("❌ Failed to save: %s", markdown.EscapeHTML(err.Error())), tele.ModeHTML)
			return c.Respond()
		}
		logger.Info(fmt.Sprintf("Route unbound (menu/name): name=%s", name))
		if IsSettingsMenu(bs, c.Message().ID) {
			showSettingsRoutes(bot, bs, c.Message())
			return c.Respond()
		}
		helpers.RetryEdit(bot, c.Message(), fmt.Sprintf("✅ Unbound agent name route: %s", markdown.EscapeHTML(name)), tele.ModeHTML)
		return c.Respond()
	})

	btnVerbose := tele.InlineButton{Unique: "verbose"}
	bot.Handle(&btnVerbose, func(c tele.Context) error {
		cfg, err := config.LoadAppConfig()
		if err != nil {
			return c.Respond(&tele.CallbackResponse{Text: "❌ Failed to load config"})
		}
		action := c.Data()
		if action == "toggle" {
			enabled := cfg.ToolNotifyEnabled == nil || *cfg.ToolNotifyEnabled
			newEnabled := !enabled
			cfg.ToolNotifyEnabled = &newEnabled
		} else {
			enabled := action == "on"
			cfg.ToolNotifyEnabled = &enabled
		}
		if err := config.SaveAppConfig(cfg); err != nil {
			return c.Respond(&tele.CallbackResponse{Text: "❌ Failed to save config"})
		}
		resultEnabled := cfg.ToolNotifyEnabled != nil && *cfg.ToolNotifyEnabled
		var statusText string
		if resultEnabled {
			statusText = "✅ ON"
		} else {
			statusText = "❌ OFF"
		}
		if IsSettingsMenu(bs, c.Message().ID) {
			showSettingsToolNotify(bot, bs, c.Message())
			return c.Respond(&tele.CallbackResponse{Text: "Saved: " + statusText})
		}
		menu := &tele.ReplyMarkup{}
		btnOn := menu.Data("✅ ON", "verbose", "on")
		btnOff := menu.Data("❌ OFF", "verbose", "off")
		menu.Inline(menu.Row(btnOn, btnOff))
		c.Edit(fmt.Sprintf("🔧 Tool Notifications: %s\n\nSelect to toggle:", statusText), menu)
		return c.Respond(&tele.CallbackResponse{Text: "Saved: " + statusText})
	})

	btnToolCompact := tele.InlineButton{Unique: "tool_compact"}
	bot.Handle(&btnToolCompact, func(c tele.Context) error {
		cfg, err := config.LoadAppConfig()
		if err != nil {
			return c.Respond(&tele.CallbackResponse{Text: "❌ Failed to load config"})
		}
		cfg.ToolNotifyCompact = !cfg.ToolNotifyCompact
		if err := config.SaveAppConfig(cfg); err != nil {
			return c.Respond(&tele.CallbackResponse{Text: "❌ Failed to save config"})
		}
		statusText := "OFF"
		if cfg.ToolNotifyCompact {
			statusText = "ON"
		}
		if IsSettingsMenu(bs, c.Message().ID) {
			showSettingsToolNotify(bot, bs, c.Message())
			return c.Respond(&tele.CallbackResponse{Text: "Compact: " + statusText})
		}
		return c.Respond(&tele.CallbackResponse{Text: "Compact: " + statusText})
	})

	btnToolsToggle := tele.InlineButton{Unique: "tools_toggle"}
	bot.Handle(&btnToolsToggle, func(c tele.Context) error {
		toolName := c.Data()
		cfg, err := config.LoadAppConfig()
		if err != nil {
			return c.Respond(&tele.CallbackResponse{Text: "❌ Failed to load config"})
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
			return c.Respond(&tele.CallbackResponse{Text: "❌ Failed to save"})
		}
		menu := buildToolsMenu(cfg.ToolNotifyList)
		if IsSettingsMenu(bs, c.Message().ID) {
			appendBackButton(menu)
		}
		c.Edit("🔧 Select tools for notifications:\n(Click to toggle)", menu)
		var action string
		if found {
			action = "OFF"
		} else {
			action = "ON"
		}
		return c.Respond(&tele.CallbackResponse{Text: toolName + ": " + action})
	})

	bot.Handle(&tele.InlineButton{Unique: "tools_toggle_all"}, func(c tele.Context) error {
		cfg, err := config.LoadAppConfig()
		if err != nil {
			return c.Respond(&tele.CallbackResponse{Text: "❌ Failed to load config"})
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
			return c.Respond(&tele.CallbackResponse{Text: "❌ Failed to save"})
		}
		menu := buildToolsMenu(cfg.ToolNotifyList)
		if IsSettingsMenu(bs, c.Message().ID) {
			appendBackButton(menu)
		}
		c.Edit("🔧 Select tools for notifications:\n(Click to toggle)", menu)
		action := "All ON"
		if len(cfg.ToolNotifyList) == 0 {
			action = "All OFF"
		}
		return c.Respond(&tele.CallbackResponse{Text: action})
	})

	bot.Handle(&tele.Btn{Unique: "tools_route_toggle"}, func(c tele.Context) error {
		key := c.Callback().Data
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
			return c.Respond(&tele.CallbackResponse{Text: "❌ Failed to save"})
		}
		if !found {
			return c.Respond(&tele.CallbackResponse{Text: "❌ Route not found"})
		}
		status := "ON"
		if route.ToolNotifyOff {
			status = "OFF"
		}
		if IsSettingsMenu(bs, c.Message().ID) {
			showSettingsToolNotify(bot, bs, c.Message())
			return c.Respond(&tele.CallbackResponse{Text: "Tool notify: " + status})
		}
		label := "✅ Tool Notify: ON"
		if route.ToolNotifyOff {
			label = "⬜ Tool Notify: OFF"
		}
		menu := &tele.ReplyMarkup{}
		btn := menu.Data(label, "tools_route_toggle", key)
		menu.Inline(menu.Row(btn))
		c.Bot().Edit(c.Message(), "🔧 Tool notification for this group:", menu)
		return c.Respond(&tele.CallbackResponse{Text: "Tool notify: " + status})
	})

	bot.Handle(&tele.InlineButton{Unique: "merge_submit"}, func(c tele.Context) error {
		chatID := c.Message().Chat.ID
		key := stores.MergeKey(chatID)
		buf, ok := bs.MergeBuffers.Finish(key)
		itemCount := 0
		if buf != nil {
			itemCount = len(buf.Items)
		}
		logger.Info(fmt.Sprintf("Merge submit: key=%s found=%v items=%d", key, ok, itemCount))
		if !ok {
			// Buffer expired — parse items from existing message text
			items := ParseMergeItems(c.Message().Text)
			c.Respond(&tele.CallbackResponse{Text: "⚠️ Buffer expired"})
			return c.Edit(BuildMergeNotifyText("⚠️ Buffer expired", items), tele.ModeHTML)
		}
		if len(buf.Items) == 0 {
			c.Respond(&tele.CallbackResponse{Text: "⚠️ No messages collected"})
			return c.Edit(BuildMergeNotifyText("⚠️ No messages collected", nil), tele.ModeHTML)
		}
		merged := strings.Join(buf.Items, "\n")
		if err := safeInjectText(bs, buf.TmuxTarget, merged); err != nil {
			c.Respond(&tele.CallbackResponse{Text: "❌ Injection failed"})
			return c.Edit(BuildMergeNotifyText(fmt.Sprintf("❌ Injection failed: %v", err), buf.Items), tele.ModeHTML)
		}
		logger.Info(fmt.Sprintf("Merge submitted: target=%s items=%d text=%s", buf.TmuxTarget, len(buf.Items), merged))
		recordPending(bs, buf.TmuxTarget, chatID, c.Message().ID)
		c.Respond(&tele.CallbackResponse{Text: fmt.Sprintf("✅ Submitted %d messages", len(buf.Items))})
		return c.Edit(BuildMergeNotifyText(fmt.Sprintf("✅ Submitted (%d messages)", len(buf.Items)), buf.Items), tele.ModeHTML)
	})

	bot.Handle(&tele.InlineButton{Unique: "merge_cancel"}, func(c tele.Context) error {
		chatID := c.Message().Chat.ID
		key := stores.MergeKey(chatID)
		logger.Info(fmt.Sprintf("Merge cancel: key=%s", key))
		buf, ok := bs.MergeBuffers.Finish(key)
		var items []string
		if ok && buf != nil {
			items = buf.Items
		} else {
			items = ParseMergeItems(c.Message().Text)
		}
		c.Respond(&tele.CallbackResponse{Text: "Cancelled"})
		return c.Edit(BuildMergeNotifyText("❌ Cancelled", items), tele.ModeHTML)
	})

	bot.Handle(&tele.InlineButton{Unique: "bot_new"}, func(c tele.Context) error {
		data := c.Data()
		msgID := c.Message().ID
		val, ok := bs.LaunchPending.Load(msgID)
		if !ok {
			return c.Respond(&tele.CallbackResponse{Text: "❌ Expired"})
		}
		state := val.(*LaunchState)
		cfg, err := config.LoadAppConfig()
		if err != nil {
			return c.Respond(&tele.CallbackResponse{Text: "❌ Failed to load config"})
		}
		switch {
		case data == "session_agy":
			if state.Step == "session" && state.Command == "" {
				state.Command = "agy"
				if err := writeLaunchState(state); err != nil {
					return c.Respond(&tele.CallbackResponse{Text: "❌ Failed to save session choice"})
				}
				text, menu := launchNameView(state, cfg.DefaultSessionName)
				c.Respond()
				_, err := helpers.RetryEdit(bot, c.Message(), text, menu, tele.ModeHTML)
				return err
			}
		case data == "session_default":
			state.SessionName = cfg.DefaultSessionName
			c.Bot().Edit(c.Message(), fmt.Sprintf("📦 Session name\n✅ %s", state.SessionName))
			bs.LaunchPending.Delete(msgID)
			if state.WorkDir == "" {
				AskWorkDir(bs, c.Bot(), state.ChatID, state)
			} else {
				go ExecuteLaunch(bs, c.Bot(), state.ChatID, state)
			}
		case data == "dir_select":
			state.WorkDir = state.BrowsePath
			c.Bot().Edit(c.Message(), fmt.Sprintf("📂 Working directory\n✅ %s", state.WorkDir))
			bs.LaunchPending.Delete(msgID)
			go ExecuteLaunch(bs, c.Bot(), state.ChatID, state)
		case data == "cd_up":
			parent := filepath.Dir(state.BrowsePath)
			if parent != state.BrowsePath {
				state.BrowsePath = parent
				state.DirPage = 0
			}
			RefreshDirBrowser(c.Bot(), c.Message(), state)
		case strings.HasPrefix(data, "cd:"):
			idx, err := strconv.Atoi(strings.TrimPrefix(data, "cd:"))
			if err == nil {
				dirs, _ := ListSubDirs(state.BrowsePath, state.ShowHidden)
				if idx >= 0 && idx < len(dirs) {
					state.BrowsePath = filepath.Join(state.BrowsePath, dirs[idx])
					state.DirPage = 0
				}
			}
			RefreshDirBrowser(c.Bot(), c.Message(), state)
		case data == "toggle_hidden":
			state.ShowHidden = !state.ShowHidden
			state.DirPage = 0
			RefreshDirBrowser(c.Bot(), c.Message(), state)
		case data == "page_prev":
			if state.DirPage > 0 {
				state.DirPage--
			}
			RefreshDirBrowser(c.Bot(), c.Message(), state)
		case data == "page_next":
			state.DirPage++
			RefreshDirBrowser(c.Bot(), c.Message(), state)
		case data == "page_noop":
			// no-op
		case data == "cancel":
			c.Bot().Edit(c.Message(), "❌ Launch cancelled.")
			bs.LaunchPending.Delete(msgID)
			DeleteLaunchState(state.UUID)
			logger.Info(fmt.Sprintf("bot_new: cancel pressed msg_id=%d uuid=%s", msgID, state.UUID))
		}
		return c.Respond()
	})

	bot.Handle(&tele.InlineButton{Unique: "voice"}, func(c tele.Context) error {
		data := c.Data()
		cfg, err := config.LoadAppConfig()
		if err != nil {
			return c.Respond(&tele.CallbackResponse{Text: "❌ Failed to load config"})
		}
		if strings.HasPrefix(data, "engine:") {
			engine := strings.TrimPrefix(data, "engine:")
			if engine == "sensevoice" {
				helpers.RetryEdit(bot, c.Message(), "⏳ Checking sensevoice dependencies...", tele.ModeHTML)
				sherpaPath, err := helpers.EnsureSherpaOnnx()
				if err != nil {
					helpers.RetryEdit(bot, c.Message(), fmt.Sprintf("❌ sherpa-onnx: %s", markdown.EscapeHTML(err.Error())), tele.ModeHTML)
					return c.Respond()
				}
				cfg.SherpaOnnxPath = sherpaPath
				modelPath, err := helpers.EnsureSenseVoiceModel()
				if err != nil {
					helpers.RetryEdit(bot, c.Message(), fmt.Sprintf("❌ SenseVoice model: %s", markdown.EscapeHTML(err.Error())), tele.ModeHTML)
					return c.Respond()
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
					helpers.RetryEdit(bot, c.Message(), "❌ whisper.cpp not found. Install: `yay -S whisper.cpp-cuda`", tele.ModeHTML)
					return c.Respond()
				}
				cfg.WhisperPath = whisperPath
				helpers.RetryEdit(bot, c.Message(), "⏳ Checking whisper model...", tele.ModeHTML)
				modelPath, err := helpers.EnsureWhisperModel()
				if err != nil {
					helpers.RetryEdit(bot, c.Message(), fmt.Sprintf("❌ Whisper model: %s", markdown.EscapeHTML(err.Error())), tele.ModeHTML)
					return c.Respond()
				}
				cfg.ModelPath = modelPath
			}
			if engine == "api" {
				if cfg.VoiceAPIBaseURL == "" {
					return c.Respond(&tele.CallbackResponse{Text: "❌ Run `tg-cli voice` to configure the API engine first"})
				}
			}
			cfg.VoiceEngine = engine
			if err := config.SaveAppConfig(cfg); err != nil {
				return c.Respond(&tele.CallbackResponse{Text: "❌ Failed to save"})
			}
			text := buildVoiceText(cfg)
			menu := buildVoiceMenu(engine, cfg.VoiceAPIBaseURL != "")
			if IsSettingsMenu(bs, c.Message().ID) {
				appendBackButton(menu)
			}
			c.Edit(text, menu)
			logger.Info(fmt.Sprintf("Voice engine changed to: %s", engine))
			return c.Respond(&tele.CallbackResponse{Text: "✅ Engine: " + engine})
		}
		if strings.HasPrefix(data, "lang:") {
			lang := strings.TrimPrefix(data, "lang:")
			if lang == "auto" {
				cfg.Language = ""
			} else {
				cfg.Language = lang
			}
			if err := config.SaveAppConfig(cfg); err != nil {
				return c.Respond(&tele.CallbackResponse{Text: "❌ Failed to save"})
			}
			engine := cfg.VoiceEngine
			if engine == "" {
				engine = "whisper"
			}
			text := buildVoiceText(cfg)
			menu := buildVoiceMenu(engine, cfg.VoiceAPIBaseURL != "")
			if IsSettingsMenu(bs, c.Message().ID) {
				appendBackButton(menu)
			}
			c.Edit(text, menu)
			logger.Info(fmt.Sprintf("Voice language changed to: %s", lang))
			return c.Respond(&tele.CallbackResponse{Text: "✅ Language: " + lang})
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
				return c.Respond(&tele.CallbackResponse{Text: "❌ Unknown model"})
			}
			helpers.RetryEdit(bot, c.Message(), fmt.Sprintf("⏳ Checking whisper model %s...", markdown.EscapeHTML(selected.Name)), tele.ModeHTML)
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
					helpers.RetryEdit(bot, c.Message(), fmt.Sprintf("❌ Failed to create dir: %s", markdown.EscapeHTML(err.Error())), tele.ModeHTML)
					return c.Respond()
				}
				if err := helpers.DownloadFile(modelPath, modelURL); err != nil {
					helpers.RetryEdit(bot, c.Message(), fmt.Sprintf("❌ Download failed: %s", markdown.EscapeHTML(err.Error())), tele.ModeHTML)
					return c.Respond()
				}
			}
			cfg.ModelPath = modelPath
			if err := config.SaveAppConfig(cfg); err != nil {
				return c.Respond(&tele.CallbackResponse{Text: "❌ Failed to save"})
			}
			engine := cfg.VoiceEngine
			if engine == "" {
				engine = "whisper"
			}
			text := buildVoiceText(cfg)
			menu := buildVoiceMenu(engine, cfg.VoiceAPIBaseURL != "")
			if IsSettingsMenu(bs, c.Message().ID) {
				appendBackButton(menu)
			}
			c.Edit(text, menu)
			logger.Info(fmt.Sprintf("Whisper model changed to: %s path=%s", selected.Name, modelPath))
			return c.Respond(&tele.CallbackResponse{Text: "✅ Model: " + selected.Name})
		}
		return c.Respond()
	})

	bot.Handle(&tele.Btn{Unique: "cron_delete"}, func(c tele.Context) error {
		jobID := c.Data()
		if bs.CronJobs.Remove(jobID) {
			c.Respond(&tele.CallbackResponse{Text: "✅ Job deleted"})
			logger.Info(fmt.Sprintf("Cron job deleted via TG: id=%s", jobID[:8]))
			jobs := bs.CronJobs.All()
			if len(jobs) == 0 {
				if IsSettingsMenu(bs, c.Message().ID) {
					menu := &tele.ReplyMarkup{}
					appendBackButton(menu)
					return c.Edit("⏰ <b>Cron Jobs</b>\n\nNo cron jobs configured.", menu, tele.ModeHTML)
				}
				return c.Edit("📋 No cron jobs configured.")
			}
			var text strings.Builder
			text.WriteString("📋 <b>Cron Jobs</b>\n\n")
			markup := &tele.ReplyMarkup{}
			var rows []tele.Row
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
				rows = append(rows, markup.Row(markup.Data(btnLabel, "cron_delete", j.ID)))
			}
			fullText := text.String()
			chunks := helpers.SplitBody(fullText, 3900)
			if len(chunks) <= 1 {
				markup.Inline(rows...)
				if IsSettingsMenu(bs, c.Message().ID) {
					appendBackButton(markup)
				}
				return c.Edit(fullText, markup, tele.ModeHTML)
			}
			kb := helpers.BuildPageKeyboardWithExtra(1, len(chunks), rows)
			if IsSettingsMenu(bs, c.Message().ID) {
				appendBackButton(kb)
			}
			sent, err := helpers.RetrySend(bot, c.Chat(), chunks[0]+fmt.Sprintf("\n\n📄 1/%d", len(chunks)), inTopic(topicOf(c.Message()), kb, tele.ModeHTML)...)
			if err != nil {
				return err
			}
			bs.Pages.Store(helpers.MessageChatID(sent, c.Chat()), sent.ID, "", &stores.PageEntry{Chunks: chunks, PermRows: rows})
			return nil
		}
		c.Respond(&tele.CallbackResponse{Text: "❌ Job not found"})
		return nil
	})

	bot.Handle(&tele.InlineButton{Unique: "mailbox_bind"}, func(c tele.Context) error {
		chatID := c.Message().Chat.ID
		if err := config.UpdateRoutes(func(routes *config.Routes) bool {
			routes.MailboxChatID = chatID
			return true
		}); err != nil {
			return c.Respond(&tele.CallbackResponse{Text: "❌ Failed to save"})
		}
		logger.Info(fmt.Sprintf("Mailbox group bound: chat=%d", chatID))
		if IsSettingsMenu(bs, c.Message().ID) {
			menu := &tele.ReplyMarkup{}
			menu.Inline(menu.Row(menu.Data("✅ Bound (click to unbind)", "mailbox_unbind")))
			appendBackButton(menu)
			c.Bot().Edit(c.Message(), fmt.Sprintf("📬 <b>Mailbox Group</b>\nStatus: ✅ Bound as mailbox group\nChat ID: %d", chatID), menu, tele.ModeHTML)
			return c.Respond(&tele.CallbackResponse{Text: "✅ Bound"})
		}
		c.Respond(&tele.CallbackResponse{Text: "✅ Bound"})
		menu := &tele.ReplyMarkup{}
		menu.Inline(menu.Row(menu.Data("✅ Bound (click to unbind)", "mailbox_unbind")))
		return c.Edit(fmt.Sprintf("📬 Mailbox Group\nStatus: ✅ Bound as mailbox group\nChat ID: %d", chatID), menu)
	})

	bot.Handle(&tele.InlineButton{Unique: "mailbox_unbind"}, func(c tele.Context) error {
		if err := config.UpdateRoutes(func(routes *config.Routes) bool {
			routes.MailboxChatID = 0
			return true
		}); err != nil {
			return c.Respond(&tele.CallbackResponse{Text: "❌ Failed to save"})
		}
		logger.Info("Mailbox group unbound")
		if IsSettingsMenu(bs, c.Message().ID) {
			chatID := c.Message().Chat.ID
			menu := &tele.ReplyMarkup{}
			menu.Inline(menu.Row(menu.Data("📬 Bind as mailbox group", "mailbox_bind")))
			appendBackButton(menu)
			c.Bot().Edit(c.Message(), fmt.Sprintf("📬 <b>Mailbox Group</b>\nStatus: Not bound\nChat ID: %d", chatID), menu, tele.ModeHTML)
			return c.Respond(&tele.CallbackResponse{Text: "Unbound"})
		}
		c.Respond(&tele.CallbackResponse{Text: "Unbound"})
		chatID := c.Message().Chat.ID
		menu := &tele.ReplyMarkup{}
		menu.Inline(menu.Row(menu.Data("📬 Bind as mailbox group", "mailbox_bind")))
		return c.Edit(fmt.Sprintf("📬 Mailbox Group\nStatus: Not bound\nChat ID: %d", chatID), menu)
	})

	bot.Handle(&tele.InlineButton{Unique: "settings"}, func(c tele.Context) error {
		// Answer first: a submenu render can take seconds and Telegram's callback timeout would leave the click without a reaction.
		c.Respond()
		RenderSettingsSubmenu(bs, c.Message(), c.Data())
		return nil
	})

	bot.Handle(&tele.InlineButton{Unique: "settings_perm"}, func(c tele.Context) error {
		action := c.Data()
		val, ok := bs.SettingsMenuMsgs.Load(c.Message().ID)
		if !ok {
			return c.Respond(&tele.CallbackResponse{Text: "❌ Session expired"})
		}
		tmuxStr, _ := val.(string)
		target, err := injector.ParseTarget(tmuxStr)
		if err != nil {
			return c.Respond(&tele.CallbackResponse{Text: "❌ Invalid target"})
		}
		if action == "status" {
			mode, _, err := helpers.DetectPermMode(target)
			if err != nil {
				return c.Respond(&tele.CallbackResponse{Text: fmt.Sprintf("❌ %v", err)})
			}
			return c.Respond(&tele.CallbackResponse{Text: fmt.Sprintf("Current: %s", mode)})
		}
		finalMode, err := helpers.SwitchPermMode(target, action)
		if err != nil {
			return c.Respond(&tele.CallbackResponse{Text: fmt.Sprintf("❌ %v", err)})
		}
		menu := buildPermSubMenu(finalMode, helpers.DetectBackend(tmuxStr) == "agy")
		bs.SettingsMenuMsgs.Store(c.Message().ID, tmuxStr)
		appendBackButton(menu)
		helpers.RetryEdit(bot, c.Message(), fmt.Sprintf("🔒 <b>Permission Mode</b>\n📟 %s\nCurrent: %s", notify.FormatPaneID(tmuxStr), finalMode), menu, tele.ModeHTML)
		return c.Respond(&tele.CallbackResponse{Text: "✅ " + finalMode})
	})

	bot.Handle(&tele.InlineButton{Unique: "settings_displayname"}, func(c tele.Context) error {
		if c.Data() == "set" {
			helpers.RetryEdit(bot, c.Message(), "👤 <b>Display Name</b>\n\nReply to this message with your desired display name:", tele.ModeHTML)
			bs.SettingsMenuMsgs.Store(c.Message().ID, "displayname")
			return c.Respond(&tele.CallbackResponse{Text: "Reply with name"})
		}
		return c.Respond()
	})

	bot.Handle(&tele.InlineButton{Unique: "settings_bind"}, func(c tele.Context) error {
		sessions := bs.SessionState.All()
		if len(sessions) == 0 {
			return c.Respond(&tele.CallbackResponse{Text: "No active sessions"})
		}
		// Answer first: a supergroup needs a getChat request before the edit.
		c.Respond()
		chat := c.Message().Chat
		topicID := c.Message().ThreadID
		forum := false
		if chat.Type == tele.ChatSuperGroup {
			chatInfo, err := helpers.FetchChatInfo(bot, chat.ID)
			if err != nil {
				helpers.RetryEdit(bot, c.Message(), "❌ "+markdown.EscapeHTML(err.Error()), tele.ModeHTML)
				return nil
			}
			forum = chatInfo.IsForum
		}
		sel := &tele.ReplyMarkup{}
		var rows []tele.Row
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
			rows = append(rows, sel.Row(sel.Data(fmt.Sprintf("🔗 %d: %s%s", idx, label, cwdStr), "bind_select", fmt.Sprintf("%d", idx))))
			idx++
		}
		if len(items) == 0 {
			helpers.RetryEdit(bot, c.Message(), "❌ No named sessions to bind. Name a session first with /bot_name.", tele.ModeHTML)
			return nil
		}
		sel.Inline(rows...)
		appendBackButton(sel)
		bs.BindMenuItems.Store(c.Message().ID, BindMenuContext{Items: items, ChatID: chat.ID, TopicID: topicID, Forum: forum, Title: chat.Title})
		helpers.RetryEdit(bot, c.Message(), "Select a session to bind to this group:", sel, tele.ModeHTML)
		return nil
	})

	// "vretry" callback: a per-engine retry button on the voice status message in its failed state.
	// Payload is "<engine>|<replyToID>|<threadID>", captured at failure time so the original routing is
	// restored. The handler edits that same status message in place through the retry.
	bot.Handle(&tele.InlineButton{Unique: "vretry"}, func(c tele.Context) error {
		// A6: clear the client spinner BEFORE the (possibly minutes-long) transcription behind the
		// handler-level FIFO queue (audio_status.go).
		c.Respond()
		parts := strings.SplitN(c.Data(), "|", 3)
		if len(parts) != 3 {
			_, err := helpers.RetryEdit(bot, c.Message(), "❌ Invalid retry data.", tele.ModeHTML)
			return err
		}
		engine := parts[0]
		replyToID, _ := strconv.Atoi(parts[1])
		threadID, _ := strconv.Atoi(parts[2])
		// V is the ORIGINAL audio message (with media, no nested ReplyTo — Telegram strips it).
		V := c.Callback().Message.ReplyTo
		if V == nil || (V.Voice == nil && V.Audio == nil && V.Document == nil) {
			_, err := helpers.RetryEdit(bot, c.Message(), "❌ Original audio unavailable, please resend.", tele.ModeHTML)
			return err
		}
		var fileID, ext string
		switch {
		case V.Voice != nil:
			fileID, ext = V.Voice.FileID, "ogg"
		case V.Audio != nil:
			fileID, ext = V.Audio.FileID, audioExt(V.Audio.FileName, V.Audio.MIME)
		case V.Document != nil:
			fileID, ext = V.Document.FileID, audioExt(V.Document.FileName, V.Document.MIME)
		}
		// Observability marker distinguishing this REAL vretry retry path (forced engine) from the
		// /test/callback synthetic echo, which never reaches this handler.
		logger.Info(fmt.Sprintf("vretry: retrying with forced engine=%s", engine))
		// A9: copy the struct (keeps V.ID, Chat, Sender, media) — do NOT build a fresh tele.Message, a
		// zero ID would drop reply_to on a further failure and misrecord pending.
		m := *V
		if replyToID <= 0 {
			m.ReplyTo = nil
		} else {
			m.ReplyTo = &tele.Message{ID: replyToID, Chat: m.Chat}
		}
		m.ThreadID = threadID
		synth := bot.NewContext(tele.Update{Message: &m})
		cfg, _ := config.LoadAppConfig()
		return handleAudioTranscription(bs, synth, bot, fileID, ext, cfg.VoicePrefix, engine, c.Message())
	})

	bot.Handle(&tele.Btn{Unique: "upgrade"}, func(c tele.Context) error {
		tmuxTarget := c.Data()
		logger.Info(fmt.Sprintf("Upgrade callback: target=%s", tmuxTarget))
		if helpers.IsSessionRunning(bs.HookRunning, tmuxTarget) {
			return c.Respond(&tele.CallbackResponse{Text: "⚠️ Session is busy. Wait for idle before upgrading."})
		}
		helpers.RetryEdit(bot, c.Message(), fmt.Sprintf("🔄 Upgrading CC...\n📟 %s", notify.FormatPaneID(tmuxTarget)), tele.ModeHTML)
		go func() {
			if err := doUpgradeSession(bs, tmuxTarget); err != nil {
				logger.Error(fmt.Sprintf("doUpgradeSession failed: %v", err))
				helpers.RetryEdit(bot, c.Message(), fmt.Sprintf("❌ Upgrade failed: %s\n📟 %s", err.Error(), notify.FormatPaneID(tmuxTarget)), tele.ModeHTML)
				return
			}
			helpers.RetryEdit(bot, c.Message(), fmt.Sprintf("✅ CC restarted\n📟 %s", notify.FormatPaneID(tmuxTarget)), tele.ModeHTML)
		}()
		return c.Respond()
	})
	registerRewindCallbacks(bs)
	registerMediaCallbacks(bs)
	registerBusyInterruptCallback(bs)
}
