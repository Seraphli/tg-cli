package stores

import (
	"context"
	"testing"

	"github.com/Seraphli/tg-cli/internal/telegram"
	"github.com/gotd/td/bin"
	"github.com/gotd/td/tg"
)

type reactionRPC struct {
	requests []*tg.MessagesSendReactionRequest
}

func (r *reactionRPC) Invoke(_ context.Context, req bin.Encoder, res bin.Decoder) error {
	r.requests = append(r.requests, req.(*tg.MessagesSendReactionRequest))
	res.(*tg.UpdatesBox).Updates = &tg.Updates{}
	return nil
}

func TestBuildReactionPayloadSetAndClear(t *testing.T) {
	rpc := &reactionRPC{}
	b := &telegram.Client{Client: tg.NewClient(rpc), Context: t.Context()}
	rt := NewReactionTrackerStore()
	rt.RecordPending(b, "pane", -42, 100)
	old := rt.TakeReactions("pane")
	rt.RecordPending(b, "pane", -42, 101)
	rt.ApplyClear(b, old)
	if len(rpc.requests) != 3 {
		t.Fatalf("unexpected receipt count %d", len(rpc.requests))
	}
	for i, r := range rpc.requests {
		list, set := r.GetReaction()
		if !set || r.Peer.(*tg.InputPeerChat).ChatID != 42 || r.MsgID != []int{100, 101, 100}[i] {
			t.Fatal("wrong message or omitted reaction field")
		}
		if i < 2 && (len(list) != 1 || list[0].(*tg.ReactionEmoji).Emoticon != "✍") || i == 2 && len(list) != 0 {
			t.Fatal("receipt sequence changed")
		}
	}
	if next := rt.TakeReactions("pane"); len(next) != 1 || next[0].MsgID != 101 {
		t.Fatal("later receipt cleared with the old batch")
	}
}

// Fix 20: the store keeps a single map of messages currently showing ✍. RecordPending tracks a
// message; ClearReactions drops all tracked messages for the target.
func TestReactionStoreRecordThenClear(t *testing.T) {
	rt := NewReactionTrackerStore()
	target := "%1@/tmp/tmux-1000/default"
	// nil bot → setReaction is a no-op (no network), state management still runs.
	rt.RecordPending(nil, target, 42, 100)
	rt.RecordPending(nil, target, 42, 101)
	if got := len(rt.showing[target]); got != 2 {
		t.Fatalf("expected 2 tracked reactions after two RecordPending, got %d", got)
	}
	rt.ClearReactions(nil, target)
	if got := len(rt.showing[target]); got != 0 {
		t.Errorf("expected 0 tracked reactions after ClearReactions, got %d", got)
	}
}

// B.7: TakeReactions (STATE — runs on the Hook FIFO) removes and returns the tracked entries; ApplyClear
// (pure I/O — runs on the Message FIFO) does the setReaction clear for each. TakeReactions must drop the
// records immediately (before any I/O) and hand the captured entries to the caller for the enqueued clear.
func TestReactionStoreTakeAndApplyClear(t *testing.T) {
	rt := NewReactionTrackerStore()
	target := "%1@/tmp/tmux-1000/default"
	rt.RecordPending(nil, target, 42, 100)
	rt.RecordPending(nil, target, 42, 101)
	entries := rt.TakeReactions(target)
	if got := len(entries); got != 2 {
		t.Fatalf("TakeReactions must return the 2 tracked entries, got %d", got)
	}
	// State is dropped immediately by TakeReactions, before ApplyClear runs any I/O.
	if got := len(rt.showing[target]); got != 0 {
		t.Fatalf("TakeReactions must remove the tracked entries, got %d remaining", got)
	}
	// A second TakeReactions returns nothing (already taken) — the clear is exactly-once.
	if got := len(rt.TakeReactions(target)); got != 0 {
		t.Fatalf("second TakeReactions must return 0 entries, got %d", got)
	}
	// ApplyClear on the captured entries is a no-op with a nil bot (no network) but must not panic.
	rt.ApplyClear(nil, entries)
}
