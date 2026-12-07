package stores

import (
	"testing"
)

// TestInjectQueue_ClearTarget verifies ClearTarget drops all three maps for the target,
// leaves sibling targets intact, and persists correctly (reload shows target absent).
func TestInjectQueue_ClearTarget(t *testing.T) {
	dir := t.TempDir()
	iq := NewInjectQueueStore(dir)

	targetA := "%10@/tmp/tmux-1000/test"
	targetB := "%11@/tmp/tmux-1000/test"

	// Set up target A with 2 items + notify msg
	iq.Enqueue(targetA, InjectItem{Text: "item-a-1"})
	iq.Enqueue(targetA, InjectItem{Text: "item-a-2"})
	noticeA := InjectQueueNotice{ChatID: 1, TopicID: 7, MsgID: 42}
	iq.SetNotifyMsg(targetA, iq.GetInjectID(targetA), noticeA)

	// Set up target B with 1 item + notify msg
	iq.Enqueue(targetB, InjectItem{Text: "item-b-1"})
	noticeB := InjectQueueNotice{ChatID: 2, TopicID: 8, MsgID: 99, Legacy: true}
	iq.SetNotifyMsg(targetB, iq.GetInjectID(targetB), noticeB)

	// ClearTarget(A) must return 2 (items dropped)
	if n := iq.ClearTarget(targetA); n != 2 {
		t.Fatalf("ClearTarget(A) expected 2, got %d", n)
	}

	// A is gone
	if iq.ItemCount(targetA) != 0 {
		t.Errorf("ItemCount(A) expected 0 after ClearTarget")
	}
	if iq.HasItems(targetA) {
		t.Errorf("HasItems(A) expected false after ClearTarget")
	}
	if _, _, notice := iq.Preview(targetA); notice != (InjectQueueNotice{}) {
		t.Errorf("preview notice for A after ClearTarget = %+v", notice)
	}
	if iq.GetInjectID(targetA) != "" {
		t.Errorf("GetInjectID(A) expected empty after ClearTarget")
	}

	// B is intact
	if iq.ItemCount(targetB) == 0 {
		t.Errorf("ItemCount(B) expected >0 — B must survive ClearTarget(A)")
	}
	if _, _, notice := iq.Preview(targetB); notice != noticeB {
		t.Errorf("preview notice for B after ClearTarget(A) = %+v, want %+v", notice, noticeB)
	}
	if iq.GetInjectID(targetB) == "" {
		t.Errorf("GetInjectID(B) expected non-empty — B must survive ClearTarget(A)")
	}

	// Reload from same dir: A absent, B present
	iq2 := NewInjectQueueStore(dir)
	iq2.Load()
	if iq2.ItemCount(targetA) != 0 {
		t.Errorf("after reload: ItemCount(A) expected 0, got %d", iq2.ItemCount(targetA))
	}
	if iq2.ItemCount(targetB) == 0 {
		t.Errorf("after reload: ItemCount(B) expected >0")
	}

	// ClearTarget on unknown/empty target returns 0
	if n := iq.ClearTarget("%99@/tmp/tmux/nope"); n != 0 {
		t.Errorf("ClearTarget on unknown target expected 0, got %d", n)
	}
}

// TestInjectQueue_ClearDeadTargets verifies ClearDeadTargets reaps only dead targets.
func TestInjectQueue_ClearDeadTargets(t *testing.T) {
	dir := t.TempDir()
	iq := NewInjectQueueStore(dir)

	dead := "%20@/tmp/tmux-1000/test"
	live := "%21@/tmp/tmux-1000/test"

	iq.Enqueue(dead, InjectItem{Text: "dead-1"})
	iq.Enqueue(dead, InjectItem{Text: "dead-2"})
	iq.Enqueue(live, InjectItem{Text: "live-1"})

	sessionExists := func(target string) bool {
		return target == live
	}

	total := iq.ClearDeadTargets(sessionExists)
	if total != 2 {
		t.Fatalf("ClearDeadTargets expected 2 items cleared, got %d", total)
	}
	if iq.HasItems(dead) {
		t.Errorf("dead target must have no items after ClearDeadTargets")
	}
	if !iq.HasItems(live) {
		t.Errorf("live target must still have items after ClearDeadTargets")
	}
}

func TestInjectQueue_FlushWithNotice(t *testing.T) {
	iq := NewInjectQueueStore(t.TempDir())
	const target = "%10"
	iq.Enqueue(target, InjectItem{Text: "old item"})
	id := iq.GetInjectID(target)
	wantNotice := InjectQueueNotice{ChatID: 1, TopicID: 7, MsgID: 42, Legacy: true}
	iq.SetNotifyMsg(target, id, wantNotice)
	items, flushedID, notice := iq.FlushWithNotice(target)
	if len(items) != 1 || items[0].Text != "old item" || flushedID != id || notice != wantNotice {
		t.Fatalf("flush returned items %+v, ID %q, notice %+v", items, flushedID, notice)
	}
	iq.SetNotifyMsg(target, id, wantNotice)
	if _, id, notice := iq.Preview(target); id != "" || notice != (InjectQueueNotice{}) {
		t.Fatalf("late delivery restored empty queue metadata: %q %+v", id, notice)
	}
	iq.Enqueue(target, InjectItem{Text: "new item"})
	currentID := iq.GetInjectID(target)
	iq.SetNotifyMsg(target, currentID+"-stale", wantNotice)
	if texts, id, notice := iq.Preview(target); len(texts) != 1 || id != currentID || notice != (InjectQueueNotice{}) {
		t.Fatalf("another batch's delivery altered the preview: %q %q %+v", texts, id, notice)
	}
}
