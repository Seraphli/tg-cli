package hooks

import (
	"fmt"
	"strings"

	"github.com/Seraphli/tg-cli/cmd/helpers"
	"github.com/Seraphli/tg-cli/cmd/stores"
	"github.com/Seraphli/tg-cli/cmd/types"
	"github.com/Seraphli/tg-cli/internal/config"
	"github.com/Seraphli/tg-cli/internal/logger"
	"github.com/Seraphli/tg-cli/internal/notify"
	"github.com/Seraphli/tg-cli/internal/telegram"
)

func handleStop(bs *types.BotState, cb Callbacks, p *helpers.HookPayload, chat int64, cwdForRoute, hookAgentName string, hookTopicID int) {
	if p.TmuxTarget != "" {
		bs.HookRunning.SetIdle(p.TmuxTarget)
		bs.HookRunning.ClearCCActivity(p.TmuxTarget)
		cb.TypingLog("state: event=Stop target=%s state=idle", p.TmuxTarget)
		bs.StopCooldown.Record(p.TmuxTarget)
		// The turn is over: a held queue (a slash command went in, later items wait) no longer holds past it.
		bs.InjectQueue.ClearHeld(p.TmuxTarget)
	}
	if chat != 0 {
		// S9a: discard the compact entry (Hook FIFO) before any message below is enqueued, so its pending
		// lines are edited in first; the ordered map-delete follows on the Message FIFO.
		resetCompactAndScheduleDelete(bs, p.SessionID)
		body := p.LastAssistantMessage
		stopOwner := telegram.Owner{Kind: "stop", SessionID: p.SessionID, TurnID: p.TurnID, PromptID: p.PromptID, MessageID: p.MessageID}
		// Only codex Updates read the transcript: the final reply goes out below, so it counts as handled
		if p.Backend == "codex" && p.SessionID != "" && p.TranscriptPath != "" {
			recordCodexOffset(bs, p)
		}
		// Codex uses transcript-based body; CC uses streaming flush
		if p.Backend == "codex" {
			sendCodexStop(bs, cb, p, chat, cwdForRoute, hookAgentName, hookTopicID, body, stopOwner)
		} else {
			// S10 Stop terminal state machine (no MD-waits): install the authoritative
			// last_assistant_message as the last stream entry (FinalizeLastWithText), then take a
			// terminal outcome WITHOUT any drainUntilComplete / stop-MD-grace / AwaitEntryOrStop wait.
			// The Hook FIFO holds NO stream lock while sync-Dispatching onto the Message FIFO. Every
			// branch ends in MarkStopped (guarantee).
			finalizeRes := bs.Streams.FinalizeLastWithText(p.SessionID, body)
			if finalizeRes == stores.FinalizeNoEntry && body != "" {
				directBody := body
				directChat := chat
				bs.MessageQueue.Dispatch(p.SessionID, "msg:stop-direct", func() error {
					cb.SendEventNotification(bs, directChat, p.SessionID, "Stop", p.Project, cwdForRoute, p.TmuxTarget, directBody, "", hookAgentName, hookTopicID, stopOwner)
					return nil
				})
				bs.Streams.MarkStopped(p.SessionID)
				logger.Info(fmt.Sprintf("Stop terminal: outcome=direct_send session=%s", p.SessionID))
			} else {
				if finalizeRes == stores.FinalizeSealedMismatch && body != "" {
					stopOwner.Mismatch = true
					// The sealed last stream entry carries an EARLIER message (a distinct post-tool text that
					// raced Stop and was dropped). Direct-send the Stop authoritative text so it is not lost;
					// the StreamFlush below still relabels the sealed entry and runs MarkStopped. A late MD of this
					// reply (any cut, any order) lies inside LastStopBody, so stoppedMachine does not send it again.
					directBody := body
					directChat := chat
					bs.MessageQueue.Dispatch(p.SessionID, "msg:stop-direct", func() error {
						cb.SendEventNotification(bs, directChat, p.SessionID, "Stop", p.Project, cwdForRoute, p.TmuxTarget, directBody, "", hookAgentName, hookTopicID, stopOwner)
						return nil
					})
					logger.Info(fmt.Sprintf("Stop terminal: outcome=direct_send_sealed_mismatch session=%s", p.SessionID))
				}
				cb.StreamFlush(bs, p.SessionID, true)
			}
		}
		// Forward Stop output to @ channel targets
		if hookAgentName != "" && body != "" {
			cfg, _ := config.LoadAppConfig()
			dn := cfg.DisplayName
			if dn == "" {
				dn = "User"
			}
			atTargets := bs.AtChannels.GetTargets(hookAgentName)
			buffered := bs.AtChannels.FlushBufferEntries(hookAgentName)
			for _, peerName := range atTargets {
				peerInfo := bs.SessionState.FindByName(peerName)
				if peerInfo == nil {
					continue
				}
				var historyLines []string
				for _, entry := range buffered {
					historyLines = append(historyLines, fmt.Sprintf("[%s → %s]: %s", hookAgentName, dn, entry))
				}
				triggerLine := fmt.Sprintf("[%s → %s]: %s", hookAgentName, dn, body)
				content := helpers.BuildAtForwardContent(strings.Join(historyLines, "\n"), triggerLine)
				instructions := fmt.Sprintf("`%s` completed a task. The update below has a READ-ONLY PRIOR CONTEXT block (lines prefixed `HISTORY> `, reference only) and a LIVE TRIGGER block (lines prefixed `TRIGGER> `) with the latest output.", hookAgentName)
				msg := helpers.BuildAtMsg(hookAgentName, peerName, instructions, content)
				logger.Info(fmt.Sprintf("@ forward: %s → %s body_len=%d content=%s", hookAgentName, peerName, len(content), content))
				go func(target, text, instr, cnt, peer string) {
					p := helpers.SafeInjectTextParams{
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
					helpers.SafeInjectText(p, target, text)
					peerChat, peerTopicID := cb.ResolveChat(bs, target)
					if peerChat != 0 {
						sendOpts := helpers.SendOpts{TopicID: peerTopicID}
						targetHeader := helpers.BuildAtHeader(hookAgentName, peer) + "\n---\n" + instr + "\n---\n"
						helpers.SendPagedForward(bs.Bot, peerChat, targetHeader, cnt, bs.Pages, "", sendOpts)
					}
				}(peerInfo.TmuxTarget, msg, instructions, content, peerName)
			}
		}
		bs.SessionWatch.Notify(hookAgentName, stores.WatchEvent{
			Event:   "Stop",
			Agent:   hookAgentName,
			Summary: "Task completed",
			Detail:  body,
		})
		// R10-item1: only an MD-final opens the routing window; Stop is a routing SIGNAL within an
		// already-armed window, never an independent trigger. If no window is armed, SignalEvent is a
		// no-op (returns false) and the idle ticker is the only fallback for turns with no MD-final.
		if p.TmuxTarget != "" && bs.InjectQueue.HasItems(p.TmuxTarget) {
			bs.InjectRoute.SignalEvent(p.TmuxTarget, "Stop", "")
		}
		// Check for CC version update after session becomes idle
		if p.TmuxTarget != "" {
			go cb.CheckSessionVersion(bs, p.TmuxTarget)
		}
	}
}
