package terminal

import "testing"

func TestSpinnerFrame(t *testing.T) {
	tests := []struct {
		i    int
		want string
	}{
		{0, "⠋"},
		{9, "⠏"},
		{10, "⠋"},
		{-1, "⠏"},
		{-11, "⠏"},
	}
	for _, tt := range tests {
		if got := Frame(tt.i); got != tt.want {
			t.Errorf("Frame(%d) = %q, want %q", tt.i, got, tt.want)
		}
	}
}
