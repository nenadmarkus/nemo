package tui

import (
	"strings"
	"testing"
)

func coloredTheme(t *testing.T) theme {
	t.Helper()
	t.Setenv("NO_COLOR", "")
	t.Setenv("TERM", "xterm-256color")
	return loadTheme()
}

func TestRenderTool(t *testing.T) {
	th := coloredTheme(t)
	u := &ui{th: th, width: 80}

	t.Run("non-final with multiline long args", func(t *testing.T) {
		longArgs := "line1\n" + strings.Repeat("a", 150)
		b := &block{kind: bTool, label: "c1 bash", args: longArgs}
		lines := u.renderTool(b, false)
		joined := strings.Join(lines, "\n")
		if !strings.Contains(lines[0], th.accent+th.bold) {
			t.Fatalf("non-final header missing accent+bold: %q", lines[0])
		}
		if strings.Contains(joined, "ok:") || strings.Contains(joined, "error:") {
			t.Fatalf("non-final should not render status: %q", joined)
		}
		plainArgs := ansistrip(strings.Join(lines[1:], ""))
		if strings.Contains(plainArgs, "\n") || !strings.HasSuffix(plainArgs, " ...") {
			t.Fatalf("args not flattened/truncated: %q", plainArgs)
		}
		if len(plainArgs) != 128+len(" ...") {
			t.Fatalf("args len = %d, want %d", len(plainArgs), 128+len(" ..."))
		}
	})

	t.Run("final ok replaces newlines and truncates at 128B", func(t *testing.T) {
		b := &block{
			kind:   bTool,
			label:  "c2 read",
			args:   "", // empty args omitted
			ok:     true,
			detail: "first\nsecond\n" + strings.Repeat("b", 200),
		}
		lines := u.renderTool(b, true)
		if !strings.Contains(lines[0], th.success+th.bold) {
			t.Fatalf("ok header missing success+bold: %q", lines[0])
		}
		// Empty args -> line 1 must be status "ok:".
		if ansistrip(lines[1]) != "ok:" {
			t.Fatalf("line 1 = %q, want ok:", ansistrip(lines[1]))
		}
		plainDetail := ansistrip(strings.Join(lines[2:], ""))
		if !strings.Contains(plainDetail, "first ⏎ second ⏎ ") {
			t.Fatalf("newlines not replaced with ⏎: %q", plainDetail)
		}
		if !strings.HasSuffix(plainDetail, " ...") || len(plainDetail) > 128+len(" ...") {
			t.Fatalf("ok detail len=%d not truncated to <=%d: %q", len(plainDetail), 128+len(" ..."), plainDetail)
		}
	})

	t.Run("final error truncates at 512B", func(t *testing.T) {
		b := &block{
			kind:   bTool,
			label:  "c3 edit",
			args:   `{"path":"x.go"}`,
			ok:     false,
			detail: strings.Repeat("e", 600),
		}
		lines := u.renderTool(b, true)
		if !strings.Contains(lines[0], th.errc+th.bold) {
			t.Fatalf("error header missing errc+bold: %q", lines[0])
		}
		joined := ansistrip(strings.Join(lines, "\n"))
		if !strings.Contains(joined, "error:") {
			t.Fatalf("missing error: status in %q", joined)
		}
		// Lines: 0=hdr, 1=args, 2=error:, 3..=wrapped detail
		detailText := ansistrip(strings.Join(lines[3:], ""))
		if !strings.HasSuffix(detailText, " ...") || len(detailText) > 512+len(" ...") || len(detailText) <= 128+len(" ...") {
			t.Fatalf("error detail len=%d, want (132, 516]: %q", len(detailText), detailText)
		}
	})

	t.Run("narrow wrapping respects width-1", func(t *testing.T) {
		narrow := &ui{th: th, width: 16}
		b := &block{
			kind:   bTool,
			label:  "call_1234567890_read",
			args:   `{"path":"/some/very/long/path.go"}`,
			ok:     true,
			detail: "a long result string that must wrap cleanly",
		}
		lines := narrow.renderTool(b, true)
		if len(lines) < 5 {
			t.Fatalf("expected narrow wrapping, got %d lines", len(lines))
		}
		for _, l := range lines {
			if w := visWidth(l); w > 15 {
				t.Errorf("line %q width %d > 15", l, w)
			}
		}
	})
}

func TestRenderFinalAllKinds(t *testing.T) {
	th := coloredTheme(t)
	u := &ui{th: th, width: 30}

	t.Run("bUser single and multiline with wrapping", func(t *testing.T) {
		b := newBlock(bUser, "first line is quite long and wraps\nsecond line\n")
		lines := b.renderFinal(u)
		if !strings.HasPrefix(ansistrip(lines[0]), "› ") {
			t.Fatalf("line 0 = %q, want › prefix", ansistrip(lines[0]))
		}
		foundSecond := false
		for _, l := range lines[1:] {
			if strings.HasPrefix(ansistrip(l), "  second line") {
				foundSecond = true
			}
		}
		if !foundSecond {
			t.Fatalf("second line prefix missing in %q", lines)
		}
		for _, l := range lines {
			if w := visWidth(l); w > 29 {
				t.Errorf("bUser line %q width %d > 29", l, w)
			}
		}
	})

	t.Run("bThinking", func(t *testing.T) {
		b := newBlock(bThinking, "step one\nstep two\n")
		lines := b.renderFinal(u)
		if len(lines) != 3 {
			t.Fatalf("got %d lines: %q", len(lines), lines)
		}
		if ansistrip(lines[0]) != "▍ thinking" || !strings.Contains(lines[0], th.dim+th.italic) {
			t.Fatalf("header = %q", lines[0])
		}
		if ansistrip(lines[1]) != "step one" || ansistrip(lines[2]) != "step two" {
			t.Fatalf("body = %q", lines[1:])
		}
	})

	t.Run("bOutput", func(t *testing.T) {
		b := newBlock(bOutput, "# Heading\n\nhello **world**")
		lines := b.renderFinal(u)
		joined := ansistrip(strings.Join(lines, "\n"))
		if !strings.Contains(joined, "Heading") || !strings.Contains(joined, "hello world") {
			t.Fatalf("bOutput = %q", joined)
		}
	})

	t.Run("bTool", func(t *testing.T) {
		b := &block{kind: bTool, label: "t1 ls", args: ".", ok: true, detail: "main.go"}
		lines := b.renderFinal(u)
		joined := ansistrip(strings.Join(lines, "\n"))
		if !strings.Contains(joined, "[tool: t1 ls]") || !strings.Contains(joined, "ok:") || !strings.Contains(joined, "main.go") {
			t.Fatalf("bTool = %q", joined)
		}
	})

	t.Run("bDiff", func(t *testing.T) {
		b := newBlock(bDiff, "[diff: a.go]\n-old\n+new\n")
		lines := b.renderFinal(u)
		if len(lines) != 3 {
			t.Fatalf("bDiff lines = %d, want 3", len(lines))
		}
	})

	t.Run("bSystem", func(t *testing.T) {
		b := newBlock(bSystem, "  line1\nline2  ")
		lines := b.renderFinal(u)
		joined := ansistrip(strings.Join(lines, ""))
		if joined != "[system] line1 line2" {
			t.Fatalf("bSystem = %q", joined)
		}
		if !strings.Contains(lines[0], th.warning) {
			t.Fatalf("bSystem missing warning style: %q", lines[0])
		}
	})

	t.Run("bUsage", func(t *testing.T) {
		b := newBlock(bUsage, "[usage] turn: 10 in / 5 out")
		lines := b.renderFinal(u)
		joined := ansistrip(strings.Join(lines, ""))
		if joined != "[usage] turn: 10 in / 5 out" {
			t.Fatalf("bUsage = %q", joined)
		}
		if !strings.Contains(lines[0], th.dim) {
			t.Fatalf("bUsage missing dim style: %q", lines[0])
		}
	})

	t.Run("unknown blockKind returns nil", func(t *testing.T) {
		b := &block{kind: blockKind(99)}
		if lines := b.renderFinal(u); lines != nil {
			t.Fatalf("unknown kind = %q, want nil", lines)
		}
	})
}

func TestRenderDiffStyledAndTruncation(t *testing.T) {
	th := coloredTheme(t)
	src := "[diff: a.go]\n context line that is very long indeed\n-removed line\n+世界世界世界世界世界世界\n"
	got := renderDiff(src, 16, th)
	if len(got) != 4 {
		t.Fatalf("got %d lines: %q", len(got), got)
	}
	if !strings.Contains(got[0], th.accent+th.bold) {
		t.Errorf("header style missing: %q", got[0])
	}
	if !strings.Contains(got[1], th.dim) {
		t.Errorf("context style missing: %q", got[1])
	}
	if !strings.Contains(got[2], th.errc) {
		t.Errorf("remove style missing: %q", got[2])
	}
	if !strings.Contains(got[3], th.success) {
		t.Errorf("add style missing: %q", got[3])
	}
	for i, l := range got {
		if w := visWidth(l); w > 16 {
			t.Errorf("line %d (%q) width %d > 16", i, l, w)
		}
	}
	if !strings.HasSuffix(ansistrip(got[1]), " …") {
		t.Errorf("long ASCII context not truncated: %q", ansistrip(got[1]))
	}
	if !strings.HasSuffix(ansistrip(got[3]), " …") {
		t.Errorf("long CJK add not truncated: %q", ansistrip(got[3]))
	}
}

func TestTailLinesEdgeCases(t *testing.T) {
	if got := tailLines("a\nb\nc", 3); strings.Join(got, "|") != "a|b|c" {
		t.Fatalf("exact len = %v", got)
	}
	if got := tailLines("a\nb", 5); strings.Join(got, "|") != "a|b" {
		t.Fatalf("shorter than n = %v", got)
	}
	if got := tailLines("a\nb\n\n", 2); strings.Join(got, "|") != "a|b" {
		t.Fatalf("trailing newlines = %v", got)
	}
	if got := tailLines("", 3); len(got) != 1 || got[0] != "" {
		t.Fatalf("empty string = %q, want [\"\"]", got)
	}
}
