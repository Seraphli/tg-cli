package cmd

import (
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/Seraphli/tg-cli/cmd/helpers"
	"github.com/Seraphli/tg-cli/internal/config"
	"github.com/Seraphli/tg-cli/internal/markdown"
	"github.com/Seraphli/tg-cli/internal/telegram"
)

const (
	mailboxSepText   = "━━━━━━━━━━"
	mailboxSepRich   = "<hr/>"
	mailboxUnread    = "📫 Unread"
	mailboxReadLead  = "📭 Read — "
	mailboxReadStamp = "2006-01-02 15:04"
)

type mailboxSource struct {
	mailboxMessage
	firstLine string
	receipt   bool
	store     *mailboxStore
}

func (mail mailboxSource) header(format helpers.PageFormat) string {
	esc := markdown.EscapeHTML
	timestamp := mail.Timestamp.Format(time.RFC3339)
	header := mail.firstLine
	if header != "" {
		header += "\n"
	}
	if format == helpers.PageRich {
		return header + "<details><summary>📬 From: " + esc(mail.From) + " → " + esc(mail.To) + "</summary>\n" +
			"🕐 " + esc(timestamp) + "\n🔖 " + esc(mail.ID) + "\n" + helpers.ArchiveIDPlaceholder + "\n</details>\n"
	}
	return header + "📤 From: " + esc(mail.From) + "\n📥 To: " + esc(mail.To) +
		"\n🕐 " + esc(timestamp) + "\n🔖 " + esc(mail.ID) + "\n" + mailboxSepText + "\n"
}

// A source range counts bytes from Subject, then Text. Keep their Markdown
// independent so a code fence or heading in the subject cannot affect the body.
func (mail mailboxSource) assemblePage(page helpers.SourcePage, subject, body string, number, total int, format helpers.PageFormat) string {
	sep := mailboxSepText
	rich := format == helpers.PageRich
	if rich {
		sep = mailboxSepRich
	}
	var out strings.Builder
	first := page.Start == 0
	if first {
		out.WriteString(mail.header(format))
	}
	subjectEnd := len(mail.Subject)
	if first || page.Start < subjectEnd {
		if rich {
			out.WriteString("<b>")
		}
		if first {
			out.WriteString("Subject: ")
		}
		out.WriteString(subject)
		if rich {
			out.WriteString("</b>")
		}
		out.WriteByte('\n')
		if page.End >= subjectEnd {
			out.WriteString(sep + "\n")
		}
	}
	if total > 1 {
		fmt.Fprintf(&out, "📄 %d/%d\n", number, total)
	}
	out.WriteString(body)
	if mail.receipt && page.End == subjectEnd+len(mail.Text) {
		if rich && !first {
			out.WriteString("\n" + helpers.ArchiveIDPlaceholder)
		}
		// The longer Read state has the same markup as Unread. Sizing it
		// reserves space for both states before the initial send.
		out.WriteString("\n" + sep + "\n" + mailboxReadLead + mailboxReadStamp)
	}
	return out.String()
}

func (mail mailboxSource) renderPage(page helpers.SourcePage, number, total int, format helpers.PageFormat) (string, error) {
	subjectEnd := len(mail.Subject)
	var subject, body string
	if page.Start < subjectEnd {
		var err error
		subject, err = helpers.RenderSourceRange(mail.Subject, helpers.PageMarkdown, format, page.Start, min(page.End, subjectEnd))
		if err != nil {
			return "", err
		}
	}
	if page.End > subjectEnd {
		var err error
		body, err = helpers.RenderSourceRange(mail.Text, helpers.PageMarkdown, format, max(0, page.Start-subjectEnd), page.End-subjectEnd)
		if err != nil {
			return "", err
		}
	}
	return mail.assemblePage(page, subject, body, number, total, format), nil
}

func (mail mailboxSource) pages(start, sent int, format helpers.PageFormat, maxRunes int) ([]helpers.SourcePage, error) {
	subjectEnd := len(mail.Subject)
	buildBody := func(offset int, includeSubject bool, first, total int) ([]helpers.SourcePage, error) {
		subject := ""
		if includeSubject {
			subject, _ = helpers.RenderSourceRange(mail.Subject, helpers.PageMarkdown, format, 0, subjectEnd)
		}
		pages, err := helpers.BuildSourcePagesFrom(mail.Text, offset, helpers.PageMarkdown, format, maxRunes,
			func(page helpers.SourcePage, number, count int) string {
				part := ""
				page.Start, page.End = page.Start+subjectEnd, page.End+subjectEnd
				if includeSubject && page.Start == subjectEnd {
					page.Start, part = 0, subject
				}
				if total != 0 {
					number, count = total, total
				}
				return mail.assemblePage(page, part, page.HTML, number+first, count+first, format)
			})
		for i := range pages {
			pages[i].Start += subjectEnd
			pages[i].End += subjectEnd
		}
		if includeSubject && len(pages) > 0 {
			pages[0].Start = 0
		}
		return pages, err
	}
	if start == 0 || start >= subjectEnd {
		pages, err := buildBody(max(0, start-subjectEnd), start == 0, sent, 0)
		if err == nil || start != 0 || subjectEnd == 0 {
			return pages, err
		}
	}

	// The first unconsumed page cannot fit the remaining subject together
	// with body text. Pack the subject itself, then continue with the body.
	// Reserve room for the combined page numbers while packing both parts.
	upper := sent + utf8.RuneCountInString(mail.Subject[start:]) + utf8.RuneCountInString(mail.Text)
	pages, err := helpers.BuildSourcePagesFrom(mail.Subject, start, helpers.PageMarkdown, format, maxRunes,
		func(page helpers.SourcePage, _, _ int) string {
			return mail.assemblePage(page, page.HTML, "", upper, upper, format)
		})
	if err != nil {
		return nil, err
	}
	if mail.Text != "" {
		body, err := buildBody(0, false, 0, upper)
		if err != nil {
			return nil, err
		}
		pages = append(pages, body...)
	}
	for i := range pages {
		pages[i].HTML, err = mail.renderPage(pages[i], sent+i+1, sent+len(pages), format)
		if err != nil {
			return nil, err
		}
	}
	return pages, nil
}

func mailboxUnreadHTML(html string) string {
	if prefix, ok := strings.CutSuffix(html, mailboxReadLead+mailboxReadStamp); ok {
		return prefix + mailboxUnread
	}
	return html
}

type mailboxReadPage struct {
	ChatID     int64  `json:"chat_id"`
	MessageID  int    `json:"message_id"`
	Legacy     bool   `json:"legacy,omitempty"`
	HTMLPrefix string `json:"html_prefix"`
}

// sendMailboxChunks keeps the accepted prefix when a G2 fallback needs
// smaller ordinary HTML pages. Receipt coordinates come from the last response.
func sendMailboxChunks(bot *telegram.Client, channel int64, mail mailboxSource, topicID int) ([]int, *mailboxReadPage, error) {
	cfg, _ := config.LoadAppConfig()
	format := helpers.PageRich
	pages, err := mail.pages(0, 0, format, cfg.RichMaxRunes)
	if err != nil {
		return nil, nil, err
	}
	ids := make([]int, 0, len(pages))
	var reserved, key int64
	var pending error
	var last *mailboxReadPage
	kind := "mail-receiver"
	if mail.receipt {
		kind = "mail"
	} else if mail.firstLine == "📤 Mail Sent" {
		kind = "mail-sender"
	}
	for len(pages) > 0 {
		page := pages[0]
		html := page.HTML
		final := mail.receipt && len(pages) == 1
		if final {
			html = mailboxUnreadHTML(html)
		}
		owner := telegram.Owner{Kind: kind, Recipient: mail.To, MailID: mail.ID, Page: len(ids), End: len(ids) + len(pages)}
		prepared := func(k int64) error { key = k; return nil }
		var sent int
		var delivery helpers.RichDelivery
		if format == helpers.PageRich {
			legacy, e := mail.renderPage(page, len(ids)+1, owner.End, helpers.PageLegacy)
			if e != nil {
				return ids, nil, e
			}
			if final && helpers.CheckLegacyPageHTML(legacy) == nil {
				legacy = mailboxUnreadHTML(legacy)
			}
			sent, err = helpers.RetrySendRich(bot, channel, html, helpers.RichSendOpts{TopicID: topicID, LegacyHTML: legacy, Delivery: &delivery, Owner: owner, Prepared: prepared})
			var limit *telegram.LegacyLimitError
			if errors.As(err, &limit) {
				reserved = limit.ArchiveID
				format = helpers.PageLegacy
				pages, err = mail.pages(page.Start, len(ids), format, cfg.RichMaxRunes)
				if err != nil {
					return ids, nil, err
				}
				continue
			}
		} else {
			sent, err = helpers.RetrySend(bot, channel, html, helpers.SendOpts{HTML: true, TopicID: topicID, Owner: owner, Prepared: prepared, ReservedID: reserved})
			reserved = 0
			delivery = helpers.RichDelivery{Legacy: true, HTML: html}
		}
		if errors.As(err, new(*telegram.PendingError)) {
			pending = err
		} else if err != nil {
			return ids, nil, err
		} else {
			if final {
				last = readPage(channel, sent, delivery)
			}
			ms := mail.store
			if ms == nil {
				ms = mailbox
			}
			ms.confirm(bot, key, sent)
		}
		ids = append(ids, sent)
		pages = pages[1:]
	}
	return ids, last, pending
}

func readPage(chat int64, id int, d helpers.RichDelivery) *mailboxReadPage {
	prefix, ok := strings.CutSuffix(d.HTML, mailboxUnread)
	sep := mailboxSepRich
	if d.Legacy {
		sep = "\n" + mailboxSepText + "\n"
	}
	if !ok || !strings.HasSuffix(prefix, sep) {
		return nil
	}
	return &mailboxReadPage{ChatID: chat, MessageID: id, Legacy: d.Legacy, HTMLPrefix: prefix}
}
