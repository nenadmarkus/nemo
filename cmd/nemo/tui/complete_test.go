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

func TestFileCompleterHomeExpansion(t *testing.T) {
	home := t.TempDir()
	if err := os.MkdirAll(filepath.Join(home, "sub", "nested"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(home, "alpha.txt"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(home, "pref_file.go"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(home, "sub", "target.md"), nil, 0o644); err != nil {
		t.Fatal(err)
	}

	t.Setenv("HOME", home)
	c := fileCompleter{}

	tests := []struct {
		token string
		want  []string
	}{
		{"~", []string{"sub/", "alpha.txt", "pref_file.go"}},
		{"~pref", []string{"_file.go"}},
		{"~/", []string{"sub/", "alpha.txt", "pref_file.go"}},
		{"~/al", []string{"pha.txt"}},
		{"~/sub/", []string{"nested/", "target.md"}},
		{"~/sub/tar", []string{"get.md"}},
		{"~/sub/nes", []string{"ted/"}},
		{"~/missing/x", nil},
	}
	for _, tt := range tests {
		if got := c.Complete(tt.token, false); !reflect.DeepEqual(got, tt.want) {
			t.Errorf("Complete(%q, false) = %q, want %q", tt.token, got, tt.want)
		}
	}

	// Unset HOME -> os.UserHomeDir fails -> nil candidates.
	t.Setenv("HOME", "")
	if got := c.Complete("~/", false); got != nil {
		t.Errorf("Complete(\"~/\") with empty HOME = %q, want nil", got)
	}
	if got := c.Complete("~", false); got != nil {
		t.Errorf("Complete(\"~\") with empty HOME = %q, want nil", got)
	}
}

func TestFileCompleterCapSortingCommandsAndEdges(t *testing.T) {
	dir := t.TempDir()
	// Create 12 dirs and 15 files (27 > completeCap=20) plus "extra.txt" to test built-in shadowing.
	for i := 0; i < 12; i++ {
		name := filepath.Join(dir, "d"+string(rune('a'+i)))
		if err := os.Mkdir(name, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	for i := 0; i < 15; i++ {
		name := filepath.Join(dir, "f"+string(rune('a'+i))+".txt")
		if err := os.WriteFile(name, nil, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(dir, "extra.txt"), nil, 0o644); err != nil {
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

	// Cap at 20 and dirs appear before files in sorted order.
	got := c.Complete("", false)
	if len(got) != completeCap {
		t.Fatalf("len(Complete(\"\")) = %d, want %d", len(got), completeCap)
	}
	// First 2 are ./ and ../, next 12 are da/..dl/, remaining 6 are files (extra.txt, fa.txt..fe.txt).
	if got[0] != "./" || got[1] != "../" || got[2] != "da/" || got[13] != "dl/" || got[14] != "extra.txt" {
		t.Fatalf("unexpected ordering: %q", got)
	}

	// quit command completion as first word.
	if q := c.Complete("qu", true); !reflect.DeepEqual(q, []string{"it"}) {
		t.Errorf("Complete(\"qu\", true) = %q, want [\"it\"]", q)
	}
	if q := c.Complete("quit", true); q != nil {
		t.Errorf("Complete(\"quit\", true) = %q, want nil", q)
	}

	// Built-in "exit" shadows cwd file "extra.txt" when first=true, not when first=false.
	if b := c.Complete("ex", true); !reflect.DeepEqual(b, []string{"it"}) {
		t.Errorf("first-word \"ex\" = %q, want [\"it\"]", b)
	}
	if f := c.Complete("ex", false); !reflect.DeepEqual(f, []string{"tra.txt"}) {
		t.Errorf("non-first-word \"ex\" = %q, want [\"tra.txt\"]", f)
	}

	// Exact dir & exact file matches.
	if d := c.Complete("da", false); !reflect.DeepEqual(d, []string{"/"}) {
		t.Errorf("exact dir \"da\" = %q, want [\"/\"]", d)
	}
	if f := c.Complete("extra.txt", false); !reflect.DeepEqual(f, []string{""}) {
		t.Errorf("exact file \"extra.txt\" = %q, want [\"\"]", f)
	}

	// Non-existent directory.
	if m := c.Complete("no_such_dir/abc", false); m != nil {
		t.Errorf("non-existent dir = %q, want nil", m)
	}
}
