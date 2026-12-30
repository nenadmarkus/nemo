package terminal

import (
	"reflect"
	"testing"
)

func collectClusters(s string) []string {
	var out []string
	for s != "" {
		c, _, rest := Next(s)
		out = append(out, c)
		s = rest
	}
	return out
}

func TestRuneWidths(t *testing.T) {
	tests := []struct {
		name string
		r    rune
		want int
	}{
		{"C0 NUL", 0x00, 0},
		{"C0 US", 0x1f, 0},
		{"DEL", 0x7f, 0},
		{"C1 start", 0x80, 0},
		{"C1 end", 0x9f, 0},
		{"ASCII space", ' ', 1},
		{"ASCII letter", 'a', 1},
		{"fZero ZWSP", '\u200b', 0},
		{"gcbExtend acute", '\u0301', 0},
		{"gcbZWJ", '\u200d', 0},
		{"gcbSpacingMark Devanagari visarga", '\u0903', 0},
		{"Hangul L", '\u1100', 2},
		{"Hangul V", '\u1161', 0},
		{"Hangul T", '\u11a8', 0},
		{"CJK ideograph", '世', 2},
		{"Fullwidth A", 'Ａ', 2},
		{"Emoji presentation", '😀', 2},
		{"Text pictograph", '✳', 1},
	}
	for _, tt := range tests {
		if got := Rune(tt.r); got != tt.want {
			t.Errorf("Rune(%s %U) = %d, want %d", tt.name, tt.r, got, tt.want)
		}
	}
}

func TestClusterWidth(t *testing.T) {
	tests := []struct {
		name    string
		cluster string
		want    int
	}{
		{"VS16 forces 2", "✳\uFE0F", 2},
		{"VS15 forces 1", "😀\uFE0E", 1},
		{"RI flag pair", "🇺🇸", 2},
		{"single RI", "🇺", 2},
		{"text pictograph alone", "✳", 1},
		{"ZWJ emoji family", "👨\u200d👩\u200d👧", 2},
		{"ZWJ with VS16", "👩\u200d❤\uFE0F\u200d👩", 2},
		{"combining on ASCII", "e\u0301", 1},
		{"combining on CJK", "世\u0301", 2},
		{"Hangul L+V+T", "\u1100\u1161\u11a8", 2},
	}
	for _, tt := range tests {
		if got := clusterWidth(tt.cluster); got != tt.want {
			t.Errorf("clusterWidth(%s %q) = %d, want %d", tt.name, tt.cluster, got, tt.want)
		}
	}
}

func TestNextEmptyAndMixed(t *testing.T) {
	c, w, r := Next("")
	if c != "" || w != 0 || r != "" {
		t.Fatalf("Next(\"\") = (%q, %d, %q), want empty", c, w, r)
	}

	s := "ae\u0301世🇺🇸"
	type item struct {
		c string
		w int
	}
	var got []item
	for s != "" {
		cl, cw, rest := Next(s)
		got = append(got, item{cl, cw})
		s = rest
	}
	want := []item{
		{"a", 1},
		{"e\u0301", 1},
		{"世", 2},
		{"🇺🇸", 2},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("Next mixed = %+v, want %+v", got, want)
	}
}

func TestTruncateEdges(t *testing.T) {
	tests := []struct {
		name string
		s    string
		w    int
		tail string
		want string
	}{
		{"fits exactly", "abcd", 4, "…", "abcd"},
		{"fits with spare", "ab", 10, "…", "ab"},
		{"w smaller than tail", "abcdef", 1, "...", "..."},
		{"w zero", "abcdef", 0, "…", "…"},
		{"wide CJK boundary", "世界世界", 5, "…", "世界…"},
		{"wide CJK odd budget", "世界世界", 4, "…", "世…"},
		{"combining stays intact", "e\u0301e\u0301e\u0301e\u0301", 3, "…", "e\u0301e\u0301…"},
		{"ZWJ cluster boundary", "👨‍👩‍👧a", 2, "…", "…"},
		{"flag boundary", "🇺🇸🇯🇵", 3, "…", "🇺🇸…"},
		{"multi-cell tail", "abcdef", 5, " …", "abc …"},
		{"wide rune tail", "abcdef", 4, "世", "ab世"},
	}
	for _, tt := range tests {
		if got := Truncate(tt.s, tt.w, tt.tail); got != tt.want {
			t.Errorf("Truncate(%s: %q, %d, %q) = %q, want %q", tt.name, tt.s, tt.w, tt.tail, got, tt.want)
		}
	}
}

func TestGraphemeBreakUAX29(t *testing.T) {
	tests := []struct {
		name string
		s    string
		want []string
	}{
		{"GB3 CRLF", "\r\na", []string{"\r\n", "a"}},
		{"GB4/5 controls", "a\nb\rc\x00d", []string{"a", "\n", "b", "\r", "c", "\x00", "d"}},
		{"GB6-8 Hangul L+L+V+V+T+T", "\u1100\u1100\u1161\u1161\u11a8\u11a8", []string{"\u1100\u1100\u1161\u1161\u11a8\u11a8"}},
		{"GB6-8 Hangul L+LV+T", "\u1100\uac00\u11a8", []string{"\u1100\uac00\u11a8"}},
		{"GB6-8 Hangul LVT+T", "\uac01\u11a8", []string{"\uac01\u11a8"}},
		{"GB9 Extend and ZWJ", "a\u0301\u200d", []string{"a\u0301\u200d"}},
		{"GB9a SpacingMark", "a\u0903", []string{"a\u0903"}},
		{"GB9b Prepend", "\u0600a", []string{"\u0600a"}},
		{"GB9c Indic conjunct linked", "\u0915\u094d\u0937", []string{"\u0915\u094d\u0937"}},
		{"GB9c Indic conjunct with InCB extend", "\u0915\u094d\u0301\u0937", []string{"\u0915\u094d\u0301\u0937"}},
		{"GB9c Indic consonants without linker break", "\u0915\u0937", []string{"\u0915", "\u0937"}},
		{"GB11 ExtPict+Extend+ZWJ+ExtPict", "👩\U0001f3fd\u200d🔬", []string{"👩\U0001f3fd\u200d🔬"}},
		{"GB11 ZWJ + non-ExtPict breaks", "😀\u200da", []string{"😀\u200d", "a"}},
		{"GB12/13 2 RIs", "🇺🇸", []string{"🇺🇸"}},
		{"GB12/13 3 RIs", "🇺🇸🇺", []string{"🇺🇸", "🇺"}},
		{"GB12/13 4 RIs", "🇺🇸🇯🇵", []string{"🇺🇸", "🇯🇵"}},
		{"GB12/13 RI reset by non-RI", "🇺a🇺", []string{"🇺", "a", "🇺"}},
	}
	for _, tt := range tests {
		got := collectClusters(tt.s)
		if !reflect.DeepEqual(got, tt.want) {
			t.Errorf("%s: clusters(%q) = %q, want %q", tt.name, tt.s, got, tt.want)
		}
	}
}

func TestTablesSortedNonOverlappingAndLookupBoundaries(t *testing.T) {
	if len(props) == 0 {
		t.Fatal("props table is empty")
	}
	for i, p := range props {
		if p.lo > p.hi {
			t.Fatalf("props[%d] inverted range: %U..%U", i, p.lo, p.hi)
		}
		if i > 0 && props[i-1].hi >= p.lo {
			t.Fatalf("props[%d] overlaps or unsorted: prev=%U..%U cur=%U..%U",
				i, props[i-1].lo, props[i-1].hi, p.lo, p.hi)
		}
	}
	// Boundary lookups: 0x0000 (control), 0x10FFFF (max Unicode), and a gap (ASCII 'a').
	if p := lookup(0x0000); p.gcb != gcbControl {
		t.Errorf("lookup(0x0000) = %+v, want gcbControl", p)
	}
	if p := lookup('a'); p.gcb != gcbOther || p.flags != 0 {
		t.Errorf("lookup('a') = %+v, want gcbOther/0", p)
	}
	_ = lookup(0x10FFFF)
	// Confirm a gap between the first two disjoint entries returns default prop.
	for i := 1; i < len(props); i++ {
		if props[i-1].hi+1 < props[i].lo {
			gap := props[i-1].hi + 1
			if p := lookup(gap); p.gcb != gcbOther || p.flags != 0 {
				t.Errorf("lookup(gap %U) = %+v, want default", gap, p)
			}
			break
		}
	}
}
