package handlers

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Seraphli/tg-cli/internal/injector"
	"github.com/Seraphli/tg-cli/internal/telegram"
	"github.com/Seraphli/tg-cli/internal/tgfake"
	"github.com/gotd/td/bin"
	"github.com/gotd/td/tg"
)

// paste is what the recording pane of mediaEnv holds for one bracketed paste; ctrlU for the clear that opens an injection.
func paste(text string) string { return "^[[200~" + text + "^[[201~" }

const ctrlU = "^U"

// eventually polls cond every 50 ms for up to 20 s and reports whether it held.
func eventually(cond func() bool) bool {
	for deadline := time.Now().Add(20 * time.Second); time.Now().Before(deadline); time.Sleep(50 * time.Millisecond) {
		if cond() {
			return true
		}
	}
	return false
}

// mediaEnv is a topicRootEnv whose pane records every byte it receives in rec (ESC as ^[, a bracketed paste as
// ^[[200~...^[[201~, Ctrl-U as ^U, Enter as a newline) and shows them after a "❯ " prompt that comes back after every Enter,
// without echo or line buffering, so the pane scan of SafeInjectText confirms the first paste of every injection as it does
// on a real prompt. Its fake Telegram RPC serves one file per file id whose body holds the id; uploads go to a temp dir and the
// retry waits are 10 ms.
type mediaEnv struct {
	*topicRootEnv
	rec string
}

// newMediaEnv builds the env; getFile may answer a getFile request itself (nil: the normal answer), to delay or drop it.
func newMediaEnv(t *testing.T, getFile func(id string) *tgfake.Reply) *mediaEnv {
	t.Helper()
	e := &mediaEnv{topicRootEnv: newTopicRootEnv(t), rec: filepath.Join(t.TempDir(), "rec")}
	origDir, origBackoff := uploadsDir, downloadBackoff
	uploadsDir, downloadBackoff = t.TempDir(), []time.Duration{10 * time.Millisecond, 10 * time.Millisecond, 10 * time.Millisecond}
	t.Cleanup(func() { uploadsDir, downloadBackoff = origDir, origBackoff })
	e.s.On("getFile", func(p map[string]interface{}) tgfake.Reply {
		id := p["file_id"].(string)
		if r := getFile(id); r != nil {
			return *r
		}
		return tgfake.Reply{Result: &tg.UploadFile{Bytes: []byte(id)}}
	})
	recorder := fmt.Sprintf(`printf '\033[?2004h'; stty -icanon -echo; cat -v | tee %s | perl -e '$|=1; print "❯ "; while (sysread(STDIN, $c, 1)) { print $c; print "❯ " if $c eq "\n" }'`, e.rec)
	if err := injector.SendKeys(injector.TmuxTarget{PaneID: e.pane}, recorder, "Enter"); err != nil {
		t.Fatalf("start recorder: %v", err)
	}
	if !eventually(func() bool { _, err := os.Stat(e.rec); return err == nil }) {
		t.Fatal("the recorder did not start")
	}
	return e
}

// expectPasted waits until the pane has received exactly want.
func (e *mediaEnv) expectPasted(t *testing.T, want string) {
	t.Helper()
	var got string
	if !eventually(func() bool { b, _ := os.ReadFile(e.rec); got = string(b); return got == want }) {
		t.Fatalf("the pane received %q, want %q", got, want)
	}
}

// calls returns the requests the bot made to one Telegram RPC method, in order.
func (e *mediaEnv) calls(method string) []tgfake.Call {
	var out []tgfake.Call
	for _, c := range e.s.Calls() {
		if c.Method == method {
			out = append(out, c)
		}
	}
	return out
}

// saved is the path of the downloaded file whose body holds id.
func saved(t *testing.T, id string) string {
	t.Helper()
	var path string
	if !eventually(func() bool {
		files, _ := filepath.Glob(filepath.Join(uploadsDir, "*"))
		for _, f := range files {
			if body, _ := os.ReadFile(f); string(body) == id {
				path = f
			}
		}
		return path != ""
	}) {
		t.Fatalf("no downloaded file holds %s", id)
	}
	return path
}

// buttons returns the callback_data of the inline buttons of a request.
func buttons(t *testing.T, c tgfake.Call) []string {
	t.Helper()
	raw, _ := json.Marshal(c.Params["reply_markup"])
	var markup struct {
		InlineKeyboard [][]struct {
			CallbackData string `json:"callback_data"`
		} `json:"inline_keyboard"`
	}
	if err := json.Unmarshal([]byte(raw), &markup); err != nil {
		t.Fatalf("decode reply_markup %q: %v", raw, err)
	}
	var out []string
	for _, row := range markup.InlineKeyboard {
		for _, b := range row {
			out = append(out, b.CallbackData)
		}
	}
	return out
}

// photoMsg is a photo message typed in the bound topic; its file id is its message id; albumID "" means no album.
func photoMsg(id int, albumID, caption string) *tg.Message {
	m := topicRootMsg(id, "")
	m.Message = caption
	m.Media = &tg.MessageMediaPhoto{Photo: &tg.Photo{ID: int64(id), DCID: 2, Sizes: []tg.PhotoSizeClass{&tg.PhotoSize{Type: "x", W: 640, H: 640}}}}
	return m
}

// TestAlbum_TwoPicturesOneMessageInIdOrder is the 2026-11-23 incident: the two pictures of an album reach the bot in the
// wrong order and the lower message id downloads last. The agent must get both pictures, then the caption, as ONE message
// in message id order.
func TestAlbum_TwoPicturesOneMessageInIdOrder(t *testing.T) {
	e := newMediaEnv(t, func(string) *tgfake.Reply { return nil })
	b := e.bs.Bot
	next := b.Client.Invoker()
	var first, reaction atomic.Int32
	b.Client = tg.NewClient(handlerRPC(func(in bin.Encoder, out bin.Decoder) error {
		switch q := in.(type) {
		case *tg.UploadGetFileRequest:
			id := q.Location.(*tg.InputPhotoFileLocation).ID
			if id == 581448 && first.Add(1) == 1 {
				return io.ErrUnexpectedEOF
			}
			out.(*tg.UploadFileBox).File = &tg.UploadFile{Bytes: []byte(fmt.Sprintf("%d", id))}
			return nil
		case *tg.MessagesSendReactionRequest:
			reaction.Store(int32(q.MsgID))
		}
		return next.Invoke(t.Context(), in, out)
	}))
	for _, id := range []int{581449, 581448} {
		m := telegram.MessageAt(forumChat.ID, id)
		m.GroupedID = 7
		m.ReplyTo = &tg.MessageReplyHeader{ForumTopic: true, ReplyToMsgID: 12}
		if id == 581448 {
			m.Message = "what is wrong here"
		}
		m.Media = &tg.MessageMediaPhoto{Photo: &tg.Photo{ID: int64(id), DCID: 2, Sizes: []tg.PhotoSizeClass{&tg.PhotoSize{Type: "x", W: 500, H: 500}}}}
		ref, _, _, err := mediaFile(m)
		if err != nil {
			t.Fatal(err)
		}
		if err = collectMedia(e.bs, mediaItem{ctx: &incoming{bot: b, msg: m, chatID: forumChat.ID, topicID: 12}, fileID: ref, fileName: fmt.Sprint(id)}); err != nil {
			t.Fatal(err)
		}
	}
	paths := []string{filepath.Join(uploadsDir, "581448"), filepath.Join(uploadsDir, "581449")}
	want := ctrlU + paste(paths[0]) + paste(" "+paths[1]) + paste("\nwhat is wrong here") + "\n"
	var got string
	if !eventually(func() bool { b, _ := os.ReadFile(e.rec); got = string(b); return strings.HasSuffix(got, "^[[201~\n") }) || got != want {
		t.Fatalf("the pane received %q, want %q", got, want)
	}
	for _, path := range paths {
		if got, err := os.ReadFile(path); err != nil || string(got) != filepath.Base(path) {
			t.Fatal("incomplete download")
		}
	}
	if first.Load() < 2 || reaction.Load() != 581448 || len(e.calls("sendMessage")) != 0 {
		t.Fatal("incorrect retry or reaction target")
	}
}

// TestDownloadRetry_GetFileEOFThenPictureAndCaptionInjected is the 2026-11-03 incident: getFile of a picture with a caption
// ends in EOF once. The download is tried again, the agent gets the picture and the caption, and no failure is reported.
func TestDownloadRetry_GetFileEOFThenPictureAndCaptionInjected(t *testing.T) {
	var tries atomic.Int32
	e := newMediaEnv(t, func(string) *tgfake.Reply {
		if tries.Add(1) == 1 {
			return &tgfake.Reply{Drop: true}
		}
		return nil
	})
	tgfake.Deliver(e.bot, photoMsg(546771, "", "what is wrong here"))
	e.expectPasted(t, ctrlU+paste(saved(t, "546771"))+paste("\nwhat is wrong here")+"\n")
	if n := len(e.calls("sendMessage")); n != 0 {
		t.Errorf("the bot sent %d replies, want none", n)
	}
}

// TestRetryButton_ThirdFailureThenTapInjectsFile: the network stays down for all four tries. The caption still reaches
// the agent with a line for the failed picture, the bot replies with ONE retry button, and after the network is back a tap
// downloads the picture again, injects it, and edits the reply so that it has no button.
func TestRetryButton_ThirdFailureThenTapInjectsFile(t *testing.T) {
	var down atomic.Bool
	down.Store(true)
	e := newMediaEnv(t, func(string) *tgfake.Reply {
		if down.Load() {
			return &tgfake.Reply{Drop: true}
		}
		return nil
	})
	tgfake.Deliver(e.bot, photoMsg(546771, "", "what is wrong here"))
	first := ctrlU + paste("what is wrong here\n[download failed] photo: transport") + "\n"
	e.expectPasted(t, first)
	replies := e.calls("sendMessage")
	if len(replies) != 1 || len(buttons(t, replies[0])) != 1 {
		t.Fatalf("the bot sent %d replies, want one with exactly one button", len(replies))
	}
	down.Store(false)
	e.s.On("getMessages", func(map[string]any) tgfake.Reply {
		return tgfake.Messages(tgfake.Text(forumChat.ID, 9001, 12, "✅ Download retry:\n• photo: sent to the session"))
	})
	reply := tgfake.Text(forumChat.ID, 9001, 12, replies[0].Params["text"].(string))
	click(e.bs, reply, buttons(t, replies[0])[0])
	e.expectPasted(t, first+ctrlU+paste(saved(t, "546771"))+paste("\n[failed to download earlier, retried now] photo")+"\n")
	if edits := e.calls("editMessageText"); len(edits) != 1 || len(buttons(t, edits[0])) != 0 {
		t.Errorf("the reply was edited %d times, want once and without a button", len(edits))
	}
}
