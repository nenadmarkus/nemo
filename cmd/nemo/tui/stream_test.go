package tui

import (
	"bytes"
	"strings"
	"testing"
	"time"

	"nemo/terminal"
)

func TestPushFIFOOrder(t *testing.T) {
	u := &ui{
		agentCh: make(chan func(), 8),
		quit:    make(chan struct{}),
	}
	var got []int
	for i := 1; i <= 5; i++ {
		n := i
		u.push(func() { got = append(got, n) })
	}
	for range 5 {
		fn := <-u.agentCh
		fn()
	}
	if len(got) != 5 {
		t.Fatalf("got %v, want 5 items", got)
	}
	for i, v := range got {
		if v != i+1 {
			t.Fatalf("got[%d] = %d, want %d (full=%v)", i, v, i+1, got)
		}
	}
}

func TestPushUnblocksOnQuitWhenFull(t *testing.T) {
	u := &ui{
		agentCh: make(chan func(), 1),
		quit:    make(chan struct{}),
	}
	u.push(func() {}) // fill the buffer

	done := make(chan struct{})
	go func() {
		u.push(func() {}) // blocks until quit closes
		close(done)
	}()

	// Give the goroutine a moment to hit select, then close quit.
	time.Sleep(5 * time.Millisecond)
	close(u.quit)

	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("push stayed blocked after quit closed")
	}

	// Pushing after quit is closed also returns immediately even when full.
	done2 := make(chan struct{})
	go func() {
		u.push(func() {})
		close(done2)
	}()
	select {
	case <-done2:
	case <-time.After(time.Second):
		t.Fatal("push after quit closed blocked")
	}
}

func TestBridgeDelegatesAllFiveInOrder(t *testing.T) {
	var buf bytes.Buffer
	u := &ui{
		p:       terminal.NewPainter(&buf),
		th:      theme{},
		width:   80,
		agentCh: make(chan func(), 16),
		quit:    make(chan struct{}),
	}

	onR, onC, onS, onTS, onTE := u.bridge()
	onR("think-step")
	onS("sys-notice")
	onTS("c1", "read", `{"path":"a.go"}`)
	onTE("c1", "read", `{"path":"a.go"}`, true, "file-contents")
	onC("final-answer")

	if got := len(u.agentCh); got != 5 {
		t.Fatalf("queued closures = %d, want 5", got)
	}
	for range 5 {
		fn := <-u.agentCh
		fn()
	}
	u.closeCur()

	out := buf.String()
	wantOrder := []string{
		"think-step",
		"sys-notice",
		"[tool: c1 read]",
		"file-contents",
		"final-answer",
	}
	prev := -1
	for _, needle := range wantOrder {
		idx := strings.Index(out, needle)
		if idx < 0 {
			t.Fatalf("missing %q in output:\n%s", needle, out)
		}
		if idx <= prev {
			t.Errorf("%q appeared at %d, expected after %d in:\n%s", needle, idx, prev, out)
		}
		prev = idx
	}
}
