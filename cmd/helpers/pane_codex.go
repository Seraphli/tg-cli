package helpers

import (
	"strings"

	"github.com/Seraphli/tg-cli/cmd/stores"
)

// codexComposerHasText reports whether the codex composer (a line led by the "›" prompt char) currently
// shows our pasted snippet — the compose-confirm predicate for the f29 C codex-slash transaction. Scans
// bottom-up so the live composer line (nearest the bottom) is matched, mirroring the phase2 prompt scan.
func codexComposerHasText(pane, snippet string) bool {
	lines := strings.Split(pane, "\n")
	for i := len(lines) - 1; i >= 0; i-- {
		raw := strings.TrimRight(lines[i], " \t")
		j := strings.Index(raw, "›")
		if j < 0 {
			continue
		}
		after := strings.TrimLeft(raw[j+len("›"):], " \xc2\xa0")
		if after != "" && strings.Contains(after, snippet) {
			return true
		}
	}
	return false
}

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
