package tui

import (
	"os"
	"path/filepath"
	"reflect"
	"testing"

	"nemo/terminal"
)

// TestFileCompleterSuffixes pins that candidates are continuations beyond
// the typed prefix, not full names: "sr" + Tab on {src/, readme.md} must
// offer "c/", never "src/".
func TestFileCompleterSuffixes(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "readme.md"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(dir, "src"), 0o755); err != nil {
		t.Fatal(err)
	}
	wd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chdir(dir); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = os.Chdir(wd) }()

	c := fileCompleter{}
	tests := []struct {
		token string
		first bool
		want  []string
	}{
		{"sr", false, []string{"c/"}},                           // dir suffix
		{"readme.m", false, []string{"d"}},                      // file suffix
		{"", false, []string{"./", "../", "src/", "readme.md"}}, // empty token: cwd listing
		{"ex", true, []string{"it"}},                            // first-word command
		{"ex", false, nil},                                      // not first word: files only
		{"/c", true, []string{"ompact"}},                        // first-word /compact completion
		{"/comp", true, []string{"act"}},                        // partial /compact completion
		{"z", false, nil},                                       // no match
		{filepath.ToSlash(dir) + "/sr", false, []string{"c/"}},  // explicit path prefix
	}
	for _, tt := range tests {
		if got := c.Complete(tt.token, tt.first); !reflect.DeepEqual(got, tt.want) {
			t.Errorf("Complete(%q, %v) = %q, want %q", tt.token, tt.first, got, tt.want)
		}
	}

	// Non-first-word "/c" and "/comp" must fall through to root filesystem
	// completion (which varies by environment, e.g. /config.json or /cores),
	// never offering the /compact command suffix.
	for _, tc := range []struct {
		token string
		first bool
		bad   string
	}{
		{"/c", false, "ompact"},
		{"/comp", false, "act"},
		{"/compact", true, ""},
		{"/", true, "compact"},
	} {
		for _, cand := range c.Complete(tc.token, tc.first) {
			if cand == tc.bad {
				t.Errorf("Complete(%q, %v) unexpectedly offered %q", tc.token, tc.first, tc.bad)
			}
		}
	}
}

// TestFileCompleterInEditor pins the reported symptom end to end: a
// multi-byte rune earlier in the line used to double the token's tail
// ("riješiti fil" + Tab -> "riješiti filles_").
func TestFileCompleterInEditor(t *testing.T) {
	dir := t.TempDir()
	for _, d := range []string{"files_private", "files_public"} {
		if err := os.Mkdir(filepath.Join(dir, d), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	wd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chdir(dir); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = os.Chdir(wd) }()

	e := terminal.NewEditor(fileCompleter{})
	e.Insert("riješiti fil")
	e.Key(terminal.Key{Name: terminal.KeyTab}) // lcp of the two dirs: "files_p"
	if got := e.Text(); got != "riješiti files_p" {
		t.Fatalf("text = %q, want %q", got, "riješiti files_p")
	}
	if got := e.Pending(); len(got) != 2 || got[0] != "files_private/" || got[1] != "files_public/" {
		t.Fatalf("pending = %v, want [files_private/ files_public/]", got)
	}
	e.Key(terminal.Key{Name: terminal.KeyTab}) // cycle to the first
	if got := e.Text(); got != "riješiti files_private/" {
		t.Fatalf("after cycle = %q, want %q", got, "riješiti files_private/")
	}
}
