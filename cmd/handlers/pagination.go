package handlers

import (
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"

	"github.com/Seraphli/tg-cli/cmd/helpers"
	"github.com/Seraphli/tg-cli/cmd/stores"
	"github.com/Seraphli/tg-cli/cmd/types"
	"github.com/Seraphli/tg-cli/internal/logger"
	"github.com/Seraphli/tg-cli/internal/notify"
	"github.com/Seraphli/tg-cli/internal/telegram"
	"github.com/gotd/td/tg"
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
		ContextUsedPct: -1, Page: page, TotalPages: total, Runtime: entry.Runtime,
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

func registerPageCallbacks(bs *types.BotState, h handlerTable) {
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
}
