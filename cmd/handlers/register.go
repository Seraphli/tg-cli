package handlers

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/Seraphli/tg-cli/cmd/helpers"
	"github.com/Seraphli/tg-cli/cmd/stores"
	"github.com/Seraphli/tg-cli/cmd/types"
	"github.com/Seraphli/tg-cli/internal/config"
	"github.com/Seraphli/tg-cli/internal/injector"
	"github.com/Seraphli/tg-cli/internal/logger"
	"github.com/Seraphli/tg-cli/internal/markdown"
	"github.com/Seraphli/tg-cli/internal/notify"
	"github.com/Seraphli/tg-cli/internal/pairing"
	"github.com/Seraphli/tg-cli/internal/telegram"
	"github.com/gotd/td/constant"
	"github.com/gotd/td/tg"
)

// BindMenuItem describes a session entry for the bind selection menu.
type BindMenuItem struct {
	Key   string // name or sessionID
	Label string
}

// BindMenuContext holds the context for an active bind selection menu.
type BindMenuContext struct {
	Items   []BindMenuItem
	ChatID  int64
	TopicID int
	Forum   bool   // forum supergroup: only named sessions are listed and a bind gives the session its own topic
	Title   string // title of the chat the menu was opened in, stored with the route
}

var builtinTools = []string{
	"Edit", "Write", "Bash", "Read", "Glob", "Grep",
	"Agent", "WebFetch", "WebSearch", "MCP", "Skill",
	"TaskCreate", "TaskUpdate", "TaskGet", "TaskList", "TaskStop", "TaskOutput",
	"NotebookEdit", "EnterPlanMode", "ExitPlanMode",
	"EnterWorktree", "ExitWorktree", "Other",
}

// buildToolsMenu builds an inline keyboard for tool notification selection.
func buildToolsMenu(selected []string) *tg.ReplyInlineMarkup {
	availTools := builtinTools
	menu := &tg.ReplyInlineMarkup{}
	selectedSet := make(map[string]bool)
	for _, t := range selected {
		selectedSet[t] = true
	}
	var rows []tg.KeyboardInlineButtonRow
	var pending []tg.KeyboardInlineButton
	for _, tool := range availTools {
		label := "⬜ " + tool
		if selectedSet[tool] {
			label = "✅ " + tool
		}
		pending = append(pending, helpers.Button(label, "tools_toggle", tool))
		if len(pending) == 3 {
			rows = append(rows, helpers.Row(pending...))
			pending = nil
		}
	}
	if len(pending) > 0 {
		rows = append(rows, helpers.Row(pending...))
	}
	// Add All toggle button on the last row
	allSelected := len(selected) >= len(availTools)
	if allSelected {
		for _, tool := range availTools {
			if !selectedSet[tool] {
				allSelected = false
				break
			}
		}
	}
	allLabel := "⬜ All"
	if allSelected {
		allLabel = "✅ All"
	}
	rows = append(rows, helpers.Row(helpers.Button(allLabel, "tools_toggle_all")))
	menu = helpers.Keyboard(rows...)
	return menu
}

// ScanCustomCommands scans ~/.claude/commands/ for custom slash commands.
func ScanCustomCommands() map[string]stores.CustomCmd {
	home, err := os.UserHomeDir()
	if err != nil {
		return nil
	}
	commandsDir := filepath.Join(home, ".claude", "commands")
	result := make(map[string]stores.CustomCmd)
	filepath.Walk(commandsDir, func(path string, info os.FileInfo, err error) error {
		if err != nil || info.IsDir() || !strings.HasSuffix(path, ".md") {
			return nil
		}
		rel, _ := filepath.Rel(commandsDir, path)
		name := strings.TrimSuffix(rel, ".md")
		// Build CC command name: dir/file → dir:file
		parts := strings.Split(name, string(filepath.Separator))
		ccName := strings.Join(parts, ":")
		// Build TG command name: replace : and - with _
		tgName := strings.ReplaceAll(ccName, ":", "_")
		tgName = strings.ReplaceAll(tgName, "-", "_")
		// Read description: parse YAML frontmatter if present, else use first line
		desc := "Custom command: /" + ccName
		f, err := os.Open(path)
		if err == nil {
			scanner := bufio.NewScanner(f)
			if scanner.Scan() {
				line := strings.TrimSpace(scanner.Text())
				if line == "---" {
					// YAML frontmatter: scan until closing --- and extract description
					for scanner.Scan() {
						fmLine := strings.TrimSpace(scanner.Text())
						if fmLine == "---" {
							break
						}
						if strings.HasPrefix(fmLine, "description:") {
							desc = helpers.TruncateStr(strings.TrimSpace(strings.TrimPrefix(fmLine, "description:")), 200)
						}
					}
				} else {
					line = strings.TrimLeft(line, "# ")
					if len(line) > 0 {
						desc = helpers.TruncateStr(line, 200)
					}
				}
			}
			f.Close()
		}
		result[tgName] = stores.CustomCmd{Desc: desc, CCName: ccName}
		return nil
	})
	return result
}

// extractReplyTarget finds the pane in either a folded rich header or plain text.
func extractReplyTarget(replyTo *tg.Message) (*injector.TmuxTarget, error) {
	if replyTo == nil {
		return nil, fmt.Errorf("no reply message")
	}
	header, body := replyText(replyTo)
	if targetPtr, err := helpers.ExtractTmuxTargetFromText(header + "\n" + body); err == nil && targetPtr != nil {
		return targetPtr, nil
	}
	return nil, fmt.Errorf("no tmux target in reply")
}

// resolveReplyTargetFromReply resolves + liveness-checks a tmux target from a reply-to notification (its 📟 line).
func resolveReplyTargetFromReply(bs *types.BotState, replyTo *tg.Message) (injector.TmuxTarget, error) {
	targetPtr, err := extractReplyTarget(replyTo)
	if err != nil || targetPtr == nil {
		return injector.TmuxTarget{}, fmt.Errorf("no target found")
	}
	tmuxStr := injector.FormatTarget(*targetPtr)
	if !checkSessionAlive(bs, tmuxStr) {
		return injector.TmuxTarget{}, fmt.Errorf("session not found")
	}
	return *targetPtr, nil
}

func injectAGYCompact(bs *types.BotState, c *incoming, tmuxTarget, text string) error {
	msg := c.msg
	receipt := stores.ReactionEntry{ChatID: c.chatID, MsgID: msg.ID}
	receipt.Acknowledge(bs.Bot)
	p := injectParams(bs)
	p.Receipt = &receipt
	if err := helpers.SafeInjectText(p, tmuxTarget, text); err != nil {
		return c.replyText(fmt.Sprintf("❌ Injection failed: %v", err))
	}
	return nil
}

// Register registers all Telegram bot handlers.
func Register(bs *types.BotState) {
	bot := bs.Bot
	d := bot.Dispatcher
	d.OnBefore(func(_ context.Context, _ tg.Entities, u tg.UpdateClass) error {
		logger.Info("TG recv " + u.TypeName())
		return nil
	})
	d.OnMessageID(func(ctx context.Context, _ tg.Entities, u *tg.UpdateMessageID) error {
		err := bot.Confirm(ctx, u.RandomID, u.ID)
		if errors.Is(err, telegram.ErrConflict) {
			return nil
		}
		return err
	})
	commands := handlerTable{}
	// Build TG→CC name mapping
	ccCommandMap := make(map[string]string)
	for tgName := range stores.CCBuiltinCommands {
		ccName := tgName
		if tgName == "terminal_setup" {
			ccName = "terminal-setup"
		}
		ccCommandMap[tgName] = ccName
	}
	customCmds := ScanCustomCommands()
	for tgName, cmd := range customCmds {
		ccCommandMap[tgName] = cmd.CCName
	}
	// /rewind is handled by the bot (rewind.go), not forwarded to the pane as text
	delete(ccCommandMap, "rewind")

	// Register CC command handlers
	for tgName, ccName := range ccCommandMap {
		tg, cc := tgName, ccName
		commands.add("/"+tg, func(c *incoming) error {
			text := "/" + cc
			if payload := strings.TrimSpace(c.payload); payload != "" {
				text += " " + payload
			}
			// Try reply path first when ReplyTo exists and contains target info
			if c.reply != nil {
				target, err := resolveReplyTargetFromReply(bs, c.reply)
				if err == nil {
					tmuxStr := injector.FormatTarget(target)
					if helpers.IsAGYCompactCommand(text) && helpers.IsAGYTarget(bs.SessionState, tmuxStr) {
						return injectAGYCompact(bs, c, tmuxStr, text)
					}
					// Check for pending tool wait via PendingWait (target-based, snap.UUID path)
					if pwSnap, hasPW := bs.PendingWait.FindByTmuxTarget(tmuxStr); hasPW {
						switch pwSnap.ToolName {
						default:
							// Cancel perm via snapshot then delayed inject (any non-AskQ tool is a PermReq)
							helpers.CancelPermBySnapshot(bs, extractTarget, *pwSnap)
							go func() {
								time.Sleep(3 * time.Second)
								helpers.QueuedInject(bs.SessionEvents, bs.SessionState, target, text)
							}()
							logger.Info(fmt.Sprintf("Permission cancelled via CC command (reply) + delayed inject: target=%s text=%s", tmuxStr, text))
							recordPending(bs, tmuxStr, c.chatID, c.msg.ID)
							return nil
						case "AskUserQuestion":
							// Resolve AskQ — build answer from snap.Questions
							if waitEntry, wok := bs.PendingWait.Get(pwSnap.UUID); wok {
								answers := make(map[string]string)
								if len(pwSnap.Questions) > 0 {
									answers[pwSnap.Questions[0].QuestionText] = text
								} else {
									answers["question"] = text
								}
								ccOutput := helpers.BuildAskCCOutput(waitEntry.Payload, answers)
								frozenMarkup := helpers.BuildFrozenMarkup(pwSnap.Questions, "✅ Text answer", pwSnap.MsgText)
								capturedUUID := pwSnap.UUID
								won, _, _ := bs.PendingWait.ResolveIfUnresolved(pwSnap.UUID, stores.WaitEvent{
									Type:   "answer",
									Output: ccOutput,
								})
								if won {
									capturedMarkup := frozenMarkup
									bs.PendingMsgStore.EditOrDefer(capturedUUID, func(eID int, eChatID int64, body string, _ int) {
										editMsg := telegram.MessageAt(eChatID, eID)
										err := helpers.RetryFreezeEditAuto(bot, editMsg, pwSnap.Rich, body, capturedMarkup)
										if err != nil {
											logger.Error(fmt.Sprintf("CC command (reply): AskQ EDIT failed msg_id=%d err=%v", eID, err))
										} else {
											logger.Info(fmt.Sprintf("CC command (reply): AskQ EDIT completed msg_id=%d", eID))
										}
									})
									logger.Info(fmt.Sprintf("AskUserQuestion resolved via CC command (reply): uuid=%s text=%s", pwSnap.UUID, text))
								}
							}
							recordPending(bs, tmuxStr, c.chatID, c.msg.ID)
							return nil
						}
					}
					if err := helpers.QueuedInject(bs.SessionEvents, bs.SessionState, target, text); err != nil {
						return c.replyText(fmt.Sprintf("❌ Injection failed: %v", err))
					}
					recordPending(bs, tmuxStr, c.chatID, c.msg.ID)
					return nil
				}
				// ReplyTo exists but no target found (e.g. topic anchor) — fall through to group path
			}
			// Group path
			if c.chatID < 0 {
				tmuxStr, target, err := resolveGroupTarget(bs, c.chatID, c.topicID)
				if err != nil {
					if err.Error() == "no targets bound" {
						return c.replyText("💡 Please reply to a notification message to target a session.")
					}
					if err.Error() == "multiple sessions bound" {
						return c.replyText("❌ Multiple sessions bound to this group. Reply to a specific notification.")
					}
					return c.replyText("❌ tmux session not found.")
				}
				if helpers.IsAGYCompactCommand(text) && helpers.IsAGYTarget(bs.SessionState, tmuxStr) {
					return injectAGYCompact(bs, c, tmuxStr, text)
				}
				// Check for pending tool wait via PendingWait (target-based, snap.UUID path)
				if pwSnap, hasPW := bs.PendingWait.FindByTmuxTarget(tmuxStr); hasPW {
					switch pwSnap.ToolName {
					default:
						// Cancel perm via snapshot then delayed inject (any non-AskQ tool is a PermReq)
						helpers.CancelPermBySnapshot(bs, extractTarget, *pwSnap)
						go func() {
							time.Sleep(3 * time.Second)
							helpers.QueuedInject(bs.SessionEvents, bs.SessionState, target, text)
						}()
						logger.Info(fmt.Sprintf("Permission cancelled via CC command (group) + delayed inject: target=%s text=%s", tmuxStr, text))
						recordPending(bs, tmuxStr, c.chatID, c.msg.ID)
						return nil
					case "AskUserQuestion":
						// Resolve AskQ — build answer from snap.Questions
						if waitEntry, wok := bs.PendingWait.Get(pwSnap.UUID); wok {
							answers := make(map[string]string)
							if len(pwSnap.Questions) > 0 {
								answers[pwSnap.Questions[0].QuestionText] = text
							} else {
								answers["question"] = text
							}
							ccOutput := helpers.BuildAskCCOutput(waitEntry.Payload, answers)
							frozenMarkup := helpers.BuildFrozenMarkup(pwSnap.Questions, "✅ Text answer", pwSnap.MsgText)
							capturedUUID := pwSnap.UUID
							won, _, _ := bs.PendingWait.ResolveIfUnresolved(pwSnap.UUID, stores.WaitEvent{
								Type:   "answer",
								Output: ccOutput,
							})
							if won {
								capturedMarkup := frozenMarkup
								bs.PendingMsgStore.EditOrDefer(capturedUUID, func(eID int, eChatID int64, body string, _ int) {
									editMsg := telegram.MessageAt(eChatID, eID)
									err := helpers.RetryFreezeEditAuto(bot, editMsg, pwSnap.Rich, body, capturedMarkup)
									if err != nil {
										logger.Error(fmt.Sprintf("CC command (group): AskQ EDIT failed msg_id=%d err=%v", eID, err))
									} else {
										logger.Info(fmt.Sprintf("CC command (group): AskQ EDIT completed msg_id=%d", eID))
									}
								})
								logger.Info(fmt.Sprintf("AskUserQuestion resolved via CC command (group): uuid=%s text=%s", pwSnap.UUID, text))
							}
						}
						recordPending(bs, tmuxStr, c.chatID, c.msg.ID)
						return nil
					}
				}
				if err := helpers.QueuedInject(bs.SessionEvents, bs.SessionState, target, text); err != nil {
					return c.replyText(fmt.Sprintf("❌ Injection failed: %v", err))
				}
				logger.Info(fmt.Sprintf("Group quick reply (command): target=%s text=%s", tmuxStr, text))
				recordPending(bs, tmuxStr, c.chatID, c.msg.ID)
				return nil
			}
			return c.replyText("💡 Please reply to a notification message to target a session.")
		})
	}

	commands.add("/resume", func(c *incoming) error {
		payload := strings.TrimSpace(c.payload)
		tmuxStr, target, msg := resolveSessionTarget(bs, c)
		if msg != "" {
			return c.replyText(msg)
		}
		// With payload: inject /resume <payload> directly
		agy := helpers.DetectBackend(tmuxStr) == "agy"
		if payload != "" {
			if agy {
				if err := helpers.RestartAGY(bs.SessionState, target, payload); err != nil {
					return c.replyText("❌ " + err.Error())
				}
				return c.replyText("✅ Antigravity conversation resumed.")
			}
			if err := helpers.QueuedInject(bs.SessionEvents, bs.SessionState, target, "/resume "+payload); err != nil {
				return c.replyText(fmt.Sprintf("❌ Injection failed: %v", err))
			}
			recordPending(bs, tmuxStr, c.chatID, c.msg.ID)
			return nil
		}
		// Without payload: show session picker
		var cwd string
		info := bs.SessionState.FindInfoByTarget(tmuxStr)
		logger.Debug(fmt.Sprintf("/resume: findInfoByTarget tmuxStr=%s found=%v", tmuxStr, info != nil))
		if info != nil && info.CWD != "" {
			cwd = info.CWD
		} else {
			// Fallback: get CWD directly from tmux pane
			if target, parseErr := injector.ParseTarget(tmuxStr); parseErr == nil {
				out, err := injector.TmuxCmd(target, "display-message", "-p", "-t", target.PaneID, "#{pane_current_path}").Output()
				if err == nil {
					cwd = strings.TrimSpace(string(out))
				}
			}
			logger.Debug(fmt.Sprintf("/resume: tmux fallback cwd=%s", cwd))
		}
		if cwd == "" {
			return c.replyText("❌ No working directory info available for this session.")
		}
		currentSID, _ := bs.SessionState.FindByTarget(tmuxStr)
		var sessions []helpers.SessionListEntry
		var err error
		if agy {
			sessions, err = helpers.ListAGYConversations(8, currentSID)
		} else if info != nil && info.ProjectDir != "" {
			sessions, err = helpers.ListProjectSessionsByDir(info.ProjectDir, 8, currentSID)
		} else {
			sessions, err = helpers.ListProjectSessions(cwd, 8, currentSID)
		}
		if err != nil || len(sessions) == 0 {
			return c.replyText("📂 No previous sessions found for this project.")
		}
		if len(sessions) == 0 {
			return c.replyText("📂 No other sessions found for this project.")
		}
		kb := helpers.BuildResumeKeyboard(sessions)
		var lines []string
		lines = append(lines, "📟 "+notify.FormatPaneID(tmuxStr))
		lines = append(lines, "")
		for i, s := range sessions {
			prefix := "🤖"
			if s.SummarySource == "user" {
				prefix = "👤"
			}
			lines = append(lines, fmt.Sprintf("%d. %s %s — %s", i+1, prefix, markdown.EscapeHTML(helpers.TruncateStr(s.Summary, 500)), helpers.RelativeTime(s.Modified)))
		}
		text := strings.Join(lines, "\n")
		_, err = helpers.RetrySend(bot, c.chatID, text, helpers.SendOpts{TopicID: c.topicID, HTML: true, Markup: kb})
		if err != nil {
			return c.replyText(fmt.Sprintf("❌ Failed to send: %v", err))
		}
		return nil
	})

	commands.add("/rewind", func(c *incoming) error { return handleRewindCommand(bs, c) })
	commands.add("/bot_history", func(c *incoming) error { return handleAGYHistoryCommand(bs, c) })

	commands.add("/start", func(c *incoming) error {
		kb := &tg.ReplyInlineMarkup{}
		appendDeleteButton(kb)
		return c.replyText("tg-cli bot is running. Use /bot_pair to pair this chat.", kb)
	})

	commands.add("/bot_pair", func(c *incoming) error {
		userID := strconv.FormatInt(c.senderID, 10)
		chatID := strconv.FormatInt(c.chatID, 10)
		if pairing.IsAllowed(userID) || pairing.IsAllowed(chatID) {
			return c.replyText("Already paired.")
		}
		code := pairing.CreatePairingRequest(userID, chatID)
		return c.replyText(fmt.Sprintf("Pairing code: %s\n\nEnter this code in the bot terminal to approve.\n\nCode expires in 10 minutes.", code))
	})

	commands.add("/bot_bind", func(c *incoming) error {
		userID := strconv.FormatInt(c.senderID, 10)
		chatIDStr := strconv.FormatInt(c.chatID, 10)
		if !pairing.IsAllowed(userID) && !pairing.IsAllowed(chatIDStr) {
			return c.replyText("❌ Not paired. Use /bot_pair first.")
		}
		chatID := c.chatID
		topicID := c.topicID
		helpers.DiscoverAGYSessions(bs.SessionState)

		// Mode 1: /bot_bind <name> — bind by name
		name := strings.TrimSpace(c.payload)
		if name != "" {
			if err := config.UpdateRoutes(func(routes *config.Routes) bool {
				routes.NameRouteMap[name] = config.NameRoute{ChatID: chatID, TopicID: topicID, Title: c.title}
				return true
			}); err != nil {
				return c.replyText(fmt.Sprintf("❌ Failed to save binding: %v", err))
			}
			bot.TrackRoute(chatID)
			topicStr := ""
			if topicID != 0 {
				topicStr = fmt.Sprintf(", topic=%d", topicID)
			}
			logger.Info(fmt.Sprintf("Route bound: name=%s → chat=%d topic=%d by user=%s", name, chatID, topicID, userID))
			return replyCommandResult(c, fmt.Sprintf("✅ Bound to this chat.\n🏷 %s → %d%s", name, chatID, topicStr))
		}

		// Mode 2: reply to notification — bind session from replied message
		if c.reply != nil && !isTopicRootReply(c.msg) {
			targetPtr, err := extractReplyTarget(c.reply)
			if err != nil || targetPtr == nil {
				return c.replyText("❌ No tmux session info (📟) found in the replied message.")
			}
			tmuxStr := injector.FormatTarget(*targetPtr)
			sid, found := bs.SessionState.FindByTarget(tmuxStr)
			if !found {
				return c.replyText("❌ Session not found for that pane.")
			}
			info := bs.SessionState.FindInfoByTarget(tmuxStr)
			// Use name if available, otherwise session ID
			key := sid
			keyLabel := fmt.Sprintf("session:%s", sid[:8])
			if info != nil && info.Name != "" {
				key = info.Name
				keyLabel = info.Name
			}
			if err := config.UpdateRoutes(func(routes *config.Routes) bool {
				routes.NameRouteMap[key] = config.NameRoute{ChatID: chatID, TopicID: topicID, Title: c.title}
				return true
			}); err != nil {
				return c.replyText(fmt.Sprintf("❌ Failed to save binding: %v", err))
			}
			bot.TrackRoute(chatID)
			topicStr := ""
			if topicID != 0 {
				topicStr = fmt.Sprintf(", topic=%d", topicID)
			}
			logger.Info(fmt.Sprintf("Route bound: key=%s → chat=%d topic=%d by user=%s", key, chatID, topicID, userID))
			return replyCommandResult(c, fmt.Sprintf("✅ Bound to this chat.\n🏷 %s → %d%s", keyLabel, chatID, topicStr))
		}

		// Mode 3: no args, no reply — show session list buttons
		sessions := bs.SessionState.All()
		if len(sessions) == 0 {
			return c.replyText("No active sessions to bind.")
		}
		forum := false
		if constant.TDLibPeerID(c.chatID).IsChannel() {
			chatInfo, err := helpers.FetchChatInfo(bot, chatID)
			if err != nil {
				return c.replyText("❌ " + err.Error())
			}
			forum = chatInfo.IsForum
		}
		sel := &tg.ReplyInlineMarkup{}
		var rows []tg.KeyboardInlineButtonRow
		var lines []string
		var items []BindMenuItem
		idx := 1
		for sid, info := range sessions {
			if forum && info.Name == "" {
				continue
			}
			key := sid
			label := fmt.Sprintf("session:%s", sid[:8])
			if info.Name != "" {
				key = info.Name
				label = info.Name
			}
			cwdStr := ""
			if info.CWD != "" {
				cwdStr = " " + notify.CompressPath(info.CWD)
			}
			lines = append(lines, fmt.Sprintf("  %d. %s%s", idx, label, cwdStr))
			items = append(items, BindMenuItem{Key: key, Label: label})
			rows = append(rows, helpers.Row(helpers.Button(fmt.Sprintf("🔗 %d: %s", idx, label), "bind_select", fmt.Sprintf("%d", idx))))
			idx++
		}
		if len(items) == 0 {
			return c.replyText("❌ No named sessions to bind. Name a session first with /bot_name.")
		}
		sel = helpers.Keyboard(rows...)
		sent, err := helpers.RetrySend(bot, c.chatID, fmt.Sprintf("Select a session to bind to this chat:\n%s", strings.Join(lines, "\n")), helpers.SendOpts{TopicID: c.topicID, ReplyID: c.msg.ID, Markup: sel})
		if err == nil {
			bs.BindMenuItems.Store(stores.MessageKey(c.chatID, sent), BindMenuContext{Items: items, ChatID: chatID, TopicID: topicID, Forum: forum, Title: c.title})
		}
		return err
	})

	commands.add("/bot_unbind", func(c *incoming) error {
		userID := strconv.FormatInt(c.senderID, 10)
		chatIDStr := strconv.FormatInt(c.chatID, 10)
		if !pairing.IsAllowed(userID) && !pairing.IsAllowed(chatIDStr) {
			return c.replyText("❌ Not paired.")
		}
		// Mode 1: reply to notification — unbind session from replied message
		if c.reply != nil && !isTopicRootReply(c.msg) {
			targetPtr, err := extractReplyTarget(c.reply)
			if err != nil || targetPtr == nil {
				return c.replyText("❌ No tmux session info (📟) found in the replied message.")
			}
			tmuxStr := injector.FormatTarget(*targetPtr)
			sid, found := bs.SessionState.FindByTarget(tmuxStr)
			if !found {
				return c.replyText("❌ Session not found for that pane.")
			}
			info := bs.SessionState.FindInfoByTarget(tmuxStr)
			// Try unbind by name first, then by session ID
			var unboundKey string
			if err := config.UpdateRoutes(func(routes *config.Routes) bool {
				if info != nil && info.Name != "" {
					if _, ok := routes.NameRouteMap[info.Name]; ok {
						delete(routes.NameRouteMap, info.Name)
						unboundKey = info.Name
					}
				}
				if unboundKey == "" {
					if _, ok := routes.NameRouteMap[sid]; ok {
						delete(routes.NameRouteMap, sid)
						unboundKey = fmt.Sprintf("session:%s", sid[:8])
					}
				}
				return unboundKey != ""
			}); err != nil {
				return c.replyText(fmt.Sprintf("❌ Failed to save: %v", err))
			}
			if unboundKey == "" {
				return c.replyText("❌ No route binding found for this session.")
			}
			logger.Info(fmt.Sprintf("Route unbound (reply): key=%s by user=%s", unboundKey, userID))
			return c.replyText(fmt.Sprintf("✅ Unbound: %s", unboundKey))
		}
		// With arg: direct delete
		name := strings.TrimSpace(c.payload)
		if name != "" {
			found := false
			if err := config.UpdateRoutes(func(routes *config.Routes) bool {
				_, found = routes.NameRouteMap[name]
				delete(routes.NameRouteMap, name)
				return found
			}); err != nil {
				return c.replyText(fmt.Sprintf("❌ Failed to save: %v", err))
			}
			if !found {
				return c.replyText(fmt.Sprintf("❌ No route binding found for name: %s", name))
			}
			logger.Info(fmt.Sprintf("Route unbound (name): name=%s by user=%s", name, userID))
			return c.replyText(fmt.Sprintf("✅ Unbound agent name: %s", name))
		}
		// No arg: show inline buttons listing NameRouteMap entries
		routes, err := config.LoadRoutes()
		if err != nil {
			return c.replyText(fmt.Sprintf("❌ Failed to load config: %v", err))
		}
		if len(routes.NameRouteMap) == 0 {
			return c.replyText("No agent name route bindings to unbind.")
		}
		sel := &tg.ReplyInlineMarkup{}
		var rows []tg.KeyboardInlineButtonRow
		var lines []string
		var keys []string
		idx := 1
		for n, route := range routes.NameRouteMap {
			topicStr := ""
			if route.TopicID != 0 {
				topicStr = fmt.Sprintf(" topic=%d", route.TopicID)
			}
			lines = append(lines, fmt.Sprintf("  %d. %s → %d%s", idx, n, route.ChatID, topicStr))
			keys = append(keys, n)
			rows = append(rows, helpers.Row(helpers.Button(fmt.Sprintf("🗑 %d: %s", idx, n), "unbind_select", fmt.Sprintf("%d", idx))))
			idx++
		}
		sel = helpers.Keyboard(rows...)
		sent, err := helpers.RetrySend(bot, c.chatID, "Select a route to unbind:\n"+strings.Join(lines, "\n"), helpers.SendOpts{TopicID: c.topicID, ReplyID: c.msg.ID, Markup: sel})
		if err == nil {
			bs.UnbindMenuItems.Store(stores.MessageKey(c.chatID, sent), keys)
		}
		return err
	})

	commands.add("/bot_name", func(c *incoming) error {
		userID := strconv.FormatInt(c.senderID, 10)
		chatIDStr := strconv.FormatInt(c.chatID, 10)
		if !pairing.IsAllowed(userID) && !pairing.IsAllowed(chatIDStr) {
			return c.replyText("❌ Not paired.")
		}
		name := strings.TrimSpace(c.payload)
		if name == "" {
			return c.replyText("❌ Usage: /bot_name <name>")
		}
		helpers.DiscoverAGYSessions(bs.SessionState)
		// Resolve session: from replied message or single active session
		var sessionID string
		if c.reply != nil && !isTopicRootReply(c.msg) {
			targetPtr, err := extractReplyTarget(c.reply)
			if err != nil || targetPtr == nil {
				return c.replyText("❌ No tmux session info (📟) found in the replied message.")
			}
			sid, found := bs.SessionState.FindByTarget(injector.FormatTarget(*targetPtr))
			if !found {
				return c.replyText("❌ Session not found for that pane.")
			}
			sessionID = sid
		} else {
			sessions := bs.SessionState.All()
			if len(sessions) == 0 {
				return c.replyText("❌ No active sessions found.")
			}
			if len(sessions) > 1 {
				return c.replyText("❌ Multiple active sessions. Reply to a notification to target a specific session.")
			}
			for sid := range sessions {
				sessionID = sid
			}
		}
		ok, errMsg := bs.SessionState.SetName(sessionID, name)
		if !ok {
			return c.replyText(fmt.Sprintf("❌ Failed to set name: %s", errMsg))
		}
		bs.InjectQueue.ClearDeadTargets(injector.TargetExists)
		logger.Info(fmt.Sprintf("Session name set: session=%s name=%s by user=%s", sessionID, name, userID))
		return c.replyText(fmt.Sprintf("✅ Session named: %s", name))
	})

	commands.add("/bot_names", func(c *incoming) error {
		userID := strconv.FormatInt(c.senderID, 10)
		chatIDStr := strconv.FormatInt(c.chatID, 10)
		if !pairing.IsAllowed(userID) && !pairing.IsAllowed(chatIDStr) {
			return c.replyText("❌ Not paired.")
		}
		sessions := bs.SessionState.All()
		if len(sessions) == 0 {
			return c.replyText("No active sessions.")
		}
		sel := &tg.ReplyInlineMarkup{}
		var rows []tg.KeyboardInlineButtonRow
		var lines []string
		for sid, info := range sessions {
			label := notify.FormatPaneID(info.TmuxTarget)
			rawNameTag := ""
			escapedNameTag := ""
			if info.Name != "" {
				rawNameTag = " [" + info.Name + "]"
				escapedNameTag = " [" + markdown.EscapeHTML(info.Name) + "]"
			}
			lines = append(lines, fmt.Sprintf("  %s%s → %s", markdown.EscapeHTML(label), escapedNameTag, markdown.EscapeHTML(notify.CompressPath(info.CWD))))
			rows = append(rows, helpers.Row(helpers.Button(label+rawNameTag, "names", sid)))
		}
		sel = helpers.Keyboard(rows...)
		appendDeleteButton(sel)
		_, err := helpers.RetrySend(bot, c.chatID, "Select a session to name:\n"+strings.Join(lines, "\n"), helpers.SendOpts{TopicID: c.topicID, HTML: true, Markup: sel})
		return err
	})

	commands.add("/bot_new", func(c *incoming) error {
		userID := strconv.FormatInt(c.senderID, 10)
		chatID := strconv.FormatInt(c.chatID, 10)
		if !pairing.IsAllowed(userID) && !pairing.IsAllowed(chatID) {
			return c.replyText("❌ Not paired.")
		}
		args := strings.TrimSpace(c.payload)
		sessionName, workDir, command := ParseBotNewArgs(args)
		return StartLaunchFlow(bs, c, sessionName, workDir, command)
	})

	usageHandler := func(c *incoming) error {
		userID := strconv.FormatInt(c.senderID, 10)
		chatID := strconv.FormatInt(c.chatID, 10)
		if !pairing.IsAllowed(userID) && !pairing.IsAllowed(chatID) {
			return c.replyText("❌ Not paired.")
		}
		return handleUsageCommand(bs, c)
	}
	commands.add("/bot_usage", usageHandler)
	commands.add("/u", usageHandler)

	checkUpdateHandler := func(c *incoming) error {
		userID := strconv.FormatInt(c.senderID, 10)
		chatID := strconv.FormatInt(c.chatID, 10)
		if !pairing.IsAllowed(userID) && !pairing.IsAllowed(chatID) {
			return c.replyText("❌ Not paired.")
		}
		if c.chatID < 0 {
			chatIDInt := c.chatID
			found := false
			for _, info := range bs.SessionState.All() {
				if info.Name == "" {
					continue
				}
				routes, _ := config.LoadRoutes()
				if route, ok := routes.NameRouteMap[info.Name]; ok && route.ChatID == chatIDInt {
					if checkSessionVersionByTarget(bs, info.TmuxTarget) {
						found = true
					}
				}
			}
			if !found {
				return c.replyText("✅ All sessions in this group are up to date.")
			}
			return nil
		}
		count := checkAllSessionVersions(bs)
		if count == 0 {
			return c.replyText("✅ All sessions are up to date.")
		}
		return nil
	}
	commands.add("/cu", checkUpdateHandler)
	commands.add("/check_update", checkUpdateHandler)

	mergeHandler := func(c *incoming) error {
		userID := strconv.FormatInt(c.senderID, 10)
		chatID := strconv.FormatInt(c.chatID, 10)
		if !pairing.IsAllowed(userID) && !pairing.IsAllowed(chatID) {
			return c.replyText("❌ Not paired.")
		}
		if c.chatID >= 0 {
			return c.replyText("❌ Merge mode is only available in groups.")
		}
		key := stores.MergeKey(c.chatID)
		// Force cancel: /bot_merge cancel
		if strings.TrimSpace(c.payload) == "cancel" {
			buf, _ := bs.MergeBuffers.Finish(key)
			logger.Info(fmt.Sprintf("Merge force cancelled: chat=%d key=%s", c.chatID, key))
			if buf != nil && buf.NotifyMsgID != 0 {
				editMsg := telegram.MessageAt(buf.ChatID, buf.NotifyMsgID)
				helpers.RetryEdit(bot, editMsg, BuildMergeNotifyText("❌ Cancelled", buf.Items), helpers.SendOpts{HTML: true})
			}
			return c.replyText("📎 Merge mode cancelled.")
		}
		if bs.MergeBuffers.Get(key) != nil {
			return c.replyText("⚠️ Merge mode already active. Send messages, then click Submit.")
		}
		tmuxStr, _, err := resolveGroupTarget(bs, c.chatID, c.topicID)
		if err != nil {
			if err.Error() == "multiple sessions bound" {
				return c.replyText("❌ Multiple sessions bound. Reply to a specific notification.")
			}
			return c.replyText("❌ No tmux session bound to this chat.")
		}
		menu := &tg.ReplyInlineMarkup{}
		btnSubmit := helpers.Button("📤 Submit", "merge_submit")
		btnCancel := helpers.Button("❌ Cancel", "merge_cancel")
		menu = helpers.Keyboard(helpers.Row(btnSubmit, btnCancel))
		sent, err := helpers.RetrySend(bot, c.chatID, BuildMergeNotifyText("📝 Collecting (0 messages)", nil), helpers.SendOpts{TopicID: c.topicID, ReplyID: c.msg.ID, Markup: menu, HTML: true})
		if err != nil {
			return err
		}
		bs.MergeBuffers.Start(key, c.chatID, tmuxStr, sent)
		logger.Info(fmt.Sprintf("Merge started: chat=%d target=%s key=%s notify_msg=%d", c.chatID, tmuxStr, key, sent))
		return nil
	}
	commands.add("/bot_merge", mergeHandler)
	commands.add("/m", mergeHandler)

	commands.add("/bot_settings", func(c *incoming) error {
		userID := strconv.FormatInt(c.senderID, 10)
		chatID := strconv.FormatInt(c.chatID, 10)
		if !pairing.IsAllowed(userID) && !pairing.IsAllowed(chatID) {
			return c.replyText("❌ Not paired. Use /bot_pair first.")
		}
		_, err := SendSettingsMenu(bs, c.chatID, c.topicID)
		return err
	})

	commands.add("/bot_at", func(c *incoming) error {
		userID := strconv.FormatInt(c.senderID, 10)
		chatID := strconv.FormatInt(c.chatID, 10)
		if !pairing.IsAllowed(userID) && !pairing.IsAllowed(chatID) {
			return c.replyText("❌ Not paired. Use /bot_pair first.")
		}
		payload := strings.TrimSpace(c.payload)
		if payload == "" {
			return c.replyText("❌ Usage: /bot_at <Name> [message]\n/bot_at end <Name>")
		}
		parts := strings.SplitN(payload, " ", 2)
		targetName := parts[0]
		msg := ""
		if len(parts) > 1 {
			msg = parts[1]
		}
		if targetName == "end" {
			if msg == "" {
				return c.replyText("❌ Usage: /bot_at end <Name>")
			}
			endTarget := strings.TrimSpace(msg)
			tmuxStr, _, err := resolveGroupTarget(bs, c.chatID, c.topicID)
			if err != nil {
				return c.replyText("❌ No session bound to this group.")
			}
			initiatorInfo := bs.SessionState.FindInfoByTarget(tmuxStr)
			if initiatorInfo == nil || initiatorInfo.Name == "" {
				return c.replyText("❌ Session has no name.")
			}
			// Call /at/close API to reuse the full close logic (TG notifications + pane inject)
			creds, _ := config.LoadCredentials()
			port := creds.Port
			if port == 0 {
				port = 12500
			}
			closeBody, _ := json.Marshal(map[string]string{"initiator": initiatorInfo.Name, "target": endTarget})
			closeResp, closeErr := http.Post(fmt.Sprintf("http://127.0.0.1:%d/at/close", port), "application/json", bytes.NewReader(closeBody))
			if closeErr != nil {
				return c.replyText(fmt.Sprintf("❌ Close failed: %v", closeErr))
			}
			defer closeResp.Body.Close()
			if closeResp.StatusCode != 200 {
				respBody, _ := io.ReadAll(closeResp.Body)
				return c.replyText(fmt.Sprintf("❌ %s", string(respBody)))
			}
			return c.replyText(fmt.Sprintf("@ channel closed: %s ↔ %s", initiatorInfo.Name, endTarget))
		}
		tmuxStr, _, err := resolveGroupTarget(bs, c.chatID, c.topicID)
		if err != nil {
			return c.replyText("❌ No session bound to this group.")
		}
		initiatorInfo := bs.SessionState.FindInfoByTarget(tmuxStr)
		if initiatorInfo == nil || initiatorInfo.Name == "" {
			return c.replyText("❌ Session has no name. Use /bot_name to set one first.")
		}
		go openAtChannel(bs, initiatorInfo.Name, targetName, 3, 0, msg)
		return c.replyText(fmt.Sprintf("📨 Opening @ channel: %s → %s", initiatorInfo.Name, targetName))
	})

	RegisterMessageHandlers(bs, commands)
	RegisterCallbackHandlers(bs)
}

// resolveSessionTarget resolves the target of a command like /resume: the notification replied to, else the
// session bound to the group. msg is the reply text when it cannot be resolved.
func resolveSessionTarget(bs *types.BotState, c *incoming) (tmuxStr string, target injector.TmuxTarget, msg string) {
	if c.reply != nil && !isTopicRootReply(c.msg) {
		t, err := resolveReplyTargetFromReply(bs, c.reply)
		if err != nil {
			if err.Error() == "no target found" {
				return "", injector.TmuxTarget{}, "❌ No tmux session info found in the original message."
			}
			return "", injector.TmuxTarget{}, "❌ tmux session not found. The Claude Code session may have ended."
		}
		return injector.FormatTarget(t), t, ""
	}
	if c.chatID < 0 {
		ts, t, err := resolveGroupTarget(bs, c.chatID, c.topicID)
		if err != nil {
			if err.Error() == "no targets bound" {
				return "", injector.TmuxTarget{}, "💡 Please reply to a notification message to target a session."
			}
			if err.Error() == "multiple sessions bound" {
				return "", injector.TmuxTarget{}, "❌ Multiple sessions bound to this group. Reply to a specific notification."
			}
			return "", injector.TmuxTarget{}, "❌ tmux session not found."
		}
		logger.Debug(fmt.Sprintf("resolveSessionTarget: resolved tmuxStr=%s", ts))
		return ts, t, ""
	}
	return "", injector.TmuxTarget{}, "💡 Please reply to a notification message to target a session."
}
