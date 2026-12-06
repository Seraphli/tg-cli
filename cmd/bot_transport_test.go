package cmd

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/Seraphli/tg-cli/internal/logger"
)

const receiptTestToken = "123456:receipt-test-token"

func initTelegramReceiptLog(t *testing.T) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "bot.log")
	logger.Init(path, true)
	t.Cleanup(func() { logger.Init("", false) })
	return path
}

func telegramReceiptLines(t *testing.T, path string) []string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		t.Fatal(err)
	}
	var lines []string
	for _, line := range strings.Split(string(data), "\n") {
		if _, receipt, ok := strings.Cut(line, "[DEBUG] TG API: "); ok {
			lines = append(lines, receipt)
		}
	}
	return lines
}

func assertTelegramReceipt(t *testing.T, path, want string) string {
	t.Helper()
	lines := telegramReceiptLines(t, path)
	if len(lines) != 1 {
		t.Fatalf("got %d receipts, want one: %q", len(lines), lines)
	}
	var gotObject, wantObject map[string]json.RawMessage
	if err := json.Unmarshal([]byte(lines[0]), &gotObject); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal([]byte(want), &wantObject); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(gotObject, wantObject) {
		t.Fatalf("receipt = %s, want %s", lines[0], want)
	}
	return lines[0]
}

func TestTelegramDebugRoundTripperHTTP(t *testing.T) {
	for _, tc := range []struct {
		name     string
		method   string
		status   int
		response string
		fields   string
	}{
		{
			"rich_message", "sendRichMessage", http.StatusOK,
			`{"ok":true,"result":{"message_id":4242,"rich_message":{"blocks":[{"type":"paragraph","text":"hello"}]},"reply_markup":{"inline_keyboard":[[{"text":"Continue","callback_data":"next"}]]}}}`,
			`"ok":true,"result":{"message_id":4242,"rich_message":{"blocks":[{"type":"paragraph","text":"hello"}]},"reply_markup":{"inline_keyboard":[[{"text":"Continue","callback_data":"next"}]]}}`,
		},
		{
			"flood_wait", "editMessageText", http.StatusTooManyRequests,
			`{"ok":false,"error_code":429,"description":"Too Many Requests: retry after 1","parameters":{"retry_after":1}}`,
			`"ok":false,"error_code":429,"description":"Too Many Requests: retry after 1","parameters":{"retry_after":1}`,
		},
		{"non_json", "sendMessage", http.StatusBadGateway, "<html>Bad Gateway</html>", `"invalid_json":true`},
		{"delete_result", "deleteMessage", http.StatusOK, `{"ok":true,"result":true}`, `"ok":true,"result":true`},
		{
			"echoed_token", "sendMessage", http.StatusBadRequest,
			`{"ok":false,"error_code":400,"description":"Bot ` + receiptTestToken + ` failed"}`,
			`"ok":false,"error_code":400,"description":"Bot [redacted] failed"`,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			logPath := initTelegramReceiptLog(t)
			const request = `{"chat_id":"999","text":"hello\nworld"}`
			calls := make(chan string, 4)
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				body, _ := io.ReadAll(r.Body)
				calls <- string(body)
				w.Header().Set("X-Response-Marker", "header-should-stay-out-of-log")
				w.WriteHeader(tc.status)
				fmt.Fprint(w, tc.response)
			}))
			defer srv.Close()

			client := srv.Client()
			client.Transport = telegramTransport(client.Transport)
			req, err := http.NewRequest(http.MethodPost, srv.URL+"/test-api/bot"+receiptTestToken+"/"+tc.method+"?secret=query-should-stay-out-of-log", strings.NewReader(request))
			if err != nil {
				t.Fatal(err)
			}
			req.Header.Set("Content-Type", "application/json; charset=utf-8")
			req.Header.Set("Authorization", "Bearer auth-should-stay-out-of-log")
			resp, err := client.Do(req)
			if err != nil {
				t.Fatal(err)
			}
			defer resp.Body.Close()
			if len(telegramReceiptLines(t, logPath)) != 0 {
				t.Fatal("response recorded before the client read the body")
			}
			body, err := io.ReadAll(resp.Body)
			if err != nil || string(body) != tc.response || resp.StatusCode != tc.status ||
				resp.Header.Get("X-Response-Marker") != "header-should-stay-out-of-log" {
				t.Fatalf("HTTP response changed: status=%d body=%q err=%v", resp.StatusCode, body, err)
			}
			if err := resp.Body.Close(); err != nil {
				t.Fatal(err)
			}
			if len(calls) != 1 || <-calls != request {
				t.Fatal("request did not reach the server once with the original JSON")
			}
			line := assertTelegramReceipt(t, logPath, fmt.Sprintf(`{"method":%q,"http":%d,"request":%s,%s}`, tc.method, tc.status, request, tc.fields))
			for _, secret := range []string{receiptTestToken, srv.URL, "auth-should-stay-out-of-log", "query-should-stay-out-of-log", "header-should-stay-out-of-log"} {
				if strings.Contains(line, secret) {
					t.Error("receipt includes data from the transport URL or headers")
				}
			}
		})
	}
}

func TestTelegramDebugRoundTripperPartial(t *testing.T) {
	logPath := initTelegramReceiptLog(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Length", "100")
		fmt.Fprint(w, `{"ok":true,"result":true}`)
	}))
	defer srv.Close()
	client := srv.Client()
	client.Transport = telegramTransport(client.Transport)
	resp, err := client.Get(srv.URL + "/bot" + receiptTestToken + "/sendMessage")
	if err != nil {
		t.Fatal(err)
	}
	body, err := io.ReadAll(resp.Body)
	if string(body) != `{"ok":true,"result":true}` || !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Errorf("partial response body=%q err=%v, want original bytes and io.ErrUnexpectedEOF", body, err)
	}
	if err := resp.Body.Close(); err != nil {
		t.Fatal(err)
	}
	assertTelegramReceipt(t, logPath, `{"method":"sendMessage","http":200,"request":{},"partial":true}`)
}

func TestTelegramDebugRoundTripperMultipart(t *testing.T) {
	logPath := initTelegramReceiptLog(t)
	const fileMarker = "file-content-should-stay-out-of-log"
	var multipartBody strings.Builder
	writer := multipart.NewWriter(&multipartBody)
	file, err := writer.CreateFormFile("photo", "picture.png")
	if err != nil {
		t.Fatal(err)
	}
	fmt.Fprint(file, fileMarker)
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f, _, err := r.FormFile("photo")
		if err != nil {
			t.Error(err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		defer f.Close()
		body, err := io.ReadAll(f)
		if err != nil || string(body) != fileMarker {
			t.Error("multipart data changed")
		}
		fmt.Fprint(w, `{"ok":true,"result":{"message_id":7}}`)
	}))
	defer srv.Close()
	client := srv.Client()
	client.Transport = telegramTransport(client.Transport)
	req, err := http.NewRequest(http.MethodPost, srv.URL+"/bot"+receiptTestToken+"/sendPhoto", strings.NewReader(multipartBody.String()))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", writer.FormDataContentType())
	req.GetBody = func() (io.ReadCloser, error) {
		t.Error("multipart request body was copied")
		return nil, errors.New("unexpected clone")
	}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := io.Copy(io.Discard, resp.Body); err != nil {
		t.Error(err)
	}
	if err := resp.Body.Close(); err != nil {
		t.Fatal(err)
	}
	assertTelegramReceipt(t, logPath, `{"method":"sendPhoto","http":200,"request":{},"ok":true,"result":{"message_id":7}}`)
}

type receiptBlockingBody struct {
	reading chan struct{}
	closed  chan struct{}
	err     error
}

func (b *receiptBlockingBody) Read(_ []byte) (int, error) {
	close(b.reading)
	<-b.closed
	return 0, b.err
}

func (b *receiptBlockingBody) Close() error {
	close(b.closed)
	return b.err
}

func TestTelegramDebugRoundTripperClose(t *testing.T) {
	logPath := initTelegramReceiptLog(t)
	closeErr := errors.New("read interrupted by close")
	body := &receiptBlockingBody{reading: make(chan struct{}), closed: make(chan struct{}), err: closeErr}
	rt := telegramTransport(&fakeRoundTripper{resp: &http.Response{StatusCode: http.StatusOK, Body: body, ContentLength: 20}})
	resp, err := rt.RoundTrip(fakeReq("/sendMessage"))
	if err != nil {
		t.Fatal(err)
	}
	readingDone := make(chan error, 1)
	go func() {
		_, err := resp.Body.Read(make([]byte, 16))
		readingDone <- err
	}()
	select {
	case <-body.reading:
	case <-time.After(3 * time.Second):
		t.Fatal("underlying Read never started")
	}
	closeDone := make(chan error, 1)
	go func() { closeDone <- resp.Body.Close() }()
	for _, done := range []chan error{closeDone, readingDone} {
		select {
		case got := <-done:
			if got != closeErr {
				t.Errorf("got %v, want original error %v", got, closeErr)
			}
		case <-time.After(3 * time.Second):
			t.Fatal("Close did not unblock Read")
		}
	}
	assertTelegramReceipt(t, logPath, `{"method":"sendMessage","http":200,"request":{},"partial":true}`)
}

func TestTelegramDebugRoundTripperNetworkError(t *testing.T) {
	logPath := initTelegramReceiptLog(t)
	want := fmt.Errorf("POST https://example.invalid/bot%s/sendMessage: broken connection", receiptTestToken)
	rt := telegramTransport(&fakeRoundTripper{err: want})
	resp, got := rt.RoundTrip(fakeReq("/sendMessage"))
	if resp != nil || got != want {
		t.Fatalf("RoundTrip returned %v, %v", resp, got)
	}
	assertTelegramReceipt(t, logPath, `{"method":"sendMessage","http":0,"request":{},"transport_error":true}`)
}

func TestTelegramDebugRoundTripperBypass(t *testing.T) {
	logPath := initTelegramReceiptLog(t)
	for _, tc := range []struct {
		name  string
		path  string
		debug bool
	}{
		{"debug_disabled", "/bot123/sendMessage", false},
		{"polling", "/bot123/getUpdates", true},
		{"unlisted", "/bot123/getMe", true},
		{"download", "/file/bot123/sendMessage", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			logger.SetDebugMode(tc.debug)
			body := io.NopCloser(strings.NewReader("unchanged"))
			base := &fakeRoundTripper{resp: &http.Response{Body: body}}
			req, err := http.NewRequest(http.MethodPost, "https://example.invalid"+tc.path, nil)
			if err != nil {
				t.Fatal(err)
			}
			req.Header.Set("Content-Type", "application/json")
			req.GetBody = func() (io.ReadCloser, error) {
				t.Error("bypassed request body was copied")
				return nil, errors.New("unexpected clone")
			}
			resp, err := telegramTransport(base).RoundTrip(req)
			if resp != base.resp || resp.Body != body || err != nil {
				t.Fatalf("bypassed response changed: %v", err)
			}
			data, err := io.ReadAll(resp.Body)
			if string(data) != "unchanged" || err != nil {
				t.Fatalf("bypassed response was read early: %q, %v", data, err)
			}
			resp.Body.Close()
			if len(telegramReceiptLines(t, logPath)) != 0 {
				t.Fatal("unexpected receipt for bypassed request")
			}
		})
	}
}
