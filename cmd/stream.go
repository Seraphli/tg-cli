package cmd

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/Seraphli/tg-cli/cmd/helpers"
	"github.com/Seraphli/tg-cli/cmd/hooks"
	"github.com/Seraphli/tg-cli/cmd/stores"
	"github.com/Seraphli/tg-cli/cmd/types"
	"github.com/Seraphli/tg-cli/internal/config"
	"github.com/Seraphli/tg-cli/internal/logger"
	"github.com/Seraphli/tg-cli/internal/notify"
	"github.com/Seraphli/tg-cli/internal/telegram"
)

// alignToParagraph truncates text to everything up to AND including the LAST "\n\n" paragraph boundary (F1).
// ok=false when text contains no "\n\n". Byte-index based; the returned string is a prefix of text. Used by the
// ticker flush to render only whole paragraphs (boss ruling: send/edit only at a paragraph boundary).
func alignToParagraph(text string) (string, bool) {
	idx := strings.LastIndex(text, "\n\n")
	if idx < 0 {
		return "", false
	}
	return text[:idx+2], true
}

func streamPageText(intent stores.StreamRenderIntent, page helpers.SourcePage, number, total int) string {
	nd := intent.Header
	nd.Body = page.HTML
	if total > 1 {
		nd.Page, nd.TotalPages = number, total
	}
	last := page.End == len(intent.Text)
	nd.Finalized, nd.Interrupted = last && intent.Relabel, last && intent.Interrupt
	return notify.BuildNotificationText(nd)
}

func buildStreamPages(intent *stores.StreamRenderIntent, offset, prefix int, format helpers.PageFormat) ([]helpers.SourcePage, error) {
	for {
		pages, err := helpers.BuildSourcePagesFrom(intent.Text, offset, helpers.PageMarkdown, format, intent.RichMax,
			func(page helpers.SourcePage, number, total int) string {
				return streamPageText(*intent, page, prefix+number, prefix+total)
			})
		if err == nil || !intent.Header.ReduceOptionalMetadata() {
			return pages, err
		}
	}
}

func streamOwner(sid string, e *stores.StreamEntry) telegram.Owner {
	return telegram.Owner{SessionID: sid, TurnID: e.TurnID, PromptID: e.PromptID, MessageID: e.MessageID}
}

func legacyStreamPage(intent stores.StreamRenderIntent, page helpers.SourcePage, i, total int) (string, error) {
	body, err := helpers.RenderSourceRange(intent.Text, helpers.PageMarkdown, helpers.PageLegacy, page.Start, page.End)
	if err != nil {
		return "", err
	}
	return streamPageText(intent, helpers.SourcePage{End: page.End, HTML: body}, i+1, total), nil
}

// Reserve the complete terminal suffix before sending its first page. A
// missing receipt on one terminal page does not hold up its successors.
func sendStreamSuffix(bs *BotState, sid string, e *stores.StreamEntry, intent stores.StreamRenderIntent, pages []helpers.SourcePage, i int, format helpers.PageFormat, preview, reserved int64, appended func(int)) error {
	count := len(pages)
	if !intent.Relabel {
		count = 1
	}
	batch := make([]telegram.PendingSend, count)
	for k, page := range pages[:count] {
		o := streamOwner(sid, e)
		o.Kind, o.Page, o.Start, o.End = "preview", i+k, page.Start, page.End
		if intent.Relabel {
			o.Kind = "final"
		}
		if format == helpers.PageLegacy {
			batch[k] = helpers.TextPending(e.ChatID, page.HTML, false, helpers.SendOpts{HTML: true, TopicID: e.TopicID, Owner: o, ReservedID: reserved})
			batch[k].Payload.CCMessageID = e.MessageID
		} else {
			legacy, err := legacyStreamPage(intent, page, i+k, i+len(pages))
			if err != nil {
				return err
			}
			batch[k], err = helpers.RichPending(e.ChatID, page.HTML, helpers.RichSendOpts{TopicID: e.TopicID, LegacyHTML: legacy, CCMessageID: e.MessageID, Owner: o, ReservedID: reserved})
			if err != nil {
				return err
			}
		}
		reserved = 0
	}
	b := bs.Bot
	var ids []int64
	var err error
	if intent.Relabel {
		ids, err = b.PrepareFinal(b.Context, preview, batch)
	} else {
		ids = make([]int64, 1)
		ids[0], err = b.Prepare(b.Context, batch[0], nil)
	}
	if err != nil {
		return err
	}
	e.SentPages = e.SentPages[:i]
	var pending *telegram.PendingError
	for k, id := range ids {
		page, p := pages[k], batch[k]
		var delivery helpers.RichDelivery
		msg, err := helpers.SendPrepared(b, id, &delivery)
		if err != nil && !errors.As(err, &pending) {
			return err
		}
		actual := stores.StreamPage{ChatID: p.ChatID, MessageID: msg, Start: page.Start, End: page.End, Legacy: format == helpers.PageLegacy || delivery.Legacy, Template: page.HTML}
		if actual.Legacy && format == helpers.PageRich {
			actual.Template = p.Payload.LegacyHTML
		}
		if msg == 0 {
			actual.RandomID = id
		} else {
			_ = helpers.FinishPrepared(b, id, msg)
			logger.Debug(fmt.Sprintf("Stream send: msg_id=%d message_id=%s turn_id=%s chunk=%d final=%v fmt=%s full_text:\n%s", msg, e.MessageID, e.TurnID, i+k, intent.Relabel && page.End == len(intent.Text), streamFormat(actual.Legacy), delivery.HTML))
		}
		e.SentPages = append(e.SentPages, actual)
		appended(len(e.SentPages))
	}
	if pending != nil {
		return pending
	}
	return nil
}

func removeStreamPage(bs *BotState, old stores.StreamPage) error {
	b := bs.Bot
	if err := b.Delete(b.Context, old.ChatID, old.MessageID); err == nil {
		return nil
	}
	const obsolete = "<i>(obsolete)</i>"
	msg := telegram.MessageAt(old.ChatID, old.MessageID)
	if old.Legacy {
		return helpers.RetryEdit(b, msg, obsolete, helpers.SendOpts{HTML: true})
	}
	return helpers.RetryEditRich(b, msg, obsolete, helpers.RichSendOpts{LegacyHTML: obsolete})
}

// Only the session Message FIFO touches page coordinates.
func renderStreamChunks(bs *BotState, sessionID string, j flushJob, beforeAppend func(), appended func(int)) error {
	e, intent, pages := j.e, j.intent, j.pages
	b := bs.Bot
	format := helpers.PageRich
	i := 0
	var reserved int64

	// A repeated Stop must leave a fully submitted batch untouched, including
	// pages independently accepted after the first missing receipt.
	if n := len(e.SentPages); intent.Relabel && n > 0 && e.SentPages[n-1].End == len(intent.Text) {
		for idx, page := range e.SentPages {
			if page.RandomID == 0 {
				continue
			}
			p, err := b.Pending(b.Context, page.RandomID)
			if err != nil {
				return err
			}
			if p.Owner.Kind == "final" && p.Owner.Page == idx && p.SameStream(telegram.PendingSend{ChatID: e.ChatID, TopicID: e.TopicID, Owner: streamOwner(sessionID, e)}) {
				return &telegram.PendingError{RandomID: page.RandomID}
			}
		}
	}
	for len(pages) > 0 {
		page := pages[0]
		var previous stores.StreamPage
		if i < len(e.SentPages) {
			previous = e.SentPages[i]
		}
		if previous.RandomID != 0 {
			p, err := b.Pending(b.Context, previous.RandomID)
			if err != nil {
				return err
			}
			if !p.SameStream(telegram.PendingSend{ChatID: e.ChatID, TopicID: e.TopicID, Owner: streamOwner(sessionID, e)}) || p.Owner.Page != i {
				return telegram.ErrConflict
			}
			if p.Owner.Kind == "final" {

				i++
				pages = pages[1:]
				continue
			}
			if !intent.Relabel {
				return &telegram.PendingError{RandomID: p.RandomID}
			}
			if p.MsgID > 0 && !p.Owner.Superseded {
				if err := helpers.CompletePrepared(b, p); err != nil {
					return err
				}
				previous.MessageID, previous.RandomID, previous.Legacy = p.MsgID, 0, !p.Payload.Rich
				previous.Template = ""
				e.SentPages[i] = previous
			}
		}
		var err error
		if previous.MessageID == 0 {
			beforeAppend()
			err = sendStreamSuffix(bs, sessionID, e, intent, pages, i, format, previous.RandomID, reserved, appended)
			if errors.Is(err, telegram.ErrConflict) && previous.RandomID != 0 {
				if p, readErr := b.Pending(b.Context, previous.RandomID); readErr == nil && p.MsgID > 0 && !p.Owner.Superseded {
					continue
				}
			}
			n := len(e.SentPages) - i
			if err == nil || errors.Is(err, helpers.ErrLegacyPageLimit) {
				i += n
				pages = pages[n:]
				reserved = 0
				if err == nil {
					continue
				}
			}
		} else {
			legacy, text := format == helpers.PageLegacy || previous.Legacy, page.HTML
			alternate := text
			if format == helpers.PageRich {
				alternate, err = legacyStreamPage(intent, page, i, i+len(pages))
				if err != nil {
					return err
				}
				if legacy {
					text = alternate
				}
			}
			if previous.Start == page.Start && previous.End == page.End && previous.Legacy == legacy && previous.Template == text {
				i++
				pages = pages[1:]
				continue
			}
			msg := telegram.MessageAt(previous.ChatID, previous.MessageID)
			delivery := helpers.RichDelivery{Legacy: legacy, HTML: text}
			if legacy {
				if err = helpers.CheckLegacyPageHTML(text); err == nil {
					err = helpers.RetryEdit(b, msg, text, helpers.SendOpts{HTML: true})
				}
			} else {
				err = helpers.RetryEditRich(b, msg, text, helpers.RichSendOpts{LegacyHTML: alternate, CCMessageID: e.MessageID, Delivery: &delivery})
			}
			if err == nil {
				if delivery.Legacy {
					text = alternate
				}
				previous.Start, previous.End, previous.Legacy, previous.Template = page.Start, page.End, delivery.Legacy, text
				e.SentPages[i] = previous
				if delivery.HTML != "" {
					logger.Debug(fmt.Sprintf("Stream edit: msg_id=%d message_id=%s turn_id=%s chunk=%d final=%v fmt=%s full_text:\n%s", previous.MessageID, e.MessageID, e.TurnID, i, intent.Relabel && page.End == len(intent.Text), streamFormat(previous.Legacy), delivery.HTML))
				}
				i++
				pages = pages[1:]
				continue
			}
		}
		if errors.Is(err, helpers.ErrLegacyPageLimit) && format == helpers.PageRich && len(pages) > 0 {
			var limit *telegram.LegacyLimitError
			if errors.As(err, &limit) {
				reserved = limit.ArchiveID
			}
			format = helpers.PageLegacy
			offset := pages[0].Start
			pages, err = buildStreamPages(&intent, offset, i, format)
			if err == nil {
				continue
			}
		}
		return fmt.Errorf("chunk %d: %w", i, err)
	}
	for _, page := range e.SentPages[:i] {
		if page.RandomID != 0 {
			return &telegram.PendingError{RandomID: page.RandomID}
		}
	}
	for i < len(e.SentPages) {
		old := e.SentPages[i]
		if old.RandomID != 0 {
			p, err := b.Pending(b.Context, old.RandomID)
			if err != nil {
				return err
			}
			if p.Owner.Kind != "preview" || !intent.Relabel {
				return &telegram.PendingError{RandomID: p.RandomID}
			}
			if p.MsgID == 0 {
				if _, err := b.PrepareFinal(b.Context, p.RandomID, nil); errors.Is(err, telegram.ErrConflict) {
					continue
				} else if err != nil {
					return err
				}
				e.SentPages = e.SentPages[:i]
				break
			}
			if err := helpers.CompletePrepared(b, p); err != nil {
				return err
			}
			old.MessageID, old.Legacy = p.MsgID, !p.Payload.Rich
			old.RandomID = 0
			e.SentPages[i] = old
		}
		if err := removeStreamPage(bs, old); err != nil {
			return err
		}
		logger.Info(fmt.Sprintf("Stream surplus removed: msg_id=%d message_id=%s chunk=%d fmt=%s", old.MessageID, e.MessageID, i, streamFormat(old.Legacy)))
		e.SentPages = append(e.SentPages[:i], e.SentPages[i+1:]...)
	}
	if intent.Relabel && len(e.SentPages) > 0 {
		logger.Info(fmt.Sprintf("Stream relabel ✅: last_msg_id=%d message_id=%s session=%s", e.SentPages[len(e.SentPages)-1].MessageID, e.MessageID, sessionID))
	}
	return nil
}

func streamFormat(legacy bool) string {
	if legacy {
		return "legacy"
	}
	return "rich"
}

// flushDispatchMode selects how the render op produced by flushSession is enqueued onto the Message FIFO.
type flushDispatchMode int

const (
	flushAsync flushDispatchMode = iota // DispatchAsync (guaranteed enqueue, blocks at cap) — non-stop boundaries
	flushTry                            // TryDispatchAsync (nonblocking) — the ticker (S4)
	flushSync                           // Dispatch (sync, awaits the render) — Stop boundary
)

// flushJob carries the immutable source and page plan used for enqueue prediction.
type flushJob struct {
	e                    *stores.StreamEntry
	mid                  string
	source               string
	complete             bool
	intent               stores.StreamRenderIntent
	pages                []helpers.SourcePage
	positionedAtSnapshot int
	willSendBelow        bool
}

// flushSession snapshots the session's stream under DataMu then enqueues ONE render op onto the Message FIFO
// (dual-FIFO, S3). FlushMu is held across BOTH the snapshot AND the enqueue so ops enqueue in Hook-FIFO order
// (INV3/R1); NO Message-FIFO op takes FlushMu, so a full-queue enqueue while holding FlushMu cannot deadlock
// (INV6). stop=true means a Stop boundary (relabel the last message); force=true is the deadline degradation
// that finalizes even an INCOMPLETE last message. mode picks the enqueue path (S3/S4). Returns true if a render
// op was enqueued (false when nothing is renderable, or when a flushTry enqueue failed on a full queue).
func flushSession(bs *BotState, sessionID string, stop, force bool, mode flushDispatchMode) bool {
	ss := bs.Streams.Session(sessionID)
	ss.FlushMu.Lock()
	defer ss.FlushMu.Unlock()
	cfg, _ := config.LoadAppConfig()
	// p1: snapshot order + dirty-clear + read PositionedChunks under DataMu (no I/O here). Abort if reset.
	ss.DataMu.Lock()
	if ss.Closed {
		ss.DataMu.Unlock()
		return false
	}
	order := append([]string(nil), ss.Order...)
	lastIdx := len(order) - 1
	var jobs []flushJob
	for i, mid := range order {
		e := ss.Msgs[mid]
		isLast := i == lastIdx
		needRelabel := stop && isLast && !e.Relabeled
		needInterrupt := e.Interrupted && !e.InterruptRendered
		retry := e.PendingRender
		if e.Sealed && retry == nil && !needRelabel && !needInterrupt {
			continue
		}
		source, complete := e.AssembledText()
		if strings.TrimSpace(source) == "" {
			continue
		}
		finalize := complete || (force && isLast)
		intent := stores.StreamRenderIntent{
			Text: source, RichMax: cfg.RichMaxRunes, Finalize: finalize,
			Relabel: e.Relabeled || (needRelabel && finalize), Interrupt: e.Interrupted,
		}
		if retry != nil {
			intent.Finalize = intent.Finalize || retry.Finalize
			intent.Relabel = intent.Relabel || retry.Relabel
			intent.Interrupt = intent.Interrupt || retry.Interrupt
		}
		// The ticker renders whole paragraphs. A failed boundary flush may
		// already have delivered part of a longer body, so retry that body
		// when the next complete paragraph has yet to arrive.
		if mode == flushTry && !intent.Finalize && !needInterrupt {
			aligned, ok := alignToParagraph(source)
			if !ok || strings.TrimSpace(aligned) == "" || len(aligned) <= e.RenderedLen {
				if retry == nil {
					continue
				}
				if strings.HasPrefix(source, retry.Text) {
					aligned = retry.Text
				} else {
					aligned = source
				}
			}
			intent.Text = aligned
		}
		if retry != nil && intent.Text == retry.Text && intent.RichMax == retry.RichMax {
			intent.Header = retry.Header
		}
		e.Dirty = false
		e.LastFlush = time.Now()
		intent.AttemptedAt = e.LastFlush
		jobs = append(jobs, flushJob{
			e: e, mid: mid, source: source, complete: complete, intent: intent, positionedAtSnapshot: e.PositionedChunks,
		})
	}
	ss.DataMu.Unlock()
	if len(jobs) == 0 {
		return false
	}
	var compactID int64
	if entry, ok := bs.CompactTools.Get(sessionID); ok {
		compactID = entry.InternalID
	}

	// Freeze the header and page boundaries before predicting a new message.
	renderable := jobs[:0]
	for _, j := range jobs {
		pages, err := planStreamPages(bs, sessionID, j.e, &j.intent)
		if err != nil {
			recordStreamResult(ss, j, err)
			logger.Error(fmt.Sprintf("Stream page build failed: session=%s message_id=%s chat=%d: %v", sessionID, j.mid, j.e.ChatID, err))
			continue
		}
		j.pages = pages
		j.willSendBelow = len(pages) > j.positionedAtSnapshot
		renderable = append(renderable, j)
	}
	jobs = renderable
	if len(jobs) == 0 {
		return false
	}

	// Capture a predicted placement's pending edit at enqueue time. An
	// unexpected append on the FIFO may take the same group's edit if still
	// pending, even if G2 revealed the append only after editing an old page.
	var compactPending *stores.CompactEdit
	for _, j := range jobs {
		if j.willSendBelow {
			compactPending = bs.CompactTools.TakePendingFor(sessionID, compactID)
			break
		}
	}
	renderOp := func() error {
		if compactPending != nil {
			hooks.EditCompact(bs, sessionID, *compactPending, true)
		}
		checkedCompact := compactPending != nil
		beforeAppend := func() {
			if checkedCompact {
				return
			}
			checkedCompact = true
			if pending := bs.CompactTools.TakePendingFor(sessionID, compactID); pending != nil {
				hooks.EditCompact(bs, sessionID, *pending, true)
			}
		}
		for _, j := range jobs {
			ss.DataMu.Lock()
			live := !ss.Closed && ss.Msgs[j.mid] == j.e
			blocked := false
			if live {
				// An earlier delivery can fail after this batch was enqueued.
				for _, mid := range ss.Order {
					if mid == j.mid {
						break
					}
					earlier := ss.Msgs[mid]
					if earlier == nil || earlier.PendingRender == nil {
						continue
					}
					switch {
					case earlier.TurnID != "" && j.e.TurnID != "":
						blocked = earlier.TurnID == j.e.TurnID
					case earlier.PromptID != "" && j.e.PromptID != "":
						blocked = earlier.PromptID == j.e.PromptID
					default:
						// Use the order retained by Rotate when the IDs are inconclusive.
						blocked = true
					}
					if blocked {
						break
					}
				}
			}
			ss.DataMu.Unlock()
			if !live {
				continue
			}
			if blocked {
				recordStreamResult(ss, j, errors.New("preceding stream failed"))
				continue
			}
			appended := func(count int) {
				if count <= max(len(j.pages), j.positionedAtSnapshot) {
					return
				}
				current, exists := bs.CompactTools.Get(sessionID)
				sameGroup := (!exists && compactID == 0) || (exists && current.InternalID == compactID)
				ss.DataMu.Lock()
				if !ss.Closed && ss.Msgs[j.mid] == j.e && count > j.e.PositionedChunks {
					j.e.PositionedChunks = count
					ss.SendBelowSinceTool = ss.SendBelowSinceTool || sameGroup
				}
				ss.DataMu.Unlock()
			}
			err := renderStreamChunks(bs, sessionID, j, beforeAppend, appended)
			recordStreamResult(ss, j, err)
			if err != nil {
				logger.Error(fmt.Sprintf("Stream delivery failed: session=%s message_id=%s: %v", sessionID, j.mid, err))
			}
		}
		return nil
	}
	switch mode {
	case flushSync:
		bs.MessageQueue.Dispatch(sessionID, "msg:stream-render", renderOp)
	case flushTry:
		if !bs.MessageQueue.TryDispatchAsync(sessionID, "msg:stream-render", renderOp) {
			// Queue full (S4): re-mark the snapshotted entries Dirty under DataMu so the next tick retries;
			// Dirty dedups (a concurrent delta may also have set it). Never inline the render. NO p3 commit —
			// PositionedChunks/SendBelowSinceTool stay untouched so the retry recomputes willSendBelow against the
			// unchanged count (f25: a full-queue miss must never produce a false split).
			ss.DataMu.Lock()
			for i := range jobs {
				if e := ss.Msgs[jobs[i].mid]; e == jobs[i].e {
					e.Dirty = true
				}
			}
			ss.DataMu.Unlock()
			if compactPending != nil {
				bs.CompactTools.Retry(sessionID, compactPending.InternalID, time.Now())
			}
			return false
		}
	default: // flushAsync
		bs.MessageQueue.DispatchAsync(sessionID, "msg:stream-render", renderOp)
	}
	// p3 (f25): reached ONLY on a SUCCESSFUL enqueue (the flushTry full-queue miss returned above). For flushSync
	// the render already COMPLETED before this point, but FlushMu is held through p3, so no concurrent snapshot
	// can observe an intermediate placement state — the commit still happens exactly once, at (post-)enqueue,
	// totally ordered by FlushMu (B1: a later snapshot never re-splits).
	commitPositioned(ss, jobs)
	return true
}

// commitPositioned is flushSession p3 (f25): under DataMu, for each STILL-LIVE snapshotted job (revalidating
// ss.Closed / ss.Msgs[mid]==e exactly as the render op does, so a Rotate/EndSession between the p1 release and
// here leaves no stale commit or signal), record the predicted page count and placement signal. Keep any
// larger floor already observed by an unexpected append on the Message FIFO.
func commitPositioned(ss *stores.SessionStream, jobs []flushJob) {
	ss.DataMu.Lock()
	sendBelow := false
	for i := range jobs {
		j := &jobs[i]
		if ss.Closed || ss.Msgs[j.mid] != j.e {
			continue // entry rotated away / session closed between snapshot and commit (B2)
		}
		j.e.PositionedChunks = max(j.e.PositionedChunks, len(j.pages))
		j.e.RenderedLen = len(j.intent.Text) // F5 high-water: byte length of the body just committed for this entry
		if j.willSendBelow {
			sendBelow = true
		}
	}
	if sendBelow {
		ss.SendBelowSinceTool = true
	}
	ss.DataMu.Unlock()
}

// recordStreamResult commits terminal markers only after the delivery lands.
// Sealed may already be set by FinalizeLastWithText and survives a failure.
func recordStreamResult(ss *stores.SessionStream, j flushJob, err error) {
	ss.DataMu.Lock()
	defer ss.DataMu.Unlock()
	e := j.e
	if ss.Closed || ss.Msgs[j.mid] != e {
		return
	}
	// A later snapshot can fail its size check while this job is on the
	// FIFO. Keep that newer intent eligible for the next flush.
	if e.PendingRender != nil && e.PendingRender.AttemptedAt.After(j.intent.AttemptedAt) {
		return
	}
	var pending *telegram.PendingError
	if err != nil && !errors.As(err, &pending) {
		e.PendingRender = &j.intent
		e.Dirty = true
		return
	}
	if e.PendingRender != nil && e.LastFlush.Equal(j.intent.AttemptedAt) && e.Interrupted == j.intent.Interrupt {
		if source, complete := e.AssembledText(); source == j.source && complete == j.complete {
			e.Dirty = false
		}
	}
	e.PendingRender = nil
	if pending != nil {
		return
	}
	e.Sealed = e.Sealed || j.intent.Finalize
	e.Relabeled = e.Relabeled || j.intent.Relabel
	e.InterruptRendered = e.InterruptRendered || j.intent.Interrupt
}

// streamFlush is the Callbacks.StreamFlush implementation. S10 (no MD-waits): the Stop path NO LONGER drains
// (drainUntilComplete removed) — the terminal outcome was already decided on the Hook FIFO (register.go S10).
// It runs ONE SYNC stop render op (flushSession with stop=true, force=true) — the needRelabel snapshot
// exception (:195) relabels a ticker-SEALED-!Relabeled last entry 💬→✅, force-finalizes an INCOMPLETE last
// entry once, and renders nothing for a COMPLETE/already-relabeled/absent last entry — then TryClose falls
// back to MarkStopped so the turn is always closed. The stop parameter is always true at every call site;
// the non-stop branch is kept as a plain single async flush for any future non-terminal caller.
func streamFlush(bs *types.BotState, sessionID string, stop bool) {
	if !stop {
		flushSession(bs, sessionID, false, false, flushAsync)
		return
	}
	bs.Streams.MarkStopRequested(sessionID)
	// Single SYNC stop render op (force=true seals+relabels the last message once). No drain loop.
	flushSession(bs, sessionID, true, true, flushSync)
	if !bs.Streams.TryClose(sessionID) {
		bs.Streams.MarkStopped(sessionID)
	}
}

// streamFlushAwaitNewText is the Callbacks.StreamFlushAwaitNewText implementation: the AskUserQuestion
// boundary flush. f23 (boss-ordered restoration): restore the in-flight pre-question text wait that 10de4d8
// removed (drainForNewFinal 3s). A LITERAL sleep-poll of CompleteCount would SELF-STARVE now that
// MessageDisplay is processed on the SAME Hook FIFO as this send:pending job (S0): the worker runs jobs one
// at a time, so a blocking poll would starve the very pre-question MD it waits for. So, mirroring the S6 tool
// boundary, DRAIN the in-flight pre-question MD on THIS worker (DrainAndRunMatching + an event-driven wait)
// until a NEW text bubble completes (CompleteCount rises above the entry baseline) or the 3s budget elapses,
// then flush. Prompt-agnostic (faithful to the original drainForNewFinal) — any MessageDisplay before the next
// tool / turn-terminal is eligible. Runs in the send:pending Hook-FIFO job BEFORE the msg:ask-send question
// dispatch (pending.go), so the text renders before the question. The baseline is captured at entry, so a
// stale already-complete prior bubble does NOT satisfy it.
func streamFlushAwaitNewText(bs *types.BotState, sessionID string) {
	const askBudget = 3 * time.Second
	start := time.Now()
	deadline := start.Add(askBudget)
	baseline := bs.Streams.CompleteCount(sessionID)
	// eligible: any MessageDisplay arriving before the deadline (prompt-agnostic). boundary: the next tool /
	// turn-terminal, or anything past the deadline — the front-scan stops there so a later-turn MD is not drained.
	eligible := func(m stores.JobMeta) bool {
		return m.Event == "MessageDisplay" && !m.ArrivedAt.After(deadline)
	}
	boundary := func(m stores.JobMeta) bool {
		return m.Event == "PreToolUse" || m.Event == "Stop" || m.Event == "UserPromptSubmit" ||
			m.Event == "SessionEnd" || m.ArrivedAt.After(deadline)
	}
	// (a) drain any already-queued pre-question MD now (runs its handler on THIS worker -> appends the text).
	bs.SessionEvents.DrainAndRunMatching(sessionID, eligible, boundary)
	branch := "drained_new_final"
	// (b) if no NEW completed bubble yet, park (event-driven) until one completes (CompleteCount>baseline), a
	// boundary is queued, or the 3s budget. No floor (zero) — an already-queued boundary resolves immediately.
	if bs.Streams.CompleteCount(sessionID) <= baseline {
		branch = bs.SessionEvents.WaitForMatchOrDeadlineFloored(sessionID, "", eligible, boundary,
			func() bool { return bs.Streams.CompleteCount(sessionID) > baseline }, time.Time{}, deadline)
	}
	logger.Info(fmt.Sprintf("askq drain done: session=%s branch=%s elapsed_ms=%d baseline=%d budget_ms=%d",
		sessionID, branch, time.Since(start).Milliseconds(), baseline, askBudget.Milliseconds()))
	// (c) flush the pre-question text SYNC onto the Message FIFO BEFORE the msg:ask-send question dispatch, so
	// the text renders before the question (FIFO order preserved).
	flushSession(bs, sessionID, false, false, flushSync)
}

// flushStreamOp is the Callbacks.FlushStreamOp implementation: the plain NON-DRAINING pre-tool flush (S6).
// It just snapshots the stream and enqueues ONE async render op — NO drainUntilComplete (the S6 queue-
// lookahead already drained/waited for the pre-tool MessageDisplay on the Hook FIFO). No-op when nothing
// is renderable (flushSession returns without enqueuing on an empty/sealed snapshot).
func flushStreamOp(bs *types.BotState, sessionID string) {
	flushSession(bs, sessionID, false, false, flushAsync)
}

// compactEditWindow is the shortest time between two edits of one compact tool message: lines that arrive in
// between are collected and go out together in one edit.
const compactEditWindow = 5 * time.Second

// startStreamLoop is the background worker that throttle-flushes dirty sessions and edits dirty compact tool messages.
func startStreamLoop(ctx context.Context, bs *BotState) {
	ticker := time.NewTicker(200 * time.Millisecond)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			cfg, _ := config.LoadAppConfig()
			throttle := 1000 * time.Millisecond
			if cfg.StreamThrottleMs > 0 {
				throttle = time.Duration(cfg.StreamThrottleMs) * time.Millisecond
			}
			for _, sid := range bs.Streams.DueSessions(throttle) {
				// S4: NONBLOCKING ticker flush. flushSession snapshots under DataMu then enqueues ONE render op
				// onto the Message FIFO via TryDispatchAsync; on a full queue it re-marks the snapshot entries
				// Dirty under DataMu and returns false, so the next tick retries (Dirty dedups). It NEVER inlines
				// the render — a full session queue no longer stalls other sessions (MAJOR 3). Boundary flushes
				// keep the blocking Dispatch/DispatchAsync paths.
				flushSession(bs, sid, false, false, flushTry)
			}
			for sid, e := range bs.CompactTools.TakeDue(compactEditWindow) {
				// A compact tool message is edited at most once per window; a full queue marks it dirty again.
				if !bs.MessageQueue.TryDispatchAsync(sid, "msg:compact-edit", func() error { hooks.EditCompact(bs, sid, e, false); return nil }) {
					bs.CompactTools.Retry(sid, e.InternalID, time.Now())
				}
			}
			bs.Streams.SweepEnded(60 * time.Second)           // drop ended-session tombstones older than TTL
			bs.Streams.SweepPostToolArrived(30 * time.Second) // drop never-consumed PostToolUse (B2) signals
		}
	}
}

func planStreamPages(bs *BotState, sessionID string, e *stores.StreamEntry, intent *stores.StreamRenderIntent) ([]helpers.SourcePage, error) {
	if intent.Header.Event == "" {
		var info *stores.SessionInfo
		if bs.SessionState != nil {
			info = bs.SessionState.FindInfoByID(sessionID)
		}
		// Recovery and normal flushes share this bubble. Fill missing values only
		// from its own assistant record and never hold DataMu during file reads.
		ss := bs.Streams.Session(sessionID)
		ss.DataMu.Lock()
		runtime := e.Runtime
		resolveName := e.RenderedLen == 0 || runtime.Model == ""
		ss.DataMu.Unlock()
		if e.Backend == "cc" && info != nil && (runtime.Model == "" || runtime.Effort == "" || runtime.Speed == "") {
			assistant := helpers.ReadCCRuntime(info.TranscriptPath, sessionID, e.PromptID, e.MessageID)
			ss.DataMu.Lock()
			e.Runtime.Model = cmp.Or(e.Runtime.Model, assistant.Model)
			e.Runtime.Effort = cmp.Or(e.Runtime.Effort, assistant.Effort)
			e.Runtime.Speed = cmp.Or(e.Runtime.Speed, assistant.Speed)
			runtime = e.Runtime
			ss.DataMu.Unlock()
		}
		intent.Header = notify.NotificationData{
			Event:          "Message",
			Project:        e.Project,
			CWD:            e.CWD,
			TmuxTarget:     e.TmuxTarget,
			AgentName:      e.AgentName,
			Backend:        e.Backend,
			Runtime:        runtime,
			CLICommand:     helpers.GetPaneCLICommand(e.TmuxTarget),
			ContextUsedPct: -1,
		}
		var usage helpers.ContextUsage
		var ok bool
		if e.Backend == "cc" && resolveName {
			var name string
			usage, name, ok = helpers.ReadCCHeaderContext(sessionID, runtime.Model)
			ss.DataMu.Lock()
			if e.Runtime.Model == runtime.Model {
				e.Runtime.Model = name
			}
			intent.Header.Runtime.Model = e.Runtime.Model
			ss.DataMu.Unlock()
		} else {
			usage, ok = helpers.ReadSessionContextUsage(sessionID, info)
		}
		if ok {
			intent.Header.ContextUsedPct = int(usage.Percent)
			intent.Header.ContextUsedTokens = usage.UsedTokens
			intent.Header.ContextWindowSize = usage.WindowSize
		}
	}
	return buildStreamPages(intent, 0, 0, helpers.PageRich)
}

// Called after archive completion, before RunRecovery releases its claim.
func completeStatusOrStream(ctx context.Context, bs *BotState, p telegram.PendingSend) error {
	o := p.Owner
	switch o.Kind {
	case "busy":
		return completeBusy(ctx, bs, p)
	case "stop":
		return nil
	}
	return bs.MessageQueue.Dispatch(o.SessionID, "msg:stream-receipt", func() error {
		if o.Superseded {
			ready, err := bs.Bot.PreviewReady(ctx, p.RandomID)
			if err != nil {
				return err
			}
			if !ready {
				return errors.New("terminal pages pending")
			}
			return removeStreamPage(bs, stores.StreamPage{ChatID: p.ChatID, MessageID: p.MsgID, Legacy: !p.Payload.Rich})
		}
		ss := bs.Streams.Session(o.SessionID)
		ss.DataMu.Lock()
		e := ss.Msgs[o.MessageID]
		if ss.Closed || e == nil || !p.SameStream(telegram.PendingSend{ChatID: e.ChatID, TopicID: e.TopicID, Owner: streamOwner(o.SessionID, e)}) || o.Page < 0 || o.Page >= len(e.SentPages) || e.SentPages[o.Page].RandomID != p.RandomID {
			ss.DataMu.Unlock()
			return nil
		}
		page := &e.SentPages[o.Page]
		page.MessageID, page.RandomID, page.Legacy = p.MsgID, 0, !p.Payload.Rich
		if page.Legacy {
			page.Template = ""
		}
		if o.Kind == "final" {
			if e.PendingRender == nil {
				ready := true
				for _, page := range e.SentPages {
					ready = ready && page.MessageID > 0
				}
				if ready {
					e.Sealed, e.Relabeled = true, true
				}
			}
			ss.DataMu.Unlock()
			return nil
		}
		if ss.Stopped || ss.StopRequested || e.Relabeled || e.PendingRender != nil {
			ss.DataMu.Unlock()
			return nil
		}
		source, complete := e.AssembledText()
		j := flushJob{e: e, mid: o.MessageID, source: source, complete: complete, intent: stores.StreamRenderIntent{Text: source, Finalize: complete, Interrupt: e.Interrupted, AttemptedAt: time.Now()}}
		ss.DataMu.Unlock()
		cfg, _ := config.LoadAppConfig()
		j.intent.RichMax = cfg.RichMaxRunes
		var err error
		j.pages, err = planStreamPages(bs, o.SessionID, e, &j.intent)
		if err == nil {
			err = renderStreamChunks(bs, o.SessionID, j, func() {
				if pending := bs.CompactTools.TakePending(o.SessionID); pending != nil {
					hooks.EditCompact(bs, o.SessionID, *pending, true)
				}
			}, func(n int) {
				ss.DataMu.Lock()
				e.PositionedChunks = max(e.PositionedChunks, n)
				ss.SendBelowSinceTool = true
				ss.DataMu.Unlock()
			})
		}
		recordStreamResult(ss, j, err)
		return nil
	})
}
