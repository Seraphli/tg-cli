package handlers

// helpers.go contains internal helper functions for the handlers package.
// These bridge cmd/helpers functions with BotState fields.

import (
	"fmt"
	"strings"
	"time"

	"github.com/Seraphli/tg-cli/cmd/helpers"
	"github.com/Seraphli/tg-cli/cmd/hooks"
	"github.com/Seraphli/tg-cli/cmd/stores"
	"github.com/Seraphli/tg-cli/cmd/types"
	"github.com/Seraphli/tg-cli/internal/injector"
	"github.com/Seraphli/tg-cli/internal/notify"
	"github.com/gotd/td/tg"
)

// injectParams builds the SafeInjectTextParams of the bot's stores.
func injectParams(bs *types.BotState) helpers.SafeInjectTextParams {
	return helpers.SafeInjectTextParams{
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
		ResolveChat: func(target string) (int64, int) {
			return helpers.ResolveChat(bs.SessionState, target)
		},
		FormatPaneID: notify.FormatPaneID,
	}
}

// safeInjectText is a convenience wrapper that injects text with the SafeInjectTextParams of the bot.
func safeInjectText(bs *types.BotState, tmuxTarget string, text string, submit ...bool) error {
	return helpers.SafeInjectText(injectParams(bs), tmuxTarget, text, submit...)
}

// extractTarget returns the raw tmux target string from a TG message text (strips emoji prefix).
func extractTarget(target string) string {
	return notify.FormatPaneID(target)
}

// checkSessionAlive checks if a tmux session still exists; cleans up dead sessions.
func checkSessionAlive(bs *types.BotState, tmuxTarget string) bool {
	return helpers.CheckSessionAlive(tmuxTarget, func(t string) {
		helpers.CleanDeadSession(bs.SessionState, bs.Pages, bs.SessionCounts, bs.InjectQueue, bs.HookRunning, t)
	})
}

// recordPending sets the ✍ receipt-acknowledgement reaction on a received message; it is cleared
// once CC starts processing the prompt (ClearReactions).
func recordPending(bs *types.BotState, tmuxTarget string, chatID int64, msgID int) {
	bs.ReactionTracker.RecordPending(bs.Bot, tmuxTarget, chatID, msgID)
}

// handleStalePending checks if a pending entry is stale (wait store entry missing).
func handleStalePending(bs *types.BotState, uuid string) bool {
	// With the wait store, stale = entry not in wait store
	if _, ok := bs.PendingWait.Get(uuid); !ok {
		helpers.CleanupPendingState(bs, 0, uuid, "wait entry missing")
		return true
	}
	return false
}

// doCancelPerm cancels a PermissionRequest (TG-button path — real msgID from callback).
func doCancelPerm(bs *types.BotState, snap stores.EntrySnapshot) string {
	return helpers.DoCancelPerm(bs, func(text string) (*injector.TmuxTarget, error) {
		return helpers.ExtractTmuxTargetFromText(text)
	}, snap)
}

// doDecidePerm resolves a PermissionRequest (TG-button path — real msgID from callback).
func doDecidePerm(bs *types.BotState, snap stores.EntrySnapshot, decision string) (*helpers.PermDecision, error) {
	return helpers.DoDecidePerm(
		bs,
		func(target string) bool { return checkSessionAlive(bs, target) },
		func(text string) (*injector.TmuxTarget, error) { return helpers.ExtractTmuxTargetFromText(text) },
		snap,
		decision,
	)
}

// handlePermCommand handles /bot_perm_<cmd>.
func handlePermCommand(c *incoming, target injector.TmuxTarget) error {
	cmd := strings.TrimPrefix(c.msg.Message, "/bot_perm_")
	if at := strings.Index(cmd, "@"); at != -1 {
		cmd = cmd[:at]
	}
	if cmd == "status" {
		mode, _, err := helpers.DetectPermMode(target)
		if err != nil {
			return replyCommandResult(c, fmt.Sprintf("❌ Detect mode failed: %v", err))
		}
		return replyCommandResult(c, fmt.Sprintf("🔐 Current mode: %s", mode))
	}
	finalMode, err := helpers.SwitchPermMode(target, cmd)
	if err != nil {
		currentMode, _, detectErr := helpers.DetectPermMode(target)
		if detectErr == nil && currentMode == "question" {
			return replyCommandResult(c, fmt.Sprintf("❌ Switch failed: CC is currently in question state (AskUserQuestion dialog). Answer or cancel the question first.\nError: %v", err))
		}
		if detectErr == nil {
			return replyCommandResult(c, fmt.Sprintf("❌ Switch failed: current state is '%s'. Error: %v", currentMode, err))
		}
		return replyCommandResult(c, fmt.Sprintf("❌ Switch failed: %v", err))
	}
	return replyCommandResult(c, fmt.Sprintf("🔐 Switched to %s mode", finalMode))
}

// A non-forum reply can also carry a top message ID.
func topicOf(m *tg.Message) int {
	if m != nil {
		if r, ok := m.ReplyTo.(*tg.MessageReplyHeader); ok && r.ForumTopic {
			if r.ReplyToTopID > 0 {
				return r.ReplyToTopID
			}
			return r.ReplyToMsgID
		}
	}
	return 0
}

func replyCommandResult(c *incoming, text string) error {
	for {
		err := c.replyText(text)
		wait, flooded := helpers.FloodWait(err)
		if !flooded {
			return err
		}
		time.Sleep(wait)
	}
}

// handleEscapeCommand handles /bot_escape: one raw Escape in every state.
func handleEscapeCommand(c *incoming, target injector.TmuxTarget) error {
	if err := injector.SendKeys(target, "Escape"); err != nil {
		return c.replyText(fmt.Sprintf("❌ Escape failed: %v", err))
	}
	return replyCommandResult(c, "⏹ Escape sent")
}

// interruptSession is shared by /t, /stop and the Working message's button.
func interruptSession(bs *types.BotState, target injector.TmuxTarget, owner ...helpers.InterruptOwner) (bool, error) {
	if helpers.IsAGYTarget(bs.SessionState, injector.FormatTarget(target)) {
		return hooks.InterruptAGY(bs, target, owner...)
	}
	return helpers.InterruptIfBusy(bs, extractTarget, target, owner...)
}

// handleInterruptCommand handles /t and /stop: Escape only while the agent is busy or a dialog is pending.
func handleInterruptCommand(bs *types.BotState, c *incoming, target injector.TmuxTarget) error {
	sent, err := interruptSession(bs, target)
	if err != nil {
		return c.replyText(fmt.Sprintf("❌ Escape failed: %v", err))
	}
	if !sent {
		return replyCommandResult(c, "💤 Agent is idle, nothing sent. /bot_escape sends a raw Escape.")
	}
	return replyCommandResult(c, "⏹ Escape sent")
}

// handleEscapeFamily routes /bot_escape (raw Escape) and /t, /stop (busy-only).
func handleEscapeFamily(bs *types.BotState, c *incoming, target injector.TmuxTarget) error {
	if text := c.msg.Message; text == "/bot_escape" || strings.HasPrefix(text, "/bot_escape@") {
		return handleEscapeCommand(c, target)
	}
	return handleInterruptCommand(bs, c, target)
}
