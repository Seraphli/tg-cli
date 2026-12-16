package stores

import (
	"fmt"
	"sync"

	"github.com/Seraphli/tg-cli/internal/logger"
	"github.com/Seraphli/tg-cli/internal/telegram"
	"github.com/gotd/td/tg"
)

// ReactionEntry tracks a Telegram message that is showing the ✍ receipt-acknowledgement reaction.
type ReactionEntry struct {
	ChatID int64 `json:"chat_id"`
	MsgID  int   `json:"message_id"`
}

// Acknowledge sets the receipt reaction on the original Telegram message.
func (e ReactionEntry) Acknowledge(bot *telegram.Client) {
	setReaction(bot, e.ChatID, e.MsgID, "✍")
}

// Clear removes the receipt reaction from the original Telegram message.
func (e ReactionEntry) Clear(bot *telegram.Client) {
	setReaction(bot, e.ChatID, e.MsgID)
}

// ReactionTrackerStore tracks messages currently showing the ✍ receipt-acknowledgement reaction,
// keyed by tmux target. The ✍ is set the moment a message is received/injected (RecordPending) and
// cleared once CC has started processing the prompt (ClearReactions, driven by UserPromptSubmit).
type ReactionTrackerStore struct {
	mu      sync.Mutex
	showing map[string][]ReactionEntry
}

// NewReactionTrackerStore creates an empty ReactionTrackerStore.
func NewReactionTrackerStore() *ReactionTrackerStore {
	return &ReactionTrackerStore{
		showing: make(map[string][]ReactionEntry),
	}
}

// RecordPending records a received/injected message for the given tmux target and immediately sets
// the ✍ reaction to acknowledge receipt. The reaction is cleared once CC starts processing the
// prompt (ClearReactions).
func (rt *ReactionTrackerStore) RecordPending(bot *telegram.Client, tmuxTarget string, chatID int64, msgID int) {
	entry := ReactionEntry{ChatID: chatID, MsgID: msgID}
	rt.mu.Lock()
	rt.showing[tmuxTarget] = append(rt.showing[tmuxTarget], entry)
	rt.mu.Unlock()
	entry.Acknowledge(bot)
	logger.Debug(fmt.Sprintf("Reaction set (receipt ack): target=%s msg_id=%d emoji=✍", tmuxTarget, msgID))
}

// TakeReactions removes and returns every tracked reaction entry for the target — the STATE half of the
// clear (B.7). It mutates only the in-memory map (no TG I/O), so it stays on the Hook FIFO; the caller
// enqueues ApplyClear onto the Message FIFO (INV2).
func (rt *ReactionTrackerStore) TakeReactions(tmuxTarget string) []ReactionEntry {
	rt.mu.Lock()
	entries := rt.showing[tmuxTarget]
	delete(rt.showing, tmuxTarget)
	rt.mu.Unlock()
	return entries
}

// ApplyClear removes the ✍ reaction from each captured entry — the pure I/O half of the clear (B.7).
// Runs inside a Message-FIFO op (INV2).
func (rt *ReactionTrackerStore) ApplyClear(bot *telegram.Client, entries []ReactionEntry) {
	for _, e := range entries {
		e.Clear(bot)
	}
	if len(entries) > 0 {
		logger.Debug(fmt.Sprintf("Reactions cleared: cleared=%d", len(entries)))
	}
}

// ClearReactions removes the ✍ reaction from every message recorded for the target and drops the
// records. Called when CC has started processing the prompt (via UserPromptSubmit), so the receipt
// acknowledgement is no longer needed. Retained for the OFF-Hook-FIFO callers (SafeInjectText background
// injects) — the Hook-FIFO PreToolUse path uses the TakeReactions/ApplyClear split instead (B.7).
func (rt *ReactionTrackerStore) ClearReactions(bot *telegram.Client, tmuxTarget string) {
	rt.ApplyClear(bot, rt.TakeReactions(tmuxTarget))
}

func setReaction(bot *telegram.Client, chatID int64, msgID int, emojis ...string) {
	if bot == nil {
		return
	}
	err := bot.WithPeer(bot.Context, chatID, func(peer tg.InputPeerClass) error {
		r := &tg.MessagesSendReactionRequest{Peer: peer, MsgID: msgID}
		list := make([]tg.ReactionClass, 0, len(emojis))
		for _, emoji := range emojis {
			list = append(list, &tg.ReactionEmoji{Emoticon: emoji})
		}
		r.SetReaction(list)
		u, err := bot.MessagesSendReaction(bot.Context, r)
		if u != nil && bot.OnSentUpdates != nil {
			bot.OnSentUpdates(u)
		}
		return err
	})
	if err != nil {
		logger.Warn(fmt.Sprintf("Telegram reaction failed chat=%d msg=%d category=%s", chatID, msgID, telegram.ErrorCategory(err)))
	}
}
