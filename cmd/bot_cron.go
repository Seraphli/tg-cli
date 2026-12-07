package cmd

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"time"

	"github.com/Seraphli/tg-cli/cmd/helpers"
	"github.com/Seraphli/tg-cli/cmd/stores"
	"github.com/Seraphli/tg-cli/internal/config"
	"github.com/Seraphli/tg-cli/internal/logger"
	"github.com/Seraphli/tg-cli/internal/notify"
	tele "gopkg.in/telebot.v3"
)

func startCronLoop(ctx context.Context, bs *BotState) {
	ticker := time.NewTicker(30 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			checkAndRunCronJobs(bs, time.Now())
		}
	}
}

// checkAndRunCronJobs starts every due job that has no run in flight. A job whose previous run has not
// returned (for example an inject waiting behind the session's hook queue) is skipped for this tick: no
// goroutine, no LastRun update.
func checkAndRunCronJobs(bs *BotState, now time.Time) {
	for _, job := range bs.CronJobs.All() {
		if !shouldRunCronJob(job, now) {
			continue
		}
		if _, running := bs.CronRunning.LoadOrStore(job.ID, struct{}{}); running {
			continue
		}
		go func() {
			defer bs.CronRunning.Delete(job.ID)
			executeCronJob(job, bs, now)
		}()
	}
}

func shouldRunCronJob(job *stores.CronJob, now time.Time) bool {
	if job.Paused {
		return false
	}
	if dur, err := time.ParseDuration(job.Schedule); err == nil {
		if job.LastRun.IsZero() {
			return now.Sub(job.CreatedAt) >= dur
		}
		return now.Sub(job.LastRun) >= dur
	}
	return matchesCronExpression(job.Schedule, now) && (job.LastRun.IsZero() || now.Sub(job.LastRun) > 55*time.Second)
}

func executeCronJob(job *stores.CronJob, bs *BotState, now time.Time) {
	bs.CronJobs.UpdateLastRun(job.ID, now)
	logger.Info(fmt.Sprintf("Cron job executing: id=%s mode=%s schedule=%s", job.ID[:8], job.Mode, job.Schedule))
	switch job.Mode {
	case "print":
		executePrintJob(job, bs)
	case "inject":
		executeInjectJob(job, bs)
	}
	if job.Once {
		bs.CronJobs.Remove(job.ID)
		logger.Info(fmt.Sprintf("Cron job auto-deleted (once): id=%s", job.ID[:8]))
	}
}

func executePrintJob(job *stores.CronJob, bs *BotState) {
	cfg, _ := config.LoadAppConfig()
	claudeCmd := cfg.ClaudeCommand
	var args []string
	args = append(args, "-p", job.Prompt)
	if job.MaxTurns > 0 {
		args = append(args, "--max-turns", strconv.Itoa(job.MaxTurns))
	}
	if job.Fresh && job.SessionID != "" {
		bs.CronJobs.UpdateSessionID(job.ID, "")
		job.SessionID = ""
		logger.Info(fmt.Sprintf("Cron fresh mode: cleared session_id for id=%s", job.ID[:8]))
	}
	if job.SessionID != "" {
		args = append(args, "--resume", job.SessionID, "--output-format", "text")
	} else {
		args = append(args, "--output-format", "json")
	}
	args = append(args, "--dangerously-skip-permissions")
	c := exec.Command(claudeCmd, args...)
	if job.CWD != "" {
		c.Dir = job.CWD
	}
	var env []string
	for _, e := range os.Environ() {
		if !strings.HasPrefix(e, "CLAUDECODE=") {
			env = append(env, e)
		}
	}
	env = append(env, "TG_CLI_CRON=1")
	c.Env = env
	output, err := c.CombinedOutput()
	if err != nil {
		logger.Error(fmt.Sprintf("Cron print job failed: id=%s err=%v output=%s", job.ID[:8], err, string(output)))
		// Per-call status prefix + RAW body (Markdown, NOT pre-rendered).
		sendCronNotification(bs, job, fmt.Sprintf("❌ **Error:**\n%s", err.Error()), "")
		return
	}
	var result string
	if job.SessionID == "" {
		sid, res := parsePrintJobOutput(output)
		if sid != "" {
			bs.CronJobs.UpdateSessionID(job.ID, sid)
		}
		result = res
	} else {
		result = strings.TrimSpace(string(output))
	}
	logger.Info(fmt.Sprintf("Cron print job result: id=%s result=%s", job.ID[:8], result))
	if strings.HasPrefix(strings.TrimSpace(result), "HEARTBEAT_OK") {
		logger.Info(fmt.Sprintf("Cron heartbeat OK: id=%s", job.ID[:8]))
		return
	}
	// RAW result body (Markdown, NOT pre-rendered); no status prefix for a plain successful print.
	sendCronNotification(bs, job, result, "")
}

func parsePrintJobOutput(output []byte) (sessionID, result string) {
	var entries []json.RawMessage
	if err := json.Unmarshal(output, &entries); err != nil {
		return "", strings.TrimSpace(string(output))
	}
	for _, entry := range entries {
		var obj struct {
			Type      string `json:"type"`
			SessionID string `json:"session_id"`
			Result    string `json:"result"`
		}
		if err := json.Unmarshal(entry, &obj); err != nil {
			continue
		}
		if obj.Type == "result" {
			return obj.SessionID, obj.Result
		}
	}
	return "", strings.TrimSpace(string(output))
}

func executeInjectJob(job *stores.CronJob, bs *BotState) {
	// Try agent name first, then tmux target fallback
	var info *stores.SessionInfo
	if job.AgentName != "" {
		info = bs.SessionState.FindByName(job.AgentName)
	}
	if info == nil && job.TmuxTarget != "" {
		info = bs.SessionState.FindInfoByTarget(job.TmuxTarget)
	}
	agentLabel := job.AgentName
	if agentLabel == "" {
		agentLabel = job.TmuxTarget
	}
	if info == nil {
		logger.Info(fmt.Sprintf("Cron inject job: agent '%s' not online, sending TG notification", agentLabel))
		// Per-call status prefix + RAW body (Markdown). agentLabel/Prompt pass through the renderer.
		sendCronNotification(bs, job, fmt.Sprintf("⚠️ Agent **%s** is not online.\n\nPrompt:\n%s", agentLabel, job.Prompt), job.TmuxTarget)
		return
	}
	injectText := job.Prompt
	agyCompact := helpers.IsAGYCompactCommand(injectText) && helpers.IsAGYTarget(bs.SessionState, info.TmuxTarget)
	if !job.NoHeader && !agyCompact {
		headerName := job.Name
		if headerName == "" {
			headerName = job.ID[:8]
		}
		injectText = fmt.Sprintf("---\n⏰ Cron: %s\n---\n%s", headerName, job.Prompt)
	}
	p := helpers.SafeInjectTextParams{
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
		ResolveChat: func(t string) (*tele.Chat, string, int) {
			return helpers.ResolveChat(bs.SessionState, t)
		},
		FormatPaneID: notify.FormatPaneID,
	}
	var requeued bool
	if agyCompact {
		p.Requeued = &requeued
	}
	if err := helpers.SafeInjectText(p, info.TmuxTarget, injectText); err != nil {
		logger.Error(fmt.Sprintf("Cron inject job: inject failed: %v", err))
		sendCronNotificationPages(bs, job, info.TmuxTarget, func(nd notify.NotificationData, richMax int) ([]string, []string, error) {
			return helpers.SplitRichLegacyLiteralBodyPages(
				fmt.Sprintf("❌ **Inject failed**\nAgent: %s\n\nPrompt:", agentLabel),
				job.Prompt, "Error:\n"+err.Error(), nd, richMax,
			)
		})
		return
	}
	if requeued {
		return
	}
	logger.Info(fmt.Sprintf("Cron inject job: injected to '%s' target=%s text=%s", agentLabel, info.TmuxTarget, job.Prompt))
	// Per-call status prefix + RAW body (Markdown).
	sendCronNotification(bs, job, fmt.Sprintf("✅ Injected → %s\n\n%s", agentLabel, job.Prompt), info.TmuxTarget)
}

// sendCronNotification sends a Cron notification rendered from raw Markdown.
func sendCronNotification(bs *BotState, job *stores.CronJob, rawBody, tmuxTarget string) {
	sendCronNotificationPages(bs, job, tmuxTarget, func(nd notify.NotificationData, richMax int) ([]string, []string, error) {
		return helpers.SplitRichLegacyBodyPages(rawBody, nd, richMax)
	})
}

// sendCronNotificationPages wraps paired rich and legacy body chunks with the Cron header. A page
// builder error falls back to a single bounded plain-text notification.
func sendCronNotificationPages(bs *BotState, job *stores.CronJob, tmuxTarget string, build func(notify.NotificationData, int) ([]string, []string, error)) {
	chat, chatIDStr, topicID := helpers.ResolveChat(bs.SessionState, tmuxTarget)
	if chat == nil {
		return
	}
	cfg, _ := config.LoadAppConfig()
	richMax := cfg.RichMaxRunes
	if richMax <= 0 {
		richMax = 30000
	}
	baseND := notify.NotificationData{
		Event:          "Cron",
		CronJobID:      job.ID,
		CronName:       job.Name,
		CronNoHeader:   job.NoHeader,
		CWD:            job.CWD,
		TmuxTarget:     tmuxTarget,
		AgentName:      job.AgentName,
		ContextUsedPct: -1,
	}
	chunks, legacyChunks, err := build(baseND, richMax)
	if err != nil {
		// Minimal, independently bounded fallback: fixed message + job id[:8]; do NOT reuse the oversized
		// CronName/body. No pagination, never loop.
		fallback := fmt.Sprintf("🔔 Cron %s: notification too large to render", job.ID[:8])
		if _, ferr := helpers.RetrySendRich(bs.Bot, chat, fallback, helpers.RichSendOpts{
			TopicID:    topicID,
			LegacyHTML: fallback,
		}); ferr == nil {
			logger.Info(fmt.Sprintf("Cron notification fallback sent: chat=%s id=%s err=%v", chatIDStr, job.ID[:8], err))
		}
		return
	}
	pageND := func(page int) notify.NotificationData {
		nd := baseND
		if len(chunks) > 1 {
			nd.Page = page
			nd.TotalPages = len(chunks)
		}
		return nd
	}
	// Page 1.
	nd1 := pageND(1)
	nd1.Body = chunks[0]
	richText := helpers.InsertRichHr(notify.BuildNotificationText(nd1))
	nd1Legacy := pageND(1)
	nd1Legacy.Body = legacyChunks[0]
	legacyText := notify.BuildNotificationText(nd1Legacy)
	var delivery helpers.RichDelivery
	opts := helpers.RichSendOpts{
		TopicID:    topicID,
		LegacyHTML: legacyText,
		Delivery:   &delivery,
	}
	if len(chunks) > 1 {
		opts.Markup = helpers.BuildPageKeyboard(1, len(chunks))
	}
	sent, serr := helpers.RetrySendRich(bs.Bot, chat, richText, opts)
	if serr != nil {
		return
	}
	if len(chunks) > 1 && sent != nil && sent.ID != 0 {
		bs.Pages.Store(helpers.MessageChatID(sent, chat), sent.ID, "", &stores.PageEntry{
			Chunks:         chunks,
			LegacyChunks:   legacyChunks,
			Event:          "Cron",
			CWD:            job.CWD,
			TmuxTarget:     tmuxTarget,
			AgentName:      job.AgentName,
			ContextUsedPct: -1,
			CronJobID:      job.ID,
			CronName:       job.Name,
			CronNoHeader:   job.NoHeader,
			Rich:           !delivery.Legacy,
			CurrentPage:    1,
			TopicID:        topicID,
		})
	}
	logger.Info(fmt.Sprintf("Cron notification sent: chat=%s pages=%d body=%s", chatIDStr, len(chunks), richText))
}

func matchesCronExpression(expr string, t time.Time) bool {
	fields := strings.Fields(expr)
	if len(fields) != 5 {
		return false
	}
	return matchCronField(fields[0], t.Minute(), 0, 59) &&
		matchCronField(fields[1], t.Hour(), 0, 23) &&
		matchCronField(fields[2], t.Day(), 1, 31) &&
		matchCronField(fields[3], int(t.Month()), 1, 12) &&
		matchCronField(fields[4], int(t.Weekday()), 0, 6)
}

func matchCronField(field string, value, min, max int) bool {
	if field == "*" {
		return true
	}
	if strings.Contains(field, "/") {
		parts := strings.SplitN(field, "/", 2)
		step, err := strconv.Atoi(parts[1])
		if err != nil || step <= 0 {
			return false
		}
		if parts[0] == "*" {
			return value%step == 0
		}
		rangeParts := strings.SplitN(parts[0], "-", 2)
		if len(rangeParts) == 2 {
			lo, _ := strconv.Atoi(rangeParts[0])
			hi, _ := strconv.Atoi(rangeParts[1])
			if value < lo || value > hi {
				return false
			}
			return (value-lo)%step == 0
		}
		return false
	}
	if strings.Contains(field, ",") {
		for _, part := range strings.Split(field, ",") {
			if matchCronField(strings.TrimSpace(part), value, min, max) {
				return true
			}
		}
		return false
	}
	if strings.Contains(field, "-") {
		parts := strings.SplitN(field, "-", 2)
		lo, _ := strconv.Atoi(parts[0])
		hi, _ := strconv.Atoi(parts[1])
		return value >= lo && value <= hi
	}
	n, err := strconv.Atoi(field)
	if err != nil {
		return false
	}
	return value == n
}

func generateCronID() string {
	b := make([]byte, 8)
	rand.Read(b)
	return hex.EncodeToString(b)
}
