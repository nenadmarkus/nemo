package tui

import "testing"

func TestLoadThemeEnv(t *testing.T) {
	t.Run("default colored", func(t *testing.T) {
		t.Setenv("NO_COLOR", "")
		t.Setenv("TERM", "xterm-256color")
		th := loadTheme()
		if th.accent == "" || th.dim == "" || th.muted == "" ||
			th.success == "" || th.errc == "" || th.warning == "" ||
			th.code == "" || th.bold == "" || th.italic == "" || th.reset == "" {
			t.Fatalf("expected styled theme, got %+v", th)
		}
	})

	t.Run("NO_COLOR=1 disables styling", func(t *testing.T) {
		t.Setenv("NO_COLOR", "1")
		t.Setenv("TERM", "xterm-256color")
		if th := loadTheme(); th != (theme{}) {
			t.Fatalf("NO_COLOR=1 theme = %+v, want zero", th)
		}
	})

	t.Run("NO_COLOR=0 disables styling", func(t *testing.T) {
		t.Setenv("NO_COLOR", "0")
		t.Setenv("TERM", "xterm-256color")
		if th := loadTheme(); th != (theme{}) {
			t.Fatalf("NO_COLOR=0 theme = %+v, want zero", th)
		}
	})

	t.Run("NO_COLOR empty keeps styling", func(t *testing.T) {
		t.Setenv("NO_COLOR", "")
		t.Setenv("TERM", "xterm")
		if th := loadTheme(); th == (theme{}) {
			t.Fatal("NO_COLOR='' should keep styling")
		}
	})

	t.Run("TERM=dumb disables styling", func(t *testing.T) {
		t.Setenv("NO_COLOR", "")
		t.Setenv("TERM", "dumb")
		if th := loadTheme(); th != (theme{}) {
			t.Fatalf("TERM=dumb theme = %+v, want zero", th)
		}
	})
}

func TestThemeWrapStyle(t *testing.T) {
	zero := theme{}
	if got := zero.s(zero.accent, "hello"); got != "hello" {
		t.Fatalf("zero theme.s = %q, want %q", got, "hello")
	}

	t.Setenv("NO_COLOR", "")
	t.Setenv("TERM", "xterm-256color")
	colored := loadTheme()
	want := colored.accent + "hello" + colored.reset
	if got := colored.s(colored.accent, "hello"); got != want {
		t.Fatalf("colored theme.s = %q, want %q", got, want)
	}
}
