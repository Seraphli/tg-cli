package helpers

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"strconv"
	"strings"
	"time"

	"github.com/Seraphli/tg-cli/internal/archive"
	"github.com/Seraphli/tg-cli/internal/logger"
	"github.com/Seraphli/tg-cli/internal/markdown"
	"github.com/Seraphli/tg-cli/internal/telegram"
	"github.com/gotd/td/tg"
	"github.com/gotd/td/tgerr"
)

// Archive is the process-wide SQLite message archive, set at bot startup (nil when disabled or on a
// load error). All Archive methods are nil-safe, so the send paths need only this single indirection.
var Archive *archive.Archive

// RichSendOpts holds optional parameters for rich send/edit operations.
type RichSendOpts struct {
	TopicID             int
	Markup              *tg.ReplyInlineMarkup
	Owner               telegram.Owner
	Prepared            func(int64) error
	ReservedID          int64
	ReplyID             int
	Silent, NoWebpage   bool
	SkipEntityDetection bool
	// LegacyHTML is the pre-rich (HTML parse mode) fallback body for G2 burn-in fallback.
	// If empty, the rich html string itself is used as fallback text.
	LegacyHTML string
	// CCMessageID is the CC assistant-message UUID for a stream send/edit; recorded as messages.cc_message_id
	// so hook_events can be joined to the TG message. Empty for non-assistant sends.
	CCMessageID string
	// NoFloodRetry makes RetryEditRich return the FloodError instead of sleeping the flood wait and retrying the
	// same text (the compact tool edit: its entry stays dirty and is edited again after the wait, FloodWait).
	NoFloodRetry bool
	// Delivery receives the request body and format after an accepted send or edit.
	// A no-op edit leaves Delivery empty.
	Delivery *RichDelivery
}

// RichDelivery describes the content accepted by Telegram.
type RichDelivery struct {
	Legacy bool
	HTML   string
}

func IsNonRetryable(err error) bool                 { return telegram.IsRejected(err) }
func FloodWait(err error) (time.Duration, bool)     { return tgerr.AsFloodWait(err) }
func networkRetryBackoff(attempt int) time.Duration { return telegram.NetworkRetryBackoff(attempt) }

// FinalizeRichHTML applies the send-time rich transforms — collapse the 📂/📟/🖥 header metadata into a
// default-collapsed <details> block, then convert body newlines to <br> (rich_message.html collapses a
// bare "\n" to a space) while preserving <pre>/<tg-math-block> — yielding the exact HTML that Telegram
// receives. The rich senders apply it before sending; callers that log the sent body call it too, so
// the debug log always matches what was actually sent (Fix 22). NOTE: distinct from markdown's
// RenderRichHTML (markdown → rich-HTML dialect), which runs earlier when the body is built.
func FinalizeRichHTML(html string) string {
	return FinalizeRichHTMLWithID(html, 0)
}

// ArchiveIDPlaceholder is an HTML comment inserted by the rich send wrapper at the archive ID slot.
// FinalizeRichHTMLWithID replaces it with "🆔 #<id>" for a positive ID, or removes it and the preceding
// newline when there is no ID.
const ArchiveIDPlaceholder = "<!--tgcli-archive-id-->"

// injectArchiveID replaces ArchiveIDPlaceholder with the reserved archive id line (or removes it).
func injectArchiveID(html string, msgID int64) string {
	if !strings.Contains(html, ArchiveIDPlaceholder) {
		return html
	}
	if msgID > 0 {
		return strings.ReplaceAll(html, ArchiveIDPlaceholder, "🆔 #"+strconv.FormatInt(msgID, 10))
	}
	// No id: drop the placeholder AND a single leading newline so no blank line is left behind.
	html = strings.ReplaceAll(html, "\n"+ArchiveIDPlaceholder, "")
	return strings.ReplaceAll(html, ArchiveIDPlaceholder, "")
}

// FinalizeRichHTMLWithID is FinalizeRichHTML with an optional tg-cli message ID injected into the
// collapsed <details> header (Feature 2): via CollapseSessionMetaWithID for session headers, and via
// ArchiveIDPlaceholder for non-session headers (mailbox). msgID == 0 omits the ID line — the behaviour
// the logger call sites rely on (they log via FinalizeRichHTML), so only the rich senders pass a real id.
func FinalizeRichHTMLWithID(html string, msgID int64) string {
	html = injectArchiveID(html, msgID)
	return markdown.RichifyNewlines(markdown.CollapseSessionMetaWithID(html, msgID))
}

// resolveReservation returns the tg-cli message ID to use for a SEND. A non-zero reservedID (an
// already-reserved ID threaded from a rich→legacy fallback) is returned unchanged and NEVER
// re-reserved (M1). Otherwise, when archiving applies (Archive set, text payload, real numeric chat),
// a fresh ID is reserved; any reserve error is logged and 0 returned — degraded mode never blocks the
// send (numeric-recipient guard: chatID == 0 for inline/nonnumeric recipients skips archiving).
func resolveReservation(reservedID, chatID int64, isText bool) int64 {
	if reservedID != 0 {
		return reservedID
	}
	if Archive == nil || !isText || chatID == 0 {
		return 0
	}
	id, err := Archive.ReserveSend(chatID)
	if err != nil {
		logger.Warn("message archive: ReserveSend failed")
		return 0
	}
	return id
}

// editArchiveID resolves (or creates) the tg-cli message ID for an EDIT, or 0 when archiving does not
// apply: Archive unset, a non-text (markup-only) payload, an inline/nonnumeric message id, a nonpositive
// tg msg id, or a zero chat id (numeric-recipient guard). Errors are logged and 0 returned (degraded).
func editArchiveID(msgIDStr string, chatID int64, isText bool) int64 {
	if Archive == nil || !isText || chatID == 0 {
		return 0
	}
	tgMsgID, err := strconv.ParseInt(msgIDStr, 10, 64)
	if err != nil || tgMsgID <= 0 {
		return 0
	}
	id, lerr := Archive.LookupOrCreate(chatID, tgMsgID)
	if lerr != nil {
		logger.Warn("message archive: LookupOrCreate failed")
		return 0
	}
	return id
}

type SendOpts struct {
	Clear, Caption          bool
	TopicID, ReplyID        int
	Silent, HTML, NoWebpage bool
	Markup                  *tg.ReplyInlineMarkup
	Owner                   telegram.Owner
	Prepared                func(int64) error
	ReservedID              int64
}

func RichPending(chatID int64, html string, o RichSendOpts) (telegram.PendingSend, error) {
	id := resolveReservation(o.ReservedID, chatID, true)
	if o.LegacyHTML == "" {
		o.LegacyHTML = html
	}
	html = FinalizeRichHTMLWithID(html, id)
	if err := checkFinalRichHTML(html, richMaxRunes); err != nil {
		return telegram.PendingSend{}, err
	}
	return telegram.PendingSend{ChatID: chatID, TopicID: o.TopicID, ArchiveID: id, Owner: o.Owner, Payload: telegram.Payload{
		Text: html, Rich: true, LegacyHTML: o.LegacyHTML, CCMessageID: o.CCMessageID,
		NoAutolink: o.SkipEntityDetection, Markup: o.Markup, ReplyID: o.ReplyID, Silent: o.Silent, NoWebpage: o.NoWebpage,
	}}, nil
}

func RetrySendRich(b *telegram.Client, chatID int64, html string, o RichSendOpts) (int, error) {
	if o.Delivery != nil {
		*o.Delivery = RichDelivery{}
	}
	p, err := RichPending(chatID, html, o)
	if err != nil {
		return 0, err
	}
	return prepareText(b, p, o.Prepared, o.Delivery)
}

func RetrySend(b *telegram.Client, chatID int64, text string, opts ...SendOpts) (int, error) {
	return sendText(b, chatID, text, false, opts...)
}

func RetrySendNoFloat(b *telegram.Client, chatID int64, text string, opts ...SendOpts) (int, error) {
	return sendText(b, chatID, text, true, opts...)
}

func sendText(b *telegram.Client, chatID int64, text string, noFloat bool, opts ...SendOpts) (int, error) {
	var o SendOpts
	if len(opts) > 0 {
		o = opts[0]
	}
	return prepareText(b, TextPending(chatID, text, noFloat, o), o.Prepared, nil)
}

func TextPending(chatID int64, text string, noFloat bool, o SendOpts) telegram.PendingSend {
	return telegram.PendingSend{ChatID: chatID, TopicID: o.TopicID, ArchiveID: resolveReservation(o.ReservedID, chatID, true), Owner: o.Owner, Payload: telegram.Payload{
		Text: text, HTML: o.HTML, Silent: o.Silent, NoWebpage: o.NoWebpage, NoFloat: noFloat, ReplyID: o.ReplyID, Markup: o.Markup,
	}}

}

func prepareText(b *telegram.Client, p telegram.PendingSend, prepared func(int64) error, delivery *RichDelivery) (int, error) {
	id, err := b.Prepare(b.Context, p, nil)
	if err != nil {
		return 0, errors.New("Telegram delivery preparation failed")
	}
	if prepared != nil {
		if err := prepared(id); err != nil {
			if e := b.Abort(context.WithoutCancel(b.Context), id); e != nil {
				return 0, &telegram.PendingError{RandomID: id}
			}
			return 0, err
		}
	}
	return SendPrepared(b, id, delivery)
}

func archivePrepared(p telegram.PendingSend) error {
	if p.ArchiveID == 0 {
		return nil
	}
	if Archive == nil {
		return errors.New("message archive unavailable")
	}
	return Archive.CompleteSend(p.ArchiveID, p.ChatID, int64(p.MsgID), p.Payload.Rich, p.Payload.Text, p.Payload.CCMessageID)
}

func CompletePrepared(b *telegram.Client, p telegram.PendingSend) error {
	if !p.Payload.NoFloat && FloatMarker != nil {
		mark, err := b.ClaimFloat(context.WithoutCancel(b.Context), p)
		if err != nil {
			return err
		}
		if mark {
			FloatMarker.Mark(p.ChatID, p.TopicID, time.Now())
		}
	}
	return archivePrepared(p)
}

// Owner-specific rows remain claimed until their caller commits business state.
func SendPrepared(b *telegram.Client, id int64, delivery *RichDelivery) (int, error) {
	msg, err := b.SendPrepared(b.Context, id)
	if err != nil {
		return 0, err
	}
	ctx := context.WithoutCancel(b.Context)
	p, err := b.Pending(ctx, id)
	if err != nil {
		_ = b.Retry(ctx, id)
		return 0, &telegram.PendingError{RandomID: id}
	}
	if delivery != nil {
		*delivery = RichDelivery{Legacy: !p.Payload.Rich, HTML: p.Payload.Text}
	}
	err = CompletePrepared(b, p)
	if p.Owner.Kind == "" {
		if err == nil {
			err = b.Finish(ctx, id, msg)
		}
		if err != nil {
			_ = b.Retry(ctx, id)
		}
	}
	if err != nil {
		logger.Warn(fmt.Sprintf("Telegram completion deferred random_id=%d", id))
	}
	return msg, nil
}

// FinishPrepared is called only after durable business writes. A failed
// archive must never turn a successful delivery into a second send.
func FinishPrepared(b *telegram.Client, id int64, msg int) error {
	ctx := context.WithoutCancel(b.Context)
	p, err := b.Pending(ctx, id)
	if err == nil {
		err = archivePrepared(p)
	}
	if err == nil {
		err = b.Finish(ctx, id, msg)
	}
	if err != nil {
		_ = b.Retry(ctx, id)
	}
	return err
}

func RetryEditRich(b *telegram.Client, msg *tg.Message, html string, o RichSendOpts) error {
	if o.LegacyHTML == "" {
		o.LegacyHTML = html
	}
	id := editArchiveID(strconv.Itoa(msg.ID), telegram.ChatID(msg.PeerID), true)
	return edit(b, msg, FinalizeRichHTMLWithID(html, id), id, true, SendOpts{Markup: o.Markup, NoWebpage: o.NoWebpage}, o)
}

func RetryEditFinalizedRich(b *telegram.Client, msg *tg.Message, html string, o RichSendOpts) error {
	o.LegacyHTML = ""
	id := editArchiveID(strconv.Itoa(msg.ID), telegram.ChatID(msg.PeerID), true)
	return edit(b, msg, html, id, true, SendOpts{Markup: o.Markup, NoWebpage: o.NoWebpage}, o)
}

func RetryEdit(b *telegram.Client, msg *tg.Message, text string, opts ...SendOpts) error {
	var o SendOpts
	if len(opts) > 0 {
		o = opts[0]
	}
	return retryEdit(b, msg, text, false, o)
}

func retryEdit(b *telegram.Client, msg *tg.Message, text string, noFloodRetry bool, o SendOpts) error {
	id := editArchiveID(strconv.Itoa(msg.ID), telegram.ChatID(msg.PeerID), text != "")
	return edit(b, msg, text, id, false, o, RichSendOpts{NoFloodRetry: noFloodRetry})
}

// ClearKeyboard resubmits the body without markup and verifies the exact remote message.
func ClearKeyboard(b *telegram.Client, msg *tg.Message, text string) error {
	if text == "" {
		text = msg.Message
	}
	if text == "" {
		return telegram.ErrRejected
	}
	return RetryEdit(b, msg, text, SendOpts{Clear: true})
}

func edit(b *telegram.Client, msg *tg.Message, text string, id int64, rich bool, o SendOpts, r RichSendOpts) error {
	if r.Delivery != nil {
		*r.Delivery = RichDelivery{}
	}
	chat := telegram.ChatID(msg.PeerID)
	req := &tg.MessagesEditMessageRequest{ID: msg.ID, NoWebpage: o.NoWebpage}
	if o.Markup != nil && len(o.Markup.Rows) > 0 {
		req.SetReplyMarkup(o.Markup)
	}
	switch {
	case rich:
		if e := checkFinalRichHTML(text, richMaxRunes); e != nil {
			return e
		}
		req.SetMessage("")
		req.SetRichMessage(&tg.InputRichMessageHTML{HTML: text, Noautolink: r.SkipEntityDetection})
	case o.HTML && text != "":
		body, entities, e := telegram.ParseHTML(text)
		if e != nil {
			return e
		}
		req.SetMessage(body)
		req.Entities = entities
	case text != "":
		req.SetMessage(text)
		if text == msg.Message {
			req.Entities = msg.Entities
		}
	case req.ReplyMarkup == nil:
		return telegram.ErrRejected
	}
	for attempt := 1; ; attempt++ {
		ctx := b.Context
		if o.Caption {
			ctx = telegram.MarkOperation(ctx, "editMessageCaption")
		} else if (o.Clear && text == msg.Message) || text == "" {
			ctx = telegram.MarkOperation(ctx, "editMessageReplyMarkup")
		}
		err := b.Edit(ctx, chat, req)
		if err == nil || tgerr.Is(err, "MESSAGE_NOT_MODIFIED") {
			if o.Clear {
				got, e := b.ReadMessage(b.Context, chat, msg.ID, 0)
				if e != nil || got.ReplyMarkup != nil || got.Message != req.Message || len(req.Entities) > 0 && !reflect.DeepEqual(req.Entities, got.Entities) {
					return errors.New("Telegram keyboard removal unconfirmed")
				}
			}
			if err == nil {
				if id != 0 && Archive.RecordEdit(id, rich, text, r.CCMessageID) != nil {
					logger.Warn("message archive: RecordEdit failed")
				}
				if r.Delivery != nil {
					*r.Delivery = RichDelivery{Legacy: !rich, HTML: text}
				}
			}
			return nil
		}
		if rich && r.LegacyHTML != "" && telegram.ContentRejected(err) {
			if e := CheckLegacyPageHTML(r.LegacyHTML); e != nil {
				return e
			}
			o.HTML = true
			return edit(b, msg, r.LegacyHTML, id, false, o, r)
		}
		delay := networkRetryBackoff(attempt)
		if wait, ok := FloodWait(err); ok {
			delay = wait
			if b.OnFlood != nil {
				b.OnFlood(chat, time.Now().Add(wait))
			}
			if r.NoFloodRetry {
				return tgerr.New(420, fmt.Sprintf("FLOOD_WAIT_%d", int(wait.Seconds())))
			}
		} else if IsNonRetryable(err) {
			logger.Warn(fmt.Sprintf("messages.editMessage chat=%d msg_id=%d category=%s", chat, msg.ID, telegram.ErrorCategory(err)))
			return telegram.ErrRejected
		} else {
			// A lost edit response may already have applied the rich text.
			r.LegacyHTML = ""
		}
		logger.Warn(fmt.Sprintf("messages.editMessage chat=%d msg_id=%d category=%s wait=%d", chat, msg.ID, telegram.ErrorCategory(err), int(delay.Seconds())))
		if e := telegram.WaitUntil(b.Context, time.Now().Add(delay)); e != nil {
			return e
		}
	}
}

func RetryFreezeEdit(b *telegram.Client, msg *tg.Message, text string, markup *tg.ReplyInlineMarkup) error {
	return RetryEdit(b, msg, text, SendOpts{HTML: true, Markup: markup})
}
func RetryFreezeEditRich(b *telegram.Client, msg *tg.Message, text string, markup *tg.ReplyInlineMarkup) error {
	if text == "" {
		return RetryFreezeEdit(b, msg, text, markup)
	}
	return RetryEditRich(b, msg, text, RichSendOpts{Markup: markup, SkipEntityDetection: true})
}
func RetryFreezeEditAuto(b *telegram.Client, msg *tg.Message, rich bool, text string, markup *tg.ReplyInlineMarkup) error {
	if rich {
		return RetryFreezeEditRich(b, msg, text, markup)
	}
	return RetryFreezeEdit(b, msg, text, markup)
}
