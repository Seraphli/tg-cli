package cmd

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/Seraphli/tg-cli/cmd/helpers"
	"github.com/Seraphli/tg-cli/cmd/hooks"
	"github.com/Seraphli/tg-cli/cmd/stores"
	"github.com/Seraphli/tg-cli/internal/config"
	"github.com/Seraphli/tg-cli/internal/injector"
	"github.com/Seraphli/tg-cli/internal/logger"
	"github.com/Seraphli/tg-cli/internal/pairing"
	"github.com/Seraphli/tg-cli/internal/telegram"
)

// liveBusyState classifies a session's pane; a variable so a test can answer without a live pane.
var liveBusyState = helpers.LiveBusyStateWithTitle

// busyDisplayName returns the session name, or the tmux pane-id (the part of TmuxTarget before
// "@") when the name is empty, so an unnamed session still renders a meaningful busy label.
func busyDisplayName(name, tmuxTarget string) string {
	if name != "" {
		return name
	}
	if t, err := injector.ParseTarget(tmuxTarget); err == nil && t.PaneID != "" {
		return t.PaneID
	}
	return tmuxTarget
}

// busyAction is the per-key action decided by decideBusyAction each 1s tick.
type busyAction int

const (
	busyNone    busyAction = iota
	busyCreate             // no entry, session running → create placeholder + send
	busyRefloat            // running, message sent after SentAt → delete+resend to re-bottom
	busyEdit               // running, 15s since last edit → update elapsed
	busyDelete             // idle → delete the status message at the first idle tick
)

// statusText builds the busy-status message body.
// elapsed==0 renders as "(0s)"; elapsed>0 renders minutes+seconds like "2m15s" or "15s". Waiting renders the
// cc stall banner text with the retry countdown copied from the pane; compacting renders its own text.
func statusText(label string, elapsed time.Duration, state stores.BusyState, countdown string) string {
	var dStr string
	if elapsed <= 0 {
		dStr = "0s"
	} else {
		totalSec := int(elapsed.Seconds())
		m := totalSec / 60
		s := totalSec % 60
		if m > 0 {
			dStr = fmt.Sprintf("%dm%ds", m, s)
		} else {
			dStr = fmt.Sprintf("%ds", s)
		}
	}
	switch state {
	case stores.BusyWaiting:
		return fmt.Sprintf("⚠️ [%s] Waiting for API response · retry in %s (%s)", label, countdown, dStr)
	case stores.BusyApproval:
		return fmt.Sprintf("🔐 [%s] Waiting for approval (%s)", label, dStr)
	case stores.BusyCompacting:
		return fmt.Sprintf("🗜️ [%s] Compacting conversation (%s)", label, dStr)
	}
	return fmt.Sprintf("⏳ [%s] Working… (%s)", label, dStr)
}

// splitKey parses a "chatID:topicID" key into its components. Returns 0,0 on parse error.
func splitKey(key string) (int64, int) {
	parts := strings.SplitN(key, ":", 2)
	if len(parts) != 2 {
		return 0, 0
	}
	chatID, _ := strconv.ParseInt(parts[0], 10, 64)
	topicID, _ := strconv.Atoi(parts[1])
	return chatID, topicID
}

// routeKey returns the canonical key for a (chatID, topicID) pair.
func routeKey(chatID int64, topicID int) string {
	return fmt.Sprintf("%d:%d", chatID, topicID)
}

// routeSnapshot holds the per-key routing state for one 1s tick: how many registered sessions resolve to the
// route, and the state, stall countdown and display name of the last one seen (the only one when sessions == 1).
type routeSnapshot struct {
	sessions          int
	sessionID         string
	state             stores.BusyState
	countdown         string
	name              string
	codexActionTarget string // set only when this tick observes a new native warning
}

// decideBusyAction decides what the busy manager should do for a given key this tick.
// e is nil when no persisted entry exists. state is what the message must show now: idle when the one session of
// this route is not running (a route shared by two or more sessions never runs: it gets no message, like the
// private chat), else working, waiting or compacting.
// lastMark is the most recent FloatMarker timestamp. inBackoff means Telegram is rate-limiting this
// chat. now is the current time.
func decideBusyAction(e *stores.BusyStatusEntry, state stores.BusyState, lastMark time.Time, inBackoff bool, now time.Time) busyAction {
	running := state != stores.BusyIdle
	// No persisted entry.
	if e == nil {
		if running {
			return busyCreate
		}
		return busyNone
	}
	// Entry exists, session running.
	if running {
		// In-flight placeholder (MsgID==0): wait for the create goroutine to complete.
		if e.MsgID == 0 {
			return busyNone
		}
		// Re-float: a real outbound message arrived after the status was last floated, and
		// enough time has passed since the previous float, and no flood backoff is active.
		if lastMark.After(e.SentAt) && now.Sub(e.LastFloatAt) >= 2*time.Second && !inBackoff {
			return busyRefloat
		}
		// Edit: the shown state changed (working, waiting, compacting) this tick, or 15s since the last edit
		// (refreshes the elapsed time and the countdown); no flood backoff.
		if (e.State != state || now.Sub(e.LastEditAt) >= 15*time.Second) && !inBackoff {
			return busyEdit
		}
		return busyNone
	}
	// Entry exists, session idle.
	if e.MsgID == 0 {
		return busyNone
	}
	return busyDelete
}

// startBusyIndicatorLoop runs the dedicated 1s busy-status management loop. It is NOT folded
// into the 3s typing loop: a 3s tick would delete the status message up to 3 s after the session goes idle; the
// 1s tick deletes it within 1 s.
func startBusyIndicatorLoop(ctx context.Context, bs *BotState) {
	ticker := time.NewTicker(1 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			runBusyTick(bs)
		}
	}
}

// notifyCodexTurnError sends ONE Run Error notification when the codex turn that just ended carries an error in
// its rollout file: codex has no hook at an error turn end, so the file is the only source. Called from
// runBusyTick on the busy→idle change of a codex session (once per turn); the read and the send run on the
// Message FIFO so a slow disk never delays the 1s tick. A rollout that cannot be read sends nothing and writes
// one warn line.
func notifyCodexTurnError(bs *BotState, sid string, info stores.SessionInfo) {
	chat, topicID := helpers.ResolveChat(bs.SessionState, info.TmuxTarget)
	if chat == 0 {
		return
	}
	bs.MessageQueue.DispatchAsync(sid, "msg:agent-error-notify", func() error {
		msg, err := helpers.CodexTurnError(info.TranscriptPath)
		if err != nil {
			logger.Warn(fmt.Sprintf("codex run error check: session %s: %v", sid, err))
		}
		if msg != "" {
			// The turn ended on an error and no Stop follows: the held queue no longer holds past it, and the pending
			// lines of an open compact tool message are edited in before the notice goes out below it.
			bs.InjectQueue.ClearHeld(info.TmuxTarget)
			if pending := bs.CompactTools.TakePending(sid); pending != nil {
				hooks.EditCompact(bs, sid, *pending, true)
			}
			sendEventNotification(bs, chat, sid, "AgentError", filepath.Base(info.CWD), info.CWD, info.TmuxTarget, "⚠️ codex run error\n\n"+msg, "", info.Name, topicID)
		}
		return nil
	})
}

func notifyCodexActionRequired(bs *BotState, sid, target string, chatID int64, topicID int) {
	bs.MessageQueue.DispatchAsync(sid, "msg:codex-action-required", func() error {
		chatIDStr := strconv.FormatInt(chatID, 10)
		if chatIDStr == pairing.GetDefaultChatID() || !helpers.OwnsExclusiveSessionRoute(bs.SessionState, sid, target, chatID, topicID) {
			return nil
		}
		info := bs.SessionState.FindInfoByID(sid)
		if info == nil || info.TmuxTarget != target {
			return nil
		}
		sendEventNotification(bs, chatID, sid, "CodexActionRequired", filepath.Base(info.CWD),
			info.CWD, target, "Codex needs your attention. Open the terminal to take action.", "", busyDisplayName(info.Name, target), topicID)
		return nil
	})
}

// runBusyTick executes one 1s tick of the busy indicator manager.
func runBusyTick(bs *BotState) {
	now := time.Now()

	seenTargets := make(map[string]bool)

	// Build per-key route snapshot from live sessions. This loop classifies every session once per tick and
	// stores the state (the UserPromptSubmit hook also stores working at once); every other place reads the
	// stored value.
	privateChat := pairing.GetDefaultChatID()
	snapshot := make(map[string]*routeSnapshot)
	for sid, info := range bs.SessionState.All() {
		target := info.TmuxTarget
		prev, _ := bs.HookRunning.GetBusyState(target)
		state, countdown, codexTitle := liveBusyState(bs.HookRunning, target)
		newCodexAction := codexTitle != "" && bs.SessionState.NoteCodexActionRequired(sid, target, helpers.IsCodexActionRequiredTitle(codexTitle))
		if info.Backend == "agy" && bs.PendingWait != nil {
			if pending, ok := bs.PendingWait.FindByTmuxTarget(target); ok && pending.SessionID == sid {
				state, countdown = stores.BusyApproval, ""
			}
		}
		bs.HookRunning.SetBusyState(target, state, countdown)
		seenTargets[target] = true

		// A codex turn that ended on an API error leaves no hook: its rollout file holds the error.
		if prev != stores.BusyIdle && state == stores.BusyIdle && info.Backend == "codex" {
			notifyCodexTurnError(bs, sid, info)
		}
		if prev != stores.BusyIdle && state == stores.BusyIdle && info.Backend == "agy" &&
			helpers.DetectBackend(target) == "agy" && bs.InjectQueue.HasItems(target) {
			go flushInjectQueue(bs, target, "")
		}

		chat, topic := helpers.ResolveChat(bs.SessionState, target)
		// The private chat (the paired user's own chat) gets no busy status message: a stored one is deleted at the
		// first idle tick like any route with nothing running.
		if chat == 0 || strconv.FormatInt(chat, 10) == privateChat {
			continue
		}
		key := routeKey(chat, topic)
		rs := snapshot[key]
		if rs == nil {
			rs = &routeSnapshot{}
			snapshot[key] = rs
		}
		rs.sessions++
		rs.sessionID = sid
		rs.state, rs.countdown, rs.name = state, countdown, busyDisplayName(info.Name, target)
		if newCodexAction {
			rs.codexActionTarget = target
		}
	}
	// Drop the stored state of targets no longer in SessionState (dead sessions).
	bs.HookRunning.PruneBusyStates(seenTargets)

	// Key set = UNION of snapshot keys and persisted keys so removed sessions still drive
	// their old status to idle-delete.
	allKeys := make(map[string]bool)
	for k, rs := range snapshot {
		allKeys[k] = true
		if rs.sessions == 1 && rs.codexActionTarget != "" {
			chatID, topicID := splitKey(k)
			if chatID < 0 {
				notifyCodexActionRequired(bs, rs.sessionID, rs.codexActionTarget, chatID, topicID)
			}
		}
	}

	cfg, err := config.LoadAppConfig()
	if err != nil {
		logger.Warn("busy indicator: LoadAppConfig failed: " + err.Error())
		return
	}
	for _, e := range bs.BusyStatus.GetAll() {
		allKeys[routeKey(e.ChatID, e.TopicID)] = true
	}

	for key := range allKeys {
		key := key // capture for goroutine
		bs.Bot.SendAsync(func() {
			if !bs.BusyStatus.TryBeginAction(key) {
				return
			}
			defer bs.BusyStatus.EndAction(key)

			chatID, topicID := splitKey(key)
			if chatID == 0 {
				return
			}

			var ep *stores.BusyStatusEntry
			if entry, ok := bs.BusyStatus.Get(chatID, topicID); ok {
				e := entry
				ep = &e
			}

			rs := snapshot[key]
			// A route shared by two or more registered sessions gets no busy status message (like the private
			// chat): it never runs, so a stored message is deleted at the first idle tick.
			shown := stores.BusyIdle
			if rs != nil && rs.sessions == 1 {
				shown = rs.state
			}
			running := shown != stores.BusyIdle
			label, countdown := "", ""
			if running {
				label, countdown = rs.name, rs.countdown
			}

			if !cfg.BusyIndicatorEnabled() {
				shown = stores.BusyIdle
				running = false
			}
			lastMark := time.Time{}
			if helpers.FloatMarker != nil {
				lastMark = helpers.FloatMarker.LastMark(chatID, topicID)
			}
			inBackoff := false
			if helpers.FloodBackoff != nil {
				inBackoff = helpers.FloodBackoff.InBackoff(chatID, now)
			}

			action := decideBusyAction(ep, shown, lastMark, inBackoff, now)
			// Never transfer an existing message's button to a different session. Empty owners include
			// legacy entries and consumed buttons; delete first and let the next tick create a new message.
			if ep != nil && (!running || ep.SessionID != rs.sessionID || (ep.MsgID == 0 && ep.RandomID == 0)) {
				action = busyDelete
			}
			switch action {
			case busyCreate, busyRefloat:
				start := now
				if action == busyRefloat {
					if err := bs.Bot.Delete(bs.Bot.Context, chatID, ep.MsgID); err != nil {
						logger.Warn("busy refloat: delete failed")
						return
					}
					start = ep.StartedAt
				} else if _, created, err := bs.BusyStatus.Reserve(chatID, topicID); err != nil || !created {
					if err != nil {
						logger.Warn("busy reservation failed")
					}
					return
				}
				e := stores.BusyStatusEntry{ChatID: chatID, TopicID: topicID, StartedAt: start, SessionID: rs.sessionID, State: shown}
				if err := bs.BusyStatus.Update(e); err != nil {
					logger.Warn("busy placeholder failed")
					return
				}
				id, err := helpers.RetrySendNoFloat(bs.Bot, chatID, statusText(label, now.Sub(start), shown, countdown), helpers.SendOpts{
					TopicID: topicID, Silent: true, Markup: helpers.BusyInterruptKeyboard(),
					Owner:    telegram.Owner{Kind: "busy", SessionID: e.SessionID, StartedAt: start, State: int(shown)},
					Prepared: func(randomID int64) error { e.RandomID = randomID; return bs.BusyStatus.Update(e) },
				})
				if err != nil {
					var pending *telegram.PendingError
					if !errors.As(err, &pending) {
						if bs.BusyStatus.Delete(chatID, topicID) != nil {
							logger.Warn("busy placeholder removal failed")
						}
					}
					return
				}
				if err := acceptBusy(bs, e, id); err != nil {
					_ = bs.Bot.Retry(context.WithoutCancel(bs.Bot.Context), e.RandomID)
					return
				}
				_ = helpers.FinishPrepared(bs.Bot, e.RandomID, id)
				if action == busyCreate {
					logger.Info(fmt.Sprintf("busy status sent chat=%d topic=%d msg_id=%d label=%q", chatID, topicID, id, label))
				} else {
					logger.Info(fmt.Sprintf("busy status re-floated chat=%d topic=%d new_msg_id=%d label=%q", chatID, topicID, id, label))
				}
			case busyEdit:
				elapsed := now.Sub(ep.StartedAt)
				if err := helpers.RetryEdit(bs.Bot, telegram.MessageAt(chatID, ep.MsgID), statusText(label, elapsed, shown, countdown), helpers.SendOpts{Markup: helpers.BusyInterruptKeyboard()}); err != nil {
					if bs.Bot.MessageAbsent(bs.Bot.Context, chatID, ep.MsgID) {
						_ = bs.BusyStatus.Delete(chatID, topicID)
					}
					return
				}
				ep.State, ep.LastEditAt = shown, time.Now()
				if bs.BusyStatus.Update(*ep) != nil {
					logger.Warn("busy edit persistence failed")
					return
				}
				logger.Info(fmt.Sprintf("busy status edited chat=%d topic=%d msg_id=%d elapsed=%v", chatID, topicID, ep.MsgID, elapsed))
			case busyDelete:
				if err := removeBusy(bs, *ep); err != nil {
					logger.Warn("busy status delete failed")
					return
				}
				reason := "session idle"
				if running {
					reason = "expired owner"
				}
				logger.Info(fmt.Sprintf("busy status deleted chat=%d topic=%d msg_id=%d (%s)", chatID, topicID, ep.MsgID, reason))
			}
		})
	}
}

func acceptBusy(bs *BotState, e stores.BusyStatusEntry, id int) error {
	now := time.Now()
	e.MsgID, e.SentAt, e.LastEditAt, e.LastFloatAt = id, now, now, now
	return bs.BusyStatus.Update(e)
}

func removeBusy(bs *BotState, e stores.BusyStatusEntry) error {
	b := bs.Bot
	if e.MsgID > 0 {
		if err := b.Delete(b.Context, e.ChatID, e.MsgID); err != nil {
			return err
		}
	} else if e.RandomID != 0 {
		if err := b.Park(b.Context, e.RandomID); err != nil {
			return err
		}
	}
	return bs.BusyStatus.Delete(e.ChatID, e.TopicID)
}

// Match a crash between Prepare and the JSON update by the exact reservation.
func restoreBusyStatus(bs *BotState) error {
	b := bs.Bot
	if err := bs.BusyStatus.Load(b.BotID); err != nil {
		return err
	}
	rows, err := b.PendingSends(b.Context)
	if err != nil {
		return err
	}
	for _, p := range rows {
		if p.Owner.Kind != "busy" || p.Owner.Superseded {
			continue
		}
		e, ok := bs.BusyStatus.Get(p.ChatID, p.TopicID)
		if ok && e.SessionID == p.Owner.SessionID && e.StartedAt.Equal(p.Owner.StartedAt) && (e.RandomID == 0 || e.RandomID == p.RandomID) {
			if e.MsgID > 0 && e.MsgID == p.MsgID {
				if err := helpers.FinishPrepared(b, p.RandomID, p.MsgID); err != nil {
					return err
				}
				continue
			}
			e.RandomID = p.RandomID
			if err := bs.BusyStatus.Update(e); err != nil {
				return err
			}
		} else if err := b.Park(b.Context, p.RandomID); err != nil {
			return err
		}
	}
	for _, e := range bs.BusyStatus.GetAll() {
		if e.MsgID == 0 && e.RandomID != 0 {
			p, err := b.Pending(b.Context, e.RandomID)
			if err == nil && !p.Owner.Superseded && p.Owner.Kind == "busy" && p.ChatID == e.ChatID && p.TopicID == e.TopicID && p.Owner.SessionID == e.SessionID && e.StartedAt.Equal(p.Owner.StartedAt) {
				info := bs.SessionState.FindInfoByID(e.SessionID)
				if info != nil {
					state, countdown, _ := liveBusyState(bs.HookRunning, info.TmuxTarget)
					if info.Backend == "agy" && bs.PendingWait != nil {
						if pending, ok := bs.PendingWait.FindByTmuxTarget(info.TmuxTarget); ok && pending.SessionID == e.SessionID {
							state, countdown = stores.BusyApproval, ""
						}
					}
					bs.HookRunning.SetBusyState(info.TmuxTarget, state, countdown)
				}
				valid, err := busyOwnerLive(bs, e)
				if err != nil {
					return err
				}
				if valid {
					continue
				}
			} else if err != nil && !errors.Is(err, sql.ErrNoRows) {
				return err
			} else {
				// Never park a row referenced by a stale or malformed card.
				e.RandomID = 0
			}
		}
		if err := removeBusy(bs, e); err != nil {
			logger.Warn("busy startup sweep failed")
		}
	}
	return nil
}

func busyOwnerLive(bs *BotState, e stores.BusyStatusEntry) (bool, error) {
	cfg, err := config.LoadAppConfig()
	if err != nil {
		return false, err
	}
	info := bs.SessionState.FindInfoByID(e.SessionID)
	if !cfg.BusyIndicatorEnabled() || info == nil || strconv.FormatInt(e.ChatID, 10) == pairing.GetDefaultChatID() || !helpers.OwnsExclusiveSessionRoute(bs.SessionState, e.SessionID, info.TmuxTarget, e.ChatID, e.TopicID) {
		return false, nil
	}
	state, _ := bs.HookRunning.GetBusyState(info.TmuxTarget)
	return state != stores.BusyIdle, nil
}

func completeBusy(ctx context.Context, bs *BotState, p telegram.PendingSend) error {
	key := routeKey(p.ChatID, p.TopicID)
	if !bs.BusyStatus.TryBeginAction(key) {
		return errors.New("busy action in progress")
	}
	defer bs.BusyStatus.EndAction(key)
	e, ok := bs.BusyStatus.Get(p.ChatID, p.TopicID)
	same := ok && e.BotID == bs.Bot.BotID && e.RandomID == p.RandomID && e.SessionID == p.Owner.SessionID && e.StartedAt.Equal(p.Owner.StartedAt)
	if same && !p.Owner.Superseded {
		valid, err := busyOwnerLive(bs, e)
		if err != nil {
			return err
		}
		if valid {
			if e.MsgID == p.MsgID {
				return nil
			}
			if e.MsgID == 0 {
				return acceptBusy(bs, e, p.MsgID)
			}
		}
	}
	if err := bs.Bot.Delete(ctx, p.ChatID, p.MsgID); err != nil {
		return err
	}
	if same && (e.MsgID == 0 || e.MsgID == p.MsgID) {
		return bs.BusyStatus.Delete(p.ChatID, p.TopicID)
	}
	return nil
}
