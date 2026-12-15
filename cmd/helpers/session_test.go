package helpers

import (
	"context"
	"strings"
	"testing"

	"github.com/Seraphli/tg-cli/cmd/stores"
	"github.com/Seraphli/tg-cli/internal/injector"
)

// TestTitleIsBusyCodex is the retargeted TestIsCodexBusyTitle: the same codex spinner-frame /
// truncated-name cases, now routed through the single classifier TitleIsBusy("codex", ...).
func TestTitleIsBusyCodex(t *testing.T) {
	// Codex busy: title starts with a braille spinner frame (U+2800–U+28FF).
	busy := []string{
		"⠋ project", "⠙ project", "⠹ project", "⠸ project", "⠼ project",
		"⠴ project", "⠦ project", "⠧ project", "⠇ project", "⠏ project",
		"⠙ ca-fix-codex-i...", // truncated busy title
	}
	for _, title := range busy {
		if !TitleIsBusy("codex", title) {
			t.Errorf("TitleIsBusy(codex, %q) = false, want true (busy)", title)
		}
	}
	// Codex idle: no braille prefix (plain or truncated dir name, empty).
	idle := []string{
		"ca-fix-codex-idle-detection", // full dir name
		"ca-messagedisplay-not...",    // truncated idle title (the original bug case)
		"tg-cli",
		"OBNote",
		"",
	}
	for _, title := range idle {
		if TitleIsBusy("codex", title) {
			t.Errorf("TitleIsBusy(codex, %q) = true, want false (idle)", title)
		}
	}
}

// TestTitleIsBusy exercises the single busy classifier directly across cc/codex/unknown backends, empty
// and whitespace-only titles, and the leading/trailing-whitespace cases the trim exists for. Fails if
// TitleIsBusy stops trimming or a prefix rule regresses.
func TestTitleIsBusy(t *testing.T) {
	cases := []struct {
		name    string
		backend string
		title   string
		want    bool
	}{
		{"cc idle", "cc", "✳ Job", false},
		{"cc busy", "cc", "· Working", true},
		{"codex busy braille", "codex", "⠙ project", true},
		{"codex idle name", "codex", "project", false},
		{"unknown backend never busy", "zsh", "· Working", false},
		{"empty string not busy", "cc", "", false},
		{"whitespace-only not busy (cc)", "cc", "   ", false},
		{"whitespace-only not busy (codex)", "codex", "   ", false},
		{"cc idle with surrounding whitespace", "cc", "  ✳ Job  ", false},
		{"codex busy with surrounding whitespace", "codex", "  ⠙ x  ", true},
	}
	for _, c := range cases {
		if got := TitleIsBusy(c.backend, c.title); got != c.want {
			t.Errorf("%s: TitleIsBusy(%q, %q) = %v, want %v", c.name, c.backend, c.title, got, c.want)
		}
	}
}

// TestStoreOrTitleBusyPi drives the pure helper storeOrTitleBusy with a REAL run-state store (no
// package var, no stub, no monkey-patch). It proves pi's store-first precedence POSITIVELY and that
// cc/codex ignore the store entirely.
func TestStoreOrTitleBusyPi(t *testing.T) {
	store := stores.NewHookRunningStateStore()
	target := "%1@/tmp/x"
	// A pi static title. pi is an unknown backend for TitleIsBusy (no cc/codex case), so the title
	// path always reads idle for pi — the store is the ONLY thing that can make a pi target busy.
	piTitle := "pi - proj"
	if TitleIsBusy("pi", piTitle) {
		t.Fatalf("precondition failed: TitleIsBusy(pi, %q) = true, want false (unknown backend → idle)", piTitle)
	}

	// 1. Before any store write the target is unknown (known==false), so pi falls through to the
	//    title path, which reads idle.
	if got := storeOrTitleBusy(store, "pi", target, piTitle); got != false {
		t.Errorf("pi before store write: storeOrTitleBusy = %v, want false (falls through to idle title)", got)
	}

	// 2. store-HIT precedence, proven POSITIVELY: the title alone reads idle (asserted above), so a
	//    true here can ONLY come from the store — this proves store-first precedence, not a miss fluke.
	store.SetRunning(target)
	if got := storeOrTitleBusy(store, "pi", target, piTitle); got != true {
		t.Errorf("pi with store RUNNING: storeOrTitleBusy = %v, want true (store hit, title would be idle)", got)
	}

	// 3. store flipped to idle → pi reads idle.
	store.SetIdle(target)
	if got := storeOrTitleBusy(store, "pi", target, piTitle); got != false {
		t.Errorf("pi with store IDLE: storeOrTitleBusy = %v, want false", got)
	}

	// 4. cc/codex ignore the store: with a RUNNING entry held for a DIFFERENT target, cc/codex verdicts
	//    must equal the direct TitleIsBusy result (store entry does NOT flip them). Idle titles chosen so
	//    the demonstration is meaningful: cc is idle only with the "✳" prefix; codex is idle for a plain
	//    (non-braille) title. Equality assertion is robust to the exact busy semantics regardless.
	target2 := "%2@/tmp/y"
	store.SetRunning(target2)
	ccIdleTitle := "✳ proj"
	codexIdleTitle := "proj"
	if got := storeOrTitleBusy(store, "cc", target2, ccIdleTitle); got != TitleIsBusy("cc", ccIdleTitle) {
		t.Errorf("cc ignores store: storeOrTitleBusy = %v, want %v (== TitleIsBusy)", got, TitleIsBusy("cc", ccIdleTitle))
	}
	if got := storeOrTitleBusy(store, "codex", target2, codexIdleTitle); got != TitleIsBusy("codex", codexIdleTitle) {
		t.Errorf("codex ignores store: storeOrTitleBusy = %v, want %v (== TitleIsBusy)", got, TitleIsBusy("codex", codexIdleTitle))
	}
}

// TestBusyStateFor covers where the pane meets the stores and the title. cc: a done line reads idle at once
// although a trailing MessageDisplay stamped CCActive after the Stop, and a pane that decides nothing reads
// working while the stamp is fresh. codex: a compaction line reads compacting at the live status position only.
// pi: a compaction line reads compacting whatever the store says, a normal turn keeps the store's answer.
// agy: the spinner above the current input box and its cancel footer identify a running turn.
func TestBusyStateFor(t *testing.T) {
	var body string
	var captures int
	orig, origANSI := captureViewport, captureViewportANSI
	defer func() { captureViewport, captureViewportANSI = orig, origANSI }()
	captureViewport = func(context.Context, injector.TmuxTarget) (string, error) {
		captures++
		return body, nil
	}
	captureViewportANSI = captureViewport
	rule := strings.Repeat("─", 205)
	box := "\n\n" + rule + "\n› Ask Codex to do anything\n" + rule
	const codexComposer = "\n\n\x1b[1m›\x1b[0m "
	const codexQueue = "\n\x1b[2m• \x1b[0mQueued follow-up inputs\n\x1b[2m  ? \x1b[0;1m1 question\x1b[0m\n    \x1b[1mshift+←\x1b[0;2m to answer\x1b[0m"
	const codexQuestion = codexQueue + codexComposer
	const codexFollowUp = "\n\x1b[2m• \x1b[0mQueued follow-up inputs\n\x1b[2m  ↳ \x1b[3mCompare the two versions\x1b[0m"
	const codexWorking = "◦ \x1b[2mWorking\x1b[0m \x1b[2m(1s • \x1b[0;1mesc\x1b[0;2m to interrupt)\x1b[0m"
	const codexCompacting = "• \x1b[2mCompacting context (1s • \x1b[0;1mesc\x1b[0;2m to interrupt)\x1b[0m"
	const codexQuota = "\n\n    \x1b[38;2;196;167;103m⚠ weekly limit: 11% left · resets at 3:20 PM on 15 Jan · /status\x1b[39m"
	const codexQuotaShort = "\n\n    \x1b[38;5;179m⚠ 5h limit: 18% left\x1b[39m"
	const codexQuotaCompact = "\n\n    \x1b[33m⚠ 5h 18% left\x1b[39m"
	agyWorkingBox := agyTestInputBox(">", "esc to cancel    Test Model")
	agyIdleTitle := "Antigravity [tg-cli-agy:idle:]"
	agyIdleFooter := "? for shortcuts    Test Model"
	for _, c := range []struct {
		name, backend, title, viewport string
		piRunning                      bool
		want                           stores.BusyState
	}{
		{"cc done line, CCActive fresh", "cc", "x", fixture(t, "idle-doneline.txt"), false, stores.BusyIdle},
		{"cc no decision, CCActive fresh", "cc", "x", "no input box", false, stores.BusyWorking},
		{"codex compacting", "codex", "⠙ proj", fixture(t, "../codex-busy/compacting-0160.txt"), false, stores.BusyCompacting},
		{"codex bordered compacting", "codex", "⠙ proj", strings.Replace(codexCompacting, "esc", "\x1b[38;2;23;168;139mesc", 1) + box, false, stores.BusyCompacting},
		{"codex bordered compacting above queue and quota", "codex", "⠙ proj", strings.Replace(codexCompacting, "esc", "\x1b[39mesc", 1) + codexFollowUp + codexQuota + box, false, stores.BusyCompacting},
		{"codex bordered transcript quote", "codex", "⠙ proj", "• Compacting context (2s • esc to interrupt)" + box, false, stores.BusyWorking},
		{"codex normal turn, a compaction line in the history", "codex", "⠙ proj", fixture(t, "../codex-busy/working-quoted-0160.txt"), false, stores.BusyWorking},
		{"codex question during work", "codex", "[ ! ] Action Required | project", codexWorking + codexQuestion, false, stores.BusyWorking},
		{"codex question after quoted output", "codex", "[ . ] Action Required | project", "\x1b[2m• \x1b[0mWorking (1s • esc to interrupt)" + codexQuestion, false, stores.BusyIdle},
		{"codex compacting above quota", "codex", "⠙ proj", codexCompacting + "\n  └ Making room to continue." + codexQuota + codexComposer, false, stores.BusyCompacting},
		{"codex compacting above shortened quota", "codex", "⠙ proj", codexCompacting + codexQuotaShort + codexComposer, false, stores.BusyCompacting},
		{"codex compacting above queue and quota", "codex", "⠙ proj", codexCompacting + codexFollowUp + codexQuota + codexComposer, false, stores.BusyCompacting},
		{"codex action required above compact quota", "codex", "[ ! ] Action Required | project", codexWorking + codexQuotaCompact + codexComposer, false, stores.BusyWorking},
		{"codex transcript compact quote above quota", "codex", "⠙ proj", "\x1b[2m• \x1b[0mCompacting context (2s • esc to interrupt)" + codexQuota + codexComposer, false, stores.BusyWorking},
		{"codex unrelated warning above composer", "codex", "⠙ proj", codexCompacting + "\n\n    \x1b[33m⚠ Heads up, check your usage.\x1b[39m" + codexComposer, false, stores.BusyWorking},
		{"codex unstyled quota text above composer", "codex", "⠙ proj", codexCompacting + "\n\n    ⚠ weekly limit: 11% left · /status" + codexComposer, false, stores.BusyWorking},
		{"codex does not cross a second quota line", "codex", "⠙ proj", codexCompacting + codexFollowUp + codexQuotaShort + codexQuota + codexComposer, false, stores.BusyWorking},
		{"pi manual compaction, no store entry", "pi", "π - proj", fixture(t, "../pi-busy/compacting-manual-085.txt"), false, stores.BusyCompacting},
		{"pi automatic compaction, store running", "pi", "π - proj", fixture(t, "../pi-busy/compacting-auto-085.txt"), true, stores.BusyCompacting},
		{"pi normal turn, store running", "pi", "π - proj", fixture(t, "../pi-busy/working-085.txt"), true, stores.BusyWorking},
		{"agy generating, no title", "agy", "", "⣷  Generating...\n" + agyWorkingBox, false, stores.BusyWorking},
		{"agy working, idle title", "agy", agyIdleTitle, "⡿  Working...\n" + agyWorkingBox, false, stores.BusyWorking},
		{"agy idle, stale status and working title", "agy", "Antigravity [tg-cli-agy:working:]", "⡿  Working...\n" + agyTestInputBox(">", agyIdleFooter), false, stores.BusyIdle},
		{"agy background only, working title", "agy", "Antigravity [tg-cli-agy:working:]", agyTestBackgroundBox(">", agyTestTaskRow, agyIdleFooter+" · 1 task(s) · /tasks"), false, stores.BusyIdle},
		{"agy foreground and background, idle title", "agy", agyIdleTitle, "⣷  Generating...\n" + agyTestBackgroundBox(">", agyTestTaskRow, "esc to cancel    "+agyTestTaskFooter), false, stores.BusyWorking},
		{"agy draft, idle title", "agy", agyIdleTitle, agyTestInputBox("> local draft", agyIdleFooter), false, stores.BusyIdle},
		{"agy auto hint, idle title", "agy", agyIdleTitle, agyTestInputBox("> "+agyTestAutoHint, agyIdleFooter), false, stores.BusyIdle},
	} {
		body = c.viewport
		captures = 0
		store := stores.NewHookRunningStateStore()
		store.RecordCCActivity("%1")
		if c.piRunning {
			store.SetRunning("%1")
		}
		if got, _ := busyStateFor(context.Background(), store, c.backend, "%1", c.title); got != c.want {
			t.Errorf("%s: busyStateFor = %v, want %v", c.name, got, c.want)
		}
		if c.backend == "codex" && captures != 1 {
			t.Errorf("%s: got %d captures, want 1", c.name, captures)
		}
	}
	body = codexWorking + codexQuestion
	for _, title := range []string{"project", "[ ! ] Action Required soon | project", ""} {
		captures = 0
		if got, _ := busyStateFor(context.Background(), nil, "codex", "%1", title); got != stores.BusyIdle || captures != 0 {
			t.Errorf("idle title %q: got %v with %d captures, want idle without capturing", title, got, captures)
		}
	}
}

// TestIsSessionRunning_StalledReadsRunning proves a stalled (waiting) and a compacting session read running to
// the readers, from the stored state: the target has no pane, so a live read would answer idle.
func TestIsSessionRunning_StalledReadsRunning(t *testing.T) {
	store := stores.NewHookRunningStateStore()
	target := "%99@/tmp/tg-cli-test-none"
	for _, state := range []stores.BusyState{stores.BusyWaiting, stores.BusyCompacting} {
		store.SetBusyState(target, state, "")
		if !IsSessionRunning(store, target) {
			t.Errorf("stored state %v: IsSessionRunning = false, want true", state)
		}
	}
}
