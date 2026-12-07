package cmd

import (
	"bufio"
	"bytes"
	"compress/gzip"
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
	tele "gopkg.in/telebot.v3"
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
func sendMailboxChunks(bot *tele.Bot, channel *tele.Chat, mail mailboxSource, topicID int) ([]int, *mailboxReadPage, error) {
	cfg, _ := config.LoadAppConfig()
	format := helpers.PageRich
	pages, err := mail.pages(0, 0, format, cfg.RichMaxRunes)
	if err != nil {
		return nil, nil, err
	}
	ids := make([]int, 0, len(pages))
	for len(pages) > 0 {
		page := pages[0]
		html := page.HTML
		isReceipt := mail.receipt && len(pages) == 1
		if isReceipt {
			html = mailboxUnreadHTML(html)
		}
		var sent *tele.Message
		var delivery helpers.RichDelivery
		if format == helpers.PageRich {
			legacy, err := mail.renderPage(page, len(ids)+1, len(ids)+len(pages), helpers.PageLegacy)
			if err != nil {
				return ids, nil, err
			}
			if isReceipt && helpers.CheckLegacyPageHTML(legacy) == nil {
				legacy = mailboxUnreadHTML(legacy)
			}
			// If even the reserved Read state is too large, the G2 guard
			// rejects that candidate without issuing an ordinary HTML request.
			sent, err = helpers.RetrySendRich(bot, channel, html, helpers.RichSendOpts{
				TopicID: topicID, LegacyHTML: legacy, Delivery: &delivery,
			})
			if errors.Is(err, helpers.ErrLegacyPageLimit) {
				format = helpers.PageLegacy
				pages, err = mail.pages(page.Start, len(ids), format, cfg.RichMaxRunes)
				if err != nil {
					return ids, nil, err
				}
				continue
			}
			if err != nil {
				return ids, nil, err
			}
		} else {
			sent, err = helpers.RetrySend(bot, channel, html, &tele.SendOptions{ParseMode: tele.ModeHTML, ThreadID: topicID})
			if err != nil {
				return ids, nil, err
			}
			delivery = helpers.RichDelivery{Legacy: true, HTML: html}
		}
		if sent == nil || sent.ID <= 0 {
			return ids, nil, fmt.Errorf("mailbox page %d response has no message ID", len(ids)+1)
		}
		ids = append(ids, sent.ID)
		if mail.receipt && len(ids) == 1 {
			logger.Info(fmt.Sprintf("Mailbox notification body: id=%s body=%s", mail.ID, delivery.HTML))
		}
		if isReceipt {
			sep := mailboxSepRich
			if delivery.Legacy {
				sep = "\n" + mailboxSepText + "\n"
			}
			prefix, hasStatus := strings.CutSuffix(delivery.HTML, mailboxUnread)
			if chatID := helpers.MessageChatID(sent, channel); chatID != 0 && hasStatus && strings.HasSuffix(prefix, sep) {
				return ids, &mailboxReadPage{ChatID: chatID, MessageID: sent.ID, Legacy: delivery.Legacy, HTMLPrefix: prefix}, nil
			}
		}
		pages = pages[1:]
	}
	return ids, nil, nil
}

type mailboxMessage struct {
	ID        string           `json:"id"`
	From      string           `json:"from"`
	To        string           `json:"to"`
	Subject   string           `json:"subject"`
	Text      string           `json:"text"`
	FileName  string           `json:"file_name,omitempty"`
	FileID    string           `json:"file_id,omitempty"`
	Timestamp time.Time        `json:"timestamp"`
	Read      bool             `json:"read"`
	Rich      bool             `json:"rich,omitempty"`
	TGMsgIDs  []int            `json:"tg_msg_ids,omitempty"`
	ReadPage  *mailboxReadPage `json:"read_page,omitempty"`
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
		logger.Error(fmt.Sprintf("Mailbox dir create failed: %v", err))
		return
	}
}

// appendToRead appends a single message as a JSON line to the agent's read JSONL file.
func (ms *mailboxStore) appendToRead(name string, msg mailboxMessage) {
	line, err := json.Marshal(msg)
	if err != nil {
		return
	}
	f, err := os.OpenFile(ms.readPath(name), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0644)
	if err != nil {
		return
	}
	f.Write(line)
	f.Write([]byte("\n"))
	f.Close()
}

// appendToUnread appends a single message as a JSON line to the agent's unread JSONL file.
func (ms *mailboxStore) appendToUnread(name string, msg mailboxMessage) {
	line, err := json.Marshal(msg)
	if err != nil {
		return
	}
	f, err := os.OpenFile(ms.unreadPath(name), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0644)
	if err != nil {
		return
	}
	f.Write(line)
	f.Write([]byte("\n"))
	f.Close()
	ms.rotate(name)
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
			continue
		}
		msg.Read = true
		messages = append(messages, msg)
	}
	f.Close()
	if len(messages) == 0 {
		return nil
	}
	// Move messages to read.jsonl
	for _, msg := range messages {
		ms.appendToRead(name, msg)
	}
	// Truncate unread file
	os.Truncate(unreadPath, 0)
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
func (ms *mailboxStore) send(bot *tele.Bot, from, to, subject, text string, fileData []byte, fileName string) string {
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
	// Post to TG mailbox channel if configured
	routes, err := config.LoadRoutes()
	if err == nil && bot != nil {
		if routes.MailboxChatID == 0 {
			logger.Info("Mailbox channel not configured")
		} else {
			channel := &tele.Chat{ID: routes.MailboxChatID}
			timestampStr := msg.Timestamp.Format(time.RFC3339)
			if fileData != nil {
				// Attachment path: plain-text caption with status at body end,
				// truncated to TG 1024 char limit. Full content is in the attached file.
				caption := fmt.Sprintf("📤 From: %s\n📥 To: %s\n🕐 %s\n🔖 %s\n━━━━━━━━━━\nSubject: %s\n━━━━━━━━━━\n%s\n━━━━━━━━━━\n📫 Unread",
					from, to, timestampStr, id, subject, text)
				if runes := []rune(caption); len(runes) > 1024 {
					caption = string(runes[:1024])
				}
				doc := &tele.Document{
					File:     tele.FromReader(bytes.NewReader(fileData)),
					FileName: fileName,
					Caption:  caption,
				}
				tgMsg, sendErr := bot.Send(channel, doc)
				if sendErr != nil {
					logger.Error(fmt.Sprintf("Mailbox TG send failed: %v", sendErr))
				} else if tgMsg != nil {
					msg.TGMsgIDs = []int{tgMsg.ID}
					if tgMsg.Document != nil {
						msg.FileID = tgMsg.Document.FileID
					}
					// Bump float marker: belt-and-suspenders for mailbox channels (usually not a
					// CC route, but ensures re-float detection is correct if they are).
					if helpers.FloatMarker != nil {
						helpers.FloatMarker.Mark(channel.ID, 0, time.Now())
					}
				}
			} else {
				ids, readPage, sendErr := sendMailboxChunks(bot, channel, mailboxSource{mailboxMessage: msg, receipt: true}, 0)
				if sendErr != nil {
					logger.Error(fmt.Sprintf("Mailbox TG send failed: %v", sendErr))
				}
				msg.TGMsgIDs, msg.ReadPage = ids, readPage
				msg.Rich = readPage != nil && !readPage.Legacy
				logger.Info(fmt.Sprintf("Mailbox channel post: id=%s sent=%d tg_msg_ids=%v", id, len(ids), ids))
			}
		}
	}
	ms.mu.Lock()
	// Write to unread file
	ms.appendToUnread(to, msg)
	// Notify waiters with a slice containing the new message
	waiters := ms.waiters[to]
	if len(waiters) > 0 {
		newMsg := []mailboxMessage{msg}
		for _, ch := range waiters {
			select {
			case ch <- newMsg:
			default:
			}
		}
		ms.waiters[to] = nil
	}
	ms.mu.Unlock()
	return id
}

// editTGReadReceipt edits the last delivered text page or the attachment caption.
func editTGReadReceipt(bot *tele.Bot, msg mailboxMessage, chatID int64) {
	if bot == nil {
		return
	}
	status := mailboxReadLead + time.Now().Format(mailboxReadStamp)
	if msg.FileName != "" {
		if len(msg.TGMsgIDs) == 0 || chatID == 0 {
			return
		}
		editMsg := &tele.Message{ID: msg.TGMsgIDs[len(msg.TGMsgIDs)-1], Chat: &tele.Chat{ID: chatID}}
		// Attachment path: plain-text caption with status at body end, truncated to 1024. Unchanged.
		caption := fmt.Sprintf("📤 From: %s\n📥 To: %s\n🕐 %s\n🔖 %s\n━━━━━━━━━━\nSubject: %s\n━━━━━━━━━━\n%s\n━━━━━━━━━━\n%s",
			msg.From, msg.To, msg.Timestamp.Format(time.RFC3339), msg.ID, msg.Subject, msg.Text, status)
		if runes := []rune(caption); len(runes) > 1024 {
			caption = string(runes[:1024])
		}
		bot.EditCaption(editMsg, caption)
		return
	}
	page := msg.ReadPage
	if page == nil || page.MessageID <= 0 || page.ChatID == 0 || page.HTMLPrefix == "" {
		return
	}
	editMsg := &tele.Message{ID: page.MessageID, Chat: &tele.Chat{ID: page.ChatID}}
	html := page.HTMLPrefix + status
	var err error
	if page.Legacy {
		err = helpers.CheckLegacyPageHTML(html)
		if err == nil {
			_, err = helpers.RetryEdit(bot, editMsg, html, tele.ModeHTML)
		}
	} else {
		_, err = helpers.RetryEditFinalizedRich(bot, editMsg, html, helpers.RichSendOpts{})
	}
	if err != nil {
		logger.Error(fmt.Sprintf("editTGReadReceipt failed: msg_id=%d err=%v", page.MessageID, err))
	}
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
		// Parse multipart form (max 20MB — TG Bot API download limit)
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
		var fileData []byte
		var fileName string
		file, header, err := r.FormFile("file")
		if err == nil {
			defer file.Close()
			// Check file size (20MB limit — TG Bot API download limit)
			if header.Size > 20<<20 {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusBadRequest)
				json.NewEncoder(w).Encode(map[string]any{
					"ok":    false,
					"error": fmt.Sprintf("file too large: %d bytes (max 20MB)", header.Size),
				})
				return
			}
			fileData, _ = io.ReadAll(file)
			fileName = header.Filename
		}
		msgID := mailbox.send(bot, from, to, subject, text, fileData, fileName)
		logger.Info(fmt.Sprintf("Mailbox send: from=%s to=%s subject=%s text=%s", from, to, subject, text))
		notification := mailboxSource{mailboxMessage: mailboxMessage{
			ID: msgID, From: from, To: to, Subject: subject, Text: text, Timestamp: time.Now(),
		}}
		// Send TG notification to target agent's chat
		targetInfo := bs.SessionState.FindByName(to)
		if targetInfo != nil {
			chat, _, topicID := helpers.ResolveChat(bs.SessionState, targetInfo.TmuxTarget)
			if chat != nil {
				notification.firstLine = "📥 Mail Received"
				ids, _, err := sendMailboxChunks(bot, chat, notification, topicID)
				if err != nil {
					logger.Error(fmt.Sprintf("Mailbox receiver notify failed: to=%s id=%s err=%v", to, msgID, err))
				}
				logger.Info(fmt.Sprintf("Mailbox receiver notify: to=%s id=%s chunks=%d", to, msgID, len(ids)))
			}
		}
		// Notify sender's chat
		fromInfo := bs.SessionState.FindByName(from)
		if fromInfo != nil {
			fromChat, _, fromTopicID := helpers.ResolveChat(bs.SessionState, fromInfo.TmuxTarget)
			if fromChat != nil {
				notification.firstLine = "📤 Mail Sent"
				ids, _, err := sendMailboxChunks(bot, fromChat, notification, fromTopicID)
				if err != nil {
					logger.Error(fmt.Sprintf("Mailbox sender notify failed: from=%s id=%s err=%v", from, msgID, err))
				}
				logger.Info(fmt.Sprintf("Mailbox sender notify: from=%s id=%s chunks=%d", from, msgID, len(ids)))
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
				editTGReadReceipt(bot, msg, mailboxRoutes.MailboxChatID)
			}
			// Move messages from unread to read
			mailbox.receiveAll(name)
			logger.Info(fmt.Sprintf("Mailbox receive: name=%s count=%d", name, len(msgs)))
			w.Header().Set("Content-Type", "application/json")
			json.NewEncoder(w).Encode(map[string]any{"messages": msgs})
		case <-r.Context().Done():
			mailbox.cancelReceive(name, ch)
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
		// Search all JSONL files for the message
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
		if found == nil {
			http.Error(w, "message not found", 404)
			return
		}
		if found.FileID == "" {
			http.Error(w, "no attachment", 404)
			return
		}
		// Download from TG by FileID
		tgFile, err := bot.FileByID(found.FileID)
		if err != nil {
			http.Error(w, fmt.Sprintf("TG file error: %v", err), 500)
			return
		}
		reader, err := bot.File(&tgFile)
		if err != nil {
			http.Error(w, fmt.Sprintf("TG download error: %v", err), 500)
			return
		}
		defer reader.Close()
		// Stream file to response with original filename
		w.Header().Set("Content-Type", "application/octet-stream")
		w.Header().Set("Content-Disposition", fmt.Sprintf("attachment; filename=\"%s\"", found.FileName))
		io.Copy(w, reader)
	})
}
