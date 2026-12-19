package helpers

import (
	"errors"
	"fmt"
	"html"
	"slices"
	"sort"
	"strings"
	"unicode/utf8"

	"github.com/Seraphli/tg-cli/internal/markdown"
	"github.com/Seraphli/tg-cli/internal/telegram"
)

const (
	richMaxBytes = 32_000
	richMaxRunes = 32_768
)

var (
	// ErrRichPageLimit indicates that a rich HTML request exceeds a size limit.
	ErrRichPageLimit = errors.New("rich page limit exceeded")
	// ErrLegacyPageLimit indicates that an ordinary HTML request exceeds its rune limit.
	ErrLegacyPageLimit = telegram.ErrLegacyPageLimit
)

// EffectiveRichRunes applies the default and Telegram's hard ceiling to a configured page budget.
func EffectiveRichRunes(configured int) int {
	if configured <= 0 {
		return 30_000
	}
	return min(configured, richMaxRunes)
}

func checkFinalRichHTML(html string, maxRunes int) error {
	if len(html) > richMaxBytes {
		return fmt.Errorf("%w: %d UTF-8 bytes, limit %d", ErrRichPageLimit, len(html), richMaxBytes)
	}
	if runes := utf8.RuneCountInString(html); runes > maxRunes {
		return fmt.Errorf("%w: %d runes, limit %d", ErrRichPageLimit, runes, maxRunes)
	}
	if blocks := countBlocks(html); blocks > richBlockLimit {
		return fmt.Errorf("%w: %d blocks, limit %d", ErrRichPageLimit, blocks, richBlockLimit)
	}
	return nil
}

// CheckRichPageHTML sizes a wrapped page after finalization with the widest possible archive ID.
func CheckRichPageHTML(html string, maxRunes int) error {
	return checkFinalRichHTML(FinalizeRichHTMLWithID(html, splitWorstCaseArchiveID), EffectiveRichRunes(maxRunes))
}

// CheckLegacyPageHTML checks the complete HTML text of a legacy request.
func CheckLegacyPageHTML(html string) error {
	if runes := utf8.RuneCountInString(html); runes > legacyMaxRunes {
		return fmt.Errorf("%w: %d runes, limit %d", ErrLegacyPageLimit, runes, legacyMaxRunes)
	}
	return nil
}

type PageSourceMode uint8

const (
	PagePlainText PageSourceMode = iota
	PageHTML
	PageMarkdown
)

type PageFormat uint8

const (
	PageRich PageFormat = iota
	PageLegacy
)

// SourcePage identifies a half-open UTF-8 byte range in the original source and
// contains its wrapped HTML before any transport finalization.
type SourcePage struct {
	Start, End int
	HTML       string
}

// BuildSourcePages wraps and checks pages against the target transport budget.
// wrap receives the range with its body in HTML (raw text for PagePlainText).
// The page number is 1-based. A total of 1 means no page number should be added.
// When sizing multiple pages, both numbers temporarily use the widest possible value.
// Use the source offsets to decide whether to add first- or last-page content.
func BuildSourcePages(source string, mode PageSourceMode, format PageFormat, maxRunes int, wrap func(page SourcePage, number, total int) string) ([]SourcePage, error) {
	return BuildSourcePagesFrom(source, 0, mode, format, maxRunes, wrap)
}

// BuildSourcePagesFrom repaginates a suffix using the original byte coordinates
// and any HTML tags or Markdown fence active at the starting cut.
func BuildSourcePagesFrom(source string, offset int, mode PageSourceMode, format PageFormat, maxRunes int, wrap func(page SourcePage, number, total int) string) ([]SourcePage, error) {
	build := func(start, end sourceCut, number, total int) (SourcePage, error) {
		page := SourcePage{Start: start.offset, End: end.offset, HTML: renderSourceSlice(source, start, end, mode, format)}
		page.HTML = wrap(page, number, total)
		if format == PageLegacy {
			return page, CheckLegacyPageHTML(page.HTML)
		}
		return page, CheckRichPageHTML(page.HTML, maxRunes)
	}
	var cuts []sourceCut
	start := 0
	first := sourceCut{}
	last := sourceCut{offset: len(source)}
	if offset != 0 {
		cuts = sourcePageCuts(source, mode)
		start = sourceCutIndex(cuts, offset)
		if start == -1 {
			return nil, fmt.Errorf("invalid source start byte %d", offset)
		}
		first, last = cuts[start], cuts[len(cuts)-1]
	}
	single, err := build(first, last, 1, 1)
	if err == nil {
		return []SourcePage{single}, nil
	}
	if offset == len(source) {
		return nil, err
	}

	if cuts == nil {
		cuts = sourcePageCuts(source, mode)
	}
	if mode == PageHTML && format == PageRich {
		cuts = richDetailCuts(source, cuts, start)
		if cuts[len(cuts)-1].offset != len(source) {
			return nil, ErrRichPageLimit
		}
	}
	upper := utf8.RuneCountInString(source[offset:]) + 1
	ends := make([]int, 0, 2)
	for index := start; index < len(cuts)-1; {
		end, err := fittingSourceEnd(cuts, index, func(end int) error {
			_, err := build(cuts[index], cuts[end], upper, upper)
			return err
		})
		if err != nil {
			return nil, fmt.Errorf("source byte %d: %w", cuts[index].offset, err)
		}
		ends = append(ends, end)
		index = end
	}
	pages := make([]SourcePage, 0, len(ends))
	for i, end := range ends {
		page, err := build(cuts[start], cuts[end], i+1, len(ends))
		if err != nil {
			return nil, fmt.Errorf("page %d/%d: %w", i+1, len(ends), err)
		}
		pages = append(pages, page)
		start = end
	}
	return pages, nil
}

// RenderSourceRange renders the same original byte range in another format,
// retaining any HTML tags or Markdown fences that span the range.
func RenderSourceRange(source string, mode PageSourceMode, format PageFormat, start, end int) (string, error) {
	if start < 0 || end > len(source) || end < start {
		return "", fmt.Errorf("invalid source range [%d, %d)", start, end)
	}
	if start == 0 && end == len(source) {
		return renderSourceSlice(source, sourceCut{}, sourceCut{offset: end}, mode, format), nil
	}
	if mode == PagePlainText {
		if (start == len(source) || utf8.RuneStart(source[start])) && (end == len(source) || utf8.RuneStart(source[end])) {
			return source[start:end], nil
		}
		return "", fmt.Errorf("invalid UTF-8 source range [%d, %d)", start, end)
	}
	cuts := sourcePageCuts(source, mode)
	first, last := sourceCutIndex(cuts, start), sourceCutIndex(cuts, end)
	if first == -1 || last == -1 {
		return "", fmt.Errorf("invalid source range [%d, %d)", start, end)
	}
	return renderSourceSlice(source, cuts[first], cuts[last], mode, format), nil
}

func sourceCutIndex(cuts []sourceCut, offset int) int {
	index := sort.Search(len(cuts), func(i int) bool { return cuts[i].offset >= offset })
	if index == len(cuts) || cuts[index].offset != offset {
		return -1
	}
	return index
}

type cutPriority uint8

const (
	runeCut cutPriority = iota
	lineCut
	paragraphCut
)

type sourceCut struct {
	offset   int
	priority cutPriority
	tags     *sourceTag
	fence    *sourceFence
	bodyEnd  int
}

type sourceTag struct {
	name, opening string
	parent        *sourceTag
	start         int
	summary       string
	summaryEnd    int
	lastBody      int
}

type sourceFence struct {
	start, contentStart, contentEnd, end int
	marker, language                     string
}

// Probe nearby cuts first so a long source does not have to be rendered in
// full for each page. Every chosen cut has passed the actual wrapping check.
func fittingSourceEnd(cuts []sourceCut, start int, check func(int) error) (int, error) {
	// A continuation may start before blank lines inside a details block.
	// Skip those prefixes before probing sizes, including during backtracking.
	first := start + 1
	for first < len(cuts) && cuts[first].bodyEnd != 0 && cuts[first].bodyEnd <= cuts[start].offset {
		first++
	}
	if first == len(cuts) {
		return 0, ErrRichPageLimit
	}
	best := first
	if err := check(best); err != nil {
		return 0, err
	}
	last := len(cuts) - 1
	for best < last {
		next := best + min(best-start, last-best)
		if check(next) == nil {
			best = next
			continue
		}
		best += sort.Search(next-best-1, func(i int) bool { return check(best+i+1) != nil })
		break
	}
	if best == last {
		return best, nil
	}
	floor := cuts[best].offset - (cuts[best].offset-cuts[start].offset)/5
	line := 0
	for end := best; end >= first && cuts[end].offset >= floor; end-- {
		if cuts[end].priority == paragraphCut && check(end) == nil {
			return end, nil
		}
		if line == 0 && cuts[end].priority == lineCut && check(end) == nil {
			line = end
		}
	}
	if line > 0 {
		return line, nil
	}
	return best, nil
}

// Exclude cuts that leave either half of a details block without body text.
// Only compact the rich pagination candidates, never the coordinate lookup
// used by RenderSourceRange. The size search then sees no holes at summaries.
func richDetailCuts(source string, cuts []sourceCut, start int) []sourceCut {
	if !slices.ContainsFunc(cuts, func(c sourceCut) bool { return c.tags != nil && c.tags.name == "details" }) {
		return cuts
	}
	var bodyEnd int
	for i := 1; i < len(cuts); i++ {
		cut := &cuts[i]
		atom := source[cuts[i-1].offset:cut.offset]
		text := atom[0] != '<' && strings.TrimSpace(html.UnescapeString(atom)) != ""
		for tag := cut.tags; tag != nil; tag = tag.parent {
			if tag.name == "summary" {
				text = false
			}
			if tag.name == "details" && text {
				tag.lastBody = cut.offset
			}
		}
		if text {
			bodyEnd = cut.offset
		}
		cut.bodyEnd = bodyEnd
	}
	out := cuts[:start+1]
	for _, cut := range cuts[start+1:] {
		valid := cut.bodyEnd != 0
		for tag := cut.tags; tag != nil; tag = tag.parent {
			if tag.name == "details" && (cut.bodyEnd <= tag.start || cut.offset >= tag.lastBody) {
				valid = false
				break
			}
		}
		if valid {
			out = append(out, cut)
		}
	}
	return out
}

func sourcePageCuts(source string, mode PageSourceMode) []sourceCut {
	cuts := []sourceCut{{}}
	var tags *sourceTag
	var fence *sourceFence
	previousLineBreak := false
	for i := 0; i < len(source); {
		priority := runeCut
		_, width := utf8.DecodeRuneInString(source[i:])
		end := i + width
		lineBreak := source[i] == '\n'
		if mode == PageMarkdown && (i == 0 || source[i-1] == '\n') {
			marker, info, lineEnd := readFenceLine(source, i)
			if fence != nil && strings.HasPrefix(marker, fence.marker) && info == "" {
				fence.contentEnd, fence.end = i, lineEnd
				fence = nil
				end, priority = lineEnd, paragraphCut
			} else if fence == nil && marker != "" && (marker[0] != '`' || !strings.Contains(info, "`")) {
				cuts[len(cuts)-1].priority = paragraphCut
				fence = &sourceFence{i, lineEnd, len(source), len(source), marker, info}
				if lineEnd < len(source) {
					i = lineEnd
					previousLineBreak = false
					continue
				}
				end = lineEnd
			}
		}
		if fence == nil && mode != PagePlainText && priority != paragraphCut {
			switch source[i] {
			case '&':
				end = max(end, i+htmlEntityEnd(source[i:]))
			case '<':
				tag := readHTMLTag(source[i:])
				if tag.end > 0 {
					end = i + tag.end
					lineBreak = tag.name == "br"
					if mode == PageHTML {
						if tag.closing {
							if tag.name == "summary" && tags != nil && tags.name == "summary" && tags.parent != nil && tags.parent.name == "details" {
								tags.parent.summary = source[tags.start:end]
								tags.parent.summaryEnd = end
							}
							tags = closeSourceTag(tags, tag.name)
						} else if !tag.void && trackedSourceTag(tag.name) {
							tags = &sourceTag{name: tag.name, opening: source[i:end], parent: tags, start: i}
						}
						if tag.closing && isRichBlock(tag.name) || tag.name == "hr" {
							priority = paragraphCut
						}
					}
				}
			}
		}
		if lineBreak && priority == runeCut {
			priority = lineCut
			if previousLineBreak {
				priority = paragraphCut
			}
		}
		cuts = append(cuts, sourceCut{offset: end, priority: priority, tags: tags, fence: fence})
		previousLineBreak = lineBreak
		i = end
	}
	return cuts
}

func trackedSourceTag(name string) bool {
	if isRichBlock(name) || slices.Contains(htmlTags, name) {
		return true
	}
	switch name {
	case "strong", "em", "u", "ins", "strike", "del", "span", "cite", "figure", "caption",
		"thead", "tbody", "tfoot", "tg-emoji", "tg-time", "tg-math", "tg-reference":
		return true
	}
	return false
}

func closeSourceTag(tags *sourceTag, name string) *sourceTag {
	for tag := tags; tag != nil; tag = tag.parent {
		if tag.name == name {
			return tag.parent
		}
	}
	return tags
}

// htmlEntityEnd recognizes named and numeric references as indivisible units.
func htmlEntityEnd(s string) int {
	if len(s) < 3 {
		return 0
	}
	i := 1
	if s[i] == '#' {
		i++
		hex := s[i] == 'x' || s[i] == 'X'
		if hex {
			i++
		}
		start := i
		for i < len(s) && (asciiDigit(s[i]) || hex && strings.ContainsRune("abcdefABCDEF", rune(s[i]))) {
			i++
		}
		if i == start {
			return 0
		}
	} else {
		if !asciiLetter(s[i]) {
			return 0
		}
		for i < len(s) && (asciiLetter(s[i]) || asciiDigit(s[i])) {
			i++
		}
	}
	if i < len(s) && s[i] == ';' {
		return i + 1
	}
	return 0
}

// readFenceLine recognizes a Markdown fence marker and its optional info string.
func readFenceLine(source string, start int) (marker, info string, end int) {
	i := start
	for i < len(source) && i-start < 3 && source[i] == ' ' {
		i++
	}
	if i >= len(source) || source[i] != '`' && source[i] != '~' {
		return "", "", 0
	}
	j := i + 1
	for j < len(source) && source[j] == source[i] {
		j++
	}
	if j-i < 3 {
		return "", "", 0
	}
	end = len(source)
	if newline := strings.IndexByte(source[j:], '\n'); newline >= 0 {
		end = j + newline + 1
	}
	return source[i:j], strings.TrimSpace(source[j:end]), end
}

func renderSourceSlice(source string, start, end sourceCut, mode PageSourceMode, format PageFormat) string {
	raw := source[start.offset:end.offset]
	switch mode {
	case PageHTML:
		if start.tags == nil && end.tags == nil {
			return raw
		}
		var out strings.Builder
		writeOpeningTags(&out, start.tags, start.offset, format)
		out.WriteString(raw)
		for tag := end.tags; tag != nil; tag = tag.parent {
			fmt.Fprintf(&out, "</%s>", tag.name)
		}
		return out.String()
	case PageMarkdown:
		return renderMarkdownSlice(source, start, end, format)
	default:
		return raw
	}
}

func writeOpeningTags(out *strings.Builder, tag *sourceTag, offset int, format PageFormat) {
	if tag != nil {
		writeOpeningTags(out, tag.parent, offset, format)
		out.WriteString(tag.opening)
		if format == PageRich && tag.summary != "" && offset >= tag.summaryEnd {
			out.WriteString(tag.summary)
		}
	}
}

func renderMarkdownSlice(source string, start, end sourceCut, format PageFormat) string {
	render := markdown.RenderRichHTML
	if format == PageLegacy {
		render = markdown.RenderTelegramHTML
	}
	if start.fence == nil && end.fence == nil {
		return render(source[start.offset:end.offset])
	}
	// The Markdown renderer trims the end of a code block. A continued fence
	// needs those newlines, as they are interior content of the original block.
	fenced := func(f *sourceFence, from, to int) string {
		language := ""
		if format == PageRich && f.language != "" {
			language = ` class="language-` + markdown.EscapeHTML(f.language) + `"`
		}
		code := markdown.ExpandTabs(markdown.EscapeHTML(source[max(from, f.contentStart):min(to, f.contentEnd)]))
		return "<pre><code" + language + ">" + code + "</code></pre>"
	}
	if start.fence != nil && start.fence == end.fence {
		return fenced(start.fence, start.offset, end.offset)
	}
	var parts []string
	from, to := start.offset, end.offset
	if start.fence != nil {
		parts = append(parts, fenced(start.fence, from, to))
		from = start.fence.end
	}
	if end.fence != nil {
		to = end.fence.start
	}
	if body := render(source[from:to]); body != "" {
		parts = append(parts, body)
	}
	if end.fence != nil {
		parts = append(parts, fenced(end.fence, to, end.offset))
	}
	if format == PageLegacy {
		return strings.Join(parts, "\n\n")
	}
	return strings.Join(parts, "")
}
