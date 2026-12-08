package cmd

import (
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
	tele "gopkg.in/telebot.v3"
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

func buildStreamPages(intent stores.StreamRenderIntent, offset, prefix int, format helpers.PageFormat) ([]helpers.SourcePage, error) {
	return helpers.BuildSourcePagesFrom(intent.Text, offset, helpers.PageMarkdown, format, intent.RichMax,
		func(page helpers.SourcePage, number, total int) string {
			return streamPageText(intent, page, prefix+number, prefix+total)
		})
}

// renderStreamChunks advances the actual continuation chain on the Message FIFO.
// A rejected page leaves its previous coordinates intact and stops this delivery.
func renderStreamChunks(bs *BotState, sessionID string, j flushJob, beforeAppend func(), appended func(int)) error {
	e := j.e
	chat := &tele.Chat{ID: e.ChatID}
	if n := len(e.SentPages); n > 0 {
		chat.ID = e.SentPages[n-1].ChatID
	}
	pages, intent := j.pages, j.intent
	format := helpers.PageRich
	i := 0
	for len(pages) > 0 {
		page := pages[0]
		editing := i < len(e.SentPages)
		var previous stores.StreamPage
		if editing {
			previous = e.SentPages[i]
		}
		sameRange := editing && previous.Start == page.Start && previous.End == page.End
		legacy, text := format == helpers.PageLegacy || previous.Legacy, page.HTML
		if sameRange && !legacy && previous.Template == text {
			i++
			pages = pages[1:]
			continue
		}
		var alternate string
		if format == helpers.PageRich {
			body, err := helpers.RenderSourceRange(intent.Text, helpers.PageMarkdown, helpers.PageLegacy, page.Start, page.End)
			if err != nil {
				return err
			}
			alternate = streamPageText(intent, helpers.SourcePage{End: page.End, HTML: body}, i+1, i+len(pages))
			if legacy {
				text = alternate
			}
		}
		if sameRange && previous.Legacy == legacy && previous.Template == text {
			i++
			pages = pages[1:]
			continue
		}

		if !editing {
			beforeAppend()
		}
		msg := &tele.Message{ID: previous.MessageID, Chat: &tele.Chat{ID: previous.ChatID}}
		var (
			sent     *tele.Message
			delivery helpers.RichDelivery
			err      error
		)
		switch {
		case legacy:
			err = helpers.CheckLegacyPageHTML(text)
			if err == nil {
				if editing {
					_, err = helpers.RetryEdit(bs.Bot, msg, text, tele.ModeHTML)
				} else {
					sent, err = helpers.RetrySend(bs.Bot, chat, text, &tele.SendOptions{ThreadID: e.TopicID, ParseMode: tele.ModeHTML})
				}
				delivery = helpers.RichDelivery{HTML: text, Legacy: true}
			}
		case editing:
			_, err = helpers.RetryEditRich(bs.Bot, msg, text, helpers.RichSendOpts{
				LegacyHTML: alternate, CCMessageID: e.MessageID, Delivery: &delivery,
			})
		default:
			sent, err = helpers.RetrySendRich(bs.Bot, chat, text, helpers.RichSendOpts{
				TopicID: e.TopicID, LegacyHTML: alternate, CCMessageID: e.MessageID, Delivery: &delivery,
			})
		}
		if errors.Is(err, helpers.ErrLegacyPageLimit) && format == helpers.PageRich {
			format = helpers.PageLegacy
			pages, err = buildStreamPages(intent, page.Start, i, format)
			if err == nil {
				continue
			}
			intent.Header.ClearOptionalMetadata()
			pages, err = buildStreamPages(intent, page.Start, i, format)
			if err == nil {
				continue
			}
		}
		if err != nil {
			return fmt.Errorf("chunk %d: %w", i, err)
		}
		if !editing && (sent == nil || sent.ID == 0) {
			return fmt.Errorf("chunk %d: send returned no message ID", i)
		}
		if delivery.Legacy && !legacy {
			text = alternate
		}
		actual := stores.StreamPage{Start: page.Start, End: page.End, Legacy: delivery.Legacy, Template: text}
		action := "edit"
		if editing {
			actual.ChatID, actual.MessageID = previous.ChatID, previous.MessageID
			e.SentPages[i] = actual
		} else {
			action = "send"
			actual.ChatID, actual.MessageID = helpers.MessageChatID(sent, chat), sent.ID
			chat.ID = actual.ChatID
			e.SentPages = append(e.SentPages, actual)
			appended(len(e.SentPages))
		}
		if delivery.HTML != "" {
			logger.Debug(fmt.Sprintf("Stream %s: msg_id=%d message_id=%s turn_id=%s chunk=%d final=%v fmt=%s full_text:\n%s",
				action, actual.MessageID, e.MessageID, e.TurnID, i, intent.Relabel && page.End == len(intent.Text),
				streamFormat(actual.Legacy), delivery.HTML))
		}
		i++
		pages = pages[1:]
	}

	// Stop can replace a longer partial response. Remove surplus messages only
	// after the actual final page was accepted, keeping failed removals for retry.
	for chunk := i; i < len(e.SentPages); chunk++ {
		old := e.SentPages[i]
		msg := &tele.Message{ID: old.MessageID, Chat: &tele.Chat{ID: old.ChatID}}
		if err := bs.Bot.Delete(msg); err != nil {
			const obsolete = "<i>(obsolete)</i>"
			delivery := helpers.RichDelivery{Legacy: old.Legacy}
			var replaceErr error
			if old.Legacy {
				_, replaceErr = helpers.RetryEdit(bs.Bot, msg, obsolete, tele.ModeHTML)
			} else {
				_, replaceErr = helpers.RetryEditRich(bs.Bot, msg, obsolete, helpers.RichSendOpts{
					LegacyHTML: obsolete, Delivery: &delivery,
				})
			}
			if replaceErr != nil {
				return fmt.Errorf("remove surplus msg_id=%d: delete: %w, replace: %w", old.MessageID, err, replaceErr)
			}
			old.Legacy = delivery.Legacy
		}
		logger.Info(fmt.Sprintf("Stream surplus removed: msg_id=%d message_id=%s chunk=%d fmt=%s",
			old.MessageID, e.MessageID, chunk, streamFormat(old.Legacy)))
		e.SentPages = append(e.SentPages[:i], e.SentPages[i+1:]...)
	}
	if intent.Relabel && len(e.SentPages) > 0 {
		logger.Info(fmt.Sprintf("Stream relabel ✅: last_msg_id=%d message_id=%s session=%s",
			e.SentPages[len(e.SentPages)-1].MessageID, e.MessageID, sessionID))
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
		if j.intent.Header.Event == "" {
			var info *stores.SessionInfo
			if bs.SessionState != nil {
				info = bs.SessionState.FindInfoByID(sessionID)
			}
			j.intent.Header = notify.NotificationData{
				Event:          "Message",
				Project:        j.e.Project,
				CWD:            j.e.CWD,
				TmuxTarget:     j.e.TmuxTarget,
				AgentName:      j.e.AgentName,
				Backend:        j.e.Backend,
				CLICommand:     helpers.GetPaneCLICommand(j.e.TmuxTarget),
				ContextUsedPct: -1,
			}
			if usage, ok := helpers.ReadSessionContextUsage(sessionID, info); ok {
				j.intent.Header.ContextUsedPct = int(usage.Percent)
				j.intent.Header.ContextUsedTokens = usage.UsedTokens
				j.intent.Header.ContextWindowSize = usage.WindowSize
			}
		}
		pages, err := buildStreamPages(j.intent, 0, 0, helpers.PageRich)
		if err != nil {
			j.intent.Header.ClearOptionalMetadata()
			pages, err = buildStreamPages(j.intent, 0, 0, helpers.PageRich)
		}
		if err != nil {
			recordStreamResult(ss, j, false)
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
				recordStreamResult(ss, j, false)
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
			recordStreamResult(ss, j, err == nil)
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
func recordStreamResult(ss *stores.SessionStream, j flushJob, delivered bool) {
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
	if !delivered {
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
