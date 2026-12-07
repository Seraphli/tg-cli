package helpers

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/Seraphli/tg-cli/cmd/stores"
	"github.com/Seraphli/tg-cli/internal/config"
	"github.com/Seraphli/tg-cli/internal/injector"
	"github.com/Seraphli/tg-cli/internal/logger"
	"github.com/Seraphli/tg-cli/internal/markdown"
	tele "gopkg.in/telebot.v3"
)

// ErrInjectNotConfirmed is returned when inject confirmation fails (CapturePane miss + channel timeout).
var ErrInjectNotConfirmed = fmt.Errorf("inject not confirmed")

// DoRespondAsk responds to AskUserQuestion: resolve via ResolveIfUnresolved + EditOrDefer.
// Uses the snapshot of the resolved action card.
// EditFunc uses PendingMsgStore-provided msgID and chatID parameters.
func DoRespondAsk(
	bot *tele.Bot,
	pendingWait *stores.PendingWaitStore,
	reactionTracker *stores.ReactionTrackerStore,
	pendingMsgStore *stores.PendingMsgStore,
	snap stores.EntrySnapshot,
	answers map[string]string,
	frozenLabel string,
) error {
	uuid, msgID := snap.UUID, snap.MsgID
	waitEntry, wok := pendingWait.Get(uuid)
	if !wok {
		cleanupAskState(bot, pendingWait, msgID, uuid, "wait entry missing")
		return fmt.Errorf("hook dead (stale pending)")
	}
	ccOutput := BuildAskCCOutput(waitEntry.Payload, answers)
	// Pre-build frozen markup before CAS using snap.Questions
	var frozenMarkup *tele.ReplyMarkup
	if len(snap.Questions) > 0 {
		frozenMarkup = BuildFrozenMarkup(snap.Questions, frozenLabel, snap.MsgText)
		reactionTracker.RecordPending(bot, snap.TmuxTarget, snap.ChatID, msgID)
	}
	won, _, _ := pendingWait.ResolveIfUnresolved(uuid, stores.WaitEvent{
		Type:   "answer",
		Output: ccOutput,
	})
	if !won {
		return nil
	}
	if frozenMarkup != nil && pendingMsgStore != nil {
		capturedMarkup := frozenMarkup
		capturedLabel := frozenLabel
		pendingMsgStore.EditOrDefer(uuid, func(eID int, chatID int64, _ string, _ int) {
			editMsg := &tele.Message{ID: eID, Chat: &tele.Chat{ID: chatID}}
			_, err := RetryEdit(bot, editMsg, capturedMarkup)
			if err != nil {
				logger.Error(fmt.Sprintf("DoRespondAsk: EDIT failed msg_id=%d label=%s err=%v", eID, capturedLabel, err))
			} else {
				logger.Info(fmt.Sprintf("DoRespondAsk: EDIT completed msg_id=%d label=%s", eID, capturedLabel))
			}
		})
	} else if frozenMarkup != nil {
		// Fallback: direct edit using snap coordinates
		editMsg := &tele.Message{ID: snap.MsgID, Chat: &tele.Chat{ID: snap.ChatID}}
		RetryEdit(bot, editMsg, frozenMarkup)
	}
	logger.Info(fmt.Sprintf("AskUserQuestion responded: msg_id=%d uuid=%s answers=%v", msgID, uuid, answers))
	return nil
}

// DoCancelAsk cancels an AskUserQuestion: ResolveIfUnresolved + ESC + EditOrDefer.
// Uses the snapshot of the resolved action card.
// EditFunc uses PendingMsgStore-provided msgID and chatID parameters.
func DoCancelAsk(
	bot *tele.Bot,
	pendingWait *stores.PendingWaitStore,
	pendingMsgStore *stores.PendingMsgStore,
	snap stores.EntrySnapshot,
) string {
	uuid, msgID := snap.UUID, snap.MsgID
	// Pre-build frozen markup before CAS using snap.Questions
	var frozenMarkup *tele.ReplyMarkup
	if len(snap.Questions) > 0 {
		frozenMarkup = BuildFrozenMarkup(snap.Questions, "❌ Cancelled", snap.MsgText)
		if snap.TmuxTarget != "" {
			if target, err := injector.ParseTarget(snap.TmuxTarget); err == nil {
				injector.SendKeys(target, "Escape")
			}
		} else if target, err := ExtractTmuxTargetFromText(snap.MsgText); err == nil {
			injector.SendKeys(*target, "Escape")
		}
	}
	won, _, _ := pendingWait.ResolveIfUnresolved(uuid, stores.WaitEvent{Type: "cancel"})
	if won && frozenMarkup != nil {
		if pendingMsgStore != nil {
			capturedMarkup := frozenMarkup
			pendingMsgStore.EditOrDefer(uuid, func(eID int, eChatID int64, _ string, _ int) {
				editMsg := &tele.Message{ID: eID, Chat: &tele.Chat{ID: eChatID}}
				_, err := RetryEdit(bot, editMsg, capturedMarkup)
				if err != nil {
					logger.Error(fmt.Sprintf("DoCancelAsk: EDIT failed msg_id=%d err=%v", eID, err))
				} else {
					logger.Info(fmt.Sprintf("DoCancelAsk: EDIT completed msg_id=%d", eID))
				}
			})
		} else {
			editMsg := &tele.Message{ID: snap.MsgID, Chat: &tele.Chat{ID: snap.ChatID}}
			RetryEdit(bot, editMsg, frozenMarkup)
		}
	}
	logger.Info(fmt.Sprintf("AskUserQuestion cancelled: msg_id=%d uuid=%s", msgID, uuid))
	return uuid
}

// DoChatAsk handles chat mode for AskUserQuestion: ResolveIfUnresolved + EditOrDefer.
// Uses the snapshot of the resolved action card.
// EditFunc uses PendingMsgStore-provided msgID and chatID parameters.
func DoChatAsk(
	bot *tele.Bot,
	pendingWait *stores.PendingWaitStore,
	reactionTracker *stores.ReactionTrackerStore,
	pendingMsgStore *stores.PendingMsgStore,
	snap stores.EntrySnapshot,
) error {
	uuid, msgID := snap.UUID, snap.MsgID
	waitEntry, wok := pendingWait.Get(uuid)
	if !wok {
		cleanupAskState(bot, pendingWait, msgID, uuid, "wait entry missing on chat button")
		return fmt.Errorf("question expired")
	}
	answers := map[string]string{"__chat": "true"}
	ccOutput := BuildAskCCOutput(waitEntry.Payload, answers)
	// Pre-build frozen markup before CAS using snap.Questions
	var frozenMarkup *tele.ReplyMarkup
	if len(snap.Questions) > 0 {
		frozenMarkup = BuildFrozenMarkup(snap.Questions, "💬 Chat mode selected", snap.MsgText)
		reactionTracker.RecordPending(bot, snap.TmuxTarget, snap.ChatID, msgID)
	}
	won, _, _ := pendingWait.ResolveIfUnresolved(uuid, stores.WaitEvent{
		Type:   "answer",
		Output: ccOutput,
	})
	if !won {
		return nil
	}
	if frozenMarkup != nil && pendingMsgStore != nil {
		capturedMarkup := frozenMarkup
		pendingMsgStore.EditOrDefer(uuid, func(eID int, chatID int64, _ string, _ int) {
			editMsg := &tele.Message{ID: eID, Chat: &tele.Chat{ID: chatID}}
			_, err := RetryEdit(bot, editMsg, capturedMarkup)
			if err != nil {
				logger.Error(fmt.Sprintf("DoChatAsk: EDIT failed msg_id=%d err=%v", eID, err))
			} else {
				logger.Info(fmt.Sprintf("DoChatAsk: EDIT completed msg_id=%d", eID))
			}
		})
	} else if frozenMarkup != nil {
		// Fallback: direct edit using snap coordinates
		editMsg := &tele.Message{ID: snap.MsgID, Chat: &tele.Chat{ID: snap.ChatID}}
		RetryEdit(bot, editMsg, frozenMarkup)
	}
	logger.Info(fmt.Sprintf("AskUserQuestion chat mode: msg_id=%d uuid=%s", msgID, uuid))
	return nil
}

// CheckSessionAlive checks if a tmux session still exists; calls cleanDead if dead.
func CheckSessionAlive(tmuxTarget string, cleanDead func(string)) bool {
	target, err := injector.ParseTarget(tmuxTarget)
	if err != nil {
		return false
	}
	if injector.SessionExists(target) {
		return true
	}
	cleanDead(tmuxTarget)
	return false
}

// SafeInjectTextParams holds all parameters for SafeInjectText to avoid a large arg list.
type SafeInjectTextParams struct {
	Bot              *tele.Bot
	PendingWait      *stores.PendingWaitStore
	InjectQueue      *stores.InjectQueueStore
	InjectConfirm    *stores.InjectConfirmStore
	StopCooldown     *stores.StopCooldownStore
	ReactionTracker  *stores.ReactionTrackerStore
	SessionState     *stores.SessionStateStore
	HookRunning      *stores.HookRunningStateStore
	HookSessionLocks *sync.Map
	SessionEvents    *stores.SessionEventStore
	PendingMsgStore  *stores.PendingMsgStore // Deferred EDIT after AskQ answer
	ResolveChat      func(string) (*tele.Chat, string, int)
	FormatPaneID     func(string) string
	Force            bool   // Skip busy check — used by flushInjectQueue
	AltSnippet       string // Alternative snippet for CapturePane (e.g. "[Image" for image inject)
	// AwaitAskQReady, when set, makes the phase-1 state check BOUNDED-WAIT (R1) for the PendingWait
	// AskUserQuestion snapshot to appear before deciding. PendingWait registers in /pending/connect (NOT
	// the PreToolUse hook), so at AskQ-custom-reply routing time the entry may not exist yet. Used only by
	// the event-driven inject-queue router in AskQ-custom-reply mode.
	AwaitAskQReady bool
	// InjectDiag, if set, captures the pane immediately before/after the Enter keypress on the
	// direct-inject path (flush only) for diagnostics. phase is "before-enter"/"after-enter".
	InjectDiag func(phase, pane string)
	// Requeued, when non-nil, is set to true if phase1 re-queued the text (CC busy or PermissionRequest
	// pending) instead of injecting/answering. Lets a caller (deliverInjectQueue) log/notify accurately
	// rather than reporting a re-queue as "Injected". Nil for callers that do not care.
	Requeued *bool
	// RequeueItems contains the current group and all later original items of a flush. If phase1 queues
	// again, restore them ahead of newer arrivals without losing their message receipts or timestamps.
	RequeueItems []stores.InjectItem
	// AskAnswered, when non-nil, is set to true when the text answered a pending AskUserQuestion instead of
	// being injected (deliverInjectQueue starts no hold after such a group).
	AskAnswered *bool
	// Media, when non-nil, is the picture/file message whose first path is the text being injected: when phase1 re-queues
	// (CC busy or a PermissionRequest pending) it queues this whole item (paths and text) instead of the path alone. Set by InjectPaths.
	Media *stores.InjectItem
	// Receipt belongs to this Telegram text message, independently of the target's hook reaction tracker.
	Receipt *stores.ReactionEntry
}

// queueItem is what phase1 puts in the inject queue when it re-queues text: the whole media item when p.Media is set, else the text.
func (p SafeInjectTextParams) queueItem(text string, chatID int64, topicID int) stores.InjectItem {
	if p.Media == nil {
		return stores.InjectItem{Text: text, Receipt: p.Receipt, ChatID: chatID, TopicID: topicID}
	}
	item := *p.Media
	item.ChatID, item.TopicID = chatID, topicID
	return item
}

// injectResult carries the outcome of safeInjectPhase1 to safeInjectPhase2.
type injectResult struct {
	err           error
	ch            chan bool
	confirmType   string // "askq", "prompt", "codex_slash", "pi_slash", "agy", "agy_manual", ""
	shouldSubmit  bool
	captureTarget injector.TmuxTarget
	snippet       string
	altSnippet    string
	submitted     bool // f29 C: codex_slash — the phase1 transaction pressed Enter (composer confirmed)
}

// IsSlashText is the backend-free text rule of a slash command. Source-faithful to the codex 0.144.x slash
// grammar (codex-rs tui/src/bottom_pane/prompt_args.rs parse_slash_name + tui/src/slash_input.rs
// validate_submission/inline_command) — pi's interactive-mode.js uses the same `if (text === "/x")` shape:
// the input must LITERALLY start with "/" (space-led input is ordinary text — no trimming), the first
// whitespace-delimited token must name a non-empty command (a bare "/" is None), and the name itself may not
// contain "/" — which excludes multi-slash file paths like /tmp/x.jpg. Root-path single-slash image paths
// (/image.jpg) still pass this text predicate and are excluded at the gate by localSlashGate's AltSnippet
// image bypass. deliverInjectQueue uses it for every backend: a slash command is injected alone.
func IsSlashText(text string) bool {
	if !strings.HasPrefix(text, "/") {
		return false
	}
	token := strings.Fields(text)[0]
	return len(token) > 1 && !strings.Contains(token[1:], "/")
}

// IsAGYCompactCommand reports whether text starts with the AGY /compact command.
func IsAGYCompactCommand(text string) bool {
	if !strings.HasPrefix(text, "/compact") {
		return false
	}
	return strings.Fields(text)[0] == "/compact"
}

// isLocalSlash reports whether text is a LOCAL slash-command — a built-in that its backend intercepts BEFORE
// prompt() (so NO UserPromptSubmit is emitted), which is the scope of the inject-confirmation transaction;
// every other case keeps the existing UPS/capture path. Both codex and pi intercept their built-ins this
// way, so the same text grammar (IsSlashText) admits both.
func isLocalSlash(backend, text string) bool {
	return (backend == "codex" || backend == "pi") && IsSlashText(text)
}

// localSlashGate decides whether the local-slash inject-confirmation transaction runs for an inject. Image
// injects are bypassed unconditionally: AltSnippet is set ONLY by the image-inject path (messages.go,
// "[Image"), and a valid pasted image path renders as an attachment chip — the composer never shows the
// pasted text, so compose-confirm could never match and the transaction would always veto with a false
// ErrInjectNotConfirmed (the attempt-5 codex phase14 regression). A root-path image like /image.jpg is a
// legal single-slash token the text predicate alone cannot exclude, hence this explicit bypass.
func localSlashGate(backend, text, altSnippet string) bool {
	return altSnippet == "" && isLocalSlash(backend, text)
}

// codexComposerHasText reports whether the codex composer (a line led by the "›" prompt char) currently
// shows our pasted snippet — the compose-confirm predicate for the f29 C codex-slash transaction. Scans
// bottom-up so the live composer line (nearest the bottom) is matched, mirroring the phase2 prompt scan.
func codexComposerHasText(pane, snippet string) bool {
	lines := strings.Split(pane, "\n")
	for i := len(lines) - 1; i >= 0; i-- {
		raw := strings.TrimRight(lines[i], " \t")
		j := strings.Index(raw, "›")
		if j < 0 {
			continue
		}
		after := strings.TrimLeft(raw[j+len("›"):], " \xc2\xa0")
		if after != "" && strings.Contains(after, snippet) {
			return true
		}
	}
	return false
}

// piComposerHasText reports whether pi's composer currently shows our pasted snippet — the compose-confirm
// predicate for the pi local-slash transaction. Unlike codex, pi's composer has NO prompt glyph; it is the
// bare line(s) between the LAST TWO full-width rule lines in the pane. Scan bottom-up, take the last two
// "rule" lines (a line that is ENTIRELY "─" after trimming — nothing else), and the composer is the region
// between them; return true iff a between-rules line contains the snippet.
//
// SAFETY — read carefully, do NOT "improve" this into a whole-pane scan: the composer is the BOTTOM-MOST
// bordered region — below it there are only the cwd line and the status line, with NO rules between. The
// safety does NOT come from "only the composer draws rules" (that is false): DynamicBorder.render() =
// "─".repeat(width) is also used by bash-execution boxes AND every *-selector dialog, and pi's markdown
// renderer draws a bare "─" rule for an <hr> too — all of those render ABOVE the composer, so POSITION
// (last-two, bottom-up) is the ONLY discriminator. Markdown tables (┌─┬─┐ / ├─┼─┤) and latex rules
// (space-padded) contain other characters and are excluded by the entirely-"─" matcher. If fewer than two
// rule lines are present, treat as NOT confirmed (veto) — that covers the dialog-open / alt-screen states
// where the composer is not present.
func piComposerHasText(pane, snippet string) bool {
	lines := strings.Split(pane, "\n")
	var ruleIdx []int
	for i := len(lines) - 1; i >= 0; i-- {
		trimmed := strings.Trim(lines[i], " \t ")
		if trimmed != "" && strings.Trim(trimmed, "─") == "" {
			ruleIdx = append(ruleIdx, i)
			if len(ruleIdx) == 2 {
				break
			}
		}
	}
	if len(ruleIdx) < 2 {
		return false // veto: composer not present (dialog/alt-screen) or fewer than two rules
	}
	lower, upper := ruleIdx[0], ruleIdx[1] // ruleIdx[0] is the bottom-most rule (larger index)
	for i := upper + 1; i < lower; i++ {
		if strings.Contains(lines[i], snippet) {
			return true
		}
	}
	return false
}

// piCaptureConfirms reports whether pi's composer holds our injected content — the compose-confirm
// predicate for a pi inject on the general (non-slash) path. It checks BOTH snippet and altSnippet because
// pi renders a pasted image/file as the LITERAL PATH in its composer (the boss's ToAPI-reg.zip case), NOT a
// "[Image …]" chip; altSnippet ("[Image") is a CC-ism carried in by the image-inject path (messages.go).
// Matching either rendering is robust; the between-rules glyph-less scan is delegated to piComposerHasText.
// The altSnippet != "" guard matters: piComposerHasText(pane, "") matches every line, so an empty altSnippet
// must never be treated as present.
func piCaptureConfirms(pane, snippet, altSnippet string) bool {
	return piComposerHasText(pane, snippet) || (altSnippet != "" && piComposerHasText(pane, altSnippet))
}

// NotifyQueued updates the preview of the target's current queue in the requested topic.
func NotifyQueued(bot *tele.Bot, iq *stores.InjectQueueStore, chat *tele.Chat, topicID int, tmuxTarget, pane string) {
	notifyQueued(bot, iq, chat, topicID, tmuxTarget, pane, "")
}

func notifyQueued(bot *tele.Bot, iq *stores.InjectQueueStore, chat *tele.Chat, topicID int, tmuxTarget, pane, status string) {
	texts, injectID, notice := iq.Preview(tmuxTarget)
	if len(texts) == 0 {
		return
	}
	sameTopic := notice.MsgID != 0 && notice.ChatID == chat.ID && notice.TopicID == topicID
	head := fmt.Sprintf("⏳ Queued [%s] (%d)\n📟 %s%s", injectID, len(texts), markdown.EscapeHTML(pane), status)
	source := []rune(strings.Join(texts, "\n"))
	legacy, err := fitQueuePreview(head, source, len(texts), CheckLegacyPageHTML)
	if err != nil {
		logger.Error(fmt.Sprintf("notifyQueued: [%s] preview failed: %v", injectID, err))
		return
	}
	useLegacy := sameTopic && notice.Legacy
	var rich string
	if !useLegacy {
		cfg, _ := config.LoadAppConfig()
		rich, err = fitQueuePreview(head, source, len(texts), func(html string) error {
			return CheckRichPageHTML(html, cfg.RichMaxRunes)
		})
		useLegacy = err != nil
	}
	var sent *tele.Message
	var delivery RichDelivery
	if sameTopic {
		msg := &tele.Message{ID: notice.MsgID, Chat: chat}
		if useLegacy {
			sent, err = RetryEdit(bot, msg, legacy, tele.ModeHTML)
		} else {
			sent, err = RetryEditRich(bot, msg, rich, RichSendOpts{LegacyHTML: legacy, Delivery: &delivery})
		}
	} else if useLegacy {
		sent, err = RetrySend(bot, chat, legacy, &tele.SendOptions{ThreadID: topicID, ParseMode: tele.ModeHTML})
	} else {
		sent, err = RetrySendRich(bot, chat, rich, RichSendOpts{TopicID: topicID, LegacyHTML: legacy, Delivery: &delivery})
	}
	if err != nil {
		logger.Error(fmt.Sprintf("notifyQueued: [%s] preview failed: %v", injectID, err))
		return
	}
	if useLegacy && sent != nil {
		delivery = RichDelivery{Legacy: true, HTML: legacy}
	}
	if sameTopic && delivery.HTML != "" {
		notice.Legacy = delivery.Legacy
		iq.SetNotifyMsg(tmuxTarget, injectID, notice)
	} else if !sameTopic && sent != nil && sent.ID > 0 {
		if sent.ThreadID > 0 {
			topicID = sent.ThreadID
		}
		iq.SetNotifyMsg(tmuxTarget, injectID, stores.InjectQueueNotice{
			ChatID: MessageChatID(sent, chat), TopicID: topicID, MsgID: sent.ID, Legacy: delivery.Legacy,
		})
	}
}

// fitQueuePreview preserves the original rune cap and truncation marker,
// checking the final wrapper with the budget for the requested format.
func fitQueuePreview(head string, source []rune, count int, check func(string) error) (string, error) {
	build := func(limit int) string {
		return head + "\n──────\n" + markdown.EscapeHTML(truncateQueueTexts(source, count, limit)) + "\n──────"
	}
	maxRunes := min(len(source), 3500)
	html := build(maxRunes)
	if err := check(html); err == nil {
		return html, nil
	}
	firstTooLong := sort.Search(maxRunes, func(limit int) bool {
		return check(build(limit)) != nil
	})
	html = build(max(0, firstTooLong-1))
	return html, check(html)
}

// SafeInjectText checks for pending AskUserQuestion/PermissionRequest on the target pane.
// If AskUserQuestion is pending, answers it with the text and returns. Otherwise injects text directly.
// Phase1 runs inside Dispatch (state check + inject); phase2 runs outside (CapturePane + confirmation wait).
func SafeInjectText(p SafeInjectTextParams, tmuxTarget string, text string, submit ...bool) error {
	if p.SessionEvents != nil {
		sid, _ := p.SessionState.FindByTarget(tmuxTarget)
		if sid != "" {
			saved := p.SessionEvents
			p.SessionEvents = nil
			var res injectResult
			dispatchErr := saved.Dispatch(sid, "inject:safe", func() error {
				res = safeInjectPhase1(p, tmuxTarget, text, submit...)
				return nil
			})
			if dispatchErr != nil {
				return dispatchErr
			}
			if res.err != nil {
				return res.err
			}
			if res.confirmType != "" {
				return safeInjectPhase2(p, tmuxTarget, res)
			}
			return nil
		}
	}
	res := safeInjectPhase1(p, tmuxTarget, text, submit...)
	if res.err != nil {
		return res.err
	}
	if res.confirmType != "" {
		return safeInjectPhase2(p, tmuxTarget, res)
	}
	return nil
}

// InjectPaths injects the files at paths (not empty) and text as ONE input message: Ctrl-U, a paste of the first path,
// a paste of " "+path for every further path (cc and codex glue two pasted non-image paths without a separator, so the
// leading space), a paste of "\n"+text, then Enter once (right after the last path when there is no text). When the
// session is busy or a PermissionRequest is pending nothing is pasted: SafeInjectText queues the whole message as one
// media item (p.Media) and sets *p.Requeued.
func InjectPaths(p SafeInjectTextParams, tmuxTarget string, item stores.InjectItem) error {
	paths, text := item.Paths, item.Text
	if len(paths) == 0 {
		return SafeInjectText(p, tmuxTarget, text)
	}
	if p.Requeued == nil {
		p.Requeued = new(bool)
	}
	p.Media = &item
	if IsAGYTarget(p.SessionState, tmuxTarget) {
		return SafeInjectText(p, tmuxTarget, text)
	}
	p.AltSnippet = "[Image"
	if err := SafeInjectText(p, tmuxTarget, paths[0], len(paths) == 1 && text == ""); err != nil || *p.Requeued {
		return err
	}
	target, err := injector.ParseTarget(tmuxTarget)
	if err != nil {
		return fmt.Errorf("parse target: %w", err)
	}
	for i, path := range paths[1:] {
		if err := injector.InjectTextAppend(target, " "+path, text == "" && i == len(paths)-2); err != nil {
			return err
		}
	}
	if text == "" {
		return nil
	}
	time.Sleep(500 * time.Millisecond)
	return injector.InjectTextAppend(target, "\n"+text)
}

// truncateQueueTexts truncates joined queue text to maxRunes if needed.
// Appends a truncation marker showing item count when truncated.
func truncateQueueTexts(text []rune, count, maxRunes int) string {
	if len(text) <= maxRunes {
		return string(text)
	}
	return string(text[:maxRunes]) + fmt.Sprintf("\n… (%d items, truncated)", count)
}

// safeInjectPhase1 handles state check + inject/answer/queue.
// Returns injectResult; confirmation wait and CapturePane are deferred to safeInjectPhase2.
func safeInjectPhase1(p SafeInjectTextParams, tmuxTarget string, text string, submit ...bool) injectResult {
	// Acquire per-session lock to serialize with hook processing
	// Lock covers state check + injection only; released before CapturePane and confirmation wait
	var sessionMu *sync.Mutex
	if p.HookSessionLocks != nil && p.SessionState != nil {
		if sid, found := p.SessionState.FindByTarget(tmuxTarget); found && sid != "" {
			v, _ := p.HookSessionLocks.LoadOrStore(sid, &sync.Mutex{})
			sessionMu = v.(*sync.Mutex)
			sessionMu.Lock()
		}
	}
	target, err := injector.ParseTarget(tmuxTarget)
	if err != nil {
		if sessionMu != nil {
			sessionMu.Unlock()
		}
		return injectResult{err: err}
	}
	agy := IsAGYTarget(p.SessionState, tmuxTarget)
	shouldSubmit := len(submit) == 0 || submit[0]
	agyCompact := agy && shouldSubmit && p.Media == nil && IsAGYCompactCommand(text)
	// R1 (AskQ handshake): the AskQ-custom-reply router routes on PreToolUse(AskUserQuestion), but the
	// PendingWait AskQ entry registers in /pending/connect — it may not exist yet. Bounded-wait (up to 3s)
	// for the AskQ snapshot to appear before the state check below, so we do not fall through to a direct
	// inject that races the picker. If a non-AskQ (PermissionRequest) entry appears first, stop waiting —
	// the permission guard below keeps the queue. Polling releases the session lock so /pending/connect
	// (which needs the same lock via hook processing) is not blocked.
	if p.AwaitAskQReady {
		waitDeadline := time.Now().Add(3 * time.Second)
		for time.Now().Before(waitDeadline) {
			snap, ok := p.PendingWait.FindByTmuxTarget(tmuxTarget)
			if ok && snap != nil {
				break // an entry (AskQ or PermissionRequest) is registered — proceed to the state check
			}
			if sessionMu != nil {
				sessionMu.Unlock()
			}
			time.Sleep(150 * time.Millisecond)
			if sessionMu != nil {
				sessionMu.Lock()
			}
		}
	}
	// PRE-INJECT: check if there's a pending entry (AskQ or PermissionRequest) via PendingWait
	pwSnap, hasPending := p.PendingWait.FindByTmuxTarget(tmuxTarget)
	hasAskQ := hasPending && pwSnap != nil && pwSnap.ToolName == "AskUserQuestion"
	hasPermission := hasPending && pwSnap != nil && pwSnap.ToolName != "AskUserQuestion"
	var agyState AGYInputState
	if agy {
		view, err := ReadAGYView(target)
		if err == nil && view.State == AGYLogin {
			err = ErrAGYLogin
		}
		if err == nil && view.State == AGYTrust {
			err = ErrAGYNotReady
		}
		if err != nil {
			if sessionMu != nil {
				sessionMu.Unlock()
			}
			return injectResult{err: err}
		}
		agyState = view.State
		// Native UI keys are not model prompts. Keep ordinary pending text/media
		// queued, and recheck the current pane and pending state under the inject lock.
		if !agyCompact && !hasAskQ && p.Media == nil && agyManualInputAllowed(agyState, text, hasPermission) {
			err := injectAGYManual(target, text, shouldSubmit, p.PendingWait)
			if sessionMu != nil {
				sessionMu.Unlock()
			}
			if err != nil {
				return injectResult{err: err}
			}
			return injectResult{confirmType: "agy_manual"}
		}
		if !hasPermission && !(agyCompact && hasAskQ) && agyState == AGYUnknown {
			if sessionMu != nil {
				sessionMu.Unlock()
			}
			return injectResult{err: ErrAGYNotReady}
		}
	}
	if (agy && !hasPermission && (agyState != AGYEmpty || agyCompact && hasAskQ)) || (!agy && !p.Force && IsSessionRunning(p.HookRunning, tmuxTarget) && !hasPending) {
		chat, chatIDStr, topicID := p.ResolveChat(tmuxTarget)
		chatIDInt := int64(0)
		for _, c := range chatIDStr {
			if c >= '0' && c <= '9' {
				chatIDInt = chatIDInt*10 + int64(c-'0')
			}
		}
		if len(p.RequeueItems) > 0 {
			p.InjectQueue.ReEnqueue(tmuxTarget, p.RequeueItems)
		} else {
			p.InjectQueue.Enqueue(tmuxTarget, p.queueItem(text, chatIDInt, topicID))
		}
		count := p.InjectQueue.ItemCount(tmuxTarget)
		backendLabel := "CC"
		if agy {
			backendLabel = "Antigravity"
		}
		logger.Info(fmt.Sprintf("safeInjectText: %s busy, queued for target=%s count=%d text=%s", backendLabel, tmuxTarget, count, strings.ReplaceAll(text, "\n", "\\n")))
		if chat != nil {
			NotifyQueued(p.Bot, p.InjectQueue, chat, topicID, tmuxTarget, p.FormatPaneID(tmuxTarget))
		}
		if sessionMu != nil {
			sessionMu.Unlock()
		}
		if p.Requeued != nil {
			*p.Requeued = true
		}
		return injectResult{}
	}
	// Answer pending AskUserQuestion via PendingWait (atomic CAS)
	if hasAskQ && pwSnap != nil {
		waitEntry, wok := p.PendingWait.Get(pwSnap.UUID)
		if !wok {
			// Entry gone — fall through to direct inject
		} else {
			answers := make(map[string]string)
			// Find question text from snap.Questions if available
			if len(pwSnap.Questions) > 0 {
				answers[pwSnap.Questions[0].QuestionText] = text
			} else {
				answers["question"] = text
			}
			ccOutput := BuildAskCCOutput(waitEntry.Payload, answers)
			// Use ResolveIfUnresolved for atomic CAS
			won, _, _ := p.PendingWait.ResolveIfUnresolved(pwSnap.UUID, stores.WaitEvent{
				Type:   "answer",
				Output: ccOutput,
			})
			if won {
				if p.AskAnswered != nil {
					*p.AskAnswered = true
				}
				if sessionMu != nil {
					sessionMu.Unlock()
				}
				// EditOrDefer EDIT with pre-built frozen markup using snap.Questions.
				// Runs inline (SessionEvents is nil inside safe-inject phase) because we set p.SessionEvents=nil above.
				if p.PendingMsgStore != nil {
					var frozenMarkup *tele.ReplyMarkup
					if len(pwSnap.Questions) > 0 {
						frozenMarkup = BuildFrozenMarkup(pwSnap.Questions, "✅ Custom reply", pwSnap.MsgText)
					}
					if frozenMarkup != nil {
						capturedMarkup := frozenMarkup
						capturedUUID := pwSnap.UUID
						p.PendingMsgStore.EditOrDefer(capturedUUID, func(msgID int, chatID int64, _ string, _ int) {
							editMsg := &tele.Message{ID: msgID, Chat: &tele.Chat{ID: chatID}}
							_, err := RetryEdit(p.Bot, editMsg, capturedMarkup)
							if err != nil {
								logger.Error(fmt.Sprintf("safeInjectText: AskQ EDIT failed msg_id=%d err=%v", msgID, err))
							} else {
								logger.Info(fmt.Sprintf("safeInjectText: AskQ EDIT completed msg_id=%d", msgID))
							}
						})
					}
				} else {
					// Fallback: direct edit using snap coordinates
					if len(pwSnap.Questions) > 0 {
						editMsg := &tele.Message{ID: pwSnap.MsgID, Chat: &tele.Chat{ID: pwSnap.ChatID}}
						RetryEdit(p.Bot, editMsg, BuildFrozenMarkup(pwSnap.Questions, "✅ Custom reply", pwSnap.MsgText))
					}
				}
				logger.Info(fmt.Sprintf("safeInjectText: answered AskUserQuestion uuid=%s text=%s", pwSnap.UUID, text))
				ch := p.InjectConfirm.Register(tmuxTarget, stores.ConfirmAskAnswered, text)
				return injectResult{ch: ch, confirmType: "askq"}
			}
			// CAS lost — another resolver won, fall through to direct inject
		}
	}
	// PermissionRequest pending — pwSnap exists but ToolName is not AskUserQuestion
	if hasPermission {
		chat, chatIDStr, topicID := p.ResolveChat(tmuxTarget)
		chatIDInt := int64(0)
		for _, c := range chatIDStr {
			if c >= '0' && c <= '9' {
				chatIDInt = chatIDInt*10 + int64(c-'0')
			}
		}
		if len(p.RequeueItems) > 0 {
			p.InjectQueue.ReEnqueue(tmuxTarget, p.RequeueItems)
		} else {
			p.InjectQueue.Enqueue(tmuxTarget, p.queueItem(text, chatIDInt, topicID))
		}
		count := p.InjectQueue.ItemCount(tmuxTarget)
		logger.Info(fmt.Sprintf("safeInjectText: PermissionRequest pending, queued for target=%s count=%d text=%s", tmuxTarget, count, text))
		if chat != nil {
			notifyQueued(p.Bot, p.InjectQueue, chat, topicID, tmuxTarget, p.FormatPaneID(tmuxTarget), "\n🔒 PermissionRequest pending")
		}
		if sessionMu != nil {
			sessionMu.Unlock()
		}
		if p.Requeued != nil {
			*p.Requeued = true
		}
		return injectResult{}
	}
	logger.Info(fmt.Sprintf("safeInjectText: direct inject path, target=%s text=%s", tmuxTarget, text))
	// Wait for Stop event cooldown before injecting
	p.StopCooldown.WaitIfNeeded(tmuxTarget, 3*time.Second)
	if agy {
		hasMedia := p.Media != nil && len(p.Media.Paths) > 0
		prompt := text
		if hasMedia {
			prompt = strings.TrimSpace(text)
		}
		var ch chan bool
		if agyCompact {
			ch = p.InjectConfirm.RegisterExactUserPromptSubmit(tmuxTarget, injector.NormalizeText(prompt))
		} else if shouldSubmit && prompt != "" && (hasMedia || !IsSlashText(text)) {
			ch = p.InjectConfirm.Register(tmuxTarget, stores.ConfirmUserPromptSubmit, prompt)
		}
		err := injectAGY(target, text, p.Media, shouldSubmit)
		if err == nil && shouldSubmit {
			if agyCompact {
				p.HookRunning.SetBusyState(tmuxTarget, stores.BusyCompacting, "")
			} else if !IsSlashText(text) || p.Media != nil {
				p.HookRunning.SetBusyState(tmuxTarget, stores.BusyWorking, "")
			}
		}
		if sessionMu != nil {
			sessionMu.Unlock()
		}
		if err != nil && ch != nil {
			p.InjectConfirm.Cancel(tmuxTarget, ch)
		}
		if err == nil && shouldSubmit && p.Media == nil && IsSlashText(text) && !agyCompact {
			// The composer and Enter were confirmed; a local slash emits no model prompt hook.
			return injectResult{confirmType: "agy_manual"}
		}
		if err != nil || ch == nil {
			return injectResult{err: err}
		}
		return injectResult{ch: ch, confirmType: "agy"}
	}
	snippet := text
	if idx := strings.Index(snippet, "\n"); idx >= 0 {
		snippet = snippet[:idx]
	}
	if len(snippet) > 50 {
		snippet = snippet[:50]
	}
	// Local-slash inject confirmation (codex + pi). Both backends emit NO UserPromptSubmit for a built-in
	// slash command, and by the time a post-hoc capture runs the composer is already cleared — so the normal
	// path yields a false ErrInjectNotConfirmed even though the command executed. Instead we OWN the Enter:
	// paste WITHOUT Enter and poll the composer for our text UNDER the inject lock (still under sessionMu here,
	// so the busy/pending state-check→mutation stays atomic — no TOCTOU), submit on confirm. The compose
	// predicate is backend-specific: codex scans the "›" prompt line, pi scans the last-two-rules composer
	// region. codex then polls the Working indicator in phase2; pi has none (a local slash starts no agent
	// run) so pi confirmation ends at "composer confirmed + Enter pressed". Scope: codex/pi + leading "/" only;
	// normal prompts keep the UPS path. codex behaviour is byte-identical to before.
	if shouldSubmit && p.SessionState != nil {
		if info := p.SessionState.FindInfoByTarget(tmuxTarget); info != nil && localSlashGate(info.Backend, text, p.AltSnippet) {
			confirmType := "codex_slash"
			confirm := func(pane string) bool { return codexComposerHasText(pane, snippet) }
			if info.Backend == "pi" {
				confirmType = "pi_slash"
				confirm = func(pane string) bool { return piComposerHasText(pane, snippet) }
			}
			submitted, injErr := injector.InjectTextConfirmSubmit(target, text, confirm, 3*time.Second, 250*time.Millisecond)
			if sessionMu != nil {
				sessionMu.Unlock()
			}
			if injErr != nil {
				return injectResult{err: injErr}
			}
			return injectResult{confirmType: confirmType, captureTarget: target, snippet: snippet, submitted: submitted}
		}
	}
	ch := p.InjectConfirm.Register(tmuxTarget, stores.ConfirmUserPromptSubmit, text)
	var injErr error
	if p.InjectDiag != nil {
		injErr = injector.InjectTextDiag(target, text, shouldSubmit, p.InjectDiag)
	} else {
		injErr = injector.InjectText(target, text, shouldSubmit)
	}
	if injErr != nil {
		p.InjectConfirm.Cancel(tmuxTarget, ch)
		if sessionMu != nil {
			sessionMu.Unlock()
		}
		return injectResult{err: injErr}
	}
	// Release lock after injection — CapturePane and confirmation wait happen in phase2
	if sessionMu != nil {
		sessionMu.Unlock()
	}
	return injectResult{ch: ch, confirmType: "prompt", captureTarget: target, snippet: snippet, altSnippet: p.AltSnippet, shouldSubmit: shouldSubmit}
}

// safeInjectPhase2 handles CapturePane verification and confirmation wait.
// Runs OUTSIDE Dispatch so hook handlers can deliver signals into the queue.
func safeInjectPhase2(p SafeInjectTextParams, tmuxTarget string, res injectResult) error {
	if res.confirmType == "agy_manual" {
		if p.Receipt != nil {
			p.Receipt.Clear(p.Bot)
		}
		return nil
	}
	if res.confirmType == "agy" {
		select {
		case ok := <-res.ch:
			if ok {
				if p.Media != nil && p.Media.Receipt != nil {
					p.Media.Receipt.Clear(p.Bot)
				} else if p.Receipt != nil {
					p.Receipt.Clear(p.Bot)
				}
				logger.Info(fmt.Sprintf("safeInjectText: Antigravity input confirmed, target=%s", tmuxTarget))
				return nil
			}
		case <-time.After(10 * time.Second):
			p.InjectConfirm.Cancel(tmuxTarget, res.ch)
		}
		return fmt.Errorf("%w for target=%s", ErrInjectNotConfirmed, tmuxTarget)
	}
	if res.confirmType == "askq" {
		select {
		case ok := <-res.ch:
			if ok {
				p.ReactionTracker.ClearReactions(p.Bot, tmuxTarget)
				logger.Info(fmt.Sprintf("safeInjectText: AskQ answer confirmed via PostToolUse, target=%s", tmuxTarget))
			} else {
				logger.Info(fmt.Sprintf("safeInjectText: AskQ answer content mismatch, target=%s", tmuxTarget))
			}
		case <-time.After(30 * time.Second):
			p.InjectConfirm.Cancel(tmuxTarget, res.ch)
			logger.Info(fmt.Sprintf("safeInjectText: AskQ answer not confirmed (PostToolUse timeout), target=%s", tmuxTarget))
		}
		return nil
	}
	if res.confirmType == "pi_slash" {
		// pi local slash: the clear+paste+compose-confirm+submit already ran in phase1 under sessionMu. pi
		// confirmation ENDS here — a pi local slash starts NO agent run, so there is no Working indicator to
		// poll (unlike codex). If the composer showed our text and we pressed Enter (res.submitted), it is
		// confirmed; otherwise the transaction pressed nothing → unconfirmed.
		if !res.submitted {
			logger.Info(fmt.Sprintf("safeInjectText: pi slash compose not confirmed (no submit), target=%s", tmuxTarget))
			return fmt.Errorf("%w for target=%s", ErrInjectNotConfirmed, tmuxTarget)
		}
		p.ReactionTracker.ClearReactions(p.Bot, tmuxTarget)
		logger.Info(fmt.Sprintf("safeInjectText: pi slash inject confirmed (composer+enter), target=%s", tmuxTarget))
		return nil
	}
	if res.confirmType == "codex_slash" {
		// f29 C: the clear+paste+compose-confirm+submit already ran in phase1 under sessionMu. If the
		// composer never showed our text, the transaction pressed nothing → unconfirmed (soft
		// delivery-status) path.
		if !res.submitted {
			logger.Info(fmt.Sprintf("safeInjectText: codex slash compose not confirmed (no submit), target=%s", tmuxTarget))
			return fmt.Errorf("%w for target=%s", ErrInjectNotConfirmed, tmuxTarget)
		}
		// Working-confirm (read-only, OUTSIDE any lock): poll for the codex Working indicator
		// (IsSessionRunning true = the canonical busy pane-title spinner) up to workingTimeout. A
		// TUI-exiting command (/quit, /exit) never shows Working, so it soft-annotates unconfirmed though
		// it executed — known behavior, no special-casing.
		deadline := time.Now().Add(3 * time.Second)
		for {
			if IsSessionRunning(p.HookRunning, tmuxTarget) {
				p.ReactionTracker.ClearReactions(p.Bot, tmuxTarget)
				logger.Info(fmt.Sprintf("safeInjectText: codex slash inject confirmed (Working), target=%s", tmuxTarget))
				return nil
			}
			if time.Now().After(deadline) {
				logger.Info(fmt.Sprintf("safeInjectText: codex slash inject not confirmed (Working timeout), target=%s", tmuxTarget))
				return fmt.Errorf("%w for target=%s", ErrInjectNotConfirmed, tmuxTarget)
			}
			time.Sleep(250 * time.Millisecond)
		}
	}
	// confirmType == "prompt"
	// CapturePane verification — scan bottom-up, distinguish idle/staged/submitted states
	promptChars := []string{"❯"}
	backend := ""
	if p.SessionState != nil {
		if info := p.SessionState.FindInfoByTarget(tmuxTarget); info != nil {
			backend = info.Backend
			switch info.Backend {
			case "codex":
				promptChars = []string{"›"}
			case "cc":
				promptChars = []string{"❯"}
			default:
				promptChars = []string{"❯", "›"}
			}
		}
	}
	captureConfirmed := false
	var lastCaptureContent string
	var captureState string
	for attempt := 0; attempt < 3; attempt++ {
		time.Sleep(500 * time.Millisecond)
		captureContent, captureErr := injector.CapturePane(res.captureTarget)
		if captureErr != nil {
			continue
		}
		lastCaptureContent = captureContent
		if backend == "pi" && !res.shouldSubmit {
			// pi's composer has NO prompt glyph (a box between two full-width rule lines) so the prompt-char
			// scan below never matches it, and the submit=false staged-text path (image/file inject WITH a
			// caption) has no UserPromptSubmit fallback — confirm from the composer holding our pasted path
			// (res.snippet) or the "[Image" chip (res.altSnippet). Gated on !res.shouldSubmit: a SUBMITTED pi
			// inject keeps the prompt-char scan → UPS fallback, whose actual-submission+content proof must never
			// be preempted by composer-has-text (which is ALSO the state of a FAILED Enter).
			if piCaptureConfirms(captureContent, res.snippet, res.altSnippet) {
				captureConfirmed = true
				captureState = "pi-composer"
			}
		} else {
			lines := strings.Split(captureContent, "\n")
			for i := len(lines) - 1; i >= 0; i-- {
				line := lines[i]
				raw := strings.TrimRight(line, " \t")
				idx := -1
				pcLen := 0
				for _, pc := range promptChars {
					if j := strings.Index(raw, pc); j >= 0 {
						idx = j
						pcLen = len(pc)
						break
					}
				}
				if idx < 0 {
					continue
				}
				after := raw[idx+pcLen:]
				after = strings.TrimLeft(after, " \xc2\xa0")
				matched := strings.Contains(after, res.snippet)
				if !matched && res.altSnippet != "" {
					matched = strings.Contains(after, res.altSnippet)
				}
				if after == "" || !matched {
					continue
				}
				leading := raw[:idx]
				if leading == "" {
					captureState = "input"
				} else if strings.TrimSpace(leading) == "" {
					captureState = "staged"
				} else {
					captureState = "submitted"
				}
				captureConfirmed = true
				break
			}
		}
		if captureConfirmed {
			break
		}
	}
	if !captureConfirmed && lastCaptureContent != "" {
		all := strings.Split(lastCaptureContent, "\n")
		start := len(all) - 15
		if start < 0 {
			start = 0
		}
		mode := "prompt-scan"
		if backend == "pi" && !res.shouldSubmit {
			mode = "pi-composer"
		}
		logger.Debug(fmt.Sprintf("safeInjectText: capturePane MISS mode=%s snippet=%q altSnippet=%q promptChars=%v pane_tail:\n%s",
			mode, res.snippet, res.altSnippet, promptChars, strings.Join(all[start:], "\n")))
	}
	logger.Debug(fmt.Sprintf("safeInjectText: capturePane=%v state=%s target=%s", captureConfirmed, captureState, tmuxTarget))
	confirmed := captureConfirmed
	if !confirmed && res.shouldSubmit {
		select {
		case ok := <-res.ch:
			if ok {
				confirmed = true
			} else {
				logger.Info(fmt.Sprintf("safeInjectText: UserPromptSubmit content mismatch, target=%s", tmuxTarget))
			}
		case <-time.After(10 * time.Second):
			p.InjectConfirm.Cancel(tmuxTarget, res.ch)
			logger.Debug(fmt.Sprintf("safeInjectText: inject confirmation timeout for target=%s", tmuxTarget))
		}
	}
	if confirmed {
		p.ReactionTracker.ClearReactions(p.Bot, tmuxTarget)
		logger.Info(fmt.Sprintf("safeInjectText: inject confirmed, target=%s capturePane=%v", tmuxTarget, captureConfirmed))
	} else {
		logger.Info(fmt.Sprintf("safeInjectText: inject not confirmed, target=%s", tmuxTarget))
		return fmt.Errorf("%w for target=%s", ErrInjectNotConfirmed, tmuxTarget)
	}
	if !res.shouldSubmit {
		p.InjectConfirm.Cancel(tmuxTarget, res.ch)
	}
	return nil
}

// cleanupAskState cleans up bot memory state and freezes TG buttons.
// Uses GetSnapshot(uuid) to look up entry data.
func cleanupAskState(
	bot *tele.Bot,
	pendingWait *stores.PendingWaitStore,
	msgID int,
	uuid string,
	reason string,
) {
	snap, ok := pendingWait.GetSnapshot(uuid)
	if !ok {
		logger.Info(fmt.Sprintf("Stale pending cleanup: msg_id=%d uuid=%s reason=%s (entry not found)", msgID, uuid, reason))
		return
	}
	if !snap.Resolved && len(snap.Questions) > 0 {
		editMsg := &tele.Message{ID: snap.MsgID, Chat: &tele.Chat{ID: snap.ChatID}}
		RetryEdit(bot, editMsg, BuildFrozenMarkup(snap.Questions, "❌ Cancelled", snap.MsgText))
	}
	logger.Info(fmt.Sprintf("Stale pending cleanup: msg_id=%d uuid=%s reason=%s", msgID, uuid, reason))
}

// ExtractTmuxTargetFromText extracts tmux target from notification text.
func ExtractTmuxTargetFromText(text string) (*injector.TmuxTarget, error) {
	for _, line := range strings.Split(text, "\n") {
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, "📟 ") {
			raw := strings.TrimPrefix(line, "📟 ")
			target, err := injector.ParseTarget(raw)
			if err != nil {
				return nil, err
			}
			return &target, nil
		}
	}
	return nil, fmt.Errorf("no tmux target found")
}

// ReadAssistantTexts reads all assistant text entries from a transcript JSONL file.
func ReadAssistantTexts(transcriptPath string) []string {
	content, err := os.ReadFile(transcriptPath)
	if err != nil {
		return nil
	}
	return assistantTexts(string(content))
}

// ReadAssistantTextsFrom reads the assistant text entries of the transcript lines that start at byte offset from and end
// with a newline. It returns them with the offset after the last such line; a line still being written stays unread.
func ReadAssistantTextsFrom(transcriptPath string, from int64) ([]string, int64) {
	f, err := os.Open(transcriptPath)
	if err != nil {
		return nil, from
	}
	defer f.Close()
	if _, err := f.Seek(from, io.SeekStart); err != nil {
		return nil, from
	}
	data, err := io.ReadAll(f)
	end := bytes.LastIndexByte(data, '\n') + 1
	if err != nil || end == 0 {
		return nil, from
	}
	return assistantTexts(string(data[:end])), from + int64(end)
}

// TranscriptSize returns the size of the transcript file in bytes, 0 when it cannot be read.
func TranscriptSize(transcriptPath string) int64 {
	fi, err := os.Stat(transcriptPath)
	if err != nil {
		return 0
	}
	return fi.Size()
}

// assistantTexts extracts the assistant text entries from transcript JSONL content.
func assistantTexts(content string) []string {
	var texts []string
	for _, line := range strings.Split(content, "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		var entry map[string]interface{}
		if json.Unmarshal([]byte(line), &entry) != nil {
			continue
		}
		typ, _ := entry["type"].(string)
		// CC format: {type: "assistant", message: {content: [{type: "text", text: "..."}]}}
		if typ == "assistant" {
			if model, _ := entry["model"].(string); model == "<synthetic>" {
				continue
			}
			msg, _ := entry["message"].(map[string]interface{})
			if msg == nil {
				continue
			}
			contentArr, _ := msg["content"].([]interface{})
			if extracted := extractTextPartsFromIface(contentArr); extracted != "" {
				texts = append(texts, extracted)
			}
			continue
		}
		// Codex format: {type: "response_item", payload: {role: "assistant", content: [{type: "output_text", text: "..."}]}}
		if typ == "response_item" {
			payload, _ := entry["payload"].(map[string]interface{})
			if payload == nil {
				continue
			}
			if role, _ := payload["role"].(string); role != "assistant" {
				continue
			}
			contentArr, _ := payload["content"].([]interface{})
			if extracted := extractTextPartsFromIface(contentArr); extracted != "" {
				texts = append(texts, extracted)
			}
			continue
		}
	}
	return texts
}

// extractTextPartsFromIface extracts text from content arrays in both CC and Codex formats.
func extractTextPartsFromIface(contentArr []interface{}) string {
	if contentArr == nil {
		return ""
	}
	var textParts []string
	for _, c := range contentArr {
		cMap, _ := c.(map[string]interface{})
		if cMap == nil {
			continue
		}
		cType, _ := cMap["type"].(string)
		// CC: type="text", Codex: type="output_text"
		if cType == "text" || cType == "output_text" {
			if text, ok := cMap["text"].(string); ok {
				textParts = append(textParts, text)
			}
		}
	}
	if len(textParts) == 0 {
		return ""
	}
	joined := strings.Join(textParts, "\n")
	if joined == "No response requested." {
		return ""
	}
	return joined
}
