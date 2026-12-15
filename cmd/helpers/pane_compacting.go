package helpers

import (
	"regexp"
	"strings"

	"github.com/Seraphli/tg-cli/cmd/stores"
)

// piCompactingLine is pi's compaction status line: a braille spinner frame, a space, then "Compacting context..."
// (manual /compact) or "Auto-compacting..." (threshold compaction).
var piCompactingLine = regexp.MustCompile(`^[\x{2800}-\x{28FF}] (Compacting context|Auto-compacting)\.\.\.`)

const codexOptionalForeground = `(?:\x1b\[(?:3[0-79]|9[0-7]|38;5;[0-9]{1,3}|38;2;(?:[0-9]{1,3};){2}[0-9]{1,3})m)?`

var (
	codexQueueEntry      = regexp.MustCompile(`^  (?:↳ |\? [0-9]+ questions? *$)`)
	codexStatusLine      = regexp.MustCompile(`^[•◦] (Working|Compacting context) \([0-9]+[hms](?: [0-9]+[hms])* • esc to interrupt\)(?:$| · )`)
	codexEscKey          = regexp.MustCompile(`\x1b\[(?:0;)?1m` + codexOptionalForeground + `esc\x1b\[(?:0;)?2m` + codexOptionalForeground + ` to interrupt\)`)
	codexQuotaLine       = regexp.MustCompile(`^⚠ (?:5h|daily|weekly|monthly|usage)(?: limit: [0-9]{1,3}% left(?: · (?:resets at [^·]+ · )?/status)?| [0-9]{1,3}% left)$`)
	codexQuotaForeground = regexp.MustCompile(`^(?: |\x1b\[[0-9;]*m)*\x1b\[(?:0;)?(?:3[0-7]|9[0-7]|38;5;[0-9]{1,3}|38;2;(?:[0-9]{1,3};){2}[0-9]{1,3})m⚠ `)
)

// codexBusyFromViewport checks the status line above the bottom-most composer. Codex can
// insert a queue of follow-up text or questions and a quota warning before the composer.
func codexBusyFromViewport(viewport string, titleBusy bool) stores.BusyState {
	styled := strings.Split(viewport, "\n")
	lines := strings.Split(sgrRe.ReplaceAllString(viewport, ""), "\n")
	i := len(lines) - 1
	for ; i >= 0 && lines[i] != "›" && !strings.HasPrefix(lines[i], "› "); i-- {
	}
	i--
	bordered := i >= 0 && isRuleLine(strings.TrimSpace(lines[i])) && strings.Trim(strings.TrimSpace(lines[i]), "─") == ""
	if bordered {
		i--
	}

	quota := i
	for ; quota >= 0 && strings.TrimSpace(lines[quota]) == ""; quota-- {
	}
	skippedQuota := quota >= 0 && codexQuotaLine.MatchString(strings.TrimSpace(lines[quota])) && codexQuotaForeground.MatchString(styled[quota])
	if skippedQuota {
		i = quota - 1
	}

	head, hasEntry := i, false
	for ; head >= 0 && (strings.TrimSpace(lines[head]) == "" || strings.HasPrefix(lines[head], "  ")); head-- {
		// Only one warning can belong to the current composer.
		if skippedQuota && strings.HasPrefix(strings.TrimSpace(lines[head]), "⚠ ") {
			break
		}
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
		if titleBusy && !bordered && !hasQueue && !skippedQuota && strings.HasPrefix(line, "• Compacting context (") {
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
