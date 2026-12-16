package handlers

import (
	"context"
	"errors"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/Seraphli/tg-cli/internal/telegram"
	"github.com/Seraphli/tg-cli/internal/tgfake"
	"github.com/gotd/td/constant"
	"github.com/gotd/td/tg"
)

// A missing reply precedes a later channel update. Its original notification
// carries the pane in a folded header, and only the body belongs in the quote.
func TestRichReply_GroupReachesSession(t *testing.T) {
	e := newTopicRootEnv(t)
	record := recordTopicInput(t, e.pane)
	suite, cancelSuite := context.WithTimeout(t.Context(), 9*time.Second)
	defer cancelSuite()
	e.bs.SessionState.SetBackend("sess-troot", "cc")
	ch := constant.TDLibPeerID(forumChat.ID).ToPlain()
	peer := &tg.PeerChannel{ChannelID: ch}
	paragraph := func(s string) tg.PageBlockClass { return &tg.PageBlockParagraph{Text: &tg.TextPlain{Text: s}} }
	source := &tg.Message{ID: 40, PeerID: peer, RichMessage: tg.RichMessage{Blocks: []tg.PageBlockClass{
		paragraph("notification header"),
		&tg.PageBlockDetails{Title: &tg.TextPlain{Text: "details"}, Blocks: []tg.PageBlockClass{paragraph("📟 " + e.pane)}},
		paragraph("quoted body"),
	}}}
	e.s.On("getMessages", func(map[string]any) tgfake.Reply {
		return tgfake.Reply{Result: &tg.MessagesChannelMessages{Messages: []tg.MessageClass{source}}}
	})
	e.s.On("channels.getFullChannel", func(map[string]any) tgfake.Reply {
		return tgfake.Reply{Result: &tg.MessagesChatFull{FullChat: &tg.ChannelFull{ID: ch, Pts: 100}}}
	})
	msg := func(id int, text string) *tg.Message {
		return &tg.Message{ID: id, PeerID: peer, FromID: &tg.PeerUser{UserID: 45}, Message: text, ReplyTo: &tg.MessageReplyHeader{ForumTopic: true, ReplyToMsgID: 12}}
	}
	reply := msg(41, "😀richreply")
	reply.ReplyTo = &tg.MessageReplyHeader{ForumTopic: true, ReplyToTopID: 12, ReplyToMsgID: 40}
	reply.Entities = []tg.MessageEntityClass{&tg.MessageEntitySpoiler{Offset: 2, Length: 4}, &tg.MessageEntitySpoiler{Offset: 1, Length: 2}}
	own := msg(42, "outgoing-ignored")
	own.Out = true
	forwarded := msg(43, "forward-ignored")
	forwarded.FwdFrom.Date = 1
	other := msg(44, "/unknown@different_bot")
	root := msg(45, "topic-root-delivery")
	self := msg(46, "self-ignored")
	self.FromID = &tg.PeerUser{UserID: e.bot.BotID}
	// The first global difference contains a missed outgoing message. It
	// advances the durable cursor without delivering any text to the pane.
	globalStarts := make(chan int, 4)
	now := int(time.Now().Unix())
	e.s.On("updates.getDifference", func(p map[string]any) tgfake.Reply {
		pts := p["pts"].(int)
		globalStarts <- pts
		if pts == 1 {
			missed := telegram.MessageAt(-23, 27)
			missed.Out = true
			missed.Message = "global-ignored"
			return tgfake.Reply{Result: &tg.UpdatesDifference{NewMessages: []tg.MessageClass{missed}, State: tg.UpdatesState{Pts: 2, Seq: 2, Date: now}}}
		}
		return tgfake.Reply{Result: &tg.UpdatesDifferenceEmpty{Seq: 2, Date: now}}
	})
	subscribed := make(chan int, 4)
	first := true
	e.s.On("updates.getChannelDifference", func(p map[string]any) tgfake.Reply {
		pts := p["pts"].(int)
		if first || pts >= 102 {
			first = false
			subscribed <- pts
			return tgfake.Reply{Result: &tg.UpdatesChannelDifferenceEmpty{Final: true, Pts: pts}}
		}
		go func() {
			time.Sleep(200 * time.Millisecond)
			e.bs.InjectConfirm.NotifyUserPromptSubmit(e.pane, "> quoted body\n\n😀||rich||reply")
		}()
		return tgfake.Reply{Result: &tg.UpdatesChannelDifference{Final: true, Pts: 102, NewMessages: []tg.MessageClass{reply, own}}}
	})
	run := func(bot *telegram.Client, restart bool) {
		ctx, cancel := context.WithCancel(suite)
		done := make(chan error, 1)
		go func() { done <- bot.RunUpdates(ctx) }()
		defer func() {
			cancel()
			if err := <-done; err != nil && !errors.Is(err, context.Canceled) {
				t.Errorf("manager stopped: %v", err)
			}
		}()
		select {
		case pts := <-globalStarts:
			want := 1
			if restart {
				want = 2
			}
			if pts != want {
				t.Fatalf("global cursor %d, want %d", pts, want)
			}
		case <-ctx.Done():
			t.Fatal("manager did not request global difference")
		}
		select {
		case pts := <-subscribed:
			want := 100
			if restart {
				want = 106
			}
			if pts != want {
				t.Fatalf("channel cursor %d, want %d", pts, want)
			}
		case <-ctx.Done():
			t.Fatal("manager did not subscribe")
		}
		emit := func(m *tg.Message, pts int) {
			if err := bot.Manager.Handle(ctx, &tg.Updates{Updates: []tg.UpdateClass{&tg.UpdateNewChannelMessage{Message: m, Pts: pts, PtsCount: 1}}}); err != nil {
				t.Fatal(err)
			}
		}
		if !restart {
			emit(own, 102)
			emit(own, 102)
		} else {
			emit(reply, 101)
		}
		wait := func(pts int) {
			for ctx.Err() == nil {
				value, _, err := bot.Storage.GetChannelPts(ctx, bot.BotID, ch)
				if err != nil {
					t.Fatal(err)
				}
				if value >= pts {
					return
				}
				time.Sleep(10 * time.Millisecond)
			}
			t.Fatalf("channel did not reach %d", pts)
		}
		if !restart {
			wait(102)
			emit(forwarded, 103)
			emit(other, 104)
			go func() {
				time.Sleep(200 * time.Millisecond)
				e.bs.InjectConfirm.NotifyUserPromptSubmit(e.pane, root.Message)
			}()
			emit(root, 105)
		}
		end := 106
		if restart {
			end++
		}
		emit(self, end)
		wait(end)
		state, ok, err := bot.Storage.GetState(ctx, bot.BotID)
		if err != nil || !ok || state.Pts != 2 {
			t.Fatalf("global difference was not committed: %+v %v", state, err)
		}
	}
	run(e.bot, false)
	next := telegram.NewClient(t.Context(), e.bot.Dir, e.bot.BotID, tg.NewUpdateDispatcher())
	next.Client = e.bot.Client
	e.bs.Bot = next
	Register(e.bs)
	run(next, true)
	raw, err := os.ReadFile(record)
	if err != nil {
		t.Fatal(err)
	}
	pane := string(raw)
	if strings.Count(pane, "||rich||reply") != 1 || strings.Count(pane, "> quoted body") != 1 || strings.Index(pane, "> quoted body") > strings.Index(pane, "||rich||reply") || strings.Count(pane, root.Message) != 1 || strings.Count(pane, "😀||rich||reply") != 1 || strings.Index(pane, "||rich||reply") > strings.Index(pane, root.Message) {
		t.Fatalf("missing or duplicate recovered input: %s", pane)
	}
	for _, bad := range []string{"📟", "notification header", "-ignored", "different_bot"} {
		if strings.Contains(pane, bad) {
			t.Errorf("unexpected input %q: %s", bad, pane)
		}
	}
	for _, r := range e.replies() {
		if strings.Contains(r, "No tmux session info") {
			t.Errorf("reply lost its pane: %s", r)
		}
	}
}
