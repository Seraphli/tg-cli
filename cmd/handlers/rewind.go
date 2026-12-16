package handlers

import (
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"sync"

	"github.com/Seraphli/tg-cli/cmd/helpers"
	"github.com/Seraphli/tg-cli/cmd/stores"
	"github.com/Seraphli/tg-cli/cmd/types"
	"github.com/Seraphli/tg-cli/internal/injector"
	"github.com/Seraphli/tg-cli/internal/logger"
	"github.com/Seraphli/tg-cli/internal/markdown"
	"github.com/Seraphli/tg-cli/internal/notify"
	"github.com/Seraphli/tg-cli/internal/telegram"
	"github.com/gotd/td/tg"
)

// rewindPageSize is the number of messages on a list page, rewindButtonCols the display columns of label text on an entry
// button and rewindBodyRunes the characters of a label in the list body.
const (
	rewindPageSize   = 10
	rewindButtonCols = 20
	rewindBodyRunes  = 100
)

// rewindActionIcon is the icon in front of an action button. It is display only: the driver is called with the plain
// action name (RewindActions) and the result texts keep it.
func rewindActionIcon(action string) string {
	switch action {
	case "Restore code and conversation", "Rewind conversation to here", "No summary":
		return "↩️"
	case "Restore conversation":
		return "💬"
	case "Restore code":
		return "📝"
	case "Summarize from here", "Summarize up to here", "Summarize":
		return "🗜"
	}
	return ""
}

// rewindMenu is the in-memory state of one /rewind Telegram message, kept in bs.RewindMenus by chat id and message id.
type rewindMenu struct {
	Target  injector.TmuxTarget
	Backend string
	Entries []helpers.RewindEntry // newest first, everything read so far
	More    bool                  // older entries exist beyond Entries
	Page    int                   // index of the first entry on the list page
	Picked  int                   // entry whose actions are shown, -1 on the list page
	Session string
	Process string
	Turn    string
	Draft   string
	Topic   int
	mu      sync.Mutex // held by every callback while it works on the menu; a tap that finds it held is answered and dropped
}

// rewindKey identifies a /rewind message: Telegram message ids are unique only within one chat.
type rewindKey struct {
	Chat int64
	Msg  int
}

func rewindKeyOf(c *incoming) rewindKey { return rewindKey{c.chatID, c.msg.ID} }

// rewindPageEnd is the index after the last entry of the list page that starts at menu.Page.
func rewindPageEnd(menu *rewindMenu) int { return min(menu.Page+rewindPageSize, len(menu.Entries)) }

// rewindNumber is the number of entry idx on the list page and on the action page: the newest message is 1 and the numbers rise toward older messages, continuous across pages.
func rewindNumber(idx int) int { return idx + 1 }

// rewindBackendRefusal is the reply for a backend /rewind does not drive ("" for cc, codex and pi). It reads no pane.
func rewindBackendRefusal(backend string) string {
	switch backend {
	case "cc", "codex", "pi", "agy":
		return ""
	}
	return "❌ Rewind from Telegram works with Claude Code, Codex, pi and Antigravity sessions."
}

// rewindCheck is the refusal check RewindList and RewindDrive run first inside the per-target injection mutex, before
// the box clear: pane gone, dialog pending, agent busy ("" = go on). It reads the pane and the stores and takes no
// injection mutex, so it cannot deadlock inside the lock.
func rewindCheck(bs *types.BotState, tmuxStr string, target injector.TmuxTarget) func() string {
	return func() string {
		if !injector.SessionExists(target) {
			return "❌ The tmux pane no longer exists."
		}
		if _, ok := bs.PendingWait.FindByTmuxTarget(tmuxStr); ok {
			return "❓ A question or permission is waiting. Answer it or press /t, then run /rewind again."
		}
		if helpers.IsAGYTarget(bs.SessionState, tmuxStr) {
			view, _ := helpers.ReadAGYView(target)
			if view.State == helpers.AGYDraft {
				return "⚠️ Antigravity already has a draft. Submit or discard it before rewinding."
			}
		}
		if state, _ := helpers.LiveBusyState(bs.HookRunning, tmuxStr); state != stores.BusyIdle {
			return "⏳ The agent is busy. Press /t to interrupt it, then run /rewind again."
		}
		return ""
	}
}

// rewindErrText is the reply for a failed RewindList or RewindDrive; pane is true when the pane capture follows the text.
func rewindErrText(err error) (text string, pane bool) {
	var refused *helpers.RewindRefusedError
	switch {
	case errors.As(err, &refused):
		return refused.Msg, false
	case errors.Is(err, helpers.ErrRewindBoxNotEmpty):
		return "❌ The input box still holds text after 3 tries. Clear it in the terminal and run /rewind again.", false
	case errors.Is(err, helpers.ErrRewindNoMenu):
		return "❌ Could not open the rewind menu. The pane is shown below, nothing was changed.", true
	case errors.Is(err, helpers.ErrRewindListChanged):
		return "⚠ The list changed. Run /rewind again.", false
	case errors.Is(err, helpers.ErrRewindNoAction):
		return "⚠ The menu does not offer that action. Run /rewind again.", false
	case errors.Is(err, helpers.ErrRewindSettle):
		return "⚠ Still working after 60 s. The pane is shown below.", true
	case errors.Is(err, helpers.ErrRewindStillSummarizing):
		return "⏳ Still summarizing after 10 min.", true
	}
	return fmt.Sprintf("❌ Rewind failed: %v", err), false
}

// handleRewindCommand handles /rewind: read the CLI's own list of earlier messages and post it as buttons. The status
// message goes out before the read (RewindList waits for the injection mutex and the menu takes seconds); that same
// message is then edited into the list, the refusal or the error text, and the pane capture of an error stays a separate
// message.
func handleRewindCommand(bs *types.BotState, c *incoming) error {
	tmuxStr, target, msg := resolveSessionTarget(bs, c)
	if msg != "" {
		return c.replyText(msg)
	}
	backend := helpers.DetectBackend(tmuxStr)
	if msg := rewindBackendRefusal(backend); msg != "" {
		return c.replyText(msg)
	}
	statusID, err := helpers.RetrySend(bs.Bot, c.chatID, "⏳ Reading the rewind menu…", helpers.SendOpts{TopicID: c.topicID})
	if err != nil {
		return c.replyText(fmt.Sprintf("❌ Failed to send: %v", err))
	}
	status := telegram.MessageAt(c.chatID, statusID)
	entries, more, err := helpers.RewindList(target, backend, rewindPageSize, rewindCheck(bs, tmuxStr, target))
	if err != nil {
		logger.Info(fmt.Sprintf("Rewind list not read: target=%s err=%v", tmuxStr, err))
		text, pane := rewindErrText(err)
		helpers.RetryEdit(bs.Bot, status, text)
		if !pane {
			return nil
		}
		return handleCaptureCommand(bs, c, target, true)
	}
	if len(entries) == 0 {
		helpers.RetryEdit(bs.Bot, status, "No earlier message to go back to.")
		return nil
	}
	menu := &rewindMenu{Target: target, Backend: backend, Entries: entries, More: more, Picked: -1}
	if backend == "agy" {
		menu.Session, menu.Turn = agyRewindBoundary(bs, tmuxStr)
		menu.Process = helpers.AGYProcessID(target)
		menu.Topic = c.topicID
	}
	text, kb := rewindListView(menu, tmuxStr)
	if err := helpers.RetryEdit(bs.Bot, status, text, helpers.SendOpts{HTML: true, Markup: kb}); err != nil {
		return c.replyText(fmt.Sprintf("❌ Failed to send: %v", err))
	}
	bs.RewindMenus.Store(rewindKey{c.chatID, status.ID}, menu)
	logger.Info(fmt.Sprintf("Rewind list sent: target=%s backend=%s entries=%d more=%v msg_id=%d", tmuxStr, backend, len(entries), more, status.ID))
	return nil
}

// rewindBodyLabel is a label as the list body shows it: cut after rewindBodyRunes characters, with "…" when it was cut.
func rewindBodyLabel(label string) string {
	if r := []rune(label); len(r) > rewindBodyRunes {
		return string(r[:rewindBodyRunes]) + "…"
	}
	return label
}

// rewindButtonLabel is the text of an entry button: the number, then the start of the label (at most rewindButtonCols
// display columns, a CJK character counts 2) and "…" when the label was cut.
func rewindButtonLabel(n int, label string) string {
	start, cut := markdown.TruncateWidth(label, rewindButtonCols)
	if cut {
		start += "…"
	}
	return fmt.Sprintf("%d. %s", n, start)
}

// rewindListView renders the page of entries starting at menu.Page. The body lists the page oldest first and newest
// last, numbered from the newest message of the whole list (1) and continuing across pages, with cc's annotation
// indented under its entry; the entry buttons follow the body order, one to a row, so the newest entry of the page is
// directly above the bottom rows. "⬆️ Older" is the top row when older entries exist; "⬇️ Newer" (older pages only) and
// "❌ Cancel" each take a row of their own below the entry buttons.
func rewindListView(menu *rewindMenu, tmuxStr string) (string, *tg.ReplyInlineMarkup) {
	kb := &tg.ReplyInlineMarkup{}
	var rows []tg.KeyboardInlineButtonRow
	if menu.Page+rewindPageSize < len(menu.Entries) || menu.More {
		rows = append(rows, helpers.Row(helpers.Button("⬆️ Older", "rw_more")))
	}
	text := fmt.Sprintf("⏪ <b>Rewind</b> - %s · 📟 %s\nNewest at the bottom\n", markdown.EscapeHTML(backendDisplayName(menu.Backend)), markdown.EscapeHTML(notify.FormatPaneID(tmuxStr)))
	for i := rewindPageEnd(menu) - 1; i >= menu.Page; i-- {
		e := menu.Entries[i]
		first, _, _ := strings.Cut(e.Label, "\n")
		n := rewindNumber(i)
		text += fmt.Sprintf("\n%d. %s", n, markdown.EscapeHTML(rewindBodyLabel(first)))
		if e.Annotation != "" {
			text += "\n   " + markdown.EscapeHTML(e.Annotation)
		}
		rows = append(rows, helpers.Row(helpers.Button(rewindButtonLabel(n, first), "rw_pick", strconv.Itoa(i))))
	}
	if menu.Page > 0 {
		rows = append(rows, helpers.Row(helpers.Button("⬇️ Newer", "rw_newer")))
	}
	rows = append(rows, helpers.Row(helpers.Button("❌ Cancel", "rw_cancel")))
	kb = helpers.Keyboard(rows...)
	return text, kb
}

// rewindActionView renders the picked entry (its number in the list, label and cc's annotation indented by three spaces)
// and the actions the CLI offers for it, one per row with the action's icon in front, then "◀️ Back" and "❌ Cancel",
// each on a row of its own.
func rewindActionView(menu *rewindMenu) (string, *tg.ReplyInlineMarkup) {
	entry := menu.Entries[menu.Picked]
	kb := &tg.ReplyInlineMarkup{}
	var rows []tg.KeyboardInlineButtonRow
	for i, action := range helpers.RewindActions(menu.Backend, entry) {
		rows = append(rows, helpers.Row(helpers.Button(rewindActionIcon(action)+" "+action, "rw_act", strconv.Itoa(i))))
	}
	rows = append(rows, helpers.Row(helpers.Button("◀️ Back", "rw_back")), helpers.Row(helpers.Button("❌ Cancel", "rw_cancel")))
	kb = helpers.Keyboard(rows...)
	first, _, _ := strings.Cut(entry.Label, "\n")
	text := fmt.Sprintf("%d. %s", rewindNumber(menu.Picked), markdown.EscapeHTML(helpers.TruncateStr(first, 500)))
	if entry.Annotation != "" {
		text += "\n   " + markdown.EscapeHTML(entry.Annotation)
	}
	return text, kb
}

// rewindFail edits the tapped message to the error text, posts the pane as a collapsed capture when the error asks for it and drops the menu.
func rewindFail(bs *types.BotState, c *incoming, menu *rewindMenu, err error) error {
	logger.Info(fmt.Sprintf("Rewind not done: target=%s err=%v", injector.FormatTarget(menu.Target), err))
	text, pane := rewindErrText(err)
	bs.RewindMenus.Delete(rewindKeyOf(c))
	helpers.RetryEdit(bs.Bot, c.msg, text)
	if !pane {
		return nil
	}
	if content, cerr := injector.CapturePane(menu.Target); cerr == nil && content != "" {
		SendCaptureReply(bs.Bot, c.chatID, c.topicID, bs.Pages, content, true)
	}
	return nil
}

// rewindNotConfirmed is the reply when the action key was pressed but its effect never reached the screen (cc, and pi's Summarize; the wait is 60 s, 10 min for a Summarize): the box is not read or cleared, the tapped message becomes the warning in one edit and the pane follows as a collapsed capture.
func rewindNotConfirmed(bs *types.BotState, c *incoming, menu *rewindMenu, action string) error {
	logger.Info(fmt.Sprintf("Rewind not confirmed: target=%s action=%q", injector.FormatTarget(menu.Target), action))
	text := "⚠ Not confirmed: " + action + "\nThe conversation did not go back."
	if strings.HasPrefix(action, "Summarize") {
		text = "⚠ Not confirmed: " + action + "\nNo summary appeared."
	}
	helpers.RetryEdit(bs.Bot, c.msg, text)
	if content, err := injector.CapturePane(menu.Target); err == nil && content != "" {
		SendCaptureReply(bs.Bot, c.chatID, c.topicID, bs.Pages, content, true)
	}
	return nil
}

// rewindPostRunes is the size of one piece of a restored message: Telegram caps a message at 4096 characters and the first piece shares the edited message of the buttons with the done line. The box was cleared, so that message and the further posts are the only copy.
const rewindPostRunes = 3500

// rewindParts cuts text into pieces of at most rewindPostRunes runes (none for "").
func rewindParts(text string) []string {
	r := []rune(text)
	var parts []string
	for len(r) > rewindPostRunes {
		parts = append(parts, string(r[:rewindPostRunes]))
		r = r[rewindPostRunes:]
	}
	if len(r) > 0 {
		parts = append(parts, string(r))
	}
	return parts
}

// rewindDoneText is the tapped message after a rewind that went through (HTML): the done line, then each line that applies (cc's Restore code cannot be checked by the bot; the message is still in the input box), then the restored message in a <pre> block (the first piece of rewindParts). rest holds the further pieces; the caller posts each on its own.
func rewindDoneText(action string, res helpers.RewindResult) (text string, rest []string) {
	text = "✅ Rewound: " + action
	if action == "Restore code" {
		text += "\nFiles are not checked by the bot."
	}
	if res.InBox {
		text += "\n⚠ Your message is still in the input box."
	}
	parts := rewindParts(res.Restored)
	if len(parts) == 0 {
		return text, nil
	}
	return text + "\n↩️ Your message (tap to copy):\n<pre>" + markdown.EscapeHTML(parts[0]) + "</pre>", parts[1:]
}

// registerRewindCallbacks registers the buttons of the /rewind message; the state between taps is bs.RewindMenus.
func registerRewindCallbacks(bs *types.BotState, h handlerTable) {
	bot := bs.Bot
	expired := func(c *incoming) {
		helpers.RetryEdit(bot, c.msg, "Menu expired. Send /rewind again.")
	}
	// withMenu runs fn on the stored menu of the tapped message; a missing menu (bot restart) answers "expired".
	withMenu := func(name string, fn func(c *incoming, menu *rewindMenu) error) {
		h.add(name, func(c *incoming) error {
			val, ok := bs.RewindMenus.Load(rewindKeyOf(c))
			if !ok {
				expired(c)
				return c.answer("", false)
			}
			menu := val.(*rewindMenu)
			if !menu.mu.TryLock() {
				return c.answer("", false)
			}
			defer menu.mu.Unlock()
			if menu.Draft != "" && name != "rw_draft" {
				return c.answer("", false)
			}
			return fn(c, menu)
		})
	}
	withMenu("rw_pick", func(c *incoming, menu *rewindMenu) error {
		i, err := strconv.Atoi(c.data)
		if err != nil || i < 0 || i >= len(menu.Entries) {
			return c.answer("", false)
		}
		c.answer("", false)
		menu.Picked = i
		text, kb := rewindActionView(menu)
		helpers.RetryEdit(bot, c.msg, text, helpers.SendOpts{HTML: true, Markup: kb})
		return nil
	})
	withMenu("rw_back", func(c *incoming, menu *rewindMenu) error {
		menu.Picked = -1
		text, kb := rewindListView(menu, injector.FormatTarget(menu.Target))
		helpers.RetryEdit(bot, c.msg, text, helpers.SendOpts{HTML: true, Markup: kb})
		return c.answer("", false)
	})
	withMenu("rw_newer", func(c *incoming, menu *rewindMenu) error {
		menu.Page = max(menu.Page-rewindPageSize, 0)
		text, kb := rewindListView(menu, injector.FormatTarget(menu.Target))
		helpers.RetryEdit(bot, c.msg, text, helpers.SendOpts{HTML: true, Markup: kb})
		return c.answer("", false)
	})
	withMenu("rw_more", func(c *incoming, menu *rewindMenu) error {
		// Answer first: reading the list opens and closes the CLI's menu.
		c.answer("", false)
		tmuxStr := injector.FormatTarget(menu.Target)
		if menu.Page+rewindPageSize >= len(menu.Entries) {
			helpers.RetryEdit(bot, c.msg, "⏳ Loading older messages…")
			entries, more, err := helpers.RewindList(menu.Target, menu.Backend, len(menu.Entries)+rewindPageSize, rewindMenuCheck(bs, menu))
			if err != nil {
				return rewindFail(bs, c, menu, err)
			}
			if menu.Backend == "agy" && (len(entries) < len(menu.Entries) || !slices.Equal(entries[:len(menu.Entries)], menu.Entries)) {
				return rewindFail(bs, c, menu, helpers.ErrRewindListChanged)
			}
			menu.Entries, menu.More = entries, more
		}
		if menu.Page+rewindPageSize < len(menu.Entries) {
			menu.Page += rewindPageSize
		}
		text, kb := rewindListView(menu, tmuxStr)
		helpers.RetryEdit(bot, c.msg, text, helpers.SendOpts{HTML: true, Markup: kb})
		return nil
	})
	withMenu("rw_cancel", func(c *incoming, menu *rewindMenu) error {
		bs.RewindMenus.Delete(rewindKeyOf(c))
		helpers.RetryEdit(bot, c.msg, "Rewind cancelled")
		return c.answer("", false)
	})
	withMenu("rw_draft", func(c *incoming, menu *rewindMenu) error {
		discard := c.data == "discard"
		if menu.Draft == "" || c.topicID != menu.Topic || (!discard && c.data != "send") {
			return c.answer("Draft expired", false)
		}
		if err := helpers.AGYApplyRestoredDraft(menu.Target, menu.Session, menu.Process, menu.Draft, "", discard); err != nil {
			return c.answer(err.Error(), false)
		}
		c.answer("", false)
		finishAGYDraft(bs, c.msg, rewindKeyOf(c), discard)
		return nil
	})
	h.add("rw_act", func(c *incoming) error {
		val, ok := bs.RewindMenus.Load(rewindKeyOf(c))
		if !ok {
			expired(c)
			return c.answer("", false)
		}
		menu := val.(*rewindMenu)
		if !menu.mu.TryLock() {
			return c.answer("", false)
		}
		defer menu.mu.Unlock()
		// The menu stays stored while the drive runs: a tap during it finds the lock held and is answered with c.answer("", false) only. The delete is deferred after the Unlock defer, so it runs first, still under the lock: a tap after the handler finds nothing.
		if menu.Draft != "" {
			return c.answer("", false)
		}
		defer func() {
			if menu.Draft == "" {
				bs.RewindMenus.Delete(rewindKeyOf(c))
			}
		}()
		c.answer("⏳ Rewinding", false)
		var actions []string
		if menu.Picked >= 0 {
			actions = helpers.RewindActions(menu.Backend, menu.Entries[menu.Picked])
		}
		i, err := strconv.Atoi(c.data)
		if err != nil || i < 0 || i >= len(actions) {
			expired(c)
			return nil
		}
		action := actions[i]
		tmuxStr := injector.FormatTarget(menu.Target)
		// A summarize is a model call that can run for minutes: say so in the tapped message (no buttons) before the drive starts. The result below edits the same message.
		if strings.HasPrefix(action, "Summarize") {
			helpers.RetryEdit(bot, c.msg, fmt.Sprintf("⏳ Summarizing: %s. This can take up to 10 minutes.", action))
		}
		res, err := helpers.RewindDrive(menu.Target, menu.Backend, menu.Picked, menu.Entries[menu.Picked], action, rewindMenuCheck(bs, menu))
		if errors.Is(err, helpers.ErrRewindNotConfirmed) {
			return rewindNotConfirmed(bs, c, menu, action)
		}
		if err != nil {
			return rewindFail(bs, c, menu, err)
		}
		logger.Info(fmt.Sprintf("Rewind done: target=%s backend=%s action=%q restored_len=%d", tmuxStr, menu.Backend, action, len(res.Restored)))
		text, rest := rewindDoneText(action, res)
		if menu.Backend == "agy" && res.Restored != "" {
			menu.Draft = res.Restored
			kb := helpers.Keyboard(helpers.Row(helpers.Button("Send restored prompt", "rw_draft", "send"), helpers.Button("Discard draft", "rw_draft", "discard")))
			helpers.RetryEdit(bot, c.msg, text+"\nReply here to edit and send.", helpers.SendOpts{HTML: true, Markup: kb})
		} else {
			helpers.RetryEdit(bot, c.msg, text, helpers.SendOpts{HTML: true})
		}
		for _, part := range rest {
			helpers.RetrySend(bot, c.chatID, "<pre>"+markdown.EscapeHTML(part)+"</pre>", helpers.SendOpts{TopicID: c.topicID, HTML: true})
		}
		if res.Pane != "" && menu.Backend != "agy" {
			SendCaptureReply(bot, c.chatID, c.topicID, bs.Pages, res.Pane, true)
		}
		return nil
	})
}

func agyRewindBoundary(bs *types.BotState, target string) (string, string) {
	id, ok := bs.SessionState.FindByTarget(target)
	if !ok {
		return "", ""
	}
	info := bs.SessionState.FindInfoByID(id)
	if info == nil {
		return "", ""
	}
	turn, _, _ := helpers.ReadAGYTurn(info.TranscriptPath)
	return id, turn.Identity()
}

func rewindMenuCheck(bs *types.BotState, menu *rewindMenu) func() string {
	target := injector.FormatTarget(menu.Target)
	check := rewindCheck(bs, target, menu.Target)
	return func() string {
		if menu.Backend == "agy" {
			id, turn := agyRewindBoundary(bs, target)
			if id != menu.Session || turn != menu.Turn || menu.Process == "" || helpers.AGYProcessID(menu.Target) != menu.Process {
				return "⚠️ The conversation changed. Run /rewind again."
			}
		}
		return check()
	}
}

func finishAGYDraft(bs *types.BotState, notice *tg.Message, key rewindKey, discard bool) {
	bs.RewindMenus.Delete(key)
	text := "✅ Restored prompt sent."
	if discard {
		text = "✅ Restored draft discarded."
	}
	if helpers.ClearKeyboard(bs.Bot, notice, text) != nil {
		logger.Warn("Draft keyboard removal unconfirmed")
	}
}

func handleAGYDraftReply(bs *types.BotState, c *incoming) (bool, error) {
	msg := c.msg
	if c.reply == nil {
		return false, nil
	}
	key := rewindKey{telegram.ChatID(msg.PeerID), c.reply.ID}
	val, ok := bs.RewindMenus.Load(key)
	if !ok {
		return false, nil
	}
	menu := val.(*rewindMenu)
	menu.mu.Lock()
	defer menu.mu.Unlock()
	if menu.Draft == "" || menu.Topic != topicOf(msg) {
		return false, nil
	}
	text := strings.TrimSpace(c.msg.Message)
	if text == "" {
		return true, c.replyText("The edited prompt is empty.")
	}
	if err := helpers.AGYApplyRestoredDraft(menu.Target, menu.Session, menu.Process, menu.Draft, text, false); err != nil {
		return true, c.replyText("❌ " + err.Error())
	}
	finishAGYDraft(bs, c.reply, key, false)
	return true, nil
}
