package helpers

import "regexp"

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
