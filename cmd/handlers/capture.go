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
	"github.com/Seraphli/tg-cli/internal/config"
	"github.com/Seraphli/tg-cli/internal/injector"
	"github.com/Seraphli/tg-cli/internal/logger"
	"github.com/Seraphli/tg-cli/internal/markdown"
	"github.com/Seraphli/tg-cli/internal/telegram"
)

// CaptureHeader is the standard header prefix for pane capture messages.
const CaptureHeader = helpers.CaptureHeader

// captureTailLines is the number of pane lines the collapsed view of a pane capture shows; CaptureCollapsedHeader is the header of that view (the expanded view has CaptureHeader).
const captureTailLines = 12

var CaptureCollapsedHeader = fmt.Sprintf("📺 Pane Capture · last %d lines\n", captureTailLines)

// SendCaptureReply sends a pane capture on its last page, or collapsed for rewind.
func SendCaptureReply(bot *telegram.Client, chat int64, topicID int, pages *stores.PageCacheStore, content string, collapsed bool) (int, error) {
	cfg, _ := config.LoadAppConfig()
	entry := &stores.PageEntry{
		Source: &stores.PageSource{Raw: content}, Header: CaptureHeader,
		Rich: true, TopicID: topicID, Collapsed: collapsed,
	}
	if err := rebuildCapturePages(entry, helpers.PageRich, cfg.RichMaxRunes); err != nil {
		return 0, err
	}
	entry.CurrentPage = len(entry.Chunks)
	text, _, markup := buildPageView(entry)
	var delivery helpers.RichDelivery
	sent, err := helpers.RetrySendRich(bot, chat, text, helpers.RichSendOpts{
		TopicID: topicID, Markup: markup, SkipEntityDetection: true, LegacyHTML: text, Delivery: &delivery,
	})
	if errors.Is(err, helpers.ErrLegacyPageLimit) {
		if err := rebuildCapturePages(entry, helpers.PageLegacy, 0); err != nil {
			return 0, err
		}
		entry.CurrentPage = len(entry.Chunks)
		text, _, markup = buildPageView(entry)
		sent, err = helpers.RetrySend(bot, chat, text, helpers.SendOpts{TopicID: topicID, HTML: true, Markup: markup})
		delivery.Legacy = true
	}
	if err != nil {
		return 0, err
	}
	if sent == 0 {
		return 0, errors.New("capture send returned no message ID")
	}
	entry.Rich = !delivery.Legacy
	pages.Store(chat, sent, "", entry)
	logger.Info(fmt.Sprintf("Capture reply sent: chat=%s msg_id=%d chunks=%d collapsed=%v", strconv.FormatInt(chat, 10), sent, len(entry.Chunks), collapsed))
	return sent, nil
}

func rebuildCapturePages(entry *stores.PageEntry, format helpers.PageFormat, maxRunes int) error {
	if err := helpers.BuildCollapsiblePages(entry, format, maxRunes); err != nil {
		return err
	}
	tail := []rune(helpers.ShortenSeparators(captureTail(entry.Source.Raw)))
	render := func(start int) string {
		return CaptureCollapsedHeader + markdown.EscapeHTML(string(tail[start:]))
	}
	check := helpers.CheckLegacyPageHTML
	if format == helpers.PageRich {
		check = func(text string) error { return helpers.CheckRichPageHTML(text, maxRunes) }
	}
	if err := check(CaptureCollapsedHeader); err != nil {
		return err
	}
	start := sort.Search(len(tail), func(i int) bool { return check(render(i)) == nil })
	entry.CollapsedText = render(start)
	return nil
}

// captureTail is the last captureTailLines lines of a pane capture with the trailing blank lines dropped: the body of the collapsed view.
func captureTail(content string) string {
	lines := strings.Split(strings.TrimRight(content, " \t\r\n"), "\n")
	return strings.Join(lines[max(len(lines)-captureTailLines, 0):], "\n")
}

// handleCaptureCommand handles /bot_capture and /p (collapsed false: the expanded view) and posts the pane after a failed /rewind list (collapsed true).
func handleCaptureCommand(bs *types.BotState, c *incoming, target injector.TmuxTarget, collapsed bool) error {
	logger.Debug(fmt.Sprintf("handleCaptureCommand: target=%v", target))
	content, err := injector.CapturePane(target)
	if err != nil {
		return c.replyText(fmt.Sprintf("❌ Capture failed: %v", err))
	}
	logger.Debug(fmt.Sprintf("handleCaptureCommand: captured %d bytes", len(content)))
	if content == "" {
		return c.replyText("(empty pane)")
	}
	_, err = SendCaptureReply(c.bot, c.chatID, c.topicID, bs.Pages, content, collapsed)
	return err
}
