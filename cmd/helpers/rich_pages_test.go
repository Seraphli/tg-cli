package helpers

import (
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"math"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/Seraphli/tg-cli/internal/markdown"
	"github.com/Seraphli/tg-cli/internal/notify"
)

func TestOversizedCommandHeader(t *testing.T) {
	original := notify.NotificationData{Event: "ToolUse", ToolName: "Read", TmuxTarget: "%7",
		ContextUsedPct: -1, Body: "body-tail", CLICommand: "node " + strings.Repeat("x", 33000)}
	const want = "🔧 Read\n📟 %7\n\nbody-tail"
	data := original
	if !FitsRichNotification(&data, 0) || data.CLICommand != "" || notify.BuildNotificationText(data) != want {
		t.Fatal("single-page fallback failed to drop the command and preserve the notification")
	}
	entry, err := BuildNotificationPages(original, PageRich, 0)
	if err != nil || entry == nil || len(entry.Chunks) != 1 || entry.CLICommand != "" {
		t.Fatalf("expected one page without the oversized command, err = %v", err)
	}
	view, _, err := NotificationPageView(entry, PageRich)
	if err != nil || view != want || CheckRichPageHTML(view, 0) != nil {
		t.Fatalf("invalid fallback page: %q, err = %v", view, err)
	}
}

func TestCompactDetailsPages(t *testing.T) {
	for limit, tail := range map[int]string{300: "", 600: "\n\nmore\nlast", 30000: ""} {
		command := "printf " + strings.Repeat("\u7532🙂<&", min(limit/2, 2200)) + tail
		input, _ := json.Marshal(map[string]string{"command": command})
		tool := notify.BuildCompactToolDetails("Bash", input, "", 0)
		title, _, _ := strings.Cut(tool, "</summary>")
		second, blocks := "<details><summary><b>Write</b>", strings.Repeat("<p>x</p>", 501)
		source := tool + second + "</summary> \n&nbsp;\n" + blocks + "</details>"
		entry, err := BuildNotificationPages(notify.NotificationData{Event: "CompactTool", Body: source, ContextUsedPct: -1}, PageRich, limit)
		if err != nil || len(entry.Chunks) < 3 {
			t.Fatalf("compact page budget %d: %v", limit, err)
		}
		start := 0
		var body, legacy strings.Builder
		for i, end := range entry.Source.Ends {
			entry.CurrentPage = i + 1
			page, _, err := NotificationPageView(entry, PageRich)
			plain, e := RenderSourceRange(source, PageHTML, PageLegacy, start, end)
			if err != nil || e != nil || end <= start || CheckRichPageHTML(page, limit) != nil {
				t.Fatalf("invalid page %d at source byte %d", i+1, start)
			}
			legacy.WriteString(stripToolDetails.Replace(plain))
			for part := range strings.SplitSeq(strings.TrimSuffix(entry.Chunks[i], "</details>"), "</details>") {
				header, text, ok := strings.Cut(part, "</summary>")
				text = html.UnescapeString(text)
				if !ok || strings.TrimSpace(text) == "" || header != title {
					t.Fatalf("page %d: missing body=%t, wrong title=%t", i+1, strings.TrimSpace(text) == "", header != title)
				}
				body.WriteString(text)
				if end >= len(tool) {
					title = second
				}
			}
			start = end
		}
		if start != len(source) || legacy.String() != stripToolDetails.Replace(source) || body.String() != "\n💻 "+command+"\n \n\u00a0\n"+blocks {
			t.Fatal("compact pagination lost or duplicated content")
		}
	}
	if _, err := BuildSourcePages("<details><summary>Tool</summary>x</details>", PageHTML, PageRich, 40, unwrappedSourcePage); !errors.Is(err, ErrRichPageLimit) {
		t.Fatal("accepted an empty fragment instead of rejecting an unfittable tool")
	}
}

func TestSourcePageFill(t *testing.T) {
	tail := strings.Repeat("a", 3272) + "\n\n" + strings.Repeat("b", 323) + "\n" + strings.Repeat("c", 1000)
	for _, tc := range []struct {
		name, source string
		want         int
	}{
		{"long", strings.Repeat("a", 99) + "\n" + strings.Repeat("b", 7900), 4096},
		{"mixed", "甲乙" + tail, 3280},
		{"ascii", "ab" + tail, 3600},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pages, err := BuildSourcePages(tc.source, PagePlainText, PageLegacy, 0, unwrappedSourcePage)
			if err != nil || len(pages) != 2 {
				t.Fatalf("got %d pages, want 2, err = %v", len(pages), err)
			}
			if pages[0].Start != 0 || pages[0].End != tc.want || pages[1].Start != tc.want ||
				pages[1].End != len(tc.source) || pages[0].HTML+pages[1].HTML != tc.source {
				t.Fatalf("expected lossless split at byte %d, got %d", tc.want, pages[0].End)
			}
		})
	}
}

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
