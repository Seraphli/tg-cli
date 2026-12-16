package hooks

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Seraphli/tg-cli/cmd/helpers"
	"github.com/Seraphli/tg-cli/cmd/stores"
	"github.com/Seraphli/tg-cli/cmd/types"
	"github.com/Seraphli/tg-cli/internal/config"
	"github.com/Seraphli/tg-cli/internal/logger"
	"github.com/Seraphli/tg-cli/internal/notify"
	"github.com/Seraphli/tg-cli/internal/telegram"
	"github.com/gotd/td/tg"
)

// Callbacks holds cmd-level functions injected into hooks to avoid circular imports.
type Callbacks struct {
	ResolveChat              func(bs *types.BotState, tmuxTarget string) (int64, int)
	ProcessTranscriptUpdates func(bs *types.BotState, sessionID, transcriptPath string, isQuestion ...bool) string
	SendEventNotification    func(bs *types.BotState, chat int64, sessionID, event, project, cwd, tmuxTarget, body, toolName, agentName string, topicID int, owners ...telegram.Owner) (int, error)
	TypingLog                func(format string, args ...interface{})
	// RouteInjectQueue is the event-driven inject-queue trigger (R2/R5): on an MD-final it claims the target
	// exactly-once, waits up to 5s for the next hook event (PreToolUse/Stop delivered via InjectRoute.SignalEvent),
	// routes to the delivery mode, and dispatches the DELIVERY off the Hook FIFO.
	RouteInjectQueue        func(bs *types.BotState, tmuxTarget, toolUseID string)
	CheckSessionVersion     func(bs *types.BotState, tmuxTarget string)
	StreamFlush             func(bs *types.BotState, sessionID string, stop bool)
	StreamFlushAwaitNewText func(bs *types.BotState, sessionID string)
	// FlushStreamOp is the plain NON-DRAINING pre-tool flush (S6): it snapshots the stream under DataMu and
	// enqueues ONE render op onto the Message FIFO (async) WITHOUT any drainUntilComplete grace. The S6
	// queue-lookahead already drained/waited for the pre-tool MessageDisplay on the Hook FIFO, so this must
	// NOT re-drain (that would be the StreamFlush drain-then-flush path). No-op when nothing is renderable.
	FlushStreamOp func(bs *types.BotState, sessionID string)
}

// GetHookSessionLock returns (or creates) the mutex for a session.
func GetHookSessionLock(bs *types.BotState, sessionID string) *sync.Mutex {
	v, _ := bs.HookSessionLocks.LoadOrStore(sessionID, &sync.Mutex{})
	return v.(*sync.Mutex)
}

// CancelPendingWaitBySession cancels all unresolved pending wait entries for a session.
// Used by Stop/PreToolUse/UserPromptSubmit/SessionEnd to signal CC has moved on.
// Uses snapshots to avoid holding PendingWait's read lock while calling FreezeWaitEntryOnDesktop.
// No Remove — live handler / sweep removes after delivery.
//
// Round 8: skipToolName/skipCanonicalInput/skipToolUseID identify the CALLER's own tool (PreToolUse passes
// its tool). Under async hooks a tool's PermissionRequest /pending/connect can register its entry BEFORE the
// tool's PreToolUse is processed on the FIFO — without the skip, PreToolUse would cancel the permission prompt
// it is about to need. The skip entry is resolved with the same key FindMatch uses at the PostToolUse handler.
// Non-tool callers (Stop/UserPromptSubmit/SessionEnd) pass empty strings = cancel everything (no skip).
func CancelPendingWaitBySession(bs *types.BotState, sessionID, skipToolName, skipCanonicalInput, skipToolUseID string) {
	if sessionID == "" {
		return
	}
	skipUUID := ""
	if skipToolName != "" || skipToolUseID != "" {
		if m, ok := bs.PendingWait.FindMatch(sessionID, skipToolName, skipCanonicalInput, skipToolUseID); ok {
			skipUUID = m.UUID
		}
	}
	for _, snap := range bs.PendingWait.FindBySessionSnapshots(sessionID) {
		if snap.Resolved {
			continue
		}
		if skipUUID != "" && snap.UUID == skipUUID {
			continue // this tool's own pending entry — do not cancel it
		}
		// FreezeWaitEntryOnDesktop handles ResolveIfUnresolved (state, Hook FIFO) + EditOrDefer that enqueues
		// msg:freeze-edit onto the Message FIFO (B.8)
		helpers.FreezeWaitEntryOnDesktop(bs, snap, "⌨️ Answered on desktop")
		logger.Info(fmt.Sprintf("CancelPendingWaitBySession: uuid=%s session=%s", snap.UUID, sessionID))
	}
}

type pendingQuestionInput struct {
	Questions []notify.QuestionEntry `json:"questions"`
}

// parseEntryFields parses payload fields (Questions and PermSuggestions)
// and sets them on the entry. Called before Register so the entry is complete from the start.
func parseEntryFields(entry *stores.PendingWaitEntry, p *helpers.HookPayload) {
	entry.PermSuggestions = p.PermSuggestions
	if entry.ToolName != "AskUserQuestion" {
		return
	}
	var askInput pendingQuestionInput
	if err := json.Unmarshal(p.ToolInput, &askInput); err != nil || len(askInput.Questions) == 0 {
		return
	}
	entry.Questions = buildQuestionMeta(askInput.Questions)
}

func buildQuestionMeta(questions []notify.QuestionEntry) []stores.QuestionMeta {
	meta := make([]stores.QuestionMeta, 0, len(questions))
	for _, q := range questions {
		var labels []string
		for _, o := range q.Options {
			labels = append(labels, o.Label)
		}
		meta = append(meta, stores.QuestionMeta{
			QuestionText: q.Question, Header: q.Header,
			NumOptions: len(q.Options), OptionLabels: labels,
			MultiSelect: q.MultiSelect, SelectedOptions: make(map[int]bool),
			SelectedOption: -1,
		})
	}
	return meta
}

// preparePendingMessage builds a send closure for a new pending entry. ZERO TG network I/O in this function.
// Returns a func() error that: executes the TG SEND → on success calls PendingMsgStore.SetAndDrain +
// PendingWait.BackfillMsgID + sends "update" frame. On failure calls PendingMsgStore.Delete.
func preparePendingMessage(bs *types.BotState, cb Callbacks, entry *stores.PendingWaitEntry, sendFrame func(any) error) (func() error, error) {
	var p helpers.HookPayload
	if err := json.Unmarshal(entry.Payload, &p); err != nil {
		return nil, fmt.Errorf("unmarshal payload: %w", err)
	}
	p.TmuxTarget = notify.FormatPaneID(p.TmuxTarget)
	cwdForRoute := p.CWD
	info := bs.SessionState.FindInfoByTarget(p.TmuxTarget)
	if info != nil && info.CWD != "" {
		cwdForRoute = info.CWD
	}
	agentName := ""
	if info != nil {
		agentName = info.Name
	}
	chat, topicID := cb.ResolveChat(bs, p.TmuxTarget)
	if chat == 0 {
		return nil, fmt.Errorf("no chat for target %s", p.TmuxTarget)
	}
	capturedChat := chat
	capturedTopicID := topicID
	capturedEntry := entry

	sendFn := func() error {
		result := executeSendPendingMessage(bs, cb, capturedEntry, capturedChat, capturedTopicID, cwdForRoute, agentName, &p)
		if result.MainErr != nil {
			var pending *telegram.PendingError
			if errors.As(result.MainErr, &pending) {
				return nil
			}
			// Send failed — mark closed so deferred EDITs are discarded
			bs.PendingMsgStore.Delete(capturedEntry.UUID)
			return result.MainErr
		}
		publishCard(bs, entry.UUID, result, sendFrame)
		return nil
	}
	return sendFn, nil
}

// executeSendPendingMessage performs the actual TG network I/O for sending the pending message.
// Called from inside the send closure dispatched via SessionEvents.TryDispatchAsync.
func executeSendPendingMessage(bs *types.BotState, cb Callbacks, entry *stores.PendingWaitEntry, chat int64, topicID int, cwdForRoute, agentName string, p *helpers.HookPayload) stores.SendResult {

	if p.AgentID == "" {
		if p.Backend == "codex" {
			if updateBody := cb.ProcessTranscriptUpdates(bs, p.SessionID, p.TranscriptPath, true); updateBody != "" {
				// §F #8: executeSendPendingMessage runs ON the Hook FIFO (send:pending job), so the codex Update
				// blocking send must go onto the Message FIFO. DispatchAsync in Hook-FIFO order (the msg_id is
				// not reused). The compact reset + log stay on the Hook FIFO (state ordering).
				// S9a: discard the compact entry (Hook FIFO) before the Update is enqueued, so its pending lines are
				// edited in first; the ordered map-delete follows on the Message FIFO.
				resetCompactAndScheduleDelete(bs, p.SessionID)
				updChat := chat
				updBody := updateBody
				bs.MessageQueue.DispatchAsync(p.SessionID, "msg:codex-update", func() error {
					cb.SendEventNotification(bs, updChat, p.SessionID, "PreToolUse", p.Project, cwdForRoute, p.TmuxTarget, updBody, "", agentName, topicID)
					return nil
				})
				logger.Info(fmt.Sprintf("PreToolUse Update sent for pending request %s (chat=%d)", entry.UUID, chat))
			}
		} else {
			cb.StreamFlushAwaitNewText(bs, p.SessionID)
		}
	}
	if p.ToolName == "AskUserQuestion" {
		var askInput pendingQuestionInput
		if err := json.Unmarshal(p.ToolInput, &askInput); err != nil {
			return stores.SendResult{MainErr: fmt.Errorf("read AskUserQuestion: %w", err)}
		}
		if len(askInput.Questions) == 0 {
			return stores.SendResult{MainErr: errors.New("no questions in payload")}
		}
		qData := notify.QuestionData{
			Project: p.Project, CWD: cwdForRoute, TmuxTarget: p.TmuxTarget, Questions: askInput.Questions,
			AgentName: agentName, CLICommand: helpers.GetPaneCLICommand(p.TmuxTarget), ContextUsedPct: -1,
		}
		if usage, ok := readHookContextUsage(bs, p); ok {
			qData.ContextUsedPct, qData.ContextUsedTokens, qData.ContextWindowSize = int(usage.Percent), usage.UsedTokens, usage.WindowSize
		}
		// Keep the descriptions and action card together in the session's Message FIFO.
		var result stores.SendResult
		flushCompactPending(bs, p.SessionID)
		bs.MessageQueue.Dispatch(p.SessionID, "msg:ask-send", func() error {
			result = sendAskQuestion(bs, entry.UUID, chat, topicID, qData)
			return nil
		})
		if result.MainErr != nil {
			return result
		}
		var qSummaries []string
		for _, q := range askInput.Questions {
			var labels []string
			for _, o := range q.Options {
				labels = append(labels, o.Label)
			}
			qSummaries = append(qSummaries, fmt.Sprintf("%s:[%s]", q.Header, strings.Join(labels, ",")))
		}
		contentSummary := strings.Join(qSummaries, " | ")
		logger.Info(fmt.Sprintf("TG question message sent full_text:\n%s", result.MsgText))
		logger.Info(fmt.Sprintf("AskUserQuestion sent: msg_id=%d questions=%d tmux=%s content=%s uuid=%s fmt=%s", result.MsgID, len(askInput.Questions), p.TmuxTarget, contentSummary, entry.UUID, pendingCardFormat(result.Rich)))
		// Forward AskUserQuestion to @ channel peers
		if agentName != "" {
			atTargets := bs.AtChannels.GetTargets(agentName)
			buffered := bs.AtChannels.FlushBufferEntries(agentName)
			cfg, _ := config.LoadAppConfig()
			dn := cfg.DisplayName
			if dn == "" {
				dn = "User"
			}
			for _, peerName := range atTargets {
				peerInfo := bs.SessionState.FindByName(peerName)
				if peerInfo == nil {
					continue
				}
				var historyLines []string
				for _, e := range buffered {
					historyLines = append(historyLines, fmt.Sprintf("[%s → %s]: %s", agentName, dn, e))
				}
				var triggerLines []string
				for _, q := range askInput.Questions {
					triggerLines = append(triggerLines, fmt.Sprintf("[%s → %s]: ❓ %s", agentName, dn, q.Header))
					triggerLines = append(triggerLines, q.Question)
					for _, o := range q.Options {
						triggerLines = append(triggerLines, fmt.Sprintf("- %s — %s", o.Label, o.Description))
					}
				}
				content := helpers.BuildAtForwardContent(strings.Join(historyLines, "\n"), strings.Join(triggerLines, "\n"))
				instructions := fmt.Sprintf("`%s` is asking a question. The message below has a READ-ONLY PRIOR CONTEXT block (lines prefixed `HISTORY> `, reference only) and a LIVE TRIGGER block (lines prefixed `TRIGGER> `) with the question.", agentName)
				msg := helpers.BuildAtMsg(agentName, peerName, instructions, content)
				peerChat, peerTopicID := cb.ResolveChat(bs, peerInfo.TmuxTarget)
				if peerChat != 0 {
					fwdOpts := helpers.SendOpts{TopicID: peerTopicID}
					targetHeader := helpers.BuildAtHeader(agentName, peerName) + "\n---\n" + instructions + "\n---\n"
					helpers.SendPagedForward(bs.Bot, peerChat, targetHeader, content, bs.Pages, "", fwdOpts)
				}
				go func(target, txt string) {
					injectP := helpers.SafeInjectTextParams{
						Bot:              bs.Bot,
						PendingWait:      bs.PendingWait,
						InjectQueue:      bs.InjectQueue,
						InjectConfirm:    bs.InjectConfirm,
						StopCooldown:     bs.StopCooldown,
						ReactionTracker:  bs.ReactionTracker,
						SessionState:     bs.SessionState,
						HookRunning:      bs.HookRunning,
						HookSessionLocks: &bs.HookSessionLocks,
						SessionEvents:    bs.SessionEvents,
						PendingMsgStore:  bs.PendingMsgStore,
						ResolveChat: func(t string) (int64, int) {
							return cb.ResolveChat(bs, t)
						},
						FormatPaneID: notify.FormatPaneID,
					}
					helpers.SafeInjectText(injectP, target, txt)
				}(peerInfo.TmuxTarget, msg)
			}
			bs.SessionWatch.Notify(agentName, stores.WatchEvent{
				Event:   "AskUserQuestion",
				Agent:   agentName,
				Summary: contentSummary,
				Detail:  notify.BuildQuestionText(qData),
			})
		}
		return result
	}
	// PermissionRequest
	logger.Info(fmt.Sprintf("Permission request: tool=%s project=%s uuid=%s", p.ToolName, p.Project, entry.UUID))
	var toolInput map[string]interface{}
	json.Unmarshal(p.ToolInput, &toolInput)
	logger.Info(fmt.Sprintf("Permission payload: toolInput=%s suggestions=%s", string(p.ToolInput), string(p.PermSuggestions)))
	btnLabel, sugDesc := helpers.ParseSuggestionLabel(p.PermSuggestions)
	data := notify.PermissionData{
		Project: p.Project, CWD: cwdForRoute, TmuxTarget: p.TmuxTarget,
		ToolName: p.ToolName, ToolInput: toolInput, SuggestionDesc: sugDesc,
		AgentName: agentName, CLICommand: helpers.GetPaneCLICommand(p.TmuxTarget),
	}
	// The Hook FIFO waits for the send on the Message FIFO so the hook can return its message ID.
	var result stores.SendResult
	flushCompactPending(bs, p.SessionID)
	bs.MessageQueue.Dispatch(p.SessionID, "msg:perm-send", func() error {
		result = sendPermissionCard(bs, p.SessionID, entry.UUID, chat, topicID, data, btnLabel)
		return nil
	})
	if result.MainErr == nil {
		bs.SessionWatch.Notify(agentName, stores.WatchEvent{
			Event:   "PermissionRequest",
			Agent:   agentName,
			Summary: fmt.Sprintf("Tool: %s", p.ToolName),
			Detail:  result.MsgText,
		})
	}
	return result
}

func pendingCardFormat(rich bool) string {
	if rich {
		return "rich"
	}
	return "legacy"
}

// sendAskQuestion runs on the Message FIFO and returns the sole actionable message.
func sendAskQuestion(bs *types.BotState, uuid string, chat int64, topicID int, data notify.QuestionData) stores.SendResult {
	cfg, _ := config.LoadAppConfig()
	snap, _ := bs.PendingWait.GetSnapshot(uuid)
	owner := telegram.Owner{Kind: "approval", UUID: uuid, SessionID: snap.SessionID, ToolID: snap.ToolUseID, ToolName: snap.ToolName}
	var randomID int64
	prepared := func(id int64) error { randomID = id; return nil }
	text := notify.BuildQuestionText(data)
	var sent int
	var delivery helpers.RichDelivery
	var err error
	format := helpers.PageRich
	questions := buildQuestionMeta(data.Questions)
	sendCard := func() {
		markup := helpers.RebuildAskMarkup(questions, text)
		if format == helpers.PageLegacy {
			sent, err = helpers.RetrySend(bs.Bot, chat, text, helpers.SendOpts{Owner: owner, Prepared: prepared, TopicID: topicID, HTML: true, Markup: markup})
			delivery.Legacy = true
			return
		}
		sent, err = helpers.RetrySendRich(bs.Bot, chat, text, helpers.RichSendOpts{
			Owner: owner, Prepared: prepared, TopicID: topicID, Markup: markup, LegacyHTML: text, Delivery: &delivery,
		})
	}
	if err = helpers.CheckRichPageHTML(text, cfg.RichMaxRunes); err == nil {
		sendCard()
	}
	if errors.Is(err, helpers.ErrLegacyPageLimit) {
		format = helpers.PageLegacy
	}
	if errors.Is(err, helpers.ErrRichPageLimit) || errors.Is(err, helpers.ErrLegacyPageLimit) {
		for previewRunes := 72; ; previewRunes /= 2 {
			text = notify.BuildQuestionChoicesText(data, previewRunes)
			err = helpers.CheckRichPageHTML(text, cfg.RichMaxRunes)
			if err == nil {
				err = helpers.CheckLegacyPageHTML(text)
			}
			if err == nil {
				break
			}
			if previewRunes == 0 {
				return stores.SendResult{MainErr: fmt.Errorf("size AskUserQuestion choices: %w", err)}
			}
		}
		raw := notify.BuildQuestionDescriptionText(data)
		format, err = sendQuestionDescriptions(bs.Bot, chat, topicID, raw, format, cfg.RichMaxRunes, owner)
		if err != nil {
			return stores.SendResult{MainErr: fmt.Errorf("send AskUserQuestion description: %w", err)}
		}
		sendCard()
	}
	if err != nil {
		return stores.SendResult{MainErr: fmt.Errorf("send AskUserQuestion: %w", err)}
	}
	if sent == 0 {
		return stores.SendResult{MainErr: errors.New("send AskUserQuestion returned no message ID")}
	}
	rich := !delivery.Legacy
	return stores.SendResult{RandomID: randomID, MsgID: sent, ChatID: chat, TopicID: topicID, MsgText: text, Rich: rich}
}

func sendQuestionDescriptions(bot *telegram.Client, chat int64, topicID int, source string, format helpers.PageFormat, richMax int, owner telegram.Owner) (helpers.PageFormat, error) {
	owner.Kind = "description"
	offset, delivered := 0, 0
	for offset < len(source) {
		pages, err := helpers.BuildSourcePagesFrom(source, offset, helpers.PageHTML, format, richMax, func(page helpers.SourcePage, number, _ int) string {
			return page.HTML + fmt.Sprintf("\n\n📄 %d", delivered+number)
		})
		if err != nil {
			return format, err
		}
		for _, page := range pages {
			var sent int
			var id int64
			prepared := func(n int64) error { id = n; return nil }
			var delivery helpers.RichDelivery
			if format == helpers.PageRich {
				sent, err = helpers.RetrySendRich(bot, chat, page.HTML, helpers.RichSendOpts{
					Owner: owner, Prepared: prepared, TopicID: topicID, LegacyHTML: page.HTML, Delivery: &delivery,
				})
				if errors.Is(err, helpers.ErrLegacyPageLimit) {
					format = helpers.PageLegacy
					break
				}
			} else {
				sent, err = helpers.RetrySend(bot, chat, page.HTML, helpers.SendOpts{Owner: owner, Prepared: prepared, TopicID: topicID, HTML: true})
			}
			var pending *telegram.PendingError
			if errors.As(err, &pending) {
				delivered++
				offset = page.End
				continue
			}
			if err != nil {
				return format, err
			}
			if sent == 0 {
				return format, errors.New("description send returned no message ID")
			}
			_ = helpers.FinishPrepared(bot, id, sent)
			delivered++
			offset = page.End
			if delivery.Legacy {
				format = helpers.PageLegacy
				break
			}
		}
	}
	return format, nil
}

// sendPermissionCard runs on the Message FIFO. Callers publish the pending message
// coordinates only after the rich format and pagination have been recorded.
func sendPermissionCard(bs *types.BotState, sessionID, uuid string, chat int64, topicID int, data notify.PermissionData, suggestionLabel string) stores.SendResult {

	rows := []tg.KeyboardInlineButtonRow{helpers.Row(helpers.Button("Allow", "perm", "allow"), helpers.Button("Deny", "perm", "deny"))}
	if suggestionLabel != "" {
		rows = append(rows, helpers.Row(helpers.Button(suggestionLabel, "perm", "sAll")))
	}
	rows = append(rows, helpers.Row(helpers.Button("❌ Cancel", "perm", "cancel")))

	cfg, _ := config.LoadAppConfig()
	entry := &stores.PageEntry{
		Event: "PermissionRequest", TopicID: topicID, CurrentPage: 1, PermRows: rows,
		Project: data.Project, CWD: data.CWD, TmuxTarget: data.TmuxTarget,
		Source: &stores.PageSource{Raw: notify.BuildPermissionText(data)},
	}
	if err := helpers.BuildPermissionPages(entry, helpers.PageRich, min(helpers.EffectiveRichRunes(cfg.RichMaxRunes), 30000)); err != nil {
		return stores.SendResult{MainErr: fmt.Errorf("paginate PermissionRequest: %w", err)}
	}
	snap, _ := bs.PendingWait.GetSnapshot(uuid)
	owner := telegram.Owner{Kind: "approval", SessionID: sessionID, UUID: uuid, ToolID: snap.ToolUseID, ToolName: snap.ToolName, NativeApproval: snap.Backend == "agy"}
	if len(entry.Chunks) > 1 {
		owner.PermissionSource = entry.Source.Raw
		owner.RichLimit = min(helpers.EffectiveRichRunes(cfg.RichMaxRunes), 30000)
	}
	var randomID int64
	prepared := func(id int64) error { randomID = id; return nil }
	text, markup := helpers.PermissionPageView(entry)
	var delivery helpers.RichDelivery
	sent, err := helpers.RetrySendRich(bs.Bot, chat, text, helpers.RichSendOpts{
		Owner: owner, Prepared: prepared, TopicID: topicID,
		Markup:              markup,
		SkipEntityDetection: true,
		LegacyHTML:          text,
		Delivery:            &delivery,
	})
	if errors.Is(err, helpers.ErrLegacyPageLimit) {
		if err := helpers.BuildPermissionPages(entry, helpers.PageLegacy, 0); err != nil {
			return stores.SendResult{MainErr: fmt.Errorf("paginate PermissionRequest: %w", err)}
		}
		if len(entry.Chunks) > 1 {
			owner.PermissionSource = entry.Source.Raw
		}
		text, markup = helpers.PermissionPageView(entry)
		sent, err = helpers.RetrySend(bs.Bot, chat, text, helpers.SendOpts{Owner: owner, Prepared: prepared, TopicID: topicID, HTML: true, Markup: markup})
		delivery.Legacy = true
	}
	if err != nil {
		return stores.SendResult{MainErr: fmt.Errorf("send PermissionRequest: %w", err)}
	}
	if sent == 0 {
		return stores.SendResult{MainErr: errors.New("send PermissionRequest returned no message ID")}
	}
	chatID := chat
	entry.Rich = !delivery.Legacy
	if len(entry.Chunks) > 1 {
		bs.Pages.Store(chatID, sent, sessionID, entry)
	}
	logger.Info(fmt.Sprintf("Permission request sent: tool=%s project=%s tmux=%s (msg_id=%d pages=%d) uuid=%s fmt=%s", data.ToolName, data.Project, data.TmuxTarget, sent, len(entry.Chunks), uuid, pendingCardFormat(entry.Rich)))
	logger.Info(fmt.Sprintf("TG permission message sent full_text:\n%s", text))
	return stores.SendResult{RandomID: randomID, MsgID: sent, ChatID: chatID, TopicID: topicID, MsgText: text, Rich: entry.Rich}
}

// pendingConnectHandler handles POST /pending/connect — streaming long-connection for blocking events.
func pendingConnectHandler(bs *types.BotState, cb Callbacks) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "POST" {
			http.NotFound(w, r)
			return
		}
		uuid := r.URL.Query().Get("uuid")
		if uuid == "" {
			http.Error(w, "missing uuid", 400)
			return
		}
		// Optional reconnect params
		msgIDStr := r.URL.Query().Get("msg_id")
		chatIDStr := r.URL.Query().Get("chat_id")
		topicIDStr := r.URL.Query().Get("topic_id")
		msgTextQ := r.URL.Query().Get("msg_text")
		richQ := r.URL.Query().Get("rich") == "1" // Rich=true when hook reconnects after restart and rich=1 was set
		msgIDQ, _ := strconv.Atoi(msgIDStr)
		chatIDQ, _ := strconv.ParseInt(chatIDStr, 10, 64)
		topicIDQ, _ := strconv.Atoi(topicIDStr)

		// Decode body as raw JSON (keep both the struct and raw for entry.Payload)
		var raw json.RawMessage
		var p helpers.HookPayload
		bodyBytes := make([]byte, 0, 4096)
		buf := make([]byte, 4096)
		for {
			n, err := r.Body.Read(buf)
			if n > 0 {
				bodyBytes = append(bodyBytes, buf[:n]...)
			}
			if err != nil {
				break
			}
		}
		raw = json.RawMessage(bodyBytes)
		if err := json.Unmarshal(bodyBytes, &p); err != nil {
			http.Error(w, "bad request", 400)
			return
		}
		p.TmuxTarget = notify.FormatPaneID(p.TmuxTarget)

		// Set up chunked streaming with per-connection serialization mutex
		w.Header().Set("Content-Type", "application/x-ndjson")
		w.Header().Set("Cache-Control", "no-cache")
		w.Header().Set("X-Accel-Buffering", "no")
		rc := http.NewResponseController(w)
		var writerMu sync.Mutex
		streamOpen := true
		defer func() {
			writerMu.Lock()
			streamOpen = false
			writerMu.Unlock()
		}()
		errStreamClosed := fmt.Errorf("stream closed")
		sendFrame := func(v any) error {
			writerMu.Lock()
			defer writerMu.Unlock()
			if !streamOpen {
				return errStreamClosed
			}
			data, err := json.Marshal(v)
			if err != nil {
				return err
			}
			if _, err := w.Write(append(data, '\n')); err != nil {
				return err
			}
			return rc.Flush()
		}
		// Alias for backward compat within this function
		send := sendFrame

		existing, exists := bs.PendingWait.Get(uuid)
		if exists && (existing.SessionID != p.SessionID || existing.ToolUseID != p.ToolUseID || existing.ToolName != p.ToolName) {
			http.Error(w, "pending owner mismatch", 409)
			return
		}
		if !exists && bs.PendingMsgStore.HasDeferred(uuid) {
			_ = send(stores.WaitEvent{Type: "cancel"})
			return
		}
		bs.PendingWait.BumpGeneration(uuid)
		reattach := false
		if !exists && msgIDQ == 0 && bs.Bot != nil {
			rows, err := bs.Bot.PendingSends(r.Context())
			if err != nil {
				http.Error(w, "pending lookup failed", 500)
				return
			}
			for _, row := range rows {
				o := row.Owner
				if o.Kind != "approval" || o.UUID != uuid {
					continue
				}
				if o.SessionID != p.SessionID || o.ToolID != p.ToolUseID || o.ToolName != p.ToolName || o.NativeApproval {
					http.Error(w, "pending owner mismatch", 409)
					return
				}
				reattach = true
				break
			}
		}
		isReconnect := exists || msgIDQ != 0

		var entry *stores.PendingWaitEntry
		if isReconnect && exists {
			// Reconnect with live store entry — use snapshot to read MsgID safely
			snap, snapOk := bs.PendingWait.GetSnapshot(uuid)
			if snapOk && snap.MsgID == 0 {
				if realMsgID, realChatID, realMsgText, realTopic, ok := bs.PendingMsgStore.Get(uuid); ok && realMsgID != 0 {
					// Backfill under lock so all readers see the updated value
					bs.PendingWait.BackfillMsgID(uuid, realMsgID, realChatID, realTopic, realMsgText)
					snap, _ = bs.PendingWait.GetSnapshot(uuid)
				}
			}
			entry = existing
			logger.Info(fmt.Sprintf("hook reattached: uuid=%s msg_id=%d", uuid, snap.MsgID))
		} else if isReconnect && msgIDQ != 0 {
			// Reconnect after bot restart — store was wiped, rebuild from supplied params.
			// Parse payload fields (Questions, MsgText, PermSuggestions) BEFORE Register.
			entry = &stores.PendingWaitEntry{
				UUID:               uuid,
				MsgID:              msgIDQ,
				ChatID:             chatIDQ,
				TopicID:            topicIDQ,
				ToolName:           p.ToolName,
				ToolUseID:          p.ToolUseID,
				ToolInputCanonical: helpers.CanonicalToolInput(p.ToolInput),
				SessionID:          p.SessionID,
				TmuxTarget:         p.TmuxTarget,
				Payload:            raw,
				Rich:               richQ, // restore persisted Rich flag (default false = legacy for old entries)
			}
			parseEntryFields(entry, &p)
			if msgTextQ != "" {
				entry.MsgText = msgTextQ
			}
			// Seed PendingMsgStore with known coords BEFORE Register so any racing EDIT finds them
			bs.PendingMsgStore.SetAndDrain(uuid, msgIDQ, chatIDQ, entry.MsgText, topicIDQ)
			bs.PendingWait.Register(entry)
			logger.Info(fmt.Sprintf("hook reattached (restart): uuid=%s msg_id=%d rich=%v", uuid, entry.MsgID, richQ))
		} else {
			// First connect — parse payload fields BEFORE Register, then prepare op, TryEnqueue SEND
			entry = &stores.PendingWaitEntry{
				UUID:               uuid,
				ToolName:           p.ToolName,
				ToolUseID:          p.ToolUseID,
				ToolInputCanonical: helpers.CanonicalToolInput(p.ToolInput),
				SessionID:          p.SessionID,
				TmuxTarget:         p.TmuxTarget,
				Payload:            raw,
			}
			parseEntryFields(entry, &p)
			bs.PendingWait.Register(entry)
			if !reattach {
				sendFn, prepErr := preparePendingMessage(bs, cb, entry, nil)
				if prepErr != nil {
					logger.Error(fmt.Sprintf("pendingConnect: preparePendingMessage failed uuid=%s err=%v", uuid, prepErr))
					bs.PendingWait.Remove(uuid)
					http.Error(w, "failed to prepare TG message", 500)
					return
				}
				// Route SEND through per-session FIFO queue to preserve per-session ordering.
				// Fall back to inline execution if the channel is full (ordering degraded in rare saturation).
				if !bs.SessionEvents.TryDispatchAsync(p.SessionID, "send:pending", sendFn) {
					logger.Info(fmt.Sprintf("pendingConnect: SessionEvents full, running send inline uuid=%s", uuid))
					go sendFn()
				}
				logger.Info(fmt.Sprintf("hook connected: uuid=%s tool=%s (SEND dispatched)", uuid, p.ToolName))
			}
		}

		// Deliver any terminal that arrived while no handler was live
		if term := bs.PendingWait.TakeTerminal(uuid); term != nil {
			if send(*term) == nil {
				bs.PendingWait.Remove(uuid)
			} else {
				bs.PendingWait.Push(uuid, *term)
			}
			return
		}

		// Send registered ack — use GetSnapshot for MsgID/ChatID/TopicID/Rich
		type registeredMsg struct {
			Type    string `json:"type"`
			MsgID   int    `json:"msg_id"`
			ChatID  int64  `json:"chat_id"`
			TopicID int    `json:"topic_id"`
			Rich    bool   `json:"rich,omitempty"`
		}
		var regMsgID int
		var regChatID int64
		var regTopicID int
		var regRich bool
		if snap, ok := bs.PendingWait.GetSnapshot(uuid); ok {
			regMsgID = snap.MsgID
			regChatID = snap.ChatID
			regTopicID = snap.TopicID
			regRich = snap.Rich
		}
		if regMsgID == 0 {
			if qMsgID, qChatID, _, qTopicID, ok := bs.PendingMsgStore.Get(uuid); ok && qMsgID != 0 {
				regMsgID = qMsgID
				regChatID = qChatID
				regTopicID = qTopicID
			}
		}
		if err := send(registeredMsg{Type: "registered", MsgID: regMsgID, ChatID: regChatID, TopicID: regTopicID, Rich: regRich}); err != nil {
			logger.Error(fmt.Sprintf("pendingConnect: send registered failed uuid=%s err=%v", uuid, err))
			return
		}

		// Set live and wait for answer or disconnect via BeginLive
		liveSnap, liveCh, liveGen, liveFound := bs.PendingWait.BeginLive(uuid, sendFrame)
		if !liveFound {
			// Entry was swept or cancelled before we got here
			logger.Info(fmt.Sprintf("pendingConnect: entry gone before BeginLive uuid=%s", uuid))
			return
		}
		if regMsgID == 0 && liveSnap.MsgID != 0 && !liveSnap.Resolved {
			writeCardUpdate(sendFrame, stores.SendResult{MsgID: liveSnap.MsgID, ChatID: liveSnap.ChatID, TopicID: liveSnap.TopicID, Rich: liveSnap.Rich, MsgText: liveSnap.MsgText})
		}
		select {
		case ev := <-liveCh:
			bs.PendingWait.ClearLive(uuid, liveGen)
			if send(ev) == nil {
				bs.PendingWait.Remove(uuid)
			} else {
				bs.PendingWait.Push(uuid, ev)
			}
		case <-r.Context().Done():
			bs.PendingWait.ClearLive(uuid, liveGen)
			logger.Info(fmt.Sprintf("hook disconnected: uuid=%s", uuid))
			if config.UpgradeFlagActive() {
				// Upgrade in progress — hook will reconnect; keep entry alive
				return
			}
			// 3-second grace period: if hook reconnects, new generation clears the timer
			capturedGen := liveGen
			capturedUUID := uuid
			go func() {
				time.Sleep(3 * time.Second)
				if bs.PendingWait.CurrentGeneration(capturedUUID) != capturedGen {
					return // hook reconnected — new handler owns it
				}
				waitSnap, snapOk := bs.PendingWait.GetSnapshot(capturedUUID)
				if !snapOk || waitSnap.Resolved {
					return
				}
				// Hook stayed away — cancel via ResolveIfUnresolved (state) + EditOrDefer that enqueues
				// msg:freeze-edit onto the Message FIFO (B.8)
				helpers.FreezeWaitEntryOnDesktop(bs, waitSnap, "❌ Cancelled")
				bs.PendingWait.Remove(capturedUUID)
				logger.Info(fmt.Sprintf("pendingConnect grace expired: cancelled uuid=%s", capturedUUID))
			}()
		}
	}
}

// ScanPendingDir scans for launch state files on bot startup for crash recovery.
// File-based pending handling is removed; reconnecting hooks use /pending/connect.
func ScanPendingDir(bs *types.BotState, cb Callbacks, scanLaunchDir func(*types.BotState)) {
	// Scan launch state files for /bot_new crash recovery
	scanLaunchDir(bs)
}

func writeCardUpdate(write func(any) error, r stores.SendResult) {
	if write != nil {
		_ = write(map[string]any{"type": "update", "msg_id": r.MsgID, "chat_id": r.ChatID, "topic_id": r.TopicID, "msg_text": r.MsgText, "rich": r.Rich})
	}
}

func publishCard(bs *types.BotState, uuid string, r stores.SendResult, write func(any) error) {
	bs.PendingWait.SetRich(uuid, r.Rich)
	live := bs.PendingWait.BackfillMsgID(uuid, r.MsgID, r.ChatID, r.TopicID, r.MsgText)
	if edit := bs.PendingMsgStore.SetAndTakeEdit(uuid, r.MsgID, r.ChatID, r.MsgText, r.TopicID); edit != nil {
		if snap, ok := bs.PendingWait.GetSnapshot(uuid); ok && snap.Backend == "agy" {
			bs.Bot.SendAsync(edit)
		} else {
			edit()
		}
	}
	if write == nil {
		write = live
	}
	writeCardUpdate(write, r)
	if r.RandomID != 0 {
		_ = helpers.FinishPrepared(bs.Bot, r.RandomID, r.MsgID)
	}
}

// CompletePending applies an exact receipt only to its original business owner.
func CompletePending(bs *types.BotState, p telegram.PendingSend) error {
	o := p.Owner
	if o.Kind != "approval" {
		return bs.MessageQueue.Dispatch(o.SessionID, "msg:confirm", func() error {
			bs.MsgIDMap.Confirm(o.InternalID, p.RandomID, o.SessionID, o.ToolID, p.MsgID, p.Payload.Rich)
			return nil
		})
	}
	snap, ok := bs.PendingWait.GetSnapshot(o.UUID)
	if !ok && !bs.PendingMsgStore.HasDeferred(o.UUID) {
		if o.NativeApproval {
			return bs.Bot.Delete(bs.Bot.Context, p.ChatID, p.MsgID)
		}
		return errors.New("waiting for hook reconnect")
	}
	if ok && (snap.SessionID != o.SessionID || snap.ToolUseID != o.ToolID || snap.ToolName != o.ToolName || snap.MsgID != 0 && snap.MsgID != p.MsgID) {
		return errors.New("approval owner mismatch")
	}
	if snap.MsgID == p.MsgID && (snap.ChatID != p.ChatID || snap.TopicID != p.TopicID) {
		return errors.New("approval coordinate mismatch")
	}
	if snap.MsgID == p.MsgID {
		return nil
	}
	text := p.Payload.Text
	if p.Payload.Rich {
		text = p.Payload.LegacyHTML
	}
	if o.PermissionSource != "" {
		entry := &stores.PageEntry{Event: "PermissionRequest", TopicID: p.TopicID, CurrentPage: 1, Rich: p.Payload.Rich, Source: &stores.PageSource{Raw: o.PermissionSource}}
		if kb := p.Payload.Markup; kb != nil {
			for _, row := range kb.Rows {
				if len(row.Buttons) > 0 {
					if cb, ok := row.Buttons[0].Type.(*tg.InlineButtonTypeCallback); ok && strings.HasPrefix(string(cb.Data), "\fperm|") {
						entry.PermRows = append(entry.PermRows, row)
					}
				}
			}
		}
		format := helpers.PageRich
		if !p.Payload.Rich {
			format = helpers.PageLegacy
		}
		if err := helpers.BuildPermissionPages(entry, format, o.RichLimit); err != nil {
			return err
		}
		bs.Pages.Store(p.ChatID, p.MsgID, o.SessionID, entry)
	}
	publishCard(bs, o.UUID, stores.SendResult{MsgID: p.MsgID, ChatID: p.ChatID, TopicID: p.TopicID, MsgText: text, Rich: p.Payload.Rich}, nil)
	return nil
}
