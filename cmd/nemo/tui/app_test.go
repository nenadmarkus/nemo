package tui

import (
	"bytes"
	"strings"
	"testing"

	"nemo/terminal"
)

// testUI returns a ui with a buffer-backed painter and no styling, enough to
// exercise the event handlers without a terminal.
func testUI() (*ui, *bytes.Buffer) {
	var buf bytes.Buffer
	return &ui{p: terminal.NewPainter(&buf), th: theme{}, width: 80}, &buf
}

func TestSystemNoticeWaitsForOpenBlock(t *testing.T) {
	// A notice that arrives while thinking/output is streaming must be
	// committed after that block, not above it.
	u, buf := testUI()
	u.onReasoning("step one ")
	u.onSystem("finish_reason: tool_calls")
	if strings.Contains(buf.String(), "finish_reason") {
		t.Fatalf("notice committed while the thinking block was open: %q", buf.String())
	}
	u.onReasoning("step two")
	u.closeCur()

	out := buf.String()
	reasoningAt := strings.Index(out, "step one")
	noticeAt := strings.Index(out, "finish_reason: tool_calls")
	if reasoningAt < 0 || noticeAt < 0 {
		t.Fatalf("missing transcript lines in %q", out)
	}
	if noticeAt < reasoningAt {
		t.Errorf("notice printed before the block it followed: %q", out)
	}
}

func TestSystemNoticeImmediateWithoutOpenBlock(t *testing.T) {
	u, buf := testUI()
	u.onSystem("unhandled delta keys: other")
	if !strings.Contains(buf.String(), "unhandled delta keys: other") {
		t.Fatalf("notice not committed without an open block: %q", buf.String())
	}
}

func TestSystemNoticeFlushedOnBlockSwitch(t *testing.T) {
	u, buf := testUI()
	u.onReasoning("thought")
	u.onSystem("finish_reason: tool_calls")
	u.onContent("answer")
	u.closeCur()

	out := buf.String()
	thoughtAt := strings.Index(out, "thought")
	noticeAt := strings.Index(out, "finish_reason: tool_calls")
	answerAt := strings.Index(out, "answer")
	if thoughtAt < 0 || noticeAt < 0 || answerAt < 0 {
		t.Fatalf("missing transcript lines in %q", out)
	}
	if !(thoughtAt < noticeAt && noticeAt < answerAt) {
		t.Errorf("order = thought@%d notice@%d answer@%d, want thought < notice < answer (%q)",
			thoughtAt, noticeAt, answerAt, out)
	}
}
