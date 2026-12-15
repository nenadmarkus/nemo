package terminal

// editor.go: a multi-line line editor — rune buffer with embedded '\n',
// cursor, in-memory history. Key mutates; Render is pure. Cursor math is
// in display cells (wide runes count 2, combining marks 0), so CJK and
// emoji behave. Tab completion goes through Completer; the candidate list
// stays in state for the app to render as a ghost line.

import (
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"
)

const (
	histCap       = 500     // history entries kept in memory
	editorWindow  = 12      // max editor lines shown (windowed around the cursor)
	maxPasteBytes = 1 << 20 // pastes over this are dropped instead of buffered
)

// Placeholder is an atomic chip embedded in the editor buffer. ID is opaque
// to the editor; the app resolves it for expansion and deletion. Label must
// not contain newlines (line math assumes atoms stay on one logical line).
type Placeholder struct {
	ID    int
	Label string
}

// PasteResult is what a paste handler returns: either inline Text or a
// Placeholder inserted at the cursor.
type PasteResult struct {
	Text        string
	Placeholder *Placeholder
}

// Span is one run of rendered editor text; Placeholder marks chip runs so
// the app can style them.
type Span struct {
	Text        string
	Placeholder bool
}

// Line is one rendered visual line as styled spans.
type Line []Span

// PlaceholderSide says which edge of a placeholder the cursor sits on.
type PlaceholderSide int

const (
	AtPlaceholderStart PlaceholderSide = iota
	AtPlaceholderEnd
)

// atom is a Placeholder occupying buf[start:end].
type atom struct {
	start, end int
	ph         Placeholder
}

// Editor is one editable prompt.
type Editor struct {
	buf               []rune
	cur               int // rune index
	atoms             []atom
	history           []string
	hIdx              int // len(history) = live draft
	draft             string
	draftAtoms        []atom
	paste             bool
	pasteBuf          []rune
	pasteBytes        int
	pasteOverflow     bool
	pasteHandler      func(string) (PasteResult, error)
	expandPlaceholder func(int) (string, error)
	removePlaceholder func(int)
	historyFormat     func(string) string
	pending           []string // full candidate names for cycling + the ghost line
	tokStart          int      // rune index where the candidates' token starts
	pendIdx           int      // candidate chosen by cycling (-1 = lcp only)
	completer         Completer
}

// NewEditor builds an editor around a completer (nil disables Tab).
func NewEditor(c Completer) *Editor { return &Editor{completer: c} }

// SetPasteHandler installs the callback that receives a completed bracketed
// paste. It returns either inline text or a placeholder inserted at the
// cursor. A returned error is shown as a dropped-paste marker.
func (e *Editor) SetPasteHandler(f func(string) (PasteResult, error)) {
	e.pasteHandler = f
}

// SetPlaceholderHandlers installs the callbacks for expanding a placeholder
// (Tab) and for removing one (Backspace/Delete/line kills). expand returns
// the replacement text; on error the placeholder is left intact.
func (e *Editor) SetPlaceholderHandlers(expand func(int) (string, error), remove func(int)) {
	e.expandPlaceholder = expand
	e.removePlaceholder = remove
}

// SetHistoryFormatter transforms recalled history lines before they enter
// the buffer (used to annotate markers whose files are gone).
func (e *Editor) SetHistoryFormatter(f func(string) string) {
	e.historyFormat = f
}

// Pasting reports whether a bracketed paste is in progress.
func (e *Editor) Pasting() bool { return e.paste }

// CancelPaste abandons an in-progress bracketed paste, dropping its buffer
// and leaving the editor's existing text untouched. It is the escape hatch
// for a lost KeyPasteEnd.
func (e *Editor) CancelPaste() {
	e.paste = false
	e.pasteBuf = nil
	e.pasteBytes = 0
	e.pasteOverflow = false
}

// normalizeRunes converts tabs to spaces and drops control runes other than
// newline, matching what the editor can display and lay out.
func normalizeRunes(s string) []rune {
	out := make([]rune, 0, len(s))
	for _, r := range s {
		switch {
		case r == '\t':
			r = ' '
		case r != '\n' && r < ' ':
			continue
		}
		out = append(out, r)
	}
	return out
}

// Insert inserts s at the cursor; tabs become spaces, control runes other
// than newline are dropped.
func (e *Editor) Insert(s string) {
	e.cur = e.insertNormalizedAt(e.cur, s)
}

// insertNormalizedAt inserts normalized s at pos and returns the end pos.
func (e *Editor) insertNormalizedAt(pos int, s string) int {
	rs := normalizeRunes(s)
	e.insertRunesAt(pos, rs)
	return pos + len(rs)
}

// insertRunesAt splices raw runes at pos without normalization, shifting
// placeholders that start at or after pos.
func (e *Editor) insertRunesAt(pos int, rs []rune) {
	n := len(rs)
	if n == 0 {
		return
	}
	for i := range e.atoms {
		if e.atoms[i].start >= pos {
			e.atoms[i].start += n
			e.atoms[i].end += n
		}
	}
	e.buf = append(e.buf, make([]rune, n)...)
	copy(e.buf[pos+n:], e.buf[pos:])
	copy(e.buf[pos:], rs)
}

func (e *Editor) insertRune(r rune) {
	e.insertRunesAt(e.cur, []rune{r})
	e.cur++
}

// sanitizeLabel keeps a placeholder label single-line and non-empty so it
// can never break the atom/line invariants.
func sanitizeLabel(s string) string {
	var b strings.Builder
	for _, r := range s {
		switch {
		case r == '\n' || r == '\r' || r == '\t':
			r = ' '
		case r < ' ':
			continue
		}
		b.WriteRune(r)
	}
	if b.Len() == 0 {
		return "[paste]"
	}
	return b.String()
}

// insertPlaceholder inserts ph's label at the cursor as an atom.
func (e *Editor) insertPlaceholder(ph Placeholder) {
	ph.Label = sanitizeLabel(ph.Label)
	rs := []rune(ph.Label)
	start := e.cur
	e.insertRunesAt(start, rs)
	a := atom{start: start, end: start + len(rs), ph: ph}
	e.atoms = append(e.atoms, a)
	sortAtoms(e.atoms)
	e.cur = start + len(rs)
}

func sortAtoms(atoms []atom) {
	for i := 1; i < len(atoms); i++ {
		for j := i; j > 0 && atoms[j].start < atoms[j-1].start; j-- {
			atoms[j], atoms[j-1] = atoms[j-1], atoms[j]
		}
	}
}

func (e *Editor) atomContaining(pos int) *atom {
	for i := range e.atoms {
		if e.atoms[i].start <= pos && pos < e.atoms[i].end {
			return &e.atoms[i]
		}
	}
	return nil
}

// atomEndingAt returns the placeholder whose right edge is at pos.
func (e *Editor) atomEndingAt(pos int) (atom, bool) {
	for _, a := range e.atoms {
		if a.end == pos {
			return a, true
		}
	}
	return atom{}, false
}

// atomStartingAt returns the placeholder whose left edge is at pos.
func (e *Editor) atomStartingAt(pos int) (atom, bool) {
	for _, a := range e.atoms {
		if a.start == pos {
			return a, true
		}
	}
	return atom{}, false
}

// atomAtEdge returns the placeholder touching the cursor, preferring the
// left one when two are adjacent.
func (e *Editor) atomAtEdge() (atom, bool) {
	if a, ok := e.atomEndingAt(e.cur); ok {
		return a, true
	}
	return e.atomStartingAt(e.cur)
}

// snapOut moves pos out of any atom it landed inside (closest edge).
func (e *Editor) snapOut(pos int) int {
	if a := e.atomContaining(pos); a != nil {
		if pos-a.start <= a.end-pos {
			return a.start
		}
		return a.end
	}
	return pos
}

// PlaceholderAtCursor reports the placeholder touching the cursor, preferring
// the left one between two adjacent placeholders.
func (e *Editor) PlaceholderAtCursor() (Placeholder, PlaceholderSide, bool) {
	for _, a := range e.atoms {
		if a.end == e.cur {
			return a.ph, AtPlaceholderEnd, true
		}
	}
	for _, a := range e.atoms {
		if a.start == e.cur {
			return a.ph, AtPlaceholderStart, true
		}
	}
	return Placeholder{}, 0, false
}

// deleteRange removes buf[start:end], expanding to whole placeholders that
// overlap the range. With notify, each removed placeholder's callback runs.
func (e *Editor) deleteRange(start, end int, notify bool) {
	if start < 0 {
		start = 0
	}
	if end > len(e.buf) {
		end = len(e.buf)
	}
	if start >= end {
		return
	}
	// Grow to cover any atom touched by the range.
	for {
		grew := false
		for _, a := range e.atoms {
			if a.start < end && a.end > start {
				if a.start < start {
					start = a.start
					grew = true
				}
				if a.end > end {
					end = a.end
					grew = true
				}
			}
		}
		if !grew {
			break
		}
	}
	n := end - start
	var removed []int
	kept := e.atoms[:0]
	for _, a := range e.atoms {
		if a.start >= start && a.end <= end {
			removed = append(removed, a.ph.ID)
			continue
		}
		if a.start >= end {
			a.start -= n
			a.end -= n
		}
		kept = append(kept, a)
	}
	e.atoms = kept
	e.buf = append(e.buf[:start], e.buf[end:]...)
	if notify {
		for _, id := range removed {
			if e.removePlaceholder != nil {
				e.removePlaceholder(id)
			}
		}
	}
}

// expandAt replaces the placeholder atom with text at the cursor.
func (e *Editor) expandAt(a atom) {
	if e.expandPlaceholder == nil {
		return
	}
	text, err := e.expandPlaceholder(a.ph.ID)
	if err != nil {
		return
	}
	start, end := a.start, a.end
	// Drop the atom without notifying removal: expand already consumed it.
	e.deleteRange(start, end, false)
	e.cur = e.insertNormalizedAt(start, text)
}

// removeAtomAt deletes atom a and notifies the app.
func (e *Editor) removeAtomAt(a atom) {
	start := a.start
	e.deleteRange(a.start, a.end, true)
	e.cur = start
}

// Serialize renders the buffer for submission, replacing each placeholder
// with replace(id).
func (e *Editor) Serialize(replace func(id int) string) string {
	if len(e.atoms) == 0 {
		return string(e.buf)
	}
	var b strings.Builder
	pos := 0
	for _, a := range e.atoms {
		b.WriteString(string(e.buf[pos:a.start]))
		b.WriteString(replace(a.ph.ID))
		pos = a.end
	}
	b.WriteString(string(e.buf[pos:]))
	return b.String()
}

func (e *Editor) appendPaste(r rune) {
	if e.pasteOverflow {
		return
	}
	n := utf8.RuneLen(r)
	if e.pasteBytes+n > maxPasteBytes {
		e.pasteOverflow = true
		e.pasteBuf = nil
		e.pasteBytes = 0
		return
	}
	e.pasteBuf = append(e.pasteBuf, r)
	e.pasteBytes += n
}

// finishPaste delivers the buffered paste to the handler (or inserts it
// inline when there is none) and clears the paste buffer.
func (e *Editor) finishPaste() {
	e.paste = false
	text := string(e.pasteBuf)
	e.pasteBuf = nil
	e.pasteBytes = 0
	if e.pasteOverflow {
		e.pasteOverflow = false
		e.Insert("[paste too large; dropped]")
		return
	}
	if text == "" {
		return
	}
	if e.pasteHandler == nil {
		e.Insert(text)
		return
	}
	res, err := e.pasteHandler(text)
	if err != nil {
		e.Insert("[paste not saved: " + err.Error() + "]")
		return
	}
	if res.Placeholder != nil {
		e.insertPlaceholder(*res.Placeholder)
		return
	}
	e.Insert(res.Text)
}

// Text returns the whole buffer.
func (e *Editor) Text() string { return string(e.buf) }

// Empty reports whether the buffer holds only whitespace.
func (e *Editor) Empty() bool {
	for _, r := range e.buf {
		if !unicode.IsSpace(r) {
			return false
		}
	}
	return true
}

// Reset clears the buffer after a submit and drops the ghost list. It always
// releases current atoms and any saved history-draft atoms via the remove
// callback; callers should serialize the buffer first so pastes materialize.
func (e *Editor) Reset() {
	e.notifyAtoms(e.atoms)
	e.notifyAtoms(e.draftAtoms)
	e.buf = nil
	e.cur = 0
	e.atoms = nil
	e.draft = ""
	e.draftAtoms = nil
	e.pending = nil
	e.hIdx = len(e.history)
}

// notifyAtoms tells the app to release every placeholder in atoms.
func (e *Editor) notifyAtoms(atoms []atom) {
	if e.removePlaceholder == nil {
		return
	}
	for _, a := range atoms {
		e.removePlaceholder(a.ph.ID)
	}
}

// Add records a submitted line in history (consecutive dedupe, capped).
func (e *Editor) Add(line string) {
	if n := len(e.history); n == 0 || e.history[n-1] != line {
		e.history = append(e.history, line)
		if len(e.history) > histCap {
			e.history = e.history[len(e.history)-histCap:]
		}
	}
	e.hIdx = len(e.history)
}

// Pending returns the current completion candidates for the ghost
// line, as full continuations; the one selected by cycling is marked.
func (e *Editor) Pending() []string {
	if len(e.pending) == 0 {
		return nil
	}
	out := make([]string, len(e.pending))
	for i, c := range e.pending {
		if i == e.pendIdx {
			c += " ←"
		}
		out[i] = c
	}
	return out
}

// Key applies one keypress, returning true when the buffer should be
// submitted (the caller reads Serialize, then calls Reset).
func (e *Editor) Key(k Key) bool {
	if k.Name != KeyTab {
		e.pending = nil
	}
	if e.paste {
		switch k.Name {
		case KeyEnter, KeyShiftEnter:
			e.appendPaste('\n')
		case KeyTab:
			e.appendPaste('\t')
		case KeyRune:
			if k.Ctrl || k.Alt {
				// Control bytes arrive as Ctrl+letter keys; drop them rather
				// than appending the letter. ESC-prefixed sequences likewise.
			} else if k.R == '\t' || k.R == '\n' || k.R >= ' ' {
				e.appendPaste(k.R)
			}
		case KeyBackspace:
			if !e.pasteOverflow {
				if n := len(e.pasteBuf); n > 0 {
					r := e.pasteBuf[n-1]
					e.pasteBuf = e.pasteBuf[:n-1]
					e.pasteBytes -= utf8.RuneLen(r)
				}
			}
		case KeyPasteEnd:
			e.finishPaste()
		}
		return false
	}
	switch k.Name {
	case KeyEnter:
		if k.Alt {
			e.insertRune('\n')
			return false
		}
		return len(e.buf) > 0
	case KeyShiftEnter:
		e.insertRune('\n')
	case KeyTab:
		if a, ok := e.atomAtEdge(); ok {
			e.expandAt(a)
		} else {
			e.complete()
		}
	case KeyBackspace:
		e.backspace()
	case KeyDelete:
		if a, ok := e.atomStartingAt(e.cur); ok {
			e.removeAtomAt(a)
		} else {
			e.deleteRange(e.cur, e.cur+1, true)
		}
	case KeyLeft:
		if k.Ctrl || k.Alt { // Ctrl/Option+←: word motion
			e.wordBack()
		} else if a, ok := e.atomEndingAt(e.cur); ok {
			e.cur = a.start
		} else if e.cur > 0 {
			e.cur--
		}
	case KeyRight:
		if k.Ctrl || k.Alt {
			e.wordFwd()
		} else if a, ok := e.atomStartingAt(e.cur); ok {
			e.cur = a.end
		} else if e.cur < len(e.buf) {
			e.cur++
		}
	case KeyUp:
		e.up()
	case KeyDown:
		e.down()
	case KeyHome:
		e.cur = e.lineStart()
	case KeyEnd:
		e.cur = e.lineEnd()
	case KeyPasteStart:
		e.paste = true
		e.pasteBuf = nil
		e.pasteBytes = 0
		e.pasteOverflow = false
	case KeyPasteEnd:
		e.paste = false
	case KeyRune:
		if k.Ctrl {
			switch k.R {
			case 'a':
				e.cur = e.lineStart()
			case 'e':
				e.cur = e.lineEnd()
			case 'h':
				e.backspace()
			case 'k':
				le := e.lineEnd()
				e.deleteRange(e.cur, le, true)
			case 'u':
				ls := e.lineStart()
				e.deleteRange(ls, e.cur, true)
				e.cur = ls
			case 'w':
				prev := e.cur
				e.wordBack()
				e.deleteRange(e.cur, prev, true)
			case 'd':
				if a, ok := e.atomStartingAt(e.cur); ok {
					e.removeAtomAt(a)
				} else {
					e.deleteRange(e.cur, e.cur+1, true)
				}
			}
		} else if k.Alt && k.R == 'b' {
			// ESC b / ESC f: how some terminals encode Option+←/→
			// (iTerm2 default bindings, readline meta-b/f).
			e.wordBack()
		} else if k.Alt && k.R == 'f' {
			e.wordFwd()
		} else {
			e.insertRune(k.R)
		}
	}
	return false
}

// Render lays the editor out for a width-wide screen and returns plain
// display lines (chips rendered as their labels).
func (e *Editor) Render(width int) (lines []string, curRow, curCol int) {
	spans, curRow, curCol := e.RenderSpans(width)
	lines = make([]string, len(spans))
	for i, l := range spans {
		var b strings.Builder
		for _, sp := range l {
			b.WriteString(sp.Text)
		}
		lines[i] = b.String()
	}
	return lines, curRow, curCol
}

// RenderSpans lays the editor out for a width-wide screen: "› " prompts the
// first line, continuations indent two spaces, long lines wrap. Returns
// styled-by-kind spans per visual line and the cursor position (row within
// lines, column in cells).
func (e *Editor) RenderSpans(width int) (lines []Line, curRow, curCol int) {
	if width < 8 {
		width = 8
	}
	const pfxW = 2
	wrapW := width - pfxW - 1 // never touch the last column
	if wrapW < 4 {
		wrapW = 4
	}
	track := true
	var raw []Line
	// Logical lines split on newlines; each is wrapped independently.
	for ls := 0; ls <= len(e.buf); {
		le := ls
		for le < len(e.buf) && e.buf[le] != '\n' {
			le++
		}
		var cur Line
		cells := 0
		appendText := func(text string, ph bool) {
			if n := len(cur); n > 0 && cur[n-1].Placeholder == ph {
				cur[n-1].Text += text
				return
			}
			cur = append(cur, Span{Text: text, Placeholder: ph})
		}
		gi := ls
		for rest := string(e.buf[ls:le]); rest != ""; {
			c, w, r := Next(rest)
			rc := utf8.RuneCountInString(c)
			if w > 0 && cells+w > wrapW {
				raw = append(raw, cur)
				cur = nil
				cells = 0
			}
			if track && gi >= e.cur {
				curRow = len(raw)
				curCol = pfxW + cells
				track = false
			}
			appendText(c, e.atomContaining(gi) != nil)
			cells += w
			gi += rc
			rest = r
		}
		if track && e.cur >= ls && e.cur <= le {
			curRow = len(raw)
			curCol = pfxW + cells
			track = false
		}
		raw = append(raw, cur)
		if le == len(e.buf) {
			break
		}
		ls = le + 1
	}
	// Prefixes: "› " on the first line, two spaces elsewhere.
	for i, l := range raw {
		p := "  "
		if i == 0 {
			p = "› "
		}
		lines = append(lines, append(Line{{Text: p}}, l...))
	}
	// Window to a bounded number of lines around the cursor.
	if n := len(lines); n > editorWindow {
		start := curRow - editorWindow + 2
		if start < 0 {
			start = 0
		}
		if start > n-editorWindow {
			start = n - editorWindow
		}
		lines = append([]Line(nil), lines[start:start+editorWindow]...)
		if start > 0 {
			lines = append([]Line{{{Text: "… +" + strconv.Itoa(start) + " lines above"}}}, lines...)
			curRow -= start - 1
		}
	}
	if curRow < 0 {
		curRow = 0
	}
	return lines, curRow, curCol
}

// complete runs Tab completion for the token left of the cursor. The
// first Tab inserts the longest common prefix and lists the candidates;
// every further Tab replaces the token with the next full candidate in
// turn (wrapping), readline-style. Any other key restarts the cycle.
func (e *Editor) complete() {
	if e.completer == nil {
		return
	}
	if e.pending != nil {
		e.pendIdx = (e.pendIdx + 1) % len(e.pending)
		e.replaceToken(e.tokStart, e.pending[e.pendIdx])
		return
	}
	tokStart := e.cur
	for tokStart > 0 {
		if r := e.buf[tokStart-1]; r == ' ' || r == '\t' || r == '\n' {
			break
		}
		if e.atomContaining(tokStart-1) != nil {
			break // do not complete across placeholder labels
		}
		tokStart--
	}
	token := string(e.buf[tokStart:e.cur])
	cands := e.completer.Complete(token, tokStart == 0)
	if len(cands) <= 1 {
		if len(cands) == 1 {
			e.Insert(cands[0])
		}
		return
	}
	fulls := make([]string, len(cands))
	for i, c := range cands {
		fulls[i] = token + c
	}
	e.tokStart = tokStart
	e.pending = fulls
	e.pendIdx = -1
	if lcp := commonPrefix(cands); lcp != "" {
		e.Insert(lcp)
	}
}

// replaceToken replaces the buffer range [start, cur) with s.
func (e *Editor) replaceToken(start int, s string) {
	rs := []rune(s)
	e.deleteRange(start, e.cur, true)
	e.cur = start
	e.insertRunesAt(start, rs)
	e.cur = start + len(rs)
}

func commonPrefix(cands []string) string {
	if len(cands) == 0 {
		return ""
	}
	p := cands[0]
	for _, c := range cands[1:] {
		for !stringsHasPrefix(c, p) {
			p = p[:len(p)-1]
			if p == "" {
				return ""
			}
		}
	}
	return p
}

func stringsHasPrefix(s, p string) bool {
	return len(s) >= len(p) && s[:len(p)] == p
}

// pos returns the cursor's logical row and rune offset within that row.
func (e *Editor) pos() (row, col int) {
	for i := 0; i < e.cur; i++ {
		if e.buf[i] == '\n' {
			row++
			col = 0
		} else {
			col++
		}
	}
	return
}

func (e *Editor) lineStart() int {
	i := e.cur
	for i > 0 && e.buf[i-1] != '\n' {
		i--
	}
	return i
}

func (e *Editor) lineEnd() int {
	i := e.cur
	for i < len(e.buf) && e.buf[i] != '\n' {
		i++
	}
	return i
}

func (e *Editor) backspace() {
	if a, ok := e.atomEndingAt(e.cur); ok {
		e.removeAtomAt(a)
		return
	}
	if e.cur > 0 {
		e.cur--
		e.deleteRange(e.cur, e.cur+1, true)
	}
}

func (e *Editor) wordBack() {
	for e.cur > 0 && unicode.IsSpace(e.buf[e.cur-1]) {
		e.cur--
	}
	for e.cur > 0 && !unicode.IsSpace(e.buf[e.cur-1]) {
		e.cur--
	}
	// Never land inside a placeholder: back up to its start edge.
	if a := e.atomContaining(e.cur); a != nil {
		e.cur = a.start
	}
}

func (e *Editor) wordFwd() {
	for e.cur < len(e.buf) && unicode.IsSpace(e.buf[e.cur]) {
		e.cur++
	}
	for e.cur < len(e.buf) && !unicode.IsSpace(e.buf[e.cur]) {
		e.cur++
	}
	// Never land inside a placeholder: go to its end edge.
	if a := e.atomContaining(e.cur); a != nil {
		e.cur = a.end
	}
}

// up moves to the previous visual line; from the first line it walks
// history instead (saving the live draft first, like shells).
func (e *Editor) up() {
	row, col := e.pos()
	if row == 0 {
		e.histUp()
		return
	}
	ls := e.lineStart()
	prevStart := 0
	// The newline ending the previous line sits at ls-1; scan past it.
	for i := ls - 2; i >= 0; i-- {
		if e.buf[i] == '\n' {
			prevStart = i + 1
			break
		}
	}
	if cur := prevStart + col; cur < ls {
		e.cur = e.snapOut(cur)
	} else {
		e.cur = e.snapOut(ls - 1)
	}
}

// down moves to the next visual line; from the last line it walks history
// forward, restoring the draft at the end.
func (e *Editor) down() {
	_, col := e.pos()
	le := e.lineEnd()
	if le >= len(e.buf) {
		e.histDown()
		return
	}
	nextStart := le + 1
	nextEnd := len(e.buf)
	for i := nextStart; i < len(e.buf); i++ {
		if e.buf[i] == '\n' {
			nextEnd = i
			break
		}
	}
	if cur := nextStart + col; cur < nextEnd {
		e.cur = e.snapOut(cur)
	} else {
		e.cur = e.snapOut(nextEnd)
	}
}

func (e *Editor) histUp() {
	if e.hIdx > 0 {
		if e.hIdx >= len(e.history) {
			e.draft = string(e.buf)
			e.draftAtoms = append([]atom(nil), e.atoms...)
		} else {
			// Leaving a recalled history line: transient placeholders pasted
			// onto it are not stored anywhere, so release them.
			e.notifyAtoms(e.atoms)
		}
		e.hIdx--
		e.loadHistory(e.history[e.hIdx])
	}
}

func (e *Editor) histDown() {
	if e.hIdx < len(e.history) {
		// Current line (history or live draft) atoms are replaced below; any
		// that are not the saved draft must be released.
		e.notifyAtoms(e.atoms)
		e.hIdx++
		if e.hIdx == len(e.history) {
			e.buf = []rune(e.draft)
			e.atoms = append([]atom(nil), e.draftAtoms...)
			e.draft = ""
			e.draftAtoms = nil
			e.cur = len(e.buf)
		} else {
			e.loadHistory(e.history[e.hIdx])
		}
	}
}

func (e *Editor) loadHistory(s string) {
	if e.historyFormat != nil {
		s = e.historyFormat(s)
	}
	e.buf = normalizeRunes(s)
	e.atoms = nil
	e.cur = len(e.buf)
}
