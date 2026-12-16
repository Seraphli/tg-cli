package telegram

import (
	"context"
	"fmt"
	"path/filepath"
	"strconv"
	"time"

	"github.com/Seraphli/tg-cli/internal/config"
	"github.com/Seraphli/tg-cli/internal/logger"
	"github.com/gotd/td/constant"
	"github.com/gotd/td/telegram/updates"
	"github.com/gotd/td/tg"
	"github.com/gotd/td/tgerr"
)

// NewClient allocates only lazy storage and a buffering manager. The API
// and verified username are attached when authorization has succeeded.
func NewClient(ctx context.Context, dir string, id int64, d tg.UpdateDispatcher) *Client {
	s := updates.NewFileStorage(filepath.Join(dir, "updates.json"))
	m := updates.New(updates.Config{Handler: d, Storage: s, AccessHasher: s, UserAccessHasher: s,
		BeforeRun: updates.BeforeRunBuffer, StopOnApplyError: true,
		OnTooLong: func() { logger.Warn("Telegram global update gap could not be recovered") },
		OnChannelGap: func(g updates.ChannelGap) {
			logger.Warn(fmt.Sprintf("Telegram channel=%d missing pts=(%d,%d]", g.ChannelID, g.LocalPts, g.RemotePts))
		},
		OnChannelInaccessible:    func(id int64) { logger.Warn(fmt.Sprintf("Telegram channel=%d inaccessible", id)) },
		OnLoadChannelStateFailed: func(id int64) { logger.Warn(fmt.Sprintf("Telegram channel=%d missing access hash", id)) },
	})
	c := &Client{feedback: make(chan feedback, 64), BotID: id, Dir: dir, Context: ctx, Storage: s, Manager: m, Dispatcher: d, UpdatesStarted: make(chan struct{}), track: make(chan int64, 64)}
	c.OnSentUpdates = func(u tg.UpdatesClass) { c.enqueue(feedback{updates: u}) }
	return c
}

// TrackRoute avoids waiting for the manager from inside its own handlers.
func (c *Client) TrackRoute(chatID int64) {
	if !constant.TDLibPeerID(chatID).IsChannel() {
		return
	}
	select {
	case c.track <- chatID:
	default:
		logger.Warn(fmt.Sprintf("Telegram tracking queue full chat=%d", chatID))
	}
}

func (c *Client) trackRoute(ctx context.Context, chatID int64) error {
	id := constant.TDLibPeerID(chatID)
	if !id.IsChannel() {
		return nil
	}
	n := id.ToPlain()
	pts, found, err := c.Storage.GetChannelPts(ctx, c.BotID, n)
	if err != nil {
		return err
	}
	if !found {
		err = c.WithPeer(ctx, chatID, func(p tg.InputPeerClass) error {
			info, err := c.ChannelsGetFullChannel(ctx, inputChannel(p))
			if err != nil {
				return err
			}
			full, ok := info.FullChat.(*tg.ChannelFull)
			if !ok || full.ID != n || full.Pts <= 0 {
				return errInvalidPeer
			}
			pts = full.Pts
			return nil
		})
		if err != nil {
			return err
		}
	}
	peer, err := c.ResolvePeer(ctx, chatID)
	if err != nil {
		return err
	}
	return c.Manager.TrackChannel(ctx, n, inputChannel(peer).AccessHash, pts)
}

func (c *Client) RunUpdates(ctx context.Context) error {
	routes, err := config.LoadRoutes()
	if err != nil {
		return err
	}
	creds, err := config.LoadCredentials()
	if err != nil {
		return err
	}
	chats := map[int64]bool{}
	if id, err := strconv.ParseInt(creds.PairingAllow.DefaultChatID, 10, 64); err == nil {
		chats[id] = true
	}
	for _, route := range routes.NameRouteMap {
		chats[route.ChatID] = true
	}
	if _, exists, err := c.Storage.GetState(ctx, c.BotID); err != nil {
		return err
	} else if exists {
		err = c.Storage.ForEachChannels(ctx, c.BotID, func(_ context.Context, id int64, _ int) error {
			chats[ChatID(&tg.PeerChannel{ChannelID: id})] = true
			return nil
		})
		if err != nil {
			return err
		}
	}
	ctx, cancel := context.WithCancel(ctx)
	track := func(id int64) {
		if err := c.trackRoute(ctx, id); err != nil {
			logger.Warn(fmt.Sprintf("Telegram cannot track chat=%d", id))
		}
	}
	for id := range chats {
		track(id)
	}
	feedbackDone := make(chan struct{})
	go func() { defer close(feedbackDone); c.runFeedback(ctx) }()
	done := make(chan struct{})
	go func() {
		defer close(done)
		for {
			select {
			case <-ctx.Done():
				return
			case id := <-c.track:
				track(id)
			}
		}
	}()
	defer func() { cancel(); <-done; <-feedbackDone }()
	return c.Manager.Run(ctx, c, c.BotID, updates.AuthOptions{IsBot: true, Forget: false, OnStart: func(context.Context) { close(c.UpdatesStarted) }})
}

// The manager retains the hash from when a channel worker started.
func (c *Client) UpdatesGetChannelDifference(ctx context.Context, r *tg.UpdatesGetChannelDifferenceRequest) (tg.UpdatesChannelDifferenceClass, error) {
	ch, ok := r.Channel.(*tg.InputChannel)
	if !ok {
		return c.Client.UpdatesGetChannelDifference(ctx, r)
	}
	req := *r
	id := ChatID(&tg.PeerChannel{ChannelID: ch.ChannelID})
	peer, err := c.ResolvePeer(ctx, id)
	if err != nil {
		return nil, err
	}
	req.Channel = inputChannel(peer)
	diff, err := c.Client.UpdatesGetChannelDifference(ctx, &req)
	if !tgerr.Is(err, "CHANNEL_INVALID") {
		return diff, err
	}
	peer, err = c.resolvePeer(ctx, id, true)
	if err != nil {
		if err == errInvalidPeer {
			return nil, tgerr.New(400, "CHANNEL_INVALID")
		}
		return nil, err
	}
	req.Channel = inputChannel(peer)
	return c.Client.UpdatesGetChannelDifference(ctx, &req)
}

// Write results must never block the dispatch stack on its own Manager.
type feedback struct {
	updates  tg.UpdatesClass
	channel  int64
	affected *tg.MessagesAffectedMessages
}

func (c *Client) enqueue(f feedback) {
	select {
	case c.feedback <- f:
	default:
		c.gap(f)
	}
}

func (c *Client) gap(f feedback) {
	c.gaps.Store(f.channel, true)
	if batch, ok := f.updates.(interface{ GetUpdates() []tg.UpdateClass }); ok {
		for _, u := range batch.GetUpdates() {
			if id, _, _, ok, err := tg.IsChannelPtsUpdate(u); ok && err == nil {
				c.gaps.Store(id, true)
			}
		}
	}
}

func (c *Client) runFeedback(ctx context.Context) {
	select {
	case <-ctx.Done():
		return
	case <-c.UpdatesStarted:
	}
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	push := func(f feedback) error {
		child, cancel := context.WithTimeout(ctx, 5*time.Second)
		defer cancel()
		if a := f.affected; a != nil {
			return c.Manager.HandleAffected(child, f.channel, a.Pts, a.PtsCount)
		}
		return c.Manager.Handle(child, f.updates)
	}
	for ctx.Err() == nil {
		select {
		case <-ctx.Done():
			return
		case f := <-c.feedback:
			if err := push(f); err != nil {
				c.gap(f)
			}
		case <-ticker.C:
			c.gaps.Range(func(key, _ any) bool {
				id := key.(int64)
				c.gaps.Delete(id)
				logger.Warn(fmt.Sprintf("Telegram write update gap channel=%d, requesting difference", id))
				var u tg.UpdatesClass = &tg.UpdatesTooLong{}
				if id != 0 {
					u = &tg.UpdateShort{Update: &tg.UpdateChannelTooLong{ChannelID: id}}
				}
				if err := push(feedback{updates: u}); err != nil {
					c.gaps.Store(id, true)
				}
				return ctx.Err() == nil
			})
		}
	}
}
