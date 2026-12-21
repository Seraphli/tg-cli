package handlers

import (
	"bufio"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/Seraphli/tg-cli/cmd/helpers"
	"github.com/Seraphli/tg-cli/cmd/stores"
	"github.com/Seraphli/tg-cli/cmd/types"
	"github.com/Seraphli/tg-cli/internal/injector"
	"github.com/Seraphli/tg-cli/internal/logger"
	"github.com/Seraphli/tg-cli/internal/telegram"
)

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

func registerCCCommands(bs *types.BotState, bot *telegram.Client, commands handlerTable) {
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
}
