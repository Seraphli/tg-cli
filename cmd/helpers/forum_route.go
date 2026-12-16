package helpers

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"

	"github.com/Seraphli/tg-cli/cmd/stores"
	"github.com/Seraphli/tg-cli/internal/config"
	"github.com/Seraphli/tg-cli/internal/logger"
	"github.com/Seraphli/tg-cli/internal/telegram"
	"github.com/gotd/td/constant"
	"github.com/gotd/td/crypto"
	"github.com/gotd/td/tg"
)

// OwnsExclusiveSessionRoute checks the current session and the chat/topic shared by its route.
func OwnsExclusiveSessionRoute(sessionState *stores.SessionStateStore, sessionID, target string, chatID int64, topicID int) bool {
	sessions := sessionState.All()
	owner, ok := sessions[sessionID]
	if !ok || owner.TmuxTarget != target {
		return false
	}
	chat, topic := ResolveChat(sessionState, target)
	if chat == 0 || chat != chatID || topic != topicID {
		return false
	}
	for id, session := range sessions {
		if id == sessionID {
			continue
		}
		chat, topic := ResolveChat(sessionState, session.TmuxTarget)
		if chat != 0 && chat == chatID && topic == topicID {
			return false
		}
	}
	return true
}

type ChatInfo struct {
	Type    string
	IsForum bool
	Title   string
}

func FetchChatInfo(b *telegram.Client, chatID int64) (ChatInfo, error) {
	title, forum, err := b.ChatInfo(b.Context, chatID)
	if err != nil {
		return ChatInfo{}, errors.New("Telegram chat lookup failed")
	}
	typ := "private"
	id := constant.TDLibPeerID(chatID)
	if id.IsChat() {
		typ = "group"
	} else if id.IsChannel() {
		typ = "supergroup"
	}
	return ChatInfo{Type: typ, IsForum: forum, Title: title}, nil
}

func CreateForumTopic(b *telegram.Client, chatID int64, title string) (int, error) {
	id, err := crypto.RandInt64(rand.Reader)
	if err != nil {
		return 0, err
	}
	var result tg.UpdatesClass
	err = b.WithPeer(b.Context, chatID, func(peer tg.InputPeerClass) error {
		var e error
		result, e = b.MessagesCreateForumTopic(b.Context, &tg.MessagesCreateForumTopicRequest{Peer: peer, Title: title, RandomID: id})
		return e
	})
	if err != nil {
		return 0, errors.New("Telegram topic creation failed")
	}
	if result != nil && b.OnSentUpdates != nil {
		defer b.OnSentUpdates(result)
	}
	if batch, ok := result.(interface{ GetUpdates() []tg.UpdateClass }); ok {
		var root int
		for _, update := range batch.GetUpdates() {
			switch u := update.(type) {
			case *tg.UpdateMessageID:
				if u.RandomID == id && u.ID > 0 {
					return u.ID, nil
				}
			case *tg.UpdateNewChannelMessage:
				if m, ok := u.Message.(*tg.MessageService); ok && telegram.ChatID(m.PeerID) == chatID {
					if a, ok := m.Action.(*tg.MessageActionTopicCreate); ok && a.Title == title && m.ID > 0 {
						if root != 0 {
							root = -1
						} else {
							root = m.ID
						}
					}
				}
			}
		}
		if root > 0 {
			return root, nil
		}
	}
	return 0, errors.New("Telegram did not confirm topic ID")
}

// BindForumTopic binds session `name` to its own topic in the forum supergroup chatID and returns the
// stored route. The topic recorded for (chatID, name) is reused; otherwise one is created, named after the
// session, and recorded. The record and the route change together in one config.UpdateRoutes, so a change
// made during the network call is kept.
func BindForumTopic(b *telegram.Client, name string, chatID int64, title string) (config.NameRoute, error) {
	routes, err := config.LoadRoutes()
	if err != nil {
		return config.NameRoute{}, err
	}
	key := config.ForumTopicKey(chatID, name)
	topicID := routes.ForumTopics[key]
	if topicID == 0 {
		topicID, err = CreateForumTopic(b, chatID, name)
		if err != nil {
			return config.NameRoute{}, err
		}
		logger.Info(fmt.Sprintf("Forum topic created: chat=%d name=%s thread=%d", chatID, name, topicID))
	}
	route := config.NameRoute{ChatID: chatID, TopicID: topicID, Title: title}
	if err := config.UpdateRoutes(func(r *config.Routes) bool {
		r.ForumTopics[key] = topicID
		r.NameRouteMap[name] = route
		return true
	}); err != nil {
		return config.NameRoute{}, err
	}
	b.TrackRoute(chatID)
	return route, nil
}

// FillEmptyRouteTitles is the startup background fill: lookup every chat whose route title is empty
// (the first read only lists chat ids and is never written back), then config.FillEmptyTitles
// changes the current routes once and fills only titles that are still empty. A failed lookup leaves the
// title empty; the next startup retries. It ends with one summary line on every normal end, also with
// zero chats, so a run of the real bot proves that runBot started it.
func FillEmptyRouteTitles(ctx context.Context, b *telegram.Client) {
	routes, err := config.LoadRoutes()
	if err != nil {
		logger.Warn("route title fill: " + err.Error())
		return
	}
	seen := make(map[int64]bool)
	titles := make(map[int64]string)
	failed := 0
	for _, r := range routes.NameRouteMap {
		if r.Title != "" || seen[r.ChatID] {
			continue
		}
		seen[r.ChatID] = true
		if ctx.Err() != nil {
			return
		}
		info, err := FetchChatInfo(b, r.ChatID)
		if err != nil {
			failed++
			logger.Warn(fmt.Sprintf("route title fill: chat=%d err=%v", r.ChatID, err))
			continue
		}
		titles[r.ChatID] = info.Title
	}
	if len(titles) > 0 {
		if err := config.FillEmptyTitles(titles); err != nil {
			logger.Warn("route title fill: " + err.Error())
			return
		}
	}
	logger.Info(fmt.Sprintf("Route title fill done: chats=%d fetched=%d failed=%d", len(seen), len(titles), failed))
}
