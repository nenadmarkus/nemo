package tui

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"unicode/utf8"
)

// Paste collapse thresholds: larger text is saved to a temp file and only a
// marker enters the editor. Small pastes stay inline.
const (
	pasteMaxLines = 16
	pasteMaxChars = 2048
)

// pasteStore owns the per-run temp dir for collapsed pastes.
type pasteStore struct {
	dir string
	n   int
}

func (p *pasteStore) close() {
	if p.dir != "" {
		os.RemoveAll(p.dir)
	}
}

// handle is the editor's paste callback. It returns small pastes unchanged
// and saves large ones under the session temp dir, returning a marker line
// pointing at the file for the read tool.
func (p *pasteStore) handle(text string) (string, error) {
	if !largePaste(text) {
		return text, nil
	}
	if p.dir == "" {
		dir, err := os.MkdirTemp("", "nemo-paste-")
		if err != nil {
			return "", err
		}
		p.dir = dir
	}
	p.n++
	path := filepath.Join(p.dir, fmt.Sprintf("paste-%d.txt", p.n))
	if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
		return "", err
	}
	return fmt.Sprintf("[pasted text saved to %s (%d lines, %d bytes); read it with the read tool]",
		path, strings.Count(text, "\n")+1, len(text)), nil
}

func largePaste(s string) bool {
	return strings.Count(s, "\n")+1 > pasteMaxLines || utf8.RuneCountInString(s) > pasteMaxChars
}
