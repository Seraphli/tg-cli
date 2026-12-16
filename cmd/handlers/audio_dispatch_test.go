package handlers

import (
	"errors"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Seraphli/tg-cli/cmd/stores"
	"github.com/Seraphli/tg-cli/cmd/types"
	"github.com/Seraphli/tg-cli/internal/config"
	"github.com/Seraphli/tg-cli/internal/injector"
	"github.com/Seraphli/tg-cli/internal/telegram"
	"github.com/Seraphli/tg-cli/internal/tgfake"
	"github.com/gotd/td/bin"
	"github.com/gotd/td/tg"
)

// allowChat authorizes chatID (as a pairing.IsAllowed ID string) so the OnVoice/OnAudio/OnDocument
// handlers' pairing gate does not short-circuit before reaching the audio-routing logic under test.
func allowChat(t *testing.T, chatID int64) {
	t.Helper()
	creds := config.Credentials{
		PairingAllow: config.PairingAllow{IDs: []string{strconv.FormatInt(chatID, 10)}},
		Port:         12500,
	}
	if err := config.SaveCredentials(creds); err != nil {
		t.Fatalf("SaveCredentials: %v", err)
	}
}

// newRoutedBotState isolates config, wires an Offline capturing bot, and registers the real message
// handlers on it (RegisterMessageHandlers reads voicePrefix at registration time, so config must be set
// up first).
func newRoutedBotState(t *testing.T) (*telegram.Client, *types.BotState) {
	t.Helper()
	setupTestConfig(t, config.AppConfig{VoicePrefix: "🗣️"})
	bot, tc := newTrackingBot(t)
	tc.server.On("getMessages", func(map[string]any) tgfake.Reply { return tgfake.Messages(tgfake.Text(101, 999, 0, "reply")) })
	// MergeBuffers is touched by processUserInput's very first line (the non-audio Document inject path
	// dispatches into it) even when no merge is active.
	bs := &types.BotState{Bot: bot, MergeBuffers: stores.NewMergeBufferStore(t.TempDir())}
	RegisterMessageHandlers(bs, handlerTable{})
	return bot, bs
}

// TestAudioRouting_DispatchMatrix covers T6 Group D#10: dispatches real Updates through the registered
// OnVoice/OnAudio/OnDocument handlers (the dispatcher) and asserts whether downloadAudio (the A3 seam)
// was reached, for each routing scenario the plan enumerates.
func TestAudioRouting_DispatchMatrix(t *testing.T) {
	origDL := downloadAudio
	t.Cleanup(func() { downloadAudio = origDL })

	type call struct{ fileID, ext string }
	mockDownload := func(t *testing.T) *[]call {
		var got []call
		downloadAudio = func(b *telegram.Client, _ *incoming, fileID, ext string) (string, error) {
			got = append(got, call{fileID, ext})
			return "", errors.New("stop before real transcription")
		}
		return &got
	}

	t.Run("group voice -> downloadAudio called", func(t *testing.T) {
		bot, _ := newRoutedBotState(t)
		got := mockDownload(t)
		chat := int64(-100)
		allowChat(t, chat)
		msg := audioFixture(chat, 10, "Voice", "", "")
		tgfake.Deliver(bot, msg)
		ref, _, _, _ := mediaFile(msg)
		if want := []call{{ref, "ogg"}}; len(*got) != 1 || (*got)[0] != want[0] {
			t.Errorf("downloadAudio calls = %+v, want %+v", *got, want)
		}
	})

	t.Run("private reply voice -> downloadAudio called", func(t *testing.T) {
		bot, _ := newRoutedBotState(t)
		got := mockDownload(t)
		chat := int64(101)
		allowChat(t, chat)
		msg := audioFixture(chat, 11, "Voice", "", "")
		msg.ReplyTo = &tg.MessageReplyHeader{ReplyToMsgID: 999}
		tgfake.Deliver(bot, msg)
		ref, _, _, _ := mediaFile(msg)
		if want := []call{{ref, "ogg"}}; len(*got) != 1 || (*got)[0] != want[0] {
			t.Errorf("downloadAudio calls = %+v, want %+v", *got, want)
		}
	})

	t.Run("group audio (msg.Audio) -> downloadAudio called", func(t *testing.T) {
		bot, _ := newRoutedBotState(t)
		got := mockDownload(t)
		chat := int64(-102)
		allowChat(t, chat)
		msg := audioFixture(chat, 12, "Audio", "clip.mp3", "")
		tgfake.Deliver(bot, msg)
		ref, _, _, _ := mediaFile(msg)
		if want := []call{{ref, "mp3"}}; len(*got) != 1 || (*got)[0] != want[0] {
			t.Errorf("downloadAudio calls = %+v, want %+v", *got, want)
		}
	})

	t.Run("group audio-Document by MIME -> downloadAudio called", func(t *testing.T) {
		bot, _ := newRoutedBotState(t)
		got := mockDownload(t)
		chat := int64(-103)
		allowChat(t, chat)
		msg := audioFixture(chat, 13, "Document", "", "audio/mp3")
		tgfake.Deliver(bot, msg)
		ref, _, _, _ := mediaFile(msg)
		if want := []call{{ref, "mp3"}}; len(*got) != 1 || (*got)[0] != want[0] {
			t.Errorf("downloadAudio calls = %+v, want %+v", *got, want)
		}
	})

	t.Run("group audio-Document by extension -> downloadAudio called", func(t *testing.T) {
		bot, _ := newRoutedBotState(t)
		got := mockDownload(t)
		chat := int64(-104)
		allowChat(t, chat)
		msg := audioFixture(chat, 14, "Document", "clip.wav", "")
		tgfake.Deliver(bot, msg)
		ref, _, _, _ := mediaFile(msg)
		if want := []call{{ref, "wav"}}; len(*got) != 1 || (*got)[0] != want[0] {
			t.Errorf("downloadAudio calls = %+v, want %+v", *got, want)
		}
	})

	t.Run("private non-audio Document -> downloadAudio NOT called (inject path)", func(t *testing.T) {
		origBackoff := downloadBackoff
		t.Cleanup(func() { downloadBackoff = origBackoff })
		downloadBackoff = nil // the fake's getFile answer cannot be decoded, which counts as a network error: no retry waits here
		bot, _ := newRoutedBotState(t)
		got := mockDownload(t)
		chat := int64(105)
		allowChat(t, chat)
		msg := audioFixture(chat, 15, "Document", "report.pdf", "application/pdf")
		tgfake.Deliver(bot, msg)
		if len(*got) != 0 {
			t.Errorf("downloadAudio calls = %+v, want none (non-audio document must NOT transcribe)", *got)
		}
	})

	t.Run("private audio -> downloadAudio NOT called (dropped)", func(t *testing.T) {
		bot, _ := newRoutedBotState(t)
		got := mockDownload(t)
		chat := int64(106)
		allowChat(t, chat)
		msg := audioFixture(chat, 16, "Audio", "", "")
		tgfake.Deliver(bot, msg)
		if len(*got) != 0 {
			t.Errorf("downloadAudio calls = %+v, want none (private msg.Audio must be dropped)", *got)
		}
	})
}

func TestVretryCallback_RedeliversAndRoutesByCapturedTarget(t *testing.T) {
	origDL, origTWE, origPUI := downloadAudio, transcribeWithEngineFn, processUserInputFn
	t.Cleanup(func() { downloadAudio, transcribeWithEngineFn, processUserInputFn = origDL, origTWE, origPUI })

	for _, chat := range []int64{500, -101, forumChat.ID} {
		assertAudioQueueEmpty(t)
		pinStatusClock(t)
		cfg := config.AppConfig{VoicePrefix: "🗣️", VoiceAPIBaseURL: "offline"}
		var bs *types.BotState
		var original, rebound string
		if chat == forumChat.ID {
			env := newTopicRootEnv(t)
			if err := config.SaveAppConfig(cfg); err != nil {
				t.Fatal(err)
			}
			bs, original = env.bs, env.pane
			var err error
			rebound, err = injector.CreateWindow("troot-session", t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			recordTopicInput(t, original)
			recordTopicInput(t, rebound)
			bs.SessionState.Add("new", rebound, t.TempDir(), "")
		} else {
			setupTestConfig(t, cfg)
			bs = &types.BotState{Bot: tgfake.New(t).Bot(t)}
		}
		b := bs.Bot
		h := RegisterCallbackHandlers(bs)
		v := telegram.MessageAt(chat, 1001)
		v.Media = &tg.MessageMediaDocument{Document: &tg.Document{ID: 22, DCID: 2, Attributes: []tg.DocumentAttributeClass{&tg.DocumentAttributeAudio{Voice: true}}}}
		topic := 0
		if chat < 0 {
			topic = 77
		}
		v.ReplyTo = &tg.MessageReplyHeader{ReplyToMsgID: 2002, ReplyToTopID: topic, ForumTopic: topic != 0}
		reply := telegram.MessageAt(chat, 2002)
		if original != "" {
			topic = 12
			v.ReplyTo = &tg.MessageReplyHeader{ForumTopic: true, ReplyToMsgID: topic}
			reply = nil
		}
		status := telegram.MessageAt(chat, 4004)
		status.ReplyTo = &tg.MessageReplyHeader{ReplyToMsgID: v.ID, ReplyToTopID: topic, ForumTopic: topic != 0}
		var edits, answers int
		next := b.Client.Invoker()
		b.Client = tg.NewClient(handlerRPC(func(in bin.Encoder, out bin.Decoder) error {
			switch q := in.(type) {
			case *tg.MessagesGetMessagesRequest:
				id := q.ID[0].(*tg.InputMessageID).ID
				out.(*tg.MessagesMessagesBox).Messages = &tg.MessagesMessages{Messages: []tg.MessageClass{map[int]*tg.Message{v.ID: v, 2002: reply, status.ID: status}[id]}}
			case *tg.ChannelsGetMessagesRequest:
				id := q.ID[0].(*tg.InputMessageID).ID
				out.(*tg.MessagesMessagesBox).Messages = &tg.MessagesChannelMessages{Messages: []tg.MessageClass{map[int]*tg.Message{v.ID: v, status.ID: status}[id]}}
			case *tg.MessagesSetBotCallbackAnswerRequest:
				answers++
				out.(*tg.BoolBox).Bool = &tg.BoolTrue{}
			case *tg.MessagesSendMessageRequest:
				out.(*tg.UpdatesBox).Updates = &tg.UpdateShortSentMessage{ID: status.ID}
			case *tg.MessagesEditMessageRequest:
				if q.ID != status.ID {
					return telegram.ErrRejected
				}
				edits++
				status.Message = q.Message
				status.ReplyMarkup = q.ReplyMarkup
				out.(*tg.UpdatesBox).Updates = &tg.Updates{}
			default:
				return next.Invoke(t.Context(), in, out)
			}
			return nil
		}))
		ref, _, _, err := mediaFile(v)
		if err != nil {
			t.Fatal(err)
		}
		downloadAudio = func(_ *telegram.Client, _ *incoming, id, ext string) (string, error) {
			if id != ref || ext != "ogg" {
				t.Error("wrong voice document")
			}
			if edits == 0 {
				return "", errors.New("download interrupted")
			}
			return writeTempFile(t, "audio"), nil
		}
		transcribeWithEngineFn = func(path, engine string) (string, string, error) {
			if answers != 1 || edits != 2 || status.ReplyMarkup != nil || !strings.Contains(status.Message, "Retrying") || engine != "api" {
				t.Error("retry started before clearing the source status")
			}
			return "transcribed", engine, nil
		}
		var routed int
		processUserInputFn = func(_ *types.BotState, c *incoming, _ *telegram.Client, text string, voice bool, prefix string, paths ...string) error {
			if c.reply != reply || c.topicID != topic || c.msg.ID != v.ID || text != "transcribed" {
				t.Error("lost original routing")
			}
			routed++
			if original != "" {
				// Confirm the submit in whichever real pane received the voice text.
				done := make(chan struct{})
				defer close(done)
				go func() {
					ticker := time.NewTicker(50 * time.Millisecond)
					defer ticker.Stop()
					for {
						select {
						case <-done:
							return
						case <-ticker.C:
						}
						for _, pane := range []string{original, rebound} {
							output, err := injector.CapturePane(injector.TmuxTarget{PaneID: pane})
							if err == nil && strings.Contains(output, text) {
								bs.InjectConfirm.NotifyUserPromptSubmit(pane, prefix+" "+text)
								return
							}
						}
					}
				}()
				return origPUI(bs, c, b, text, voice, prefix, paths...)
			}
			return nil
		}
		if err := handleAudioTranscription(bs, &incoming{bot: b, msg: v, reply: reply, chatID: chat, topicID: topic}, b, ref, "ogg", "🗣️", "", nil); err != nil {
			t.Fatal(err)
		}
		if err := config.SaveRoutes(config.Routes{NameRouteMap: map[string]config.NameRoute{"new": {ChatID: chat, TopicID: topic}}}); err != nil {
			t.Fatal(err)
		}
		if original != "" {
			if active, _, err := resolveGroupTarget(bs, chat, topic); err != nil || active != rebound {
				t.Fatalf("new forum binding inactive: %s %v", active, err)
			}
		}
		data := status.ReplyMarkup.(*tg.ReplyInlineMarkup).Rows[0].Buttons[0].Type.(*tg.InlineButtonTypeCallback).Data
		q := &tg.UpdateBotCallbackQuery{Peer: v.PeerID, MsgID: status.ID, Data: data, QueryID: 9, UserID: 1}
		if err := h.DispatchCallback(t.Context(), b, q, status); err != nil {
			t.Fatal(err)
		}
		if err := h.DispatchCallback(t.Context(), b, q, status); err != nil {
			t.Fatal(err)
		}
		if original != "" {
			for _, pane := range []string{rebound, original} {
				output, err := injector.CapturePane(injector.TmuxTarget{PaneID: pane})
				if err != nil {
					t.Fatal(err)
				}
				if pane == rebound && strings.Contains(output, "transcribed") {
					t.Fatal("voice retry reached rebound pane")
				}
				if pane == original && strings.Count(output, "🗣️ transcribed") != 1 {
					t.Fatalf("original voice target did not receive one transcript: %q", output)
				}
			}
		}
		if routed != 1 || edits != 3 || status.ReplyMarkup != nil || status.Message != "🗣️ transcribed" {
			t.Fatal("retry replayed or lost the final status")
		}
	}
}

func TestVretryCallback_A9Chain_RetryAlsoFails_PreservesRecovery(t *testing.T) {
	assertAudioQueueEmpty(t)
	pinStatusClock(t)
	origDL, origTWE := downloadAudio, transcribeWithEngineFn
	t.Cleanup(func() { downloadAudio, transcribeWithEngineFn = origDL, origTWE })

	setupTestConfig(t, config.AppConfig{VoicePrefix: "🗣️", WhisperPath: "/bin/whisper", ModelPath: "/models/w"})
	bot, tc := newTrackingBot(t)
	bs := &types.BotState{Bot: bot}
	RegisterCallbackHandlers(bs)

	V := audioFixture(500, 1001, "Voice", "clip.mp3", "audio/mp3")
	failureMsg := tgfake.Text(500, 4004, 0, "")
	failureMsg.ReplyTo = &tg.MessageReplyHeader{ReplyToMsgID: 1001}
	tc.server.On("getMessages", func(p map[string]any) tgfake.Reply {
		if p["message_id"] == 4004 {
			return tgfake.Messages(tgfake.Text(500, 4004, 0, "⏳ Retrying with SenseVoice… 0s"))
		}
		if p["message_id"] == 1001 {
			return tgfake.Messages(V)
		}
		return tgfake.Messages(tgfake.Text(500, 2002, 0, "original"))
	})

	downloadAudio = func(b *telegram.Client, _ *incoming, fileID, ext string) (string, error) {
		return writeTempFile(t, "audio-bytes"), nil
	}
	transcribeWithEngineFn = func(path, engine string) (string, string, error) {
		return "", engine, errors.New("boom retry-transcribe")
	}

	replyToID := 2002
	data := "\fvretry|sensevoice|" + strconv.Itoa(replyToID) + "|0"
	click(bs, failureMsg, data)

	calls := tc.snapshot()
	if len(calls) != 3 {
		t.Fatalf("calls = %d, want exactly 3 (answerCallbackQuery + retry-status edit + new failure edit), got %+v", len(calls), calls)
	}
	if calls[0].method != "answerCallbackQuery" {
		t.Fatalf("1st call method = %q, want answerCallbackQuery", calls[0].method)
	}
	// S9 (TC9b "again no other message was sent"): both edits after the spinner-clear target
	// failureMsg — previously only the LAST call was checked.
	if calls[1].method != "editMessageText" || calls[2].method != "editMessageText" {
		t.Fatalf("2nd/3rd call methods = %q, %q, want editMessageText, editMessageText", calls[1].method, calls[2].method)
	}
	if calls[1].msgID != "4004" || calls[2].msgID != "4004" {
		t.Errorf("both edits must target failureMsg (message_id=4004): retry msg_id=%q, final msg_id=%q", calls[1].msgID, calls[2].msgID)
	}
	final := decodeCallParams(t, calls[2].body)
	if final["text"] != "❌ boom retry-transcribe" {
		t.Errorf("new failure edit text = %q, want exactly %q", final["text"], "❌ boom retry-transcribe")
	}
	if !strings.Contains(final["reply_markup"], "vretry|whisper|"+strconv.Itoa(replyToID)+"|0") {
		t.Errorf("expected the NEW failure's retry button to still carry the captured N.ID=%d (SAME target recovery), got %q", replyToID, final["reply_markup"])
	}
}

func TestVretryCallback_APIForcedPath(t *testing.T) {
	assertAudioQueueEmpty(t)
	pinStatusClock(t)
	origDL, origTWE, origPUI := downloadAudio, transcribeWithEngineFn, processUserInputFn
	t.Cleanup(func() { downloadAudio, transcribeWithEngineFn, processUserInputFn = origDL, origTWE, origPUI })

	setupTestConfig(t, config.AppConfig{VoicePrefix: "🗣️"})
	bot, tc := newTrackingBot(t)
	bs := &types.BotState{Bot: bot}
	RegisterCallbackHandlers(bs)

	V := audioFixture(500, 1001, "Audio", "clip.mp3", "audio/mp3")
	failureMsg := tgfake.Text(500, 4004, 0, "")
	failureMsg.ReplyTo = &tg.MessageReplyHeader{ReplyToMsgID: 1001}
	tc.server.On("getMessages", func(p map[string]any) tgfake.Reply {
		if p["message_id"] == 4004 {
			return tgfake.Messages(tgfake.Text(500, 4004, 0, "⏳ Retrying with API… 0s"))
		}
		if p["message_id"] == 1001 {
			return tgfake.Messages(V)
		}
		return tgfake.Messages(tgfake.Text(500, 2002, 0, "original"))
	})

	downloadAudio = func(b *telegram.Client, _ *incoming, fileID, ext string) (string, error) {
		return writeTempFile(t, "audio-bytes"), nil
	}
	var gotEngine string
	transcribeWithEngineFn = func(path, engine string) (string, string, error) {
		gotEngine = engine
		return "api transcript", engine, nil
	}
	processUserInputFn = func(bs *types.BotState, ctx *incoming, bot *telegram.Client, text string, isVoice bool, voicePrefix string, imagePath ...string) error {
		return nil
	}

	data := "\fvretry|api|2002|0"
	click(bs, failureMsg, data)

	if gotEngine != "api" {
		t.Errorf("forced engine reaching transcribeWithEngineFn = %q, want api", gotEngine)
	}
	calls := tc.snapshot()
	if len(calls) != 3 {
		t.Fatalf("calls = %d, want exactly 3 (answerCallbackQuery + retry-status edit + final transcript edit), got %+v", len(calls), calls)
	}
	if calls[0].method != "answerCallbackQuery" {
		t.Fatalf("1st call method = %q, want answerCallbackQuery", calls[0].method)
	}
	if calls[1].method != "editMessageText" || calls[2].method != "editMessageText" {
		t.Fatalf("2nd/3rd call methods = %q, %q, want editMessageText, editMessageText (failureMsg is REUSED, never a new send)", calls[1].method, calls[2].method)
	}
	if calls[1].msgID != "4004" || calls[2].msgID != "4004" {
		t.Errorf("both edits must target failureMsg (message_id=4004) only — no other message: retry msg_id=%q, final msg_id=%q", calls[1].msgID, calls[2].msgID)
	}
	retryParams := decodeCallParams(t, calls[1].body)
	if retryParams["text"] != "⏳ Retrying with API… 0s" {
		t.Errorf("1st edit (retry status) text = %q, want exactly the Retrying-with-API-at-0s text", retryParams["text"])
	}
	if retryParams["reply_markup"] != "" {
		t.Errorf("1st edit (retry status) reply_markup = %q, want exactly %q (buttons cleared in the same edit)", retryParams["reply_markup"], "")
	}
	finalParams := decodeCallParams(t, calls[2].body)
	if finalParams["text"] != "🗣️ api transcript" {
		t.Errorf("2nd edit (final) text = %q, want exactly %q", finalParams["text"], "🗣️ api transcript")
	}
	if finalParams["reply_markup"] != "" {
		t.Errorf("2nd edit (final) reply_markup = %q, want exactly %q (no buttons)", finalParams["reply_markup"], "")
	}
}

func audioFixture(chat int64, id int, kind, name, mime string) *tg.Message {
	m := tgfake.Text(chat, id, 0, "")
	doc := &tg.Document{ID: int64(id), DCID: 2, MimeType: mime}
	if name != "" {
		doc.Attributes = append(doc.Attributes, &tg.DocumentAttributeFilename{FileName: name})
	}
	if kind != "Document" {
		doc.Attributes = append(doc.Attributes, &tg.DocumentAttributeAudio{Voice: kind == "Voice"})
	}
	m.Media = &tg.MessageMediaDocument{Document: doc}
	return m
}
