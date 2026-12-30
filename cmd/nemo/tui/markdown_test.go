package tui

import (
	"regexp"
	"strings"
	"testing"

	"nemo/terminal"
)

var ansi = regexp.MustCompile("\x1b\\[[0-9;?]*[A-Za-z]")

func visWidth(s string) int { return terminal.String(ansi.ReplaceAllString(s, "")) }

// TestMarkdownZeroTheme pins md-lite output with styling disabled: the
// structure (headers, code fences, bullets, quotes, links) must survive
// and every line must respect the wrap width.
func TestMarkdownZeroTheme(t *testing.T) {
	src := "# Title\n\nsome `code` and **bold** here\n\n- a\n- b\n\n" +
		"```go\nx := 1\n```\n\n> quote me\n\nsee [docs](https://example.com) ok\n"
	got := renderMarkdown(src, 40, theme{})
	joined := strings.Join(got, "\n")
	for _, want := range []string{
		"Title",
		"some code and bold here",
		"• a",
		"  x := 1",
		"▎ quote me",
		"see docs ok",
	} {
		if !strings.Contains(joined, want) {
			t.Errorf("output missing %q:\n%s", want, joined)
		}
	}
	if strings.Contains(joined, "#") || strings.Contains(joined, "`") ||
		strings.Contains(joined, "https://") {
		t.Errorf("markers leaked:\n%s", joined)
	}
	for _, l := range got {
		if w := visWidth(l); w > 40 {
			t.Errorf("line %q occupies %d cells, want <= 40", l, w)
		}
	}
}

func TestMarkdownWrapLongParagraph(t *testing.T) {
	got := renderMarkdown(strings.Repeat("word ", 30), 20, theme{})
	if len(got) < 7 {
		t.Fatalf("expected wrapping, got %d lines: %q", len(got), got)
	}
	for _, l := range got {
		if w := visWidth(l); w > 20 {
			t.Errorf("line %q occupies %d cells, want <= 20", l, w)
		}
	}
}

func TestRenderDiff(t *testing.T) {
	src := "[diff: main.go] (1 -> 2 lines)\n ctx\n-gone\n+new\n"
	got := renderDiff(src, 60, theme{})
	if len(got) != 4 {
		t.Fatalf("got %d lines: %q", len(got), got)
	}
	for i, want := range []string{"[diff: main.go] (1 -> 2 lines)", " ctx", "-gone", "+new"} {
		if ansistrip(got[i]) != want {
			t.Errorf("line %d = %q, want %q", i, ansistrip(got[i]), want)
		}
	}
}

func TestTailLines(t *testing.T) {
	got := tailLines("1\n2\n3\n4\n5", 3)
	want := []string{"… +2 lines above", "3", "4", "5"}
	if strings.Join(got, "|") != strings.Join(want, "|") {
		t.Fatalf("got %v, want %v", got, want)
	}
}

func ansistrip(s string) string { return ansi.ReplaceAllString(s, "") }

func TestNumberedHelper(t *testing.T) {
	valid := []struct {
		in, marker, rest string
	}{
		{"1. first", "1.", "first"},
		{"42.   answer  ", "42.", "answer"},
		{"0. zero", "0.", "zero"},
	}
	for _, tc := range valid {
		m, r, ok := numbered(tc.in)
		if !ok || m != tc.marker || r != tc.rest {
			t.Errorf("numbered(%q) = (%q, %q, %v), want (%q, %q, true)", tc.in, m, r, ok, tc.marker, tc.rest)
		}
	}
	for _, bad := range []string{"", "1.", "1.no-space", ". no-digits", "a. letter", "123", "1) paren"} {
		if m, r, ok := numbered(bad); ok {
			t.Errorf("numbered(%q) = (%q, %q, true), want false", bad, m, r)
		}
	}
}

func TestMarkdownListsRespectWidth(t *testing.T) {
	t.Setenv("NO_COLOR", "")
	t.Setenv("TERM", "xterm-256color")
	themes := []struct {
		name string
		th   theme
	}{
		{"zero", theme{}},
		{"styled", loadTheme()},
	}
	src := "- a very long bullet item with **bold** and `code` that definitely wraps across several lines\n" +
		"* star bullet item with *italic* text that also needs wrapping cleanly\n" +
		"1. numbered item one with enough words to force multiple wrapped continuation lines\n" +
		"10. double digit numbered item with wide 日本語 text to test exact indent alignment\n"

	for _, tc := range themes {
		for _, w := range []int{16, 20, 32} {
			lines := renderMarkdown(src, w, tc.th)
			if len(lines) < 8 {
				t.Fatalf("%s w=%d: expected wrapped lines, got %d: %q", tc.name, w, len(lines), lines)
			}
			for i, l := range lines {
				if vw := visWidth(l); vw > w {
					t.Errorf("%s w=%d line %d (%q) visWidth=%d > %d", tc.name, w, i, l, vw, w)
				}
			}
			// Check continuation indent matches prefix width:
			// bullet "  • " -> 4 spaces; "  1. " -> 5 spaces; "  10. " -> 6 spaces.
			foundBulletCont, foundNum1Cont, foundNum10Cont := false, false, false
			for i := 1; i < len(lines); i++ {
				prev := ansistrip(lines[i-1])
				cur := ansistrip(lines[i])
				if strings.HasPrefix(prev, "  • ") && strings.HasPrefix(cur, "    ") {
					foundBulletCont = true
				}
				if strings.HasPrefix(prev, "  1. ") && strings.HasPrefix(cur, "     ") {
					foundNum1Cont = true
				}
				if strings.HasPrefix(prev, "  10. ") && strings.HasPrefix(cur, "      ") {
					foundNum10Cont = true
				}
			}
			if !foundBulletCont || !foundNum1Cont || !foundNum10Cont {
				t.Errorf("%s w=%d missing expected continuation indent (bullet=%v num1=%v num10=%v):\n%s",
					tc.name, w, foundBulletCont, foundNum1Cont, foundNum10Cont, ansistrip(strings.Join(lines, "\n")))
			}
		}
	}

	// Ultra-narrow width (smaller than indent) must not panic.
	if got := renderMarkdown("- hello\n1. world", 3, theme{}); len(got) == 0 {
		t.Fatal("narrow list produced no output")
	}
}

func TestMarkdownInlineStylesAndUnbalanced(t *testing.T) {
	t.Setenv("NO_COLOR", "")
	t.Setenv("TERM", "xterm-256color")
	th := loadTheme()

	got := inlineMD("a *ital* **bold** `code` [lbl](http://x)", th)
	if !strings.Contains(got, th.italic+"ital"+th.reset) {
		t.Errorf("italic missing in %q", got)
	}
	if !strings.Contains(got, th.bold+"bold"+th.reset) {
		t.Errorf("bold missing in %q", got)
	}
	if !strings.Contains(got, th.code+"code"+th.reset) {
		t.Errorf("code missing in %q", got)
	}
	if !strings.Contains(got, "lbl") || strings.Contains(got, "http://x") {
		t.Errorf("link rendering bad in %q", got)
	}

	// Unbalanced delimiters stay literal.
	for _, lit := range []string{
		"unclosed *italic",
		"unclosed **bold",
		"unclosed `code",
		"empty ** stars",
		"[broken link",
		"[broken](no-close",
		"[not]a-link",
	} {
		if res := inlineMD(lit, theme{}); res != lit {
			t.Errorf("inlineMD(%q) = %q, want literal", lit, res)
		}
	}
}

func TestMarkdownHeadingsLinksFencesAndParagraphs(t *testing.T) {
	t.Setenv("NO_COLOR", "")
	t.Setenv("TERM", "xterm-256color")
	th := loadTheme()

	// Headings H1..H4 and bare ###.
	for _, tc := range []struct {
		line string
		lvl  int
		txt  string
	}{
		{"# H1", 1, "H1"},
		{"## H2", 2, "H2"},
		{"### H3", 3, "H3"},
		{"#### H4", 3, "H4"},
		{"###", 3, ""},
	} {
		lvl, txt := heading(tc.line)
		if lvl != tc.lvl || txt != tc.txt {
			t.Errorf("heading(%q) = (%d, %q), want (%d, %q)", tc.line, lvl, txt, tc.lvl, tc.txt)
		}
	}

	// Styled H1 gets accent+bold; H2 gets bold only.
	hLines := renderMarkdown("# Top\n## Sub\n###\n", 40, th)
	if !strings.Contains(hLines[0], th.accent+th.bold) {
		t.Errorf("H1 missing accent+bold: %q", hLines[0])
	}
	if !strings.Contains(hLines[1], th.bold) || strings.Contains(hLines[1], th.accent) {
		t.Errorf("H2 style wrong: %q", hLines[1])
	}

	// parseLink edge cases.
	if txt, n, ok := parseLink("[ok](u)tail"); !ok || txt != "ok" || n != 7 {
		t.Errorf("parseLink valid = (%q, %d, %v)", txt, n, ok)
	}
	for _, bad := range []string{"[no-bracket", "[x]", "[x]y", "[x](unclosed"} {
		if _, _, ok := parseLink(bad); ok {
			t.Errorf("parseLink(%q) unexpectedly succeeded", bad)
		}
	}

	// Unclosed code fence gets closing rule; leading/trailing blank lines trimmed;
	// multi-line paragraph joined with spaces.
	src := "\n\nfirst line\nsecond line\n\n```go\nfmt.Println()\n"
	lines := renderMarkdown(src, 40, theme{})
	if len(lines) == 0 || lines[0] != "first line second line" {
		t.Fatalf("multi-line paragraph / leading blanks wrong: %q", lines)
	}
	// Expect fence start, code line, and auto-closed fence end.
	fenceCount := 0
	for _, l := range lines {
		if strings.Contains(l, "┄┄") {
			fenceCount++
		}
	}
	if fenceCount != 2 {
		t.Errorf("unclosed fence should emit 2 fence rules, got %d in %q", fenceCount, lines)
	}

	// Trailing blank lines trimmed.
	trimmed := renderMarkdown("hello\n\n\n", 40, theme{})
	if len(trimmed) != 1 || trimmed[0] != "hello" {
		t.Fatalf("trailing blanks not trimmed: %q", trimmed)
	}
}
