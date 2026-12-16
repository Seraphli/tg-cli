package telegram

import (
	"context"
	"errors"
	"fmt"
	"io"
	"mime"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"

	"github.com/Seraphli/tg-cli/internal/logger"
	"github.com/gotd/td/bin"
	"github.com/gotd/td/fileid"
	gotd "github.com/gotd/td/telegram"
	"github.com/gotd/td/telegram/downloader"
	"github.com/gotd/td/telegram/uploader"
	"github.com/gotd/td/tg"
	"github.com/gotd/td/tgerr"
)

func mediaName(id int64) string { return strconv.FormatInt(id, 10) + ".media" }

func (c *Client) stageMedia(ctx context.Context, id int64, src io.Reader, limit int64) (string, error) {
	if limit <= 0 || limit > 50<<20 {
		return "", errors.New("invalid Telegram media limit")
	}
	dir := filepath.Join(c.Dir, "pending-media")
	f, err := os.CreateTemp(dir, ".stage-")
	if err != nil {
		return "", err
	}
	defer os.Remove(f.Name())
	defer f.Close()
	reader := io.LimitReader(src, limit+1)
	var n int64
	for n <= limit {
		if err := ctx.Err(); err != nil {
			return "", err
		}
		written, err := io.CopyN(f, reader, 256<<10)
		n += written
		if err == io.EOF {
			break
		}
		if err != nil {
			return "", err
		}
	}
	if n > limit {
		return "", errors.New("Telegram media too large")
	}
	if err := f.Sync(); err != nil {
		return "", err
	}
	if err := f.Close(); err != nil {
		return "", err
	}
	name := mediaName(id)
	path := filepath.Join(dir, name)
	d, err := os.Open(dir)
	if err != nil {
		return "", err
	}
	defer d.Close()
	if err := os.Link(f.Name(), path); err != nil {
		return "", err
	}
	if err := d.Sync(); err != nil {
		os.Remove(path)
		return "", err
	}
	return name, nil
}

func (c *Client) openMedia(p PendingSend) (file *os.File, err error) {
	defer func() {
		if err != nil {
			logger.Warn(fmt.Sprintf("Telegram media unavailable random_id=%d", p.RandomID))
		}
	}()
	if p.Payload.Media != mediaName(p.RandomID) {
		return nil, errors.New("invalid Telegram media path")
	}
	path := filepath.Join(c.Dir, "pending-media", p.Payload.Media)
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, err
	}
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() {
		f.Close()
		return nil, errors.New("invalid Telegram media file")
	}
	return f, nil
}

func (c *Client) removeMedia(id int64) {
	if err := os.Remove(filepath.Join(c.Dir, "pending-media", mediaName(id))); err != nil && !os.IsNotExist(err) {
		logger.Warn(fmt.Sprintf("Telegram media cleanup failed random_id=%d", id))
	}
}

// Run only under the identity lock, before accepting requests.
func (c *Client) cleanMedia(ctx context.Context) error {
	dir := filepath.Join(c.Dir, "pending-media")
	if err := os.Mkdir(dir, 0700); err != nil && !os.IsExist(err) {
		return err
	}
	info, err := os.Lstat(dir)
	if err != nil || !info.IsDir() {
		return errors.New("invalid Telegram media directory")
	}
	if err := os.Chmod(dir, 0700); err != nil {
		return err
	}
	files, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	var orphaned []string
	for _, f := range files {
		name := f.Name()
		if !f.Type().IsRegular() {
			logger.Warn("Unexpected Telegram media entry")
			continue
		}
		if suffix, ok := strings.CutPrefix(name, ".stage-"); ok {
			if _, err := strconv.ParseUint(suffix, 10, 32); err != nil {
				continue
			}
		} else {
			id, err := strconv.ParseInt(strings.TrimSuffix(name, ".media"), 10, 64)
			if err != nil || id == 0 || name != mediaName(id) {
				continue
			}
			var exists bool
			if err := c.pending.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM pending WHERE random_id=?)`, id).Scan(&exists); err != nil {
				return err
			}
			if exists {
				continue
			}
		}
		orphaned = append(orphaned, name)
	}
	for _, name := range orphaned {
		if err := os.Remove(filepath.Join(dir, name)); err != nil {
			return err
		}
	}
	return nil
}

func (c *Client) upload(ctx context.Context, p PendingSend) (tg.InputMediaClass, error) {
	f, err := c.openMedia(p)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return nil, err
	}
	name := p.Payload.FileName
	file, err := uploader.NewUploader(c.Client).Upload(ctx, uploader.NewUpload(name, f, info.Size()))
	if err != nil {
		return nil, err
	}
	if p.Payload.Photo {
		return &tg.InputMediaUploadedPhoto{File: file}, nil
	}
	if p.Payload.Voice {
		return &tg.InputMediaUploadedDocument{File: file, MimeType: "audio/ogg", Attributes: []tg.DocumentAttributeClass{&tg.DocumentAttributeAudio{Voice: true, Duration: 1}}}, nil
	}
	typ := mime.TypeByExtension(filepath.Ext(name))
	if typ == "" {
		typ = "application/octet-stream"
	}
	return &tg.InputMediaUploadedDocument{File: file, MimeType: typ, Attributes: []tg.DocumentAttributeClass{&tg.DocumentAttributeFilename{FileName: name}}}, nil
}

func (c *Client) Download(ctx context.Context, id fileid.FileID, dst io.Writer) error {
	loc, ok := id.AsInputFileLocation()
	if !ok {
		return ErrRejected
	}
	dc := c.Client.Invoker()
	if c.Native != nil {
		var err error
		dc, err = c.Native.FileDC(ctx, id.DC)
		if err != nil {
			return err
		}
	}
	// The media handler owns the retry budget. Stop the current stream at
	// its first failed part and preserve the original RPC or transport error.
	attempt, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	once := gotd.InvokeFunc(func(ctx context.Context, in bin.Encoder, out bin.Decoder) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		err := dc.Invoke(ctx, in, out)
		if err != nil {
			cancel(err)
		}
		return err
	})
	var download *downloader.Builder
	if c.Native != nil {
		download = c.Native.DownloadVia(once, loc)
	} else {
		download = downloader.NewDownloader().Download(tg.NewClient(once), loc)
	}
	_, err := download.Stream(attempt, dst)
	if cause := context.Cause(attempt); cause != nil {
		return cause
	}
	return err
}

func MediaID(m *tg.Message) (fileid.FileID, error) {
	switch media := m.Media.(type) {
	case *tg.MessageMediaDocument:
		if doc, ok := media.Document.(*tg.Document); ok {
			return fileid.FromDocument(doc), nil
		}
	case *tg.MessageMediaPhoto:
		if photo, ok := media.Photo.(*tg.Photo); ok {
			var largest int
			var thumb string
			for _, s := range photo.Sizes {
				var area int
				switch v := s.(type) {
				case *tg.PhotoSize:
					area = v.W * v.H
				case *tg.PhotoSizeProgressive:
					area = v.W * v.H
				}
				if area > largest && len(s.GetType()) == 1 {
					largest, thumb = area, s.GetType()
				}
			}
			if thumb != "" {
				return fileid.FromPhoto(photo, rune(thumb[0])), nil
			}
		}
	}
	return fileid.FileID{}, ErrMessageMissing
}

// DownloadTo publishes only a complete file. Refresh once at the original coordinates.
func (c *Client) DownloadTo(ctx context.Context, id fileid.FileID, chatID int64, msgID int, path string) error {
	f, err := os.CreateTemp(filepath.Dir(path), ".download-")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	defer f.Close()
	err = c.Download(ctx, id, f)
	if tgerr.Is(err, "FILE_REFERENCE_EXPIRED", "FILE_REFERENCE_INVALID", "FILE_REFERENCE_EMPTY") && chatID != 0 && msgID > 0 {
		m, e := c.ReadMessage(ctx, chatID, msgID, 0)
		if e != nil {
			return e
		}
		fresh, e := MediaID(m)
		if e != nil || fresh.ID != id.ID || fresh.Type != id.Type {
			return ErrMessageMissing
		}
		if e = f.Truncate(0); e != nil {
			return e
		}
		if _, e = f.Seek(0, io.SeekStart); e != nil {
			return e
		}
		err = c.Download(ctx, fresh, f)
	}
	if err != nil {
		return err
	}
	if err = f.Close(); err != nil {
		return err
	}
	return os.Rename(f.Name(), path)
}
