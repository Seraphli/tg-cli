package cmd

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"testing"
	"time"

	"github.com/Seraphli/tg-cli/cmd/api"
	"github.com/Seraphli/tg-cli/cmd/stores"
	"github.com/Seraphli/tg-cli/internal/config"
)

// TestGetWithUpgradeReconnect covers the long-poll reconnect helper shared by mailbox receive (Fix 4)
// and session watch (Fix 5):
//  1. No flag + closed port → single fast failure (abnormal drop, no retry loop).
//  2. Stale flag + closed port → fast failure (UpgradeFlagActive false).
//  3. Fresh flag + server starts ~3s late → reconnects and eventually returns a 200 response.
//  4. Cancelled context → returns ctx.Err() promptly without reporting a lost connection.
func TestGetWithUpgradeReconnect(t *testing.T) {
	// -- Sub-test 1: no flag, closed port → fast failure --
	t.Run("no_flag_fast_fail", func(t *testing.T) {
		dir := t.TempDir()
		defer setTestConfigDir(t, dir)()

		port := freeTCPPort(t)
		url := fmt.Sprintf("http://127.0.0.1:%d/session/watch?name=x", port)

		start := time.Now()
		_, err := getWithUpgradeReconnect(context.Background(), url, "")
		elapsed := time.Since(start)

		if err == nil {
			t.Fatal("expected error, got nil")
		}
		if elapsed > 10*time.Second {
			t.Errorf("took too long without flag: %v (expected < 10s)", elapsed)
		}
	})

	// -- Sub-test 2: stale flag, closed port → fast failure --
	t.Run("stale_flag_fast_fail", func(t *testing.T) {
		dir := t.TempDir()
		defer setTestConfigDir(t, dir)()
		writeUpgradeFlag(t, time.Now().Unix()-100)

		port := freeTCPPort(t)
		url := fmt.Sprintf("http://127.0.0.1:%d/session/watch?name=x", port)

		start := time.Now()
		_, err := getWithUpgradeReconnect(context.Background(), url, "")
		elapsed := time.Since(start)

		if err == nil {
			t.Fatal("expected error with stale flag, got nil")
		}
		if elapsed > 10*time.Second {
			t.Errorf("took too long with stale flag: %v (expected < 10s)", elapsed)
		}
	})

	// -- Sub-test 3: fresh flag + server starts ~3s late → reconnects and succeeds --
	t.Run("fresh_flag_server_starts_late", func(t *testing.T) {
		dir := t.TempDir()
		defer setTestConfigDir(t, dir)()
		writeUpgradeFlag(t, time.Now().Unix())

		port := freeTCPPort(t)
		url := fmt.Sprintf("http://127.0.0.1:%d/session/watch?name=x", port)

		go func() {
			time.Sleep(3 * time.Second)
			l, err := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", port))
			if err != nil {
				return // port grabbed by something else — nothing we can do
			}
			mux := http.NewServeMux()
			mux.HandleFunc("/session/watch", func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusOK)
				w.Write([]byte(`{"ok":true}`))
			})
			srv := &http.Server{Handler: mux}
			go srv.Serve(l)
			time.AfterFunc(10*time.Second, func() { srv.Close() })
		}()

		start := time.Now()
		resp, err := getWithUpgradeReconnect(context.Background(), url, "")
		elapsed := time.Since(start)

		if err != nil {
			t.Fatalf("expected success with fresh flag + late server, got err=%v (elapsed=%v)", err, elapsed)
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Errorf("expected 200, got %d", resp.StatusCode)
		}
		if elapsed > 25*time.Second {
			t.Errorf("took longer than expected: %v", elapsed)
		}
	})

	// -- Sub-test 4: cancelled context → returns ctx.Err() promptly --
	t.Run("ctx_cancelled", func(t *testing.T) {
		dir := t.TempDir()
		defer setTestConfigDir(t, dir)()
		writeUpgradeFlag(t, time.Now().Unix()) // fresh flag: prove ctx cancel wins over reconnect

		port := freeTCPPort(t)
		url := fmt.Sprintf("http://127.0.0.1:%d/session/watch?name=x", port)
		ctx, cancel := context.WithCancel(context.Background())
		cancel()

		start := time.Now()
		_, err := getWithUpgradeReconnect(ctx, url, "")
		elapsed := time.Since(start)

		if !errors.Is(err, context.Canceled) {
			t.Fatalf("expected context.Canceled, got %v", err)
		}
		if elapsed > 5*time.Second {
			t.Errorf("cancelled context should return promptly, took %v", elapsed)
		}
	})
}

type pollContext struct {
	context.Context
	ready chan struct{}
}

// Both handlers evaluate Done after registering the waiter.
func (c pollContext) Done() <-chan struct{} {
	select {
	case c.ready <- struct{}{}:
	default:
	}
	return c.Context.Done()
}

func TestUpgradePoll(t *testing.T) {
	for name, path := range map[string]string{"mailbox": "/mailbox/receive", "watch": "/session/watch"} {
		t.Run(name, func(t *testing.T) {
			for _, flag := range []string{"fresh", "absent", "stale"} {
				t.Run(flag, func(t *testing.T) { testUpgradePoll(t, path, flag) })
			}
		})
	}
}

func testUpgradePoll(t *testing.T, path, flag string) {
	mux, _, _ := mailboxTestMux(t)
	watch := stores.NewSessionWatchStore()
	api.Register(mux, &BotState{SessionWatch: watch})
	ctx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
	defer cancel()
	start := func(addr string) (string, chan struct{}, func()) {
		ln, err := net.Listen("tcp", addr)
		if err != nil {
			t.Fatal(err)
		}
		base, stop := context.WithCancel(t.Context())
		ready := make(chan struct{}, 1)
		srv := &http.Server{
			BaseContext: func(net.Listener) context.Context { return base },
			Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				mux.ServeHTTP(w, r.WithContext(pollContext{r.Context(), ready}))
			}),
		}
		t.Cleanup(func() { stop(); srv.Close() })
		go func() {
			if err := srv.Serve(ln); err != http.ErrServerClosed {
				t.Error(err)
			}
		}()
		return ln.Addr().String(), ready, func() {
			stop()
			if err := srv.Shutdown(ctx); err != nil {
				t.Fatal(err)
			}
		}
	}
	addr, ready, shutdown := start("127.0.0.1:0")
	type result struct {
		resp *http.Response
		err  error
	}
	done := make(chan result, 1)
	go func() {
		resp, err := getWithUpgradeReconnect(ctx, "http://"+addr+path+"?name=x", "")
		done <- result{resp, err}
	}()
	var got struct {
		stores.WatchEvent
		Messages []mailboxMessage
		OK       *bool
		Error    string
	}
	wait := func(registered chan struct{}) {
		select {
		case <-registered:
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		case r := <-done:
			if r.err != nil {
				t.Fatalf("expected HTTP 200, got %v", r.err)
			}
			defer r.resp.Body.Close()
			if err := json.NewDecoder(r.resp.Body).Decode(&got); err != nil || r.resp.StatusCode != http.StatusOK || registered != nil {
				t.Fatalf("unexpected poll response before registration=%t: %s %+v (%v)", registered != nil, r.resp.Status, got, err)
			}
		}
	}
	wait(ready)
	switch flag {
	case "fresh":
		writeUpgradeFlag(t, time.Now().Unix())
	case "stale":
		writeUpgradeFlag(t, time.Now().Unix()-100)
	}
	begin := time.Now()
	shutdown()
	if flag != "fresh" {
		wait(nil)
		if got.OK == nil || *got.OK || got.Error != "timeout" || time.Since(begin) >= time.Second {
			t.Fatalf("expected prompt timeout JSON, got %+v after %v", got, time.Since(begin))
		}
		return
	}
	_, next, _ := start(addr)
	wait(next)
	if err := os.Remove(config.UpgradeFlagPath()); err != nil {
		t.Fatal(err)
	}
	if path == "/mailbox/receive" {
		id := mailboxTestSend(t, mux, "sender", "x", "upgrade", "resumed")
		wait(nil)
		if len(got.Messages) != 1 || got.Messages[0].ID != id || got.Messages[0].Text != "resumed" {
			t.Fatalf("expected resumed mail %s, got %+v", id, got.Messages)
		}
	} else {
		evt := stores.WatchEvent{Event: "Stop", Agent: "x", Summary: "Task completed", Detail: "resumed"}
		watch.Notify("x", evt)
		wait(nil)
		if got.WatchEvent != evt {
			t.Fatalf("expected %+v, got %+v", evt, got.WatchEvent)
		}
	}
}

func TestUpgradeBackoffCancel(t *testing.T) {
	defer setTestConfigDir(t, t.TempDir())()
	writeUpgradeFlag(t, time.Now().Unix())
	url := fmt.Sprintf("http://127.0.0.1:%d/session/watch?name=x", freeTCPPort(t))
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	start := time.Now()
	defer time.AfterFunc(250*time.Millisecond, cancel).Stop()
	resp, err := getWithUpgradeReconnect(ctx, url, "")
	if elapsed := time.Since(start); resp != nil || !errors.Is(err, context.Canceled) || elapsed >= time.Second {
		t.Fatalf("expected cancellation within 1s, got response=%v err=%v after %v", resp, err, elapsed)
	}
}
