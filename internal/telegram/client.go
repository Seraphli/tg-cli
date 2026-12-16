// Package telegram owns the authenticated Telegram connection.
package telegram

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Seraphli/tg-cli/internal/config"
	"github.com/Seraphli/tg-cli/internal/logger"
	"github.com/gotd/td/session"
	gotd "github.com/gotd/td/telegram"
	"github.com/gotd/td/telegram/auth"
	"github.com/gotd/td/telegram/updates"
	"github.com/gotd/td/tg"
	"github.com/gotd/td/tgerr"
)

type Client struct {
	feedback      chan feedback
	gaps          sync.Map
	pending       *sql.DB
	sends         sync.WaitGroup
	lock          *os.File
	OnFlood       func(int64, time.Time)
	OnSentUpdates func(tg.UpdatesClass)
	Readback      func(context.Context, int64, int) *tg.Message

	*tg.Client
	Native         *gotd.Client
	Context        context.Context
	Username       string
	Dispatcher     tg.UpdateDispatcher
	Manager        *updates.Manager
	Storage        *updates.FileStorage
	UpdatesStarted chan struct{}
	track          chan int64
	BotID          int64
	Dir            string
}

// Session defers gotd's early writes until the remote identity is known.
type Session struct {
	BotID    int64
	Dir      string
	file     session.FileStorage
	mu       sync.Mutex
	pending  []byte
	verified bool
}

func PrepareSession(configDir, token string) (*Session, error) {
	prefix, secret, _ := strings.Cut(token, ":")
	id, err := strconv.ParseInt(prefix, 10, 64)
	if err != nil || id <= 0 || strconv.FormatInt(id, 10) != prefix || secret == "" {
		return nil, errors.New("invalid botToken")
	}
	info, err := os.Lstat(configDir)
	if err != nil {
		return nil, err
	}
	if !info.IsDir() {
		return nil, errors.New("invalid Telegram configuration directory")
	}
	dir := configDir
	for _, part := range []string{"mtproto", prefix} {
		dir = filepath.Join(dir, part)
		if err := os.Mkdir(dir, 0700); err != nil && !os.IsExist(err) {
			return nil, err
		}
		info, err := os.Lstat(dir)
		if err != nil {
			return nil, err
		}
		if !info.IsDir() {
			return nil, errors.New("invalid Telegram state directory")
		}
		if err := os.Chmod(dir, 0700); err != nil {
			return nil, err
		}
	}
	path := filepath.Join(dir, "session.json")
	if err := secureFile(path); err != nil && !os.IsNotExist(err) {
		return nil, err
	}
	return &Session{BotID: id, Dir: dir, file: session.FileStorage{Path: path}}, nil
}

// secureFile rejects links and special files before tightening legacy permissions.
func secureFile(path string) error {
	info, err := os.Lstat(path)
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() {
		return errors.New("invalid Telegram state file")
	}
	if info.Mode().Perm() != 0600 {
		return os.Chmod(path, 0600)
	}
	return nil
}

func (s *Session) LoadSession(ctx context.Context) ([]byte, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.pending != nil {
		return bytes.Clone(s.pending), nil
	}
	if err := secureFile(s.file.Path); err != nil {
		if os.IsNotExist(err) {
			return nil, session.ErrNotFound
		}
		return nil, err
	}
	return s.file.LoadSession(ctx)
}

func (s *Session) StoreSession(ctx context.Context, data []byte) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.verified {
		s.pending = bytes.Clone(data)
		return nil
	}
	return s.save(ctx, data)
}

func (s *Session) save(ctx context.Context, data []byte) error {
	if err := secureFile(s.file.Path); err != nil && !os.IsNotExist(err) {
		return err
	}
	if err := s.file.StoreSession(ctx, data); err != nil {
		return err
	}
	return secureFile(s.file.Path)
}

// Activate publishes the session only for a verified bot.
func (s *Session) Activate(ctx context.Context) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.pending != nil {
		if err := s.save(ctx, s.pending); err != nil {
			return err
		}
		s.pending = nil
	}
	s.verified = true
	return nil
}

func Run(ctx context.Context, configDir string, creds config.Credentials, dispatcher tg.UpdateDispatcher, onState func(gotd.ConnectionState), ready func(context.Context, *Client) error) error {
	id, hash, err := creds.TelegramApp()
	if err != nil {
		return err
	}
	storage, err := PrepareSession(configDir, creds.BotToken)
	if err != nil {
		return err
	}
	client := NewClient(ctx, storage.Dir, storage.BotID, dispatcher)
	native := gotd.NewClient(id, hash, gotd.Options{Middlewares: []gotd.Middleware{client.Debug(creds.BotToken, hash)}, SessionStorage: storage, UpdateHandler: client.Manager, OnConnectionState: onState, OnConnDead: func(e gotd.ConnDeadEvent) {
		if ctx.Err() == nil {
			LogReconnect(e)
		}
	}})
	return native.Run(ctx, func(ctx context.Context) error {
		return RunAuthorized(ctx, native.Auth(), creds.BotToken, storage.BotID, func(user *tg.User) error {
			if err := client.OpenPending(ctx); err != nil {
				return err
			}
			defer client.ClosePending()
			if err := storage.Activate(ctx); err != nil {
				return err
			}
			if err := secureFile(filepath.Join(storage.Dir, "updates.json")); err != nil && !os.IsNotExist(err) {
				return err
			}
			client.Client, client.Native, client.Context, client.Username = native.API(), native, ctx, user.Username
			return ready(ctx, client)
		})
	})
}

func RunAuthorized(ctx context.Context, ac *auth.Client, token string, expectedID int64, ready func(*tg.User) error) error {
	status, err := ac.Status(ctx)
	if err != nil {
		return authError("status", err)
	}
	if !status.Authorized {
		if _, err := ac.Bot(ctx, token); err != nil {
			return authError("login", err)
		}
		status, err = ac.Status(ctx)
		if err != nil {
			return authError("identity", err)
		}
	}
	if status.User == nil || !status.User.Bot || status.User.ID != expectedID {
		return startupError("Telegram bot identity mismatch")
	}
	return ready(status.User)
}

type startupError string

func (e startupError) Error() string { return string(e) }

func authError(stage string, err error) error {
	msg := "Telegram bot " + stage + " failed"
	if rpc, ok := tgerr.As(err); ok && rpc.IsOneOf("ACCESS_TOKEN_EXPIRED", "ACCESS_TOKEN_INVALID", "API_ID_INVALID", "API_ID_PUBLISHED_FLOOD", "FLOOD_WAIT", "AUTH_KEY_UNREGISTERED", "SESSION_REVOKED") {
		msg += ": " + rpc.Type
		if rpc.Type == "FLOOD_WAIT" && rpc.Argument > 0 {
			msg += " (wait=" + strconv.Itoa(rpc.Argument) + "s)"
		}
	}
	return startupError(msg)
}

// LogReconnect reports only the primary connection and a bounded error category.
func LogReconnect(e gotd.ConnDeadEvent) {
	if e.Kind == gotd.ConnKindPrimary && !errors.Is(e.Err, context.Canceled) {
		logger.Warn("Telegram primary reconnect: " + ErrorCategory(e.Err))
	}
}
