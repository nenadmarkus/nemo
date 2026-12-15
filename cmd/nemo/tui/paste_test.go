package tui

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestLargePasteThresholds(t *testing.T) {
	if largePaste(strings.Repeat("x", pasteMaxChars)) {
		t.Fatal("paste at char limit must stay inline")
	}
	if !largePaste(strings.Repeat("x", pasteMaxChars+1)) {
		t.Fatal("paste over char limit must collapse")
	}
	if largePaste(strings.Repeat("x\n", pasteMaxLines-1) + "x") {
		t.Fatal("paste at line limit must stay inline")
	}
	if !largePaste(strings.Repeat("x\n", pasteMaxLines) + "x") {
		t.Fatal("paste over line limit must collapse")
	}
}

func TestPasteStoreSavesAndCleansUp(t *testing.T) {
	p := &pasteStore{}
	small := "hello"
	if got, err := p.handle(small); err != nil || got != small || p.dir != "" {
		t.Fatalf("small paste = %q, %v, dir=%q", got, err, p.dir)
	}

	big := strings.Repeat("line\n", pasteMaxLines+1)
	marker, err := p.handle(big)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(p.dir, "paste-1.txt")
	if !strings.Contains(marker, path) || !strings.Contains(marker, "lines") {
		t.Fatalf("marker = %q, want path %q", marker, path)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(data) != big {
		t.Fatal("saved paste differs from input")
	}
	if fi, err := os.Stat(path); err != nil {
		t.Fatal(err)
	} else if fi.Mode().Perm() != 0o600 {
		t.Fatalf("mode = %o, want 600", fi.Mode().Perm())
	}
	dir := p.dir
	p.close()
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Fatalf("temp dir still exists: %v", err)
	}
}
