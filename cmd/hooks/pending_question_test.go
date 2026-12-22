package hooks

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/Seraphli/tg-cli/cmd/helpers"
	"github.com/Seraphli/tg-cli/cmd/stores"
	"github.com/Seraphli/tg-cli/cmd/types"
	"github.com/Seraphli/tg-cli/internal/config"
	"github.com/Seraphli/tg-cli/internal/notify"
	"github.com/Seraphli/tg-cli/internal/tgfake"
)

const questionChatID, questionTopicID = -101, 22

type questionFrame struct {
	Type    string `json:"type"`
	MsgID   int    `json:"msg_id"`
	ChatID  int64  `json:"chat_id"`
	TopicID int    `json:"topic_id"`
	MsgText string `json:"msg_text"`
	Rich    bool   `json:"rich"`
}

func newQuestionDeliveryTest(t *testing.T, maxRunes int, text, label string) (*types.BotState, *tgfake.Server, Callbacks, *stores.PendingWaitEntry, notify.QuestionData) {
	t.Helper()
	old := config.ConfigDir
	config.ConfigDir = t.TempDir()
	t.Cleanup(func() { config.ConfigDir = old })
	if err := config.SaveAppConfig(config.AppConfig{RichMaxRunes: maxRunes}); err != nil {
		t.Fatal(err)
	}
	server := tgfake.New(t)
	bs := &types.BotState{
		Bot: server.Bot(t), SessionState: stores.NewSessionStateStore(t.TempDir()),
		SessionEvents: stores.NewSessionEventStore(), MessageQueue: stores.NewSessionEventStore(),
		PendingWait: stores.NewPendingWaitStore(), PendingMsgStore: stores.NewPendingMsgStore(),
		CompactTools: stores.NewCompactToolStore(),
	}
	cb := Callbacks{ResolveChat: func(*types.BotState, string) (int64, int) {
		return questionChatID, questionTopicID
	}}
	q := notify.QuestionEntry{
		Header: "Test question", Question: text, MultiSelect: true,
		Options: []notify.QuestionOption{{Label: "First choice", Description: "First detail"}, {Label: label, Description: "Option tail <&>"}},
	}
	input, err := json.Marshal(pendingQuestionInput{Questions: []notify.QuestionEntry{q}})
	if err != nil {
		t.Fatal(err)
	}
	p := helpers.HookPayload{ToolName: "AskUserQuestion", SessionID: "ask-session", AgentID: "subagent", ToolInput: input}
	payload, err := json.Marshal(p)
	if err != nil {
		t.Fatal(err)
	}
	entry := &stores.PendingWaitEntry{UUID: "ask-request", ToolName: p.ToolName, SessionID: p.SessionID, Payload: payload}
	parseEntryFields(entry, &p)
	bs.PendingWait.Register(entry)
	return bs, server, cb, entry, notify.QuestionData{Questions: []notify.QuestionEntry{q}, ContextUsedPct: -1}
}

func captureQuestionFrame(t *testing.T, frame *questionFrame) func(any) error {
	t.Helper()
	return func(payload any) error {
		raw, err := json.Marshal(payload)
		if err != nil {
			return err
		}
		return json.Unmarshal(raw, frame)
	}
}

func questionRequestHTML(call tgfake.Call) string {
	if rm, ok := call.Params["rich_message"].(map[string]interface{}); ok {
		html, _ := rm["html"].(string)
		return html
	}
	html, _ := call.Params["text"].(string)
	return html
}

func TestCCQuestionRuntime(t *testing.T) {
	bs, server, cb, entry, _ := newQuestionDeliveryTest(t, 480, strings.Repeat("Which change? ", 170), "Second choice")
	path := filepath.Join(t.TempDir(), "turn.jsonl")
	records := `{"type":"user","sessionId":"ask-session","promptId":"q"}
{"type":"assistant","sessionId":"ask-session","effort":"medium","perTurnEffort":null,"message":{"model":"claude-opus-4-6","usage":{"speed":"fast"}}}
`
	if err := os.WriteFile(path, []byte(records), 0600); err != nil {
		t.Fatal(err)
	}
	bs.SessionState.Add(entry.SessionID, "%3", "/work", path)
	bs.SessionState.ObserveCCPrompt(entry.SessionID, "q", "plan", true)
	var p helpers.HookPayload
	if err := json.Unmarshal(entry.Payload, &p); err != nil {
		t.Fatal(err)
	}
	p.Backend, p.PromptID, p.CWD = "cc", "q", "/work"
	p.PermissionMode = []byte(`"bypassPermissions"`)
	var sent int
	server.On("sendRichMessage", func(map[string]any) tgfake.Reply { sent++; return tgfake.Sent(sent) })
	result := executeSendPendingMessage(bs, cb, entry, questionChatID, questionTopicID, p.CWD, "", &p)
	calls := server.Calls()
	if result.MainErr != nil || len(calls) < 3 {
		t.Fatalf("question descriptions and controls missing: %v", result.MainErr)
	}
	head, body, ok := strings.Cut(questionRequestHTML(calls[0]), "</details>")
	if !ok || !strings.Contains(head, "<summary>📋 claude-opus-4-6 M ⚡️</summary>") ||
		!strings.Contains(head, "🤖 Model: claude-opus-4-6 · Effort: medium · Speed: fast<br>🔒 Permission Mode: bypass<br>") || !strings.Contains(body, "Which change?") {
		t.Fatalf("unexpected question header or body: %s / %s", head, body)
	}
	for _, call := range calls[1:] {
		if strings.ContainsAny(questionRequestHTML(call), "🤖🔒") {
			t.Fatal("runtime repeated after first description")
		}
	}
	if !strings.Contains(fmt.Sprint(calls[len(calls)-1].Params["reply_markup"]), "AskUserQuestion|0:1") {
		t.Fatal("missing second choice callback")
	}
}

func TestPendingQuestionDelivery(t *testing.T) {
	const literal = "begin tgcli-archive-id end"
	for _, tc := range []struct {
		name                   string
		budget, repeat, reject int
	}{
		{name: "short", budget: 600},
		{name: "short G2", budget: 600, reject: 1},
		{name: "long", budget: 600, repeat: 10},
		{name: "G2 from full card", budget: 30000, repeat: 10, reject: 1},
		{name: "G2 during descriptions", budget: 30000, repeat: 70, reject: 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			description := "Which combination?"
			label := "Second choice"
			if tc.repeat > 0 {
				description = strings.Repeat(strings.Repeat("逐行说明<&>", 57)+"\n\n", tc.repeat) + "Description tail " + literal
				label = strings.Repeat("长选项<&>", 45) + "Label tail"
			}
			bs, server, cb, entry, data := newQuestionDeliveryTest(t, tc.budget, description, label)
			var richCalls, sends int
			var successful []int
			server.On("sendRichMessage", func(map[string]interface{}) tgfake.Reply {
				sends++
				richCalls++
				if richCalls == tc.reject {
					return tgfake.Reply{Err: "RICH_MESSAGE_INVALID"}
				}
				successful = append(successful, sends-1)
				return tgfake.Sent(int(sends))
			})
			server.On("sendMessage", func(map[string]interface{}) tgfake.Reply {
				sends++
				successful = append(successful, sends-1)
				return tgfake.Sent(int(sends))
			})
			var frame questionFrame
			send, err := preparePendingMessage(bs, cb, entry, captureQuestionFrame(t, &frame))
			if err != nil {
				t.Fatal(err)
			}
			if err := send(); err != nil {
				t.Fatal(err)
			}
			calls := server.Calls()
			last := calls[len(calls)-1]
			if frame.Type != "update" || frame.MsgID != sends || frame.ChatID != questionChatID || frame.TopicID != questionTopicID ||
				frame.Rich != (tc.reject == 0) || last.Params["reply_markup"] == nil {
				t.Fatalf("update did not describe the actionable card: msg=%d chat=%d topic=%d rich=%v methods=%v", frame.MsgID, frame.ChatID, frame.TopicID, frame.Rich, server.Methods())
			}
			snap, _ := bs.PendingWait.GetSnapshot(entry.UUID)
			msgID, chatID, body, topicID, ok := bs.PendingMsgStore.Get(entry.UUID)
			if !ok || msgID != frame.MsgID || chatID != frame.ChatID || body != frame.MsgText || topicID != frame.TopicID ||
				snap.MsgID != msgID || snap.Rich != frame.Rich || snap.MsgText != body || snap.Questions[0].OptionLabels[1] != label {
				t.Fatal("pending stores did not preserve the action card or full option label")
			}
			var complete strings.Builder
			literalDelivered := false
			for page, index := range successful {
				call := calls[index]
				pageText := questionRequestHTML(call)
				if fmt.Sprint(call.Params["message_thread_id"]) != "22" {
					t.Fatalf("message left the original topic: %v", call.Params["message_thread_id"])
				}
				limit := tc.budget
				if call.Method == "sendMessage" {
					limit = 4096
				}
				if utf8.RuneCountInString(pageText) > limit || len(pageText) > 32000 || strings.Count(pageText, "<br>") > 500 {
					t.Fatalf("message %d exceeded the transport budget", index+1)
				}
				if call.Method == "sendMessage" && (call.Params["rich_message"] != nil || strings.Contains(pageText, "<br>")) {
					t.Fatalf("message %d did not use plain HTML", index+1)
				}
				if index == len(calls)-1 {
					continue
				}
				if call.Params["reply_markup"] != nil {
					t.Fatalf("description message %d was actionable", index+1)
				}
				literalDelivered = literalDelivered || strings.Contains(pageText, literal)
				if call.Method == "sendRichMessage" {
					pageText = tgfake.Plain(strings.ReplaceAll(pageText, "<br>", "\n"))
				}
				footer := fmt.Sprintf("\n\n📄 %d", page+1)
				if !strings.HasSuffix(pageText, footer) {
					t.Fatalf("description page %d lost its sequence", page+1)
				}
				complete.WriteString(strings.TrimSuffix(pageText, footer))
				if _, found := bs.PendingWait.FindByMessageSnapshot(index+1, questionChatID, questionTopicID); found {
					t.Fatal("a description message was bound as an action card")
				}
			}
			if tc.repeat == 0 {
				if len(successful) != 1 || frame.MsgText != notify.BuildQuestionText(data) {
					t.Fatal("short request did not keep its original single-card presentation")
				}
				return
			}
			if len(successful) < 3 || complete.String() != tgfake.Plain(notify.BuildQuestionDescriptionText(data)) {
				t.Fatal("the complete numbered description was not delivered in order")
			}
			if !literalDelivered {
				t.Fatalf("no delivered description page preserved %q", literal)
			}
			buttons := fmt.Sprint(last.Params["reply_markup"])
			if !strings.Contains(frame.MsgText, notify.QuestionChoicesTitle) || strings.Contains(frame.MsgText, "Description tail") ||
				!strings.Contains(buttons, "Q1.2") || !strings.Contains(buttons, "AskUserQuestion|0:1") || strings.Contains(buttons, "Label tail") {
				t.Fatal("bounded action card did not preserve the option number and callback")
			}
		})
	}
}

func TestPendingQuestionFailedDeliveryPublishesNoActionCard(t *testing.T) {
	for _, failAction := range []bool{false, true} {
		t.Run(fmt.Sprintf("action=%v", failAction), func(t *testing.T) {
			bs, server, cb, entry, _ := newQuestionDeliveryTest(t, 600, strings.Repeat("说明\n", 350), "Choice")
			sends := 0
			server.On("sendRichMessage", func(params map[string]interface{}) tgfake.Reply {
				sends++
				if !failAction && sends == 2 || failAction && params["reply_markup"] != nil {
					return tgfake.Reply{Err: "RICH_MESSAGE_INVALID"}
				}
				return tgfake.Sent(int(sends))
			})
			server.On("sendMessage", func(map[string]interface{}) tgfake.Reply {
				return tgfake.Reply{Err: "RICH_MESSAGE_INVALID"}
			})
			var frame questionFrame
			send, err := preparePendingMessage(bs, cb, entry, captureQuestionFrame(t, &frame))
			if err != nil {
				t.Fatal(err)
			}
			if err := send(); err == nil {
				t.Fatal("failed question delivery reported success")
			}
			snap, _ := bs.PendingWait.GetSnapshot(entry.UUID)
			if _, _, _, _, found := bs.PendingMsgStore.Get(entry.UUID); found || frame.MsgID != 0 || snap.MsgID != 0 || snap.Rich {
				t.Fatal("failed question delivery published action coordinates")
			}
			if !failAction {
				for _, call := range server.Calls() {
					if call.Params["reply_markup"] != nil {
						t.Fatal("question delivery attempted an action card after a description failure")
					}
				}
			}
		})
	}
}

func TestPendingQuestionReconnectRestoresActionCard(t *testing.T) {
	t.Run("rich", func(t *testing.T) { testPendingQuestionReconnect(t, true) })
	t.Run("legacy", func(t *testing.T) { testPendingQuestionReconnect(t, false) })
}

func testPendingQuestionReconnect(t *testing.T, rich bool) {
	t.Helper()
	bs, server, cb, entry, _ := newQuestionDeliveryTest(t, 600, strings.Repeat("长说明\n", 300), "Retain this option")
	sends := 0
	sendReply := func(map[string]interface{}) tgfake.Reply {
		sends++
		return tgfake.Sent(int(sends))
	}
	if rich {
		server.On("sendRichMessage", sendReply)
	} else {
		server.On("sendRichMessage", func(map[string]interface{}) tgfake.Reply {
			return tgfake.Reply{Err: "RICH_MESSAGE_INVALID"}
		})
		server.On("sendMessage", sendReply)
	}
	var frame questionFrame
	send, err := preparePendingMessage(bs, cb, entry, captureQuestionFrame(t, &frame))
	if err != nil {
		t.Fatal(err)
	}
	if err := send(); err != nil {
		t.Fatal(err)
	}
	if frame.MsgID < 2 || frame.Rich != rich {
		t.Fatalf("unexpected action card after the descriptions: id=%d rich=%v", frame.MsgID, frame.Rich)
	}
	bs.PendingWait = stores.NewPendingWaitStore()
	bs.PendingMsgStore = stores.NewPendingMsgStore()
	if err := os.WriteFile(config.UpgradeFlagPath(), []byte(strconv.FormatInt(time.Now().Unix(), 10)), 0600); err != nil {
		t.Fatal(err)
	}
	params := url.Values{
		"uuid": {entry.UUID}, "msg_id": {strconv.Itoa(frame.MsgID)}, "chat_id": {strconv.FormatInt(frame.ChatID, 10)},
		"topic_id": {strconv.Itoa(frame.TopicID)}, "msg_text": {frame.MsgText},
	}
	if rich {
		params.Set("rich", "1")
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	req := httptest.NewRequest(http.MethodPost, "/pending/connect?"+params.Encode(), strings.NewReader(string(entry.Payload))).WithContext(ctx)
	response := httptest.NewRecorder()
	pendingConnectHandler(bs, cb)(response, req)
	snap, _ := bs.PendingWait.GetSnapshot(entry.UUID)
	var ack questionFrame
	if err := json.Unmarshal(response.Body.Bytes(), &ack); err != nil {
		t.Fatal(err)
	}
	if ack.Type != "registered" || ack.MsgID != frame.MsgID || ack.ChatID != frame.ChatID || ack.TopicID != frame.TopicID || ack.Rich != rich ||
		snap.MsgText != frame.MsgText || snap.MsgID != frame.MsgID || snap.Rich != rich || sends != frame.MsgID {
		t.Fatal("reconnect did not restore the original action card and format without another send")
	}
}
