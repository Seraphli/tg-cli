package cmd

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Seraphli/tg-cli/cmd/helpers"
	"github.com/Seraphli/tg-cli/cmd/stores"
	"github.com/Seraphli/tg-cli/internal/config"
	"github.com/Seraphli/tg-cli/internal/notify"
	"github.com/Seraphli/tg-cli/internal/telegram"
	"github.com/gotd/td/bin"
	gotd "github.com/gotd/td/telegram"
	"github.com/gotd/td/telegram/auth"
	"github.com/gotd/td/telegram/dcs"
	"github.com/gotd/td/tg"
	"github.com/gotd/td/tgerr"
)

type startupRPC struct {
	user       *tg.User
	authorized bool
	loginErr   error
}

func (r *startupRPC) Invoke(_ context.Context, req bin.Encoder, result bin.Decoder) error {
	switch req.(type) {
	case *tg.UsersGetUsersRequest:
		if !r.authorized {
			return tgerr.New(401, "AUTH_KEY_UNREGISTERED")
		}
		result.(*tg.UserClassVector).Elems = []tg.UserClass{r.user}
	case *tg.AuthImportBotAuthorizationRequest:
		if r.loginErr != nil {
			return r.loginErr
		}
		r.authorized = true
		result.(*tg.AuthAuthorizationBox).Authorization = &tg.AuthAuthorization{User: r.user}
	default:
		return fmt.Errorf("unexpected startup RPC %T", req)
	}
	return nil
}

func TestMTProtoStartupIdentity(t *testing.T) {
	if dir := os.Getenv("TG_CLI_TEST_STARTUP_DIR"); dir != "" {
		config.ConfigDir = dir
		debugFlag = true
		runBot(BotCmd, nil)
		t.Fatal("incomplete credentials reached startup")
	}
	root := t.TempDir()
	ctx := t.Context()
	hash := strings.Repeat("ab", 16)
	first := config.Credentials{BotToken: "41:old-test"}
	second := config.Credentials{BotToken: "42:new-test", APIID: new(88), APIHash: &hash}
	logPath := filepath.Join(root, "bot.log")
	for _, incomplete := range []config.Credentials{
		{BotToken: second.BotToken, APIID: second.APIID},
		{BotToken: second.BotToken, APIHash: second.APIHash},
	} {
		if err := config.WriteJSONFile(filepath.Join(root, "credentials.json"), incomplete, 0600); err != nil {
			t.Fatal(err)
		}
		child := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestMTProtoStartupIdentity$")
		child.Env = append(os.Environ(), "TG_CLI_TEST_STARTUP_DIR="+root)
		output, err := child.CombinedOutput()
		log, readErr := os.ReadFile(logPath)
		if readErr != nil && !os.IsNotExist(readErr) {
			t.Fatal(readErr)
		}
		combined := string(output) + string(log)
		if err == nil || !strings.Contains(string(output), "api_id and api_hash") || strings.Contains(combined, hash) || strings.Contains(combined, second.BotToken) {
			t.Fatal("incomplete credentials were not rejected safely")
		}
	}
	for _, token := range []string{"042:x", "+42:x", "-42:x", "0:x", "42:", "42", "9223372036854775808:x"} {
		if _, err := telegram.PrepareSession(root, token); err == nil {
			t.Fatal("invalid bot identity accepted")
		}
	}
	sessionFor := func(c config.Credentials) *telegram.Session {
		t.Helper()
		s, err := telegram.PrepareSession(root, c.BotToken)
		if err != nil {
			t.Fatal(err)
		}
		return s
	}
	checkMode := func(path string, mode os.FileMode) {
		t.Helper()
		if info, err := os.Lstat(path); err != nil || info.Mode().Perm() != mode {
			t.Fatalf("unsafe permissions for %s", path)
		}
	}
	rpc := &startupRPC{user: &tg.User{ID: 41, Bot: true}}
	started := 0
	authorize := func(c config.Credentials, s *telegram.Session) error {
		t.Helper()
		id, h, err := c.TelegramApp()
		if err != nil {
			t.Fatal(err)
		}
		ac := auth.NewClient(tg.NewClient(rpc), nil, id, h)
		return telegram.RunAuthorized(ctx, ac, c.BotToken, s.BotID, func(*tg.User) error {
			started++
			return s.Activate(ctx)
		})
	}
	old := sessionFor(first)
	if err := old.StoreSession(ctx, []byte("original")); err != nil {
		t.Fatal(err)
	}
	if err := authorize(first, old); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(old.Dir, "session.json")
	checkMode(path, 0600)
	if err := os.Chmod(path, 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(old.Dir, 0755); err != nil {
		t.Fatal(err)
	}
	old = sessionFor(first)
	checkMode(old.Dir, 0700)
	checkMode(path, 0600)
	oldClient := telegram.NewClient(ctx, old.Dir, old.BotID, tg.NewUpdateDispatcher())
	if err := oldClient.OpenPending(ctx); err != nil {
		t.Fatal(err)
	}
	key, err := oldClient.Prepare(ctx, telegram.PendingSend{ChatID: -7, Payload: telegram.Payload{Text: "first identity"}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	oldClient.ClosePending()
	checkMode(filepath.Join(old.Dir, "pending.db"), 0600)
	card := filepath.Join(root, "busy_status.json")
	cards := stores.NewBusyStatusStore(root)
	if cards.Load(old.BotID) != nil || cards.Update(stores.BusyStatusEntry{ChatID: -7, MsgID: 53}) != nil {
		t.Fatal("save original busy card")
	}
	saved, err := os.ReadFile(card)
	if err != nil {
		t.Fatal(err)
	}
	next := sessionFor(second)
	if next.Dir == old.Dir {
		t.Fatal("identities share storage")
	}
	if _, err := os.Stat(filepath.Join(next.Dir, "pending.db")); !os.IsNotExist(err) {
		t.Fatal("old pending send visible to new bot")
	}
	nextPath := filepath.Join(next.Dir, "session.json")
	if err := os.WriteFile(nextPath, []byte("original"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := next.StoreSession(ctx, []byte("unverified")); err != nil {
		t.Fatal(err)
	}
	rpc.loginErr = errors.New("unexpected reauthorization")
	if err := authorize(second, next); err == nil || telegram.ErrorCategory(fmt.Errorf("startup: %w", err)) != "Telegram bot identity mismatch" || started != 1 {
		t.Fatal("wrong bot reached business startup or was reauthorized")
	}
	if data, err := os.ReadFile(card); err != nil || string(data) != string(saved) {
		t.Fatal("unverified identity changed status cards")
	}
	for _, file := range []string{path, nextPath} {
		if data, err := os.ReadFile(file); err != nil || string(data) != "original" {
			t.Fatal("identity mismatch changed stored state")
		}
	}
	rpc.user = &tg.User{ID: 42, Bot: true}
	if err := authorize(second, sessionFor(second)); err != nil || started != 2 {
		t.Fatal("authorized bot failed to resume")
	}
	if cards.Load(next.BotID) != nil || len(cards.GetAll()) != 0 || cards.Update(stores.BusyStatusEntry{ChatID: -7, MsgID: 61}) != nil || cards.Clear() != nil {
		t.Fatal("busy card crossed identities")
	}
	if cards.Load(old.BotID) != nil {
		t.Fatal("restore original identity")
	}
	if e, ok := cards.Get(-7, 0); !ok || e.MsgID != 53 {
		t.Fatal("lost original busy card")
	}
	nextClient := telegram.NewClient(ctx, next.Dir, next.BotID, tg.NewUpdateDispatcher())
	if err := nextClient.OpenPending(ctx); err != nil {
		t.Fatal(err)
	}
	if rows, err := nextClient.PendingSends(ctx); err != nil || len(rows) != 0 {
		t.Fatal("old pending visible after account change")
	}
	nextClient.ClosePending()
	if err := oldClient.OpenPending(ctx); err != nil {
		t.Fatal(err)
	}
	if row, err := oldClient.Pending(ctx, key); err != nil || row.Payload.Text != "first identity" {
		t.Fatal("original pending send lost")
	}
	oldClient.ClosePending()
	rpc.authorized = false
	rpc.loginErr = errors.New(second.BotToken + " " + hash)
	if err := authorize(second, sessionFor(second)); err == nil || telegram.ErrorCategory(err) != "Telegram bot login failed" || strings.Contains(err.Error(), hash) || strings.Contains(err.Error(), second.BotToken) || started != 2 {
		t.Fatal("unsafe login failure")
	}
	for _, tc := range []struct{ code, suffix string }{
		{"FLOOD_WAIT_137", " (wait=137s)"},
		{"FLOOD_WAIT_0", ""},
	} {
		rpc.loginErr = fmt.Errorf("%s %s %s: %w", second.BotToken, url.QueryEscape(second.BotToken), hash, tgerr.New(420, tc.code))
		err := authorize(second, sessionFor(second))
		want := "Telegram bot login failed: FLOOD_WAIT" + tc.suffix
		if err == nil || telegram.ErrorCategory(err) != want || err.Error() != want || started != 2 {
			t.Fatalf("unsafe or incorrect login wait time for %s", tc.code)
		}
	}
	if err := os.Symlink(old.Dir, filepath.Join(root, "mtproto", "43")); err != nil {
		t.Fatal(err)
	}
	if _, err := telegram.PrepareSession(root, "43:test"); err == nil {
		t.Fatal("linked identity accepted")
	}
}

// Only arm the connection for the selected send, after login and peer lookup.
type lostReplyConn struct {
	net.Conn
	state  *atomic.Int32
	cancel context.CancelFunc
}

func (c lostReplyConn) Write(p []byte) (int, error) {
	armed := c.state.Load() == 1
	n, err := c.Conn.Write(p)
	if armed && n > 0 {
		c.state.CompareAndSwap(1, 2)
	}
	return n, err
}

func (c lostReplyConn) Read(p []byte) (int, error) {
	n, err := c.Conn.Read(p)
	if n > 0 && c.state.CompareAndSwap(2, 3) {
		c.cancel()
		c.Conn.Close()
		return 0, io.ErrUnexpectedEOF
	}
	return n, err
}

func TestMTProtoForumDelivery(t *testing.T) {
	if os.Getenv("E2E_MTPROTO_FORUM") != "1" {
		t.Skip("requires dedicated live forum")
	}
	chat, err := strconv.ParseInt(os.Getenv("E2E_FORUM_CHAT_ID"), 10, 64)
	if err != nil || chat >= -1000000000000 {
		t.Fatal("invalid test forum")
	}
	home, err := os.UserHomeDir()
	if err != nil {
		t.Fatal("no test home")
	}
	path := filepath.Join(home, ".tg-cli-test", "credentials.json")
	if resolved, err := filepath.EvalSymlinks(path); err != nil || resolved != path {
		t.Fatal("invalid test credentials path")
	}
	if info, err := os.Lstat(path); err != nil || !info.Mode().IsRegular() {
		t.Fatal("invalid test credentials file")
	}
	data, err := os.ReadFile(path)
	var creds config.Credentials
	if err != nil || json.Unmarshal(data, &creds) != nil || creds.BotToken == "" {
		t.Fatal("dedicated credentials required")
	}
	dir, err := os.MkdirTemp("/tmp", "tg-cli-forum-")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(dir)
	cache := func(action string) error {
		return exec.CommandContext(t.Context(), "python3", "../tests/e2e_session.py", action, dir).Run()
	}
	if err := cache("restore"); err != nil {
		t.Fatal("test session restore failed")
	}
	previous := config.ConfigDir
	config.ConfigDir = dir
	defer func() { config.ConfigDir = previous }()
	creds.APIID, creds.APIHash = nil, nil
	app, hash, err := creds.TelegramApp()
	if err != nil {
		t.Fatal("default application configuration")
	}
	run := filepath.Base(dir)
	var topic int
	session := func(stage string, fn func(*telegram.Client, *atomic.Int32) error) bool {
		t.Helper()
		ctx, stop := context.WithTimeout(context.Background(), 14*time.Second)
		defer stop()
		storage, e := telegram.PrepareSession(dir, creds.BotToken)
		if e != nil {
			t.Error("session preparation")
			return false
		}
		var state atomic.Int32
		calls, cancel := context.WithCancel(ctx)
		defer cancel()
		resolver := dcs.Plain(dcs.PlainOptions{Dial: func(ctx context.Context, network, address string) (net.Conn, error) {
			if state.Load() == 3 {
				return nil, io.ErrClosedPipe
			}
			conn, e := new(net.Dialer).DialContext(ctx, network, address)
			if e != nil {
				return nil, e
			}
			return lostReplyConn{conn, &state, cancel}, nil
		}})
		native := gotd.NewClient(app, hash, gotd.Options{SessionStorage: storage, Resolver: resolver, NoUpdates: true})
		finished := false
		e = native.Run(ctx, func(ctx context.Context) error {
			return telegram.RunAuthorized(ctx, native.Auth(), creds.BotToken, storage.BotID, func(user *tg.User) error {
				if err := storage.Activate(ctx); err != nil {
					return err
				}
				if stage == "cold forum" {
					if err := cache("save"); err != nil {
						t.Error("test session save failed")
						return err
					}
				}
				b := telegram.NewClient(calls, storage.Dir, user.ID, tg.NewUpdateDispatcher())
				b.Client, b.Native, b.Username = native.API(), native, user.Username
				if err := b.OpenPending(ctx); err != nil {
					return err
				}
				defer b.ClosePending()
				if _, err := b.ResolvePeer(calls, chat); err != nil {
					return err
				}
				if err := fn(b, &state); err != nil {
					return err
				}
				finished = true
				return nil
			})
		})
		if e != nil || !finished {
			t.Errorf("%s failed (%s)", stage, telegram.ErrorCategory(e))
			return false
		}
		t.Log(stage)
		return true
	}
	defer func() {
		if topic <= 0 {
			return
		}
		if !session("topic deleted and absent", func(b *telegram.Client, _ *atomic.Int32) error {
			ctx := b.Context
			peer, e := b.ResolvePeer(ctx, chat)
			if e != nil {
				return e
			}
			for {
				a, e := b.MessagesDeleteTopicHistory(ctx, &tg.MessagesDeleteTopicHistoryRequest{Peer: peer, TopMsgID: topic})
				if e != nil && !tgerr.Is(e, "TOPIC_ID_INVALID") {
					return e
				}
				if e != nil || a.Offset == 0 {
					break
				}
			}
			for ctx.Err() == nil {
				r, e := b.MessagesGetForumTopicsByID(ctx, &tg.MessagesGetForumTopicsByIDRequest{Peer: peer, Topics: []int{topic}})
				if e != nil {
					return e
				}
				for _, v := range r.Topics {
					if d, ok := v.(*tg.ForumTopicDeleted); ok && d.ID == topic && b.MessageAbsent(ctx, chat, topic) {
						return nil
					}
				}
				time.Sleep(250 * time.Millisecond)
			}
			return ctx.Err()
		}) {
			path := filepath.Join("/tmp", run+"-cleanup")
			f, e := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
			if e != nil {
				t.Error("cannot record cleanup target")
				return
			}
			_, e = fmt.Fprintln(f, topic)
			if closeErr := f.Close(); e != nil || closeErr != nil {
				t.Error("cannot save cleanup target")
				return
			}
			t.Log("unconfirmed topic cleanup; private root ID in " + path)
		}
	}()
	marker := func(b *telegram.Client, label string) (int, error) {
		return helpers.RetrySendNoFloat(b, chat, run+" "+label, helpers.SendOpts{TopicID: topic, Silent: true})
	}
	var before int
	if !session("cold forum", func(b *telegram.Client, _ *atomic.Int32) error {
		topic, err = helpers.CreateForumTopic(b, chat, run)
		if err != nil || topic <= 0 {
			return telegram.ErrRejected
		}
		before, err = marker(b, "begin")
		return err
	}) {
		return
	}
	keyboard := func(data string) *tg.ReplyInlineMarkup {
		return helpers.Keyboard(helpers.Row(helpers.Button("Test", "probe", data)))
	}
	var plain int
	for _, kind := range []string{"plain", "rich"} {
		text := run + " " + kind
		var random int64
		if !session(kind+" lost reply", func(b *telegram.Client, state *atomic.Int32) error {
			next := b.Client.Invoker()
			b.Client = tg.NewClient(gotd.InvokeFunc(func(ctx context.Context, in bin.Encoder, out bin.Decoder) error {
				if r, ok := in.(*tg.MessagesSendMessageRequest); ok {
					if !state.CompareAndSwap(0, 1) {
						return io.ErrClosedPipe
					}
					random = r.RandomID
				}
				return next.Invoke(ctx, in, out)
			}))
			var id int
			var e error
			if kind == "plain" {
				id, e = helpers.RetrySendNoFloat(b, chat, text, helpers.SendOpts{TopicID: topic, Markup: keyboard(kind), Silent: true})
			} else {
				id, e = helpers.RetrySendRich(b, chat, "<details><summary>Details</summary><p>"+text+"</p></details>", helpers.RichSendOpts{TopicID: topic, Markup: keyboard(kind), SkipEntityDetection: true, Silent: true})
			}
			var pending *telegram.PendingError
			if state.Load() != 3 || random == 0 || id != 0 || !errors.As(e, &pending) || pending.RandomID != random {
				return telegram.ErrRejected
			}
			return nil
		}) {
			return
		}
		if !session(kind+" independent read and replay", func(b *telegram.Client, _ *atomic.Int32) error {
			// Only the test inspects the bounded interval. Recovery gets no observed IDs.
			scan := func(end int) (int, error) {
				if end <= before || end-before > 50 {
					return 0, telegram.ErrRejected
				}
				found := 0
				for i := before + 1; i < end; i++ {
					m, e := b.ReadMessage(b.Context, chat, i, 0)
					if e != nil {
						return 0, e
					}
					fields := telegram.MessageFields(m)
					if fields["message_thread_id"] != topic || !strings.Contains(fields["text"].(string), text) {
						continue
					}
					if found != 0 || !forumButton(m, kind) {
						return 0, telegram.ErrRejected
					}
					if kind == "rich" {
						folded := false
						for _, v := range m.RichMessage.Blocks {
							if block, ok := v.(*tg.PageBlockDetails); ok && !block.Open && strings.Contains(telegram.RichBlocksText(block.Blocks), text) {
								folded = true
							}
						}
						if !folded {
							return 0, telegram.ErrRejected
						}
					} else if m.Message != text {
						return 0, telegram.ErrRejected
					}
					found = m.ID
				}
				if found == 0 {
					return 0, telegram.ErrMessageMissing
				}
				return found, nil
			}
			fence, e := marker(b, "before replay "+kind)
			if e != nil {
				return e
			}
			original, e := scan(fence)
			if e != nil {
				return e
			}
			t.Log(kind + " confirmed before replay")
			retry, cancel := context.WithTimeout(b.Context, 6*time.Second)
			defer cancel()
			next := b.Client
			retried, confirmed := false, 0
			b.Client = tg.NewClient(gotd.InvokeFunc(func(ctx context.Context, in bin.Encoder, out bin.Decoder) error {
				if r, ok := in.(*tg.MessagesSendMessageRequest); ok {
					if r.RandomID != random {
						t.Error("recovery changed RandomID before retransmission")
						cancel()
						return io.ErrClosedPipe
					}
					retried = true
				}
				return next.Invoker().Invoke(ctx, in, out)
			}))
			done := make(chan struct{})
			go func() {
				defer close(done)
				b.RunRecovery(retry, func(ctx context.Context, p telegram.PendingSend) error {
					confirmed = p.MsgID
					return helpers.CompletePrepared(b, p)
				})
			}()
			cleared := false
			for retry.Err() == nil {
				if _, err := b.Pending(retry, random); errors.Is(err, sql.ErrNoRows) {
					cleared = true
					break
				}
				time.Sleep(25 * time.Millisecond)
			}
			cancel()
			<-done
			b.Client = next
			if !cleared || !retried || confirmed != original {
				return telegram.ErrRejected
			}
			end, e := marker(b, "after replay "+kind)
			if e != nil {
				return e
			}
			only, e := scan(end)
			if e != nil || only != original {
				return telegram.ErrRejected
			}
			if kind == "plain" {
				plain = only
			}
			before = end
			return nil
		}) {
			return
		}
	}
	if !session("compact details pages", func(b *telegram.Client, _ *atomic.Int32) error {
		command := "printf " + run + strings.Repeat("abcd", 168) + "-end"
		input, _ := json.Marshal(map[string]string{"command": command})
		data := notify.NotificationData{Event: "CompactTool", ContextUsedPct: -1, Body: notify.BuildCompactToolDetails("Bash", input, "", 0)}
		entry, e := helpers.BuildNotificationPages(data, helpers.PageRich, 600)
		if e != nil || len(entry.Chunks) != 2 {
			return telegram.ErrRejected
		}
		entry.TopicID = topic
		id, delivery, e := helpers.SendNotificationPage(b, chat, entry)
		var body string
		for ; entry.CurrentPage <= 2; entry.CurrentPage++ {
			if entry.CurrentPage == 2 {
				delivery, e = helpers.EditNotificationPage(b, telegram.MessageAt(chat, id), entry, false)
			}
			m, err := b.ReadMessage(b.Context, chat, id, 0)
			if e != nil || delivery.Legacy || err != nil || telegram.MessageFields(m)["message_thread_id"] != topic || len(m.RichMessage.Blocks) == 0 {
				return telegram.ErrMessageMissing
			}
			d, ok := m.RichMessage.Blocks[len(m.RichMessage.Blocks)-1].(*tg.PageBlockDetails)
			if !ok || d.Open || strings.TrimSpace(telegram.RichBlocksText(d.Blocks)) == "" {
				return telegram.ErrRejected
			}
			title, text, _ := strings.Cut(telegram.RichBlocksText([]tg.PageBlockClass{d}), "\n")
			if title != notify.BuildCompactToolLine("Bash", input, "", 0) {
				t.Errorf("compact page %d: wrong tool title on readback", entry.CurrentPage)
				return telegram.ErrRejected
			}
			body += strings.TrimSpace(text)
		}
		if body != "💻 "+command {
			return telegram.ErrRejected
		}
		return nil
	}) {
		return
	}
	session("markup, typing, reaction, invalid query and file round trip", func(b *telegram.Client, _ *atomic.Int32) error {
		ctx := b.Context
		m, e := b.ReadMessage(ctx, chat, plain, 0)
		if e != nil {
			return e
		}
		if e = helpers.RetryEdit(b, m, "", helpers.SendOpts{Markup: keyboard("changed")}); e != nil {
			return e
		}
		m, e = b.ReadMessage(ctx, chat, plain, 0)
		if e != nil || !forumButton(m, "changed") || m.Message != run+" plain" {
			return telegram.ErrRejected
		}
		if e = helpers.ClearKeyboard(b, m, m.Message); e != nil {
			return e
		}
		peer, e := b.ResolvePeer(ctx, chat)
		if e != nil {
			return e
		}
		typing := &tg.MessagesSetTypingRequest{Peer: peer, Action: &tg.SendMessageTypingAction{}}
		typing.SetTopMsgID(topic)
		if ok, e := b.MessagesSetTyping(ctx, typing); e != nil || !ok {
			return telegram.ErrRejected
		}
		reaction := &tg.MessagesSendReactionRequest{Peer: peer, MsgID: plain}
		reaction.SetReaction([]tg.ReactionClass{&tg.ReactionEmoji{Emoticon: "👍"}})
		if u, e := b.MessagesSendReaction(ctx, reaction); e != nil || u == nil {
			return telegram.ErrRejected
		}
		if _, e := b.MessagesSetBotCallbackAnswer(ctx, &tg.MessagesSetBotCallbackAnswerRequest{QueryID: 1}); !tgerr.Is(e, "QUERY_ID_INVALID") {
			return telegram.ErrRejected
		}
		content := []byte(run + "\x00document")
		key, e := b.Prepare(ctx, telegram.PendingSend{ChatID: chat, TopicID: topic, Payload: telegram.Payload{FileName: "roundtrip.txt", Silent: true}, MediaLimit: 1024}, bytes.NewReader(content))
		if e != nil {
			return e
		}
		id, e := helpers.SendPrepared(b, key, nil)
		if e != nil {
			return e
		}
		doc, e := b.ReadMessage(ctx, chat, id, 0)
		if e != nil || telegram.MessageFields(doc)["message_thread_id"] != topic {
			return telegram.ErrRejected
		}
		ref, e := telegram.MediaID(doc)
		if e != nil {
			return e
		}
		var buf bytes.Buffer
		if e = b.Download(ctx, ref, &buf); e != nil || !bytes.Equal(buf.Bytes(), content) {
			return telegram.ErrRejected
		}
		if e = b.Delete(ctx, chat, id); e != nil || !b.MessageAbsent(ctx, chat, id) {
			return telegram.ErrRejected
		}
		return nil
	})
}

func forumButton(m *tg.Message, data string) bool {
	kb, ok := m.ReplyMarkup.(*tg.ReplyInlineMarkup)
	if !ok || len(kb.Rows) != 1 || len(kb.Rows[0].Buttons) != 1 {
		return false
	}
	c, ok := kb.Rows[0].Buttons[0].Type.(*tg.InlineButtonTypeCallback)
	return ok && string(c.Data) == "\fprobe|"+data
}
