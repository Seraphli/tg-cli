package handlers

import (
	"testing"
	"time"

	"github.com/Seraphli/tg-cli/cmd/helpers"
	"github.com/Seraphli/tg-cli/internal/telegram"
	"github.com/Seraphli/tg-cli/internal/tgfake"
)

// TestMarkIncoming verifies markIncoming marks ONLY on entry (the deferred Mark was removed). now()
// is called exactly once and the marker holds the entry timestamp (base+1s).
func TestMarkIncoming(t *testing.T) {
	m := helpers.NewFloatMarkerStore()

	callCount := 0
	base := time.Now()
	now := func() time.Time {
		callCount++
		return base.Add(time.Duration(callCount) * time.Second)
	}

	var midCallCount int
	nextFn := func() error {
		midCallCount = callCount // should be 1 (entry Mark already called)
		return nil
	}

	if err := markIncoming(m, 10, 0, now, nextFn); err != nil {
		t.Fatalf("markIncoming returned error: %v", err)
	}
	// now() was called exactly once (entry only — no deferred Mark).
	if callCount != 1 {
		t.Errorf("now() called %d times, want 1 (deferred Mark must be gone)", callCount)
	}
	// next ran after the entry Mark (callCount==1 inside next).
	if midCallCount != 1 {
		t.Errorf("next ran at callCount=%d, want 1 (entry Mark not first)", midCallCount)
	}
	// The marker holds the ENTRY (t=base+1s) timestamp.
	got := m.LastMark(10, 0)
	want := base.Add(1 * time.Second)
	if !got.Equal(want) {
		t.Errorf("LastMark = %v, want %v (entry Mark only)", got, want)
	}
}

// TestMarkIncoming_EntryMarkBeforeNext verifies the entry Mark is applied before next runs.
func TestMarkIncoming_EntryMarkBeforeNext(t *testing.T) {
	m := helpers.NewFloatMarkerStore()
	base := time.Now()
	call := 0
	now := func() time.Time {
		call++
		return base.Add(time.Duration(call) * time.Second)
	}

	var afterEntry time.Time
	nextFn := func() error {
		// Capture the marker right after entry Mark (call==1 has fired).
		afterEntry = m.LastMark(10, 0)
		return nil
	}
	markIncoming(m, 10, 0, now, nextFn)

	// Entry Mark (t=base+1s) must have been applied before next ran.
	if afterEntry.IsZero() {
		t.Error("entry Mark was not applied before next() ran")
	}
}

// --- codexnote's four re-float timelines ---
// The busy manager re-floats iff LastMark.After(SentAt) (bot_busy.go:124). Each timeline drives
// markIncoming (+ the decorated Reply seam) with a controllable clock, then asserts that predicate.

// Timeline 1 (the boss bug): a slow handler that sends NOTHING while a status is created between
// entry and return. The marker must hold ONLY the entry stamp (< SentAt) → NO re-float.
func TestRefloatTimeline_SlowNoSendHandler(t *testing.T) {
	m := helpers.NewFloatMarkerStore()
	base := time.Now()
	cur := base
	now := func() time.Time { return cur }

	// Entry Mark at T0.
	var sentAt time.Time
	nextFn := func() error {
		// Status is created AFTER entry (the 1s busy loop), and the handler returns without sending.
		sentAt = base.Add(1 * time.Second)
		cur = base.Add(2 * time.Second) // time advances, but nothing is sent below the status
		return nil
	}
	markIncoming(m, 10, 0, now, nextFn)

	if m.LastMark(10, 0).After(sentAt) {
		t.Errorf("LastMark %v After SentAt %v — spurious re-float (the boss bug)", m.LastMark(10, 0), sentAt)
	}
}

// Timeline 3: a pre-existing status (SentAt in the past) + an incoming no-reply message → the entry
// Mark postdates SentAt → re-float (the message legitimately landed below the old status).
func TestRefloatTimeline_IncomingBelowOldStatus(t *testing.T) {
	m := helpers.NewFloatMarkerStore()
	base := time.Now()
	sentAt := base // status already exists at T0
	cur := base.Add(1 * time.Second)
	now := func() time.Time { return cur }

	markIncoming(m, 10, 0, now, func() error { return nil })

	if !m.LastMark(10, 0).After(sentAt) {
		t.Errorf("LastMark %v NOT After SentAt %v — an incoming message below an old status should re-float", m.LastMark(10, 0), sentAt)
	}
}

func TestRefloatTimeline_Replies(t *testing.T) {
	old := helpers.FloatMarker
	defer func() { helpers.FloatMarker = old }()
	for _, fail := range []bool{true, false} {
		m := helpers.NewFloatMarkerStore()
		helpers.FloatMarker = m
		srv := tgfake.New(t)
		if fail {
			srv.On("sendMessage", func(map[string]any) tgfake.Reply { return tgfake.Reply{Err: "CHAT_WRITE_FORBIDDEN"} })
		}
		c := incoming{bot: srv.Bot(t), chatID: 10, msg: telegram.MessageAt(10, 5)}
		status := time.Now().Add(-time.Second)
		err := markIncoming(m, 10, 0, func() time.Time { return status.Add(-time.Second) }, func() error { return c.replyText("hello") })
		if (err != nil) != fail || m.LastMark(10, 0).After(status) == fail || srv.Count("sendMessage") != 1 {
			t.Fatal("reply visibility does not match delivery")
		}
	}
}
