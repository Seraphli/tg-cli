package cmd

import (
	"fmt"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/Seraphli/tg-cli/cmd/helpers"
	"github.com/Seraphli/tg-cli/cmd/stores"
	"github.com/Seraphli/tg-cli/internal/config"
	"github.com/Seraphli/tg-cli/internal/logger"
	"github.com/Seraphli/tg-cli/internal/markdown"
	"github.com/Seraphli/tg-cli/internal/notify"
	"github.com/Seraphli/tg-cli/internal/telegram"
)

func processTranscriptUpdates(bs *BotState, sessionID, transcriptPath string, isQuestion ...bool) string {
	if transcriptPath == "" || sessionID == "" {
		return ""
	}
	lock := bs.SessionCounts.GetLock(sessionID)
	lock.Lock()
	defer lock.Unlock()
	var texts []string
	offset, known := bs.SessionCounts.Offsets[sessionID]
	question := len(isQuestion) > 0 && isQuestion[0]
	// Start unknown sessions (e.g. after bot restart) without sending history
	if !known {
		if question {
			// For AskUserQuestion, keep the last assistant message so it goes out with the question
			all, end := helpers.ReadAssistantTextsFrom(transcriptPath, 0)
			offset = end
			if len(all) > 0 {
				texts = all[len(all)-1:]
			}
		} else {
			offset = helpers.TranscriptSize(transcriptPath)
		}
		logger.Debug(fmt.Sprintf("Initialized session offset: session=%s offset=%d", sessionID, offset))
	}
	// Empty tool updates must not stall the hook queue. Allow one late write after restart.
	more, end := helpers.ReadAssistantTextsFrom(transcriptPath, offset)
	texts = append(texts, more...)
	retries := 0
	if question {
		retries = 5
	} else if !known {
		retries = 1
	}
	for retry := 0; len(texts) == 0 && retry < retries; retry++ {
		time.Sleep(500 * time.Millisecond)
		texts, end = helpers.ReadAssistantTextsFrom(transcriptPath, offset)
	}
	bs.SessionCounts.Offsets[sessionID] = end
	var newTexts []string
	for _, text := range texts {
		if strings.TrimSpace(text) != "" {
			newTexts = append(newTexts, strings.TrimSpace(text))
		}
	}
	return strings.Join(newTexts, "\n\n")
}

func sendEventNotification(bs *BotState, chat int64, sessionID, event, project, cwd, tmuxTarget, body, toolName, agentName string, topicID int) int {
	id, _ := deliverEventNotification(bs, chat, sessionID, event, project, cwd, tmuxTarget, body, toolName, agentName, topicID)
	return id
}

func deliverEventNotification(bs *BotState, chat int64, sessionID, event, project, cwd, tmuxTarget, body, toolName, agentName string, topicID int, owners ...telegram.Owner) (int, error) {
	chatID := strconv.FormatInt(chat, 10)
	var opts helpers.RichSendOpts
	var randomID int64
	if len(owners) > 0 {
		o := owners[0]
		opts.Owner = o
		opts.Prepared = func(id int64) error { randomID = id; return nil }
		if o.Kind == "stop" {
			var directID int64
			if o.TurnID == "" && o.PromptID == "" && o.MessageID == "" && bs.Streams != nil {
				ss := bs.Streams.Session(sessionID)
				ss.DataMu.Lock()
				directID = ss.DirectStopID
				ss.DataMu.Unlock()
				opts.Prepared = func(id int64) error {
					randomID = id
					ss.DataMu.Lock()
					ss.DirectStopID = id
					ss.DataMu.Unlock()
					return nil
				}
			}
			rows, err := bs.Bot.PendingSends(bs.Bot.Context)
			if err != nil {
				return 0, err
			}
			for _, row := range rows {
				r := row.Owner
				if row.ChatID != chat || row.TopicID != topicID || r.SessionID != o.SessionID {
					continue
				}
				if r.Kind != "stop" && (r.Kind != "final" || o.Mismatch) {
					continue
				}
				if o.TurnID != "" && r.TurnID != "" {
					if o.TurnID != r.TurnID {
						continue
					}
				} else if o.PromptID != "" && r.PromptID != "" {
					if o.PromptID != r.PromptID {
						continue
					}
				} else if row.RandomID != directID && (o.MessageID == "" || o.MessageID != r.MessageID) {
					continue
				}
				return 0, &telegram.PendingError{RandomID: row.RandomID}
			}
		}
	}
	finish := func(id int) (int, error) {
		if randomID != 0 {
			_ = helpers.FinishPrepared(bs.Bot, randomID, id)
		}
		return id, nil
	}
	backend := "cc"
	info := bs.SessionState.FindInfoByID(sessionID)
	backendInfo := info
	if backendInfo == nil {
		backendInfo = bs.SessionState.FindInfoByTarget(tmuxTarget)
	}
	if backendInfo != nil && backendInfo.Backend != "" {
		backend = backendInfo.Backend
	}
	nd := notify.NotificationData{
		Event: event, Project: project, CWD: cwd, TmuxTarget: tmuxTarget, Body: body,
		ToolName: toolName, AgentName: agentName, Backend: backend,
		CLICommand: helpers.GetPaneCLICommand(tmuxTarget), ContextUsedPct: -1,
	}
	if event != notify.PostCompactEvent {
		if usage, ok := helpers.ReadSessionContextUsage(sessionID, info); ok {
			nd.ContextUsedPct, nd.ContextUsedTokens, nd.ContextWindowSize = int(usage.Percent), usage.UsedTokens, usage.WindowSize
		}
	}
	cfg, _ := config.LoadAppConfig()
	if cfg.NotifyFormat != "raw" {
		entry, err := helpers.BuildNotificationPages(nd, helpers.PageRich, cfg.RichMaxRunes)
		if err != nil {
			logger.Error(fmt.Sprintf("Failed to build notification: event=%s session=%s chat=%s: %v", event, sessionID, chatID, err))
			return 0, err
		}
		fullBody := body
		if len(entry.Chunks) == 1 {
			fullBody = entry.Chunks[0]
		} else if event != "ToolUse" {
			fullBody = markdown.RenderRichHTML(body)
		}
		if logger.IsDebugMode() {
			logger.Debug(fmt.Sprintf("TG message [%s] full_body:\n%s", event, helpers.FinalizeRichHTML(fullBody)))
		}
		entry.TopicID = topicID
		sent, delivery, err := helpers.SendNotificationPage(bs.Bot, chat, entry, opts)
		if err != nil {
			logger.Error(fmt.Sprintf("Failed to send notification: %v", err))
			return 0, err
		}
		if sent <= 0 {
			return 0, err
		}
		if len(entry.Chunks) > 1 || event == "ToolUse" {
			bs.Pages.Store(chat, sent, sessionID, entry)
		}
		logEventNotification(nd, chatID, sent, len(entry.Chunks), fullBody, delivery.HTML)
		return finish(sent)
	}

	// Raw mode sends the original body without HTML conversion or parse mode.
	budget := notify.NotificationBodyBudget(&nd, cfg.PaginationMaxRunes, false)
	if budget == 0 {
		logger.Error(fmt.Sprintf("Notification header exceeds transport budget: event=%s session=%s chat=%s pane_runes=%d", event, sessionID, chatID, utf8.RuneCountInString(tmuxTarget)))
		return 0, telegram.ErrRejected
	}
	logger.Debug(fmt.Sprintf("TG message [%s] full_body:\n%s", event, body))
	chunks := helpers.SplitBody(body, budget)
	sendOpts := helpers.SendOpts{TopicID: topicID, Owner: opts.Owner, Prepared: opts.Prepared}
	if len(chunks) > 1 {
		nd.Body, nd.Page, nd.TotalPages = chunks[0], 1, len(chunks)
		sendOpts.Markup = helpers.BuildPageKeyboard(1, len(chunks))
	}
	text := notify.BuildNotificationText(nd)
	sent, err := helpers.RetrySend(bs.Bot, chat, text, sendOpts)
	if err != nil {
		logger.Error(fmt.Sprintf("Failed to send notification: %v html=%s", err, text))
		return 0, err
	}
	if sent <= 0 {
		return 0, err
	}
	if len(chunks) > 1 || event == "ToolUse" {
		entry := stores.NewNotificationPageEntry(nd, chunks, false)
		entry.CurrentPage, entry.TopicID = 1, topicID
		bs.Pages.Store(chat, sent, sessionID, entry)
	}
	logEventNotification(nd, chatID, sent, len(chunks), body, text)
	return finish(sent)
}

func logEventNotification(data notify.NotificationData, chatID string, msgID, pages int, body, text string) {
	bodyRunes := utf8.RuneCountInString(body)
	if pages <= 1 {
		logger.Info(fmt.Sprintf("Notification sent to chat %s: %s [%s] tmux=%s body_len=%d body=%s", chatID, data.Event, data.Project, data.TmuxTarget, bodyRunes, body))
		logger.Debug(fmt.Sprintf("TG message sent [%s] full_text:\n%s", data.Event, text))
		return
	}
	logger.Info(fmt.Sprintf("Notification sent to chat %s: %s [%s] tmux=%s (%d pages, msg_id=%d) body_len=%d body=%s", chatID, data.Event, data.Project, data.TmuxTarget, pages, msgID, bodyRunes, body))
	logger.Debug(fmt.Sprintf("TG message sent [%s] page=1/%d full_text:\n%s", data.Event, pages, text))
}
