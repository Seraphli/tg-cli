package helpers

import "strings"

// piComposerHasText reports whether pi's composer currently shows our pasted snippet — the compose-confirm
// predicate for the pi local-slash transaction. Unlike codex, pi's composer has NO prompt glyph; it is the
// bare line(s) between the LAST TWO full-width rule lines in the pane. Scan bottom-up, take the last two
// "rule" lines (a line that is ENTIRELY "─" after trimming — nothing else), and the composer is the region
// between them; return true iff a between-rules line contains the snippet.
//
// SAFETY — read carefully, do NOT "improve" this into a whole-pane scan: the composer is the BOTTOM-MOST
// bordered region — below it there are only the cwd line and the status line, with NO rules between. The
// safety does NOT come from "only the composer draws rules" (that is false): DynamicBorder.render() =
// "─".repeat(width) is also used by bash-execution boxes AND every *-selector dialog, and pi's markdown
// renderer draws a bare "─" rule for an <hr> too — all of those render ABOVE the composer, so POSITION
// (last-two, bottom-up) is the ONLY discriminator. Markdown tables (┌─┬─┐ / ├─┼─┤) and latex rules
// (space-padded) contain other characters and are excluded by the entirely-"─" matcher. If fewer than two
// rule lines are present, treat as NOT confirmed (veto) — that covers the dialog-open / alt-screen states
// where the composer is not present.
func piComposerHasText(pane, snippet string) bool {
	lines := strings.Split(pane, "\n")
	var ruleIdx []int
	for i := len(lines) - 1; i >= 0; i-- {
		trimmed := strings.Trim(lines[i], " \t ")
		if trimmed != "" && strings.Trim(trimmed, "─") == "" {
			ruleIdx = append(ruleIdx, i)
			if len(ruleIdx) == 2 {
				break
			}
		}
	}
	if len(ruleIdx) < 2 {
		return false // veto: composer not present (dialog/alt-screen) or fewer than two rules
	}
	lower, upper := ruleIdx[0], ruleIdx[1] // ruleIdx[0] is the bottom-most rule (larger index)
	for i := upper + 1; i < lower; i++ {
		if strings.Contains(lines[i], snippet) {
			return true
		}
	}
	return false
}

// piCaptureConfirms reports whether pi's composer holds our injected content — the compose-confirm
// predicate for a pi inject on the general (non-slash) path. It checks BOTH snippet and altSnippet because
// pi renders a pasted image/file as the LITERAL PATH in its composer (the boss's ToAPI-reg.zip case), NOT a
// "[Image …]" chip; altSnippet ("[Image") is a CC-ism carried in by the image-inject path (messages.go).
// Matching either rendering is robust; the between-rules glyph-less scan is delegated to piComposerHasText.
// The altSnippet != "" guard matters: piComposerHasText(pane, "") matches every line, so an empty altSnippet
// must never be treated as present.
func piCaptureConfirms(pane, snippet, altSnippet string) bool {
	return piComposerHasText(pane, snippet) || (altSnippet != "" && piComposerHasText(pane, altSnippet))
}

// piCompacting reports whether the pi pane shows its compaction status line: the nearest non-blank line above
// the top rule of the input box, which is the second full-width rule from the bottom.
func piCompacting(viewport string) bool {
	lines := strings.Split(viewport, "\n")
	var rules []int
	for i, ln := range lines {
		if isRuleLine(strings.TrimSpace(ln)) {
			rules = append(rules, i)
		}
	}
	if len(rules) < 2 {
		return false
	}
	for i := rules[len(rules)-2] - 1; i >= 0; i-- {
		if t := strings.TrimSpace(lines[i]); t != "" {
			return piCompactingLine.MatchString(t)
		}
	}
	return false
}
