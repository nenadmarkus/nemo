package tui

import (
	"bytes"
	"strings"
	"testing"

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
