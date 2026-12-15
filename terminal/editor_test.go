package terminal

import (
	"os"
	"strings"
	"testing"
)

type fakeCompleter struct{ cands []string }

func (f fakeCompleter) Complete(token string, first bool) []string { return f.cands }

// recCompleter records what the editor hands over.
type recCompleter struct {
	tok   string
	first bool
	cands []string
}

func (r *recCompleter) Complete(token string, first bool) []string {
	r.tok, r.first = token, first
	return r.cands
}

func TestEditorBasics(t *testing.T) {
	e := NewEditor(nil)
	e.Insert("hello")
	e.Key(Key{Name: KeyLeft})
	e.Key(Key{Name: KeyBackspace})
	if got := e.Text(); got != "helo" {
		t.Fatalf("text = %q, want %q", got, "helo")
	}
	if !e.Key(Key{Name: KeyEnter}) {
		t.Fatal("enter should submit a non-empty buffer")
	}
	e.Reset()
	if !e.Empty() || e.Key(Key{Name: KeyEnter}) {
		t.Fatal("empty buffer must not submit")
	}
}

func TestEditorMultiline(t *testing.T) {
	e := NewEditor(nil)
	e.Insert("a")
	e.Key(Key{Name: KeyShiftEnter})
	e.Insert("b")
	if got := e.Text(); got != "a\nb" {
		t.Fatalf("text = %q, want %q", got, "a\nb")
	}
	e.Key(Key{Name: KeyUp}) // visual line up, not history
	lines, row, col := e.Render(80)
	if len(lines) != 2 || lines[0] != "› a" || lines[1] != "  b" {
		t.Fatalf("lines = %q", lines)
	}
	if row != 0 || col != 3 {
		t.Fatalf("cursor = %d,%d, want 0,3", row, col)
	}
}

func TestEditorHistoryDraft(t *testing.T) {
	e := NewEditor(nil)
	e.Add("one")
	e.Add("two")
	e.Insert("draft")
	e.Key(Key{Name: KeyUp}) // first row -> history up
	if got := e.Text(); got != "two" {
		t.Fatalf("after up = %q, want %q", got, "two")
	}
	e.Key(Key{Name: KeyUp})
	if got := e.Text(); got != "one" {
		t.Fatalf("after up up = %q, want %q", got, "one")
	}
	e.Key(Key{Name: KeyDown})
	e.Key(Key{Name: KeyDown}) // past the end: draft restored
	if got := e.Text(); got != "draft" {
		t.Fatalf("after down down = %q, want %q", got, "draft")
	}
}

func TestEditorWideCursor(t *testing.T) {
	e := NewEditor(nil)
	e.Insert("世界")
	_, row, col := e.Render(80)
	if row != 0 || col != 6 { // prompt 2 + 4 cells
		t.Fatalf("cursor = %d,%d, want 0,6", row, col)
	}
}

func TestEditorCompletion(t *testing.T) {
	e := NewEditor(fakeCompleter{[]string{"c/", "cc/"}})
	e.Insert("sr")
	e.Key(Key{Name: KeyTab}) // first tab: insert lcp "c", list candidates
	if got := e.Text(); got != "src" {
		t.Fatalf("text = %q, want %q", got, "src")
	}
	if got := e.Pending(); got[0] != "src/" || got[1] != "srcc/" {
		t.Fatalf("pending = %v, want [src/ srcc/]", got)
	}
	e.Key(Key{Name: KeyTab}) // second tab: prefill the first option
	if got := e.Text(); got != "src/" {
		t.Fatalf("after cycle 1 = %q, want src/", got)
	}
	if got := e.Pending(); got[0] != "src/ ←" {
		t.Fatalf("pending = %v, want first marked", got)
	}
	e.Key(Key{Name: KeyTab}) // third tab: switch to the next one
	if got := e.Text(); got != "srcc/" {
		t.Fatalf("after cycle 2 = %q, want srcc/", got)
	}
	e.Key(Key{Name: KeyTab}) // wraps around
	if got := e.Text(); got != "src/" {
		t.Fatalf("after cycle 3 = %q, want src/ (wrapped)", got)
	}
	e.Key(Key{Name: KeyRune, R: 'x'}) // any other key clears the state
	if len(e.Pending()) != 0 {
		t.Fatal("pending should clear on non-tab key")
	}

	e2 := NewEditor(fakeCompleter{[]string{"c/"}})
	e2.Insert("sr")
	e2.Key(Key{Name: KeyTab}) // single: insert it, no cycle state
	if got := e2.Text(); got != "src/" {
		t.Fatalf("text = %q, want %q", got, "src/")
	}
	if len(e2.Pending()) != 0 {
		t.Fatal("single candidate must not open a cycle")
	}
}

// TestEditorCompletionHandoff pins what the completer is given: the runes
// left of the cursor and whether they begin the buffer. The completer must
// never see the whole line plus a cursor index — a rune index read as a
// byte offset cut the token short and doubled its tail.
func TestEditorCompletionHandoff(t *testing.T) {
	c := &recCompleter{cands: []string{"mo.go", "mo_test.go"}}
	e := NewEditor(c)
	e.Insert("смотри ne") // multi-byte runes before the token
	e.Key(Key{Name: KeyTab})
	if c.tok != "ne" || c.first {
		t.Fatalf("completer got (%q, %v), want (\"ne\", false)", c.tok, c.first)
	}
	if got := e.Text(); got != "смотри nemo" {
		t.Fatalf("text = %q, want %q", got, "смотри nemo")
	}
	if got := e.Pending(); got[0] != "nemo.go" || got[1] != "nemo_test.go" {
		t.Fatalf("pending = %v, want [nemo.go nemo_test.go]", got)
	}

	c2 := &recCompleter{cands: []string{"it"}}
	e2 := NewEditor(c2)
	e2.Insert("ex")
	e2.Key(Key{Name: KeyTab})
	if c2.tok != "ex" || !c2.first {
		t.Fatalf("completer got (%q, %v), want (\"ex\", true)", c2.tok, c2.first)
	}
}

func TestEditorWrapWidth(t *testing.T) {
	e := NewEditor(nil)
	e.Insert("0123456789012345678901234567890123456789")
	lines, _, _ := e.Render(30)
	for _, l := range lines {
		if w := String(l); w > 29 {
			t.Errorf("line %q occupies %d cells, want <= 29", l, w)
		}
	}
}

func TestEditorWordMotion(t *testing.T) {
	e := NewEditor(nil)
	e.Insert("hello world")
	e.Key(Key{Name: KeyLeft, Alt: true}) // Option+← over "world"
	if e.cur != 6 {
		t.Fatalf("alt+left: cursor = %d, want 6", e.cur)
	}
	e.Key(Key{Name: KeyRune, R: 'b', Alt: true}) // ESC-b form of Option+←
	if e.cur != 0 {
		t.Fatalf("alt+b: cursor = %d, want 0", e.cur)
	}
	e.Key(Key{Name: KeyRight, Alt: true}) // Option+→ over "hello"
	if e.cur != 5 {
		t.Fatalf("alt+right: cursor = %d, want 5", e.cur)
	}
	e.Key(Key{Name: KeyRune, R: 'f', Alt: true}) // ESC-f form of Option+→
	if e.cur != 11 {
		t.Fatalf("alt+f: cursor = %d, want 11", e.cur)
	}
	if got := e.Text(); got != "hello world" {
		t.Fatalf("motion must not edit the text, got %q", got)
	}
	e.Key(Key{Name: KeyLeft, Ctrl: true}) // ctrl+← keeps word-jumping too
	if e.cur != 6 {
		t.Fatalf("ctrl+left: cursor = %d, want 6", e.cur)
	}
}

func TestEditorNewlineKeys(t *testing.T) {
	e := NewEditor(nil)
	e.Insert("a")
	for _, k := range []Key{
		{Name: KeyShiftEnter},       // Ctrl+J / bare LF decodes to this
		{Name: KeyEnter, Alt: true}, // ESC CR (Alt+Enter)
	} {
		if e.Key(k) {
			t.Fatalf("%+v must insert a newline, not submit", k)
		}
	}
	if got := e.Text(); got != "a\n\n" {
		t.Fatalf("text = %q, want %q", got, "a\n\n")
	}
	if !e.Key(Key{Name: KeyEnter}) {
		t.Fatal("plain enter must submit")
	}
}

func TestEditorPasteHandler(t *testing.T) {
	e := NewEditor(nil)
	var got string
	e.SetPasteHandler(func(s string) (string, error) {
		got = s
		return "[marker]", nil
	})
	e.Insert("pre")
	e.Key(Key{Name: KeyPasteStart})
	e.Key(Key{Name: KeyRune, R: 'a'})
	e.Key(Key{Name: KeyEnter})
	e.Key(Key{Name: KeyTab})
	e.Key(Key{Name: KeyRune, R: 'b'})
	// Nothing is inserted until the paste ends.
	if e.Text() != "pre" {
		t.Fatalf("text during paste = %q, want pre", e.Text())
	}
	e.Key(Key{Name: KeyPasteEnd})
	if got != "a\n\tb" {
		t.Fatalf("handler got %q, want %q", got, "a\n\tb")
	}
	if e.Text() != "pre[marker]" {
		t.Fatalf("text = %q, want pre[marker]", e.Text())
	}

	// No handler: content is inserted inline as before.
	e2 := NewEditor(nil)
	e2.Key(Key{Name: KeyPasteStart})
	e2.Key(Key{Name: KeyRune, R: 'x'})
	e2.Key(Key{Name: KeyPasteEnd})
	if e2.Text() != "x" {
		t.Fatalf("inline paste = %q, want x", e2.Text())
	}
}

func TestEditorPasteTooLarge(t *testing.T) {
	e := NewEditor(nil)
	e.SetPasteHandler(func(s string) (string, error) { t.Fatal("handler called for oversized paste"); return s, nil })
	e.Key(Key{Name: KeyPasteStart})
	for i := 0; i < maxPasteBytes+1; i++ {
		e.Key(Key{Name: KeyRune, R: 'x'})
	}
	e.Key(Key{Name: KeyPasteEnd})
	if got := e.Text(); got != "[paste too large; dropped]" {
		t.Fatalf("text = %q", got)
	}
}

func TestEditorPasteDetails(t *testing.T) {
	// Tabs reach the handler verbatim so saved files keep them; inline
	// pastes still display tabs as spaces through Insert.
	e := NewEditor(nil)
	var got string
	e.SetPasteHandler(func(s string) (string, error) { got = s; return s, nil })
	e.Key(Key{Name: KeyPasteStart})
	e.Key(Key{Name: KeyRune, R: 'a'})
	e.Key(Key{Name: KeyTab})
	e.Key(Key{Name: KeyRune, R: '\t'})
	e.Key(Key{Name: KeyRune, R: 'b'})
	e.Key(Key{Name: KeyRune, R: 'c', Ctrl: true}) // 0x03 -> Ctrl+c: drop
	e.Key(Key{Name: KeyRune, R: 'x', Alt: true})  // ESC x: drop
	if !e.Pasting() {
		t.Fatal("Pasting() = false during paste")
	}
	e.Key(Key{Name: KeyPasteEnd})
	if e.Pasting() {
		t.Fatal("Pasting() = true after paste")
	}
	if got != "a\t\tb" {
		t.Fatalf("handler got %q, want %q", got, "a\t\tb")
	}
	if want := "a  b"; e.Text() != want {
		t.Fatalf("inline text = %q, want %q", e.Text(), want)
	}

	e2 := NewEditor(nil)
	e2.Key(Key{Name: KeyPasteStart})
	e2.Key(Key{Name: KeyTab})
	e2.Key(Key{Name: KeyPasteEnd})
	if e2.Text() != " " {
		t.Fatalf("inline tab = %q, want space", e2.Text())
	}

	// Empty paste: handler is not called and buffer is untouched.
	e3 := NewEditor(nil)
	e3.Insert("pre")
	called := false
	e3.SetPasteHandler(func(s string) (string, error) { called = true; return s, nil })
	e3.Key(Key{Name: KeyPasteStart})
	e3.Key(Key{Name: KeyPasteEnd})
	if called || e3.Text() != "pre" {
		t.Fatalf("empty paste: called=%v text=%q", called, e3.Text())
	}

	// Handler error becomes a visible marker.
	e4 := NewEditor(nil)
	e4.SetPasteHandler(func(s string) (string, error) { return "", os.ErrPermission })
	e4.Key(Key{Name: KeyPasteStart})
	e4.Key(Key{Name: KeyRune, R: 'x'})
	e4.Key(Key{Name: KeyPasteEnd})
	if got := e4.Text(); !strings.Contains(got, "paste not saved") {
		t.Fatalf("error marker missing: %q", got)
	}
}

func TestEditorPasteBackspace(t *testing.T) {
	e := NewEditor(nil)
	e.Insert("pre")
	var got string
	e.SetPasteHandler(func(s string) (string, error) { got = s; return "[p]", nil })
	e.Key(Key{Name: KeyPasteStart})
	e.Key(Key{Name: KeyRune, R: 'a'})
	e.Key(Key{Name: KeyRune, R: 'b'})
	e.Key(Key{Name: KeyBackspace})
	if e.pasteBytes != 1 || string(e.pasteBuf) != "a" {
		t.Fatalf("after backspace: bytes=%d buf=%q", e.pasteBytes, string(e.pasteBuf))
	}
	// Leading backspace / backspace on empty paste must not touch pre-text.
	e.Key(Key{Name: KeyBackspace})
	e.Key(Key{Name: KeyBackspace})
	e.Key(Key{Name: KeyPasteEnd})
	if got != "" || e.Text() != "pre" {
		t.Fatalf("got=%q text=%q", got, e.Text())
	}

	// Backspace after overflow must not delete pre-existing editor text.
	e2 := NewEditor(nil)
	e2.Insert("keep")
	e2.SetPasteHandler(func(s string) (string, error) { return s, nil })
	e2.Key(Key{Name: KeyPasteStart})
	for i := 0; i < maxPasteBytes+1; i++ {
		e2.Key(Key{Name: KeyRune, R: 'x'})
	}
	e2.Key(Key{Name: KeyBackspace})
	e2.Key(Key{Name: KeyPasteEnd})
	if got := e2.Text(); !strings.HasPrefix(got, "keep") {
		t.Fatalf("pre-paste text lost: %q", got)
	}
}

func TestEditorCancelPaste(t *testing.T) {
	e := NewEditor(nil)
	e.Insert("pre")
	e.SetPasteHandler(func(s string) (string, error) { t.Fatal("handler called after cancel"); return s, nil })
	e.Key(Key{Name: KeyPasteStart})
	e.Key(Key{Name: KeyRune, R: 'x'})
	e.CancelPaste()
	if e.Pasting() || len(e.pasteBuf) != 0 || e.pasteBytes != 0 {
		t.Fatalf("cancel left state: pasting=%v buf=%q bytes=%d", e.Pasting(), string(e.pasteBuf), e.pasteBytes)
	}
	e.Key(Key{Name: KeyRune, R: 'y'})
	if got := e.Text(); got != "prey" {
		t.Fatalf("text after cancel = %q, want prey", got)
	}
}
