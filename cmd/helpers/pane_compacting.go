package helpers

import (
	"regexp"
	"strings"

	"github.com/Seraphli/tg-cli/cmd/stores"
)

// piCompactingLine is pi's compaction status line: a braille spinner frame, a space, then "Compacting context..."
// (manual /compact) or "Auto-compacting..." (threshold compaction).
var piCompactingLine = regexp.MustCompile(`^[\x{2800}-\x{28FF}] (Compacting context|Auto-compacting)\.\.\.`)

var (
	codexQueueEntry = regexp.MustCompile(`^  (?:↳ |\? [0-9]+ questions? *$)`)
	codexStatusLine = regexp.MustCompile(`^[•◦] (Working|Compacting context) \([0-9]+[hms](?: [0-9]+[hms])* • esc to interrupt\)(?:$| · )`)
	codexEscKey     = regexp.MustCompile(`\x1b\[(?:0;)?1mesc\x1b\[(?:0;)?2m to interrupt\)`)
)

// codexBusyFromViewport checks the status line above the bottom-most composer. Codex can
// insert a queue of follow-up text or questions between the status and the composer.
func codexBusyFromViewport(viewport string, titleBusy bool) stores.BusyState {
	styled := strings.Split(viewport, "\n")
	lines := strings.Split(sgrRe.ReplaceAllString(viewport, ""), "\n")
	i := len(lines) - 1
	for ; i >= 0 && lines[i] != "›" && !strings.HasPrefix(lines[i], "› "); i-- {
	}
	i--

	head, hasEntry := i, false
	for ; head >= 0 && (strings.TrimSpace(lines[head]) == "" || strings.HasPrefix(lines[head], "  ")); head-- {
		hasEntry = hasEntry || codexQueueEntry.MatchString(lines[head])
	}
	hasQueue := head >= 0 && hasEntry && strings.TrimRight(lines[head], " ") == "• Queued follow-up inputs"
	if hasQueue {
		i = head - 1
	}

	for ; i >= 0; i-- {
		line := strings.TrimSpace(lines[i])
		if line == "" || strings.HasPrefix(line, "└ ") {
			continue
		}
		// The bold Esc key and dim suffix distinguish a live status from a transcript quote.
		if match := codexStatusLine.FindStringSubmatch(line); match != nil && codexEscKey.MatchString(styled[i]) {
			if match[1] == "Compacting context" {
				return stores.BusyCompacting
			}
			return stores.BusyWorking
		}
		// Preserve the older compaction check at its original position under a spinner title.
		if titleBusy && !hasQueue && strings.HasPrefix(line, "• Compacting context (") {
			return stores.BusyCompacting
		}
		break
	}
	if titleBusy {
		return stores.BusyWorking
	}
	return stores.BusyIdle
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
