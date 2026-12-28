package tui

import (
	"bytes"
	"context"
	"strings"
	"testing"

	"nemo"
	"nemo/terminal"
)

// testUI returns a ui with a buffer-backed painter and no styling, enough to
// exercise the event handlers without a terminal.
func testUI() (*ui, *bytes.Buffer) {
	var buf bytes.Buffer
	return &ui{p: terminal.NewPainter(&buf), th: theme{}, width: 80}, &buf
}

func TestSystemNoticeWaitsForOpenBlock(t *testing.T) {
	// A notice that arrives while thinking/output is streaming must be
	// committed after that block, not above it.
	u, buf := testUI()
	u.onReasoning("step one ")
	u.onSystem("finish_reason: tool_calls")
	if strings.Contains(buf.String(), "finish_reason") {
		t.Fatalf("notice committed while the thinking block was open: %q", buf.String())
	}
	u.onReasoning("step two")
	u.closeCur()

	out := buf.String()
	reasoningAt := strings.Index(out, "step one")
	noticeAt := strings.Index(out, "finish_reason: tool_calls")
	if reasoningAt < 0 || noticeAt < 0 {
		t.Fatalf("missing transcript lines in %q", out)
	}
	if noticeAt < reasoningAt {
		t.Errorf("notice printed before the block it followed: %q", out)
	}
}

func TestSystemNoticeImmediateWithoutOpenBlock(t *testing.T) {
	u, buf := testUI()
	u.onSystem("unhandled delta keys: other")
	if !strings.Contains(buf.String(), "unhandled delta keys: other") {
		t.Fatalf("notice not committed without an open block: %q", buf.String())
	}
}

func TestSystemNoticeFlushedOnBlockSwitch(t *testing.T) {
	u, buf := testUI()
	u.onReasoning("thought")
	u.onSystem("finish_reason: tool_calls")
	u.onContent("answer")
	u.closeCur()

	out := buf.String()
	thoughtAt := strings.Index(out, "thought")
	noticeAt := strings.Index(out, "finish_reason: tool_calls")
	answerAt := strings.Index(out, "answer")
	if thoughtAt < 0 || noticeAt < 0 || answerAt < 0 {
		t.Fatalf("missing transcript lines in %q", out)
	}
	if !(thoughtAt < noticeAt && noticeAt < answerAt) {
		t.Errorf("order = thought@%d notice@%d answer@%d, want thought < notice < answer (%q)",
			thoughtAt, noticeAt, answerAt, out)
	}
}

func TestOnKeyPasteDuringRun(t *testing.T) {
	u, _ := testUI()
	u.ed = terminal.NewEditor(nil)
	u.running = true
	u.onKey(terminal.Key{Name: terminal.KeyPasteStart})
	u.onKey(terminal.Key{Name: terminal.KeyRune, R: 'a'})
	u.onKey(terminal.Key{Name: terminal.KeyEnter})
	u.onKey(terminal.Key{Name: terminal.KeyRune, R: 'b'})
	if u.dirty {
		t.Fatal("paste keys should not mark the UI dirty")
	}
	u.onKey(terminal.Key{Name: terminal.KeyRune, R: 'd', Ctrl: true}) // 0x04 in paste
	if u.exiting {
		t.Fatal("Ctrl+D inside paste exited the TUI")
	}
	u.onKey(terminal.Key{Name: terminal.KeyPasteEnd})
	if got := u.ed.Text(); got != "a\nb" {
		t.Fatalf("pasted text = %q, want %q", got, "a\nb")
	}
	if !u.dirty {
		t.Fatal("paste end should mark the UI dirty")
	}
}

func TestOnKeyCtrlCCancelsPaste(t *testing.T) {
	u, _ := testUI()
	u.ed = terminal.NewEditor(nil)
	u.onKey(terminal.Key{Name: terminal.KeyRune, R: 'c', Ctrl: true})
	if u.idleCtrl != 1 {
		t.Fatalf("idleCtrl = %d, want 1", u.idleCtrl)
	}
	u.onKey(terminal.Key{Name: terminal.KeyPasteStart})
	u.onKey(terminal.Key{Name: terminal.KeyRune, R: 'x'})
	u.onKey(terminal.Key{Name: terminal.KeyRune, R: 'c', Ctrl: true}) // cancel paste
	if u.ed.Pasting() {
		t.Fatal("Ctrl+C did not cancel paste")
	}
	if u.exiting || u.idleCtrl != 0 {
		t.Fatalf("cancel: exiting=%v idleCtrl=%d", u.exiting, u.idleCtrl)
	}
	if got := u.ed.Text(); got != "" {
		t.Fatalf("cancelled paste left text %q", got)
	}
	// Next Ctrl+C must count as the first press, not exit.
	u.onKey(terminal.Key{Name: terminal.KeyRune, R: 'c', Ctrl: true})
	if u.exiting {
		t.Fatal("second Ctrl+C exited after paste cancel")
	}
}

func feedPaste(e *terminal.Editor, text string) {
	e.Key(terminal.Key{Name: terminal.KeyPasteStart})
	for _, r := range text {
		if r == '\n' {
			e.Key(terminal.Key{Name: terminal.KeyEnter})
		} else {
			e.Key(terminal.Key{Name: terminal.KeyRune, R: r})
		}
	}
	e.Key(terminal.Key{Name: terminal.KeyPasteEnd})
}

func TestTakeInputChipPasteInline(t *testing.T) {
	u, _ := testUI()
	u.ed = terminal.NewEditor(nil)
	p := &pasteStore{}
	defer p.close()
	u.initPastes(p)

	text := strings.Repeat("line\n", pasteMaxLines) + "last"
	feedPaste(u.ed, text)
	if got := u.ed.Text(); !strings.Contains(got, "[paste #1:") {
		t.Fatalf("editor text = %q, want chip", got)
	}
	got, ok := u.takeInput()
	if !ok || got != text {
		t.Fatalf("submitted = %q, ok=%v, want full inline text", got, ok)
	}
	if len(p.entries) != 0 || p.dir != "" {
		t.Fatalf("chip submit left state: entries=%d dir=%q", len(p.entries), p.dir)
	}
}

func TestTakeInputFilePasteMaterializes(t *testing.T) {
	u, _ := testUI()
	u.ed = terminal.NewEditor(nil)
	p := &pasteStore{}
	defer p.close()
	u.initPastes(p)

	text := strings.Repeat("line\n", pasteChipLines+1)
	feedPaste(u.ed, text)
	if got := u.ed.Text(); !strings.Contains(got, "→ file") {
		t.Fatalf("editor text = %q, want file chip", got)
	}
	if p.dir != "" {
		t.Fatal("file paste wrote before submit")
	}
	out, ok := u.takeInput()
	if !ok || !strings.Contains(out, "pasted text saved to ") || !strings.Contains(out, "read it with the read tool") {
		t.Fatalf("submitted marker = %q, ok=%v", out, ok)
	}
	if p.dir == "" {
		t.Fatal("file paste did not create temp dir on submit")
	}
	if len(p.entries) != 0 {
		t.Fatalf("entries after submit = %d", len(p.entries))
	}
}

func TestOwnedShowsPlaceholderHintSides(t *testing.T) {
	u, _ := testUI()
	u.ed = terminal.NewEditor(nil)
	p := &pasteStore{}
	defer p.close()
	u.initPastes(p)

	text := strings.Repeat("line\n", pasteMaxLines) + "last"
	feedPaste(u.ed, text)
	lines, _, _ := u.owned()
	joined := strings.Join(lines, "\n")
	if !strings.Contains(joined, "Tab expand · Backspace remove") {
		t.Fatalf("right-edge hint missing in %q", joined)
	}
	u.ed.Key(terminal.Key{Name: terminal.KeyLeft}) // skip chip to left edge
	lines, _, _ = u.owned()
	joined = strings.Join(lines, "\n")
	if !strings.Contains(joined, "Tab expand · Delete remove") {
		t.Fatalf("left-edge hint missing in %q", joined)
	}
}

func TestTakeInputAbortsOnSerializeError(t *testing.T) {
	u, buf := testUI()
	u.ed = terminal.NewEditor(nil)
	p := &pasteStore{}
	defer p.close()
	u.initPastes(p)

	text := strings.Repeat("line\n", pasteMaxLines) + "last"
	feedPaste(u.ed, text)
	before := u.ed.Text()
	delete(p.entries, 1) // simulate missing store entry / serialization failure
	got, ok := u.takeInput()
	if ok || got != "" {
		t.Fatalf("takeInput = %q, ok=%v, want failure", got, ok)
	}
	if after := u.ed.Text(); after != before {
		t.Fatalf("editor changed on failed submit: %q -> %q", before, after)
	}
	if !strings.Contains(buf.String(), "cannot submit paste") {
		t.Fatalf("notice missing: %q", buf.String())
	}
}

func TestEndTurnRollbackAfterMidTurnCompaction(t *testing.T) {
	u, _ := testUI()
	u.s = &nemo.Session{Messages: []map[string]any{
		{"role": "system", "content": "sys"},
		{"role": "user", "content": "u1"},
		{"role": "assistant", "content": "a1"},
		{"role": "user", "content": "u2"},
		{"role": "assistant", "content": "a2"},
	}}
	cp := u.s.Checkpoint()
	uBefore := u.s.Usage

	// Simulate mid-turn compaction shrinking Messages below pre-turn length,
	// followed by turn cancellation.
	u.s.Messages = []map[string]any{
		{"role": "system", "content": "sys"},
		{"role": "user", "content": "compacted"},
	}
	u.running = true
	u.endTurn(context.Canceled, cp, uBefore)

	if len(u.s.Messages) != 5 || u.s.Messages[4]["content"] != "a2" {
		t.Fatalf("endTurn did not restore pre-turn checkpoint: %#v", u.s.Messages)
	}
}
