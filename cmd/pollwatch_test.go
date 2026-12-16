package cmd

import (
	"testing"
	"time"

	gotd "github.com/gotd/td/telegram"
)

func TestPollWatchdog_StaleUnderFailures(t *testing.T) {
	var w pollWatchdog
	now := time.Now()
	w.onState(gotd.ConnectionStateReady, now)
	if w.stale(now.Add(time.Hour), time.Minute) {
		t.Fatal("idle connection reported offline")
	}
	w.onState(gotd.ConnectionStateDisconnected, now)
	w.onState(gotd.ConnectionStateConnecting, now.Add(40*time.Second))
	w.onState(gotd.ConnectionStateDisconnected, now.Add(55*time.Second))
	if w.stale(now.Add(time.Minute), time.Minute) || !w.stale(now.Add(61*time.Second), time.Minute) {
		t.Fatal("reconnect reset the outage duration")
	}
	w.onState(gotd.ConnectionStateReady, now.Add(62*time.Second))
	if w.stale(now.Add(time.Hour), time.Minute) || !w.takeRecovery() || w.takeRecovery() {
		t.Fatal("ready transition failed to end outage exactly once")
	}
}
