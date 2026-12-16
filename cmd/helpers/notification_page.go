package helpers

import (
	"errors"
	"sort"
	"strings"
	"unicode/utf8"

	"github.com/Seraphli/tg-cli/cmd/stores"
	"github.com/Seraphli/tg-cli/internal/notify"
	"github.com/Seraphli/tg-cli/internal/telegram"
	"github.com/gotd/td/tg"
)

var stripToolDetails = strings.NewReplacer("<details>", "", "</details>", "", "<summary>", "", "</summary>", "")

func notificationSourceMode(event string) PageSourceMode {
	if event == "ToolUse" || event == "CompactTool" {
		return PageHTML
	}
	return PageMarkdown
}

// NotificationPageData restores the header selected at the last successful delivery.
func NotificationPageData(entry *stores.PageEntry) notify.NotificationData {
	return notify.NotificationData{
		Event: entry.Event, Project: entry.Project, CWD: entry.CWD, TmuxTarget: entry.TmuxTarget,
		ToolName: entry.ToolName, CLICommand: entry.CLICommand, AgentName: entry.AgentName, Backend: entry.Backend,
		ContextUsedPct: entry.ContextUsedPct, ContextUsedTokens: entry.ContextUsedTokens,
		ContextWindowSize: entry.ContextWindowSize,
	}
}

func notificationPageText(data notify.NotificationData, body string, number, total int) string {
	data.Body, data.Page, data.TotalPages = body, 0, 0
	if total > 1 {
		data.Page, data.TotalPages = number, total
	}
	return notify.BuildNotificationText(data)
}

// FitsRichNotification checks whether a complete notification can stay on one
// page, omitting optional metadata if the header itself exhausts the budget.
func FitsRichNotification(data *notify.NotificationData, richMax int) bool {
	fits := func() bool {
		return CheckRichPageHTML(notificationPageText(*data, data.Body, 1, 1), richMax) == nil
	}
	if fits() {
		return true
	}
	// Leave room for the page numbers, the body seam, and the first text atom.
	upper := utf8.RuneCountInString(data.Body) + 1
	if CheckRichPageHTML(notificationPageText(*data, "x", upper, upper), richMax) == nil {
		return false
	}
	data.ClearOptionalMetadata()
	return fits()
}

// BuildNotificationPages preserves the raw source and sizes the complete wrapped pages.
func BuildNotificationPages(data notify.NotificationData, format PageFormat, richMax int) (*stores.PageEntry, error) {
	raw := data.Body
	mode := notificationSourceMode(data.Event)
	// Try the original metadata first. CompactTool's one-page check uses the same wrapper.
	build := func() ([]SourcePage, error) {
		return BuildSourcePages(raw, mode, format, richMax, func(page SourcePage, number, total int) string {
			body := page.HTML
			if format == PageLegacy && mode == PageHTML {
				body = stripToolDetails.Replace(body)
			}
			return notificationPageText(data, body, number, total)
		})
	}
	pages, err := build()
	if err != nil {
		data.ClearOptionalMetadata()
		pages, err = build()
		if err != nil {
			return nil, err
		}
	}
	chunks, ends := make([]string, len(pages)), make([]int, len(pages))
	for i, page := range pages {
		header := notificationPageText(data, "", i+1, len(pages))
		chunks[i] = strings.TrimPrefix(strings.TrimPrefix(page.HTML, header), "\n\n")
		ends[i] = page.End
	}
	entry := stores.NewNotificationPageEntry(data, chunks, format == PageRich)
	entry.RawMode = false
	entry.CurrentPage = 1
	entry.Source = &stores.PageSource{Raw: raw, Ends: ends}
	return entry, nil
}

// KeepNotificationPagePosition selects the page containing the previously viewed range's start.
func KeepNotificationPagePosition(next, previous *stores.PageEntry) {
	if previous == nil || previous.Source == nil || previous.CurrentPage <= 1 {
		return
	}
	start := previous.Source.Ends[previous.CurrentPage-2]
	next.CurrentPage = sort.Search(len(next.Source.Ends), func(i int) bool {
		return next.Source.Ends[i] > start
	}) + 1
	next.CurrentPage = min(next.CurrentPage, len(next.Chunks))
}

// NotificationPageView renders the selection using the same source range in either format.
func NotificationPageView(entry *stores.PageEntry, format PageFormat) (string, *tg.ReplyInlineMarkup, error) {
	page, total := entry.CurrentPage, len(entry.Chunks)
	body := entry.Chunks[page-1]
	if format == PageLegacy {
		start := 0
		if page > 1 {
			start = entry.Source.Ends[page-2]
		}
		mode := notificationSourceMode(entry.Event)
		var err error
		body, err = RenderSourceRange(entry.Source.Raw, mode, format, start, entry.Source.Ends[page-1])
		if err != nil {
			return "", nil, err
		}
		if mode == PageHTML {
			body = stripToolDetails.Replace(body)
		}
	}
	var markup *tg.ReplyInlineMarkup
	if total > 1 {
		markup = BuildPageKeyboard(page, total)
	}
	return notificationPageText(NotificationPageData(entry), body, page, total), markup, nil
}

// LegacyNotificationPageView reflows the source only when the selected range cannot fit.
func LegacyNotificationPageView(entry *stores.PageEntry) (string, *tg.ReplyInlineMarkup, error) {
	text, markup, err := NotificationPageView(entry, PageLegacy)
	if err != nil {
		return "", nil, err
	}
	if CheckLegacyPageHTML(text) == nil {
		return text, markup, nil
	}
	data := NotificationPageData(entry)
	data.Body = entry.Source.Raw
	next, err := BuildNotificationPages(data, PageLegacy, 0)
	if err != nil {
		return "", nil, err
	}
	KeepNotificationPagePosition(next, entry)
	next.ChatID, next.TopicID, next.SessionID = entry.ChatID, entry.TopicID, entry.SessionID
	*entry = *next
	return NotificationPageView(entry, PageLegacy)
}

// SendNotificationPage sends the selected view and updates its format on success.
func SendNotificationPage(bot *telegram.Client, chat int64, entry *stores.PageEntry, opts ...RichSendOpts) (int, RichDelivery, error) {
	var opt RichSendOpts
	if len(opts) > 0 {
		opt = opts[0]
	}
	text, markup, err := NotificationPageView(entry, PageRich)
	if err != nil {
		return 0, RichDelivery{}, err
	}
	legacy, _, err := NotificationPageView(entry, PageLegacy)
	if err != nil {
		return 0, RichDelivery{}, err
	}
	var delivery RichDelivery
	sent, err := RetrySendRich(bot, chat, text, RichSendOpts{
		TopicID: entry.TopicID, Markup: markup, LegacyHTML: legacy, Delivery: &delivery, Owner: opt.Owner, Prepared: opt.Prepared,
		SkipEntityDetection: notificationSourceMode(entry.Event) == PageHTML,
	})
	var limit *telegram.LegacyLimitError
	if errors.As(err, &limit) {
		legacy, markup, err = LegacyNotificationPageView(entry)
		if err == nil {
			sent, err = RetrySend(bot, chat, legacy, SendOpts{TopicID: entry.TopicID, HTML: true, Markup: markup, ReservedID: limit.ArchiveID, Owner: opt.Owner, Prepared: opt.Prepared})
			delivery = RichDelivery{Legacy: true, HTML: legacy}
		}
	}
	if err == nil && sent > 0 {
		entry.Rich = !delivery.Legacy
	}
	return sent, delivery, err
}

// EditNotificationPage edits the selected view, retaining its boundaries when G2 fits.
func EditNotificationPage(bot *telegram.Client, msg *tg.Message, entry *stores.PageEntry, noFloodRetry bool) (RichDelivery, error) {
	if entry.Rich {
		text, markup, err := NotificationPageView(entry, PageRich)
		if err != nil {
			return RichDelivery{}, err
		}
		legacy, _, err := NotificationPageView(entry, PageLegacy)
		if err != nil {
			return RichDelivery{}, err
		}
		var delivery RichDelivery
		err = RetryEditRich(bot, msg, text, RichSendOpts{
			Markup: markup, LegacyHTML: legacy, NoFloodRetry: noFloodRetry, Delivery: &delivery,
			SkipEntityDetection: notificationSourceMode(entry.Event) == PageHTML,
		})
		if !errors.Is(err, ErrLegacyPageLimit) {
			if err == nil {
				entry.Rich = !delivery.Legacy
			}
			return delivery, err
		}
	}
	text, markup, err := LegacyNotificationPageView(entry)
	if err != nil {
		return RichDelivery{}, err
	}
	if err := retryEdit(bot, msg, text, noFloodRetry, SendOpts{Markup: markup, HTML: true}); err != nil {
		return RichDelivery{}, err
	}
	entry.Rich = false
	return RichDelivery{Legacy: true, HTML: text}, nil
}
