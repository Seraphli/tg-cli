package handlers

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"github.com/Seraphli/tg-cli/cmd/helpers"
	"github.com/Seraphli/tg-cli/cmd/hooks"
	"github.com/Seraphli/tg-cli/cmd/stores"
	"github.com/Seraphli/tg-cli/cmd/types"
	"github.com/Seraphli/tg-cli/internal/logger"
	"github.com/Seraphli/tg-cli/internal/markdown"
	"github.com/Seraphli/tg-cli/internal/notify"
	"github.com/Seraphli/tg-cli/internal/pairing"
	"github.com/Seraphli/tg-cli/internal/telegram"
	"github.com/gotd/td/tg"
)

// BuildMergeNotifyText builds the merge notification text with title, status line, and collected items.
func BuildMergeNotifyText(status string, items []string) string {
	var b strings.Builder
	b.WriteString("📎 <b>Merge mode</b>\n")
	b.WriteString(status)
	if len(items) > 0 {
		b.WriteString("\n──────\n")
		for _, item := range items {
			b.WriteString(markdown.EscapeHTML(item))
			b.WriteString("\n")
		}
		b.WriteString("──────")
	}
	return b.String()
}

// ParseMergeItems extracts collected message items from existing merge notification text.
// Parses content between "──────" delimiters.
func ParseMergeItems(text string) []string {
	parts := strings.SplitN(text, "──────", 3)
	if len(parts) < 2 {
		return nil
	}
	content := strings.TrimSpace(parts[1])
	if content == "" {
		return nil
	}
	lines := strings.Split(content, "\n")
	var items []string
	for _, line := range lines {
		if line != "" {
			items = append(items, line)
		}
	}
	return items
}

var (
	ErrPageExpired    = errors.New("page expired")
	ErrPageOutOfRange = errors.New("page out of range")
)

// askMarkupLabels flattens an inline keyboard's button labels (row-major). Used to inspect the ✅
// prefix on selected AskUserQuestion options from tests.
func askMarkupLabels(m *tg.ReplyInlineMarkup) []string {
	var labels []string
	for _, row := range m.Rows {
		for _, b := range row.Buttons {
			labels = append(labels, b.Text)
		}
	}
	return labels
}

// ToggleAskAndReedit toggles an option and updates only the delivered action card's keyboard.
// It returns the displayed labels and any error from editing the keyboard.
func ToggleAskAndReedit(bs *types.BotState, editMsg *tg.Message, snap stores.EntrySnapshot, qIdx, optIdx int) ([]string, error) {
	if qIdx < 0 || qIdx >= len(snap.Questions) || optIdx < 0 || optIdx >= len(snap.Questions[qIdx].OptionLabels) {
		return nil, errors.New("invalid question option")
	}
	questions, err := bs.PendingWait.ToggleQuestionOption(snap.UUID, qIdx, optIdx)
	if err != nil {
		return nil, err
	}
	newMarkup := helpers.RebuildAskMarkup(questions, snap.MsgText)
	editErr := helpers.RetryFreezeEdit(bs.Bot, editMsg, "", newMarkup)
	return askMarkupLabels(newMarkup), editErr
}

// RegisterCallbackHandlers registers all Telegram inline button callback handlers.
func RegisterCallbackHandlers(bs *types.BotState) handlerTable {
	h := handlerTable{}
	bs.Bot.Dispatcher.OnBotCallbackQuery(func(ctx context.Context, _ tg.Entities, q *tg.UpdateBotCallbackQuery) error {
		m, err := bs.Bot.ReadMessage(ctx, telegram.ChatID(q.Peer), q.MsgID, q.QueryID)
		if err != nil && !errors.Is(err, telegram.ErrMessageMissing) {
			return err
		}
		return h.DispatchCallback(ctx, bs.Bot, q, m)
	})

	bot := bs.Bot
	registerAGYHistory(bs, h)
	registerPageCallbacks(bs, h)

	// "del" callback: delete the transient message the button sits on
	h.add("del", func(c *incoming) error {
		msgID := c.msg.ID
		if err := bot.Delete(bot.Context, c.chatID, msgID); err != nil {
			logger.Info(fmt.Sprintf("del callback: delete failed msg_id=%d", msgID))
			return c.answer("⚠️ Can't delete (>48h)", false)
		}
		logger.Info(fmt.Sprintf("del callback: deleted msg_id=%d", msgID))
		return c.answer("", false)
	})

	h.add("perm", func(c *incoming) error {
		msg := c.msg
		if msg == nil || msg.PeerID == nil || telegram.ChatID(msg.PeerID) == 0 {
			return c.answer("Expired", false)
		}
		snap, ok := bs.PendingWait.FindByMessageSnapshot(msg.ID, telegram.ChatID(msg.PeerID), topicOf(msg))
		if !ok || snap.Resolved || snap.ToolName == "AskUserQuestion" {
			return c.answer("Expired", false)
		}
		decision := c.data
		if snap.Backend == "agy" {
			if c.senderID == 0 ||
				(!pairing.IsAllowed(strconv.FormatInt(c.senderID, 10)) && !pairing.IsAllowed(strconv.FormatInt(telegram.ChatID(msg.PeerID), 10))) {
				return c.answer("Not paired", false)
			}
			if err := hooks.DecideAGYPermission(bs, snap, decision); err != nil {
				if errors.Is(err, helpers.ErrAGYApprovalExpired) {
					return c.answer("Expired", false)
				}
				return c.answer(err.Error(), false)
			}
		} else if decision == "cancel" {
			if doCancelPerm(bs, snap) == "" {
				return c.answer("Expired", false)
			}
		} else if _, err := doDecidePerm(bs, snap, decision); err != nil {
			if err.Error() == "session disconnected" {
				return c.answer("⚠️ Session disconnected", false)
			}
			return c.answer("Expired or invalid", false)
		}
		if decision == "cancel" {
			return c.answer("❌ Cancelled", false)
		}
		if strings.HasPrefix(decision, "s") {
			decision = "Always Allow"
		}
		return c.answer("✅ "+decision, false)
	})

	h.add("tool", func(c *incoming) error {
		parts := strings.SplitN(c.data, "|", 2)
		if len(parts) < 2 {
			return c.answer("Invalid data", false)
		}
		toolName := parts[0]
		switch toolName {
		case "AskUserQuestion":
			msg := c.msg
			if msg == nil || msg.PeerID == nil {
				return c.answer("Expired", false)
			}
			snap, ok := bs.PendingWait.FindByMessageSnapshot(msg.ID, telegram.ChatID(msg.PeerID), topicOf(msg))
			if !ok || snap.ToolName != "AskUserQuestion" {
				return c.answer("Expired", false)
			}
			// Check session alive before processing tool response
			if snap.TmuxTarget != "" && !checkSessionAlive(bs, snap.TmuxTarget) {
				return c.answer("⚠️ Session disconnected", false)
			}
			if snap.Resolved {
				return c.answer("Already answered", false)
			}
			if parts[1] == "cancel" {
				helpers.DoCancelAsk(bot, bs.PendingWait, bs.PendingMsgStore, snap)
				return c.answer("❌ Cancelled", false)
			} else if parts[1] == "chat" {
				if err := helpers.DoChatAsk(bot, bs.PendingWait, bs.ReactionTracker, bs.PendingMsgStore, snap); err != nil {
					return c.answer("❌ "+err.Error(), false)
				}
				return c.answer("Chat mode", false)
			} else if parts[1] == "submit" {
				// Get current questions from store for building answers
				questions, hasQ := bs.PendingWait.GetQuestions(snap.UUID)
				if !hasQ {
					return c.answer("Expired", false)
				}
				snap.Questions = questions
				if err := helpers.DoRespondAsk(bot, bs.PendingWait, bs.ReactionTracker, bs.PendingMsgStore, snap, helpers.BuildAnswers(questions), ""); err != nil {
					return c.answer("❌ "+err.Error(), false)
				}
				return c.answer("✅ Submitted", false)
			} else {
				question, option, found := strings.Cut(parts[1], ":")
				qIdx, qErr := strconv.Atoi(question)
				optIdx, optErr := strconv.Atoi(option)
				if !found || qErr != nil || qIdx < 0 || qIdx >= len(snap.Questions) {
					return c.answer("Invalid question", false)
				}
				if optErr != nil || optIdx < 0 || optIdx >= len(snap.Questions[qIdx].OptionLabels) {
					return c.answer("Invalid option", false)
				}
				if snap.Questions[qIdx].MultiSelect {
					// Toggle option + rich-aware re-edit (Fix 15). Shared with /test/callback via
					// ToggleAskAndReedit so the ✅ checkmark path is E2E-tested.
					logger.Info(fmt.Sprintf("AskUserQuestion multiSelect toggle: msg_id=%d q=%d opt=%d label=%s", c.msg.ID, qIdx, optIdx, snap.Questions[qIdx].OptionLabels[optIdx]))
					// labels==nil only when the store toggle failed (entry expired); a transient re-edit error
					// is non-fatal (matches the pre-refactor behavior of ignoring the edit error).
					if labels, _ := ToggleAskAndReedit(bs, msg, snap, qIdx, optIdx); labels == nil {
						return c.answer("Expired", false)
					}
					return c.answer("Toggled", false)
				} else {
					// Select option — use store method for atomic update
					questions, err := bs.PendingWait.SelectQuestionOption(snap.UUID, qIdx, optIdx)
					if err != nil {
						return c.answer("Expired", false)
					}
					if len(questions) == 1 {
						snap.Questions = questions
						if err := helpers.DoRespondAsk(bot, bs.PendingWait, bs.ReactionTracker, bs.PendingMsgStore, snap, helpers.BuildAnswers(questions), ""); err != nil {
							return c.answer("❌ "+err.Error(), false)
						}
						return c.answer("✅ Selected", false)
					}
					logger.Info(fmt.Sprintf("AskUserQuestion option selected: msg_id=%d q=%d opt=%d label=%s", c.msg.ID, qIdx, optIdx, snap.Questions[qIdx].OptionLabels[optIdx]))
					newMarkup := helpers.RebuildAskMarkup(questions, snap.MsgText)
					helpers.RetryFreezeEdit(bot, msg, "", newMarkup)
					return c.answer("Selected", false)
				}
			}
		}
		return c.answer("", false)
	})

	registerNameCallback(bs, bot, h)

	registerSourceCallbacks(bs, bot, h)

	registerResumeCallback(bs, bot, h)
	h.add("agy_perm", func(c *incoming) error {
		return c.answer("Expired", false)
	})

	registerBindingCallbacks(bs, bot, h)

	registerToolSettingsCallbacks(bs, bot, h)

	h.add("merge_submit", func(c *incoming) error {
		chatID := c.chatID
		key := stores.MergeKey(chatID)
		buf, ok := bs.MergeBuffers.Finish(key)
		itemCount := 0
		if buf != nil {
			itemCount = len(buf.Items)
		}
		logger.Info(fmt.Sprintf("Merge submit: key=%s found=%v items=%d", key, ok, itemCount))
		if !ok {
			// Buffer expired — parse items from existing message text
			items := ParseMergeItems(c.msg.Message)
			c.answer("⚠️ Buffer expired", false)
			return helpers.RetryEdit(c.bot, c.msg, BuildMergeNotifyText("⚠️ Buffer expired", items), helpers.SendOpts{HTML: true})
		}
		if len(buf.Items) == 0 {
			c.answer("⚠️ No messages collected", false)
			return helpers.RetryEdit(c.bot, c.msg, BuildMergeNotifyText("⚠️ No messages collected", nil), helpers.SendOpts{HTML: true})
		}
		merged := strings.Join(buf.Items, "\n")
		if err := safeInjectText(bs, buf.TmuxTarget, merged); err != nil {
			c.answer("❌ Injection failed", false)
			return helpers.RetryEdit(c.bot, c.msg, BuildMergeNotifyText(fmt.Sprintf("❌ Injection failed: %v", err), buf.Items), helpers.SendOpts{HTML: true})
		}
		logger.Info(fmt.Sprintf("Merge submitted: target=%s items=%d text=%s", buf.TmuxTarget, len(buf.Items), merged))
		recordPending(bs, buf.TmuxTarget, chatID, c.msg.ID)
		c.answer(fmt.Sprintf("✅ Submitted %d messages", len(buf.Items)), false)
		return helpers.RetryEdit(c.bot, c.msg, BuildMergeNotifyText(fmt.Sprintf("✅ Submitted (%d messages)", len(buf.Items)), buf.Items), helpers.SendOpts{HTML: true})
	})

	h.add("merge_cancel", func(c *incoming) error {
		chatID := c.chatID
		key := stores.MergeKey(chatID)
		logger.Info(fmt.Sprintf("Merge cancel: key=%s", key))
		buf, ok := bs.MergeBuffers.Finish(key)
		var items []string
		if ok && buf != nil {
			items = buf.Items
		} else {
			items = ParseMergeItems(c.msg.Message)
		}
		c.answer("Cancelled", false)
		return helpers.RetryEdit(c.bot, c.msg, BuildMergeNotifyText("❌ Cancelled", items), helpers.SendOpts{HTML: true})
	})

	registerLaunchCallback(bs, bot, h)

	registerSettingsCallbacks(bs, bot, h)

	registerVoiceRetryCallback(bs, bot, h)

	h.add("upgrade", func(c *incoming) error {
		tmuxTarget := c.data
		logger.Info(fmt.Sprintf("Upgrade callback: target=%s", tmuxTarget))
		if helpers.IsSessionRunning(bs.HookRunning, tmuxTarget) {
			return c.answer("⚠️ Session is busy. Wait for idle before upgrading.", false)
		}
		helpers.RetryEdit(bot, c.msg, fmt.Sprintf("🔄 Upgrading CC...\n📟 %s", notify.FormatPaneID(tmuxTarget)), helpers.SendOpts{HTML: true})
		go func() {
			if err := doUpgradeSession(bs, tmuxTarget); err != nil {
				logger.Error(fmt.Sprintf("doUpgradeSession failed: %v", err))
				helpers.RetryEdit(bot, c.msg, fmt.Sprintf("❌ Upgrade failed: %s\n📟 %s", err.Error(), notify.FormatPaneID(tmuxTarget)), helpers.SendOpts{HTML: true})
				return
			}
			helpers.RetryEdit(bot, c.msg, fmt.Sprintf("✅ CC restarted\n📟 %s", notify.FormatPaneID(tmuxTarget)), helpers.SendOpts{HTML: true})
		}()
		return c.answer("", false)
	})
	registerRewindCallbacks(bs, h)
	registerMediaCallbacks(bs, h)
	registerBusyInterruptCallback(bs, h)
	return h
}
