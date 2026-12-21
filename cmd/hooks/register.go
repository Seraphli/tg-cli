package hooks

import (
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/Seraphli/tg-cli/cmd/helpers"
	"github.com/Seraphli/tg-cli/cmd/stores"
	"github.com/Seraphli/tg-cli/cmd/types"
	"github.com/Seraphli/tg-cli/internal/logger"
	"github.com/Seraphli/tg-cli/internal/notify"
)

// budget and b2Floor restore the boss-approved 56e071f tool-boundary values that were silently replaced by a
// worker-chosen boundaryGrace=250ms during the dual-FIFO rework (boss f23 restoration order). budget is the
// B3 timeout — the absolute-deadline ceiling (added to the PreToolUse ingress arrivedAt) for a lagging pre-tool
// MessageDisplay: eligible MD arriving at or before ptu.arrivedAt + budget are drained/waited-for before the
// tool notification so their text renders first. b2Floor is the early-exit floor — a queued-boundary
// (fast-tool / next-tool) resolution must NOT resolve the S6 wait before ptu.arrivedAt + b2Floor, so a lagging
// pre-tool MD still has until the floor to land and win (drain); an eligible pre-tool MD wins at ANY time,
// including inside the floor.
const budget = 1500 * time.Millisecond
const b2Floor = 500 * time.Millisecond

// Register registers all POST /hook/* and /pending/* endpoints on mux.
func Register(mux *http.ServeMux, bs *types.BotState, port int, cb Callbacks) {
	mux.HandleFunc("/pending/connect", pendingConnectHandler(bs, cb))
	mux.HandleFunc("/hook/", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "POST" {
			http.NotFound(w, r)
			return
		}
		event := strings.TrimPrefix(r.URL.Path, "/hook/")
		p, raw, err := helpers.ParseHookPayload(r)
		if err != nil {
			http.Error(w, "bad request", 400)
			return
		}
		if p.Backend == "agy" {
			if !normalizeAGYTarget(p) {
				w.WriteHeader(http.StatusOK)
				return
			}
		} else {
			p.TmuxTarget = notify.FormatPaneID(p.TmuxTarget)
		}
		// Normalise pi's lowercase tool names onto the canonical CC names ONCE at ingest, before p.ToolName's
		// first use, so all downstream CC logic (ShouldNotifyTool/knownTools, BuildCompactToolLine, the Tools
		// menu, PendingWait match) applies unchanged. The archived `raw` payload keeps pi's actual name. `ls`
		// stays lowercase (no CC analogue) so it keeps falling through to the "Other" bucket.
		if p.Backend == "pi" {
			p.ToolName = helpers.NormalizePiToolName(p.ToolName)
		}
		// Capture the ingress arrival time IMMEDIATELY after parse + FormatPaneID. This is the authoritative
		// best-effort arrival stamp — carried into the queued job metadata (drain eligibility deadline) and
		// stamped onto the archive ts (RecordHookEventAt) so archive ORDER BY ts == arrival order even though
		// event_id reflects drain-perturbed handler-execution order.
		arrivedAt := time.Now()
		// Decided at arrival, not when the job runs: the reply no longer waits for the job, so a turn-2 prompt can
		// register (off the FIFO) before the Stop or UserPromptSubmit job of the earlier event runs, and a
		// SessionStart of a new id on the same pane can drop the old id before its SessionEnd job runs. The cancels
		// freeze only the prompts that exist now (FreezeWaitEntryOnDesktop is exactly-once); the same holds for PreToolUse of an earlier turn.
		switch {
		case p.Backend == "agy":
			// The native UI owns this pending dialog. Its observer closes it.
		case event == "Stop" || event == "UserPromptSubmit":
			CancelPendingWaitBySession(bs, p.SessionID, "", "", "")
		case event == "PreToolUse":
			// Skips this tool's own entry: its PermissionRequest can register before this PreToolUse arrives.
			CancelPendingWaitBySession(bs, p.SessionID, p.ToolName, helpers.CanonicalToolInput(p.ToolInput), p.ToolUseID)
		}
		// SessionEnd of a session that is known now is handled even if a new id has dropped it when the job runs.
		endKnown := event == "SessionEnd" && bs.SessionState.FindInfoByID(p.SessionID) != nil
		// ENQUEUE IMMEDIATELY (S0 ordering reservation, rev 14 BLOCKER1): the Dispatch onto the Hook FIFO is the
		// per-session ordering reservation, done BEFORE any archive I/O — a slow SQLite write cannot reorder the
		// reservation — and the reply (200 below) follows the enqueue, not the job. ALL hooks (incl.
		// MessageDisplay) are serialized through this FIFO; the archive write, the MessageDisplay branch,
		// re-register, prelude, and switch all run INSIDE the job.
		bs.SessionEvents.DispatchWithMeta(p.SessionID, stores.JobInput{
			Label: "hook:" + event, Event: event, PromptID: p.PromptID,
			MessageID: p.MessageID, Index: p.Index, Final: p.Final, Delta: p.Delta, ArrivedAt: arrivedAt,
		}, func() error {
			// Archive every hook event (Change 2) at the TOP of the queued handler, stamping the ingress
			// arrivedAt at ns precision (RecordHookEventAt). Degraded-mode: log + continue, never block the hook.
			if helpers.Archive != nil {
				if aerr := helpers.Archive.RecordHookEventAt(event, p.SessionID, p.MessageID, p.TurnID, p.PromptID, raw, arrivedAt); aerr != nil {
					logger.Warn("message archive: RecordHookEventAt failed: " + aerr.Error())
				}
			}
			// MessageDisplay is now processed ON the Hook FIFO (S0) — no TG I/O, appends the delta and returns.
			if event == "MessageDisplay" {
				handleMessageDisplay(bs, cb, p, raw)
				return nil
			}
			logger.Info(fmt.Sprintf("Raw hook payload [%s]: %s", event, string(raw)))
			// Re-register session on any hook event (survives bot restart)
			// Exclude SessionStart (handled inside switch after filter) and SessionEnd
			if p.Backend == "agy" {
				if ok, err := registerAGYHookSession(bs, p, event); !ok {
					return err
				}
			} else if event != "SessionEnd" && event != "SessionStart" && p.SessionID != "" && p.TmuxTarget != "" {
				bs.SessionState.Add(p.SessionID, p.TmuxTarget, p.CWD, p.TranscriptPath)
				if p.Backend != "" {
					bs.SessionState.SetBackend(p.SessionID, p.Backend)
				}
			}
			// Use stored session CWD for routing to avoid drift from cd commands in CC
			cwdForRoute := p.CWD
			hookInfo := bs.SessionState.FindInfoByTarget(p.TmuxTarget)
			if hookInfo != nil && hookInfo.CWD != "" {
				cwdForRoute = hookInfo.CWD
			}
			hookAgentName := ""
			if hookInfo != nil {
				hookAgentName = hookInfo.Name
			}
			chat, hookTopicID := cb.ResolveChat(bs, p.TmuxTarget)
			if p.Backend == "agy" && handleAGYEvent(bs, cb, p, event, chat, cwdForRoute, hookAgentName, hookTopicID) {
				return nil
			}
			switch event {
			case notify.PostCompactEvent:
				queueCompactionNotice(bs, cb, p, chat, cwdForRoute, hookAgentName, hookTopicID)
			case "SessionStart":
				handleSessionStart(bs, cb, p, chat, cwdForRoute, hookAgentName, hookTopicID)
			case "SessionEnd":
				handleSessionEnd(bs, cb, p, chat, cwdForRoute, hookAgentName, hookTopicID, endKnown)
			case "UserPromptSubmit":
				handleUserPromptSubmit(bs, cb, p)
			case "Stop":
				handleStop(bs, cb, p, chat, cwdForRoute, hookAgentName, hookTopicID)
			case "StopFailure":
				handleCCStopFailure(bs, cb, p, chat, cwdForRoute, hookAgentName, hookTopicID)
			case "agent_start":
				handlePiAgentStart(bs, cb, p)
			case "agent_idle":
				handlePiAgentIdle(bs, cb, p, chat, cwdForRoute, hookAgentName, hookTopicID)
			case "agent_retry":
				handlePiAgentRetry(bs, cb, p)
			case "PreToolUse":
				handlePreToolUse(bs, cb, p, chat, cwdForRoute, hookAgentName, hookTopicID, arrivedAt)
			case "PostToolUse", "PostToolUseFailure":
				handlePostToolUse(bs, p, event, cwdForRoute, hookAgentName)
			case "PermissionRequest":
				// PermissionRequest is now handled via file-based communication
				// hook.go writes pending file and polls for answer
				// This handler is no longer used by hook.go, but kept for backward compatibility
				logger.Info(fmt.Sprintf("PermissionRequest received via HTTP (legacy path): tool=%s", p.ToolName))
				return nil
			default:
				// Unknown event — send notification if possible.
				// §F #7: route the default/unknown-event notification onto the Message FIFO (DispatchAsync — the
				// msg_id is not reused).
				if chat != 0 {
					body := cb.ProcessTranscriptUpdates(bs, p.SessionID, p.TranscriptPath)
					defChat := chat
					defEvent := event
					defBody := body
					flushCompactPending(bs, p.SessionID)
					bs.MessageQueue.DispatchAsync(p.SessionID, "msg:default-notify", func() error {
						cb.SendEventNotification(bs, defChat, p.SessionID, defEvent, p.Project, cwdForRoute, p.TmuxTarget, defBody, "", hookAgentName, hookTopicID)
						return nil
					})
				}
			}
			return nil
		})
		w.WriteHeader(200)
	})
}

func queueCompactionNotice(bs *types.BotState, cb Callbacks, p *helpers.HookPayload, chat int64, cwd, name string, topic int) {
	if chat == 0 || p.SessionID == "" || p.TmuxTarget == "" {
		return
	}
	resetCompactAndScheduleDelete(bs, p.SessionID)
	bs.MessageQueue.DispatchAsync(p.SessionID, "msg:compaction-notice", func() error {
		cb.SendEventNotification(bs, chat, p.SessionID, notify.PostCompactEvent, p.Project, cwd, p.TmuxTarget, "Conversation compacted.", "", name, topic)
		return nil
	})
}

func readHookContextUsage(bs *types.BotState, p *helpers.HookPayload) (helpers.ContextUsage, bool) {
	info := bs.SessionState.FindInfoByID(p.SessionID)
	if (info == nil || info.Backend == "" || info.TranscriptPath == "") && p.Backend == "codex" && p.TranscriptPath != "" {
		info = &stores.SessionInfo{Backend: p.Backend, TmuxTarget: p.TmuxTarget, TranscriptPath: p.TranscriptPath}
	}
	return helpers.ReadSessionContextUsage(p.SessionID, info)
}
