package helpers

import (
	"errors"
	"fmt"
	"math"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/Seraphli/tg-cli/internal/markdown"
)

func TestBuildSourcePagesFinalBudget(t *testing.T) {
	const header = "💬 Update\n📂 /example\n"
	wrap := func(page SourcePage, number, total int) string {
		text := header
		if total > 1 {
			text += fmt.Sprintf("(%d/%d)\n", number, total)
		}
		return text + markdown.EscapeHTML(page.HTML)
	}
	for _, fixture := range []struct {
		limit int
		input string
	}{
		{300, strings.Repeat("段落<&🙂\n第二行\n\n", 85)},
		{600, strings.Repeat("段落<&🙂\n第二行\n\n", 85)},
		{100_000, strings.Repeat("中文🙂", 7500) + "末尾"},
	} {
		t.Run(fmt.Sprint(fixture.limit), func(t *testing.T) {
			pages, err := BuildSourcePages(fixture.input, PagePlainText, PageRich, fixture.limit, wrap)
			if err != nil || len(pages) < 2 {
				t.Fatalf("pages = %d, err = %v", len(pages), err)
			}
			start := 0
			for i, page := range pages {
				if page.Start != start || page.End <= start || !utf8.ValidString(fixture.input[page.Start:page.End]) {
					t.Fatalf("invalid source range for page %d: [%d,%d)", i, page.Start, page.End)
				}
				tail := markdown.EscapeHTML(fixture.input[page.Start:page.End])
				if page.HTML != fmt.Sprintf("%s(%d/%d)\n%s", header, i+1, len(pages), tail) {
					t.Fatalf("page %d lost source bytes or real page numbers", i)
				}
				final := FinalizeRichHTMLWithID(page.HTML, math.MaxInt64)
				if len(final) > 32_000 || utf8.RuneCountInString(final) > min(fixture.limit, 32_768) {
					t.Fatalf("page %d exceeds budget: %d bytes / %d runes", i, len(final), utf8.RuneCountInString(final))
				}
				start = page.End
			}
			if start != len(fixture.input) {
				t.Fatalf("source ended at %d of %d bytes", start, len(fixture.input))
			}
		})
	}
	for _, config := range []int{0, -1} {
		if got := EffectiveRichRunes(config); got != 30_000 {
			t.Fatalf("EffectiveRichRunes(%d) = %d", config, got)
		}
	}
	pages, err := BuildSourcePages("短页", PagePlainText, PageRich, 300, wrap)
	if err != nil || len(pages) != 1 || pages[0].HTML != header+"短页" {
		t.Fatalf("single page should keep its unnumbered wrapper: %v, %v", pages, err)
	}
}

func TestBuildSourcePagesHTMLAtoms(t *testing.T) {
	const open = `<a href="https://example.invalid/a>b?x=1&amp;y=2" title='a>b'>`
	const close = "</a>"
	body := strings.Repeat("甲&#128512;&#x1F642;乙<br>", 12)
	source := open + body + close
	pages, err := BuildSourcePages(source, PageHTML, PageRich, 112, unwrappedSourcePage)
	if err != nil || len(pages) < 2 {
		t.Fatalf("pages = %d, err = %v", len(pages), err)
	}
	start := 0
	var reassembled strings.Builder
	for _, page := range pages {
		if page.Start != start || page.End <= start || !strings.HasPrefix(page.HTML, open) || !strings.HasSuffix(page.HTML, close) {
			t.Fatalf("bad HTML page: %+v", page)
		}
		text := strings.TrimSuffix(strings.TrimPrefix(page.HTML, open), close)
		if strings.Contains(strings.ReplaceAll(strings.ReplaceAll(text, "&#128512;", ""), "&#x1F642;", ""), "&") {
			t.Fatalf("page split an entity: %q", page.HTML)
		}
		reassembled.WriteString(text)
		start = page.End
	}
	if start != len(source) || reassembled.String() != body {
		t.Fatal("the balanced pages did not reassemble the original HTML")
	}
	_, err = BuildSourcePages("&#1234567890;", PageHTML, PageRich, 6, unwrappedSourcePage)
	if !errors.Is(err, ErrRichPageLimit) || !strings.Contains(err.Error(), "runes") {
		t.Fatalf("unfittable HTML entity: %v", err)
	}
}

func TestBuildSourcePagesMarkdownFence(t *testing.T) {
	const opener = "~~~go\n"
	const closer = "~~~\n"
	code := strings.Repeat("字 := \"<>&\"\n\n", 55) + "TAIL\n"
	source := opener + code + closer
	pages, err := BuildSourcePages(source, PageMarkdown, PageRich, 130, unwrappedSourcePage)
	if err != nil || len(pages) < 2 {
		t.Fatalf("pages = %d, err = %v", len(pages), err)
	}
	const richOpen = `<pre><code class="language-go">`
	const legacyOpen = "<pre><code>"
	const close = "</code></pre>"
	var reassembled strings.Builder
	start := 0
	for _, page := range pages {
		if page.Start != start || page.End <= start || !strings.HasPrefix(page.HTML, richOpen) || !strings.HasSuffix(page.HTML, close) {
			t.Fatalf("bad rich fence: %+v", page)
		}
		text := strings.TrimSuffix(strings.TrimPrefix(page.HTML, richOpen), close)
		reassembled.WriteString(text)
		legacy, err := RenderSourceRange(source, PageMarkdown, PageLegacy, page.Start, page.End)
		if err != nil || legacy != legacyOpen+text+close {
			t.Fatalf("legacy range did not preserve the same fenced text: %q, %v", legacy, err)
		}
		start = page.End
	}
	if start != len(source) || reassembled.String() != markdown.EscapeHTML(code) {
		t.Fatal("the fenced pages did not reassemble the original code, including newlines")
	}
	start = pages[0].End
	suffix, err := BuildSourcePagesFrom(source, start, PageMarkdown, PageLegacy, 0, unwrappedSourcePage)
	if err != nil || len(suffix) != 1 {
		t.Fatalf("legacy suffix pages = %d, err = %v", len(suffix), err)
	}
	want := legacyOpen + markdown.EscapeHTML(source[start:len(source)-len(closer)]) + close
	if suffix[0] != (SourcePage{Start: start, End: len(source), HTML: want}) {
		t.Fatal("legacy repagination did not preserve the original coordinates and fenced text")
	}
}

func unwrappedSourcePage(page SourcePage, _, _ int) string {
	return page.HTML
}
