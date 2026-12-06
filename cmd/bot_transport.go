package cmd

import (
	"bytes"
	"encoding/json"
	"io"
	"mime"
	"net/http"
	"strings"
	"sync"

	"github.com/Seraphli/tg-cli/internal/logger"
)

func telegramTransport(base http.RoundTripper) http.RoundTripper {
	if logger.IsDebugMode() {
		return &telegramDebugRoundTripper{base: base}
	}
	return base
}

type telegramDebugRoundTripper struct {
	base http.RoundTripper
}

type telegramDebugEnvelope struct {
	OK          json.RawMessage `json:"ok,omitempty"`
	Result      json.RawMessage `json:"result,omitempty"`
	ErrorCode   json.RawMessage `json:"error_code,omitempty"`
	Description json.RawMessage `json:"description,omitempty"`
	Parameters  json.RawMessage `json:"parameters,omitempty"`
}

type telegramDebugReceipt struct {
	Method         string          `json:"method"`
	HTTP           int             `json:"http"`
	Request        json.RawMessage `json:"request"`
	TransportError bool            `json:"transport_error,omitempty"`
	Partial        bool            `json:"partial,omitempty"`
	InvalidJSON    bool            `json:"invalid_json,omitempty"`
	telegramDebugEnvelope
}

func (r telegramDebugReceipt) log(token string) {
	data, err := json.Marshal(r)
	if err != nil {
		return
	}
	// Bot tokens contain a colon. Keep the token out of the receipt even if
	// the server echoes it within a JSON string.
	if strings.Contains(token, ":") {
		encoded, _ := json.Marshal(token)
		data = bytes.ReplaceAll(data, encoded[1:len(encoded)-1], []byte("[redacted]"))
	}
	logger.Debug("TG API: " + string(data))
}

func telegramReceiptMethod(req *http.Request) (method, token string) {
	path := req.URL.Path
	index := strings.LastIndex(path, "/bot")
	if index < 0 || strings.Contains(path, "/file/bot") {
		return "", ""
	}
	token, method, found := strings.Cut(path[index+len("/bot"):], "/")
	if !found || token == "" {
		return "", ""
	}
	switch method {
	case "sendMessage", "sendRichMessage", "sendPhoto", "sendDocument", "sendAudio", "sendVoice",
		"editMessageText", "editMessageCaption", "editMessageReplyMarkup", "deleteMessage", "answerCallbackQuery", "setMessageReaction":
		return method, token
	}
	return "", ""
}

func telegramReceiptRequest(req *http.Request) json.RawMessage {
	empty := json.RawMessage("{}")
	contentType, _, _ := mime.ParseMediaType(req.Header.Get("Content-Type"))
	if contentType != "application/json" || req.GetBody == nil {
		return empty
	}
	body, err := req.GetBody()
	if err != nil {
		return empty
	}
	defer body.Close()
	data, err := io.ReadAll(body)
	if err != nil || !json.Valid(data) || !bytes.HasPrefix(bytes.TrimSpace(data), []byte("{")) {
		return empty
	}
	return data
}

func (rt *telegramDebugRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	method, token := telegramReceiptMethod(req)
	if method == "" {
		return rt.base.RoundTrip(req)
	}
	receipt := telegramDebugReceipt{Method: method, Request: telegramReceiptRequest(req)}
	resp, err := rt.base.RoundTrip(req)
	if resp != nil {
		receipt.HTTP = resp.StatusCode
	}
	if err != nil {
		receipt.TransportError = true
		receipt.log(token)
		return resp, err
	}
	if resp == nil || resp.Body == nil {
		receipt.InvalidJSON = true
		receipt.log(token)
		return resp, nil
	}
	resp.Body = &telegramDebugBody{
		body: resp.Body, contentLength: resp.ContentLength, receipt: receipt, token: token,
	}
	return resp, nil
}

type telegramDebugBody struct {
	body          io.ReadCloser
	contentLength int64
	receipt       telegramDebugReceipt
	token         string

	mu     sync.Mutex
	data   bytes.Buffer
	logged bool
}

func (b *telegramDebugBody) Read(p []byte) (int, error) {
	n, err := b.body.Read(p)
	b.mu.Lock()
	defer b.mu.Unlock()
	if !b.logged {
		b.data.Write(p[:n])
		if err != nil {
			b.finish(err == io.EOF)
		}
	}
	return n, err
}

func (b *telegramDebugBody) Close() error {
	// An in-flight Read may need the underlying Close to unblock it.
	err := b.body.Close()
	b.mu.Lock()
	defer b.mu.Unlock()
	b.finish(int64(b.data.Len()) == b.contentLength)
	return err
}

// finish records the consumed response once. The caller holds mu.
func (b *telegramDebugBody) finish(complete bool) {
	if b.logged {
		return
	}
	b.logged = true
	receipt := b.receipt
	receipt.Partial = !complete
	if complete {
		var envelope telegramDebugEnvelope
		if err := json.Unmarshal(b.data.Bytes(), &envelope); err != nil {
			receipt.InvalidJSON = true
		} else {
			receipt.telegramDebugEnvelope = envelope
		}
	}
	b.data = bytes.Buffer{}
	receipt.log(b.token)
}
