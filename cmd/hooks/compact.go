package hooks

import (
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/Seraphli/tg-cli/cmd/helpers"
	"github.com/Seraphli/tg-cli/cmd/stores"
	"github.com/Seraphli/tg-cli/cmd/types"
	"github.com/Seraphli/tg-cli/internal/config"
	"github.com/Seraphli/tg-cli/internal/logger"
	"github.com/Seraphli/tg-cli/internal/notify"
	"github.com/Seraphli/tg-cli/internal/telegram"
)

func enqueueCompactTool(bs *types.BotState, p *helpers.HookPayload, chat int64, topicID int, cwd, agentName string, cfg config.AppConfig) {
	line := notify.BuildCompactToolDetails(p.ToolName, p.ToolInput, cwd, cfg.CompactToolMaxLen)
	nd := notify.NotificationData{
		Event: "CompactTool", Project: p.Project, CWD: cwd, TmuxTarget: p.TmuxTarget, AgentName: agentName,
		CLICommand: helpers.GetPaneCLICommand(p.TmuxTarget), ContextUsedPct: -1, Body: line,
	}
	if usage, ok := readHookContextUsage(bs, p); ok {
		nd.ContextUsedPct, nd.ContextUsedTokens, nd.ContextWindowSize = int(usage.Percent), usage.UsedTokens, usage.WindowSize
	}
	if existing, ok := bs.CompactTools.Get(p.SessionID); ok {
		combined := nd
		combined.Body = strings.Join(append(existing.Lines, line), "\n")
		if helpers.FitsRichNotification(&combined, cfg.RichMaxRunes) {
			bs.CompactTools.Append(p.SessionID, combined, p.ToolName, line)
			return
		}
		chat = existing.ChatID
		topicID = existing.TopicID
	}

	view, err := helpers.BuildNotificationPages(nd, helpers.PageRich, cfg.RichMaxRunes)
	if err != nil {
		logger.Error(fmt.Sprintf("compact tool page build failed: %v", err))
		return
	}
	view.TopicID = topicID
	oldID, pending := bs.CompactTools.ResetAndTake(p.SessionID)
	var group *stores.CompactToolEntry
	if len(view.Chunks) == 1 {
		group = &stores.CompactToolEntry{
			InternalID: bs.MsgIDMap.Allocate(), ChatID: chat, TopicID: topicID,
			Lines: []string{line}, Rich: true, Data: nd, Tool: p.ToolName, LastEdit: time.Now(),
		}
		bs.CompactTools.Store(p.SessionID, group)
	}
	label, action := "msg:compact-send", "sent"
	if oldID != 0 {
		label, action = "msg:compact-overflow", "overflow sent"
	}
	bs.MessageQueue.DispatchAsync(p.SessionID, label, func() error {
		if pending != nil {
			EditCompact(bs, p.SessionID, *pending, true)
		}
		if oldID != 0 {
			bs.MsgIDMap.Delete(oldID)
		}
		var opt helpers.RichSendOpts
		var randomID int64
		if group != nil {
			opt.Owner = telegram.Owner{Kind: "compact", SessionID: p.SessionID, InternalID: group.InternalID, ToolID: p.ToolUseID}
			opt.Prepared = func(id int64) error { randomID = id; return nil }
		}
		sent, delivery, err := helpers.SendNotificationPage(bs.Bot, chat, view, opt)
		var unresolved *telegram.PendingError
		if group != nil && errors.As(err, &unresolved) {
			bs.MsgIDMap.Await(group.InternalID, unresolved.RandomID, p.SessionID, opt.Owner.ToolID, func(rich bool) { bs.CompactTools.MarkDelivered(group, group.InternalID, chat, rich) })
			return nil
		}
		if err != nil {
			logger.Error(fmt.Sprintf("compact tool send failed: %v", err))
			return nil
		}
		if sent == 0 {
			return nil
		}
		deliveredChatID := chat
		bs.Pages.Store(deliveredChatID, sent, p.SessionID, view)
		if group != nil {
			bs.CompactTools.MarkDelivered(group, group.InternalID, deliveredChatID, view.Rich)
			bs.MsgIDMap.Set(group.InternalID, sent, p.SessionID)
			_ = helpers.FinishPrepared(bs.Bot, randomID, sent)
		}
		logger.Debug(fmt.Sprintf("compact tool %s: session=%s msg_id=%d tool=%s chat=%s fmt=%s\n<<<BODY\n%s\nBODY>>>",
			action, p.SessionID, sent, p.ToolName, strconv.FormatInt(chat, 10), notificationFormat(view.Rich), delivery.HTML))
		return nil
	})
}

func notificationFormat(rich bool) string {
	if rich {
		return "rich"
	}
	return "legacy"
}

// resetCompactAndScheduleDelete discards the session's compact tool entry on the Hook FIFO (INV5) and, if it
// had an internal message id, enqueues a Message-FIFO msg:id-delete so the mapping delete is ordered after any
// prior ops on that id (INV4/INV5). State mutation (ResetAndTake) stays on the Hook FIFO; the pending edit of the
// entry (its lines not yet on Telegram) and the map delete run, in that order, on the Message FIFO. Phase 5 (S9a)
// also calls this at the other CompactTools.Reset sites.
func resetCompactAndScheduleDelete(bs *types.BotState, session string) {
	oldID, pending := bs.CompactTools.ResetAndTake(session)
	if oldID != 0 {
		bs.MessageQueue.DispatchAsync(session, "msg:id-delete", func() error {
			if pending != nil {
				EditCompact(bs, session, *pending, true) // the pending lines are edited in before the mapping goes
			}
			bs.MsgIDMap.Delete(oldID)
			return nil
		})
	}
}

// flushCompactPending enqueues the pending edit of the session's compact tool message (lines not yet on Telegram)
// on the Message FIFO. A message that goes out below an open compact message and does not discard it calls this
// right before it enqueues itself, so the pending lines are edited in first.
func flushCompactPending(bs *types.BotState, session string) {
	if pending := bs.CompactTools.TakePending(session); pending != nil {
		bs.MessageQueue.DispatchAsync(session, "msg:compact-flush", func() error {
			EditCompact(bs, session, *pending, true)
			return nil
		})
	}
}

// EditCompact edits a compact tool message with the text of e; it runs on the Message FIFO. A ticker edit
// (mustLand false) that gets a FloodError does not sleep: the entry is marked dirty again and edited after the
// flood wait. An edit that must land (a message goes out below, or the entry is discarded) waits out a running
// flood wait first and, as every other edit, sleeps and retries on a FloodError.
func EditCompact(bs *types.BotState, session string, e stores.CompactEdit, mustLand bool) {
	tgMsgID, ok := bs.MsgIDMap.Get(e.InternalID)
	if !ok {
		if bs.MsgIDMap.DeferEdit(e.InternalID, session, func(int) { EditCompact(bs, session, e, mustLand) }) {
			return
		}
		logger.Info(fmt.Sprintf("compact tool edit skipped: no mapping session=%s internal_id=%d tool=%s", session, e.InternalID, e.Tool))
		return
	}
	time.Sleep(e.Wait)
	if !bs.CompactTools.Claim(e) {
		logger.Info(fmt.Sprintf("compact tool edit dropped: a newer edit already ran session=%s internal_id=%d lines=%d", session, e.InternalID, e.Lines))
		return
	}
	chatID, rich := bs.CompactTools.Delivery(e)
	previous, exists := bs.Pages.Get(chatID, tgMsgID)
	if exists {
		rich = previous.Rich
	}
	format := helpers.PageRich
	if !rich {
		format = helpers.PageLegacy
	}
	cfg, _ := config.LoadAppConfig()
	view, err := helpers.BuildNotificationPages(e.Data, format, cfg.RichMaxRunes)
	if err != nil {
		logger.Error(fmt.Sprintf("compact tool page build failed: %v", err))
		return
	}
	view.TopicID = e.TopicID
	helpers.KeepNotificationPagePosition(view, previous)
	editMsg := telegram.MessageAt(chatID, tgMsgID)
	delivery, err := helpers.EditNotificationPage(bs.Bot, editMsg, view, !mustLand)
	if wait, flooded := helpers.FloodWait(err); flooded {
		if bs.CompactTools.Retry(session, e.InternalID, time.Now().Add(wait)) {
			return
		}
		e.Wait = wait
		EditCompact(bs, session, e, true) // the message was discarded meanwhile: this edit is its last chance
		return
	}
	if err != nil {
		logger.Error(fmt.Sprintf("compact tool edit failed: session=%s msg_id=%d: %v", session, tgMsgID, err))
		return
	}
	if exists {
		bs.Pages.Replace(chatID, tgMsgID, previous, view)
	} else {
		bs.Pages.Store(chatID, tgMsgID, session, view)
	}
	bs.CompactTools.MarkEditDelivered(e, chatID, view.Rich)
	if delivery.HTML != "" {
		logger.Debug(fmt.Sprintf("compact tool edited: session=%s msg_id=%d tool=%s lines=%d fmt=%s\n<<<BODY\n%s\nBODY>>>",
			session, tgMsgID, e.Tool, e.Lines, notificationFormat(view.Rich), delivery.HTML))
	}
}
