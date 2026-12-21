package hooks

import (
	"errors"
	"fmt"

	"github.com/Seraphli/tg-cli/cmd/helpers"
	"github.com/Seraphli/tg-cli/cmd/stores"
	"github.com/Seraphli/tg-cli/cmd/types"
	"github.com/Seraphli/tg-cli/internal/config"
	"github.com/Seraphli/tg-cli/internal/logger"
	"github.com/Seraphli/tg-cli/internal/notify"
	"github.com/Seraphli/tg-cli/internal/telegram"
	"github.com/gotd/td/tg"
)

func pendingCardFormat(rich bool) string {
	if rich {
		return "rich"
	}
	return "legacy"
}

// sendAskQuestion runs on the Message FIFO and returns the sole actionable message.
func sendAskQuestion(bs *types.BotState, uuid string, chat int64, topicID int, data notify.QuestionData) stores.SendResult {
	cfg, _ := config.LoadAppConfig()
	snap, _ := bs.PendingWait.GetSnapshot(uuid)
	owner := telegram.Owner{Kind: "approval", UUID: uuid, SessionID: snap.SessionID, ToolID: snap.ToolUseID, ToolName: snap.ToolName}
	var randomID int64
	prepared := func(id int64) error { randomID = id; return nil }
	text := notify.BuildQuestionText(data)
	var sent int
	var delivery helpers.RichDelivery
	var err error
	format := helpers.PageRich
	questions := buildQuestionMeta(data.Questions)
	sendCard := func() {
		markup := helpers.RebuildAskMarkup(questions, text)
		if format == helpers.PageLegacy {
			sent, err = helpers.RetrySend(bs.Bot, chat, text, helpers.SendOpts{Owner: owner, Prepared: prepared, TopicID: topicID, HTML: true, Markup: markup})
			delivery.Legacy = true
			return
		}
		sent, err = helpers.RetrySendRich(bs.Bot, chat, text, helpers.RichSendOpts{
			Owner: owner, Prepared: prepared, TopicID: topicID, Markup: markup, LegacyHTML: text, Delivery: &delivery,
		})
	}
	if err = helpers.CheckRichPageHTML(text, cfg.RichMaxRunes); err == nil {
		sendCard()
	}
	if errors.Is(err, helpers.ErrLegacyPageLimit) {
		format = helpers.PageLegacy
	}
	if errors.Is(err, helpers.ErrRichPageLimit) || errors.Is(err, helpers.ErrLegacyPageLimit) {
		for previewRunes := 72; ; previewRunes /= 2 {
			text = notify.BuildQuestionChoicesText(data, previewRunes)
			err = helpers.CheckRichPageHTML(text, cfg.RichMaxRunes)
			if err == nil {
				err = helpers.CheckLegacyPageHTML(text)
			}
			if err == nil {
				break
			}
			if previewRunes == 0 {
				return stores.SendResult{MainErr: fmt.Errorf("size AskUserQuestion choices: %w", err)}
			}
		}
		raw := notify.BuildQuestionDescriptionText(data)
		format, err = sendQuestionDescriptions(bs.Bot, chat, topicID, raw, format, cfg.RichMaxRunes, owner)
		if err != nil {
			return stores.SendResult{MainErr: fmt.Errorf("send AskUserQuestion description: %w", err)}
		}
		sendCard()
	}
	if err != nil {
		return stores.SendResult{MainErr: fmt.Errorf("send AskUserQuestion: %w", err)}
	}
	if sent == 0 {
		return stores.SendResult{MainErr: errors.New("send AskUserQuestion returned no message ID")}
	}
	rich := !delivery.Legacy
	return stores.SendResult{RandomID: randomID, MsgID: sent, ChatID: chat, TopicID: topicID, MsgText: text, Rich: rich}
}

func sendQuestionDescriptions(bot *telegram.Client, chat int64, topicID int, source string, format helpers.PageFormat, richMax int, owner telegram.Owner) (helpers.PageFormat, error) {
	owner.Kind = "description"
	offset, delivered := 0, 0
	for offset < len(source) {
		pages, err := helpers.BuildSourcePagesFrom(source, offset, helpers.PageHTML, format, richMax, func(page helpers.SourcePage, number, _ int) string {
			return page.HTML + fmt.Sprintf("\n\n📄 %d", delivered+number)
		})
		if err != nil {
			return format, err
		}
		for _, page := range pages {
			var sent int
			var id int64
			prepared := func(n int64) error { id = n; return nil }
			var delivery helpers.RichDelivery
			if format == helpers.PageRich {
				sent, err = helpers.RetrySendRich(bot, chat, page.HTML, helpers.RichSendOpts{
					Owner: owner, Prepared: prepared, TopicID: topicID, LegacyHTML: page.HTML, Delivery: &delivery,
				})
				if errors.Is(err, helpers.ErrLegacyPageLimit) {
					format = helpers.PageLegacy
					break
				}
			} else {
				sent, err = helpers.RetrySend(bot, chat, page.HTML, helpers.SendOpts{Owner: owner, Prepared: prepared, TopicID: topicID, HTML: true})
			}
			var pending *telegram.PendingError
			if errors.As(err, &pending) {
				delivered++
				offset = page.End
				continue
			}
			if err != nil {
				return format, err
			}
			if sent == 0 {
				return format, errors.New("description send returned no message ID")
			}
			_ = helpers.FinishPrepared(bot, id, sent)
			delivered++
			offset = page.End
			if delivery.Legacy {
				format = helpers.PageLegacy
				break
			}
		}
	}
	return format, nil
}

// sendPermissionCard runs on the Message FIFO. Callers publish the pending message
// coordinates only after the rich format and pagination have been recorded.
func sendPermissionCard(bs *types.BotState, sessionID, uuid string, chat int64, topicID int, data notify.PermissionData, suggestionLabel string) stores.SendResult {

	rows := []tg.KeyboardInlineButtonRow{helpers.Row(helpers.Button("Allow", "perm", "allow"), helpers.Button("Deny", "perm", "deny"))}
	if suggestionLabel != "" {
		rows = append(rows, helpers.Row(helpers.Button(suggestionLabel, "perm", "sAll")))
	}
	rows = append(rows, helpers.Row(helpers.Button("❌ Cancel", "perm", "cancel")))

	cfg, _ := config.LoadAppConfig()
	entry := &stores.PageEntry{
		Event: "PermissionRequest", TopicID: topicID, CurrentPage: 1, PermRows: rows,
		Project: data.Project, CWD: data.CWD, TmuxTarget: data.TmuxTarget,
		Source: &stores.PageSource{Raw: notify.BuildPermissionText(data)},
	}
	if err := helpers.BuildPermissionPages(entry, helpers.PageRich, min(helpers.EffectiveRichRunes(cfg.RichMaxRunes), 30000)); err != nil {
		return stores.SendResult{MainErr: fmt.Errorf("paginate PermissionRequest: %w", err)}
	}
	snap, _ := bs.PendingWait.GetSnapshot(uuid)
	owner := telegram.Owner{Kind: "approval", SessionID: sessionID, UUID: uuid, ToolID: snap.ToolUseID, ToolName: snap.ToolName, NativeApproval: snap.Backend == "agy"}
	if len(entry.Chunks) > 1 {
		owner.PermissionSource = entry.Source.Raw
		owner.RichLimit = min(helpers.EffectiveRichRunes(cfg.RichMaxRunes), 30000)
	}
	var randomID int64
	prepared := func(id int64) error { randomID = id; return nil }
	text, markup := helpers.PermissionPageView(entry)
	var delivery helpers.RichDelivery
	sent, err := helpers.RetrySendRich(bs.Bot, chat, text, helpers.RichSendOpts{
		Owner: owner, Prepared: prepared, TopicID: topicID,
		Markup:              markup,
		SkipEntityDetection: true,
		LegacyHTML:          text,
		Delivery:            &delivery,
	})
	if errors.Is(err, helpers.ErrLegacyPageLimit) {
		if err := helpers.BuildPermissionPages(entry, helpers.PageLegacy, 0); err != nil {
			return stores.SendResult{MainErr: fmt.Errorf("paginate PermissionRequest: %w", err)}
		}
		if len(entry.Chunks) > 1 {
			owner.PermissionSource = entry.Source.Raw
		}
		text, markup = helpers.PermissionPageView(entry)
		sent, err = helpers.RetrySend(bs.Bot, chat, text, helpers.SendOpts{Owner: owner, Prepared: prepared, TopicID: topicID, HTML: true, Markup: markup})
		delivery.Legacy = true
	}
	if err != nil {
		return stores.SendResult{MainErr: fmt.Errorf("send PermissionRequest: %w", err)}
	}
	if sent == 0 {
		return stores.SendResult{MainErr: errors.New("send PermissionRequest returned no message ID")}
	}
	chatID := chat
	entry.Rich = !delivery.Legacy
	if len(entry.Chunks) > 1 {
		bs.Pages.Store(chatID, sent, sessionID, entry)
	}
	logger.Info(fmt.Sprintf("Permission request sent: tool=%s project=%s tmux=%s (msg_id=%d pages=%d) uuid=%s fmt=%s", data.ToolName, data.Project, data.TmuxTarget, sent, len(entry.Chunks), uuid, pendingCardFormat(entry.Rich)))
	logger.Info(fmt.Sprintf("TG permission message sent full_text:\n%s", text))
	return stores.SendResult{RandomID: randomID, MsgID: sent, ChatID: chatID, TopicID: topicID, MsgText: text, Rich: entry.Rich}
}
