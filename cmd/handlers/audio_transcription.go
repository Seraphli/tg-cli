package handlers

import (
	"crypto/sha256"
	"encoding/base64"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Seraphli/tg-cli/cmd/helpers"
	"github.com/Seraphli/tg-cli/cmd/types"
	"github.com/Seraphli/tg-cli/internal/config"
	"github.com/Seraphli/tg-cli/internal/logger"
	"github.com/Seraphli/tg-cli/internal/telegram"
	"github.com/gotd/td/tg"
)

// audioExt derives a file extension for an Audio/Document media file from its filename or MIME type,
// falling back to "bin" when neither yields anything usable.
func audioExt(fileName, mime string) string {
	if fileName != "" {
		if e := strings.TrimPrefix(filepath.Ext(fileName), "."); e != "" {
			return e
		}
	}
	if idx := strings.LastIndex(mime, "/"); idx != -1 && idx+1 < len(mime) {
		return mime[idx+1:]
	}
	return "bin"
}

// engineLabel returns the human-facing engine name used in retry-button labels and the voice status text.
func engineLabel(engine string) string {
	switch engine {
	case "api":
		return "API"
	case "sensevoice":
		return "SenseVoice"
	default:
		return "Whisper"
	}
}

// configuredRetryEngines lists every fully-configured transcription engine, in a stable (api, whisper,
// sensevoice) order, that a failure reply should offer a retry button for. Per the boss ruling every
// configured engine — INCLUDING the one that just failed — is retryable (a transient API failure still
// deserves an API retry), so the failed engine is not excluded. Empty slice when nothing is configured.
func configuredRetryEngines(cfg config.AppConfig) []string {
	var engines []string
	if cfg.VoiceAPIBaseURL != "" {
		engines = append(engines, "api")
	}
	if cfg.WhisperPath != "" && cfg.ModelPath != "" {
		engines = append(engines, "whisper")
	}
	if cfg.SherpaOnnxPath != "" && cfg.SenseVoiceModelPath != "" {
		engines = append(engines, "sensevoice")
	}
	return engines
}

// Bind unquoted voice retries to the originating session and pane within the callback byte limit.
func audioRouteKey(session, target string) string {
	sum := sha256.Sum256([]byte(session + "\x00" + target))
	return base64.RawURLEncoding.EncodeToString(sum[:12])
}

// buildRetryButtons builds one "🔁 Retry with <engine>" inline button per configured engine (each on its
// own row), the payload capturing the original routing (reply target msg ID + thread ID) at failure time.
// Returns nil when engines is empty.
func buildRetryButtons(engines []string, replyToID, threadID int, route ...string) *tg.ReplyInlineMarkup {
	if len(engines) == 0 {
		return nil
	}
	rows := make([]tg.KeyboardInlineButtonRow, 0, len(engines))
	for _, engine := range engines {
		data := engine + "|" + strconv.Itoa(replyToID) + "|" + strconv.Itoa(threadID)
		if len(route) > 0 && route[0] != "" {
			data += "|" + route[0]
		}
		btn := helpers.Button("🔁 Retry with "+engineLabel(engine), "vretry", data)
		rows = append(rows, helpers.Row(btn))
	}
	return helpers.Keyboard(rows...)
}

// audioStatusStateTag derives the state tag for a "Voice status" log line from a text that
// audioStatusText produced (its fixed, package-controlled prefix — "🕒" means queued, anything else
// means running) and the entry's verb. Never touches transcript content.
func audioStatusStateTag(text, verb string) string {
	if strings.HasPrefix(text, "🕒") {
		return "queued"
	}
	if verb == "Retrying" {
		return "retrying"
	}
	return "transcribing"
}

// updateAudioStatus recomputes the current display text for ticket and applies it to status, logging
// the state transition when (and only when) an edit actually happens (skips silently once ticket has
// left the queue — see audioStatusText).
func updateAudioStatus(status *audioStatus, ticket int64, verb, engine string) {
	text, ok := audioStatusText(ticket, verb, engine)
	if !ok {
		return
	}
	if status.update(text, nil) {
		logger.Info(fmt.Sprintf("Voice status: msg_id=%d state=%s", status.msgID(), audioStatusStateTag(text, verb)))
	}
}

// failAudioStatus edits status into the failure form: the error plus one retry button per fully
// configured engine (including the engine that just failed), or, with no engine configured, a plain
// message saying so and no buttons — configuredRetryEngines/buildRetryButtons UNCHANGED. replyToID/
// threadID come from c's own message (for the vretry retry path, c is the synthetic context whose
// ReplyTo/ThreadID were set from the original failure's captured payload, so a repeated failure keeps
// carrying the SAME recovery target forward, exactly as today). A topic-root ReplyTo (isTopicRootReply)
// is no reply: replyToID stays 0, so the retry takes the no-reply path too.
func failAudioStatus(status *audioStatus, c *incoming, cfg config.AppConfig, err error) {
	engines := configuredRetryEngines(cfg)
	if len(engines) == 0 {
		if status.update(fmt.Sprintf("❌ %v (no transcription engine configured to retry with)", err), nil) {
			logger.Info(fmt.Sprintf("Voice status: msg_id=%d state=failed", status.msgID()))
		}
		return
	}
	replyToID := 0
	if c.reply != nil && !isTopicRootReply(c.msg) {
		replyToID = c.reply.ID
	}
	markup := buildRetryButtons(engines, replyToID, c.topicID, c.audioRoute)
	if status.update(fmt.Sprintf("❌ %v", err), markup) {
		logger.Info(fmt.Sprintf("Voice status: msg_id=%d state=failed", status.msgID()))
	}
}

// handleAudioTranscription downloads and transcribes an audio/voice message by fileID, then routes the
// resulting text through processUserInput. forcedEngine, when set, transcribes with that specific
// engine (used by the "vretry" callback); empty uses the configured engine. existing, when non-nil, is
// an existing failure message to reuse (the vretry retry path) instead of sending a new reply; its old
// buttons are cleared in the same edit that starts the retry. The single status message (new or reused)
// carries the whole lifecycle in place — queued/transcribing (or retrying), then the transcript or a
// fresh failure+buttons — no other message is ever sent for this transcription. Returns nil on a
// transcription failure (the error edit has already been applied to the status message instead); on
// success, returns whatever processUserInputFn returns (a delivery error from routing/injection, if any).
func handleAudioTranscription(bs *types.BotState, c *incoming, bot *telegram.Client, fileID, ext, voicePrefix, forcedEngine string, existing *tg.Message) error {
	cfg, _ := config.LoadAppConfig()
	if existing == nil && c.reply == nil && c.chatID < 0 && bs.SessionState != nil {
		if target, _, e := resolveGroupTarget(bs, c.chatID, c.topicID); e == nil {
			if sid, ok := bs.SessionState.FindByTarget(target); ok {
				c.audioRoute = audioRouteKey(sid, target)
			}
		}
	}
	verb := "Transcribing"
	if existing != nil {
		verb = "Retrying"
	}
	// The status goroutine uses this label throughout transcription. Keep it separate from the
	// engine returned by the transcriber.
	displayEngine := forcedEngine
	if displayEngine == "" {
		displayEngine = cfg.VoiceEngine
	}

	ticket, _ := audioQueueEnter()
	initialText, _ := audioStatusText(ticket, verb, displayEngine)
	var status *audioStatus
	var initialOK bool
	if existing == nil {
		status = newAudioStatus(bot, c, initialText)
		initialOK = status.msgID() != 0
	} else {
		// reuseAudioStatus's own return value, not status.msgID() != 0, tells us whether the edit
		// succeeded: msgID is never 0 on this path, so msgID alone can't distinguish success from a
		// failed edit ([P.Step 2] round-1 D2 fix).
		status, initialOK = reuseAudioStatus(bot, existing, initialText)
	}
	if initialOK {
		logger.Info(fmt.Sprintf("Voice status: msg_id=%d state=%s", status.msgID(), audioStatusStateTag(initialText, verb)))
	}

	statusResult := make(chan string, 1)
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		tick, stop := statusTickerFn()
		for {
			select {
			case <-tick:
				updateAudioStatus(status, ticket, verb, displayEngine)
			case transcript, ok := <-statusResult:
				stop()
				if ok && status.update(transcript, nil) {
					logger.Info(fmt.Sprintf("Voice status: msg_id=%d state=done", status.msgID()))
				}
				return
			}
		}
	}()

	path, err := downloadAudio(bot, c, fileID, ext)
	if err != nil {
		close(statusResult)
		wg.Wait()
		audioQueueLeave(ticket)
		failAudioStatus(status, c, cfg, err)
		return nil
	}
	defer os.Remove(path)

	audioQueueWaitTurn(ticket)
	updateAudioStatus(status, ticket, verb, displayEngine)

	start := statusNowFn()
	var text, resultEngine string
	if forcedEngine == "" {
		text, resultEngine, err = transcribeFn(path)
	} else {
		text, resultEngine, err = transcribeWithEngineFn(path, forcedEngine)
	}
	duration := statusNowFn().Sub(start)
	audioQueueLeave(ticket)

	if err != nil || text == "" {
		close(statusResult)
		wg.Wait()
	}

	if err != nil {
		logger.Error("Audio transcription failed")
		failAudioStatus(status, c, cfg, err)
		return nil
	}
	if text == "" {
		logger.Error("Audio transcription failed: empty text")
		failAudioStatus(status, c, cfg, fmt.Errorf("transcription produced empty text"))
		return nil
	}
	logger.Info(fmt.Sprintf("Voice transcribed: engine=%s duration=%s", resultEngine, duration.Round(time.Millisecond)))
	statusResult <- voicePrefix + " " + text
	routeErr := processUserInputFn(bs, c, bot, text, true, voicePrefix)
	wg.Wait()
	return routeErr
}

func registerVoiceRetryCallback(bs *types.BotState, bot *telegram.Client, h handlerTable) {
	// "vretry" callback: a per-engine retry button on the voice status message in its failed state.
	// Payload is "<engine>|<replyToID>|<threadID>", captured at failure time so the original routing is
	// restored. The handler edits that same status message in place through the retry.
	h.add("vretry", func(c *incoming) error {
		// A6: clear the client spinner BEFORE the (possibly minutes-long) transcription behind the
		// handler-level FIFO queue (audio_status.go).
		c.answer("", false)
		parts := strings.SplitN(c.data, "|", 4)
		if len(parts) < 3 {
			err := helpers.ClearKeyboard(bot, c.msg, "❌ Invalid retry data.")
			return err
		}
		engine := parts[0]
		replyToID, _ := strconv.Atoi(parts[1])
		threadID, _ := strconv.Atoi(parts[2])
		// Read the original voice from the status and retain its routing
		// coordinates, even if the current binding has since changed.
		v := c.reply
		if v == nil || messageKind(v) == "photo" {
			return helpers.ClearKeyboard(bot, c.msg, "❌ Original audio unavailable, please resend.")
		}
		fileID, name, mime, err := mediaFile(v)
		if err != nil {
			return helpers.ClearKeyboard(bot, c.msg, "❌ Original audio unavailable, please resend.")
		}
		ext := audioExt(name, mime)
		if messageKind(v) == "voice" {
			ext = "ogg"
		}
		original := &incoming{bot: bot, msg: v, chatID: c.chatID, senderID: c.senderID, topicID: threadID}
		if len(parts) == 4 {
			original.audioRoute = parts[3]
		}
		if replyToID > 0 {
			original.reply, err = bot.ReadMessage(bot.Context, c.chatID, replyToID, 0)
			if err != nil {
				return helpers.ClearKeyboard(bot, c.msg, "❌ Original message unavailable.")
			}
		}
		logger.Info(fmt.Sprintf("vretry: retrying with forced engine=%s", engine))
		cfg, _ := config.LoadAppConfig()
		return handleAudioTranscription(bs, original, bot, fileID, ext, cfg.VoicePrefix, engine, c.msg)
	})
}
