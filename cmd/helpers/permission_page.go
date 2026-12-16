package helpers

import (
	"errors"
	"fmt"
	"sort"
	"strings"

	"github.com/Seraphli/tg-cli/cmd/stores"
	"github.com/Seraphli/tg-cli/cmd/types"
	"github.com/Seraphli/tg-cli/internal/telegram"
	"github.com/gotd/td/tg"
)

var ErrPermissionPageExpired = errors.New("permission page expired")

func permissionPageFooter(page, total int) string {
	if total <= 1 {
		return ""
	}
	return fmt.Sprintf("\n\n📄 %d/%d", page, total)
}

// BuildPermissionPages sizes the approval text and footer in the selected format.
// The source is plain title and HTML body. Rich-only header wrappers are added by the sender.
func BuildPermissionPages(entry *stores.PageEntry, format PageFormat, richMax int) error {
	raw := entry.Source.Raw
	pages, err := BuildSourcePages(raw, PageHTML, format, richMax, func(page SourcePage, number, total int) string {
		return page.HTML + permissionPageFooter(number, total)
	})
	if err != nil {
		return err
	}
	chunks := make([]string, len(pages))
	ends := make([]int, len(pages))
	for i, page := range pages {
		chunks[i] = strings.TrimSuffix(page.HTML, permissionPageFooter(i+1, len(pages)))
		ends[i] = page.End
	}
	entry.Chunks = chunks
	entry.Source = &stores.PageSource{Raw: raw, Ends: ends}
	return nil
}

// PermissionPageView renders the current approval page and its controls.
func PermissionPageView(entry *stores.PageEntry) (string, *tg.ReplyInlineMarkup) {
	page, total := entry.CurrentPage, len(entry.Chunks)
	text := entry.Chunks[page-1] + permissionPageFooter(page, total)
	if total > 1 {
		return text, BuildPageKeyboardWithExtra(page, total, entry.PermRows)
	}
	return text, Keyboard(entry.PermRows...)
}

// LegacyPermissionPageView keeps the selected source position if the page needs new boundaries.
func LegacyPermissionPageView(entry *stores.PageEntry) (string, *tg.ReplyInlineMarkup, error) {
	text, markup := PermissionPageView(entry)
	err := CheckLegacyPageHTML(text)
	if err == nil || entry.Source == nil {
		return text, markup, err
	}
	start := 0
	if entry.CurrentPage > 1 {
		start = entry.Source.Ends[entry.CurrentPage-2]
	}
	if err := BuildPermissionPages(entry, PageLegacy, 0); err != nil {
		return "", nil, err
	}
	entry.CurrentPage = sort.Search(len(entry.Source.Ends), func(i int) bool {
		return entry.Source.Ends[i] > start
	}) + 1
	text, markup = PermissionPageView(entry)
	return text, markup, nil
}

// NavigatePermissionPage edits the approval message on its session's Message FIFO.
// The caller supplies the original coordinates so a replaced cache slot cannot redirect the edit.
func NavigatePermissionPage(bs *types.BotState, msgID int, entry *stores.PageEntry, page int) error {
	return bs.MessageQueue.Dispatch(entry.SessionID, "msg:page-permission", func() error {
		current, ok := bs.Pages.Get(entry.ChatID, msgID)
		if !ok || !current.MatchesPermissionPage(entry.ChatID, entry.TopicID, entry.SessionID) {
			return ErrPermissionPageExpired
		}
		if page < 1 || page > len(current.Chunks) {
			return fmt.Errorf("page %d out of range", page)
		}
		return editPermissionPage(bs, msgID, current, page, current.PermRows)
	})
}

func editPermissionPage(bs *types.BotState, msgID int, entry *stores.PageEntry, page int, rows []tg.KeyboardInlineButtonRow) error {
	next := *entry
	next.CurrentPage, next.PermRows = page, rows
	text, markup := PermissionPageView(&next)
	msg := telegram.MessageAt(entry.ChatID, msgID)
	var err error
	if next.Rich {
		var delivery RichDelivery
		err = RetryEditRich(bs.Bot, msg, text, RichSendOpts{
			Markup: markup, SkipEntityDetection: true, LegacyHTML: text, Delivery: &delivery,
		})
		if delivery.Legacy {
			next.Rich = false
		}
	}
	if !entry.Rich || errors.Is(err, ErrLegacyPageLimit) {
		next.Rich = false
		text, markup, err = LegacyPermissionPageView(&next)
		if err == nil {
			err = RetryFreezeEdit(bs.Bot, msg, text, markup)
		}
	}
	if err != nil {
		return err
	}
	if !bs.Pages.Replace(entry.ChatID, msgID, entry, &next) {
		return ErrPermissionPageExpired
	}
	return nil
}
