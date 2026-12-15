package tui

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"unicode/utf8"

	"nemo/terminal"
)

// Paste tiers:
//
//	inline: small pastes enter the buffer as plain text and are forgotten.
//	chip:   medium pastes live in memory behind a placeholder; on submit the
//	        full text is expanded inline and the entry is dropped.
//	file:   large pastes live in memory behind a placeholder; on submit the
//	        text is written to a temp file and replaced with a path marker
//	        the model can read with the read tool.
const (
	pasteMaxLines  = 16       // inline line limit
	pasteMaxChars  = 2048     // inline rune limit
	pasteChipBytes = 64 << 10 // chip byte limit (above chip -> file)
	pasteChipLines = 512      // chip line limit
)

type pasteTier int

const (
	tierInline pasteTier = iota
	tierChip
	tierFile
)

type pasteEntry struct {
	text string
	tier pasteTier
}

// pasteStore owns collapsed pastes for one TUI run. Chip/file contents stay
// in memory until submit; only unexpanded file-tier pastes touch disk.
type pasteStore struct {
	dir     string
	nextID  int
	entries map[int]*pasteEntry
}

func (p *pasteStore) close() {
	if p.dir != "" {
		os.RemoveAll(p.dir)
	}
}

// handle is the editor's paste callback. It returns inline text for small
// pastes and a placeholder descriptor for chip/file pastes.
func (p *pasteStore) handle(text string) (terminal.PasteResult, error) {
	tier := pasteTierOf(text)
	if tier == tierInline {
		return terminal.PasteResult{Text: text}, nil
	}
	p.nextID++
	id := p.nextID
	label := fmt.Sprintf("[paste #%d: %d lines, %s", id, lineCount(text), humanBytes(len(text)))
	if tier == tierFile {
		label += " → file"
	}
	label += "]"
	if p.entries == nil {
		p.entries = make(map[int]*pasteEntry)
	}
	p.entries[id] = &pasteEntry{text: text, tier: tier}
	return terminal.PasteResult{Placeholder: &terminal.Placeholder{ID: id, Label: label}}, nil
}

func pasteTierOf(s string) pasteTier {
	lines := lineCount(s)
	if lines <= pasteMaxLines && utf8.RuneCountInString(s) <= pasteMaxChars {
		return tierInline
	}
	if len(s) <= pasteChipBytes && lines <= pasteChipLines {
		return tierChip
	}
	return tierFile
}

func lineCount(s string) int { return strings.Count(s, "\n") + 1 }

// humanBytes formats a byte count in decimal units with one decimal place.
func humanBytes(n int) string {
	switch {
	case n < 1000:
		return fmt.Sprintf("%d B", n)
	case n < 999950: // rounds to 1000.0 KB at 999950 and up -> MB
		return fmt.Sprintf("%.1f KB", float64(n)/1000)
	default:
		return fmt.Sprintf("%.1f MB", float64(n)/1000000)
	}
}

// expand returns a stored paste's text and drops its entry.
func (p *pasteStore) expand(id int) (string, error) {
	e, ok := p.entries[id]
	if !ok {
		return "", fmt.Errorf("unknown paste #%d", id)
	}
	delete(p.entries, id)
	return e.text, nil
}

// remove drops a stored paste without returning its text.
func (p *pasteStore) remove(id int) {
	delete(p.entries, id)
}

// prepare turns a placeholder into submitted text without dropping its
// entry. Chip pastes expand inline; file pastes materialize a temp file and
// return a read-tool marker. Callers release the entry once the whole
// submission has serialized successfully.
func (p *pasteStore) prepare(id int) (string, error) {
	e, ok := p.entries[id]
	if !ok {
		return "", fmt.Errorf("unknown paste #%d", id)
	}
	if e.tier != tierFile {
		return e.text, nil
	}
	if p.dir == "" {
		dir, err := os.MkdirTemp("", "nemo-paste-")
		if err != nil {
			return "", err
		}
		p.dir = dir
	}
	path := filepath.Join(p.dir, fmt.Sprintf("paste-%d.txt", id))
	if err := os.WriteFile(path, []byte(e.text), 0o600); err != nil {
		return "", err
	}
	return fmt.Sprintf("[pasted text saved to %s (%d lines, %d bytes); read it with the read tool]",
		path, lineCount(e.text), len(e.text)), nil
}

// pastedMarkerRE matches the file marker written into history.
var pastedMarkerRE = regexp.MustCompile(`\[pasted text saved to (.+?) \((\d+) lines, (\d+) bytes\); read it with the read tool\]`)

// annotateHistory marks recalled file markers whose temp file is gone so the
// model understands there is nothing left to read.
func annotateHistory(text string) string {
	return pastedMarkerRE.ReplaceAllStringFunc(text, func(m string) string {
		sm := pastedMarkerRE.FindStringSubmatch(m)
		if _, err := os.Stat(sm[1]); err == nil {
			return m
		}
		return fmt.Sprintf("[pasted text saved to %s (%s lines, %s bytes; file no longer exists)]",
			sm[1], sm[2], sm[3])
	})
}
