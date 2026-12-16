package cmd

import (
	"sync"
	"time"

	gotd "github.com/gotd/td/telegram"
)

type pollWatchdog struct {
	mu        sync.Mutex
	offline   time.Time
	recovered bool
}

func (w *pollWatchdog) onState(state gotd.ConnectionState, now time.Time) {
	w.mu.Lock()
	defer w.mu.Unlock()
	switch state {
	case gotd.ConnectionStateDisconnected:
		if w.offline.IsZero() {
			w.offline = now
		}
	case gotd.ConnectionStateReady:
		w.recovered = w.recovered || !w.offline.IsZero()
		w.offline = time.Time{}
	}
}

func (w *pollWatchdog) stale(now time.Time, threshold time.Duration) bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	return !w.offline.IsZero() && now.Sub(w.offline) > threshold
}

func (w *pollWatchdog) takeRecovery() bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	ready := w.recovered && w.offline.IsZero()
	w.recovered = false
	return ready
}
