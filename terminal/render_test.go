package terminal

import (
	"bytes"
	"regexp"
	"strings"
	"testing"
)

func TestPainterClearScreen(t *testing.T) {
	var b bytes.Buffer
	p := NewPainter(&b)
	p.Repaint([]string{"a", "b"})
	b.Reset()
	p.ClearScreen()
	p.Repaint([]string{"c"})
	out := b.String()
	if !strings.Contains(out, "\x1b[2J") || strings.Contains(out, "\x1b[1A") {
		t.Fatalf("after clear-screen repaint = %q", out)
	}
}

var ansi = regexp.MustCompile("\x1b\\[[0-9;?]*[A-Za-z]")

func TestWrapStyledPlain(t *testing.T) {
	got := WrapStyled("abcdefgh", 3)
	want := []string{"abc", "def", "gh"}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("got %q, want %q", got, want)
		}
	}
}

func TestWrapStyledWide(t *testing.T) {
	// Wide runes are never split; a 2-cell rune does not start when only
	// one cell remains.
	got := WrapStyled("世界世界", 3)
	want := []string{"世", "界", "世", "界"}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("got %q, want %q", got, want)
		}
	}
}

func TestWrapStyledSGRCarry(t *testing.T) {
	got := WrapStyled("\x1b[31mabcdefgh", 3)
	want := []string{"\x1b[31mabc", "\x1b[31mdef", "\x1b[31mgh"}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("got %q, want %q", got, want)
		}
	}
}

func TestWrapStyledWidthDiscipline(t *testing.T) {
	for _, s := range []string{
		"plain text that is quite long indeed yes",
		"\x1b[38;5;75mstyled \x1b[1mbold\x1b[0m and more text to wrap around",
		"日本語のテキストも折り返されるべきです、はい",
	} {
		for w := 4; w < 20; w++ {
			for _, l := range WrapStyled(s, w) {
				if vis := String(ansi.ReplaceAllString(l, "")); vis > w {
					t.Errorf("width %d: line %q occupies %d cells", w, l, vis)
				}
			}
		}
	}
}

func TestWidthSanity(t *testing.T) {
	if String("ab") != 2 || String("世") != 2 || String("á") != 1 {
		t.Fatal("basic widths broken")
	}
	if String("👨‍👩‍👧") != 2 { // ZWJ family: one cluster, emoji presentation
		t.Fatalf("zwj family = %d cells, want 2", String("👨‍👩‍👧"))
	}
	if Truncate("世界世界", 5, "…") != "世界…" {
		t.Fatalf("truncate = %q", Truncate("世界世界", 5, "…"))
	}
}

func TestPainterFinalizeCursorRepaintAndClearSeq(t *testing.T) {
	// clearSeq for 0, 1, 3 owned lines.
	if got := clearSeq(0); got != "\r\x1b[2K" {
		t.Errorf("clearSeq(0) = %q", got)
	}
	if got := clearSeq(1); got != "\r\x1b[2K" {
		t.Errorf("clearSeq(1) = %q", got)
	}
	if got := clearSeq(3); got != "\r\x1b[2K\x1b[1A\x1b[2K\x1b[1A\x1b[2K" {
		t.Errorf("clearSeq(3) = %q", got)
	}

	// Repaint shrink & nil.
	var b bytes.Buffer
	p := NewPainter(&b)
	p.Repaint([]string{"l1", "l2", "l3"})
	if p.owned != 3 {
		t.Fatalf("owned = %d, want 3", p.owned)
	}
	b.Reset()
	p.Repaint([]string{"only"})
	if got := b.String(); strings.Count(got, "\x1b[1A\x1b[2K") != 2 || !strings.HasSuffix(got, "only") {
		t.Fatalf("shrink repaint = %q", got)
	}
	if p.owned != 1 {
		t.Fatalf("owned after shrink = %d, want 1", p.owned)
	}
	b.Reset()
	p.Repaint(nil)
	if p.owned != 0 {
		t.Fatalf("owned after nil repaint = %d, want 0", p.owned)
	}

	// Finalize clears owned region and resets owned to 0.
	p.Repaint([]string{"a", "b"})
	b.Reset()
	p.Finalize([]string{"done1", "done2"})
	if p.owned != 0 {
		t.Fatalf("owned after Finalize = %d, want 0", p.owned)
	}
	if got := b.String(); !strings.Contains(got, "\x1b[1A\x1b[2K") || !strings.HasSuffix(got, "done1\r\ndone2\r\n") {
		t.Fatalf("Finalize = %q", got)
	}

	// Cursor positioning cases.
	p.Repaint([]string{"r0", "r1", "r2"})
	cursorTests := []struct {
		name     string
		row, col int
		want     string
	}{
		{"bottom col 0", 2, 0, "\r\x1b[?25h"},
		{"up > 0 col 0", 0, 0, "\r\x1b[2A\x1b[?25h"},
		{"bottom col > 0", 2, 5, "\r\x1b[5C\x1b[?25h"},
		{"both up and col", 1, 3, "\r\x1b[1A\x1b[3C\x1b[?25h"},
		{"row >= owned clamped (no up)", 5, 2, "\r\x1b[2C\x1b[?25h"},
	}
	for _, tc := range cursorTests {
		b.Reset()
		p.Cursor(tc.row, tc.col)
		if got := b.String(); got != tc.want {
			t.Errorf("Cursor(%s: %d,%d) = %q, want %q", tc.name, tc.row, tc.col, got, tc.want)
		}
	}
}

func TestWrapStyledEdgeCasesAndEscSeq(t *testing.T) {
	// width <= 0 clamped to 1.
	if got := WrapStyled("ab", 0); len(got) != 2 || got[0] != "a" || got[1] != "b" {
		t.Errorf("width 0 = %q, want [a b]", got)
	}
	if got := WrapStyled("ab", -5); len(got) != 2 || got[0] != "a" || got[1] != "b" {
		t.Errorf("width -5 = %q, want [a b]", got)
	}

	// Empty string -> single empty line.
	if got := WrapStyled("", 10); len(got) != 1 || got[0] != "" {
		t.Errorf("empty = %q, want [\"\"]", got)
	}

	// Wide 2-cell cluster at width 1 must NOT emit a spurious leading "".
	if got := WrapStyled("世", 1); len(got) != 1 || got[0] != "世" {
		t.Errorf("WrapStyled(\"世\", 1) = %q, want [\"世\"]", got)
	}
	if got := WrapStyled("世界", 1); len(got) != 2 || got[0] != "世" || got[1] != "界" {
		t.Errorf("WrapStyled(\"世界\", 1) = %q, want [\"世\" \"界\"]", got)
	}

	// Both \x1b[0m and \x1b[m clear SGR carry.
	if got := WrapStyled("\x1b[31mab\x1b[0mcd", 2); len(got) != 2 || got[0] != "\x1b[31mab\x1b[0m" || got[1] != "cd" {
		t.Errorf("reset 0m = %q", got)
	}
	if got := WrapStyled("\x1b[31mab\x1b[mcd", 2); len(got) != 2 || got[0] != "\x1b[31mab\x1b[m" || got[1] != "cd" {
		t.Errorf("reset bare m = %q", got)
	}

	// Stacked SGR carries both codes; non-SGR CSI is not carried.
	if got := WrapStyled("\x1b[1m\x1b[31m\x1b[2Kabcd", 2); len(got) != 2 || got[0] != "\x1b[1m\x1b[31m\x1b[2Kab" || got[1] != "\x1b[1m\x1b[31mcd" {
		t.Errorf("stacked SGR + non-SGR = %q", got)
	}

	// Combining mark and ZWJ clusters stay intact at wrap boundary.
	if got := WrapStyled("e\u0301e\u0301", 1); len(got) != 2 || got[0] != "e\u0301" || got[1] != "e\u0301" {
		t.Errorf("combining wrap = %q", got)
	}
	if got := WrapStyled("👨‍👩‍👧a", 2); len(got) != 2 || got[0] != "👨‍👩‍👧" || got[1] != "a" {
		t.Errorf("ZWJ wrap = %q", got)
	}

	// OSC hyperlinks (BEL and ST) are zero-width and don't break wrapping.
	oscBEL := "\x1b]8;;https://example.com\x07link\x1b]8;;\x07"
	if got := WrapStyled(oscBEL, 4); len(got) != 1 || got[0] != oscBEL {
		t.Errorf("OSC BEL wrap = %q", got)
	}
	oscST := "\x1b]8;;https://example.com\x1b\\link\x1b]8;;\x1b\\"
	if got := WrapStyled(oscST, 4); len(got) != 1 || got[0] != oscST {
		t.Errorf("OSC ST wrap = %q", got)
	}
	// Unterminated OSC mid-line consumes the remainder as documented on escSeq.
	untermOSC := "ab\x1b]0;unterminated"
	if got := WrapStyled(untermOSC, 2); len(got) != 1 || got[0] != untermOSC {
		t.Errorf("unterminated OSC wrap = %q", got)
	}

	// escSeq direct edge cases.
	escTests := []struct {
		in, want string
	}{
		{"\x1b", "\x1b"},
		{"\x1bMrest", "\x1bM"},
		{"\x1b[31", "\x1b[31"},
		{"\x1b[31mrest", "\x1b[31m"},
		{"\x1bPfoo\x07rest", "\x1bPfoo\x07"},
		{"\x1bPfoo\x1b\\rest", "\x1bPfoo\x1b\\"},
		{"\x1bXbar\x1b\\rest", "\x1bXbar\x1b\\"},
		{"\x1b^pm\x07rest", "\x1b^pm\x07"},
		{"\x1b_apc\x1b\\rest", "\x1b_apc\x1b\\"},
		{"\x1b]0;title\x07rest", "\x1b]0;title\x07"},
		{"\x1b]0;title\x1b\\rest", "\x1b]0;title\x1b\\"},
		{"\x1b]0;unterminated", "\x1b]0;unterminated"},
		{"\x1bPunterminated", "\x1bPunterminated"},
	}
	for _, tc := range escTests {
		if got := escSeq(tc.in); got != tc.want {
			t.Errorf("escSeq(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}
