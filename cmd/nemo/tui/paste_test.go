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
	tests := []struct {
		n    int
		want string
	}{
		{0, "0 B"},
		{999, "999 B"},
		{1000, "1.0 KB"},
		{1500, "1.5 KB"},
		{999949, "999.9 KB"},
		{999950, "1.0 MB"},
		{2500000, "2.5 MB"},
	}
	for _, tt := range tests {
		if got := humanBytes(tt.n); got != tt.want {
			t.Errorf("humanBytes(%d) = %q, want %q", tt.n, got, tt.want)
		}
	}
}

func TestPasteTierCJKAndExactChipBounds(t *testing.T) {
	// CJK runes are 3 bytes each: pasteMaxChars runes is > 6KB but <= pasteMaxChars runes -> inline.
	cjkInline := strings.Repeat("世", pasteMaxChars)
	if tier := pasteTierOf(cjkInline); tier != tierInline {
		t.Fatalf("CJK at rune limit: tier = %v, want inline", tier)
	}
	cjkChip := strings.Repeat("世", pasteMaxChars+1)
	if tier := pasteTierOf(cjkChip); tier != tierChip {
		t.Fatalf("CJK over rune limit: tier = %v, want chip", tier)
	}

	// Exact upper bounds of tierChip stay tierChip.
	if tier := pasteTierOf(strings.Repeat("x", pasteChipBytes)); tier != tierChip {
		t.Fatalf("at chip byte limit: tier = %v, want chip", tier)
	}
	if tier := pasteTierOf(strings.Repeat("x\n", pasteChipLines-1) + "x"); tier != tierChip {
		t.Fatalf("at chip line limit: tier = %v, want chip", tier)
	}
}

func TestPasteStoreErrorsAndReuse(t *testing.T) {
	// Unknown ID errors.
	p := &pasteStore{}
	if _, err := p.expand(999); err == nil {
		t.Fatal("expand unknown ID should fail")
	}
	if _, err := p.prepare(999); err == nil {
		t.Fatal("prepare unknown ID should fail")
	}

	// close() on empty store is a no-op.
	p.close()

	// MkdirTemp failure via non-existent TMPDIR.
	t.Run("MkdirTemp failure", func(t *testing.T) {
		t.Setenv("TMPDIR", filepath.Join(t.TempDir(), "does-not-exist"))
		ps := &pasteStore{}
		big := strings.Repeat("x\n", pasteChipLines+1)
		res, err := ps.handle(big)
		if err != nil || res.Placeholder == nil {
			t.Fatal(err)
		}
		if _, err := ps.prepare(res.Placeholder.ID); err == nil {
			t.Fatal("expected MkdirTemp error with invalid TMPDIR")
		}
	})

	// WriteFile failure when p.dir points to a regular file instead of a directory.
	t.Run("WriteFile failure", func(t *testing.T) {
		f := filepath.Join(t.TempDir(), "not-a-dir")
		if err := os.WriteFile(f, []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
		ps := &pasteStore{dir: f}
		big := strings.Repeat("x\n", pasteChipLines+1)
		res, _ := ps.handle(big)
		if _, err := ps.prepare(res.Placeholder.ID); err == nil {
			t.Fatal("expected WriteFile error when dir is a file")
		}
	})

	// Multi-file reuse + double prepare + double close.
	t.Run("multi-file reuse and double prepare/close", func(t *testing.T) {
		ps := &pasteStore{}
		defer ps.close()
		big1 := strings.Repeat("1\n", pasteChipLines+1)
		big2 := strings.Repeat("2\n", pasteChipLines+1)
		r1, _ := ps.handle(big1)
		r2, _ := ps.handle(big2)
		m1a, err := ps.prepare(r1.Placeholder.ID)
		if err != nil {
			t.Fatal(err)
		}
		dir := ps.dir
		// Double prepare on same ID succeeds and returns same marker.
		m1b, err := ps.prepare(r1.Placeholder.ID)
		if err != nil || m1b != m1a {
			t.Fatalf("second prepare = %q, %v (want %q)", m1b, err, m1a)
		}
		// Second file paste reuses same dir.
		m2, err := ps.prepare(r2.Placeholder.ID)
		if err != nil {
			t.Fatal(err)
		}
		if ps.dir != dir || !strings.Contains(m2, filepath.Join(dir, "paste-2.txt")) {
			t.Fatalf("second file did not reuse dir %q: %q", dir, m2)
		}
		ps.close()
		ps.close() // idempotent
		if _, err := os.Stat(dir); !os.IsNotExist(err) {
			t.Fatalf("dir still exists after close: %v", err)
		}
	})
}

func TestAnnotateHistoryMultipleMarkers(t *testing.T) {
	p := &pasteStore{}
	defer p.close()
	big := strings.Repeat("line\n", pasteChipLines+1)
	r1, _ := p.handle(big)
	r2, _ := p.handle(big)
	m1 := serializePaste(t, p, r1.Placeholder.ID)
	m2 := serializePaste(t, p, r2.Placeholder.ID)

	// Delete only the first file.
	p1 := filepath.Join(p.dir, "paste-1.txt")
	if err := os.Remove(p1); err != nil {
		t.Fatal(err)
	}
	combined := "before " + m1 + " mid " + m2 + " after"
	ann := annotateHistory(combined)
	if !strings.Contains(ann, p1) || !strings.Contains(ann, "file no longer exists") {
		t.Fatalf("missing file marker not annotated: %q", ann)
	}
	if !strings.Contains(ann, m2) {
		t.Fatalf("existing file marker should stay intact: %q", ann)
	}
}
