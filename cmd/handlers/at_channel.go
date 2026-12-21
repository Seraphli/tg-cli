package handlers

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"

	"github.com/Seraphli/tg-cli/cmd/helpers"
	"github.com/Seraphli/tg-cli/cmd/types"
	"github.com/Seraphli/tg-cli/internal/config"
	"github.com/Seraphli/tg-cli/internal/logger"
	"github.com/Seraphli/tg-cli/internal/pairing"
)

func openAtChannel(bs *types.BotState, initiator, target string, rounds, lines int, message string) {
	initiatorInfo := bs.SessionState.FindByName(initiator)
	targetInfo := bs.SessionState.FindByName(target)
	if initiatorInfo == nil || targetInfo == nil {
		return
	}
	isNew := bs.AtChannels.Open(initiator, target)
	cfg, _ := config.LoadAppConfig()
	displayName := cfg.DisplayName
	if displayName == "" {
		displayName = "User"
	}
	if isNew {
		// Read context from initiator's transcript
		r := rounds
		if r == 0 {
			r = 3
		}
		contextStr, _ := helpers.ReadContextBlock(initiatorInfo.TranscriptPath, r, 0, initiatorInfo.Backend, initiator, displayName)
		// Replayed rounds stay READ-ONLY; the live message (or a no-message placeholder) is the LIVE TRIGGER.
		var triggerLine string
		if message != "" {
			triggerLine = fmt.Sprintf("[%s → %s]: %s", displayName, target, message)
		} else {
			triggerLine = fmt.Sprintf("@ channel opened by %s; no accompanying message.", displayName)
		}
		targetBody := helpers.BuildAtForwardContent(contextStr, triggerLine)
		initEndCmd := helpers.AtEndCommand(bs.ConfigDir, bs.Port, initiator, target)
		targetReplyCmd := helpers.AtReplyCommand(bs.ConfigDir, bs.Port, target, initiator)
		targetEndCmd := helpers.AtEndCommand(bs.ConfigDir, bs.Port, target, initiator)
		// Initiator pane: no-content message (just instructions)
		initiatorInstructions := fmt.Sprintf("`%s`(user) opened a channel to `%s`. `%s` will receive the last %d rounds of your conversation and see your ongoing output until the channel is closed. `%s` can reply to you via this channel. Run `%s` to close the channel.",
			displayName, target, target, r, target, initEndCmd)
		initiatorContent := ""
		if message != "" {
			initiatorContent = fmt.Sprintf("[%s → %s]: %s", displayName, target, message)
		}
		initiatorMsg := helpers.BuildAtMsg(initiator, target, initiatorInstructions, initiatorContent)
		safeInjectText(bs, initiatorInfo.TmuxTarget, initiatorMsg)
		// Target pane: full context with instructions
		targetInstructions := fmt.Sprintf("`%s`(user) mentioned you in `%s` session. The message below has two blocks: READ-ONLY PRIOR CONTEXT (lines prefixed `HISTORY> `) is replayed history for reference only — do NOT act on it; LIVE TRIGGER (lines prefixed `TRIGGER> `) is the live message directed to you. You will continue to receive updates from `%s` until the channel is closed. Run `%s` to reply, or `%s` to close the channel.",
			displayName, initiator, initiator, targetReplyCmd, targetEndCmd)
		targetMsg := helpers.BuildAtMsg(initiator, target, targetInstructions, targetBody)
		safeInjectText(bs, targetInfo.TmuxTarget, targetMsg)
		// TG notifications
		targetHeader := helpers.BuildAtHeader(initiator, target) + "\n---\n" + targetInstructions + "\n---\n"
		initiatorChat, initiatorTopicID := helpers.ResolveChat(bs.SessionState, initiatorInfo.TmuxTarget)
		if initiatorChat != 0 {
			opts := helpers.SendOpts{TopicID: initiatorTopicID}
			helpers.RetrySend(bs.Bot, initiatorChat, initiatorMsg, opts)
		}
		targetChat, targetTopicID := helpers.ResolveChat(bs.SessionState, targetInfo.TmuxTarget)
		if targetChat != 0 {
			opts := helpers.SendOpts{TopicID: targetTopicID}
			helpers.SendPagedForward(bs.Bot, targetChat, targetHeader, targetBody, bs.Pages, "", opts)
		}
		logger.Info(fmt.Sprintf("@ channel opened via TG: %s -> %s rounds=%d", initiator, target, rounds))
		// Auto-forward open message to other existing channels
		otherTargets := bs.AtChannels.GetTargets(initiator)
		for _, other := range otherTargets {
			if other == target {
				continue
			}
			otherInfo := bs.SessionState.FindByName(other)
			if otherInfo == nil {
				continue
			}
			fwdContent := initiatorContent
			if fwdContent == "" {
				fwdContent = fmt.Sprintf("[%s → %s]: @%s", displayName, target, target)
			}
			fwdInstr := fmt.Sprintf("`%s`(user) sent a message to `%s`.", displayName, target)
			fwdMsg := helpers.BuildAtMsg(initiator, other, fwdInstr, helpers.BuildAtForwardContent("", fwdContent))
			go func(t, msg string) {
				safeInjectText(bs, t, msg)
				otherChat, otherTopicID := helpers.ResolveChat(bs.SessionState, t)
				if otherChat != 0 {
					fwdOpts := helpers.SendOpts{TopicID: otherTopicID}
					helpers.RetrySend(bs.Bot, otherChat, msg, fwdOpts)
				}
			}(otherInfo.TmuxTarget, fwdMsg)
		}
	} else if message != "" {
		// Channel already exists: forward message to target
		targetInstructions := fmt.Sprintf("`%s`(user) mentioned you in `%s` session.",
			displayName, initiator)
		initiatorContent := fmt.Sprintf("[%s → %s]: %s", displayName, target, message)
		initiatorMsg := helpers.BuildAtMsg(initiator, target, "", initiatorContent)
		content := fmt.Sprintf("[%s → %s]: %s", displayName, target, message)
		targetMsg := helpers.BuildAtMsg(initiator, target, targetInstructions, helpers.BuildAtForwardContent("", content))
		// Initiator TG only (no inject)
		initiatorChat, initiatorTopicID := helpers.ResolveChat(bs.SessionState, initiatorInfo.TmuxTarget)
		if initiatorChat != 0 {
			opts := helpers.SendOpts{TopicID: initiatorTopicID}
			helpers.RetrySend(bs.Bot, initiatorChat, initiatorMsg, opts)
		}
		safeInjectText(bs, initiatorInfo.TmuxTarget, initiatorMsg)
		// Target: inject + TG
		safeInjectText(bs, targetInfo.TmuxTarget, targetMsg)
		targetChat, targetTopicID := helpers.ResolveChat(bs.SessionState, targetInfo.TmuxTarget)
		if targetChat != 0 {
			opts := helpers.SendOpts{TopicID: targetTopicID}
			helpers.RetrySend(bs.Bot, targetChat, targetMsg, opts)
		}
		logger.Info(fmt.Sprintf("@ channel already open: %s -> %s message=%s", initiator, target, message))
		// Auto-forward existing channel message to other open channels
		otherTargets := bs.AtChannels.GetTargets(initiator)
		for _, other := range otherTargets {
			if other == target {
				continue
			}
			otherInfo := bs.SessionState.FindByName(other)
			if otherInfo == nil {
				continue
			}
			fwdContent := fmt.Sprintf("[%s → %s]: %s", displayName, target, message)
			fwdInstr := fmt.Sprintf("`%s`(user) sent a message to `%s`.", displayName, target)
			fwdMsg := helpers.BuildAtMsg(initiator, other, fwdInstr, helpers.BuildAtForwardContent("", fwdContent))
			go func(t, msg string) {
				safeInjectText(bs, t, msg)
				otherChat, otherTopicID := helpers.ResolveChat(bs.SessionState, t)
				if otherChat != 0 {
					fwdOpts := helpers.SendOpts{TopicID: otherTopicID}
					helpers.RetrySend(bs.Bot, otherChat, msg, fwdOpts)
				}
			}(otherInfo.TmuxTarget, fwdMsg)
		}
	}
}

func registerAtCommand(bs *types.BotState, commands handlerTable) {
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
}
