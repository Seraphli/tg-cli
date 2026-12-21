package notify

import (
	"regexp"
	"strings"
	"unicode/utf8"
)

// normalizeShellNewlines flattens a multi-line command into one line, quote-aware: a newline outside
// quotes is a top-level command separator (" ; "); a newline inside single/double quotes is argument
// content and becomes a single space (the quoted content is opaque and is truncated by the reducer).
// Quote tracking mirrors tokenizeCommand (single/double quotes; backslash escape inside double quotes).
func normalizeShellNewlines(cmd string) string {
	var b strings.Builder
	inSingle, inDouble := false, false
	runes := []rune(cmd)
	for i := 0; i < len(runes); i++ {
		r := runes[i]
		switch {
		case r == '\'' && !inDouble:
			inSingle = !inSingle
			b.WriteRune(r)
		case r == '\\' && inDouble && i+1 < len(runes):
			b.WriteRune(r)
			i++
			b.WriteRune(runes[i])
		case r == '"' && !inSingle:
			inDouble = !inDouble
			b.WriteRune(r)
		case r == '\n' && (inSingle || inDouble):
			b.WriteRune(' ')
		case r == '\n':
			b.WriteString(" ; ")
		default:
			b.WriteRune(r)
		}
	}
	return b.String()
}

// tokenizeCommand splits a shell command string into tokens, respecting single/double quotes.
// Recognizes &&, ||, ;, | as token boundaries even without surrounding spaces.
func tokenizeCommand(cmd string) []string {
	var tokens []string
	var current strings.Builder
	inSingle, inDouble := false, false
	runes := []rune(cmd)
	flush := func() {
		if current.Len() > 0 {
			tokens = append(tokens, current.String())
			current.Reset()
		}
	}
	for i := 0; i < len(runes); i++ {
		r := runes[i]
		switch {
		case r == '\'' && !inDouble:
			inSingle = !inSingle
			current.WriteRune(r)
		case r == '\\' && inDouble && i+1 < len(runes):
			current.WriteRune(r)
			i++
			current.WriteRune(runes[i])
		case r == '"' && !inSingle:
			inDouble = !inDouble
			current.WriteRune(r)
		case inSingle || inDouble:
			current.WriteRune(r)
		case r == ' ':
			flush()
		case r == '&' && i+1 < len(runes) && runes[i+1] == '&':
			flush()
			tokens = append(tokens, "&&")
			i++
		case r == '|' && i+1 < len(runes) && runes[i+1] == '|':
			flush()
			tokens = append(tokens, "||")
			i++
		case r == '|':
			flush()
			tokens = append(tokens, "|")
		case r == ';':
			flush()
			tokens = append(tokens, ";")
		default:
			current.WriteRune(r)
		}
	}
	flush()
	return tokens
}

// splitSubCommands splits a command line by shell operators (&&, ||, ;, |),
// using quote-aware tokenization. Returns alternating command/operator strings
// where odd indices are operators.
func splitSubCommands(cmd string) []string {
	tokens := tokenizeCommand(cmd)
	var parts []string
	var current []string
	for _, t := range tokens {
		if t == "&&" || t == "||" || t == ";" || t == "|" {
			if len(current) > 0 {
				parts = append(parts, strings.Join(current, " "))
				current = nil
			}
			parts = append(parts, t)
		} else {
			current = append(current, t)
		}
	}
	if len(current) > 0 {
		parts = append(parts, strings.Join(current, " "))
	}
	return parts
}

var flagRe = regexp.MustCompile(`^-[a-zA-Z]|^--[a-zA-Z]`)

// knownFlagArgs maps command names to flags that consume the next token as their value.
var knownFlagArgs = map[string]map[string]bool{
	"grep":   {"-A": true, "-B": true, "-C": true, "-m": true, "-f": true, "-e": true},
	"rg":     {"-A": true, "-B": true, "-C": true, "-m": true, "-g": true, "-t": true},
	"ssh":    {"-i": true, "-o": true, "-p": true, "-F": true, "-l": true, "-J": true, "-W": true},
	"scp":    {"-i": true, "-P": true, "-F": true},
	"curl":   {"-X": true, "-H": true, "-d": true, "-o": true, "-u": true, "--max-time": true},
	"find":   {"-name": true, "-iname": true, "-type": true, "-maxdepth": true, "-mindepth": true, "-path": true},
	"git":    {"-C": true, "-c": true},
	"sort":   {"-k": true, "-t": true},
	"awk":    {"-F": true, "-v": true},
	"sed":    {"-i": true, "-e": true},
	"xargs":  {"-I": true, "-n": true, "-P": true},
	"docker": {"-p": true, "-v": true, "-e": true, "-w": true, "--name": true, "--network": true},
	"tar":    {"-f": true, "-C": true},
}

// stripFlagsAware removes flag tokens and their value arguments from a token list.
// Returns (result, omitted) where omitted is true if any flags were removed.
func stripFlagsAware(cmdName string, tokens []string) ([]string, bool) {
	known := knownFlagArgs[cmdName]
	var result []string
	skip := false
	omitted := false
	for i, t := range tokens {
		if skip {
			skip = false
			continue
		}
		if strings.HasPrefix(t, "--") && strings.Contains(t, "=") {
			omitted = true
			continue
		}
		if flagRe.MatchString(t) {
			omitted = true
			if known != nil && known[t] && i+1 < len(tokens) {
				skip = true
			}
			continue
		}
		result = append(result, t)
	}
	return result, omitted
}

var pathRe = regexp.MustCompile(`(?:/home/\S+|~/\S+|/[a-z]+(?:/\S+){3,})`)

// compressPathsInText finds absolute paths in text and replaces them with tail-3.
// When a path is shortened, prepends "…/" to indicate omission.
func compressPathsInText(text string) string {
	return pathRe.ReplaceAllStringFunc(text, func(match string) string {
		trail := ""
		for len(match) > 0 {
			last := match[len(match)-1]
			if last == '"' || last == '\'' || last == ')' || last == ';' || last == ',' {
				trail = string(last) + trail
				match = match[:len(match)-1]
			} else {
				break
			}
		}
		compressed := TailPath(match, 3)
		if compressed != match {
			compressed = "…/" + compressed
		}
		return compressed + trail
	})
}

var redirectionRe = regexp.MustCompile(`^[0-9]*>`)

// isRedirection returns true if token looks like a shell redirection (2>/dev/null, >&2, >file, etc.)
func isRedirection(token string) bool {
	return redirectionRe.MatchString(token)
}

var standaloneRedirRe = regexp.MustCompile(`^[0-9]*>{1,2}$|^[0-9]*>&$`)

// filterRedirections removes redirection tokens from a slice.
// Returns (result, removedText) where removedText is the joined original redirection tokens that were dropped.
// Handles both attached (2>/dev/null) and separated (2> /dev/null) forms.
func filterRedirections(tokens []string) ([]string, string) {
	var result []string
	var removed []string
	skip := false
	for _, tok := range tokens {
		if skip {
			skip = false
			removed = append(removed, tok)
			continue
		}
		if isRedirection(tok) {
			removed = append(removed, tok)
			if standaloneRedirRe.MatchString(tok) {
				// Standalone redirection (e.g. "2>"): the next token is its target; skip and record it.
				skip = true
			}
			continue
		}
		result = append(result, tok)
	}
	return result, strings.Join(removed, " ")
}

// stripLeadingEnvAssignments removes leading VAR=value patterns from a sub-command string.
// Handles simple values (FOO=bar), quoted ("val"), single-quoted ('val'),
// command substitution $(cmd), and brace expansion ${var}.
// Operates on the raw string before tokenization to avoid splitting issues.
func stripLeadingEnvAssignments(s string) string {
	pos := 0
	for pos < len(s) {
		// Skip whitespace
		for pos < len(s) && s[pos] == ' ' {
			pos++
		}
		if pos >= len(s) {
			break
		}
		// Check for identifier followed by =
		start := pos
		if !(s[pos] >= 'A' && s[pos] <= 'Z' || s[pos] >= 'a' && s[pos] <= 'z' || s[pos] == '_') {
			break
		}
		for pos < len(s) && (s[pos] >= 'A' && s[pos] <= 'Z' || s[pos] >= 'a' && s[pos] <= 'z' || s[pos] >= '0' && s[pos] <= '9' || s[pos] == '_') {
			pos++
		}
		if pos >= len(s) || s[pos] != '=' {
			pos = start
			break
		}
		pos++ // skip '='
		// Skip the value
		if pos < len(s) && s[pos] == '"' {
			pos++
			for pos < len(s) {
				if s[pos] == '\\' && pos+1 < len(s) {
					pos += 2
				} else if s[pos] == '"' {
					pos++
					break
				} else {
					pos++
				}
			}
		} else if pos < len(s) && s[pos] == '\'' {
			pos++
			for pos < len(s) && s[pos] != '\'' {
				pos++
			}
			if pos < len(s) {
				pos++
			}
		} else if pos+1 < len(s) && s[pos] == '$' && s[pos+1] == '(' {
			pos += 2
			depth := 1
			for pos < len(s) && depth > 0 {
				if s[pos] == '(' {
					depth++
				} else if s[pos] == ')' {
					depth--
				}
				pos++
			}
		} else if pos+1 < len(s) && s[pos] == '$' && s[pos+1] == '{' {
			pos += 2
			depth := 1
			for pos < len(s) && depth > 0 {
				if s[pos] == '{' {
					depth++
				} else if s[pos] == '}' {
					depth--
				}
				pos++
			}
		} else {
			for pos < len(s) && s[pos] != ' ' {
				pos++
			}
		}
	}
	result := strings.TrimLeft(s[pos:], " ")
	return result
}

// cleanSubCommandParts replaces empty sub-command entries with "…" and preserves operators,
// maintaining the alternating cmd-op-cmd invariant.
func cleanSubCommandParts(parts []string) []string {
	var result []string
	for i, part := range parts {
		if i%2 == 0 {
			if strings.TrimSpace(part) == "" {
				// Empty sub-command: replace with … marker
				result = append(result, "…")
			} else {
				result = append(result, part)
			}
		} else {
			result = append(result, part)
		}
	}
	// Remove trailing operator if present (after … replacement)
	for len(result) > 0 && (result[len(result)-1] == "&&" || result[len(result)-1] == "||" || result[len(result)-1] == ";" || result[len(result)-1] == "|") {
		result = result[:len(result)-1]
	}
	// Remove leading operator if present
	for len(result) > 0 && (result[0] == "&&" || result[0] == "||" || result[0] == ";" || result[0] == "|") {
		result = result[1:]
	}
	// Collapse consecutive … markers separated by operators into single …
	var collapsed []string
	for i, part := range result {
		if i%2 == 0 && part == "…" && i > 0 && i < len(result)-1 {
			// Check if prev and next are both operators (i.e. "… op …" → skip middle)
			// Actually keep them: the operators show structure
			collapsed = append(collapsed, part)
		} else {
			collapsed = append(collapsed, part)
		}
	}
	// Now remove "… op …" sequences: replace with single "…"
	var final []string
	i := 0
	for i < len(collapsed) {
		if i+2 < len(collapsed) && collapsed[i] == "…" && collapsed[i+2] == "…" {
			// Merge: keep the operator between them? No — merge into single …
			final = append(final, "…")
			i += 3
			// Continue merging if next is also … op …
			for i+1 < len(collapsed) && (collapsed[i] == "&&" || collapsed[i] == "||" || collapsed[i] == ";" || collapsed[i] == "|") {
				if i+1 < len(collapsed) && collapsed[i+1] == "…" {
					i += 2
				} else {
					break
				}
			}
		} else {
			final = append(final, collapsed[i])
			i++
		}
	}
	return final
}

func cmdBasename(s string) string {
	if idx := strings.LastIndex(s, "/"); idx >= 0 {
		return s[idx+1:]
	}
	return s
}

// cmdDisplayName returns the basename of a command path for display.
// When the path was not already marked as shortened (i.e. doesn't start with "…/"),
// prepends "…/" to indicate the path was shortened from a longer form.
// If the path has no "/" or was already shortened, returns basename as-is.
func cmdDisplayName(rawBase string) string {
	base := cmdBasename(rawBase)
	if base == rawBase {
		// No path separator — already a bare name
		return base
	}
	if strings.HasPrefix(rawBase, "…/") {
		// Already marked as shortened by compressPathsInText — just return basename
		return base
	}
	// Path was shortened here; add …/ to indicate omission
	return "…/" + base
}

// truncateWithEllipsis truncates s to at most maxBytes bytes including the 3-byte "…" suffix.
func truncateWithEllipsis(s string, maxBytes int) string {
	if len(s) <= maxBytes {
		return s
	}
	limit := maxBytes - 3
	if limit <= 0 {
		return s[:maxBytes]
	}
	pos := 0
	for pos < len(s) {
		_, size := utf8.DecodeRuneInString(s[pos:])
		if pos+size > limit {
			break
		}
		pos += size
	}
	return s[:pos] + "…"
}

// truncateMiddle truncates s to at most maxRunes runes (including the 1-rune "…") by removing the middle.
// Suffix-biased: gives 2/3 of the budget to the end so tail keywords are preserved.
func truncateMiddle(s string, maxRunes int) string {
	if utf8.RuneCountInString(s) <= maxRunes {
		return s
	}
	if maxRunes <= 0 {
		return ""
	}
	if maxRunes == 1 {
		return "…"
	}
	available := maxRunes - 1 // reserve 1 rune for "…"
	frontBudget := available / 3
	if frontBudget < 1 {
		frontBudget = 1
	}
	backBudget := available - frontBudget
	frontPos, frontRunes := 0, 0
	for frontPos < len(s) && frontRunes < frontBudget {
		_, size := utf8.DecodeRuneInString(s[frontPos:])
		frontPos += size
		frontRunes++
	}
	backPos, backRunes := len(s), 0
	for backPos > 0 && backRunes < backBudget {
		_, size := utf8.DecodeLastRuneInString(s[:backPos])
		backPos -= size
		backRunes++
	}
	return s[:frontPos] + "…" + s[backPos:]
}

// stripInlineComment removes a trailing # comment from a line, respecting quotes.
// Only treats # as a comment when at position 0 or preceded by whitespace (foo#bar is NOT a comment).
// Returns (result, omitted) where omitted is true if a comment was stripped.
func stripInlineComment(line string) (string, bool) {
	inSingle, inDouble := false, false
	runes := []rune(line)
	for i, r := range runes {
		switch {
		case r == '\'' && !inDouble:
			inSingle = !inSingle
		case r == '"' && !inSingle:
			inDouble = !inDouble
		case r == '#' && !inSingle && !inDouble && (i == 0 || runes[i-1] == ' ' || runes[i-1] == '\t'):
			stripped := strings.TrimSpace(line[:len(string(runes[:i]))])
			return stripped, stripped != line
		}
	}
	return line, false
}

// stripShellComments removes shell comments from a multi-line command.
// Whole-line comments (lines starting with #) are discarded entirely.
// Inline comments (cmd # comment) are stripped, preserving the command part.
// Quote-aware: # inside quotes is not treated as a comment.
// Returns (result, omitted) where omitted is true if any comments were removed.
func stripShellComments(cmd string) (string, bool) {
	lines := strings.Split(cmd, "\n")
	var result []string
	omitted := false
	for _, line := range lines {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" {
			continue
		}
		if strings.HasPrefix(trimmed, "#") {
			omitted = true
			continue
		}
		cleaned, inlineOmitted := stripInlineComment(trimmed)
		if inlineOmitted {
			omitted = true
		}
		if cleaned != "" {
			result = append(result, cleaned)
		}
	}
	return strings.Join(result, "\n"), omitted
}

const compactMaxLen = 45

// compactLen returns the rune count of s, used for all budget length checks.
func compactLen(s string) int { return utf8.RuneCountInString(s) }

// tokenSeg represents a classified segment of a sub-command's argument list.
// isFlag is true for flag tokens (and their value when a known flag consumes one).
type tokenSeg struct {
	text   string
	isFlag bool
}

// classifyArgSegments classifies the arg tokens (tokens[1:]) of a sub-command into ordered
// segments, each marked as a flag span or a plain arg. Reuses the same detection as
// stripFlagsAware: --x=y inline, flagRe short/long flags, knownFlagArgs value-skipping.
// Each returned segment spans one logical unit (flag-only or flag+value pair, or a plain arg).
func classifyArgSegments(cmdName string, tokens []string) []tokenSeg {
	known := knownFlagArgs[cmdName]
	var segs []tokenSeg
	i := 0
	for i < len(tokens) {
		t := tokens[i]
		if strings.HasPrefix(t, "--") && strings.Contains(t, "=") {
			segs = append(segs, tokenSeg{text: t, isFlag: true})
			i++
			continue
		}
		if flagRe.MatchString(t) {
			if known != nil && known[t] && i+1 < len(tokens) {
				segs = append(segs, tokenSeg{text: t + " " + tokens[i+1], isFlag: true})
				i += 2
			} else {
				segs = append(segs, tokenSeg{text: t, isFlag: true})
				i++
			}
			continue
		}
		segs = append(segs, tokenSeg{text: t, isFlag: false})
		i++
	}
	return segs
}

// subCmdModel is the internal model used by reduceToBudget for one sub-command part.
type subCmdModel struct {
	leadMarker  bool   // true when a leading "… " prefix exists (env/comment omission)
	name        string // command name (tokens[0])
	segs        []tokenSeg
	trailMarker bool // true when a trailing " …" suffix exists (redirection removal)
	removed     []bool
}

// renderModels joins all subCmdModel entries with their operators into a single string.
// Applies cmdDisplayName to command names to shorten path-like names.
// Cross-command merge: whenever a token ends with "…" and the next token (after an operator)
// is a standalone "…", drop the operator and the standalone "…" (absorbed by the trailing "…").
// Also deduplicates consecutive standalone "…" tokens. Applied repeatedly until stable.
func renderModels(models []*subCmdModel, ops []string) string {
	// Build interleaved token list: [cmd0, op0, cmd1, op1, cmd2, ...]
	// Each cmd is its rendered string.
	type piece struct {
		text string
		isOp bool
	}
	var pieces []piece
	for i, m := range models {
		var tokens []string
		if m.leadMarker {
			tokens = append(tokens, "…")
		}
		tokens = append(tokens, cmdDisplayName(m.name))
		// Collect contiguous runs of removed segs; emit "…" only if run is > 1 rune.
		var runTexts []string
		for j, seg := range m.segs {
			if m.removed[j] {
				runTexts = append(runTexts, seg.text)
			} else {
				if len(runTexts) > 0 {
					runText := strings.Join(runTexts, " ")
					if utf8.RuneCountInString(runText) > 1 {
						tokens = append(tokens, "…")
					} else {
						tokens = append(tokens, runTexts...)
					}
					runTexts = runTexts[:0]
				}
				tokens = append(tokens, seg.text)
			}
		}
		// Flush any pending run at end of segs.
		if len(runTexts) > 0 {
			runText := strings.Join(runTexts, " ")
			if utf8.RuneCountInString(runText) > 1 {
				tokens = append(tokens, "…")
			} else {
				tokens = append(tokens, runTexts...)
			}
		}
		part := strings.Join(tokens, " ")
		// Only append trailMarker if the part does not already end with "…"
		// (avoids intra-command "… …" when a removed-seg run ends the tokens).
		if m.trailMarker && !strings.HasSuffix(part, "…") {
			part += " …"
		}
		pieces = append(pieces, piece{part, false})
		if i < len(ops) {
			pieces = append(pieces, piece{ops[i], true})
		}
	}

	// Cross-command collapse: if left cmd ends with "…" and right cmd is exactly "…",
	// drop the operator between them and the standalone "…" (it is covered by left's trailing "…").
	// Repeat until stable.
	for {
		changed := false
		var next []piece
		i := 0
		for i < len(pieces) {
			p := pieces[i]
			// Check pattern: non-op ending in "…", followed by op, followed by standalone "…"
			if !p.isOp && strings.HasSuffix(p.text, "…") &&
				i+2 < len(pieces) && pieces[i+1].isOp && pieces[i+2].text == "…" && !pieces[i+2].isOp {
				// Absorb: keep left cmd, drop op and standalone "…"
				next = append(next, p)
				i += 3
				changed = true
				continue
			}
			next = append(next, p)
			i++
		}
		pieces = next
		if !changed {
			break
		}
	}

	// Deduplicate consecutive standalone "…" cmd pieces (separated by operators).
	for {
		changed := false
		var next []piece
		i := 0
		for i < len(pieces) {
			p := pieces[i]
			// Check: standalone "…" cmd followed by op followed by standalone "…" cmd → merge
			if !p.isOp && p.text == "…" &&
				i+2 < len(pieces) && pieces[i+1].isOp && pieces[i+2].text == "…" && !pieces[i+2].isOp {
				next = append(next, p)
				i += 3
				changed = true
				continue
			}
			next = append(next, p)
			i++
		}
		pieces = next
		if !changed {
			break
		}
	}

	// Join all pieces with spaces.
	var sb strings.Builder
	for i, p := range pieces {
		if i > 0 {
			sb.WriteByte(' ')
		}
		sb.WriteString(p.text)
	}
	// Final pass: collapse any "… …" sequences (ellipses separated only by spaces)
	// into a single "…". Repeat until stable to handle runs of three or more.
	result := sb.String()
	for strings.Contains(result, "… …") {
		result = strings.ReplaceAll(result, "… …", "…")
	}
	return result
}

// reduceToBudget implements command-first graduated omission via layer-jump + restore-to-fill.
// It takes the already noise-stripped parts (alternating cmd/op from splitSubCommands) and
// trims the minimum necessary to fit within maxLen, marking every removed span with "…".
// Algorithm: Stage A (omit all args → restore from ends) → Stage B (omit middle commands →
// restore from ends) → final hard cap via truncateMiddle.
func reduceToBudget(parts []string, maxLen int) string {
	// Separate sub-commands (even indices) and operators (odd indices).
	var cmds []string
	var ops []string
	for i, p := range parts {
		if i%2 == 0 {
			cmds = append(cmds, p)
		} else {
			ops = append(ops, p)
		}
	}
	// Build models.
	models := make([]*subCmdModel, len(cmds))
	for i, cmd := range cmds {
		m := &subCmdModel{}
		// Detect leading "… " or standalone "…" marker.
		work := cmd
		if work == "…" {
			m.name = "…"
			m.removed = []bool{}
			models[i] = m
			continue
		}
		if strings.HasPrefix(work, "… ") {
			m.leadMarker = true
			work = work[len("… "):]
		}
		// Detect trailing " …" from redirection removal.
		if strings.HasSuffix(work, " …") {
			m.trailMarker = true
			work = work[:len(work)-len(" …")]
		}
		tokens := tokenizeCommand(work)
		if len(tokens) == 0 {
			m.name = "…"
			m.removed = []bool{}
			models[i] = m
			continue
		}
		m.name = tokens[0]
		if len(tokens) > 1 {
			m.segs = classifyArgSegments(m.name, tokens[1:])
		}
		m.removed = make([]bool, len(m.segs))
		models[i] = m
	}

	// isHostArg identifies tokens that are host args (user@host) — never truncate these.
	isHostArg := func(text string) bool {
		return strings.Contains(text, "@") && !strings.ContainsAny(text, "\"' ")
	}

	// isDotPlaceholder identifies models that are standalone "…" placeholders.
	isDotPlaceholder := func(m *subCmdModel) bool {
		return m.name == "…" && !m.leadMarker && !m.trailMarker && len(m.segs) == 0
	}

	// Rule 1: check full render.
	full := renderModels(models, ops)
	if compactLen(full) <= maxLen {
		return full
	}

	// Stage A: omit ALL args (flags + plain args) in every model. Keep command names.
	for _, m := range models {
		for j := range m.removed {
			m.removed[j] = true
		}
	}

	// restoreSegsToFill restores segs of model m one by one to fill the budget.
	// Priority: key args (host) first, then short-to-long for everything else.
	// When a seg doesn't fit whole, middle-truncate the LONGEST remaining non-key arg to fill, then STOP.
	restoreSegsToFill := func(m *subCmdModel, snapshot []bool) {
		// Restore from snapshot (all removed).
		copy(m.removed, snapshot)
		// Build restore priority: key args first, then by length ascending (shortest first).
		type segItem struct {
			j      int
			length int
			isKey  bool
		}
		var items []segItem
		for j, seg := range m.segs {
			items = append(items, segItem{j, compactLen(seg.text), isHostArg(seg.text)})
		}
		// Sort: key args first, then shorter first.
		for i := 0; i < len(items)-1; i++ {
			for jj := i + 1; jj < len(items); jj++ {
				a, b := items[i], items[jj]
				if b.isKey && !a.isKey {
					items[i], items[jj] = items[jj], items[i]
				} else if !b.isKey && !a.isKey && b.length < a.length {
					items[i], items[jj] = items[jj], items[i]
				}
			}
		}
		// Restore segs one by one in priority order.
		for _, it := range items {
			m.removed[it.j] = false
			cur := renderModels(models, ops)
			if compactLen(cur) <= maxLen {
				continue // fits, keep restoring
			}
			// This seg causes overflow. If it's a key arg, revert and stop — can't truncate it.
			if it.isKey {
				m.removed[it.j] = true
				return
			}
			// Find the longest non-key restored seg to middle-truncate.
			bestSi := -1
			bestLen := 0
			for j, seg := range m.segs {
				if m.removed[j] || isHostArg(seg.text) {
					continue
				}
				if compactLen(seg.text) > bestLen {
					bestLen = compactLen(seg.text)
					bestSi = j
				}
			}
			if bestSi < 0 {
				m.removed[it.j] = true
				return
			}
			excess := compactLen(cur) - maxLen
			newLen := bestLen - excess
			if newLen < 4 {
				newLen = 4
			}
			origText := m.segs[bestSi].text
			m.segs[bestSi].text = truncateMiddle(origText, newLen)
			if compactLen(renderModels(models, ops)) > maxLen {
				// Still over — revert the truncation attempt and remove the newly-added seg.
				// Keep any segs that were already restored before this iteration.
				m.segs[bestSi].text = origText
				m.removed[it.j] = true
			}
			return // stop after truncation attempt
		}
	}

	stageArender := renderModels(models, ops)
	if compactLen(stageArender) <= maxLen {
		// Stage A fits: restore args from both ends toward the middle to fill budget.
		n := len(models)
		// Build restore order: 0, n-1, 1, n-2, 2, n-3, ...
		order := make([]int, 0, n)
		lo, hi := 0, n-1
		for lo <= hi {
			order = append(order, lo)
			if hi != lo {
				order = append(order, hi)
			}
			lo++
			hi--
		}
		for _, idx := range order {
			m := models[idx]
			if len(m.segs) == 0 {
				continue
			}
			// Save current removed state.
			snapshot := make([]bool, len(m.removed))
			copy(snapshot, m.removed)
			// Try full restore of this command's args.
			for j := range m.removed {
				m.removed[j] = false
			}
			if compactLen(renderModels(models, ops)) <= maxLen {
				// Full restore fits — keep and continue to next command.
				continue
			}
			// Full restore overflows — restore segment-by-segment to fill budget.
			restoreSegsToFill(m, snapshot)
			// Stop after partial restore — budget is now filled or we hit a limit.
			break
		}
		return renderModels(models, ops)
	}

	// Stage A still too long → Stage B.
	// Stage B: omit middle commands (args already all removed).
	// Keep first and last non-placeholder as anchors; mark middles as omitted placeholders.
	// renderModels will collapse adjacent "…" tokens.
	{
		firstAnchor, lastAnchor := -1, -1
		for i, m := range models {
			if !isDotPlaceholder(m) {
				if firstAnchor < 0 {
					firstAnchor = i
				}
				lastAnchor = i
			}
		}
		if firstAnchor < 0 {
			// No real anchors at all.
			out := renderModels(models, ops)
			if compactLen(out) > maxLen {
				out = truncateMiddle(out, maxLen)
			}
			return out
		}

		// Mark all middle models (between anchors) as dot placeholders.
		// Only replace a command with "…" if its rendered text is > 1 rune;
		// a 1-rune span kept verbatim (replacing with the 1-rune "…" saves nothing).
		for i := firstAnchor + 1; i < lastAnchor; i++ {
			if !isDotPlaceholder(models[i]) {
				rendered := renderModels([]*subCmdModel{models[i]}, nil)
				if utf8.RuneCountInString(rendered) > 1 {
					models[i] = &subCmdModel{name: "…", removed: []bool{}}
				}
			}
		}

		stageBrender := renderModels(models, ops)
		if compactLen(stageBrender) <= maxLen {
			// Under-filled: restore from both ends toward the middle.
			// Collect middle indices in order: nearest anchors first, inward.
			var middles []int
			for i := firstAnchor + 1; i < lastAnchor; i++ {
				middles = append(middles, i)
			}
			// Build restore order: outer (near anchors) first, then inward.
			// From left: firstAnchor+1, firstAnchor+2, ...
			// From right: lastAnchor-1, lastAnchor-2, ...
			// Interleave: left then right, inward.
			restoreOrder := make([]int, 0, len(middles))
			ml, mr := 0, len(middles)-1
			for ml <= mr {
				restoreOrder = append(restoreOrder, middles[ml])
				if mr != ml {
					restoreOrder = append(restoreOrder, middles[mr])
				}
				ml++
				mr--
			}
			// We need the original models to restore from. But we replaced them with dots.
			// Rebuild from the original parts.
			origModels := make([]*subCmdModel, len(cmds))
			for i, cmd := range cmds {
				m := &subCmdModel{}
				work := cmd
				if work == "…" {
					m.name = "…"
					m.removed = []bool{}
					origModels[i] = m
					continue
				}
				if strings.HasPrefix(work, "… ") {
					m.leadMarker = true
					work = work[len("… "):]
				}
				if strings.HasSuffix(work, " …") {
					m.trailMarker = true
					work = work[:len(work)-len(" …")]
				}
				tokens := tokenizeCommand(work)
				if len(tokens) == 0 {
					m.name = "…"
					m.removed = []bool{}
					origModels[i] = m
					continue
				}
				m.name = tokens[0]
				if len(tokens) > 1 {
					m.segs = classifyArgSegments(m.name, tokens[1:])
				}
				m.removed = make([]bool, len(m.segs))
				// Keep all args removed for restored models in stage B.
				for j := range m.removed {
					m.removed[j] = true
				}
				origModels[i] = m
			}

			for _, idx := range restoreOrder {
				// Un-omit: replace dot placeholder with the original model (args still removed).
				models[idx] = origModels[idx]
				if compactLen(renderModels(models, ops)) <= maxLen {
					continue
				}
				// Overflows — revert. Only revert to "…" if doing so actually saves runes.
				origRendered := renderModels([]*subCmdModel{origModels[idx]}, nil)
				if utf8.RuneCountInString(origRendered) > 1 {
					models[idx] = &subCmdModel{name: "…", removed: []bool{}}
				}
				// If origRendered is 1 rune, keep the restored model (it can't be shorter).
				break
			}
			return renderModels(models, ops)
		}

		// Even first+last+"…" too long → hard cap.
		out := stageBrender
		if compactLen(out) > maxLen {
			out = truncateMiddle(out, maxLen)
		}
		return out
	}
}

// stripContinuation merges shell line-continuation sequences (\<newline>) into a
// single logical line so downstream ";" joining does not produce bare flags after ";".
func stripContinuation(cmd string) string {
	lines := strings.Split(cmd, "\n")
	var result []string
	cont := false // previous physical line ended with "\"
	for _, line := range lines {
		trimmed := strings.TrimRight(line, " \t")
		isCont := strings.HasSuffix(trimmed, "\\")
		if isCont {
			trimmed = strings.TrimRight(trimmed[:len(trimmed)-1], " \t")
		}
		if cont && len(result) > 0 {
			// Continuation: fold into the previous logical line with a single space.
			piece := strings.TrimLeft(trimmed, " \t")
			if result[len(result)-1] == "" {
				result[len(result)-1] = piece
			} else if piece != "" {
				result[len(result)-1] += " " + piece
			}
		} else {
			result = append(result, trimmed)
		}
		cont = isCont
	}
	return strings.Join(result, "\n")
}

// stripHeredocBody removes heredoc body content from multi-line commands.
// Only activates when << is an actual unquoted shell heredoc operator.
// Appends " …" to the first line to indicate body was omitted.
func stripHeredocBody(cmd string) string {
	firstLine := cmd
	if idx := strings.Index(cmd, "\n"); idx >= 0 {
		firstLine = cmd[:idx]
	} else {
		return cmd
	}
	inSingle, inDouble := false, false
	found := false
	for i, r := range firstLine {
		switch {
		case r == '\'' && !inDouble:
			inSingle = !inSingle
		case r == '"' && !inSingle:
			inDouble = !inDouble
		case r == '<' && !inSingle && !inDouble && i+1 < len(firstLine) && firstLine[i+1] == '<':
			found = true
		}
	}
	if !found {
		return cmd
	}
	return firstLine + " …"
}

// CompactBashCommand applies multi-level simplification to a Bash command for compact display.
// maxLen governs the character (rune) budget; <=0 defaults to compactMaxLen.
func CompactBashCommand(cmd string, maxLen int) string {
	if maxLen <= 0 {
		maxLen = compactMaxLen
	}
	cmd, commentsOmitted := stripShellComments(cmd)
	if cmd == "" {
		if commentsOmitted {
			return "…"
		}
		return "…"
	}
	cmd = stripHeredocBody(cmd)
	cmd = stripContinuation(cmd)
	// Flatten multi-line commands quote-awarely: out-of-quote newline => " ; "; in-quote newline => space.
	cmd = normalizeShellNewlines(cmd)
	result := strings.Join(strings.Fields(cmd), " ")
	// Filter redirection tokens before path compression; track env and redirection omissions
	{
		subCmds := splitSubCommands(result)
		var filtered []string
		for i, part := range subCmds {
			if i%2 == 1 {
				filtered = append(filtered, part)
				continue
			}
			stripped := stripLeadingEnvAssignments(part)
			hadEnv := len(stripped) < len(part)
			tokens := tokenizeCommand(stripped)
			clean, removedRedir := filterRedirections(tokens)
			if len(clean) == 0 {
				// Entire sub-command was env or redirections
				filtered = append(filtered, "…")
				continue
			}
			text := strings.Join(clean, " ")
			if hadEnv {
				text = "… " + text
			}
			// Append removed redirection: use "…" only if removed text is > 1 rune.
			if utf8.RuneCountInString(removedRedir) > 1 {
				text = text + " …"
			} else if removedRedir != "" {
				text = text + " " + removedRedir
			}
			filtered = append(filtered, text)
		}
		filtered = cleanSubCommandParts(filtered)
		result = strings.Join(filtered, " ")
	}
	if result == "" || result == "…" {
		// Prepend comment marker if comments were also removed
		if commentsOmitted && result == "" {
			return "…"
		}
		return "…"
	}
	// Prepend … for removed comments if not already starting with …
	if commentsOmitted && !strings.HasPrefix(result, "…") {
		result = "… " + result
	}
	result = compressPathsInText(result)
	if compactLen(result) <= maxLen {
		return result
	}
	return reduceToBudget(splitSubCommands(result), maxLen)
}
