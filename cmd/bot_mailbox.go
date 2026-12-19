package cmd

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/Seraphli/tg-cli/cmd/helpers"
	"github.com/Seraphli/tg-cli/internal/config"
	"github.com/Seraphli/tg-cli/internal/logger"
	"github.com/Seraphli/tg-cli/internal/markdown"
	"github.com/Seraphli/tg-cli/internal/telegram"
	"github.com/gotd/td/fileid"
	"github.com/gotd/td/tg"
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

// A late receipt can race receive. Resolve the current location under the mailbox lock.
func (ms *mailboxStore) confirm(bot *telegram.Client, key int64, mid int) {
	ctx := context.WithoutCancel(bot.Context)
	p, err := bot.Pending(ctx, key)
	if err == nil {
		err = ms.complete(bot, p)
	}
	if err != nil {
		logger.Warn(fmt.Sprintf("Mailbox completion deferred random_id=%d", key))
		_ = bot.Retry(ctx, key)
		return
	}
	if helpers.FinishPrepared(bot, key, mid) != nil {
		logger.Warn(fmt.Sprintf("Mailbox archive deferred random_id=%d", key))
	}
}

func (ms *mailboxStore) complete(bot *telegram.Client, p telegram.PendingSend) error {
	o := p.Owner
	if o.Kind != "mail" {
		return nil
	}
	var fid string
	var page *mailboxReadPage
	if p.Payload.Media != "" {
		m, err := bot.ReadMessage(bot.Context, p.ChatID, p.MsgID, 0)
		if err != nil {
			return err
		}
		media, ok := m.Media.(*tg.MessageMediaDocument)
		if !ok {
			return telegram.ErrMessageMissing
		}
		doc, ok := media.Document.(*tg.Document)
		if !ok {
			return telegram.ErrMessageMissing
		}
		fid, err = fileid.EncodeFileID(fileid.FromDocument(doc))
		if err != nil {
			return err
		}
	} else if o.Page+1 == o.End {
		page = readPage(p.ChatID, p.MsgID, helpers.RichDelivery{Legacy: !p.Payload.Rich, HTML: p.Payload.Text})
		if page == nil {
			return errors.New("mail receipt missing")
		}
	}
	ms.mu.Lock()
	msg, err := ms.patch(o, p.ChatID, p.MsgID, page, fid)
	ms.mu.Unlock()
	if err == nil && msg.Read && (page != nil || fid != "") {
		return editTGReadReceipt(bot, msg, p.ChatID)
	}
	return err
}

func (ms *mailboxStore) patch(o telegram.Owner, chat int64, mid int, page *mailboxReadPage, fid string) (mailboxMessage, error) {
	var msg mailboxMessage
	for _, path := range []string{ms.unreadPath(o.Recipient), ms.readPath(o.Recipient)} {
		data, err := os.ReadFile(path)
		if os.IsNotExist(err) {
			continue
		}
		if err != nil {
			return msg, err
		}
		lines := bytes.Split(data, []byte{'\n'})
		for i, line := range lines {
			msg = mailboxMessage{}
			if json.Unmarshal(line, &msg) != nil || msg.ID != o.MailID || msg.To != o.Recipient {
				continue
			}
			for len(msg.TGMsgIDs) <= o.Page {
				msg.TGMsgIDs = append(msg.TGMsgIDs, 0)
			}
			if old := msg.TGMsgIDs[o.Page]; old != 0 && old != mid {
				return msg, telegram.ErrConflict
			}
			msg.TGMsgIDs[o.Page] = mid
			if page != nil {
				msg.ReadPage = page
				msg.Rich = !page.Legacy
			}
			if fid != "" {
				msg.FileID = fid
				msg.FileChatID = chat
			}
			lines[i], err = json.Marshal(msg)
			if err != nil {
				return msg, err
			}
			f, err := os.CreateTemp(ms.dir, ".mail-*")
			if err != nil {
				return msg, err
			}
			defer os.Remove(f.Name())
			if _, err = f.Write(bytes.Join(lines, []byte{'\n'})); err == nil {
				err = f.Sync()
			}
			if e := f.Close(); err == nil {
				err = e
			}
			if err == nil {
				err = os.Rename(f.Name(), path)
			}
			return msg, err
		}
	}
	return msg, errors.New("mail missing")
}

type mailboxMessage struct {
	ID         string           `json:"id"`
	From       string           `json:"from"`
	To         string           `json:"to"`
	Subject    string           `json:"subject"`
	Text       string           `json:"text"`
	FileName   string           `json:"file_name,omitempty"`
	FileChatID int64            `json:"file_chat_id,omitempty"`
	FileID     string           `json:"file_id,omitempty"`
	Timestamp  time.Time        `json:"timestamp"`
	Read       bool             `json:"read"`
	Rich       bool             `json:"rich,omitempty"`
	TGMsgIDs   []int            `json:"tg_msg_ids,omitempty"`
	ReadPage   *mailboxReadPage `json:"read_page,omitempty"`
}

type mailboxStore struct {
	mu      sync.RWMutex
	waiters map[string][]chan []mailboxMessage
	dir     string
}

var mailbox = &mailboxStore{
	waiters: make(map[string][]chan []mailboxMessage),
}

// unreadPath returns the path to the agent's unread JSONL file.
func (ms *mailboxStore) unreadPath(name string) string {
	return filepath.Join(ms.dir, name+".unread.jsonl")
}

// readPath returns the path to the agent's read JSONL file.
func (ms *mailboxStore) readPath(name string) string {
	return filepath.Join(ms.dir, name+".read.jsonl")
}

// load creates the mailbox directory and migrates old data if needed.
func (ms *mailboxStore) load() {
	ms.dir = filepath.Join(config.GetConfigDir(), "mailbox")
	if err := os.MkdirAll(ms.dir, 0755); err != nil {
		logger.Error("Mailbox directory creation failed")
		return
	}
}

func appendMail(path string, msgs ...mailboxMessage) error {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	defer f.Close()
	start, err := f.Seek(0, io.SeekEnd)
	if err != nil {
		return err
	}
	enc := json.NewEncoder(f)
	for _, msg := range msgs {
		if err = enc.Encode(msg); err != nil {
			break
		}
	}
	if err == nil {
		err = f.Sync()
	}
	if err != nil {
		_ = f.Truncate(start)
	}
	return err
}

func (ms *mailboxStore) appendToUnread(name string, msg mailboxMessage) error {
	if err := appendMail(ms.unreadPath(name), msg); err != nil {
		return err
	}
	ms.rotate(name)
	return nil
}

// rotate compresses the read JSONL file if it exceeds 100MB and starts a fresh one.
func (ms *mailboxStore) rotate(name string) {
	path := ms.readPath(name)
	info, err := os.Stat(path)
	if err != nil || info.Size() <= 100<<20 {
		return
	}
	// Count existing gz archives to determine next N
	pattern := filepath.Join(ms.dir, name+".read.jsonl.*.gz")
	matches, _ := filepath.Glob(pattern)
	n := len(matches)
	gzPath := filepath.Join(ms.dir, fmt.Sprintf("%s.read.jsonl.%d.gz", name, n))
	// Compress current read file
	src, err := os.Open(path)
	if err != nil {
		return
	}
	defer src.Close()
	dst, err := os.Create(gzPath)
	if err != nil {
		return
	}
	gw := gzip.NewWriter(dst)
	io.Copy(gw, src)
	gw.Close()
	dst.Close()
	// Truncate read file
	os.Truncate(path, 0)
	logger.Info(fmt.Sprintf("Mailbox rotated: %s -> %s", path, gzPath))
}

// receiveAll reads all unread messages, moves them to read.jsonl, clears unread.jsonl,
// and returns the messages.
func (ms *mailboxStore) receiveAll(name string) []mailboxMessage {
	unreadPath := ms.unreadPath(name)
	f, err := os.Open(unreadPath)
	if err != nil {
		return nil
	}
	var messages []mailboxMessage
	scanner := bufio.NewScanner(f)
	scanner.Buffer(make([]byte, 4<<20), 4<<20)
	for scanner.Scan() {
		line := scanner.Bytes()
		if len(line) == 0 {
			continue
		}
		var msg mailboxMessage
		if err := json.Unmarshal(line, &msg); err != nil {
			f.Close()
			return nil
		}
		msg.Read = true
		messages = append(messages, msg)
	}
	f.Close()
	if len(messages) == 0 {
		return nil
	}
	if scanner.Err() != nil || appendMail(ms.readPath(name), messages...) != nil {
		return nil
	}
	if os.Truncate(unreadPath, 0) != nil {
		logger.Warn("Mailbox unread truncation failed")
		return nil
	}
	return messages
}

// hasUnread checks if there are any unread messages for the given agent.
func (ms *mailboxStore) hasUnread(name string) bool {
	info, err := os.Stat(ms.unreadPath(name))
	return err == nil && info.Size() > 0
}

// receive returns a channel that will receive all unread messages.
// If unread messages exist, they are sent immediately; otherwise waits for new messages.
func (ms *mailboxStore) receive(name string) chan []mailboxMessage {
	ch := make(chan []mailboxMessage, 1)
	ms.mu.Lock()
	defer ms.mu.Unlock()
	if ms.hasUnread(name) {
		msgs := ms.receiveAll(name)
		if len(msgs) > 0 {
			ch <- msgs
			return ch
		}
	}
	ms.waiters[name] = append(ms.waiters[name], ch)
	return ch
}

// cancelReceive removes a channel from the waiters list.
func (ms *mailboxStore) cancelReceive(name string, ch chan []mailboxMessage) {
	ms.mu.Lock()
	defer ms.mu.Unlock()
	list := ms.waiters[name]
	for i, c := range list {
		if c == ch {
			ms.waiters[name] = append(list[:i], list[i+1:]...)
			break
		}
	}
}

// readLastN reads the last n lines from a JSONL file.
func readLastN(path string, n int) []mailboxMessage {
	f, err := os.Open(path)
	if err != nil {
		return nil
	}
	defer f.Close()
	var lines []string
	scanner := bufio.NewScanner(f)
	scanner.Buffer(make([]byte, 4<<20), 4<<20)
	for scanner.Scan() {
		line := scanner.Text()
		if line == "" {
			continue
		}
		lines = append(lines, line)
	}
	if n > 0 && len(lines) > n {
		lines = lines[len(lines)-n:]
	}
	var result []mailboxMessage
	for _, line := range lines {
		var msg mailboxMessage
		if err := json.Unmarshal([]byte(line), &msg); err != nil {
			continue
		}
		result = append(result, msg)
	}
	return result
}

// readAllLines reads all lines from a JSONL file as mailboxMessages.
func readAllLines(path string) []mailboxMessage {
	f, err := os.Open(path)
	if err != nil {
		return nil
	}
	defer f.Close()
	var result []mailboxMessage
	scanner := bufio.NewScanner(f)
	scanner.Buffer(make([]byte, 4<<20), 4<<20)
	for scanner.Scan() {
		line := scanner.Bytes()
		if len(line) == 0 {
			continue
		}
		var msg mailboxMessage
		if err := json.Unmarshal(line, &msg); err != nil {
			continue
		}
		result = append(result, msg)
	}
	return result
}

// inbox returns the last `limit` messages for the given agent (read + unread), most recent first.
func (ms *mailboxStore) inbox(name string, limit int) []mailboxMessage {
	ms.mu.RLock()
	defer ms.mu.RUnlock()
	// Read messages from read.jsonl (last limit lines)
	readMsgs := readLastN(ms.readPath(name), limit)
	for i := range readMsgs {
		readMsgs[i].Read = true
	}
	// All unread messages from unread.jsonl
	unreadMsgs := readAllLines(ms.unreadPath(name))
	for i := range unreadMsgs {
		unreadMsgs[i].Read = false
	}
	// Combine: read first, then unread (chronological order)
	combined := append(readMsgs, unreadMsgs...)
	// Apply limit
	if limit > 0 && len(combined) > limit {
		combined = combined[len(combined)-limit:]
	}
	// Reverse to most-recent-first
	for i, j := 0, len(combined)-1; i < j; i, j = i+1, j-1 {
		combined[i], combined[j] = combined[j], combined[i]
	}
	return combined
}

// send stores a new message, posts to TG mailbox group, and notifies any waiting receivers.
func (ms *mailboxStore) send(bot *telegram.Client, from, to, subject, text string, file io.Reader, fileName string) string {
	b := make([]byte, 8)
	rand.Read(b)
	id := hex.EncodeToString(b)
	msg := mailboxMessage{
		ID:        id,
		From:      from,
		To:        to,
		Subject:   subject,
		Text:      text,
		FileName:  fileName,
		Timestamp: time.Now(),
		Read:      false,
	}
	ms.mu.Lock()
	err := ms.appendToUnread(to, msg)
	ms.mu.Unlock()
	if err != nil {
		return ""
	}
	// Post to TG mailbox channel if configured
	routes, err := config.LoadRoutes()
	if err == nil && bot != nil {
		if routes.MailboxChatID == 0 {
			logger.Info("Mailbox channel not configured")
		} else {
			channel := routes.MailboxChatID
			timestampStr := msg.Timestamp.Format(time.RFC3339)
			if file != nil {
				// Attachment path: plain-text caption with status at body end,
				// truncated to TG 1024 char limit. Full content is in the attached file.
				caption := fmt.Sprintf("📤 From: %s\n📥 To: %s\n🕐 %s\n🔖 %s\n━━━━━━━━━━\nSubject: %s\n━━━━━━━━━━\n%s\n━━━━━━━━━━\n📫 Unread",
					from, to, timestampStr, id, subject, text)
				if runes := []rune(caption); len(runes) > 1024 {
					caption = string(runes[:1024])
				}
				key, err := bot.Prepare(bot.Context, telegram.PendingSend{ChatID: channel, MediaLimit: 20 << 20, Owner: telegram.Owner{Kind: "mail", Recipient: to, MailID: id}, Payload: telegram.Payload{FileName: fileName, Text: caption}}, file)
				if err != nil {
					logger.Error("Mailbox attachment staging failed")
				} else {
					mid, err := helpers.SendPrepared(bot, key, nil)
					if err == nil {
						ms.confirm(bot, key, mid)
					} else if !errors.As(err, new(*telegram.PendingError)) {
						logger.Error("Mailbox attachment send failed")
					}
				}
			} else {
				_, _, sendErr := sendMailboxChunks(bot, channel, mailboxSource{mailboxMessage: msg, receipt: true, store: ms}, 0)
				if sendErr != nil && !errors.As(sendErr, new(*telegram.PendingError)) {
					logger.Error("Mailbox channel send failed")
				}
			}
		}
	}
	ms.mu.Lock()
	if waiters := ms.waiters[to]; len(waiters) > 0 {
		if batch := ms.receiveAll(to); len(batch) > 0 {
			for _, ch := range waiters {
				ch <- batch
			}
			delete(ms.waiters, to)
		}
	}
	ms.mu.Unlock()
	return id
}

// editTGReadReceipt edits the last delivered text page or the attachment caption.
func editTGReadReceipt(bot *telegram.Client, msg mailboxMessage, chatID int64) error {
	if bot == nil {
		return nil
	}
	status := mailboxReadLead + time.Now().Format(mailboxReadStamp)
	if msg.FileName != "" {
		if msg.FileChatID != 0 {
			chatID = msg.FileChatID
		}
		if len(msg.TGMsgIDs) == 0 || chatID == 0 {
			return nil
		}
		editMsg := telegram.MessageAt(chatID, msg.TGMsgIDs[len(msg.TGMsgIDs)-1])
		// Attachment path: plain-text caption with status at body end, truncated to 1024. Unchanged.
		caption := fmt.Sprintf("📤 From: %s\n📥 To: %s\n🕐 %s\n🔖 %s\n━━━━━━━━━━\nSubject: %s\n━━━━━━━━━━\n%s\n━━━━━━━━━━\n%s",
			msg.From, msg.To, msg.Timestamp.Format(time.RFC3339), msg.ID, msg.Subject, msg.Text, status)
		if runes := []rune(caption); len(runes) > 1024 {
			caption = string(runes[:1024])
		}
		return helpers.RetryEdit(bot, editMsg, caption, helpers.SendOpts{Caption: true})
	}
	page := msg.ReadPage
	if page == nil || page.MessageID <= 0 || page.ChatID == 0 || page.HTMLPrefix == "" {
		return nil
	}
	editMsg := telegram.MessageAt(page.ChatID, page.MessageID)
	html := page.HTMLPrefix + status
	var err error
	if page.Legacy {
		err = helpers.CheckLegacyPageHTML(html)
		if err == nil {
			err = helpers.RetryEdit(bot, editMsg, html, helpers.SendOpts{HTML: true})
		}
	} else {
		err = helpers.RetryEditFinalizedRich(bot, editMsg, html, helpers.RichSendOpts{})
	}
	return err
}

// registerMailboxAPI registers mailbox HTTP endpoints on the given mux.
func registerMailboxAPI(mux *http.ServeMux, bs *BotState) {
	bot := bs.Bot
	// POST /mailbox/send — send a message from one agent to another (multipart form)
	mux.HandleFunc("/mailbox/send", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		// Parse multipart form (max 20MB)
		r.ParseMultipartForm(20 << 20)
		from := r.FormValue("from")
		to := r.FormValue("to")
		subject := r.FormValue("subject")
		text := r.FormValue("text")
		if from == "" || to == "" || text == "" {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusBadRequest)
			json.NewEncoder(w).Encode(map[string]any{"ok": false, "error": "from, to, text are required"})
			return
		}
		var attachment io.Reader
		var fileName string
		file, header, err := r.FormFile("file")
		if err == nil {
			defer file.Close()
			// Check file size (20MB limit)
			if header.Size > 20<<20 {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusBadRequest)
				json.NewEncoder(w).Encode(map[string]any{
					"ok":    false,
					"error": fmt.Sprintf("file too large: %d bytes (max 20MB)", header.Size),
				})
				return
			}
			attachment = file
			fileName = header.Filename
		}
		msgID := mailbox.send(bot, from, to, subject, text, attachment, fileName)
		if msgID == "" {
			http.Error(w, "mailbox write failed", 500)
			return
		}
		notification := mailboxSource{mailboxMessage: mailboxMessage{
			ID: msgID, From: from, To: to, Subject: subject, Text: text, Timestamp: time.Now(),
		}}
		// Send TG notification to target agent's chat
		targetInfo := bs.SessionState.FindByName(to)
		if targetInfo != nil {
			chat, topicID := helpers.ResolveChat(bs.SessionState, targetInfo.TmuxTarget)
			if chat != 0 {
				notification.firstLine = "📥 Mail Received"
				ids, _, err := sendMailboxChunks(bot, chat, notification, topicID)
				if err != nil && !errors.As(err, new(*telegram.PendingError)) {
					logger.Error("Mailbox receiver notification failed")
				} else if err == nil {
					logger.Info(fmt.Sprintf("Mailbox receiver notify id=%s chunks=%d", msgID, len(ids)))
				}
			}
		}
		// Notify sender's chat
		fromInfo := bs.SessionState.FindByName(from)
		if fromInfo != nil {
			fromChat, fromTopicID := helpers.ResolveChat(bs.SessionState, fromInfo.TmuxTarget)
			if fromChat != 0 {
				notification.firstLine = "📤 Mail Sent"
				ids, _, err := sendMailboxChunks(bot, fromChat, notification, fromTopicID)
				if err != nil && !errors.As(err, new(*telegram.PendingError)) {
					logger.Error("Mailbox sender notification failed")
				} else if err == nil {
					logger.Info(fmt.Sprintf("Mailbox sender notify id=%s chunks=%d", msgID, len(ids)))
				}
			}
		}
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]any{"ok": true, "id": msgID})
	})

	// GET /mailbox/receive?name=<name> — long-poll for all unread messages
	mux.HandleFunc("/mailbox/receive", func(w http.ResponseWriter, r *http.Request) {
		name := r.URL.Query().Get("name")
		if name == "" {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusBadRequest)
			json.NewEncoder(w).Encode(map[string]any{"ok": false, "error": "name required"})
			return
		}
		ch := mailbox.receive(name)
		select {
		case msgs := <-ch:
			// Edit TG messages with read receipts
			mailboxRoutes, _ := config.LoadRoutes()
			for _, msg := range msgs {
				if editTGReadReceipt(bot, msg, mailboxRoutes.MailboxChatID) != nil {
					logger.Warn("Mailbox read receipt failed")
				}
			}

			logger.Info(fmt.Sprintf("Mailbox receive: name=%s count=%d", name, len(msgs)))
			w.Header().Set("Content-Type", "application/json")
			json.NewEncoder(w).Encode(map[string]any{"messages": msgs})
		case <-r.Context().Done():
			mailbox.cancelReceive(name, ch)
			// Abort the poll so upgrading clients retry the GET.
			if config.UpgradeFlagActive() {
				panic(http.ErrAbortHandler)
			}
			w.Header().Set("Content-Type", "application/json")
			json.NewEncoder(w).Encode(map[string]any{"ok": false, "error": "timeout"})
		}
	})

	// GET /mailbox/inbox?name=<name>&limit=<N> — list recent messages for an agent
	mux.HandleFunc("/mailbox/inbox", func(w http.ResponseWriter, r *http.Request) {
		name := r.URL.Query().Get("name")
		if name == "" {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusBadRequest)
			json.NewEncoder(w).Encode(map[string]any{"ok": false, "error": "name required"})
			return
		}
		limit := 20
		if lStr := r.URL.Query().Get("limit"); lStr != "" {
			if n, err := strconv.Atoi(lStr); err == nil && n > 0 {
				limit = n
			}
		}
		messages := mailbox.inbox(name, limit)
		if messages == nil {
			messages = []mailboxMessage{}
		}
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]any{"messages": messages})
	})

	// GET /mailbox/download?id=<msg_id> — download attachment by message ID
	mux.HandleFunc("/mailbox/download", func(w http.ResponseWriter, r *http.Request) {
		msgID := r.URL.Query().Get("id")
		if msgID == "" {
			http.Error(w, "id required", 400)
			return
		}
		mailbox.mu.RLock()
		var found *mailboxMessage
		entries, _ := os.ReadDir(mailbox.dir)
		for _, e := range entries {
			if !strings.HasSuffix(e.Name(), ".jsonl") {
				continue
			}
			f, err := os.Open(filepath.Join(mailbox.dir, e.Name()))
			if err != nil {
				continue
			}
			scanner := bufio.NewScanner(f)
			scanner.Buffer(make([]byte, 4<<20), 4<<20)
			for scanner.Scan() {
				var msg mailboxMessage
				if err := json.Unmarshal(scanner.Bytes(), &msg); err != nil {
					continue
				}
				if msg.ID == msgID {
					found = &msg
					break
				}
			}
			f.Close()
			if found != nil {
				break
			}
		}
		mailbox.mu.RUnlock()
		if found == nil {
			http.Error(w, "message not found", 404)
			return
		}
		if found.FileID == "" {
			http.Error(w, "no attachment", 404)
			return
		}
		id, err := fileid.DecodeFileID(found.FileID)
		if err != nil {
			http.Error(w, "invalid attachment reference", 500)
			return
		}
		var mid int
		if len(found.TGMsgIDs) > 0 {
			mid = found.TGMsgIDs[len(found.TGMsgIDs)-1]
		}
		dir, err := os.MkdirTemp("", "mail-download-")
		if err != nil {
			http.Error(w, "attachment storage unavailable", 500)
			return
		}
		defer os.RemoveAll(dir)
		path := filepath.Join(dir, "attachment")
		if bot.DownloadTo(r.Context(), id, found.FileChatID, mid, path) != nil {
			http.Error(w, "attachment download failed", 500)
			return
		}
		reader, err := os.Open(path)
		if err != nil {
			http.Error(w, "attachment unavailable", 500)
			return
		}
		defer reader.Close()
		// Stream file to response with original filename
		w.Header().Set("Content-Type", "application/octet-stream")
		w.Header().Set("Content-Disposition", fmt.Sprintf("attachment; filename=\"%s\"", found.FileName))
		io.Copy(w, reader)
	})
}
