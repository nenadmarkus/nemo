package tui

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// serializePaste mirrors takeInput's submit path: prepare, then release.
func serializePaste(t *testing.T, p *pasteStore, id int) string {
	t.Helper()
	out, err := p.prepare(id)
	if err != nil {
		t.Fatal(err)
	}
	p.remove(id)
	return out
}

func TestPasteTierThresholds(t *testing.T) {
	if tier := pasteTierOf(strings.Repeat("x", pasteMaxChars)); tier != tierInline {
		t.Fatalf("at char limit tier = %v, want inline", tier)
	}
	if tier := pasteTierOf(strings.Repeat("x", pasteMaxChars+1)); tier != tierChip {
		t.Fatalf("over char limit tier = %v, want chip", tier)
	}
	if tier := pasteTierOf(strings.Repeat("x\n", pasteMaxLines-1) + "x"); tier != tierInline {
		t.Fatalf("at line limit tier = %v, want inline", tier)
	}
	if tier := pasteTierOf(strings.Repeat("x\n", pasteMaxLines) + "x"); tier != tierChip {
		t.Fatalf("over line limit tier = %v, want chip", tier)
	}
	// Over chip line limit -> file.
	bigLines := strings.Repeat("x\n", pasteChipLines)
	if tier := pasteTierOf(bigLines); tier != tierFile {
		t.Fatalf("over chip line limit tier = %v, want file", tier)
	}
	// Over chip byte limit -> file.
	bigBytes := strings.Repeat("x", pasteChipBytes+1)
	if tier := pasteTierOf(bigBytes); tier != tierFile {
		t.Fatalf("over chip byte limit tier = %v, want file", tier)
	}
}

func TestPasteStoreInlineStaysText(t *testing.T) {
	p := &pasteStore{}
	got, err := p.handle("hello")
	if err != nil || got.Text != "hello" || got.Placeholder != nil {
		t.Fatalf("inline handle = %+v, %v", got, err)
	}
	if len(p.entries) != 0 || p.dir != "" {
		t.Fatalf("inline paste retained state: entries=%v dir=%q", p.entries, p.dir)
	}
}

func TestPasteStoreChipExpandsInlineAndClears(t *testing.T) {
	p := &pasteStore{}
	text := strings.Repeat("line\n", pasteMaxLines+1) // exceeds inline, fits chip
	got, err := p.handle(text)
	if err != nil || got.Placeholder == nil {
		t.Fatalf("chip handle = %+v, %v", got, err)
	}
	ph := *got.Placeholder
	if !strings.HasPrefix(ph.Label, "[paste #1:") || strings.Contains(ph.Label, "→ file") {
		t.Fatalf("chip label = %q", ph.Label)
	}
	if p.dir != "" {
		t.Fatal("chip paste must not write to disk")
	}
	if len(p.entries) != 1 {
		t.Fatalf("entries = %d, want 1", len(p.entries))
	}
	out := serializePaste(t, p, ph.ID)
	if out != text {
		t.Fatalf("chip serialize = %q, want original text", out)
	}
	if len(p.entries) != 0 || p.dir != "" {
		t.Fatalf("chip submit left state: entries=%v dir=%q", p.entries, p.dir)
	}
}

func TestPasteStoreFileMaterializesOnSubmit(t *testing.T) {
	p := &pasteStore{}
	defer p.close()
	big := strings.Repeat("line\n", pasteChipLines+1)
	got, err := p.handle(big)
	if err != nil || got.Placeholder == nil {
		t.Fatalf("file handle = %+v, %v", got, err)
	}
	ph := *got.Placeholder
	if !strings.Contains(ph.Label, "→ file") {
		t.Fatalf("file label = %q, want → file suffix", ph.Label)
	}
	if p.dir != "" {
		t.Fatal("file paste must not write before submit")
	}
	marker := serializePaste(t, p, ph.ID)
	path := filepath.Join(p.dir, "paste-1.txt")
	if !strings.Contains(marker, path) || !strings.Contains(marker, "read it with the read tool") {
		t.Fatalf("marker = %q, want path %q", marker, path)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(data) != big {
		t.Fatal("materialized paste differs from input")
	}
	if fi, err := os.Stat(path); err != nil {
		t.Fatal(err)
	} else if fi.Mode().Perm() != 0o600 {
		t.Fatalf("mode = %o, want 600", fi.Mode().Perm())
	}
	if len(p.entries) != 0 {
		t.Fatalf("entries after submit = %d, want 0", len(p.entries))
	}
	dir := p.dir
	p.close()
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Fatalf("temp dir still exists: %v", err)
	}
}

func TestPasteStoreExpandRemove(t *testing.T) {
	p := &pasteStore{}
	text := strings.Repeat("line\n", pasteMaxLines+1)
	got, err := p.handle(text)
	if err != nil || got.Placeholder == nil {
		t.Fatal(err)
	}
	id := got.Placeholder.ID
	out, err := p.expand(id)
	if err != nil || out != text {
		t.Fatalf("expand = %q, %v", out, err)
	}
	if len(p.entries) != 0 {
		t.Fatal("expand did not clear entry")
	}
	if _, err := p.expand(id); err == nil {
		t.Fatal("expanding twice should fail")
	}

	got, _ = p.handle(text)
	p.remove(got.Placeholder.ID)
	if len(p.entries) != 0 {
		t.Fatal("remove did not clear entry")
	}
}

func TestAnnotateHistoryMissingFile(t *testing.T) {
	p := &pasteStore{}
	defer p.close()
	big := strings.Repeat("line\n", pasteChipLines+1)
	got, err := p.handle(big)
	if err != nil {
		t.Fatal(err)
	}
	marker := serializePaste(t, p, got.Placeholder.ID)
	if ann := annotateHistory(marker); ann != marker {
		t.Fatalf("existing file annotated: %q", ann)
	}
	path := filepath.Join(p.dir, "paste-1.txt")
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	ann := annotateHistory(marker)
	if !strings.Contains(ann, "file no longer exists") || !strings.Contains(ann, path) {
		t.Fatalf("missing file annotation = %q", ann)
	}
	if strings.Contains(ann, "read it with the read tool") {
		t.Fatalf("missing file annotation still asks to read: %q", ann)
	}
}

func TestHumanBytesRounding(t *testing.T) {
	if got := humanBytes(999950); got != "1.0 MB" {
		t.Fatalf("humanBytes(999950) = %q, want 1.0 MB", got)
	}
	if got := humanBytes(999949); got != "999.9 KB" {
		t.Fatalf("humanBytes(999949) = %q, want 999.9 KB", got)
	}
}
