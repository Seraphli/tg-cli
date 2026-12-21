package hooks

import (
	"fmt"
	"time"

	"github.com/Seraphli/tg-cli/cmd/helpers"
	"github.com/Seraphli/tg-cli/cmd/stores"
	"github.com/Seraphli/tg-cli/cmd/types"
	"github.com/Seraphli/tg-cli/internal/logger"
)

// handleMessageDisplay handles the MessageDisplay fast-path: appends delta to the stream store and returns
// immediately — no Telegram I/O inline. The background worker and boundary flushes handle the I/O.
func handleMessageDisplay(bs *types.BotState, cb Callbacks, p *helpers.HookPayload, raw []byte) {
	// Log the full raw payload for MessageDisplay too (the /hook/ handler's Info raw-payload log is skipped
	// for MessageDisplay via the early return). Debug level — MessageDisplay is per-delta/high-frequency, so
	// this is gated behind --debug to avoid Info spam in production.
	logger.Debug(fmt.Sprintf("Raw hook payload [MessageDisplay]: %s", string(raw)))
	if p.SessionID == "" || p.MessageID == "" {
		return // final-with-empty-delta IS still recorded
	}
	// Item 1 (busy TTL): stamp cc activity on every MD (delta + final) so the busy-OR read paths
	// (the busy loop's cc classification) can bridge spinner-less streaming pauses. pi also emits
	// MessageDisplay (different backend tag), so this is gated on backend==cc to avoid a stray entry.
	if p.Backend == "cc" && p.TmuxTarget != "" {
		bs.HookRunning.RecordCCActivity(p.TmuxTarget)
	}
	// Round 8 observability: if a same-prompt MessageDisplay-final lands shortly AFTER a tool
	// notification was sent (no pre-tool text was flushed first), log it as a residual inversion.
	if p.Final && p.PromptID != "" {
		if mark, ok := bs.Streams.GetAndClearLastToolNotify(p.SessionID); ok && mark.PromptID == p.PromptID {
			if d := time.Since(mark.At); d < 3*time.Second {
				logger.Info(fmt.Sprintf("late MD after tool notify: session=%s prompt=%s delay_ms=%d (residual: tool notification preceded this pre-tool text)",
					p.SessionID, p.PromptID, d.Milliseconds()))
			}
		}
	}
	// R9-item3 MD-final trigger: when this is a final delta AND the inject queue has items, open the
	// event-driven routing window (replaces the removed PostToolUse flush). This is a separate concern from
	// the post-Stop late-MD stream handling below (content vs inject trigger) — routeInjectQueue only reads the
	// queue and claims the target exactly-once, so it does not interfere with any delivery branch. Decision
	// on the Hook FIFO; delivery dispatched off it (R5). MD-final can fire multiple times per turn — the
	// exactly-once claim inside routeInjectQueue is the duplicate guard.
	if p.Final && p.TmuxTarget != "" && bs.InjectQueue.HasItems(p.TmuxTarget) {
		cb.RouteInjectQueue(bs, p.TmuxTarget, "")
	}
	logDelta := func() {
		logger.Info(fmt.Sprintf("MessageDisplay delta: session=%s message_id=%s turn_id=%s index=%d final=%v delta=%s",
			p.SessionID, p.MessageID, p.TurnID, p.Index, p.Final, p.Delta))
	}
	// Hot path: existing message_id → append without resolving chat (no LoadCredentials per delta). While the
	// session is Stopped, AppendExisting routes the delta through the post-Stop state machine (commit 18) and
	// returns a PostStopAction that drives the follow-up here (arm the NEW stream / flush on completion / drop
	// a STOP-COPY). A late MD is NO LONGER one-shot direct-sent — it becomes a proper order-gated stream.
	if handled, dropped, post := bs.Streams.AppendExisting(p.SessionID, p.MessageID, p.TurnID, p.Index, p.Delta, p.Final); handled {
		switch post {
		case stores.PostStopDrop:
			logger.Info(fmt.Sprintf("post-stop late MD dropped (stop-copy): session=%s message_id=%s turn_id=%s index=%d",
				p.SessionID, p.MessageID, p.TurnID, p.Index))
			return
		case stores.PostStopDefer:
			return // empty/whitespace delta on an unclassified placeholder — nothing to render yet
		case stores.PostStopNeedsArm:
			// A genuinely-new post-Stop message gained content (P2 arming): resolve chat OUTSIDE locks, then
			// ArmStopped installs the full metadata + appends ss.Order under one DataMu hold. ResolveChat failure
			// removes the entry (map + Order sweep). If already complete (single-delta), flush immediately (P5).
			if p.TmuxTarget != "" && bs.SessionState.FindInfoByTarget(p.TmuxTarget) == nil {
				bs.SessionState.Add(p.SessionID, p.TmuxTarget, p.CWD, p.TranscriptPath)
			}
			chat, topicID := cb.ResolveChat(bs, p.TmuxTarget)
			if chat == 0 {
				bs.Streams.DropStopped(p.SessionID, p.MessageID)
				return
			}
			info := bs.SessionState.FindInfoByTarget(p.TmuxTarget)
			agentName, cwd, backend := "", p.CWD, "cc"
			if info != nil {
				agentName = info.Name
				if info.CWD != "" {
					cwd = info.CWD
				}
				if info.Backend != "" {
					backend = info.Backend
				}
			}
			_, complete := bs.Streams.ArmStopped(p.SessionID, p.MessageID, stores.StreamMeta{
				MessageID: p.MessageID, TurnID: p.TurnID, PromptID: p.PromptID, TmuxTarget: p.TmuxTarget,
				Project: p.Project, CWD: cwd, AgentName: agentName, Backend: backend, ChatID: chat, TopicID: topicID,
			})
			logger.Info(fmt.Sprintf("post-stop late MD accepted (stream): session=%s message_id=%s turn_id=%s index=%d",
				p.SessionID, p.MessageID, p.TurnID, p.Index))
			if complete {
				cb.StreamFlush(bs, p.SessionID, true)
			}
			return
		case stores.PostStopArmedComplete:
			logger.Info(fmt.Sprintf("post-stop late MD accepted (stream): session=%s message_id=%s turn_id=%s index=%d",
				p.SessionID, p.MessageID, p.TurnID, p.Index))
			cb.StreamFlush(bs, p.SessionID, true) // completion boundary (P5): relabel + TryClose
			return
		case stores.PostStopArmedProgress:
			logger.Info(fmt.Sprintf("post-stop late MD accepted (stream): session=%s message_id=%s turn_id=%s index=%d",
				p.SessionID, p.MessageID, p.TurnID, p.Index))
			return // ticker renders the non-final progress (order-gated)
		default: // PostStopNone — not stopped, or a known-sealed / closed drop
			if dropped {
				logger.Info(fmt.Sprintf("MessageDisplay delta dropped: session=%s message_id=%s turn_id=%s index=%d reason=closed_stopped_or_sealed",
					p.SessionID, p.MessageID, p.TurnID, p.Index))
			} else {
				logDelta()
			}
			return
		}
	}
	// First delta of a new message_id: register session only if unknown (SessionState.Add writes sessions.json —
	// keep disk I/O off the per-delta path) + resolve chat once.
	if p.TmuxTarget != "" && bs.SessionState.FindInfoByTarget(p.TmuxTarget) == nil {
		bs.SessionState.Add(p.SessionID, p.TmuxTarget, p.CWD, p.TranscriptPath)
	}
	chat, topicID := cb.ResolveChat(bs, p.TmuxTarget)
	if chat == 0 {
		return
	}
	info := bs.SessionState.FindInfoByTarget(p.TmuxTarget)
	agentName, cwd, backend := "", p.CWD, "cc"
	if info != nil {
		agentName = info.Name
		if info.CWD != "" {
			cwd = info.CWD
		}
		if info.Backend != "" {
			backend = info.Backend
		}
	}
	// AppendDelta sets the per-session NewTextSinceTool flag when this is a new message bubble (f25: that flag
	// now gates ONLY the pre-tool wait-skip; the compact-tool cycle reset keys on SendBelowSinceTool, the
	// placement signal set in flushSession p3). The reset still happens IN the PreToolUse FIFO handler,
	// serialized with Get/Store — no off-FIFO CompactTools.Reset here (that was the race).
	bs.Streams.AppendDelta(p.SessionID, stores.StreamMeta{
		MessageID:  p.MessageID,
		TurnID:     p.TurnID,
		PromptID:   p.PromptID,
		TmuxTarget: p.TmuxTarget,
		Project:    p.Project,
		CWD:        cwd,
		AgentName:  agentName,
		Backend:    backend,
		ChatID:     chat,
		TopicID:    topicID,
	}, p.Index, p.Delta, p.Final)
	logDelta()
}
