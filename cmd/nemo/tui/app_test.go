package tui

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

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

func TestInterruptAllTransitions(t *testing.T) {
	// 1. Running, not unwinding -> cancels and sets unwinding.
	u, buf := testUI()
	canceled := false
	u.running = true
	u.cancel = func() { canceled = true }
	u.interrupt()
	if !canceled || !u.unwinding || u.exiting {
		t.Fatalf("state after 1st running interrupt: canceled=%v unwinding=%v exiting=%v", canceled, u.unwinding, u.exiting)
	}
	if !strings.Contains(buf.String(), "aborting turn") {
		t.Fatalf("missing abort notice: %q", buf.String())
	}

	// 2. Running and already unwinding -> exiting.
	u.interrupt()
	if !u.exiting {
		t.Fatal("2nd running interrupt should set exiting=true")
	}

	// 3. Idle 1st Ctrl+C -> idleCtrl=1 + hint notice.
	u2, buf2 := testUI()
	u2.interrupt()
	if u2.idleCtrl != 1 || u2.exiting {
		t.Fatalf("idle 1st: idleCtrl=%d exiting=%v", u2.idleCtrl, u2.exiting)
	}
	if !strings.Contains(buf2.String(), "Ctrl+D") {
		t.Fatalf("missing idle quit hint: %q", buf2.String())
	}

	// 4. Idle 2nd Ctrl+C -> exiting.
	u2.interrupt()
	if !u2.exiting {
		t.Fatal("idle 2nd interrupt should set exiting=true")
	}
}

func TestOnKeyBindingsAndSubmitPaths(t *testing.T) {
	// Ctrl+C idle 1st, regular key resets idleCtrl, next Ctrl+C does not exit.
	t.Run("Ctrl+C idle reset by regular key", func(t *testing.T) {
		u, _ := testUI()
		u.ed = terminal.NewEditor(nil)
		u.onKey(terminal.Key{Name: terminal.KeyRune, R: 'c', Ctrl: true})
		if u.idleCtrl != 1 {
			t.Fatalf("idleCtrl = %d, want 1", u.idleCtrl)
		}
		u.onKey(terminal.Key{Name: terminal.KeyRune, R: 'a'})
		if u.idleCtrl != 0 || u.ed.Text() != "a" {
			t.Fatalf("after regular key: idleCtrl=%d text=%q", u.idleCtrl, u.ed.Text())
		}
		u.onKey(terminal.Key{Name: terminal.KeyRune, R: 'c', Ctrl: true})
		if u.exiting || u.idleCtrl != 1 {
			t.Fatalf("after reset Ctrl+C: exiting=%v idleCtrl=%d", u.exiting, u.idleCtrl)
		}
	})

	// Ctrl+D on empty/whitespace exits; on non-empty forward-deletes.
	t.Run("Ctrl+D empty vs whitespace vs non-empty", func(t *testing.T) {
		u, _ := testUI()
		u.ed = terminal.NewEditor(nil)
		u.ed.Insert("   ")
		u.onKey(terminal.Key{Name: terminal.KeyRune, R: 'd', Ctrl: true})
		if !u.exiting {
			t.Fatal("Ctrl+D on whitespace-only buffer should exit")
		}

		u2, _ := testUI()
		u2.ed = terminal.NewEditor(nil)
		u2.ed.Insert("ab")
		u2.ed.Key(terminal.Key{Name: terminal.KeyHome})
		u2.onKey(terminal.Key{Name: terminal.KeyRune, R: 'd', Ctrl: true})
		if u2.exiting || u2.ed.Text() != "b" {
			t.Fatalf("Ctrl+D on non-empty: exiting=%v text=%q", u2.exiting, u2.ed.Text())
		}
	})

	// Ctrl+L clears screen and repaints immediately.
	t.Run("Ctrl+L ClearScreen and repaint", func(t *testing.T) {
		u, buf := testUI()
		u.ed = terminal.NewEditor(nil)
		u.ed.Insert("keep")
		u.onKey(terminal.Key{Name: terminal.KeyRune, R: 'l', Ctrl: true})
		out := buf.String()
		if !strings.Contains(out, "\x1b[2J") || !strings.Contains(out, "keep") {
			t.Fatalf("Ctrl+L output = %q", out)
		}
		if u.dirty {
			t.Fatal("Ctrl+L repaint should clear dirty")
		}
	})

	// KeyEsc interrupts when running; resets idleCtrl when idle.
	t.Run("KeyEsc running vs idle", func(t *testing.T) {
		u, _ := testUI()
		u.ed = terminal.NewEditor(nil)
		canceled := false
		u.running = true
		u.cancel = func() { canceled = true }
		u.onKey(terminal.Key{Name: terminal.KeyEsc})
		if !canceled || !u.unwinding {
			t.Fatalf("Esc while running: canceled=%v unwinding=%v", canceled, u.unwinding)
		}

		u2, _ := testUI()
		u2.ed = terminal.NewEditor(nil)
		u2.idleCtrl = 1
		u2.onKey(terminal.Key{Name: terminal.KeyEsc})
		if u2.idleCtrl != 0 || u2.exiting {
			t.Fatalf("Esc while idle: idleCtrl=%d exiting=%v", u2.idleCtrl, u2.exiting)
		}
	})

	// Type-ahead Enter blocked while running, Alt+Enter and Shift+Enter insert newlines.
	t.Run("type-ahead Enter blocked vs Alt/Shift+Enter", func(t *testing.T) {
		u, _ := testUI()
		u.ed = terminal.NewEditor(nil)
		u.running = true
		u.ed.Insert("hello")
		u.onKey(terminal.Key{Name: terminal.KeyEnter})
		if u.ed.Text() != "hello" {
			t.Fatalf("Enter while running mutated editor: %q", u.ed.Text())
		}
		u.onKey(terminal.Key{Name: terminal.KeyEnter, Alt: true})
		u.onKey(terminal.Key{Name: terminal.KeyShiftEnter})
		if u.ed.Text() != "hello\n\n" {
			t.Fatalf("Alt/Shift+Enter while running = %q", u.ed.Text())
		}
	})

	// Whitespace submit is a no-op; exit/quit/" exit " set exiting.
	t.Run("whitespace and exit/quit commands", func(t *testing.T) {
		u, _ := testUI()
		u.ed = terminal.NewEditor(nil)
		u.ed.Insert("   \n  ")
		u.onKey(terminal.Key{Name: terminal.KeyEnter})
		if u.exiting || u.running || u.ed.Text() != "" {
			t.Fatalf("whitespace submit: exiting=%v running=%v text=%q", u.exiting, u.running, u.ed.Text())
		}
		for _, cmd := range []string{"exit", "quit", " exit "} {
			u2, _ := testUI()
			u2.ed = terminal.NewEditor(nil)
			u2.ed.Insert(cmd)
			u2.onKey(terminal.Key{Name: terminal.KeyEnter})
			if !u2.exiting {
				t.Errorf("command %q did not set exiting", cmd)
			}
		}
	})

	// takeInput failure via onKey keeps editor content and marks dirty.
	t.Run("onKey takeInput failure keeps editor", func(t *testing.T) {
		u, buf := testUI()
		u.ed = terminal.NewEditor(nil)
		p := &pasteStore{}
		u.initPastes(p)
		feedPaste(u.ed, strings.Repeat("x\n", pasteMaxLines+1))
		delete(p.entries, 1)
		before := u.ed.Text()
		u.dirty = false
		u.onKey(terminal.Key{Name: terminal.KeyEnter})
		if u.ed.Text() != before || !u.dirty || u.running {
			t.Fatalf("failed submit: text=%q dirty=%v running=%v", u.ed.Text(), u.dirty, u.running)
		}
		if !strings.Contains(buf.String(), "cannot submit paste") {
			t.Fatalf("missing notice: %q", buf.String())
		}
	})
}

func TestTakeInputEdgeCasesAndInitPastes(t *testing.T) {
	// Nil pastes returns error notice.
	u, buf := testUI()
	u.ed = terminal.NewEditor(nil)
	u.ed.SetPasteHandler(func(s string) (terminal.PasteResult, error) {
		return terminal.PasteResult{Placeholder: &terminal.Placeholder{ID: 1, Label: "[p1]"}}, nil
	})
	u.ed.Key(terminal.Key{Name: terminal.KeyPasteStart})
	u.ed.Key(terminal.Key{Name: terminal.KeyRune, R: 'x'})
	u.ed.Key(terminal.Key{Name: terminal.KeyPasteEnd})
	if got, ok := u.takeInput(); ok || got != "" {
		t.Fatalf("nil pastes: got=%q ok=%v, want fail", got, ok)
	}
	if !strings.Contains(buf.String(), "paste store unavailable") {
		t.Fatalf("expected unavailable notice, got %q", buf.String())
	}

	// Short-circuit on second placeholder after first fails.
	u2, _ := testUI()
	u2.ed = terminal.NewEditor(nil)
	p := &pasteStore{}
	defer p.close()
	u2.initPastes(p)
	big := strings.Repeat("x\n", pasteMaxLines+1)
	feedPaste(u2.ed, big)
	feedPaste(u2.ed, big)
	delete(p.entries, 1) // 1 fails, 2 should short-circuit
	if _, ok := u2.takeInput(); ok {
		t.Fatal("expected takeInput failure")
	}

	// initPastes expand error emits system notice.
	u3, buf3 := testUI()
	u3.ed = terminal.NewEditor(nil)
	p3 := &pasteStore{}
	u3.initPastes(p3)
	feedPaste(u3.ed, big)
	delete(p3.entries, 1)
	u3.ed.Key(terminal.Key{Name: terminal.KeyTab})
	if !strings.Contains(buf3.String(), "cannot expand paste") {
		t.Fatalf("expected expand error notice, got %q", buf3.String())
	}

	// initPastes wires history formatter (missing file gets annotated).
	u3.ed.Reset()
	u3.ed.Add("[pasted text saved to /nonexistent/paste-99.txt (500 lines, 1000 bytes); read it with the read tool]")
	u3.ed.Key(terminal.Key{Name: terminal.KeyUp})
	if !strings.Contains(u3.ed.Text(), "file no longer exists") {
		t.Fatalf("history formatter not wired: %q", u3.ed.Text())
	}

	// takeInput trims surrounding whitespace.
	u4, _ := testUI()
	u4.ed = terminal.NewEditor(nil)
	u4.ed.Insert("  hello world  ")
	if got, ok := u4.takeInput(); !ok || got != "hello world" {
		t.Fatalf("trimmed takeInput = %q, %v", got, ok)
	}
}

func TestEndTurnScenarios(t *testing.T) {
	// 1. Open cur + queued notices + dangling tools finalized as interrupted + non-cancel error rollback.
	t.Run("error with open cur, notices, and dangling tools", func(t *testing.T) {
		u, buf := testUI()
		u.s = nemo.NewSession()
		cp := u.s.Checkpoint()
		uBefore := u.s.Usage
		u.s.Messages = append(u.s.Messages, map[string]any{"role": "user", "content": "hi"})
		u.running = true
		u.cancel = func() {}
		u.onReasoning("thinking...")
		u.onSystem("queued-notice")
		u.tools = []*block{{kind: bTool, id: "t1", label: "t1 bash", args: "ls"}}

		u.endTurn(errors.New("boom"), cp, uBefore)
		if u.running || u.unwinding || u.cancel != nil || len(u.tools) != 0 || !u.dirty {
			t.Fatalf("state not reset: running=%v unwinding=%v cancel=%v tools=%d dirty=%v",
				u.running, u.unwinding, u.cancel != nil, len(u.tools), u.dirty)
		}
		if len(u.s.Messages) != 0 {
			t.Fatalf("rollback failed: %#v", u.s.Messages)
		}
		out := buf.String()
		for _, want := range []string{"thinking...", "queued-notice", "(interrupted)", "error: boom"} {
			if !strings.Contains(out, want) {
				t.Errorf("missing %q in:\n%s", want, out)
			}
		}
		if strings.Contains(out, "[usage]") {
			t.Errorf("zero usage delta should be suppressed: %q", out)
		}
	})

	// 2. Race: err == nil && unwinding -> kept, no rollback, usage delta shown.
	t.Run("completed before interrupt race and usage delta", func(t *testing.T) {
		u, buf := testUI()
		u.s = nemo.NewSession()
		cp := u.s.Checkpoint()
		uBefore := u.s.Usage
		u.s.Messages = append(u.s.Messages, map[string]any{"role": "user", "content": "keep"})
		u.s.Usage.PromptTokens = 100
		u.s.Usage.CompletionTokens = 50
		u.running = true
		u.unwinding = true

		u.endTurn(nil, cp, uBefore)
		if len(u.s.Messages) != 1 {
			t.Fatalf("kept turn was rolled back: %#v", u.s.Messages)
		}
		out := buf.String()
		if !strings.Contains(out, "turn completed before interrupt; kept") {
			t.Errorf("missing race notice: %q", out)
		}
		if !strings.Contains(out, "[usage]") {
			t.Errorf("missing usage delta: %q", out)
		}
	})

	// 3. Normal success with zero usage suppressed.
	t.Run("normal success", func(t *testing.T) {
		u, buf := testUI()
		u.s = nemo.NewSession()
		cp := u.s.Checkpoint()
		uBefore := u.s.Usage
		u.running = true
		u.onContent("done!")
		u.endTurn(nil, cp, uBefore)
		out := buf.String()
		if !strings.Contains(out, "done!") || strings.Contains(out, "error:") || strings.Contains(out, "[usage]") {
			t.Fatalf("unexpected normal endTurn output: %q", out)
		}
	})
}

func TestToolEventsAndDiff(t *testing.T) {
	u, buf := testUI()
	// Start two tools (one with ID, one without ID), complete out-of-order.
	u.onToolStart("c1", "read", `{"path":"a"}`)
	u.onToolStart("", "ls", `.`)
	if len(u.tools) != 2 || u.tools[0].label != "c1 read" || u.tools[1].label != "ls" {
		t.Fatalf("open tools = %+v", u.tools)
	}
	// End second tool first (matched by name when id=="").
	u.onToolEnd("", "ls", `.`, true, "a.go")
	if len(u.tools) != 1 || u.tools[0].id != "c1" {
		t.Fatalf("remaining tools = %+v", u.tools)
	}
	// End first tool.
	u.onToolEnd("c1", "read", `{"path":"a"}`, true, "pkg")
	if len(u.tools) != 0 {
		t.Fatalf("tools not cleared: %+v", u.tools)
	}
	// Unmatched onToolEnd fallback: ok=true with id, and ok=false without id.
	u.onToolEnd("orphan", "grep", "foo", true, "hit")
	u.onToolEnd("", "bash", "false", false, "exit 1")
	u.onDiff("[diff: f.go]\n-a\n+b")

	out := buf.String()
	for _, want := range []string{"[tool: ls]", "[tool: c1 read]", "[tool: orphan grep]", "[tool: bash]", "exit 1", "[diff: f.go]"} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q in:\n%s", want, out)
		}
	}
}

func TestOwnedAndRepaint(t *testing.T) {
	th := coloredTheme(t)
	var buf bytes.Buffer
	u := &ui{
		p:     terminal.NewPainter(&buf),
		ed:    terminal.NewEditor(nil),
		th:    th,
		width: 100,
	}

	// Open thinking + open tool with multiline long args + running spinner + >10 pending candidates.
	u.onReasoning("r1\nr2\nr3")
	u.tools = []*block{{kind: bTool, label: "c1 bash", args: "line1\n" + strings.Repeat("x", 120)}}
	u.running = true
	u.spin = 2

	many := make([]string, 13)
	for i := range many {
		many[i] = fmt.Sprintf("cand%02d", i)
	}
	u.ed = terminal.NewEditor(staticCompleter{cands: many})
	u.ed.Key(terminal.Key{Name: terminal.KeyTab}) // inserts LCP "cand" and populates 13 pending candidates

	lines, row, col := u.owned()
	joined := ansistrip(strings.Join(lines, "\n"))
	flat := ansistrip(strings.Join(lines, ""))
	for _, want := range []string{"▍ thinking", "r3", "⋯ [tool: c1 bash]", " ...", terminal.Frame(2) + " running…", "+3 more"} {
		if !strings.Contains(flat, want) {
			t.Errorf("owned missing %q in:\n%s", want, joined)
		}
	}
	if row != len(lines)-1 || col != 6 { // "› cand" -> 2 + 4 = 6
		t.Errorf("cursor = (%d, %d), want (%d, 6)", row, col, len(lines)-1)
	}

	// Unwinding changes spinner to "aborting…", bOutput has no thinking header, <=10 pending has no "+N more".
	u.unwinding = true
	u.cur = newBlock(bOutput, "out-line")
	u.ed = terminal.NewEditor(staticCompleter{cands: []string{"a", "b"}})
	u.ed.Key(terminal.Key{Name: terminal.KeyTab})
	lines2, _, _ := u.owned()
	joined2 := ansistrip(strings.Join(lines2, "\n"))
	if strings.Contains(joined2, "▍ thinking") || !strings.Contains(joined2, "aborting…") || strings.Contains(joined2, " more") {
		t.Fatalf("unexpected unwinding/output owned:\n%s", joined2)
	}

	// Placeholder hint takes precedence over pending and renders styled placeholder span.
	p := &pasteStore{}
	u.initPastes(p)
	feedPaste(u.ed, strings.Repeat("line\n", pasteMaxLines+1))
	lines3, _, _ := u.owned()
	raw3 := strings.Join(lines3, "\n")
	if !strings.Contains(ansistrip(raw3), "Tab expand · Backspace remove") {
		t.Fatalf("placeholder hint missing:\n%s", ansistrip(raw3))
	}
	if !strings.Contains(raw3, th.accent+th.bold) {
		t.Fatalf("styled placeholder span missing in %q", raw3)
	}

	// repaint clears dirty and writes to painter.
	u.dirty = true
	u.repaint()
	if u.dirty || buf.Len() == 0 {
		t.Fatalf("repaint: dirty=%v bufLen=%d", u.dirty, buf.Len())
	}
}

type staticCompleter struct{ cands []string }

func (s staticCompleter) Complete(string, bool) []string { return s.cands }

func TestStartTurnWithMockServer(t *testing.T) {
	// Success turn with tool call invoking WithDisplay -> onDiff, then final answer + usage.
	t.Run("success with write tool diff and usage", func(t *testing.T) {
		targetPath := filepath.Join(t.TempDir(), "hello.txt")
		var callCount atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			n := callCount.Add(1)
			if n == 1 {
				argsBytes, _ := json.Marshal(map[string]string{"path": targetPath, "content": "hi\n"})
				fmt.Fprintf(w, "data: {\"choices\":[{\"delta\":{\"reasoning_content\":\"plan\"}}]}\n\n")
				fmt.Fprintf(w, "data: {\"choices\":[{\"delta\":{\"tool_calls\":[{\"index\":0,\"id\":\"tc1\",\"type\":\"function\",\"function\":{\"name\":\"write\",\"arguments\":%q}}]}}]}\n\n", string(argsBytes))
				fmt.Fprintf(w, "data: {\"choices\":[{\"finish_reason\":\"tool_calls\"}]}\n\n")
				fmt.Fprintf(w, "data: [DONE]\n\n")
				return
			}
			fmt.Fprintf(w, "data: {\"choices\":[{\"delta\":{\"content\":\"All done\"}}]}\n\n")
			fmt.Fprintf(w, "data: {\"choices\":[{\"finish_reason\":\"stop\"}],\"usage\":{\"prompt_tokens\":10,\"completion_tokens\":5}}\n\n")
			fmt.Fprintf(w, "data: [DONE]\n\n")
		}))
		defer srv.Close()

		u, buf := testUI()
		u.ag = &nemo.Agent{
			Endpoint: srv.URL,
			Model:    "test-model",
			Tools:    []nemo.Tool{nemo.NewWriteTool()},
		}
		u.s = nemo.NewSession()
		u.ed = terminal.NewEditor(nil)
		u.agentCh = make(chan func(), 64)
		u.quit = make(chan struct{})
		defer close(u.quit)

		// Submit via onKey to cover normal submit path + ed.Add + startTurn.
		u.ed.Insert("write file")
		u.onKey(terminal.Key{Name: terminal.KeyEnter})
		if !u.running {
			t.Fatal("startTurn should set running=true")
		}

		deadline := time.After(5 * time.Second)
		for u.running {
			select {
			case fn := <-u.agentCh:
				fn()
			case <-deadline:
				t.Fatalf("timed out waiting for turn end; output:\n%s", buf.String())
			}
		}

		out := buf.String()
		for _, want := range []string{"write file", "plan", "[diff:", "[tool: tc1 write]", "All done", "[usage]"} {
			if !strings.Contains(out, want) {
				t.Errorf("missing %q in:\n%s", want, out)
			}
		}
	})

	// Server error triggers rollback + error notice.
	t.Run("server error", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.Error(w, "bad request", http.StatusBadRequest)
		}))
		defer srv.Close()

		u, buf := testUI()
		u.ag = &nemo.Agent{Endpoint: srv.URL, Model: "m"}
		u.s = nemo.NewSession()
		u.agentCh = make(chan func(), 32)
		u.quit = make(chan struct{})
		defer close(u.quit)

		u.startTurn("fail me")
		deadline := time.After(5 * time.Second)
		for u.running {
			select {
			case fn := <-u.agentCh:
				fn()
			case <-deadline:
				t.Fatal("timed out waiting for error endTurn")
			}
		}
		if !strings.Contains(buf.String(), "error:") {
			t.Fatalf("missing error notice: %q", buf.String())
		}
		if len(u.s.Messages) != 0 {
			t.Fatalf("session not rolled back on error: %#v", u.s.Messages)
		}
	})

	// Cancel mid-turn interrupts and rolls back.
	t.Run("cancel mid-turn", func(t *testing.T) {
		started := make(chan struct{})
		release := make(chan struct{})
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			select {
			case <-started:
			default:
				close(started)
			}
			select {
			case <-r.Context().Done():
			case <-release:
			}
		}))
		defer func() {
			close(release)
			srv.Close()
		}()

		u, buf := testUI()
		u.ag = &nemo.Agent{Endpoint: srv.URL, Model: "m"}
		u.s = nemo.NewSession()
		u.agentCh = make(chan func(), 32)
		u.quit = make(chan struct{})
		defer close(u.quit)

		u.startTurn("slow")
		select {
		case <-started:
		case <-time.After(5 * time.Second):
			t.Fatal("server never received request")
		}
		u.interrupt()
		deadline := time.After(5 * time.Second)
		for u.running {
			select {
			case fn := <-u.agentCh:
				fn()
			case <-deadline:
				t.Fatal("timed out waiting for canceled endTurn")
			}
		}
		if !strings.Contains(buf.String(), "interrupted; turn dropped") {
			t.Fatalf("missing interrupted notice: %q", buf.String())
		}
	})
}

type syncBuf struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (s *syncBuf) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.buf.Write(p)
}

func (s *syncBuf) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.buf.String()
}

func TestLoopLifecycle(t *testing.T) {
	pr, pw := io.Pipe()
	defer pw.Close()

	var out syncBuf
	var width atomic.Int32
	width.Store(80)

	sigCh := make(chan os.Signal, 2)
	u := &ui{
		ag:        &nemo.Agent{Model: "demo-model", Endpoint: "http://example.test"},
		s:         nemo.NewSession(),
		p:         terminal.NewPainter(&out),
		ed:        terminal.NewEditor(nil),
		th:        theme{},
		keys:      make(chan terminal.Key, 8),
		agentCh:   make(chan func(), 32),
		quit:      make(chan struct{}),
		width:     80,
		in:        pr,
		sizeFn:    func() (int, int) { return int(width.Load()), 24 },
		sigCh:     sigCh,
		tickEvery: 5 * time.Millisecond,
	}

	done := make(chan error, 1)
	go func() { done <- u.loop() }()

	// Wait for banner.
	waitFor := func(cond func() bool, desc string) {
		t.Helper()
		deadline := time.Now().Add(2 * time.Second)
		for time.Now().Before(deadline) {
			if cond() {
				return
			}
			time.Sleep(2 * time.Millisecond)
		}
		t.Fatalf("timed out waiting for %s; output:\n%s", desc, out.String())
	}

	waitFor(func() bool {
		s := out.String()
		return strings.Contains(s, "nemo: model=demo-model base=http://example.test")
	}, "banner")

	// Send key via real ReadKeys pipe.
	_, _ = pw.Write([]byte("hi"))
	waitFor(func() bool { return strings.Contains(out.String(), "› hi") }, "key input repaint")

	// Push agentCh closure that marks running + cancel so we test tick spinner, width resize, and SIGTERM while running.
	canceled := make(chan struct{})
	u.push(func() {
		u.running = true
		u.cancel = func() {
			select {
			case <-canceled:
			default:
				close(canceled)
			}
		}
		u.onSystem("from-agent")
	})
	waitFor(func() bool { return strings.Contains(out.String(), "from-agent") }, "agentCh dispatch")

	// Trigger resize + tick spinner.
	width.Store(60)
	waitFor(func() bool {
		return strings.Contains(out.String(), "running…")
	}, "spinner tick")

	// SIGTERM while running calls cancel rather than exiting.
	sigCh <- syscall.SIGTERM
	select {
	case <-canceled:
	case <-time.After(2 * time.Second):
		t.Fatal("SIGTERM while running did not cancel")
	}

	// Mark idle, then send SIGTERM to exit cleanly.
	idleDone := make(chan struct{})
	u.push(func() {
		u.running = false
		u.cancel = nil
		close(idleDone)
	})
	<-idleDone
	sigCh <- syscall.SIGTERM

	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("loop returned error: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("loop did not exit on idle SIGTERM")
	}

	// Verify u.quit was closed.
	select {
	case <-u.quit:
	default:
		t.Fatal("loop did not close quit channel")
	}
	_ = pw.Close()
}

func TestRunNonTTYReturnsError(t *testing.T) {
	devNull, err := os.Open(os.DevNull)
	if err != nil {
		t.Fatal(err)
	}
	defer devNull.Close()

	origStdin := os.Stdin
	os.Stdin = devNull
	defer func() { os.Stdin = origStdin }()

	if err := Run(&nemo.Agent{}); err == nil {
		t.Fatal("Run with /dev/null stdin should return an error")
	}
}
