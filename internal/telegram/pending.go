package telegram

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"syscall"
	"time"
	"unicode/utf8"

	"github.com/Seraphli/tg-cli/internal/logger"
	"github.com/gotd/td/bin"
	"github.com/gotd/td/tg"
	"github.com/gotd/td/tgerr"
	_ "modernc.org/sqlite"
)

type PendingError struct{ RandomID int64 }

func (e *PendingError) Error() string {
	return fmt.Sprintf("Telegram delivery pending random_id=%d", e.RandomID)
}

type Owner struct {
	ToolName         string `json:",omitempty"`
	PermissionSource string `json:",omitempty"`
	RichLimit        int    `json:",omitempty"`
	NativeApproval   bool   `json:",omitempty"`
	ToolID           string `json:",omitempty"`

	Kind       string
	Mismatch   bool      `json:",omitempty"`
	State      int       `json:",omitempty"`
	SessionID  string    `json:",omitempty"`
	TurnID     string    `json:",omitempty"`
	PromptID   string    `json:",omitempty"`
	MessageID  string    `json:",omitempty"`
	Page       int       `json:",omitempty"`
	Start      int       `json:",omitempty"`
	End        int       `json:",omitempty"`
	BatchID    int64     `json:",omitempty"`
	PreviewID  int64     `json:",omitempty"`
	Superseded bool      `json:",omitempty"`
	StartedAt  time.Time `json:",omitzero"`
	OldMsgID   int       `json:",omitempty"`
	Recipient  string    `json:",omitempty"`
	MailID     string    `json:",omitempty"`
	InternalID int64     `json:",omitempty"`
	UUID       string    `json:",omitempty"`
}

type Payload struct {
	Text        string
	Rich        bool                  `json:",omitempty"`
	HTML        bool                  `json:",omitempty"`
	LegacyHTML  string                `json:",omitempty"`
	CCMessageID string                `json:",omitempty"`
	NoAutolink  bool                  `json:",omitempty"`
	NoWebpage   bool                  `json:",omitempty"`
	Silent      bool                  `json:",omitempty"`
	NoFloat     bool                  `json:",omitempty"`
	ReplyID     int                   `json:",omitempty"`
	Markup      *tg.ReplyInlineMarkup `json:"-"`
	Media       string                `json:",omitempty"`
	FileName    string                `json:",omitempty"`
	Voice       bool                  `json:",omitempty"`
	Photo       bool                  `json:",omitempty"`
}

type PendingSend struct {
	RandomID, ChatID, ArchiveID int64
	MsgID, TopicID              int
	Payload                     Payload
	Owner                       Owner
	MediaLimit                  int64
	NextAttempt                 *int64
	attempts                    int
}

// Preserve the native TL button constructors, including their byte payloads.
type storedPayload struct {
	Payload
	Buttons  []byte `json:",omitempty"`
	Attempts int    `json:",omitempty"`
}

func (p PendingSend) encode() ([]byte, error) {
	v := storedPayload{Payload: p.Payload, Attempts: p.attempts}
	if p.Payload.Markup != nil {
		var b bin.Buffer
		if err := p.Payload.Markup.Encode(&b); err != nil {
			return nil, err
		}
		v.Buttons = b.Buf
	}
	return json.Marshal(v)
}

const columns = "random_id, chat_id, topic_id, tg_msg_id, archive_id, payload, owner, next_attempt"

func scanPending(row interface{ Scan(...any) error }) (PendingSend, error) {
	var p PendingSend
	var body, owner []byte
	if err := row.Scan(&p.RandomID, &p.ChatID, &p.TopicID, &p.MsgID, &p.ArchiveID, &body, &owner, &p.NextAttempt); err != nil {
		return p, err
	}
	var v storedPayload
	if err := json.Unmarshal(body, &v); err != nil {
		return p, err
	}
	p.Payload, p.attempts = v.Payload, v.Attempts
	if len(v.Buttons) > 0 {
		p.Payload.Markup = new(tg.ReplyInlineMarkup)
		if err := p.Payload.Markup.Decode(&bin.Buffer{Buf: v.Buttons}); err != nil {
			return p, err
		}
	}
	if len(owner) > 0 {
		if err := json.Unmarshal(owner, &p.Owner); err != nil {
			return p, err
		}
	}
	return p, nil
}

func (c *Client) OpenPending(ctx context.Context) error {
	if c.lock != nil {
		return errors.New("Telegram pending storage already open")
	}
	if err := c.openPending(ctx); err != nil {
		c.ClosePending()
		return err
	}
	return nil
}

func (c *Client) openPending(ctx context.Context) error {
	dir, err := os.OpenFile(c.Dir, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_DIRECTORY, 0)
	if err != nil {
		return err
	}
	c.lock = dir
	if err = syscall.Flock(int(dir.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		return errors.New("Telegram identity already in use")
	}
	path := filepath.Join(c.Dir, "pending.db")
	for _, suffix := range []string{"", "-wal", "-shm", "-journal"} {
		if err := secureFile(path + suffix); err != nil && !os.IsNotExist(err) {
			return err
		}
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR|syscall.O_NOFOLLOW, 0600)
	if err != nil {
		return err
	}
	if err = f.Close(); err != nil {
		return err
	}
	u := url.URL{Scheme: "file", Path: path}
	db, err := sql.Open("sqlite", u.String()+"?_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)&_pragma=synchronous(FULL)")
	if err != nil {
		return err
	}
	c.pending = db
	db.SetMaxOpenConns(1)
	if _, err = db.ExecContext(ctx, `CREATE TABLE IF NOT EXISTS pending(
 random_id INTEGER PRIMARY KEY CHECK(random_id!=0),chat_id INTEGER NOT NULL,topic_id INTEGER NOT NULL,
 tg_msg_id INTEGER NOT NULL DEFAULT 0,archive_id INTEGER NOT NULL,payload TEXT NOT NULL,
 owner TEXT,next_attempt INTEGER)`); err != nil {
		return err
	}
	if _, err = db.ExecContext(ctx, `UPDATE pending SET next_attempt=1 WHERE next_attempt IN (0,-1)`); err != nil {
		return err
	}
	return c.cleanMedia(ctx)
}

// SendAsync runs after durable acceptance. Stop accepting HTTP requests before closing.
func (c *Client) SendAsync(fn func()) { c.sends.Go(fn) }

func (c *Client) WaitSends() { c.sends.Wait() }

func (c *Client) ClosePending() {
	c.sends.Wait()
	if c.pending != nil {
		// Leave the closed handle in place. A late operation must get the
		// database/sql closed error, never race a nil pointer assignment.
		c.pending.Close()
	}
	if c.lock != nil {
		c.lock.Close()
		c.lock = nil
	}
}

func (c *Client) Pending(ctx context.Context, id int64) (PendingSend, error) {
	return scanPending(c.pending.QueryRowContext(ctx, "SELECT "+columns+" FROM pending WHERE random_id=?", id))
}

func (c *Client) PendingSends(ctx context.Context) ([]PendingSend, error) {
	rows, err := c.pending.QueryContext(ctx, "SELECT "+columns+" FROM pending")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var result []PendingSend
	for rows.Next() {
		p, err := scanPending(rows)
		if err != nil {
			return nil, err
		}
		result = append(result, p)
	}
	return result, rows.Err()
}

func randomID() int64 {
	var data [8]byte
	for {
		rand.Read(data[:])
		if id := int64(binary.LittleEndian.Uint64(data[:])); id != 0 {
			return id
		}
	}
}

type executor interface {
	ExecContext(context.Context, string, ...any) (sql.Result, error)
}

func insertPending(ctx context.Context, db executor, p PendingSend) (bool, error) {
	body, err := p.encode()
	if err != nil {
		return false, err
	}
	var owner any
	if p.Owner.Kind != "" {
		data, err := json.Marshal(p.Owner)
		if err != nil {
			return false, err
		}
		owner = string(data)
	}
	r, err := db.ExecContext(ctx, "INSERT INTO pending("+columns+") VALUES(?,?,?,0,?,?,?,0) ON CONFLICT(random_id) DO NOTHING", p.RandomID, p.ChatID, p.TopicID, p.ArchiveID, string(body), owner)
	if err != nil {
		return false, err
	}
	n, err := r.RowsAffected()
	return n == 1, err
}

func (c *Client) Prepare(ctx context.Context, p PendingSend, media io.Reader) (int64, error) {
	if c.pending == nil || p.ChatID == 0 || p.Payload.Media != "" {
		return 0, errors.New("invalid Telegram pending request")
	}
	p.RandomID = randomID()
	if media != nil {
		name, err := c.stageMedia(ctx, p.RandomID, media, p.MediaLimit)
		if err != nil {
			return 0, err
		}
		p.Payload.Media = name
	}
	for {
		ok, err := insertPending(ctx, c.pending, p)
		if err != nil {
			// A commit error can be ambiguous. Startup removes unreferenced files.
			return 0, err
		}
		if ok {
			return p.RandomID, nil
		}
		next := randomID()
		if media != nil {
			dir := filepath.Join(c.Dir, "pending-media")
			if err := os.Link(filepath.Join(dir, p.Payload.Media), filepath.Join(dir, mediaName(next))); err != nil {
				return 0, err
			}
			d, err := os.Open(dir)
			if err != nil {
				return 0, err
			}
			err = d.Sync()
			d.Close()
			if err != nil {
				return 0, err
			}
			c.removeMedia(p.RandomID)
			p.Payload.Media = mediaName(next)
		}
		p.RandomID = next
	}
}

// A held row stays held. A detached row, including a parked duplicate,
// becomes due for local completion when a precise mapping arrives.
func (c *Client) Confirm(ctx context.Context, id int64, msg int) error {
	if id == 0 || msg <= 0 {
		return errors.New("invalid Telegram receipt")
	}
	tx, err := c.pending.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	r, err := tx.ExecContext(ctx, `UPDATE pending SET tg_msg_id=?,next_attempt=CASE WHEN next_attempt=0 THEN 0 ELSE 1 END WHERE random_id=? AND tg_msg_id=0`, msg, id)
	if err != nil {
		return err
	}
	n, err := r.RowsAffected()
	if err != nil {
		return err
	}
	if n == 0 {
		var current int
		err := tx.QueryRowContext(ctx, "SELECT tg_msg_id FROM pending WHERE random_id=?", id).Scan(&current)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		if current != msg {
			logger.Warn(fmt.Sprintf("Telegram conflicting receipt random_id=%d", id))
			return ErrConflict
		}
	}
	return tx.Commit()
}

var ErrConflict = errors.New("conflicting Telegram receipt")

func (c *Client) finish(ctx context.Context, id int64, msg int) error {
	if msg <= 0 {
		return errors.New("missing Telegram confirmation")
	}
	p, err := c.Pending(ctx, id)
	if err != nil {
		return err
	}
	if p.Owner.Kind == "busy" && p.MsgID == msg && p.NextAttempt != nil && *p.NextAttempt > 0 {
		// At startup the JSON card can already hold this exact receipt. Complete
		// it before sweeping the remote card and starting the recovery consumer.
		_, err := c.pending.ExecContext(ctx, "DELETE FROM pending WHERE random_id=? AND tg_msg_id=? AND next_attempt>0", id, msg)
		return err
	}
	if p.Owner.BatchID == 0 {
		return c.remove(ctx, id, msg)
	}
	tx, err := c.pending.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	r, err := tx.ExecContext(ctx, "UPDATE pending SET next_attempt=NULL WHERE random_id=? AND tg_msg_id=? AND next_attempt=0", id, msg)
	if err != nil {
		return err
	}
	if n, _ := r.RowsAffected(); n != 1 {
		return ErrConflict
	}
	_, err = tx.ExecContext(ctx, `DELETE FROM pending WHERE json_extract(owner,'$.BatchID')=? AND NOT EXISTS(
 SELECT 1 FROM pending WHERE json_extract(owner,'$.BatchID')=? AND (tg_msg_id=0 OR next_attempt IS NOT NULL))`, p.Owner.BatchID, p.Owner.BatchID)
	if err != nil {
		return err
	}
	return tx.Commit()
}

func (c *Client) remove(ctx context.Context, id int64, msg int) error {
	var media string
	err := c.pending.QueryRowContext(ctx, `DELETE FROM pending WHERE random_id=? AND tg_msg_id=? AND next_attempt=0 RETURNING coalesce(json_extract(payload,'$.Media'),'')`, id, msg).Scan(&media)
	if err == nil && media == mediaName(id) {
		c.removeMedia(id)
	}
	return err
}

func (c *Client) Finish(ctx context.Context, id int64, msg int) error { return c.finish(ctx, id, msg) }
func (c *Client) Abort(ctx context.Context, id int64) error           { return c.remove(ctx, id, 0) }

// Retry releases a held result after business storage or dispatch failed.
func (c *Client) Retry(ctx context.Context, id int64) error {
	_, err := c.pending.ExecContext(ctx, `UPDATE pending SET next_attempt=? WHERE random_id=? AND next_attempt=0`, time.Now().Add(time.Second).UnixMilli(), id)
	return err
}

func (c *Client) Park(ctx context.Context, id int64) error {
	_, err := c.pending.ExecContext(ctx, `UPDATE pending SET next_attempt=NULL,owner=json_set(owner,'$.Superseded',json('true')) WHERE random_id=? AND tg_msg_id=0`, id)
	return err
}

func NetworkRetryBackoff(attempt int) time.Duration {
	if attempt >= 6 {
		return 30 * time.Second
	}
	return time.Second << max(0, attempt-1)
}

// ClaimFloat consumes the marker on the same confirmed row so a delayed
// archive write cannot repeatedly move a newer status card.
func (c *Client) ClaimFloat(ctx context.Context, p PendingSend) (bool, error) {
	r, err := c.pending.ExecContext(ctx, `UPDATE pending SET payload=json_set(payload,'$.NoFloat',json('true'))
 WHERE random_id=? AND tg_msg_id=? AND tg_msg_id>0 AND next_attempt=0 AND coalesce(json_extract(payload,'$.NoFloat'),0)=0`, p.RandomID, p.MsgID)
	if err != nil {
		return false, err
	}
	n, err := r.RowsAffected()
	return n == 1, err
}

func (c *Client) CheckClaim(ctx context.Context, id int64) error {
	var held bool
	if err := c.pending.QueryRowContext(ctx, `SELECT coalesce(next_attempt=0 AND tg_msg_id=0,0) FROM pending WHERE random_id=?`, id).Scan(&held); err != nil {
		return err
	}
	if !held {
		return &PendingError{id}
	}
	return nil
}

func receipt(p PendingSend, u tg.UpdatesClass) int {
	var updates []tg.UpdateClass
	switch v := u.(type) {
	case *tg.UpdateShortSentMessage:
		return v.ID
	case *tg.Updates:
		updates = v.Updates
	case *tg.UpdatesCombined:
		updates = v.Updates
	}
	var match, mapped int
	for _, update := range updates {
		var m tg.MessageClass
		switch v := update.(type) {
		case *tg.UpdateMessageID:
			if v.RandomID == p.RandomID {
				if v.ID <= 0 || mapped != 0 && mapped != v.ID {
					return 0
				}
				mapped = v.ID
			}
			continue
		case *tg.UpdateNewMessage:
			m = v.Message
		case *tg.UpdateNewChannelMessage:
			m = v.Message
		default:
			continue
		}
		msg, ok := m.(*tg.Message)
		if !ok || !msg.Out || msg.ID <= 0 || ChatID(msg.PeerID) != p.ChatID {
			continue
		}
		var reply, top int
		if h, ok := msg.ReplyTo.(*tg.MessageReplyHeader); ok {
			reply, top = h.ReplyToMsgID, h.ReplyToTopID
			if (h.ForumTopic || p.TopicID > 0 && reply == p.TopicID) && top == 0 {
				top = reply
			}
		}
		want := p.Payload.ReplyID
		if want == 0 {
			want = p.TopicID
		}
		if reply != want || top != p.TopicID {
			continue
		}
		if match != 0 {
			match = -1
		} else {
			match = msg.ID
		}
	}
	if mapped != 0 {
		return mapped
	}
	return max(match, 0)
}

var ErrLegacyPageLimit = errors.New("legacy page limit exceeded")

// A reflow of a rejected rich page can reuse the reservation on its first replacement.
type LegacyLimitError struct{ ArchiveID int64 }

func (e *LegacyLimitError) Error() string { return ErrLegacyPageLimit.Error() }
func (e *LegacyLimitError) Unwrap() error { return ErrLegacyPageLimit }

var ErrRejected = errors.New("Telegram request rejected")

func ContentRejected(err error) bool {
	return tgerr.Is(err, "MESSAGE_TOO_LONG", "ENTITIES_TOO_LONG", "ENTITY_BOUNDS_INVALID", "MESSAGE_EMPTY", "RICH_MESSAGE_INVALID", "RICH_MESSAGE_CONTENT_REQUIRED")
}

// release checks the latest confirmation and relinquishes the claim atomically.
// A matching confirmation retains the claim for completion by the caller.
func (c *Client) release(ctx context.Context, p PendingSend, cause error, replay bool) (int, error) {
	pending := &PendingError{p.RandomID}
	tx, err := c.pending.BeginTx(ctx, nil)
	if err != nil {
		return 0, pending
	}
	defer tx.Rollback()
	current, err := scanPending(tx.QueryRowContext(ctx, "SELECT "+columns+" FROM pending WHERE random_id=?", p.RandomID))
	if err != nil || current.NextAttempt == nil || *current.NextAttempt != 0 || current.Owner.Superseded {
		return 0, pending
	}
	if current.MsgID > 0 {
		return current.MsgID, nil
	}
	var due any
	if !tgerr.Is(cause, "RANDOM_ID_DUPLICATE") {
		rpc, ok := tgerr.As(cause)
		rejected := errors.Is(cause, ErrRejected) || errors.Is(cause, ErrLegacyPageLimit) || errors.Is(cause, errInvalidPeer) || ok && rpc.IsCodeOneOf(400, 401, 403)
		if !replay && rejected {
			reject := "DELETE FROM pending WHERE random_id=? AND tg_msg_id=0 AND next_attempt=0"
			if p.Owner.BatchID != 0 {
				// Only a definitively rejected, unsent suffix may be rebuilt.
				reject = "UPDATE pending SET next_attempt=-1 WHERE json_extract(owner,'$.BatchID')=? AND tg_msg_id=0 AND next_attempt=0 AND coalesce(json_extract(owner,'$.Page'),0)>=?"
			}
			args := []any{p.RandomID}
			if p.Owner.BatchID != 0 {
				args = []any{p.Owner.BatchID, p.Owner.Page}
			}
			if _, err := tx.ExecContext(ctx, reject, args...); err != nil || tx.Commit() != nil {
				return 0, pending
			}
			if p.Payload.Media != "" {
				c.removeMedia(p.RandomID)
			}
			if ok && (ContentRejected(cause) || rpc.IsOneOf("CHAT_WRITE_FORBIDDEN", "USER_IS_BLOCKED", "CHANNEL_PRIVATE", "CHAT_ADMIN_REQUIRED", "PEER_ID_INVALID", "MESSAGE_ID_INVALID", "TOPIC_CLOSED", "TOPIC_DELETED")) {
				return 0, tgerr.New(rpc.Code, rpc.Type)
			}
			if errors.Is(cause, ErrLegacyPageLimit) {
				return 0, &LegacyLimitError{ArchiveID: p.ArchiveID}
			}
			return 0, ErrRejected
		}
		current.attempts = min(current.attempts+1, 6)
		delay := NetworkRetryBackoff(current.attempts)
		if wait, ok := tgerr.AsFloodWait(cause); ok {
			delay = max(delay, wait)
		}
		due = time.Now().Add(delay).UnixMilli() + 1
	}
	data, err := current.encode()
	if err != nil {
		return 0, pending
	}
	_, err = tx.ExecContext(ctx, "UPDATE pending SET next_attempt=?, payload=? WHERE random_id=? AND tg_msg_id=0 AND next_attempt=0", due, string(data), p.RandomID)
	if err != nil || tx.Commit() != nil {
		logger.Warn("Telegram pending release failed")
	}
	return 0, pending
}

func (c *Client) SendPrepared(ctx context.Context, id int64) (int, error) {
	return c.sendPrepared(ctx, id, false)
}

func (c *Client) sendPrepared(ctx context.Context, id int64, replay bool) (int, error) {
	// The RPC deadline must not prevent recording a receipt or releasing a claim.
	store := context.WithoutCancel(ctx)
	for {
		p, err := c.Pending(store, id)
		if err != nil {
			logger.Warn(fmt.Sprintf("Telegram pending read failed random_id=%d", id))
			_ = c.Retry(store, id)
			return 0, &PendingError{id}
		}
		if p.NextAttempt == nil || *p.NextAttempt != 0 {
			return 0, &PendingError{id}
		}
		if p.MsgID > 0 {
			return p.MsgID, nil
		}
		if p.Owner.Superseded {
			_ = c.Park(store, id)
			return 0, &PendingError{id}
		}
		u, sendErr := c.sendOnce(ctx, p)
		msg := receipt(p, u)
		if msg > 0 {
			err = c.Confirm(store, id, msg)
			if err != nil {
				logger.Warn(fmt.Sprintf("Telegram confirmation failed random_id=%d", id))
				if errors.Is(err, ErrConflict) {
					_, _ = c.pending.ExecContext(store, "UPDATE pending SET next_attempt=NULL WHERE random_id=? AND next_attempt=0", id)
				} else {
					_ = c.Retry(store, id)
				}
			}
		}
		if u != nil && c.OnSentUpdates != nil {
			c.OnSentUpdates(u)
		}
		if msg > 0 {
			if err != nil {
				return 0, &PendingError{id}
			}
			if err = c.claimedResult(store, id, msg); err != nil {
				if !errors.Is(err, sql.ErrNoRows) {
					_ = c.Retry(store, id)
				}
				return 0, &PendingError{id}
			}
			return msg, nil
		}
		method := "messages.sendMessage"
		if p.Payload.Media != "" {
			method = "messages.sendMedia"
		}
		if wait, ok := tgerr.AsFloodWait(sendErr); ok {
			until := time.Now().Add(wait)
			if c.OnFlood != nil {
				c.OnFlood(p.ChatID, until)
			}
			logger.Warn(fmt.Sprintf("%s chat=%d random_id=%d category=flood wait=%d", method, p.ChatID, id, int(wait.Seconds())))
			if !replay && WaitUntil(ctx, until) == nil {
				continue
			}
		}
		if !replay && p.Payload.Rich && ContentRejected(sendErr) && p.Payload.LegacyHTML != "" {
			if utf8.RuneCountInString(p.Payload.LegacyHTML) > 4096 {
				sendErr = ErrLegacyPageLimit
			} else {
				p.Payload.Text, p.Payload.LegacyHTML = p.Payload.LegacyHTML, ""
				p.Payload.Rich, p.Payload.HTML = false, true
				data, e := p.encode()
				if e == nil {
					r, e := c.pending.ExecContext(store, "UPDATE pending SET payload=? WHERE random_id=? AND tg_msg_id=0 AND next_attempt=0", string(data), id)
					if e == nil {
						if n, _ := r.RowsAffected(); n == 1 {
							continue
						}
					}
				}
				sendErr = ErrRejected
			}
		}
		msg, err = c.release(store, p, sendErr, replay)
		if err != nil {
			logger.Warn(fmt.Sprintf("%s chat=%d random_id=%d category=%s", method, p.ChatID, id, ErrorCategory(sendErr)))
		}
		return msg, err
	}
}

func (c *Client) claimedResult(ctx context.Context, id int64, msg int) error {
	var ok int
	return c.pending.QueryRowContext(ctx, "SELECT 1 FROM pending WHERE random_id=? AND tg_msg_id=? AND next_attempt=0 AND coalesce(json_extract(owner,'$.Superseded'),0)=0", id, msg).Scan(&ok)
}

// RunRecovery has a single consumer. It never waits inside a database
// transaction or a message FIFO. Completion may be retried after a crash.
func (c *Client) RunRecovery(ctx context.Context, complete func(context.Context, PendingSend) error) {
	ticker := time.NewTicker(200 * time.Millisecond)
	defer ticker.Stop()
	for ctx.Err() == nil {
		var id int64
		err := c.pending.QueryRowContext(ctx, `UPDATE pending SET next_attempt=0 WHERE random_id=(
   SELECT random_id FROM pending WHERE next_attempt>0 AND next_attempt<=? ORDER BY next_attempt LIMIT 1)
   AND next_attempt>0 RETURNING random_id`, time.Now().UnixMilli()).Scan(&id)
		if err != nil {
			if !errors.Is(err, sql.ErrNoRows) && ctx.Err() == nil {
				logger.Warn("Telegram pending claim failed")
			}
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				continue
			}
		}
		msg, err := c.sendPrepared(ctx, id, true)
		if err != nil {
			continue
		}
		p, err := c.Pending(ctx, id)
		if err == nil {
			err = complete(ctx, p)
		}
		if err == nil {
			err = c.finish(ctx, id, msg)
		}
		if err != nil {
			logger.Warn(fmt.Sprintf("Telegram pending completion deferred random_id=%d", id))
			_ = c.Retry(context.WithoutCancel(ctx), id)
		}
	}
}

// SameStream identifies a logical bubble independently of pagination.
func (p PendingSend) SameStream(q PendingSend) bool {
	a, b := p.Owner, q.Owner
	return p.ChatID == q.ChatID && p.TopicID == q.TopicID && a.SessionID == b.SessionID && a.TurnID == b.TurnID && a.PromptID == b.PromptID && a.MessageID == b.MessageID
}

// PrepareFinal atomically retires the missing preview and reserves the entire
// suffix. An existing batch is owned by its original sender or by recovery.
func (c *Client) PrepareFinal(ctx context.Context, previewID int64, pages []PendingSend) ([]int64, error) {
	tx, err := c.pending.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	var first PendingSend
	var superseded bool
	if len(pages) > 0 {
		first = pages[0]
	}
	if previewID != 0 {
		old, err := scanPending(tx.QueryRowContext(ctx, "SELECT "+columns+" FROM pending WHERE random_id=?", previewID))
		if err != nil {
			return nil, err
		}
		if old.Owner.Kind != "preview" || len(pages) > 0 && (!first.SameStream(old) || first.Owner.Page != old.Owner.Page) {
			return nil, ErrConflict
		}
		superseded = old.Owner.Superseded
		if !superseded {
			if old.MsgID != 0 {
				return nil, ErrConflict
			}
			if _, err := tx.ExecContext(ctx, "UPDATE pending SET next_attempt=NULL, owner=json_set(owner,'$.Superseded',json('true')) WHERE random_id=?", previewID); err != nil {
				return nil, err
			}
		}
	}
	if len(pages) == 0 {
		return nil, tx.Commit()
	}
	if first.ChatID == 0 || first.Owner.Kind != "final" {
		return nil, ErrRejected
	}
	batch := randomID()
	rows, err := tx.QueryContext(ctx, "SELECT "+columns+" FROM pending WHERE chat_id=? AND topic_id=? AND json_extract(owner,'$.Kind')='final' ORDER BY coalesce(json_extract(owner,'$.Page'),0)", first.ChatID, first.TopicID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var rejected bool
	for rows.Next() {
		p, err := scanPending(rows)
		if err != nil {
			return nil, err
		}
		if !p.SameStream(first) {
			continue
		}
		batch, previewID = p.Owner.BatchID, p.Owner.PreviewID
		if p.Owner.Page < first.Owner.Page {
			continue
		}
		if p.NextAttempt != nil && *p.NextAttempt == -1 && p.Owner.Page == first.Owner.Page {
			rejected = true
		}
		if !rejected || p.MsgID != 0 || p.NextAttempt == nil || *p.NextAttempt > 0 {
			return nil, &PendingError{p.RandomID}
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if superseded && !rejected {
		return nil, &PendingError{RandomID: previewID}
	}
	if rejected {
		if _, err := tx.ExecContext(ctx, "DELETE FROM pending WHERE json_extract(owner,'$.BatchID')=? AND coalesce(json_extract(owner,'$.Page'),0)>=? AND tg_msg_id=0 AND next_attempt IN (0,-1)", batch, first.Owner.Page); err != nil {
			return nil, err
		}
	}
	ids := make([]int64, len(pages))
	for i, p := range pages {
		if !p.SameStream(first) || p.Owner.Page != first.Owner.Page+i || p.Owner.Kind != "final" || p.Payload.Media != "" {
			return nil, ErrConflict
		}
		p.Owner.PreviewID, p.Owner.BatchID = previewID, batch
		for {
			p.RandomID = randomID()
			ok, err := insertPending(ctx, tx, p)
			if err != nil {
				return nil, err
			}
			if ok {
				ids[i] = p.RandomID
				break
			}
		}
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return ids, nil
}

func (c *Client) PreviewReady(ctx context.Context, id int64) (bool, error) {
	var ready bool
	err := c.pending.QueryRowContext(ctx, "SELECT NOT EXISTS(SELECT 1 FROM pending WHERE json_extract(owner,'$.PreviewID')=?)", id).Scan(&ready)
	return ready, err
}
