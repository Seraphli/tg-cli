package handlers

import (
	"encoding/json"
	"fmt"
	"slices"
	"sort"
	"strings"
	"testing"

	"github.com/Seraphli/tg-cli/cmd/helpers"
	"github.com/Seraphli/tg-cli/cmd/stores"
	"github.com/Seraphli/tg-cli/cmd/types"
	"github.com/Seraphli/tg-cli/internal/config"
	"github.com/Seraphli/tg-cli/internal/telegram"
	"github.com/Seraphli/tg-cli/internal/tgfake"
	"github.com/gotd/td/tg"
)

var (
	forumChat = &tg.Chat{ID: -1001234567890, Title: "Test Forum"}
	plainChat = &tg.Chat{ID: -1009999000001, Title: "Plain Group"}
)

// forumBindEnv isolates HOME, scripts getChat/createForumTopic on a fake Telegram RPC, seeds one named and one
// unnamed session and registers the real handlers.
func forumBindEnv(t *testing.T) (*tgfake.Server, *telegram.Client, *types.BotState) {
	t.Helper()
	setupTestConfig(t, config.AppConfig{})
	allowChat(t, forumChat.ID)
	s := tgfake.New(t)
	s.On("getChat", func(p map[string]interface{}) tgfake.Reply {
		switch fmt.Sprint(p["chat_id"]) {
		case "-1001234567890":
			return tgfake.Channel(forumChat.ID, forumChat.Title, true)
		case "-1009999000001":
			return tgfake.Channel(plainChat.ID, plainChat.Title, false)
		}
		return tgfake.Reply{Err: "MESSAGE_ID_INVALID"}
	})
	s.On("createForumTopic", func(p map[string]interface{}) tgfake.Reply {
		return tgfake.Reply{Result: &tg.Updates{Updates: []tg.UpdateClass{&tg.UpdateNewChannelMessage{Message: &tg.MessageService{ID: 77, PeerID: telegram.MessageAt(forumChat.ID, 77).PeerID, Action: &tg.MessageActionTopicCreate{Title: "alpha"}}}}}}
	})
	bot := s.Bot(t)
	if err := bot.Storage.SetChannelAccessHash(t.Context(), bot.BotID, 1234567890, 42); err != nil {
		t.Fatal(err)
	}
	bs := &types.BotState{Bot: bot, SessionState: stores.NewSessionStateStore(t.TempDir()), CommandStats: stores.NewCommandStatsStore(t.TempDir())}
	bs.SessionState.Add("sess-alpha-0001", "main:1.0", "/work/alpha", "")
	bs.SessionState.SetName("sess-alpha-0001", "alpha")
	bs.SessionState.Add("sess-unnamed-02", "main:2.0", "/work/other", "")
	Register(bs)
	return s, bot, bs
}

// press delivers an inline-button callback on message msgID of chat; data "" sends the bare "\f<unique>" form.
func press(bs *types.BotState, chat int64, msgID, threadID int, unique, data string) {
	payload := "\f" + unique
	if data != "" {
		payload += "|" + data
	}
	m := tgfake.Text(chat, msgID, threadID, "")
	click(bs, m, payload)
}

// lastCall returns the last recorded request of method.
func lastCall(t *testing.T, s *tgfake.Server, method string) tgfake.Call {
	t.Helper()
	calls := s.Calls()
	for i := len(calls) - 1; i >= 0; i-- {
		if calls[i].Method == method {
			return calls[i]
		}
	}
	t.Fatalf("no %s request recorded; methods=%v", method, s.Methods())
	return tgfake.Call{}
}

func callText(c tgfake.Call) string {
	text, _ := c.Params["text"].(string)
	return text
}

type bindButton struct{ Text, Data string }

// bindButtons returns the (text, callback_data) pairs of the bind_select buttons in the call's reply_markup
func bindButtons(t *testing.T, c tgfake.Call) []bindButton {
	t.Helper()
	raw, _ := json.Marshal(c.Params["reply_markup"])
	var markup struct {
		InlineKeyboard [][]struct {
			Text         string `json:"text"`
			CallbackData string `json:"callback_data"`
		} `json:"inline_keyboard"`
	}
	if err := json.Unmarshal([]byte(raw), &markup); err != nil {
		t.Fatalf("decode reply_markup %q: %v", raw, err)
	}
	var out []bindButton
	for _, row := range markup.InlineKeyboard {
		for _, b := range row {
			if strings.HasPrefix(b.CallbackData, "\fbind_select|") {
				out = append(out, bindButton{Text: b.Text, Data: b.CallbackData})
			}
		}
	}
	return out
}

// bindNumber returns N of the single bind button whose text contains `contains`.
func bindNumber(t *testing.T, c tgfake.Call, contains string) string {
	t.Helper()
	var found []string
	for _, b := range bindButtons(t, c) {
		if strings.Contains(b.Text, contains) {
			found = append(found, strings.TrimPrefix(b.Data, "\fbind_select|"))
		}
	}
	if len(found) != 1 {
		t.Fatalf("want exactly one bind button containing %q, got %d in %+v", contains, len(found), bindButtons(t, c))
	}
	return found[0]
}

// methodsDuring returns the Telegram RPC methods requested while f ran.
func methodsDuring(s *tgfake.Server, f func()) []string {
	n := len(s.Methods())
	f()
	return s.Methods()[n:]
}

func loadRoutes(t *testing.T) config.Routes {
	t.Helper()
	routes, err := config.LoadRoutes()
	if err != nil {
		t.Fatalf("LoadRoutes: %v", err)
	}
	return routes
}

func wantRoute(t *testing.T, name string, want config.NameRoute) {
	t.Helper()
	if got := loadRoutes(t).NameRouteMap[name]; got != want {
		t.Errorf("route %q = %+v, want %+v", name, got, want)
	}
}

func TestForumBind_CreatesTopicAndRecords(t *testing.T) {
	checkRecorded := func(t *testing.T, s *tgfake.Server) {
		t.Helper()
		if n := s.Count("createForumTopic"); n != 1 {
			t.Fatalf("createForumTopic count = %d, want 1", n)
		}
		p := lastCall(t, s, "createForumTopic").Params
		if p["name"] != "alpha" || fmt.Sprint(p["chat_id"]) != "-1001234567890" {
			t.Errorf("createForumTopic params = %v, want name=alpha chat_id=-1001234567890", p)
		}
		wantRoute(t, "alpha", config.NameRoute{ChatID: forumChat.ID, TopicID: 77, Title: "Test Forum"})
		if got := loadRoutes(t).ForumTopics[config.ForumTopicKey(forumChat.ID, "alpha")]; got != 77 {
			t.Errorf("ForumTopics record = %d, want 77", got)
		}
	}
	t.Run("settings menu", func(t *testing.T) {
		s, _, bs := forumBindEnv(t)
		// Pressed inside topic 5: the menu lists the named session alone and the session still gets its own topic.
		press(bs, forumChat.ID, 2000, 5, "settings_bind", "")
		if btns := bindButtons(t, lastCall(t, s, "editMessageText")); len(btns) != 1 || !strings.HasPrefix(btns[0].Text, "🔗 1: alpha") {
			t.Errorf("bind buttons = %+v, want exactly one starting with %q", btns, "🔗 1: alpha")
		}
		bs.SettingsMenuMsgs.Store(stores.MessageKey(forumChat.ID, 2000), true)
		press(bs, forumChat.ID, 2000, 5, "bind_select", "1")
		checkRecorded(t, s)
		want := "  alpha (main:1.0) → Test Forum (-1001234567890), topic=#77"
		text := callText(lastCall(t, s, "editMessageText"))
		if !slices.Contains(strings.Split(text, "\n"), want) {
			t.Errorf("last edit text = %q, want a line equal to %q", text, want)
		}
	})
	t.Run("bot_bind", func(t *testing.T) {
		s, _, bs := forumBindEnv(t)
		deliverBindCommand(t, bs.Bot, tgfake.Text(forumChat.ID, 1, 0, "/bot_bind"))
		press(bs, forumChat.ID, 9001, 0, "bind_select", "1")
		checkRecorded(t, s)
		want := "✅ Bound to topic.\n🏷 alpha → -1001234567890, topic=77"
		if text := callText(lastCall(t, s, "editMessageText")); text != want {
			t.Errorf("last edit text = %q, want %q", text, want)
		}
	})
}

func TestForumBind_ReuseAfterLeaving(t *testing.T) {
	s, _, bs := forumBindEnv(t)
	bindAlpha := func(chat *tg.Chat, msgID int) {
		t.Helper()
		press(bs, chat.ID, msgID, 0, "settings_bind", "")
		press(bs, chat.ID, msgID, 0, "bind_select", bindNumber(t, lastCall(t, s, "editMessageText"), ": alpha"))
	}
	forumRoute := config.NameRoute{ChatID: forumChat.ID, TopicID: 77, Title: "Test Forum"}
	bindAlpha(forumChat, 4000)
	wantRoute(t, "alpha", forumRoute)
	if n := s.Count("createForumTopic"); n != 1 {
		t.Fatalf("createForumTopic count after first bind = %d, want 1", n)
	}
	bindAlpha(plainChat, 4100)
	wantRoute(t, "alpha", config.NameRoute{ChatID: plainChat.ID, TopicID: 0, Title: "Plain Group"})
	if got := loadRoutes(t).ForumTopics[config.ForumTopicKey(forumChat.ID, "alpha")]; got != 77 {
		t.Errorf("ForumTopics record after leaving = %d, want 77", got)
	}
	if n := s.Count("createForumTopic"); n != 1 {
		t.Errorf("createForumTopic count after leaving = %d, want 1", n)
	}
	bindAlpha(forumChat, 4200)
	wantRoute(t, "alpha", forumRoute)
	if n := s.Count("createForumTopic"); n != 1 {
		t.Errorf("createForumTopic count after returning = %d, want 1 (topic reused)", n)
	}
}

func TestForumBind_Failures(t *testing.T) {
	t.Run("createForumTopic fails", func(t *testing.T) {
		s, _, bs := forumBindEnv(t)
		s.On("createForumTopic", func(p map[string]interface{}) tgfake.Reply {
			return tgfake.Reply{Err: "CHAT_ADMIN_REQUIRED"}
		})
		press(bs, forumChat.ID, 5000, 0, "settings_bind", "")
		press(bs, forumChat.ID, 5000, 0, "bind_select", "1")
		want := "❌ Telegram topic creation failed"
		if text := callText(lastCall(t, s, "editMessageText")); text != want {
			t.Errorf("last edit text = %q, want %q", text, want)
		}
		routes := loadRoutes(t)
		if _, ok := routes.NameRouteMap["alpha"]; ok || len(routes.ForumTopics) != 0 {
			t.Errorf("failed bind stored data: routes=%v topics=%v", routes.NameRouteMap, routes.ForumTopics)
		}
	})
}

func TestBuildRoutesSections_NoGetChat(t *testing.T) {
	s, _, bs := forumBindEnv(t)
	routes := loadRoutes(t)
	routes.NameRouteMap = map[string]config.NameRoute{
		"alpha":   {ChatID: -1001234567890, TopicID: 77, Title: "Test Forum"},
		"beta":    {ChatID: -1009999000002},
		"gamma":   {ChatID: -1009999000003, Title: "Other"},
		"dev&ops": {ChatID: -1009999000004, Title: "R&D"},
	}
	if err := config.SaveRoutes(routes); err != nil {
		t.Fatalf("SaveRoutes: %v", err)
	}
	lines := strings.Split(buildRoutesSections(bs)[0], "\n")
	if lines[0] != "📋 Agent routes:" {
		t.Errorf("first line = %q, want the routes header", lines[0])
	}
	got := lines[1:]
	want := []string{
		"  alpha (main:1.0) → Test Forum (-1001234567890), topic=#77",
		"  beta → -1009999000002",
		"  gamma → Other (-1009999000003)",
		"  dev&amp;ops → R&amp;D (-1009999000004)",
	}
	sort.Strings(got)
	sort.Strings(want)
	if !slices.Equal(got, want) {
		t.Errorf("route lines =\n%q\nwant\n%q", got, want)
	}
	if n := s.Count("getChat"); n != 0 {
		t.Errorf("getChat count after buildRoutesSections = %d, want 0", n)
	}
	m := methodsDuring(s, func() { press(bs, forumChat.ID, 7000, 0, "settings", "routes") })
	if len(m) == 0 || m[0] != "answerCallbackQuery" || !slices.Contains(m[1:], "editMessageText") {
		t.Errorf("methods of the Routes button = %v, want answerCallbackQuery first, then editMessageText", m)
	}
	if n := s.Count("getChat"); n != 0 {
		t.Errorf("getChat count after the Routes button = %d, want 0", n)
	}
}

func TestNewGroupTitle(t *testing.T) {
	_, bot, _ := forumBindEnv(t)
	routes := loadRoutes(t)
	routes.NameRouteMap = map[string]config.NameRoute{
		"alpha": {ChatID: forumChat.ID, Title: "Old"},
		"beta":  {ChatID: forumChat.ID, TopicID: 9, Title: "Old"},
		"gamma": {ChatID: -1009999000003, Title: "Other"},
	}
	if err := config.SaveRoutes(routes); err != nil {
		t.Fatalf("SaveRoutes: %v", err)
	}
	tgfake.Deliver(bot, &tg.MessageService{ID: 1, PeerID: telegram.MessageAt(forumChat.ID, 1).PeerID, Action: &tg.MessageActionChatEditTitle{Title: "New"}})
	wantRoute(t, "alpha", config.NameRoute{ChatID: forumChat.ID, Title: "New"})
	wantRoute(t, "beta", config.NameRoute{ChatID: forumChat.ID, TopicID: 9, Title: "New"})
	wantRoute(t, "gamma", config.NameRoute{ChatID: -1009999000003, Title: "Other"})
}

// A cold bot must use the persisted destination even after a failed send
// and after seeing both sides of the same group migration.
func TestMTProtoColdRoutes(t *testing.T) {
	setupTestConfig(t, config.AppConfig{})
	const user, group, forum int64 = 71, -23, -1000000000041
	if err := config.SaveCredentials(config.Credentials{PairingAllow: config.PairingAllow{DefaultChatID: "71"}}); err != nil {
		t.Fatal(err)
	}
	if err := config.SaveRoutes(config.Routes{
		NameRouteMap: map[string]config.NameRoute{"dm": {ChatID: user}, "group": {ChatID: group}, "forum": {ChatID: forum, TopicID: 17}},
		ForumTopics:  map[string]int{config.ForumTopicKey(forum, "forum"): 17},
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := config.Reload(); err != nil {
		t.Fatal(err)
	}
	s := tgfake.New(t)
	bot := s.Bot(t)
	state := stores.NewSessionStateStore(t.TempDir())
	send := func(name string) (*tg.MessagesSendMessageRequest, error) {
		t.Helper()
		chatID, topic := helpers.ResolveSessionChat(state, name, &stores.SessionInfo{Name: name})
		_, err := helpers.RetrySend(bot, chatID, name, helpers.SendOpts{TopicID: topic})
		return lastCall(t, s, "sendMessage").Request.(*tg.MessagesSendMessageRequest), err
	}
	req, err := send("dm")
	if p, ok := req.Peer.(*tg.InputPeerUser); err != nil || !ok || p.UserID != user || p.AccessHash == 0 {
		t.Fatalf("private destination missing: %v", err)
	}
	req, err = send("group")
	if p, ok := req.Peer.(*tg.InputPeerChat); err != nil || !ok || p.ChatID != -group {
		t.Fatalf("group destination missing: %v", err)
	}
	if _, err := helpers.BindForumTopic(bot, "forum", forum, "forum"); err != nil || s.Count("createForumTopic") != 0 {
		t.Fatalf("old topic not reused: %v", err)
	}
	if err := bot.Storage.SetChannelAccessHash(t.Context(), bot.BotID, 41, 999); err != nil {
		t.Fatal(err)
	}
	s.On("getChat", func(map[string]any) tgfake.Reply {
		return tgfake.Reply{Result: &tg.MessagesChats{Chats: []tg.ChatClass{&tg.Channel{ID: 41, AccessHash: 72, Forum: true}}}}
	})
	attempts := 0
	s.On("sendMessage", func(map[string]any) tgfake.Reply {
		attempts++
		if attempts == 1 {
			return tgfake.Reply{Err: "CHANNEL_INVALID"}
		}
		if attempts == 3 {
			return tgfake.Reply{Err: "CHANNEL_PRIVATE"}
		}
		return tgfake.Reply{Result: &tg.UpdateShortSentMessage{ID: 100 + attempts}}
	})
	req, err = send("forum")
	if err != nil || attempts != 2 {
		t.Fatalf("stale peer: attempts=%d err=%v", attempts, err)
	}
	calls := s.Calls()
	var first *tg.MessagesSendMessageRequest
	for _, call := range calls {
		if r, ok := call.Request.(*tg.MessagesSendMessageRequest); ok && r.Message == "forum" {
			first = r
			break
		}
	}
	peer := req.Peer.(*tg.InputPeerChannel)
	if first == nil || first.RandomID != req.RandomID || first.Peer.(*tg.InputPeerChannel).AccessHash != 999 || peer.ChannelID != 41 || peer.AccessHash != 72 || req.ReplyTo.(*tg.InputReplyToMessage).ReplyToMsgID != 17 {
		t.Fatal("wrong peer, request identity or topic after refresh")
	}
	before := s.Count("getChat")
	req, err = send("forum")
	if err == nil || attempts != 3 || s.Count("getChat") != before || req.Peer.(*tg.InputPeerChannel).ChannelID != 41 {
		t.Fatal("permission rejection retried or redirected")
	}
	Register(&types.BotState{Bot: bot, SessionState: state})
	if err := bot.Dispatcher.Handle(t.Context(), &tg.Updates{Updates: []tg.UpdateClass{
		&tg.UpdateNewMessage{Message: &tg.MessageService{Out: true, PeerID: &tg.PeerChat{ChatID: 23}, Action: &tg.MessageActionChatMigrateTo{ChannelID: 41}}},
		&tg.UpdateNewChannelMessage{Message: &tg.MessageService{PeerID: &tg.PeerChannel{ChannelID: 41}, Action: &tg.MessageActionChannelMigrateFrom{ChatID: 23}}},
	}}); err != nil {
		t.Fatal(err)
	}
	if attempts != 4 {
		t.Fatal("migration notification not delivered exactly once")
	}
	if _, err := config.Reload(); err != nil {
		t.Fatal(err)
	}
	bot = s.Bot(t)
	req, err = send("group")
	if p, ok := req.Peer.(*tg.InputPeerChannel); err != nil || !ok || p.ChannelID != 41 || p.AccessHash == 0 || req.ReplyTo != nil {
		t.Fatalf("migration delivered to wrong destination: %v", err)
	}
}

func click(bs *types.BotState, m *tg.Message, data string) {
	q := tgfake.Query(m, data)
	if err := RegisterCallbackHandlers(bs).DispatchCallback(bs.Bot.Context, bs.Bot, q, m); err != nil {
		panic(err)
	}
}

func messageContext(bot *telegram.Client, m *tg.Message) *incoming {
	return &incoming{bot: bot, msg: m, chatID: telegram.ChatID(m.PeerID), topicID: topicOf(m), senderID: 1}
}

func deliverBindCommand(t *testing.T, b *telegram.Client, m *tg.Message) {
	t.Helper()
	peer := m.PeerID.(*tg.PeerChannel)
	update := &tg.Updates{Chats: []tg.ChatClass{&tg.Channel{ID: peer.ChannelID, Forum: true, Megagroup: true, Title: forumChat.Title}}, Updates: []tg.UpdateClass{&tg.UpdateNewChannelMessage{Message: m}}}
	if err := b.Dispatcher.Handle(t.Context(), update); err != nil {
		t.Fatal(err)
	}
}
