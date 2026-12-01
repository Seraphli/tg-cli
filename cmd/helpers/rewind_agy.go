package helpers

import (
	"fmt"
	"strings"
	"time"

	"github.com/Seraphli/tg-cli/internal/injector"
)

type agyRewind struct{}

func agyRewindMenu(view string) (selection string, ok bool) {
	_, menu, found := strings.Cut(view, "\nRewind Conversation\n")
	if !found || !strings.Contains(menu, "Keyboard: ↑/↓ Navigate") || !strings.Contains(menu, "esc Cancel") {
		return "", false
	}
	selection = agySelected(strings.Split(menu, "\n"))
	return selection, selection != ""
}

func (agyRewind) open(t injector.TmuxTarget) error {
	view, err := ReadAGYView(t)
	if err != nil {
		return err
	}
	if view.State != AGYEmpty {
		return &RewindRefusedError{Msg: "Wait for an empty Antigravity input box before rewinding."}
	}
	if err := injector.PasteLocked(t, "/rewind", false); err != nil {
		return err
	}
	view, err = ReadAGYView(t)
	if err != nil || view.State != AGYDraft || view.Draft != "/rewind" {
		return ErrRewindNoMenu
	}
	if err := injector.SendKeys(t, "Enter"); err != nil {
		return err
	}
	if _, ok := pollViewport(t, 2*time.Second, func(pane string) bool {
		selected, ok := agyRewindMenu(pane)
		return ok && selected == "(current)"
	}); !ok {
		return ErrRewindNoMenu
	}
	return nil
}

func nextAGYRewindRow(t injector.TmuxTarget) (RewindEntry, bool) {
	before := viewportNow(t)
	if _, ok := agyRewindMenu(before); !ok {
		return RewindEntry{}, false
	}
	if err := injector.SendKeys(t, "Up"); err != nil {
		return RewindEntry{}, false
	}
	var selected string
	_, moved := pollViewport(t, 350*time.Millisecond, func(pane string) bool {
		text, ok := agyRewindMenu(pane)
		selected = text
		return ok && pane != before
	})
	return RewindEntry{Label: selected}, moved && selected != "(current)"
}

func (agyRewind) read(t injector.TmuxTarget, max int) ([]RewindEntry, bool, error) {
	var entries []RewindEntry
	for n := 0; n <= max; n++ {
		entry, ok := nextAGYRewindRow(t)
		if !ok {
			return entries, false, nil
		}
		if n == max {
			return entries, true, nil
		}
		entries = append(entries, entry)
	}
	return entries, false, nil
}

func (agyRewind) pick(t injector.TmuxTarget, idx int) (RewindEntry, error) {
	var entry RewindEntry
	for i := 0; i <= idx; i++ {
		got, ok := nextAGYRewindRow(t)
		if !ok {
			return RewindEntry{}, ErrRewindListChanged
		}
		entry = got
	}
	return entry, nil
}

func (agyRewind) act(t injector.TmuxTarget, want RewindEntry, action string) (bool, error) {
	if action != "Rewind conversation to here" {
		return false, ErrRewindNoAction
	}
	if selected, ok := agyRewindMenu(viewportNow(t)); !ok || selected != want.Label {
		return false, ErrRewindListChanged
	}
	if err := injector.SendKeys(t, "Enter"); err != nil {
		return false, err
	}
	if _, ok := pollViewport(t, 4*time.Second, func(pane string) bool {
		return ParseAGYView(pane, GetPaneTitle(injector.FormatTarget(t))).State == AGYDraft
	}); !ok {
		return false, ErrRewindNotConfirmed
	}
	return true, nil
}

func (agyRewind) close(t injector.TmuxTarget) error {
	if _, ok := agyRewindMenu(viewportNow(t)); !ok {
		return nil
	}
	if err := injector.SendKeys(t, "Escape"); err != nil {
		return err
	}
	if _, ok := pollViewport(t, time.Second, func(pane string) bool {
		_, ok := agyRewindMenu(pane)
		return !ok && ParseAGYView(pane, GetPaneTitle(injector.FormatTarget(t))).State == AGYEmpty
	}); !ok {
		return ErrRewindNoMenu
	}
	return nil
}

func (agyRewind) boxText(t injector.TmuxTarget) (string, error) {
	view, err := ReadAGYView(t)
	if err == nil && view.State != AGYDraft {
		err = ErrRewindNotConfirmed
	}
	return view.Draft, err
}

func (agyRewind) clearBox(t injector.TmuxTarget) error {
	for i := 0; i < 40; i++ {
		view, err := ReadAGYView(t)
		if err != nil {
			return err
		}
		if view.State == AGYEmpty {
			return nil
		}
		if view.State != AGYDraft {
			return ErrRewindBoxNotEmpty
		}
		if err := injector.SendKeys(t, "C-u"); err != nil {
			return err
		}
		time.Sleep(60 * time.Millisecond)
		if next, _ := ReadAGYView(t); next.State == AGYDraft {
			if err := injector.SendKeys(t, "BSpace"); err != nil {
				return err
			}
			time.Sleep(60 * time.Millisecond)
		}
	}
	return ErrRewindBoxNotEmpty
}

func AGYApplyRestoredDraft(t injector.TmuxTarget, session, pid, prior, replacement string, discard bool) error {
	return injector.WithInjectLock(t, func() error {
		view, err := ReadAGYView(t)
		_, current := AGYTitleState(GetPaneTitle(injector.FormatTarget(t)))
		// Rewinding the first turn clears Antigravity's conversation ID.
		if err != nil || (current != "" && current != session) || pid == "" || AGYProcessID(t) != pid ||
			view.State != AGYDraft || view.Draft != prior || view.Media {
			return fmt.Errorf("the restored Antigravity draft changed. Run /rewind again")
		}
		if discard || replacement != "" {
			if err := (agyRewind{}).clearBox(t); err != nil {
				return err
			}
		}
		if discard {
			return nil
		}
		if replacement != "" {
			if err := injector.PasteLocked(t, replacement, false); err != nil {
				return err
			}
			view, err = ReadAGYView(t)
			if err != nil || view.State != AGYDraft || agyNormalizedDraft(view.Draft) != agyNormalizedDraft(replacement) {
				return fmt.Errorf("Antigravity did not show the edited draft")
			}
		}
		return injector.SendKeys(t, "Enter")
	})
}
