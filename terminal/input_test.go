package terminal

import (
	"io"
	"strings"
	"testing"
	"time"
)

// TestDecodeKeys runs the decoder over byte sequences (optionally split
// across feeds, as across read boundaries) and checks the keys emitted.
func TestDecodeKeys(t *testing.T) {
	tests := []struct {
		name string
		in   []string
		want []Key
	}{
		{"rune", []string{"a"}, []Key{{Name: KeyRune, R: 'a'}}},
		{"enter", []string{"\r"}, []Key{{Name: KeyEnter}}},
		{"lf is newline (ctrl+j)", []string{"\n"}, []Key{{Name: KeyShiftEnter}}},
		{"backspace", []string{"\x7f"}, []Key{{Name: KeyBackspace}}},
		{"ctrl-c", []string{"\x03"}, []Key{{Name: KeyRune, R: 'c', Ctrl: true}}},
		{"arrow up", []string{"\x1b[A"}, []Key{{Name: KeyUp}}},
		{"arrow split across reads", []string{"\x1b", "[A"}, []Key{{Name: KeyUp}}},
		{"ss3 right", []string{"\x1bOC"}, []Key{{Name: KeyRight}}},
		{"ctrl right", []string{"\x1b[1;5C"}, []Key{{Name: KeyRight, Ctrl: true}}},
		{"alt right", []string{"\x1b[1;3C"}, []Key{{Name: KeyRight, Alt: true}}},
		{"alt left", []string{"\x1b[1;3D"}, []Key{{Name: KeyLeft, Alt: true}}},
		{"home", []string{"\x1b[H"}, []Key{{Name: KeyHome}}},
		{"delete", []string{"\x1b[3~"}, []Key{{Name: KeyDelete}}},
		{"paste markers", []string{"\x1b[200~x\x1b[201~"}, []Key{
			{Name: KeyPasteStart}, {Name: KeyRune, R: 'x'}, {Name: KeyPasteEnd}}},
		{"paste markers split", []string{"\x1b[20", "0~a\x1b[", "201~"}, []Key{
			{Name: KeyPasteStart}, {Name: KeyRune, R: 'a'}, {Name: KeyPasteEnd}}},
		{"alt enter", []string{"\x1b\r"}, []Key{{Name: KeyEnter, Alt: true}}},
		{"alt lf", []string{"\x1b\n"}, []Key{{Name: KeyEnter, Alt: true}}},
		{"esc esc", []string{"\x1b\x1b"}, []Key{{Name: KeyEsc}, {Name: KeyEsc}}},
		{"alt letter", []string{"\x1bf"}, []Key{{Name: KeyRune, R: 'f', Alt: true}}},
		{"alt utf8", []string{"\x1b中"}, []Key{{Name: KeyRune, R: '中', Alt: true}}},
		{"alt utf8 split", []string{"\x1b\xe4", "\xb8\xad"}, []Key{{Name: KeyRune, R: '中', Alt: true}}},
		{"alt ctrl-a", []string{"\x1b\x01"}, []Key{{Name: KeyRune, R: 'a', Ctrl: true, Alt: true}}},
		{"alt unhandled ctrl byte", []string{"\x1b\x1c"}, []Key{{Name: KeyEsc}}},
		{"csi intermediate bytes", []string{"\x1b[1 A"}, []Key{{Name: KeyUp}}},
		{"shift enter csi-u", []string{"\x1b[13;2u"}, []Key{{Name: KeyShiftEnter, Shift: true}}},
		{"utf8 split across reads", []string{"\xe4\xb8", "\xad"}, []Key{{Name: KeyRune, R: '中'}}},
		{"4-byte emoji split across 4 feeds", []string{"\xf0", "\x9f", "\x98", "\x80"}, []Key{{Name: KeyRune, R: '😀'}}},
		{"invalid utf8 dropped", []string{"\x80\xffa"}, []Key{{Name: KeyRune, R: 'a'}}},
		{"lone esc flushed by timeout", []string{"\x1b"}, []Key{{Name: KeyEsc}}},
		{"unknown csi dropped", []string{"\x1b[99z"}, nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var got []Key
			d := &keyDecoder{}
			for _, chunk := range tt.in {
				d.feed([]byte(chunk), func(k Key) { got = append(got, k) })
			}
			d.flush(func(k Key) { got = append(got, k) })
			if len(got) != len(tt.want) {
				t.Fatalf("got %d keys %v, want %d", len(got), got, len(tt.want))
			}
			for i := range got {
				if got[i] != tt.want[i] {
					t.Errorf("key %d = %+v, want %+v", i, got[i], tt.want[i])
				}
			}
		})
	}
}

func TestPlainKeyAllRanges(t *testing.T) {
	tests := []struct {
		b    byte
		want Key
		ok   bool
	}{
		{'\r', Key{Name: KeyEnter}, true},
		{'\n', Key{Name: KeyShiftEnter}, true},
		{'\t', Key{Name: KeyTab}, true},
		{0x7f, Key{Name: KeyBackspace}, true},
		{0x00, Key{Name: KeyRune, R: ' ', Ctrl: true}, true},
		{0x01, Key{Name: KeyRune, R: 'a', Ctrl: true}, true},
		{0x08, Key{Name: KeyRune, R: 'h', Ctrl: true}, true},
		{0x1a, Key{Name: KeyRune, R: 'z', Ctrl: true}, true},
		{' ', Key{Name: KeyRune, R: ' '}, true},
		{'~', Key{Name: KeyRune, R: '~'}, true},
		{0x1c, Key{}, false},
		{0x1d, Key{}, false},
		{0x1e, Key{}, false},
		{0x1f, Key{}, false},
	}
	for _, tt := range tests {
		got, ok := plainKey(tt.b)
		if ok != tt.ok || got != tt.want {
			t.Errorf("plainKey(0x%02x) = (%+v, %v), want (%+v, %v)", tt.b, got, ok, tt.want, tt.ok)
		}
	}
}

func TestCSIAndSS3Keys(t *testing.T) {
	csiTests := []struct {
		params string
		final  byte
		want   Key
	}{
		{"", 'A', Key{Name: KeyUp}},
		{"", 'B', Key{Name: KeyDown}},
		{"", 'C', Key{Name: KeyRight}},
		{"", 'D', Key{Name: KeyLeft}},
		{"", 'H', Key{Name: KeyHome}},
		{"", 'F', Key{Name: KeyEnd}},
		{"1", '~', Key{Name: KeyHome}},
		{"2", '~', Key{Name: KeyInsert}},
		{"3", '~', Key{Name: KeyDelete}},
		{"4", '~', Key{Name: KeyEnd}},
		{"5", '~', Key{Name: KeyPgUp}},
		{"6", '~', Key{Name: KeyPgDn}},
		{"7", '~', Key{Name: KeyHome}},
		{"8", '~', Key{Name: KeyEnd}},
		{"99", '~', Key{Name: KeyUnknown}},
		{"13", 'u', Key{Name: KeyEnter}},
		{"13;1", 'u', Key{Name: KeyEnter}},
		{"13;3", 'u', Key{Name: KeyEnter, Alt: true}},
		{"9", 'u', Key{Name: KeyTab}},
		{"9;2", 'u', Key{Name: KeyTab, Shift: true}},
		{"127", 'u', Key{Name: KeyBackspace}},
		{"65", 'u', Key{Name: KeyUnknown}},
		// All xterm modifiers ;1 .. ;8
		{"1;1", 'A', Key{Name: KeyUp}},
		{"1;2", 'A', Key{Name: KeyUp, Shift: true}},
		{"1;3", 'A', Key{Name: KeyUp, Alt: true}},
		{"1;4", 'A', Key{Name: KeyUp, Shift: true, Alt: true}},
		{"1;5", 'A', Key{Name: KeyUp, Ctrl: true}},
		{"1;6", 'A', Key{Name: KeyUp, Shift: true, Ctrl: true}},
		{"1;7", 'A', Key{Name: KeyUp, Alt: true, Ctrl: true}},
		{"1;8", 'A', Key{Name: KeyUp, Shift: true, Alt: true, Ctrl: true}},
	}
	for _, tt := range csiTests {
		if got := csiKey(tt.params, tt.final); got != tt.want {
			t.Errorf("csiKey(%q, %q) = %+v, want %+v", tt.params, tt.final, got, tt.want)
		}
	}

	ss3Tests := []struct {
		b    byte
		want Key
	}{
		{'A', Key{Name: KeyUp}},
		{'B', Key{Name: KeyDown}},
		{'C', Key{Name: KeyRight}},
		{'D', Key{Name: KeyLeft}},
		{'H', Key{Name: KeyHome}},
		{'F', Key{Name: KeyEnd}},
		{'P', Key{Name: KeyUnknown}},
	}
	for _, tt := range ss3Tests {
		if got := ss3Key(tt.b); got != tt.want {
			t.Errorf("ss3Key(%q) = %+v, want %+v", tt.b, got, tt.want)
		}
	}
}

func TestDecoderFeedTimeoutsAndFlush(t *testing.T) {
	d := &keyDecoder{}
	var got []Key
	emit := func(k Key) { got = append(got, k) }

	if wait := d.feed([]byte("a"), emit); wait != 0 {
		t.Fatalf("complete byte wait = %v, want 0", wait)
	}
	if wait := d.feed([]byte("\x1b["), emit); wait != seqTimeout {
		t.Fatalf("incomplete CSI wait = %v, want %v", wait, seqTimeout)
	}
	// Flush truncated CSI: emits KeyEsc then '['.
	got = nil
	d.flush(emit)
	if len(got) != 2 || got[0].Name != KeyEsc || got[1] != (Key{Name: KeyRune, R: '['}) {
		t.Fatalf("flushed truncated CSI = %+v", got)
	}

	// Truncated SS3: emits KeyEsc then 'O'.
	got = nil
	if wait := d.feed([]byte("\x1bO"), emit); wait != seqTimeout {
		t.Fatalf("incomplete SS3 wait = %v", wait)
	}
	d.flush(emit)
	if len(got) != 2 || got[0].Name != KeyEsc || got[1] != (Key{Name: KeyRune, R: 'O'}) {
		t.Fatalf("flushed truncated SS3 = %+v", got)
	}

	// Partial UTF-8 dropped on flush.
	got = nil
	if wait := d.feed([]byte("\xe4\xb8"), emit); wait != seqTimeout {
		t.Fatalf("incomplete UTF-8 wait = %v", wait)
	}
	d.flush(emit)
	if len(got) != 0 {
		t.Fatalf("flushed partial UTF-8 = %+v, want empty", got)
	}

	// Alt + partial UTF-8: emits KeyEsc, drops partial UTF-8.
	got = nil
	if wait := d.feed([]byte("\x1b\xe4\xb8"), emit); wait != seqTimeout {
		t.Fatalf("incomplete Alt+UTF-8 wait = %v", wait)
	}
	d.flush(emit)
	if len(got) != 1 || got[0].Name != KeyEsc {
		t.Fatalf("flushed Alt+partial UTF-8 = %+v, want [KeyEsc]", got)
	}
}

func TestReadKeysStreamingTimeoutEOFAndDone(t *testing.T) {
	readKey := func(t *testing.T, ch <-chan Key) Key {
		t.Helper()
		select {
		case k := <-ch:
			return k
		case <-time.After(time.Second):
			t.Fatal("timed out waiting for key")
			return Key{}
		}
	}

	t.Run("streaming, split escape cancels timer, lone ESC timeout, >256B paste, EOF flush", func(t *testing.T) {
		pr, pw := io.Pipe()
		out := make(chan Key, 512)
		done := make(chan struct{})
		defer close(done)
		ReadKeys(pr, out, done)

		// Streaming normal keys.
		_, _ = pw.Write([]byte("ab"))
		if k := readKey(t, out); k != (Key{Name: KeyRune, R: 'a'}) {
			t.Fatalf("got %+v", k)
		}
		if k := readKey(t, out); k != (Key{Name: KeyRune, R: 'b'}) {
			t.Fatalf("got %+v", k)
		}

		// Split escape: \x1b then [A within timeout cancels timer and yields KeyUp.
		_, _ = pw.Write([]byte("\x1b"))
		time.Sleep(5 * time.Millisecond)
		_, _ = pw.Write([]byte("[A"))
		if k := readKey(t, out); k != (Key{Name: KeyUp}) {
			t.Fatalf("split arrow = %+v, want KeyUp", k)
		}

		// Lone ESC flushes after ~50ms timeout.
		_, _ = pw.Write([]byte("\x1b"))
		if k := readKey(t, out); k != (Key{Name: KeyEsc}) {
			t.Fatalf("lone esc = %+v, want KeyEsc", k)
		}

		// >256B bracketed paste spanning multiple reads.
		payload := strings.Repeat("z", 300)
		_, _ = pw.Write([]byte("\x1b[200~" + payload + "\x1b[201~"))
		if k := readKey(t, out); k.Name != KeyPasteStart {
			t.Fatalf("paste start = %+v", k)
		}
		for i := 0; i < len(payload); i++ {
			if k := readKey(t, out); k != (Key{Name: KeyRune, R: 'z'}) {
				t.Fatalf("paste byte %d = %+v", i, k)
			}
		}
		if k := readKey(t, out); k.Name != KeyPasteEnd {
			t.Fatalf("paste end = %+v", k)
		}

		// Pending ESC flushed immediately on EOF.
		_, _ = pw.Write([]byte("\x1b"))
		_ = pw.Close()
		if k := readKey(t, out); k != (Key{Name: KeyEsc}) {
			t.Fatalf("EOF flush = %+v, want KeyEsc", k)
		}
	})

	t.Run("done closes cleanly with full output channel", func(t *testing.T) {
		pr, pw := io.Pipe()
		out := make(chan Key) // unbuffered, nobody reading
		done := make(chan struct{})
		ReadKeys(pr, out, done)

		writeDone := make(chan struct{})
		go func() {
			_, _ = pw.Write([]byte("xyz"))
			_ = pw.Close()
			close(writeDone)
		}()
		time.Sleep(10 * time.Millisecond)
		close(done)

		select {
		case <-writeDone:
		case <-time.After(time.Second):
			t.Fatal("pipe writer blocked after done closed")
		}
	})
}
