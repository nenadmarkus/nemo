package nemo

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"image/png"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// ---------------------------------------------------------------------------
// Small helpers.
// ---------------------------------------------------------------------------

// mustWrite writes content to path, failing the test on error.
func mustWrite(t *testing.T, path, content string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

// mustMkdir creates dir (and parents), failing the test on error.
func mustMkdir(t *testing.T, dir string) {
	t.Helper()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
}

// callTool invokes a Tool handler with args, so tests read like the JSON
// the model would have sent (numbers as float64, as after unmarshal).
func callTool(t *testing.T, tool Tool, args map[string]any) (string, error) {
	t.Helper()
	return tool.Handler(context.Background(), args)
}

// ---------------------------------------------------------------------------
// containsCwd (delete guard).
// ---------------------------------------------------------------------------

// TestContainsCwd pins the polarity of the delete guard: the working
// directory and its ancestors are dangerous (true), paths inside or
// outside the working tree are deletable (false).
func TestContainsCwd(t *testing.T) {
	cwd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	dotAbs, err := filepath.Abs(".")
	if err != nil {
		t.Fatal(err)
	}
	parent := filepath.Dir(cwd)

	tests := []struct {
		name string
		dir  string
		want bool
	}{
		{"cwd itself", cwd, true},
		{"cwd via dot", dotAbs, true},
		{"parent of cwd", parent, true},
		{"filesystem root", string(filepath.Separator), true},
		{"child of cwd", filepath.Join(cwd, "build"), false},
		{"nested child of cwd", filepath.Join(cwd, "a", "b"), false},
		{"sibling branch", filepath.Join(parent, "nemo-test-elsewhere"), false},
		{"other subtree", filepath.Join(os.TempDir(), "nemo-test"), false},
	}
	for _, tt := range tests {
		if got := containsCwd(tt.dir); got != tt.want {
			t.Errorf("%s: containsCwd(%q) = %v, want %v", tt.name, tt.dir, got, tt.want)
		}
	}
}

// ---------------------------------------------------------------------------
// extractText (fetch "readable" postprocessing).
// ---------------------------------------------------------------------------

func TestExtractText(t *testing.T) {
	html := "<html><head><style>body{color:red}</style>" +
		"<script>var x=1;</script></head>\n" +
		"<body>\n" +
		"<p>Hello   <b>world</b></p>\n" +
		"<p>Second   paragraph</p>\n" +
		"</body></html>"
	want := "Hello world\nSecond paragraph"
	if got := extractText(html); got != want {
		t.Errorf("extractText = %q, want %q", got, want)
	}
}

// ---------------------------------------------------------------------------
// TruncateUTF8.
// ---------------------------------------------------------------------------

func TestTruncateUTF8(t *testing.T) {
	tests := []struct {
		s, marker string
		limit     int
		want      string
	}{
		{"hello", "!", 10, "hello"}, // under limit: untouched
		{"hello", "!", 5, "hello"},  // exactly at limit: untouched
		{"hello", "…", 3, "hel…"},   // ASCII cut
		{"héllo", "!", 2, "h!"},     // cut inside é: back up to rune start
		{"日本語", "!", 6, "日本!"},      // cut lands exactly between runes
	}
	for _, tt := range tests {
		if got := TruncateUTF8(tt.s, tt.limit, tt.marker); got != tt.want {
			t.Errorf("TruncateUTF8(%q, %d, %q) = %q, want %q",
				tt.s, tt.limit, tt.marker, got, tt.want)
		}
	}
}

// ---------------------------------------------------------------------------
// walkTree.
// ---------------------------------------------------------------------------

func TestWalkTree(t *testing.T) {
	tmp := t.TempDir()
	mustWrite(t, filepath.Join(tmp, "a.go"), "package a")
	mustWrite(t, filepath.Join(tmp, "b.log"), "data")
	mustWrite(t, filepath.Join(tmp, "keep.txt"), "kept")
	mustMkdir(t, filepath.Join(tmp, ".git"))
	mustWrite(t, filepath.Join(tmp, ".git", "config"), "[core]")
	mustMkdir(t, filepath.Join(tmp, "sub"))
	mustWrite(t, filepath.Join(tmp, "sub", "c.go"), "package c")

	var names []string
	collect := func(p string) {
		rel, err := filepath.Rel(tmp, p)
		if err != nil {
			t.Fatal(err)
		}
		names = append(names, filepath.ToSlash(rel))
	}

	// A nil filter walks every file, including those inside .git
	// (directories themselves are never yielded, only descended).
	err := walkTree(tmp, nil, collect)
	if err != nil {
		t.Fatal(err)
	}
	sort.Strings(names)
	want := []string{".git/config", "a.go", "b.log", "keep.txt", "sub/c.go"}
	if !reflect.DeepEqual(names, want) {
		t.Errorf("walkTree (nil filter) collected %v, want %v", names, want)
	}

	// A custom filter sees root-relative paths: rejecting the .git
	// directory prunes its whole subtree, rejecting *.log skips plain
	// files. (The nemo command's gitFilter is exactly this shape; it
	// lives in cmd/nemo with its own tests.)
	names = nil
	if err := walkTree(tmp, func(rel string, isDir bool) bool {
		return !(isDir && filepath.Base(rel) == ".git") && !strings.HasSuffix(rel, ".log")
	}, collect); err != nil {
		t.Fatal(err)
	}
	sort.Strings(names)
	want = []string{"a.go", "keep.txt", "sub/c.go"}
	if !reflect.DeepEqual(names, want) {
		t.Errorf("walkTree (custom filter) collected %v, want %v", names, want)
	}

	// A file root yields just that file; the filter never sees it.
	names = nil
	if err := walkTree(filepath.Join(tmp, "a.go"), nil, func(p string) { names = append(names, p) }); err != nil {
		t.Fatal(err)
	}
	if len(names) != 1 || names[0] != filepath.Join(tmp, "a.go") {
		t.Errorf("walkTree of a file = %v, want [%s]", names, filepath.Join(tmp, "a.go"))
	}
}

// ---------------------------------------------------------------------------
// Diff engine: lcsOps and diffLines.
// ---------------------------------------------------------------------------

func renderOps(ops []diffOp) []string {
	out := make([]string, len(ops))
	for i, op := range ops {
		out[i] = fmt.Sprintf("%c%s", op.mark, op.line)
	}
	return out
}

func TestLcsOps(t *testing.T) {
	tests := []struct {
		name string
		a, b []string
		want []string
	}{
		{"substitution", []string{"x", "y", "z"}, []string{"x", "w", "z"},
			[]string{" x", "-y", "+w", " z"}},
		{"identical", []string{"a", "b"}, []string{"a", "b"}, []string{" a", " b"}},
		{"pure insertion", nil, []string{"p", "q"}, []string{"+p", "+q"}},
		{"pure deletion", []string{"p", "q"}, nil, []string{"-p", "-q"}},
	}
	for _, tt := range tests {
		if got := renderOps(lcsOps(tt.a, tt.b)); !reflect.DeepEqual(got, tt.want) {
			t.Errorf("%s: lcsOps = %v, want %v", tt.name, got, tt.want)
		}
	}
}

func TestDiffLines(t *testing.T) {
	// Small edit: exact rendering with 3-line context on each side.
	got := diffLines("p", []string{"a", "b", "c", "d", "e"}, []string{"a", "b", "X", "d", "e"}, false)
	want := "[diff: p] (5 -> 5 lines)\n  a\n  b\n- c\n+ X\n  d\n  e\n"
	if got != want {
		t.Errorf("diffLines = %q, want %q", got, want)
	}

	// New file: header plus all-added body.
	got = diffLines("p", nil, []string{"a", "b"}, true)
	want = "[diff: p] (new file, 2 lines)\n+ a\n+ b\n"
	if got != want {
		t.Errorf("diffLines (new file) = %q, want %q", got, want)
	}

	// Identical content.
	got = diffLines("p", []string{"a"}, []string{"a"}, false)
	want = "[diff: p] (1 -> 1 lines)\n  (unchanged)\n"
	if got != want {
		t.Errorf("diffLines (unchanged) = %q, want %q", got, want)
	}

	// Both caps: middle over 300 lines collapses to markers, and a body
	// over 80 rendered lines is truncated.
	big := func(s string, n int) []string {
		out := make([]string, n)
		for i := range out {
			out[i] = s
		}
		return out
	}
	got = diffLines("p", big("a", 400), big("b", 400), false)
	for _, want := range []string{"(400 -> 400 lines)", "[...400 lines removed...]", "[...400 lines added...]"} {
		if !strings.Contains(got, want) {
			t.Errorf("diffLines (collapsed middle) missing %q in:\n%s", want, got)
		}
	}
	got = diffLines("p", big("a", 100), big("b", 100), false)
	if !strings.Contains(got, "[...diff truncated...]") {
		t.Errorf("diffLines (long body) missing truncation marker in:\n%s", got)
	}
}

// ---------------------------------------------------------------------------
// usage accounting.
// ---------------------------------------------------------------------------

func TestUsage(t *testing.T) {
	u := parseUsage(map[string]any{
		"prompt_tokens":             float64(10),
		"completion_tokens":         float64(5),
		"prompt_tokens_details":     map[string]any{"cached_tokens": float64(3)},
		"completion_tokens_details": map[string]any{"reasoning_tokens": float64(2)},
		"cost":                      float64(0.5),
	})
	if got, want := u.String(), "10 in / 5 out (3 cached) (2 reasoning) $0.50000"; got != want {
		t.Errorf("usage.String() = %q, want %q", got, want)
	}

	if u := parseUsage(nil); u != (Usage{}) {
		t.Errorf("parseUsage(nil) = %+v, want zero value", u)
	}
	if got, want := parseUsage(nil).String(), "0 in / 0 out"; got != want {
		t.Errorf("zero usage.String() = %q, want %q", got, want)
	}

	// add accumulates every field.
	a := Usage{PromptTokens: 1, CompletionTokens: 2, CachedTokens: 3, ReasoningTokens: 4, Cost: 5}
	a.add(Usage{PromptTokens: 10, CompletionTokens: 20, CachedTokens: 30, ReasoningTokens: 40, Cost: 50})
	want := Usage{PromptTokens: 11, CompletionTokens: 22, CachedTokens: 33, ReasoningTokens: 44, Cost: 55}
	if a != want {
		t.Errorf("add = %+v, want %+v", a, want)
	}

	// Delta subtracts a snapshot, including cost.
	d := Usage{PromptTokens: 20, CompletionTokens: 10, CachedTokens: 6, ReasoningTokens: 4, Cost: 1.0}.
		Delta(Usage{PromptTokens: 15, CompletionTokens: 8, CachedTokens: 5, ReasoningTokens: 3, Cost: 0.75})
	if got, want := d.String(), "5 in / 2 out (1 cached) (1 reasoning) $0.25000"; got != want {
		t.Errorf("delta.String() = %q, want %q", got, want)
	}
}

func TestNumAs(t *testing.T) {
	m := map[string]any{"i": float64(7), "s": "not a number"}
	if got := numAs(m, "i"); got != 7 {
		t.Errorf("numAs(i) = %d, want 7", got)
	}
	if got := numAs(m, "s"); got != 0 { // non-numeric value reads as zero
		t.Errorf("numAs(s) = %d, want 0", got)
	}
	if got := numAs(m, "missing"); got != 0 {
		t.Errorf("numAs(missing) = %d, want 0", got)
	}
}

// ---------------------------------------------------------------------------
// extractUpstreamError.
// ---------------------------------------------------------------------------

func TestExtractUpstreamError(t *testing.T) {
	tests := []struct {
		name string
		body map[string]any
		want string
	}{
		{"string error", map[string]any{"error": "boom"}, "boom"},
		{"object error", map[string]any{"error": map[string]any{"message": "quota exceeded"}}, "quota exceeded"},
		{"object without message", map[string]any{"error": map[string]any{"code": float64(401)}}, ""},
		{"no error field", map[string]any{"ok": true}, ""},
	}
	for _, tt := range tests {
		if got := extractUpstreamError(tt.body); got != tt.want {
			t.Errorf("%s: extractUpstreamError = %q, want %q", tt.name, got, tt.want)
		}
	}
}

// ---------------------------------------------------------------------------
// buildToolSpecs.
// ---------------------------------------------------------------------------

func TestBuildToolSpecs(t *testing.T) {
	tools := []Tool{
		{Name: "b", Description: "second", Parameters: map[string]any{"type": "object"}},
		{Name: "a", Description: "first", Parameters: map[string]any{"type": "object"}},
	}
	specs := buildToolSpecs(tools)
	if len(specs) != len(tools) {
		t.Fatalf("got %d specs, want %d", len(specs), len(tools))
	}
	// Order preserved, shape correct, parameters passed through.
	for i, want := range []string{"b", "a"} {
		spec := specs[i]
		if spec["type"] != "function" {
			t.Errorf("specs[%d][type] = %v, want function", i, spec["type"])
		}
		fn, ok := spec["function"].(map[string]any)
		if !ok {
			t.Fatalf("specs[%d][function] is not an object", i)
		}
		if fn["name"] != want {
			t.Errorf("specs[%d] name = %v, want %v (order must be preserved)", i, fn["name"], want)
		}
		if fn["description"] != tools[i].Description {
			t.Errorf("specs[%d] description = %v, want %v", i, fn["description"], tools[i].Description)
		}
		if !reflect.DeepEqual(fn["parameters"], tools[i].Parameters) {
			t.Errorf("specs[%d] parameters = %v, want %v", i, fn["parameters"], tools[i].Parameters)
		}
	}
}

// ---------------------------------------------------------------------------
// handleToolCall dispatch.
// ---------------------------------------------------------------------------

func TestHandleToolCall(t *testing.T) {
	reg := map[string]Tool{
		"echo": {Name: "echo", Handler: func(ctx context.Context, args map[string]any) (string, error) {
			return args["x"].(string), nil
		}},
	}
	ctx := context.Background()

	// Well-formed call: id, result, no error.
	id, out, err := handleToolCall(ctx, reg, 0, map[string]any{
		"id":       "call_9",
		"function": map[string]any{"name": "echo", "arguments": `{"x":"hi"}`},
	})
	if err != nil || id != "call_9" || out != "hi" {
		t.Errorf("valid call = (%q, %q, %v), want (call_9, hi, nil)", id, out, err)
	}

	// Missing id is synthesized from the call index.
	id, out, err = handleToolCall(ctx, reg, 3, map[string]any{
		"function": map[string]any{"name": "echo", "arguments": `{"x":"hi"}`},
	})
	if err != nil || id != "call_3" || out != "hi" {
		t.Errorf("no-id call = (%q, %q, %v), want (call_3, hi, nil)", id, out, err)
	}

	// Unknown tool: reported to the model, not an error.
	_, out, err = handleToolCall(ctx, reg, 0, map[string]any{
		"function": map[string]any{"name": "missing", "arguments": "{}"},
	})
	if err != nil || out != "unknown tool" {
		t.Errorf("unknown tool = (%q, %v), want (unknown tool, nil)", out, err)
	}

	// Malformed arguments JSON: reported, not an error.
	_, out, err = handleToolCall(ctx, reg, 0, map[string]any{
		"function": map[string]any{"name": "echo", "arguments": "{"},
	})
	if err != nil || !strings.HasPrefix(out, "invalid tool arguments") {
		t.Errorf("bad args = (%q, %v), want (invalid tool arguments..., nil)", out, err)
	}

	// Non-object tool call entry.
	_, out, err = handleToolCall(ctx, reg, 0, "junk")
	if err != nil || out != `invalid tool call: "junk"` {
		t.Errorf("non-object call = (%q, %v), want (invalid tool call: \"junk\", nil)", out, err)
	}

	// Function field not an object.
	_, out, err = handleToolCall(ctx, reg, 0, map[string]any{
		"id":       "z",
		"function": "nope",
	})
	if err != nil || out != "invalid tool call: function missing or not an object" {
		t.Errorf("non-object function = (%q, %v), want (invalid tool call: function missing..., nil)", out, err)
	}
}

// ---------------------------------------------------------------------------
// processToolCalls (parallel tool-call batches).
// ---------------------------------------------------------------------------

// batchCall builds a tool_calls entry shaped like the ones the model
// sends (arguments as a JSON string, as after SSE assembly).
func batchCall(id, name, args string) map[string]any {
	return map[string]any{
		"id":       id,
		"function": map[string]any{"name": name, "arguments": args},
	}
}

func TestProcessToolCallsParallel(t *testing.T) {
	// Two read-only handlers that each block until both have started:
	// only concurrent execution gets past the second receive (a
	// sequential loop would hang on the first handler's <-release).
	started := make(chan string, 2)
	release := make(chan struct{})
	reg := map[string]Tool{
		"r": {Name: "r", Handler: func(ctx context.Context, args map[string]any) (string, error) {
			started <- args["x"].(string)
			<-release
			return "done " + args["x"].(string), nil
		}},
	}
	calls := []any{
		batchCall("a", "r", `{"x":"a"}`),
		batchCall("b", "r", `{"x":"b"}`),
	}

	type report struct {
		id, name, args, detail string
		ok                     bool
	}
	var got []report
	var starts []report
	var messages []map[string]any
	done := make(chan struct{})
	go func() {
		processToolCalls(context.Background(), reg, calls,
			func(callID, name, args string) {
				starts = append(starts, report{id: callID, name: name, args: args})
			},
			func(callID, name, args string, ok bool, detail string) {
				got = append(got, report{callID, name, args, detail, ok})
			},
			func(msg map[string]any) { messages = append(messages, msg) })
		close(done)
	}()

	// Both handlers must reach their start point without any release.
	for i := 0; i < 2; i++ {
		select {
		case <-started:
		case <-time.After(5 * time.Second):
			t.Fatal("tool calls did not run concurrently")
		}
	}
	close(release)
	<-done

	// Reported in call order (completion order is arbitrary here), with
	// each call's id, name, args, and output.
	want := []report{
		{"a", "r", `{"x":"a"}`, "done a", true},
		{"b", "r", `{"x":"b"}`, "done b", true},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("onToolEnd reports = %v, want %v", got, want)
	}
	// Start callbacks fired for every call, in issue order, before any
	// result came back (handlers were still parked on <-release).
	wantStarts := []report{
		{"a", "r", `{"x":"a"}`, "", false},
		{"b", "r", `{"x":"b"}`, "", false},
	}
	if !reflect.DeepEqual(starts, wantStarts) {
		t.Errorf("onToolStart reports = %v, want %v", starts, wantStarts)
	}
	// Tool messages appended in call order, ids paired in sequence.
	if len(messages) != 2 ||
		messages[0]["tool_call_id"] != "a" || messages[1]["tool_call_id"] != "b" ||
		messages[0]["content"] != "done a" || messages[1]["content"] != "done b" {
		t.Errorf("tool messages = %v, want a then b in call order", messages)
	}
}

func TestProcessToolCallsMutatingSerialized(t *testing.T) {
	// Two read-modify-write appends to one file in a single batch must
	// both land: mutating handlers execute in issue order, never
	// concurrently (a lost update would leave "a" or "b" missing).
	p := filepath.Join(t.TempDir(), "log.txt")
	mustWrite(t, p, "")
	reg := map[string]Tool{
		"append": {Name: "append", Mutating: true, Handler: func(ctx context.Context, args map[string]any) (string, error) {
			data, err := os.ReadFile(p)
			if err != nil {
				return "", err
			}
			// Sleep inside the read-modify-write window so concurrent
			// execution would reliably lose one update.
			time.Sleep(25 * time.Millisecond)
			if err := os.WriteFile(p, []byte(string(data)+args["ch"].(string)), 0o644); err != nil {
				return "", err
			}
			return "ok", nil
		}},
	}
	calls := []any{
		batchCall("w1", "append", `{"ch":"a"}`),
		batchCall("w2", "append", `{"ch":"b"}`),
	}

	var messages []map[string]any
	processToolCalls(context.Background(), reg, calls, nil, nil,
		func(msg map[string]any) { messages = append(messages, msg) })

	data, err := os.ReadFile(p)
	if err != nil || string(data) != "ab" {
		t.Errorf("file = %q (%v), want %q: both appends must land", data, err, "ab")
	}
	if len(messages) != 2 || messages[0]["tool_call_id"] != "w1" || messages[1]["tool_call_id"] != "w2" {
		t.Errorf("tool messages = %v, want w1 then w2 in issue order", messages)
	}
}

func TestProcessToolCallsDisplayReplay(t *testing.T) {
	// Diff previews emitted by parallel handlers are buffered per call
	// and replayed in call order: the slow first call's preview must be
	// shown before the fast second call's even though the second call
	// finishes first (a shared emitter would show them out of order).
	reg := map[string]Tool{
		"slow": {Name: "slow", Handler: func(ctx context.Context, args map[string]any) (string, error) {
			if d := displayFrom(ctx); d != nil {
				d("preview-1")
			}
			time.Sleep(30 * time.Millisecond)
			return "slow done", nil
		}},
		"fast": {Name: "fast", Handler: func(ctx context.Context, args map[string]any) (string, error) {
			if d := displayFrom(ctx); d != nil {
				d("preview-2")
			}
			return "fast done", nil
		}},
	}
	var shown []string
	ctx := WithDisplay(context.Background(), func(s string) { shown = append(shown, s) })
	calls := []any{
		batchCall("c1", "slow", "{}"),
		batchCall("c2", "fast", "{}"),
	}
	var order []string
	processToolCalls(ctx, reg, calls, nil,
		func(callID, name, args string, ok bool, detail string) { order = append(order, callID) },
		func(msg map[string]any) {})

	if want := []string{"preview-1", "preview-2"}; !reflect.DeepEqual(shown, want) {
		t.Errorf("display order = %v, want %v", shown, want)
	}
	if want := []string{"c1", "c2"}; !reflect.DeepEqual(order, want) {
		t.Errorf("onToolEnd order = %v, want %v", order, want)
	}
}

func TestProcessToolCallsImageAttachment(t *testing.T) {
	// A call whose handler attaches an image URL gets content parts
	// (text + image_url) in its tool message, with the URL verbatim — the
	// transport (data: URL or hosted link) already ran in the handler; a
	// text-only call keeps plain string content.
	reg := map[string]Tool{
		"selfie": {Name: "selfie", Handler: func(ctx context.Context, args map[string]any) (string, error) {
			if attach := attachFrom(ctx); attach != nil {
				attach("https://example.com/shot.png")
			}
			return "attached 1 image", nil
		}},
		"plain": {Name: "plain", Handler: func(ctx context.Context, args map[string]any) (string, error) {
			return "text only", nil
		}},
	}
	var msgs []map[string]any
	processToolCalls(context.Background(), reg, []any{
		batchCall("c1", "selfie", "{}"),
		batchCall("c2", "plain", "{}"),
	},
		nil,
		func(callID, name, args string, ok bool, detail string) {},
		func(msg map[string]any) { msgs = append(msgs, msg) })

	if len(msgs) != 2 {
		t.Fatalf("got %d tool messages, want 2", len(msgs))
	}

	// Image call: content is [text part, image_url part] with the URL verbatim.
	m := msgs[0]
	if m["role"] != "tool" || m["tool_call_id"] != "c1" {
		t.Errorf("message role/id = %v/%v, want tool/c1", m["role"], m["tool_call_id"])
	}
	parts, ok := m["content"].([]any)
	if !ok || len(parts) != 2 {
		t.Fatalf("content = %#v, want 2 parts", m["content"])
	}
	text, _ := parts[0].(map[string]any)
	if text["type"] != "text" || text["text"] != "attached 1 image" {
		t.Errorf("text part = %v, want attached 1 image", text)
	}
	ip, _ := parts[1].(map[string]any)
	if ip["type"] != "image_url" {
		t.Fatalf("second part type = %v, want image_url", ip["type"])
	}
	iu, _ := ip["image_url"].(map[string]any)
	if iu["url"] != "https://example.com/shot.png" {
		t.Errorf("image url = %v, want https://example.com/shot.png", iu["url"])
	}
	// The parts must survive the wire format.
	if _, err := json.Marshal(m); err != nil {
		t.Errorf("marshal tool message with parts: %v", err)
	}

	// No-image call: content stays a plain string (regression guard).
	if s, ok := msgs[1]["content"].(string); !ok || s != "text only" {
		t.Errorf("plain content = %#v, want %q", msgs[1]["content"], "text only")
	}
}

func TestReadSSEStreamToolCallType(t *testing.T) {
	// Assembled tool_calls entries must carry type "function" even when
	// the streamed fragments omit it. Permissive backends (OpenAI,
	// DeepSeek) stream tool-call deltas without a type and accept the
	// echo-back without one; strict ones (Zhipu GLM) reject the next
	// request with 400 code 1214 "Tool type cannot be empty" unless every
	// echoed entry has a type. A missing type defaults to "function"; an
	// explicit one is preserved.
	stream := strings.Join([]string{
		// Call 0: fragments with no type at all (OpenAI/DeepSeek style).
		`data: {"choices":[{"delta":{"tool_calls":[{"index":0,"id":"c0","function":{"name":"read","arguments":"{\"path\":"}}]}}]}`,
		`data: {"choices":[{"delta":{"tool_calls":[{"index":0,"function":{"arguments":"\"x\"}"}}]}}]}`,
		// Call 1: explicit type, split across fragments.
		`data: {"choices":[{"delta":{"tool_calls":[{"index":1,"id":"c1","type":"function","function":{"name":"grep","arguments":"{}"}}]}}]}`,
		`data: {"choices":[{"delta":{},"finish_reason":"tool_calls"}]}`,
		`data: [DONE]`,
		"\n",
	}, "\n")

	res, err := readSSEStream(strings.NewReader(stream), nil, nil, nil)
	if err != nil {
		t.Fatalf("readSSEStream: %v", err)
	}
	calls, ok := res.assistant["tool_calls"].([]any)
	if !ok || len(calls) != 2 {
		t.Fatalf("tool_calls = %#v, want 2 entries", res.assistant["tool_calls"])
	}
	for i, want := range []string{"function", "function"} {
		call, _ := calls[i].(map[string]any)
		if call["type"] != want {
			t.Errorf("call %d type = %#v, want %q", i, call["type"], want)
		}
		if _, err := json.Marshal(call); err != nil {
			t.Errorf("call %d marshal: %v", i, err)
		}
	}
	// Arguments still accumulate across fragments.
	fn, _ := calls[0].(map[string]any)["function"].(map[string]any)
	if fn["arguments"] != `{"path":"x"}` {
		t.Errorf("call 0 arguments = %#v, want concatenated JSON args", fn["arguments"])
	}
	if res.finishReason != "tool_calls" {
		t.Errorf("finish_reason = %q, want tool_calls", res.finishReason)
	}
}

func TestReadSSEStreamReasoningDetails(t *testing.T) {
	// OpenRouter streams reasoning_details (structured text, summaries, and
	// encrypted signature blocks) alongside the legacy reasoning string.
	// nemo must merge the incremental entries, display the text when no
	// legacy string arrives, keep the encrypted block intact for replay, and
	// stop calling the known key "unhandled".
	stream := strings.Join([]string{
		`data: {"choices":[{"delta":{"reasoning_details":[{"type":"reasoning.text","index":0,"format":"google-gemini-v1","text":"Let me "}]}}]}`,
		`data: {"choices":[{"delta":{"reasoning_details":[{"type":"reasoning.text","index":0,"text":"think."}]}}]}`,
		`data: {"choices":[{"delta":{"reasoning_details":[{"type":"reasoning.text","index":0,"signature":"sig-1"}]}}]}`,
		`data: {"choices":[{"delta":{"reasoning_details":[{"type":"reasoning.encrypted","index":1,"format":"google-gemini-v1","data":"c2ln"}]}}]}`,
		`data: {"choices":[{"delta":{"tool_calls":[{"index":0,"id":"c1","type":"function","function":{"name":"read","arguments":"{}"}}]}}]}`,
		`data: {"choices":[{"delta":{},"finish_reason":"tool_calls"}]}`,
		`data: [DONE]`,
		"",
	}, "\n")

	var reasoning strings.Builder
	var systems []string
	res, err := readSSEStream(strings.NewReader(stream),
		func(s string) { reasoning.WriteString(s) },
		nil,
		func(s string) { systems = append(systems, s) },
	)
	if err != nil {
		t.Fatalf("readSSEStream: %v", err)
	}
	if got := reasoning.String(); got != "Let me think." {
		t.Errorf("displayed reasoning = %q, want %q", got, "Let me think.")
	}
	for _, s := range systems {
		if strings.HasPrefix(s, "unhandled delta keys:") {
			t.Errorf("reasoning_details reported as unhandled: %q", s)
		}
	}

	details, ok := res.assistant["reasoning_details"].([]any)
	if !ok || len(details) != 2 {
		t.Fatalf("reasoning_details = %#v, want 2 entries", res.assistant["reasoning_details"])
	}
	text, _ := details[0].(map[string]any)
	if text["text"] != "Let me think." {
		t.Errorf("text entry = %#v, want concatenated text", text)
	}
	if text["signature"] != "sig-1" {
		t.Errorf("text entry signature = %#v, want sig-1", text["signature"])
	}
	if text["format"] != "google-gemini-v1" {
		t.Errorf("text entry format = %#v, want google-gemini-v1", text["format"])
	}
	enc, _ := details[1].(map[string]any)
	if enc["type"] != "reasoning.encrypted" || enc["data"] != "c2ln" {
		t.Errorf("encrypted entry = %#v, want type and data preserved", enc)
	}
	if _, err := json.Marshal(res.assistant); err != nil {
		t.Errorf("marshal assistant with reasoning_details: %v", err)
	}
	if calls, _ := res.assistant["tool_calls"].([]any); len(calls) != 1 {
		t.Errorf("tool_calls = %#v, want 1", res.assistant["tool_calls"])
	}
}

func TestReadSSEStreamReasoningDetailsNotKeptWithoutToolCalls(t *testing.T) {
	// Replay is for tool-call turns: a plain answer carries no reasoning
	// back upstream (the details would only add input tokens).
	stream := strings.Join([]string{
		`data: {"choices":[{"delta":{"reasoning_details":[{"type":"reasoning.summary","index":0,"summary":"checked"}]}}]}`,
		`data: {"choices":[{"delta":{"content":"answer"}}]}`,
		`data: {"choices":[{"delta":{},"finish_reason":"stop"}]}`,
		`data: [DONE]`,
		"",
	}, "\n")

	var reasoning strings.Builder
	res, err := readSSEStream(strings.NewReader(stream),
		func(s string) { reasoning.WriteString(s) }, nil, nil)
	if err != nil {
		t.Fatalf("readSSEStream: %v", err)
	}
	if got := reasoning.String(); got != "checked" {
		t.Errorf("displayed summary = %q, want checked", got)
	}
	if _, ok := res.assistant["reasoning_details"]; ok {
		t.Errorf("reasoning_details kept on a non-tool turn: %#v", res.assistant["reasoning_details"])
	}
	if res.assistant["content"] != "answer" {
		t.Errorf("content = %#v, want answer", res.assistant["content"])
	}
}

func TestReadSSEStreamPrefersLegacyReasoning(t *testing.T) {
	// Some providers send both forms in one chunk. The legacy string is
	// displayed once; the structured copy is still accumulated for replay.
	stream := strings.Join([]string{
		`data: {"choices":[{"delta":{"reasoning":"legacy","reasoning_details":[{"type":"reasoning.text","index":0,"text":"details"}]}}]}`,
		`data: {"choices":[{"delta":{"tool_calls":[{"index":0,"id":"c1","type":"function","function":{"name":"read","arguments":"{}"}}]}}]}`,
		`data: {"choices":[{"delta":{},"finish_reason":"tool_calls"}]}`,
		`data: [DONE]`,
		"",
	}, "\n")

	var reasoning strings.Builder
	res, err := readSSEStream(strings.NewReader(stream),
		func(s string) { reasoning.WriteString(s) }, nil, nil)
	if err != nil {
		t.Fatalf("readSSEStream: %v", err)
	}
	if got := reasoning.String(); got != "legacy" {
		t.Errorf("displayed reasoning = %q, want legacy (details must not duplicate it)", got)
	}
	details, _ := res.assistant["reasoning_details"].([]any)
	if len(details) != 1 {
		t.Fatalf("reasoning_details = %#v, want 1 entry", res.assistant["reasoning_details"])
	}
	entry, _ := details[0].(map[string]any)
	if entry["text"] != "details" {
		t.Errorf("accumulated text = %#v, want details", entry["text"])
	}
}

func TestReadSSEStreamReasoningDetailsMessageShape(t *testing.T) {
	// Some gateways stream a full message object instead of deltas; the
	// structured reasoning must be picked up there too.
	stream := strings.Join([]string{
		`data: {"choices":[{"message":{"role":"assistant","reasoning_details":[{"type":"reasoning.text","index":0,"text":"m"}],"tool_calls":[{"index":0,"id":"c1","type":"function","function":{"name":"read","arguments":"{}"}}]}}]}`,
		`data: {"choices":[{"delta":{},"finish_reason":"tool_calls"}]}`,
		`data: [DONE]`,
		"",
	}, "\n")

	var reasoning strings.Builder
	res, err := readSSEStream(strings.NewReader(stream),
		func(s string) { reasoning.WriteString(s) }, nil, nil)
	if err != nil {
		t.Fatalf("readSSEStream: %v", err)
	}
	if got := reasoning.String(); got != "m" {
		t.Errorf("displayed reasoning = %q, want m", got)
	}
	details, _ := res.assistant["reasoning_details"].([]any)
	if len(details) != 1 {
		t.Fatalf("reasoning_details = %#v, want 1 entry", res.assistant["reasoning_details"])
	}
}

func TestReadSSEStreamReasoningDetailsSameIndexDifferentType(t *testing.T) {
	// OpenRouter can emit a summary/text block and an encrypted block at
	// the same index (sometimes with the same id). They must stay separate
	// objects, not be folded into a type/data hybrid.
	stream := strings.Join([]string{
		`data: {"choices":[{"delta":{"reasoning_details":[{"type":"reasoning.summary","index":0,"id":"r1","summary":"short"}]}}]}`,
		`data: {"choices":[{"delta":{"reasoning_details":[{"type":"reasoning.encrypted","index":0,"id":"r1","data":"c2ln"}]}}]}`,
		// A continuation chunk that omits the id still belongs to the
		// encrypted block, not to a third slot.
		`data: {"choices":[{"delta":{"reasoning_details":[{"type":"reasoning.encrypted","index":0,"data":"-more"}]}}]}`,
		`data: {"choices":[{"delta":{"tool_calls":[{"index":0,"id":"c1","type":"function","function":{"name":"read","arguments":"{}"}}]}}]}`,
		`data: {"choices":[{"delta":{},"finish_reason":"tool_calls"}]}`,
		`data: [DONE]`,
		"",
	}, "\n")

	var reasoning strings.Builder
	res, err := readSSEStream(strings.NewReader(stream),
		func(s string) { reasoning.WriteString(s) }, nil, nil)
	if err != nil {
		t.Fatalf("readSSEStream: %v", err)
	}
	if got := reasoning.String(); got != "short" {
		t.Errorf("displayed reasoning = %q, want short", got)
	}
	details, _ := res.assistant["reasoning_details"].([]any)
	if len(details) != 2 {
		t.Fatalf("reasoning_details = %#v, want 2 entries", res.assistant["reasoning_details"])
	}
	summary, _ := details[0].(map[string]any)
	if summary["type"] != "reasoning.summary" || summary["summary"] != "short" {
		t.Errorf("summary entry = %#v, want its own type and summary", summary)
	}
	if _, has := summary["data"]; has {
		t.Errorf("summary entry absorbed encrypted data: %#v", summary)
	}
	enc, _ := details[1].(map[string]any)
	if enc["type"] != "reasoning.encrypted" || enc["data"] != "c2ln-more" {
		t.Errorf("encrypted entry = %#v, want its own type and concatenated data", enc)
	}
}

func TestReadSSEStreamReasoningDetailsParallelEncrypted(t *testing.T) {
	// Parallel tool calls can produce several encrypted blocks sharing an
	// index but carrying different ids. Their payloads must not concatenate.
	stream := strings.Join([]string{
		`data: {"choices":[{"delta":{"reasoning_details":[{"type":"reasoning.encrypted","index":0,"id":"a","data":"aaa"}]}}]}`,
		`data: {"choices":[{"delta":{"reasoning_details":[{"type":"reasoning.encrypted","index":0,"id":"b","data":"bbb"}]}}]}`,
		`data: {"choices":[{"delta":{"tool_calls":[{"index":0,"id":"c1","type":"function","function":{"name":"read","arguments":"{}"}}]}}]}`,
		`data: {"choices":[{"delta":{},"finish_reason":"tool_calls"}]}`,
		`data: [DONE]`,
		"",
	}, "\n")

	res, err := readSSEStream(strings.NewReader(stream), nil, nil, nil)
	if err != nil {
		t.Fatalf("readSSEStream: %v", err)
	}
	details, _ := res.assistant["reasoning_details"].([]any)
	if len(details) != 2 {
		t.Fatalf("reasoning_details = %#v, want 2 entries", res.assistant["reasoning_details"])
	}
	first, _ := details[0].(map[string]any)
	second, _ := details[1].(map[string]any)
	if first["data"] != "aaa" || second["data"] != "bbb" {
		t.Errorf("data = %#v / %#v, want aaa / bbb (not concatenated)", first["data"], second["data"])
	}
}

func TestReadSSEStreamReasoningDetailsKeylessEncrypted(t *testing.T) {
	// Keyless encrypted blocks are opaque and must each get their own slot;
	// the same-type fallback must not concatenate them.
	stream := strings.Join([]string{
		`data: {"choices":[{"delta":{"reasoning_details":[{"type":"reasoning.encrypted","data":"aaa"}]}}]}`,
		`data: {"choices":[{"delta":{"reasoning_details":[{"type":"reasoning.encrypted","data":"bbb"}]}}]}`,
		`data: {"choices":[{"delta":{"tool_calls":[{"index":0,"id":"c1","type":"function","function":{"name":"read","arguments":"{}"}}]}}]}`,
		`data: {"choices":[{"delta":{},"finish_reason":"tool_calls"}]}`,
		`data: [DONE]`,
		"",
	}, "\n")

	res, err := readSSEStream(strings.NewReader(stream), nil, nil, nil)
	if err != nil {
		t.Fatalf("readSSEStream: %v", err)
	}
	details, _ := res.assistant["reasoning_details"].([]any)
	if len(details) != 2 {
		t.Fatalf("reasoning_details = %#v, want 2 entries", res.assistant["reasoning_details"])
	}
	first, _ := details[0].(map[string]any)
	second, _ := details[1].(map[string]any)
	if first["data"] != "aaa" || second["data"] != "bbb" {
		t.Errorf("data = %#v / %#v, want aaa / bbb (not concatenated)", first["data"], second["data"])
	}
}

func TestReadSSEStreamReasoningDetailsNoDuplicateDisplay(t *testing.T) {
	// A provider that streamed the thinking through delta.reasoning and then
	// sends a trailing details-only chunk with the same text must display it
	// once. The structured copy is still kept for replay.
	stream := strings.Join([]string{
		`data: {"choices":[{"delta":{"reasoning":"one "}}]}`,
		`data: {"choices":[{"delta":{"reasoning":"two"}}]}`,
		`data: {"choices":[{"delta":{"reasoning_details":[{"type":"reasoning.text","index":0,"text":"one two"}]}}]}`,
		`data: {"choices":[{"delta":{"tool_calls":[{"index":0,"id":"c1","type":"function","function":{"name":"read","arguments":"{}"}}]}}]}`,
		`data: {"choices":[{"delta":{},"finish_reason":"tool_calls"}]}`,
		`data: [DONE]`,
		"",
	}, "\n")

	var reasoning strings.Builder
	res, err := readSSEStream(strings.NewReader(stream),
		func(s string) { reasoning.WriteString(s) }, nil, nil)
	if err != nil {
		t.Fatalf("readSSEStream: %v", err)
	}
	if got := reasoning.String(); got != "one two" {
		t.Errorf("displayed reasoning = %q, want one two (no duplicate)", got)
	}
	details, _ := res.assistant["reasoning_details"].([]any)
	if len(details) != 1 {
		t.Fatalf("reasoning_details = %#v, want 1 entry", res.assistant["reasoning_details"])
	}
}

func TestReadSSEStreamNullReasoningDetailsKeepsSiblingWarning(t *testing.T) {
	// A null reasoning_details value is a known key but carries no detail;
	// it must not mark the whole chunk handled and hide an unknown sibling.
	stream := strings.Join([]string{
		`data: {"choices":[{"delta":{"reasoning_details":null,"foo":"bar"}}]}`,
		`data: [DONE]`,
		"",
	}, "\n")

	var systems []string
	if _, err := readSSEStream(strings.NewReader(stream), nil, nil,
		func(s string) { systems = append(systems, s) }); err != nil {
		t.Fatalf("readSSEStream: %v", err)
	}
	if len(systems) != 1 || systems[0] != "unhandled delta keys: foo" {
		t.Errorf("systems = %#v, want only the unknown sibling notice", systems)
	}
}

func TestReadSSEStreamUnknownDeltaKeysStillWarn(t *testing.T) {
	// The new known key must not swallow the diagnostic for everything else.
	stream := strings.Join([]string{
		`data: {"choices":[{"delta":{"foo":"bar"}}]}`,
		`data: [DONE]`,
		"",
	}, "\n")

	var systems []string
	if _, err := readSSEStream(strings.NewReader(stream), nil, nil,
		func(s string) { systems = append(systems, s) }); err != nil {
		t.Fatalf("readSSEStream: %v", err)
	}
	found := false
	for _, s := range systems {
		if s == "unhandled delta keys: foo" {
			found = true
		}
	}
	if !found {
		t.Errorf("systems = %#v, want an unhandled-keys notice for foo", systems)
	}
}

func TestNormalizeToolCallTypes(t *testing.T) {
	// Sessions written before the stream fix (or by other frontends) can
	// hold assistant tool_calls entries without a type; buildRequestBody
	// patches them to "function" at request time — copy-on-write, never
	// mutating the session it was handed.
	typed := map[string]any{
		"role": "assistant",
		"tool_calls": []any{map[string]any{
			"id": "c1", "type": "custom_kind",
			"function": map[string]any{"name": "grep", "arguments": "{}"},
		}},
	}
	typeless := map[string]any{
		"role": "assistant",
		"tool_calls": []any{
			map[string]any{
				"id":       "c0",
				"function": map[string]any{"name": "read", "arguments": "{}"},
			},
			typed["tool_calls"].([]any)[0], // shared entry, already typed
		},
	}
	user := map[string]any{"role": "user", "content": "hi"}
	session := []map[string]any{typeless, typed, user}

	out := normalizeToolCallTypes(session)

	// The caller's session must be untouched.
	calls, _ := session[0]["tool_calls"].([]any)
	if _, has := calls[0].(map[string]any)["type"]; has {
		t.Error("normalizeToolCallTypes mutated the input session")
	}
	if !reflect.DeepEqual(session, []map[string]any{typeless, typed, user}) {
		t.Error("normalizeToolCallTypes replaced input messages")
	}

	// Patched output: typeless becomes function, explicit type survives.
	patched, _ := out[0]["tool_calls"].([]any)
	if patched[0].(map[string]any)["type"] != "function" {
		t.Errorf("patched type = %#v, want function", patched[0].(map[string]any)["type"])
	}
	if patched[1].(map[string]any)["type"] != "custom_kind" {
		t.Errorf("explicit type clobbered: %#v", patched[1].(map[string]any)["type"])
	}
	kept, _ := out[1]["tool_calls"].([]any)
	if kept[0].(map[string]any)["type"] != "custom_kind" {
		t.Errorf("already-typed message was rewritten: %#v", out[1])
	}
	// The shared typed entry is the same object in input and output (no
	// needless cloning), while the patched slice is new. Interface ==
	// panics on map dynamic types, so compare by runtime pointer.
	if reflect.ValueOf(patched[1]).Pointer() != reflect.ValueOf(typed["tool_calls"].([]any)[0]).Pointer() {
		t.Error("typed entry was cloned unnecessarily")
	}

	// All-typed histories come back unchanged (same slice).
	clean := []map[string]any{typed, user}
	if got := normalizeToolCallTypes(clean); !reflect.DeepEqual(got, clean) {
		t.Errorf("clean history rewritten: %#v", got)
	}
}

// ---------------------------------------------------------------------------
// Tool handlers (against temp directories).
// ---------------------------------------------------------------------------

func toolByName(t *testing.T, name string) Tool {
	t.Helper()
	for _, tt := range DefaultTools(nil, nil) {
		if tt.Name == name {
			return tt
		}
	}
	t.Fatalf("tool %q not found in DefaultTools", name)
	return Tool{}
}

func TestWriteTool(t *testing.T) {
	tool := toolByName(t, "write")
	p := filepath.Join(t.TempDir(), "nested", "deep", "f.txt") // parents must be created

	var displays []string
	ctx := WithDisplay(context.Background(), func(s string) { displays = append(displays, s) })

	out, err := tool.Handler(ctx, map[string]any{"path": p, "content": "hello\nworld"})
	if err != nil {
		t.Fatal(err)
	}
	if want := fmt.Sprintf("wrote 11 bytes to %s", p); out != want {
		t.Errorf("write = %q, want %q", out, want)
	}
	if data, err := os.ReadFile(p); err != nil || string(data) != "hello\nworld" {
		t.Errorf("file content = (%q, %v), want hello\\nworld", data, err)
	}
	if len(displays) != 1 || !strings.Contains(displays[0], "(new file, 2 lines)") {
		t.Errorf("first display = %v, want new-file header", displays)
	}

	// Overwrite: diff against previous content, file updated.
	out, err = tool.Handler(ctx, map[string]any{"path": p, "content": "hello\nworld!"})
	if err != nil {
		t.Fatal(err)
	}
	if want := fmt.Sprintf("wrote 12 bytes to %s", p); out != want {
		t.Errorf("overwrite = %q, want %q", out, want)
	}
	if len(displays) != 2 ||
		!strings.Contains(displays[1], "(2 -> 2 lines)") ||
		!strings.Contains(displays[1], "- world\n") ||
		!strings.Contains(displays[1], "+ world!\n") {
		t.Errorf("overwrite display = %v, want diff with - world / + world!", displays)
	}

	// Missing content is rejected.
	if _, err := callTool(t, tool, map[string]any{"path": p}); err == nil {
		t.Error("write without content should fail")
	}
}

func TestReadTool(t *testing.T) {
	tool := toolByName(t, "read")
	p := filepath.Join(t.TempDir(), "f.txt")
	mustWrite(t, p, "one\ntwo\nthree")

	out, err := callTool(t, tool, map[string]any{"path": p})
	if err != nil {
		t.Fatal(err)
	}
	if want := p + ": 3 lines, 13 bytes\n1| one\n2| two\n3| three\n"; out != want {
		t.Errorf("read = %q, want %q", out, want)
	}

	// offset/limit and the continuation footer.
	out, err = callTool(t, tool, map[string]any{"path": p, "offset": float64(2), "limit": float64(1)})
	if err != nil {
		t.Fatal(err)
	}
	want := p + ": 3 lines, 13 bytes (from line 2)\n2| two\n" +
		"...[showing lines 2-2 of 3; use offset=3 to continue]\n"
	if out != want {
		t.Errorf("read (offset) = %q, want %q", out, want)
	}

	// Empty file.
	empty := filepath.Join(filepath.Dir(p), "empty.txt")
	mustWrite(t, empty, "")
	out, err = callTool(t, tool, map[string]any{"path": empty})
	if err != nil {
		t.Fatal(err)
	}
	if want := empty + ": empty file"; out != want {
		t.Errorf("read (empty) = %q, want %q", out, want)
	}

	// Binary file.
	bin := filepath.Join(filepath.Dir(p), "bin.dat")
	mustWrite(t, bin, "a\x00b")
	if _, err := callTool(t, tool, map[string]any{"path": bin}); err == nil || err.Error() != bin+": binary file" {
		t.Errorf("read (binary) err = %v, want %q", err, bin+": binary file")
	}

	// Offset past EOF.
	_, err = callTool(t, tool, map[string]any{"path": p, "offset": float64(4)})
	if err == nil || err.Error() != "offset 4 beyond end of file (3 lines)" {
		t.Errorf("read (past eof) err = %v, want offset error", err)
	}
}

// ---------------------------------------------------------------------------
// Image attachments (read on image files, multimodal tool results).
// ---------------------------------------------------------------------------

// pngBytes renders a small real PNG so tests exercise true signatures.
func pngBytes(t *testing.T) []byte {
	t.Helper()
	var buf bytes.Buffer
	if err := png.Encode(&buf, image.NewRGBA(image.Rect(0, 0, 2, 2))); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func TestSniffImage(t *testing.T) {
	tests := []struct {
		name string
		data []byte
		want string
	}{
		{"png", pngBytes(t), "image/png"},
		{"jpeg magic, no extension", append([]byte{0xff, 0xd8, 0xff, 0xe0, 0x00, 0x10, 'J', 'F', 'I', 'F', 0x00}, make([]byte, 32)...), "image/jpeg"},
		{"webp", append([]byte("RIFF\x00\x00\x00\x00WEBPVP8 "), make([]byte, 16)...), "image/webp"},
		{"bmp", append([]byte("BM\x00\x00\x00\x00"), make([]byte, 16)...), "image/bmp"},
		{"text is not an image", []byte("hello world"), ""},
		{"svg is excluded", []byte("<?xml version=\"1.0\"?><svg xmlns=\"http://www.w3.org/2000/svg\"/>"), ""},
		{"empty", nil, ""},
	}
	for _, tt := range tests {
		if got := SniffImage(tt.data); got != tt.want {
			t.Errorf("%s: SniffImage = %q, want %q", tt.name, got, tt.want)
		}
	}
}

func TestDefaultImageURL(t *testing.T) {
	dir := t.TempDir()
	img := pngBytes(t)

	// A real PNG round-trips into a decodable data: URL.
	p := filepath.Join(dir, "shot.png")
	mustWrite(t, p, string(img))
	url, err := DefaultImageURL(context.Background(), p)
	if err != nil {
		t.Fatal(err)
	}
	const prefix = "data:image/png;base64,"
	if !strings.HasPrefix(url, prefix) {
		t.Fatalf("url = %q, want %q prefix", url, prefix)
	}
	if dec, err := base64.StdEncoding.DecodeString(strings.TrimPrefix(url, prefix)); err != nil || !bytes.Equal(dec, img) {
		t.Errorf("decoded payload does not match file bytes (err %v)", err)
	}

	// Unsupported content (text named .png) errors instead of encoding garbage.
	txt := filepath.Join(dir, "fake.png")
	mustWrite(t, txt, "one\ntwo")
	if _, err := DefaultImageURL(context.Background(), txt); err == nil || !strings.Contains(err.Error(), "not a supported image") {
		t.Errorf("text file err = %v, want unsupported-image error", err)
	}

	// The size cap applies.
	big := append(append([]byte{}, img...), bytes.Repeat([]byte{0}, int(maxImageBytes))...)
	huge := filepath.Join(dir, "huge.png")
	mustWrite(t, huge, string(big))
	if _, err := DefaultImageURL(context.Background(), huge); err == nil || !strings.Contains(err.Error(), "capped at") {
		t.Errorf("oversized err = %v, want cap error", err)
	}
}

func TestReadImageTool(t *testing.T) {
	img := pngBytes(t)
	p := filepath.Join(t.TempDir(), "shot.png")
	mustWrite(t, p, string(img))

	// A read tool with a wired transport: the URL it returns is attached
	// verbatim; the result text stays a one-line summary (no URL or
	// base64 in it).
	var got []string
	ctx := WithAttachments(context.Background(), func(u string) {
		got = append(got, u)
	})
	upload := func(ctx context.Context, path string) (string, error) {
		return "https://example.com/" + filepath.Base(path), nil
	}
	tool := NewReadTool(upload)
	out, err := tool.Handler(ctx, map[string]any{"path": p})
	if err != nil {
		t.Fatal(err)
	}
	want := fmt.Sprintf("%s: image/png image, %d bytes (image attached)", p, len(img))
	if out != want {
		t.Errorf("read (image) = %q, want %q", out, want)
	}
	if want := []string{"https://example.com/shot.png"}; !reflect.DeepEqual(got, want) {
		t.Errorf("attachments = %v, want %v", got, want)
	}

	// nil transport (attachments disabled): the summary degrades
	// gracefully instead of failing.
	out, err = NewReadTool(nil).Handler(ctx, map[string]any{"path": p})
	if err != nil {
		t.Fatal(err)
	}
	want = fmt.Sprintf("%s: image/png image, %d bytes (image attachments not supported here)", p, len(img))
	if out != want {
		t.Errorf("read (image, nil transport) = %q, want %q", out, want)
	}

	// A transport but no attachment collector (handler invoked outside a
	// run): the same graceful degradation.
	out, err = tool.Handler(context.Background(), map[string]any{"path": p})
	if err != nil {
		t.Fatal(err)
	}
	if out != want {
		t.Errorf("read (image, no collector) = %q, want %q", out, want)
	}

	// A failing transport surfaces its error to the model and attaches nothing.
	failTool := NewReadTool(func(ctx context.Context, path string) (string, error) {
		return "", fmt.Errorf("s3 put failed")
	})
	failCtx := WithAttachments(context.Background(), func(u string) {
		t.Error("collector called despite transport failure")
	})
	if _, err := failTool.Handler(failCtx, map[string]any{"path": p}); err == nil || !strings.Contains(err.Error(), "image transport failed") {
		t.Errorf("transport failure err = %v, want image transport failed", err)
	}

	// A text file with an image extension stays readable as text.
	fake := filepath.Join(filepath.Dir(p), "fake.png")
	mustWrite(t, fake, "one\ntwo")
	textCtx := WithAttachments(context.Background(), func(u string) {})
	out, err = NewReadTool(nil).Handler(textCtx, map[string]any{"path": fake})
	if err != nil {
		t.Fatal(err)
	}
	if want := fake + ": 2 lines, 7 bytes\n1| one\n2| two\n"; out != want {
		t.Errorf("read (fake.png) = %q, want %q", out, want)
	}
}

func TestReadImageTooLarge(t *testing.T) {
	tool := toolByName(t, "read")
	big := append(append([]byte{}, pngBytes(t)...), bytes.Repeat([]byte{0}, int(maxImageBytes))...)
	p := filepath.Join(t.TempDir(), "huge.png")
	mustWrite(t, p, string(big))
	_, err := tool.Handler(context.Background(), map[string]any{"path": p})
	if err == nil || !strings.Contains(err.Error(), "capped at") {
		t.Errorf("oversized image err = %v, want cap error", err)
	}
}

func TestEditTool(t *testing.T) {
	tool := toolByName(t, "edit")
	p := filepath.Join(t.TempDir(), "f.txt")
	mustWrite(t, p, "alpha\nbeta\nalpha\n")

	var displays []string
	ctx := WithDisplay(context.Background(), func(s string) { displays = append(displays, s) })

	out, err := tool.Handler(ctx, map[string]any{"path": p, "old_text": "beta", "new_text": "BETA"})
	if err != nil || out != "ok" {
		t.Fatalf("edit = (%q, %v), want (ok, nil)", out, err)
	}
	if data, _ := os.ReadFile(p); string(data) != "alpha\nBETA\nalpha\n" {
		t.Errorf("edited content = %q, want alpha\\nBETA\\nalpha\\n", data)
	}
	if len(displays) != 1 || !strings.Contains(displays[0], "- beta\n") || !strings.Contains(displays[0], "+ BETA\n") {
		t.Errorf("display = %v, want diff with - beta / + BETA", displays)
	}

	if _, err := callTool(t, tool, map[string]any{"path": p, "old_text": "gamma", "new_text": "x"}); err == nil ||
		err.Error() != fmt.Sprintf("old_text not found in %s", p) {
		t.Errorf("not-found err = %v, want old_text not found", err)
	}
	if _, err := callTool(t, tool, map[string]any{"path": p, "old_text": "alpha", "new_text": "x"}); err == nil ||
		err.Error() != fmt.Sprintf("old_text matches 2 locations in %s; make it unique", p) {
		t.Errorf("multi-match err = %v, want matches 2 locations", err)
	}
}

func TestDeleteTool(t *testing.T) {
	tool := toolByName(t, "delete")
	tmp := t.TempDir()

	// Plain file.
	f := filepath.Join(tmp, "f.txt")
	mustWrite(t, f, "data")
	out, err := callTool(t, tool, map[string]any{"path": f})
	if err != nil || out != "deleted "+f {
		t.Fatalf("delete file = (%q, %v), want (deleted %s, nil)", out, err, f)
	}
	if _, err := os.Stat(f); !os.IsNotExist(err) {
		t.Errorf("file still exists after delete: %v", err)
	}

	// Symlinks are removed as links, never followed.
	target := filepath.Join(tmp, "target.txt")
	mustWrite(t, target, "keep me")
	dirTarget := filepath.Join(tmp, "targetdir")
	mustMkdir(t, dirTarget)
	mustWrite(t, filepath.Join(dirTarget, "inner.txt"), "keep me too")
	fileLink := filepath.Join(tmp, "filelink")
	dirLink := filepath.Join(tmp, "dirlink")
	if err := os.Symlink(target, fileLink); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(dirTarget, dirLink); err != nil {
		t.Fatal(err)
	}
	for _, link := range []string{fileLink, dirLink} {
		if _, err := callTool(t, tool, map[string]any{"path": link}); err != nil {
			t.Fatalf("delete symlink %s: %v", link, err)
		}
	}
	if _, err := os.Stat(target); err != nil {
		t.Errorf("file symlink target removed: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dirTarget, "inner.txt")); err != nil {
		t.Errorf("dir symlink target removed: %v", err)
	}

	// Directory without recursive is refused.
	d := filepath.Join(tmp, "d")
	mustMkdir(t, d)
	mustWrite(t, filepath.Join(d, "x.txt"), "x")
	_, err = callTool(t, tool, map[string]any{"path": d})
	if err == nil || !strings.Contains(err.Error(), "recursive=true") {
		t.Errorf("dir without recursive err = %v, want recursive hint", err)
	}
	if _, err := os.Stat(d); err != nil {
		t.Fatal(err)
	}

	// Recursive delete removes contents.
	out, err = callTool(t, tool, map[string]any{"path": d, "recursive": true})
	if err != nil || out != "deleted directory "+d {
		t.Fatalf("recursive delete = (%q, %v), want (deleted directory %s, nil)", out, err, d)
	}
	if _, err := os.Stat(d); !os.IsNotExist(err) {
		t.Errorf("directory still exists after recursive delete: %v", err)
	}

	// The cwd guard refuses ".", the cwd itself, and ancestors — without
	// touching anything.
	cwd, _ := os.Getwd()
	for _, dangerous := range []string{".", cwd, filepath.Dir(cwd), string(filepath.Separator)} {
		_, err := callTool(t, tool, map[string]any{"path": dangerous, "recursive": true})
		if err == nil || !strings.Contains(err.Error(), "refusing to delete") {
			t.Errorf("delete %q err = %v, want refusal", dangerous, err)
		}
	}
	if _, err := os.Stat(cwd); err != nil {
		t.Fatal(err) // sanity: the working tree is still there
	}
}

func TestLsTool(t *testing.T) {
	tool := toolByName(t, "ls")
	tmp := t.TempDir()
	mustWrite(t, filepath.Join(tmp, "a.txt"), "a")
	mustWrite(t, filepath.Join(tmp, ".hidden"), "h")
	mustMkdir(t, filepath.Join(tmp, "sub"))

	out, err := callTool(t, tool, map[string]any{"path": tmp})
	if err != nil {
		t.Fatal(err)
	}
	// Dotfiles included, directories get a trailing slash, sorted.
	if want := ".hidden\na.txt\nsub/"; out != want {
		t.Errorf("ls = %q, want %q", out, want)
	}
}

func TestFindTool(t *testing.T) {
	tool := toolByName(t, "find")
	tmp := t.TempDir()
	mustWrite(t, filepath.Join(tmp, "x.go"), "package x")
	mustMkdir(t, filepath.Join(tmp, "sub"))
	mustWrite(t, filepath.Join(tmp, "sub", "y.go"), "package y")

	out, err := callTool(t, tool, map[string]any{"pattern": "*.go", "path": tmp})
	if err != nil {
		t.Fatal(err)
	}
	if want := "sub/y.go\nx.go"; out != want {
		t.Errorf("find *.go = %q, want %q", out, want)
	}

	// **/ prefix is trimmed and matches the same files.
	out, err = callTool(t, tool, map[string]any{"pattern": "**/*.go", "path": tmp})
	if err != nil {
		t.Fatal(err)
	}
	if want := "sub/y.go\nx.go"; out != want {
		t.Errorf("find **/*.go = %q, want %q", out, want)
	}

	// No .log files exist anywhere in the tree.
	out, err = callTool(t, tool, map[string]any{"pattern": "*.log", "path": tmp})
	if err != nil {
		t.Fatal(err)
	}
	if out != "no matches" {
		t.Errorf("find *.log = %q, want no matches", out)
	}
}

func TestGrepTool(t *testing.T) {
	tool := toolByName(t, "grep")
	tmp := t.TempDir()
	mustWrite(t, filepath.Join(tmp, "a.txt"), "hello world\nHELLO again\nbye\n")
	mustWrite(t, filepath.Join(tmp, "bin.dat"), "\x00hello") // binary: skipped

	a := filepath.Join(tmp, "a.txt")

	out, err := callTool(t, tool, map[string]any{"pattern": "hello", "path": tmp})
	if err != nil {
		t.Fatal(err)
	}
	if want := a + ":1: hello world"; out != want {
		t.Errorf("grep = %q, want %q", out, want)
	}

	out, err = callTool(t, tool, map[string]any{"pattern": "hello", "path": tmp, "ignore_case": true})
	if err != nil {
		t.Fatal(err)
	}
	want := a + ":1: hello world\n" + a + ":2: HELLO again"
	if out != want {
		t.Errorf("grep (ignore_case) = %q, want %q", out, want)
	}

	out, err = callTool(t, tool, map[string]any{"pattern": "zzz", "path": tmp})
	if err != nil {
		t.Fatal(err)
	}
	if out != "no matches" {
		t.Errorf("grep (no match) = %q, want no matches", out)
	}
}

// ---------------------------------------------------------------------------
// System-prompt resolution.
// ---------------------------------------------------------------------------

// TestResolveSystemPrompt pins the fallback for callers that make the
// standing instructions configurable: unset or blank means nemo's
// default, anything else passes through, and both come out grounded
// with workspace facts.
func TestResolveSystemPrompt(t *testing.T) {
	def := ResolveSystemPrompt("")
	if !strings.HasPrefix(def, DefaultSystemPrompt) {
		t.Errorf("empty base should use DefaultSystemPrompt, got %.80q...", def)
	}
	if blank := ResolveSystemPrompt(" \n\t"); blank != def {
		t.Errorf("blank base should match empty base, got %.80q...", blank)
	}

	custom := ResolveSystemPrompt("You are terse.")
	if !strings.HasPrefix(custom, "You are terse.") {
		t.Errorf("custom base should pass through, got %.80q...", custom)
	}
	if strings.Contains(custom, DefaultSystemPrompt) {
		t.Error("custom base should replace, not append, DefaultSystemPrompt")
	}

	for name, p := range map[string]string{"default": def, "custom": custom} {
		if !strings.Contains(p, "\n\nCurrent working directory: ") ||
			!strings.Contains(p, "\nPlatform: ") || !strings.Contains(p, "\nDate: ") {
			t.Errorf("%s prompt lacks workspace grounding: %.120q...", name, p)
		}
	}
}

// ---------------------------------------------------------------------------
// buildRequestBody (Agent request assembly).
// ---------------------------------------------------------------------------

// TestBuildRequestBody pins that optional request knobs ride along only
// when set, so a zero-config agent produces the same payload as before
// temperature/max_tokens/extra existed.
func TestBuildRequestBody(t *testing.T) {
	temp := 0.7
	zero := 0.0
	msgs := []map[string]any{{"role": "user", "content": "hi"}}
	specs := []map[string]any{{"type": "function"}}

	// Minimal agent: base fields present, optional fields omitted.
	body := buildRequestBody(&Agent{Model: "m"}, msgs, specs)
	for _, k := range []string{"model", "messages", "tools", "tool_choice"} {
		if _, ok := body[k]; !ok {
			t.Errorf("minimal agent: %s missing from request body", k)
		}
	}
	for _, k := range []string{"reasoning", "provider", "temperature", "max_tokens"} {
		if _, ok := body[k]; ok {
			t.Errorf("minimal agent: %s should be omitted", k)
		}
	}
	if body["model"] != "m" || body["tool_choice"] != "auto" {
		t.Errorf("minimal agent: got %#v", body)
	}

	// Everything set: values pass through verbatim.
	extra := map[string]any{
		"provider":  map[string]any{"order": []string{"DeepSeek"}},
		"reasoning": map[string]any{"effort": "xhigh"},
	}
	body = buildRequestBody(&Agent{
		Model:       "m",
		Extra:       extra,
		Temperature: &temp,
		MaxTokens:   4096,
	}, msgs, specs)
	if _, ok := body["provider"]; !ok {
		t.Error("extra: provider missing from request body")
	}
	if got, ok := body["reasoning"].(map[string]any); !ok || got["effort"] != "xhigh" {
		t.Errorf("extra: reasoning = %#v, want effort xhigh", body["reasoning"])
	}
	if got, ok := body["temperature"].(float64); !ok || got != temp {
		t.Errorf("temperature set: got %#v, want %v", body["temperature"], temp)
	}
	if got, ok := body["max_tokens"].(int); !ok || got != 4096 {
		t.Errorf("max_tokens set: got %#v, want 4096", body["max_tokens"])
	}

	// An empty extra map is the unset case, same as nil: nothing is added
	// (in particular no empty top-level "extra" key).
	body = buildRequestBody(&Agent{Model: "m", Extra: map[string]any{}}, msgs, specs)
	if _, ok := body["extra"]; ok {
		t.Error("empty extra: should be omitted")
	}
	if len(body) != 4 {
		t.Errorf("empty extra: got %d keys, want 4: %#v", len(body), body)
	}

	// A zero temperature is an explicit request (nil is the unset case);
	// zero max_tokens still means "unset", not a request for no tokens.
	body = buildRequestBody(&Agent{Model: "m", Temperature: &zero, MaxTokens: 0}, msgs, specs)
	if got, ok := body["temperature"].(float64); !ok || got != 0 {
		t.Errorf("temperature 0 should still be sent, got %#v", body["temperature"])
	}
	if _, ok := body["max_tokens"]; ok {
		t.Error("max_tokens = 0 should be omitted")
	}
}

// TestBuildRequestBodyExtraReservedKeys pins the defense in depth behind
// ValidateExtra: even an agent nobody validated cannot get a reserved key
// through — nemo's own value wins, and Extra itself is left untouched.
func TestBuildRequestBodyExtraReservedKeys(t *testing.T) {
	msgs := []map[string]any{{"role": "user", "content": "hi"}}
	specs := []map[string]any{{"type": "function"}}
	temp := 0.5
	extra := map[string]any{
		"model":          "hijacked",
		"messages":       []any{},
		"tools":          []any{},
		"tool_choice":    "none",
		"temperature":    9.9,
		"max_tokens":     1,
		"stream":         false,
		"stream_options": map[string]any{"include_usage": false},
		"reasoning":      map[string]any{"effort": "low"},
	}
	before := len(extra)
	body := buildRequestBody(&Agent{Model: "m", Extra: extra, Temperature: &temp, MaxTokens: 7}, msgs, specs)

	if body["model"] != "m" || body["tool_choice"] != "auto" {
		t.Errorf("owned keys clobbered: %#v", body)
	}
	if got, _ := body["messages"].([]map[string]any); len(got) != 1 || got[0]["content"] != "hi" {
		t.Errorf("messages clobbered: %#v", body["messages"])
	}
	if got, ok := body["temperature"].(float64); !ok || got != temp {
		t.Errorf("temperature = %#v, want %v", body["temperature"], temp)
	}
	if got, ok := body["max_tokens"].(int); !ok || got != 7 {
		t.Errorf("max_tokens = %#v, want 7", body["max_tokens"])
	}
	// stream/stream_options are set by llmCallStream, after this returns;
	// here they must simply be absent rather than taken from extra.
	if _, ok := body["stream"]; ok {
		t.Error("extra.stream must not be merged")
	}
	if _, ok := body["stream_options"]; ok {
		t.Error("extra.stream_options must not be merged")
	}
	// The non-reserved key still rides along.
	if got, ok := body["reasoning"].(map[string]any); !ok || got["effort"] != "low" {
		t.Errorf("reasoning = %#v, want effort low", body["reasoning"])
	}
	// Extra is read, never mutated (no deleting reserved keys in place).
	if len(extra) != before {
		t.Errorf("extra mutated: %d keys before, %d after", before, len(extra))
	}
	if _, ok := extra["model"]; !ok {
		t.Error("extra.model was deleted in place")
	}
}

// TestValidateExtra pins the startup check: any key is fine except the
// ones nemo sets itself, and the error names every offender at once.
func TestValidateExtra(t *testing.T) {
	cases := []struct {
		name  string
		extra map[string]any
		want  string // "" = valid
	}{
		{"nil", nil, ""},
		{"empty", map[string]any{}, ""},
		{"free keys", map[string]any{"reasoning": "x", "provider": map[string]any{}, "verbosity": 1.0}, ""},
		{"one reserved", map[string]any{"max_tokens": 99.0, "reasoning": "x"}, "max_tokens"},
		{"two reserved, sorted", map[string]any{"stream": false, "model": "x", "reasoning": "x"}, "model, stream"},
		{"every reserved", map[string]any{
			"model": 1, "messages": 1, "tools": 1, "tool_choice": 1,
			"temperature": 1, "max_tokens": 1, "stream": 1, "stream_options": 1,
		}, "max_tokens, messages, model, stream, stream_options, temperature, tool_choice, tools"},
	}
	if err := ValidateExtra(nil); err != nil {
		t.Errorf("nil agent: got error %v, want nil", err)
	}
	for _, tc := range cases {
		ag := &Agent{Extra: tc.extra}
		err := ValidateExtra(ag)
		if tc.want == "" {
			if err != nil {
				t.Errorf("%s: got error %v, want nil", tc.name, err)
			}
			continue
		}
		if err == nil {
			t.Errorf("%s: accepted, want error naming %q", tc.name, tc.want)
			continue
		}
		if !errors.Is(err, ErrReservedExtraKey) {
			t.Errorf("%s: error %v does not wrap ErrReservedExtraKey", tc.name, err)
		}
		if !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: error %q does not name %q", tc.name, err, tc.want)
		}
	}
}

func TestValidateHeaders(t *testing.T) {
	cases := []struct {
		name    string
		headers map[string]string
		want    string // "" = valid
	}{
		{"nil", nil, ""},
		{"empty", map[string]string{}, ""},
		{"custom", map[string]string{"HTTP-Referer": "https://x.test", "X-OpenRouter-Title": "app", "Referer": "https://y.test"}, ""},
		{"authorization", map[string]string{"Authorization": "Bearer other"}, "Authorization"},
		{"lowercase reserved sorted", map[string]string{"content-type": "text/plain", "authorization": "x"}, "authorization, content-type"},
	}
	if err := ValidateHeaders(nil); err != nil {
		t.Errorf("nil agent: got error %v, want nil", err)
	}
	for _, tc := range cases {
		err := ValidateHeaders(&Agent{Headers: tc.headers})
		if tc.want == "" {
			if err != nil {
				t.Errorf("%s: got error %v, want nil", tc.name, err)
			}
			continue
		}
		if err == nil {
			t.Errorf("%s: accepted, want error naming %q", tc.name, tc.want)
			continue
		}
		if !errors.Is(err, ErrReservedHeader) || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: error %q does not wrap ErrReservedHeader / name %q", tc.name, err, tc.want)
		}
	}
}

func TestApplyLLMHeaders(t *testing.T) {
	newReq := func(rawURL string) *http.Request {
		req, err := http.NewRequest(http.MethodPost, rawURL, nil)
		if err != nil {
			t.Fatal(err)
		}
		return req
	}

	// Non-OpenRouter, headers nil: RFC Referer always set; no OpenRouter headers.
	req := newReq("https://api.openai.com/v1/chat/completions")
	applyLLMHeaders(req, "sk-1", nil)
	if req.Header.Get("Authorization") != "Bearer sk-1" || req.Header.Get("Content-Type") != "application/json" {
		t.Errorf("auth/ct mismatch: %v", req.Header)
	}
	if req.Header.Get("Referer") != defaultReferer {
		t.Errorf("Referer = %q, want %q", req.Header.Get("Referer"), defaultReferer)
	}
	if req.Header.Get("HTTP-Referer") != "" || req.Header.Get("X-OpenRouter-Title") != "" || req.Header.Get("X-OpenRouter-App-Visibility") != "" {
		t.Errorf("non-OpenRouter got unexpected OpenRouter headers: %v", req.Header)
	}

	// Spoofed OpenRouter hostnames must NOT receive OpenRouter defaults.
	for _, u := range []string{
		"https://notopenrouter.ai/api/v1/chat/completions",
		"https://openrouter.ai.evil.test/api/v1/chat/completions",
	} {
		r := newReq(u)
		applyLLMHeaders(r, "k", nil)
		if r.Header.Get("X-OpenRouter-Title") != "" || r.Header.Get("HTTP-Referer") != "" {
			t.Errorf("%s unexpectedly got OpenRouter headers: %v", u, r.Header)
		}
	}

	// OpenRouter (apex + subdomain), headers nil: public attribution defaults added.
	for _, u := range []string{
		"https://openrouter.ai/api/v1/chat/completions",
		"https://OPENROUTER.AI:443/api/v1/chat/completions",
		"https://api.openrouter.ai/v1/chat/completions",
	} {
		r := newReq(u)
		applyLLMHeaders(r, "sk-or", nil)
		if r.Header.Get("Referer") != defaultReferer {
			t.Errorf("%s Referer = %q, want %q", u, r.Header.Get("Referer"), defaultReferer)
		}
		if r.Header.Get("HTTP-Referer") != defaultReferer {
			t.Errorf("%s HTTP-Referer = %q, want %q", u, r.Header.Get("HTTP-Referer"), defaultReferer)
		}
		if r.Header.Get("X-OpenRouter-Title") != defaultOpenRouterName {
			t.Errorf("%s X-OpenRouter-Title = %q, want %q", u, r.Header.Get("X-OpenRouter-Title"), defaultOpenRouterName)
		}
		if r.Header.Get("X-OpenRouter-App-Visibility") != "" {
			t.Errorf("%s visibility must not be hidden, got %q", u, r.Header.Get("X-OpenRouter-App-Visibility"))
		}
	}

	// OpenRouter with explicit empty headers map: defaults suppressed, RFC Referer kept.
	reqEmpty := newReq("https://openrouter.ai/api/v1/chat/completions")
	applyLLMHeaders(reqEmpty, "sk-or", map[string]string{})
	if reqEmpty.Header.Get("Referer") != defaultReferer {
		t.Errorf("empty headers Referer = %q, want %q", reqEmpty.Header.Get("Referer"), defaultReferer)
	}
	if reqEmpty.Header.Get("HTTP-Referer") != "" || reqEmpty.Header.Get("X-OpenRouter-Title") != "" {
		t.Errorf("explicit empty headers must suppress OpenRouter defaults: %v", reqEmpty.Header)
	}

	// Custom headers: passed through, Referer overridable, reserved headers ignored.
	reqCustom := newReq("https://openrouter.ai/api/v1/chat/completions")
	applyLLMHeaders(reqCustom, "sk-real", map[string]string{
		"Authorization":      "Bearer hijacked",
		"content-type":       "text/plain",
		"Referer":            "https://custom.example",
		"X-OpenRouter-Title": "custom-app",
		"X-Trace-Id":         "abc",
	})
	if reqCustom.Header.Get("Authorization") != "Bearer sk-real" {
		t.Errorf("Authorization clobbered: %q", reqCustom.Header.Get("Authorization"))
	}
	if reqCustom.Header.Get("Content-Type") != "application/json" {
		t.Errorf("Content-Type clobbered: %q", reqCustom.Header.Get("Content-Type"))
	}
	if reqCustom.Header.Get("Referer") != "https://custom.example" {
		t.Errorf("Referer = %q, want custom override", reqCustom.Header.Get("Referer"))
	}
	if reqCustom.Header.Get("X-OpenRouter-Title") != "custom-app" || reqCustom.Header.Get("X-Trace-Id") != "abc" {
		t.Errorf("custom headers missing: %v", reqCustom.Header)
	}
	if reqCustom.Header.Get("HTTP-Referer") != "" {
		t.Errorf("HTTP-Referer default must not be added when headers is non-nil: %v", reqCustom.Header)
	}
}

func TestAgentHeadersSentOnRunAndCompact(t *testing.T) {
	var (
		mu   sync.Mutex
		seen []http.Header
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		seen = append(seen, r.Header.Clone())
		mu.Unlock()
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, `data: {"choices":[{"delta":{"content":"ok"},"finish_reason":"stop"}]}`+"\n\ndata: [DONE]\n\n")
	}))
	defer srv.Close()

	ag := &Agent{
		Endpoint: srv.URL,
		APIKey:   "sk-test",
		Model:    "m",
		Headers:  map[string]string{"X-Custom": "val1"},
	}
	s := NewSession()
	if err := ag.Run(context.Background(), s, "hi", nil, nil, nil, nil, nil); err != nil {
		t.Fatalf("Run: %v", err)
	}
	// Seed a second turn so Compact performs a summarization call.
	s.Messages = append(s.Messages,
		map[string]any{"role": "user", "content": strings.Repeat("a", 5000)},
		map[string]any{"role": "assistant", "content": strings.Repeat("b", 5000)},
		map[string]any{"role": "user", "content": "latest"},
		map[string]any{"role": "assistant", "content": "reply"},
	)
	ag.Compaction = CompactionConfig{KeepRecentTokens: 10}
	if _, err := ag.Compact(context.Background(), s, "", nil); err != nil {
		t.Fatalf("Compact: %v", err)
	}
	mu.Lock()
	got := append([]http.Header(nil), seen...)
	mu.Unlock()
	if len(got) != 2 {
		t.Fatalf("requests = %d, want 2 (Run + Compact)", len(got))
	}
	for i, h := range got {
		if h.Get("Referer") != defaultReferer || h.Get("X-Custom") != "val1" || h.Get("Authorization") != "Bearer sk-test" {
			t.Errorf("request %d headers = %v", i, h)
		}
	}
}

// ---------------------------------------------------------------------------
// Optional network spike: image parts in tool messages (#15).
// ---------------------------------------------------------------------------

// TestSpikeToolImageTransport checks that the configured endpoint accepts
// image_url content parts inside a tool message (the #15 wire format) and
// that the model actually sees the image. It costs one real LLM call, so
// it is skipped unless opted in:
//
//	NEMO_SPIKE=1 OPENROUTER_API_KEY=... go test -run TestSpikeToolImageTransport -v
//
// NEMO_SPIKE_MODEL overrides the model (default: a vision-capable one —
// the default DeepSeek flash model is text-only and will fail).
func TestSpikeToolImageTransport(t *testing.T) {
	if os.Getenv("NEMO_SPIKE") != "1" {
		t.Skip("set NEMO_SPIKE=1 (and OPENROUTER_API_KEY) to run the image-transport spike")
	}
	apiKey := os.Getenv("OPENROUTER_API_KEY")
	if apiKey == "" {
		t.Skip("OPENROUTER_API_KEY not set")
	}
	model := os.Getenv("NEMO_SPIKE_MODEL")
	if model == "" {
		model = "google/gemini-2.5-flash"
	}
	imgURL, err := DefaultImageURL(context.Background(), "table.png")
	if err != nil {
		t.Skipf("table.png not usable: %v", err)
	}

	// A history that looks like a read call on the image just happened.
	s := NewSession()
	s.Messages = []map[string]any{
		{
			"role": "assistant",
			"tool_calls": []any{map[string]any{
				"id":   "c1",
				"type": "function",
				"function": map[string]any{
					"name":      "read",
					"arguments": `{"path":"table.png"}`,
				},
			}},
		},
		toolMessage("c1", "table.png: image attached", []string{imgURL}),
	}

	ag := &Agent{
		Name:         "spike",
		Endpoint:     "https://openrouter.ai/api/v1/chat/completions",
		APIKey:       apiKey,
		Model:        model,
		Tools:        DefaultTools(DefaultImageURL, nil),
		SystemPrompt: DefaultSystemPrompt,
	}
	var reply strings.Builder
	err = ag.Run(context.Background(), s,
		"What does the image returned by the read tool show? Answer in one sentence.",
		nil,
		func(c string) { reply.WriteString(c) },
		func(sys string) { t.Log("[system] " + sys) },
		nil,
		nil)
	if err != nil {
		t.Fatalf("endpoint rejected image-in-tool-message for %s: %v", model, err)
	}
	t.Logf("%s reply: %s", model, reply.String())
	if reply.Len() == 0 {
		t.Fatal("empty reply")
	}
}

// ---------------------------------------------------------------------------
// Subagent tool: argument validation the agent contract, child
// construction, conversation isolation, recursion prevention, execution
// limits (timeout, iteration cap), error shaping, and the parent receiving
// the subagent's final answer through one tool call.
//
// The endpoint is a fake OpenAI-compatible streaming server running a
// canned script: each request pops the next scripted assistant reply and
// streams it as SSE, exactly what llmCallStream consumes. Requests are
// recorded so tests can assert what the parent and the child each sent.
// ---------------------------------------------------------------------------

// scriptedReply is one canned assistant reply.
type scriptedReply struct {
	content string        // plain content reply ("" = none)
	tool    string        // tool-call reply: function name...
	toolArg string        // ...and its raw JSON arguments
	details []any         // reasoning_details emitted before the reply
	status  int           // non-zero: respond with this HTTP status instead
	hang    time.Duration // non-zero: sleep before responding
}

// scriptServer is an httptest server speaking just enough of the
// OpenAI-compatible streaming protocol: one scripted reply per request
// (the last entry repeats when the script runs out), every request body
// recorded for later assertions.
type scriptServer struct {
	mu       sync.Mutex
	script   []scriptedReply
	requests []map[string]any
	srv      *httptest.Server
}

// newScriptServer starts a server on /chat/completions running script.
func newScriptServer(t *testing.T, script ...scriptedReply) *scriptServer {
	t.Helper()
	s := &scriptServer{script: script}
	mux := http.NewServeMux()
	mux.HandleFunc("/chat/completions", func(w http.ResponseWriter, r *http.Request) {
		var req map[string]any
		dec := json.NewDecoder(r.Body)
		if err := dec.Decode(&req); err != nil {
			t.Errorf("script server: bad request body: %v", err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		s.mu.Lock()
		s.requests = append(s.requests, req)
		i := len(s.requests) - 1
		if i >= len(s.script) {
			i = len(s.script) - 1
		}
		reply := s.script[i]
		s.mu.Unlock()

		if reply.hang > 0 {
			// Abort the hang when the client goes away so server cleanup
			// (Close waits for handlers) is not blocked for the full
			// sleep.
			select {
			case <-time.After(reply.hang):
			case <-r.Context().Done():
				return
			}
		}
		if reply.status != 0 {
			// Retry-After: 0 keeps llmCallStream's backoff from making
			// failure tests slow.
			w.Header().Set("Retry-After", "0")
			w.WriteHeader(reply.status)
			fmt.Fprintln(w, `{"error":{"message":"scripted failure"}}`)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")

		write := func(v any) {
			b, err := json.Marshal(v)
			if err != nil {
				t.Errorf("script server: marshal chunk: %v", err)
				return
			}
			fmt.Fprintf(w, "data: %s\n", b)
		}
		if reply.details != nil {
			write(map[string]any{"choices": []any{map[string]any{
				"delta": map[string]any{"reasoning_details": reply.details},
			}}})
		}
		switch {
		case reply.tool != "":
			write(map[string]any{"choices": []any{map[string]any{
				"delta": map[string]any{"tool_calls": []any{map[string]any{
					"index": 0, "id": "c1", "type": "function",
					"function": map[string]any{"name": reply.tool, "arguments": reply.toolArg},
				}}},
			}}})
		default:
			write(map[string]any{"choices": []any{map[string]any{
				"delta": map[string]any{"content": reply.content},
			}}})
		}
		write(map[string]any{"choices": []any{map[string]any{
			"delta": map[string]any{}, "finish_reason": "stop",
		}}})
		fmt.Fprint(w, "data: [DONE]\n")
	})
	s.srv = httptest.NewServer(mux)
	t.Cleanup(s.srv.Close)
	return s
}

// endpoint returns the chat-completions URL.
func (s *scriptServer) endpoint() string { return s.srv.URL + "/chat/completions" }

// reqCount returns how many requests were recorded.
func (s *scriptServer) reqCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.requests)
}

// request returns a recorded request body.
func (s *scriptServer) request(t *testing.T, i int) map[string]any {
	t.Helper()
	s.mu.Lock()
	defer s.mu.Unlock()
	if i < 0 || i >= len(s.requests) {
		t.Fatalf("request %d not recorded (%d total)", i, len(s.requests))
	}
	return s.requests[i]
}

// reqMessages returns a recorded request's messages.
func reqMessages(t *testing.T, req map[string]any) []map[string]any {
	t.Helper()
	raw, ok := req["messages"].([]any)
	if !ok {
		t.Fatalf("request has no messages: %v", req["messages"])
	}
	msgs := make([]map[string]any, 0, len(raw))
	for _, m := range raw {
		msg, ok := m.(map[string]any)
		if !ok {
			t.Fatalf("message is not an object: %#v", m)
		}
		msgs = append(msgs, msg)
	}
	return msgs
}

// reqToolNames returns the function names in a request's tool specs.
func reqToolNames(t *testing.T, req map[string]any) []string {
	t.Helper()
	raw, ok := req["tools"].([]any)
	if !ok {
		t.Fatalf("request has no tools: %v", req["tools"])
	}
	var names []string
	for _, s := range raw {
		spec, _ := s.(map[string]any)
		fn, _ := spec["function"].(map[string]any)
		name, _ := fn["name"].(string)
		names = append(names, name)
	}
	return names
}

// newNoteTool returns a tool that records each invocation's text; the
// subagent gets it in its registry, so tests can observe it actually
// using its tools inside its own exchange.
func newNoteTool(t *testing.T) (Tool, *[]string) {
	t.Helper()
	var calls []string
	return Tool{
		Name:        "note",
		Description: "record text",
		Parameters: map[string]any{
			"type":       "object",
			"properties": map[string]any{"text": map[string]any{"type": "string"}},
			"required":   []string{"text"},
		},
		Handler: func(ctx context.Context, args map[string]any) (string, error) {
			calls = append(calls, args["text"].(string))
			return "noted", nil
		},
	}, &calls
}

func TestAgentReplaysReasoningDetails(t *testing.T) {
	// A tool-call turn's structured reasoning (including the encrypted
	// signature block) must come back on the next request, unmodified, so
	// OpenRouter can resume the model mid-thought.
	details := []any{
		map[string]any{
			"type": "reasoning.text", "index": float64(0),
			"format": "google-gemini-v1", "text": "need the file",
			"signature": "sig-1",
		},
		map[string]any{
			"type": "reasoning.encrypted", "index": float64(1),
			"format": "google-gemini-v1", "data": "c2ln",
		},
	}
	srv := newScriptServer(t,
		scriptedReply{tool: "note", toolArg: `{"text":"x"}`, details: details},
		scriptedReply{content: "done"},
	)
	note, calls := newNoteTool(t)
	ag := &Agent{
		Endpoint: srv.endpoint(),
		APIKey:   "k",
		Model:    "m",
		Tools:    []Tool{note},
	}

	var out strings.Builder
	if err := ag.Run(context.Background(), NewSession(), "go",
		nil, func(s string) { out.WriteString(s) }, nil, nil, nil); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if out.String() != "done" {
		t.Errorf("reply = %q, want done", out.String())
	}
	if len(*calls) != 1 {
		t.Fatalf("tool calls = %d, want 1", len(*calls))
	}
	if srv.reqCount() != 2 {
		t.Fatalf("requests = %d, want 2", srv.reqCount())
	}

	msgs := reqMessages(t, srv.request(t, 1))
	var assistant map[string]any
	for _, m := range msgs {
		if m["role"] == "assistant" && m["tool_calls"] != nil {
			assistant = m
			break
		}
	}
	if assistant == nil {
		t.Fatalf("second request has no assistant tool-call message: %#v", msgs)
	}
	got, ok := assistant["reasoning_details"].([]any)
	if !ok || len(got) != 2 {
		t.Fatalf("replayed reasoning_details = %#v, want 2 entries", assistant["reasoning_details"])
	}
	text, _ := got[0].(map[string]any)
	if text["text"] != "need the file" || text["signature"] != "sig-1" {
		t.Errorf("replayed text entry = %#v, want text and signature", text)
	}
	enc, _ := got[1].(map[string]any)
	if enc["type"] != "reasoning.encrypted" || enc["data"] != "c2ln" {
		t.Errorf("replayed encrypted entry = %#v, want type and data", enc)
	}
}

// ---------------------------------------------------------------------------
// Argument validation.
// ---------------------------------------------------------------------------

func TestSubagentArgumentValidation(t *testing.T) {
	srv := newScriptServer(t, scriptedReply{content: "unused"})
	tool := NewSubagentTool(&Agent{Endpoint: srv.endpoint(), Model: "m", APIKey: "k"})
	ctx := context.Background()

	tests := []struct {
		name string
		args map[string]any
		want string
	}{
		{"missing task", map[string]any{}, "task is required"},
		{"empty task", map[string]any{"task": "  "}, "task is required"},
		{"non-string task", map[string]any{"task": float64(42)}, "task is required"},
	}
	for _, tt := range tests {
		_, err := tool.Handler(ctx, tt.args)
		if err == nil || err.Error() != tt.want {
			t.Errorf("%s: err = %v, want %q", tt.name, err, tt.want)
		}
	}
	if srv.reqCount() != 0 {
		t.Errorf("validation failures must not reach the endpoint; got %d requests", srv.reqCount())
	}
}

// ---------------------------------------------------------------------------
// The agent is used as-is.
// ---------------------------------------------------------------------------

func TestSubagentUsesAgentAsIs(t *testing.T) {
	// Whatever the caller constructed — name, model, prompt, leash,
	// tools — is sent verbatim; the tool adds and strips nothing.
	srv := newScriptServer(t, scriptedReply{content: "ok"})
	temp := 0.3
	note, _ := newNoteTool(t)
	tool := NewSubagentTool(&Agent{
		Name:              "researcher",
		Endpoint:          srv.endpoint(),
		APIKey:            "k",
		Model:             "child-model",
		Extra:             map[string]any{"provider": map[string]any{"order": []string{"DeepSeek"}}},
		Temperature:       &temp,
		MaxTokens:         128,
		MaxToolIterations: 7,
		SystemPrompt:      "You are a researcher.",
		Tools:             []Tool{note},
	})
	if _, err := tool.Handler(context.Background(), map[string]any{"task": "t"}); err != nil {
		t.Fatal(err)
	}

	req := srv.request(t, 0)
	if req["model"] != "child-model" {
		t.Errorf("child model = %v, want child-model (as constructed)", req["model"])
	}
	if got, ok := req["temperature"].(float64); !ok || got != temp {
		t.Errorf("child temperature = %#v, want %v", req["temperature"], temp)
	}
	if got, ok := req["max_tokens"].(float64); !ok || got != 128 {
		t.Errorf("child max_tokens = %#v, want 128", req["max_tokens"])
	}
	if _, ok := req["provider"]; !ok {
		t.Error("child request lacks the agent's provider hints")
	}
	msgs := reqMessages(t, req)
	sys, _ := msgs[0]["content"].(string)
	if sys != "You are a researcher." {
		t.Errorf("child system prompt = %q, want it verbatim (no addendum, no fallback)", sys)
	}
	if want := []string{"note"}; !reflect.DeepEqual(reqToolNames(t, req), want) {
		t.Errorf("child tools = %v, want %v (as constructed)", reqToolNames(t, req), want)
	}
}

func TestSubagentRecursiveRegistryCall(t *testing.T) {
	// The tool does not strip itself from the agent's registry — that is
	// the caller's wiring decision — but a recursive call is still
	// stopped by the context marker, before any model call.
	srv := newScriptServer(t, scriptedReply{content: "unused"})
	note, _ := newNoteTool(t)
	// A mis-wired agent: its registry carries the delegation tool.
	inner := &Agent{Endpoint: srv.endpoint(), APIKey: "k", Model: "m", Tools: []Tool{note}}
	inner.Tools = append(inner.Tools, NewSubagentTool(inner))
	tool := NewSubagentTool(inner)

	ctx := context.WithValue(context.Background(), subagentContextKey{}, true)
	_, err := tool.Handler(ctx, map[string]any{"task": "nested"})
	if err == nil || !strings.Contains(err.Error(), "subagent init: recursive") {
		t.Errorf("err = %v, want subagent init: recursive...", err)
	}
	if srv.reqCount() != 0 {
		t.Errorf("recursion refusal must not reach the endpoint; got %d requests", srv.reqCount())
	}
}

func TestSubagentReusable(t *testing.T) {
	// The tool can be used for repeated delegations: each one runs on a
	// fresh session and reuses the agent's static configuration
	// untouched.
	srv := newScriptServer(t, scriptedReply{content: "ok"})
	ag := &Agent{Endpoint: srv.endpoint(), APIKey: "k", Model: "m", SystemPrompt: "Standing."}
	tool := NewSubagentTool(ag)
	for i := 0; i < 2; i++ {
		out, err := tool.Handler(context.Background(), map[string]any{"task": "t"})
		if err != nil || out != "ok" {
			t.Fatalf("delegation %d = (%q, %v), want (ok, nil)", i, out, err)
		}
	}
	if got := srv.reqCount(); got != 2 {
		t.Fatalf("%d requests, want 2 (one per delegation, fresh history each)", got)
	}
	sys, _ := reqMessages(t, srv.request(t, 1))[0]["content"].(string)
	if sys != "Standing." {
		t.Errorf("second delegation prompt = %q, want the agent's prompt unchanged", sys)
	}
}

// ---------------------------------------------------------------------------
// Successful delegation.
// ---------------------------------------------------------------------------

func TestSubagentSuccess(t *testing.T) {
	note, noted := newNoteTool(t)
	// Child script: one tool call, then the final answer.
	srv := newScriptServer(t,
		scriptedReply{tool: "note", toolArg: `{"text":"working on it"}`},
		scriptedReply{content: "The answer is 42."},
	)
	tool := NewSubagentTool(&Agent{
		Name:         "researcher",
		Endpoint:     srv.endpoint(),
		APIKey:       "k",
		Model:        "m",
		SystemPrompt: "You are a researcher.",
		Tools:        []Tool{note},
	})

	out, err := tool.Handler(context.Background(), map[string]any{
		"task":    "do the thing",
		"context": "the widget lives in widget.go",
	})
	if err != nil {
		t.Fatal(err)
	}
	if out != "The answer is 42." {
		t.Errorf("result = %q, want the subagent's final reply", out)
	}

	// The subagent really ran its own tool loop.
	if want := []string{"working on it"}; !reflect.DeepEqual(*noted, want) {
		t.Errorf("subagent tool calls = %v, want %v", *noted, want)
	}
	if got := srv.reqCount(); got != 2 {
		t.Fatalf("child made %d requests, want 2", got)
	}

	// First child request: fresh history. The agent carries a system
	// prompt here, so it is [system, user]; the task and context are in
	// the opening message.
	first := reqMessages(t, srv.request(t, 0))
	if len(first) != 2 || first[0]["role"] != "system" || first[1]["role"] != "user" {
		t.Fatalf("child history = %v, want [system, user]", first)
	}
	user, _ := first[1]["content"].(string)
	if !strings.Contains(user, "do the thing") || !strings.Contains(user, "the widget lives in widget.go") {
		t.Errorf("child opening message = %q, want task and context", user)
	}

	// Second child request: the tool result is in its history.
	second := reqMessages(t, srv.request(t, 1))
	toolMsgs := 0
	for _, m := range second {
		if m["role"] == "tool" {
			toolMsgs++
			if m["content"] != "noted" {
				t.Errorf("tool message content = %v, want noted", m["content"])
			}
		}
	}
	if toolMsgs != 1 {
		t.Errorf("second child request carries %d tool messages, want 1", toolMsgs)
	}
}

func TestSubagentContextOptional(t *testing.T) {
	srv := newScriptServer(t, scriptedReply{content: "done"})
	tool := NewSubagentTool(&Agent{Endpoint: srv.endpoint(), APIKey: "k", Model: "m", SystemPrompt: "S."})

	out, err := tool.Handler(context.Background(), map[string]any{"task": "just this"})
	if err != nil || out != "done" {
		t.Fatalf("handler = (%q, %v), want (done, nil)", out, err)
	}
	user, _ := reqMessages(t, srv.request(t, 0))[1]["content"].(string)
	if strings.Contains(user, "Context:") {
		t.Errorf("opening message mentions context although none was given: %q", user)
	}
	if !strings.Contains(user, "just this") {
		t.Errorf("opening message lacks the task: %q", user)
	}
}

// ---------------------------------------------------------------------------
// Conversation isolation.
// ---------------------------------------------------------------------------

func TestSubagentIsolatedConversation(t *testing.T) {
	srv := newScriptServer(t,
		scriptedReply{tool: "subagent", toolArg: `{"task":"inner task"}`}, // parent delegates
		scriptedReply{tool: "note", toolArg: `{"text":"working on it"}`},  // child calls its tool
		scriptedReply{content: "inner answer"},                            // child answers
		scriptedReply{content: "outer answer"},                            // parent answers
	)
	note, noted := newNoteTool(t)
	ag := &Agent{
		Endpoint: srv.endpoint(),
		APIKey:   "k",
		Model:    "m",
		Tools:    []Tool{note},
		SystemPrompt: "Parent standing instructions that the child must not " +
			"receive: it has its own agent.",
	}
	// The subagent is a separately constructed agent: the parent's model
	// and workspace tools, but never the parent agent or its session.
	sub := &Agent{
		Endpoint:     srv.endpoint(),
		APIKey:       "k",
		Model:        "m",
		Tools:        []Tool{note},
		SystemPrompt: ag.SystemPrompt,
	}
	ag.Tools = append(ag.Tools, NewSubagentTool(sub))

	parent := NewSession()
	parent.Messages = []map[string]any{{"role": "user", "content": "earlier"}}

	err := ag.Run(context.Background(), parent, "delegate this",
		nil, nil, nil, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if *noted == nil {
		t.Fatal("subagent never ran its tool")
	}

	// Request order (global across both agents): 0 parent turn (tool
	// call), 1-2 child (tool call, answer), 3 parent follow-up.
	if got := srv.reqCount(); got != 4 {
		t.Fatalf("%d requests, want 4 (parent, child, child, parent)", got)
	}

	// The parent's history holds exactly its own exchange: the earlier
	// message, this turn's user message (no system seeding — the session
	// was not empty), the subagent tool call, its result, and the final
	// reply. None of the child's messages.
	roles := make([]string, 0, len(parent.Messages))
	for _, m := range parent.Messages {
		roles = append(roles, fmt.Sprint(m["role"]))
	}
	want := []string{"user", "user", "assistant", "tool", "assistant"}
	if !reflect.DeepEqual(roles, want) {
		t.Fatalf("parent roles = %v, want %v", roles, want)
	}

	// The delegation result in the parent's history is the child's final
	// answer — and the child's intermediate exchange (its note call,
	// its reasoning) appears nowhere in the parent's history.
	var toolContent string
	for _, m := range parent.Messages {
		if m["role"] == "tool" {
			toolContent, _ = m["content"].(string)
		}
		if strings.Contains(fmt.Sprint(m["content"]), "working on it") {
			t.Errorf("child's intermediate tool exchange leaked into parent history: %v", m)
		}
	}
	if toolContent != "inner answer" {
		t.Errorf("parent tool message = %q, want the child's final answer", toolContent)
	}

	// The child's request started from an empty history with its own
	// agent's system prompt: system + user only.
	child := reqMessages(t, srv.request(t, 1))
	if len(child) != 2 {
		t.Fatalf("child history has %d messages, want a fresh [system, user]", len(child))
	}
	sys, _ := child[0]["content"].(string)
	if sys != ag.SystemPrompt {
		t.Errorf("child system prompt = %q, want the subagent agent's own prompt verbatim", sys)
	}
	// No message from the parent's session rides along.
	for _, m := range child {
		if c, _ := m["content"].(string); c == "earlier" || c == "delegate this" {
			t.Errorf("parent conversation leaked into the child: %v", m)
		}
	}

	// The parent's follow-up request carried the tool result but not the
	// child's exchange.
	third := reqMessages(t, srv.request(t, 3))
	if len(third) != 4 {
		t.Errorf("parent follow-up has %d messages, want 4 (its own exchange only)", len(third))
	}
}

// ---------------------------------------------------------------------------
// Execution limits.
// ---------------------------------------------------------------------------

func TestSubagentTimeout(t *testing.T) {
	// The endpoint hangs; the delegation's own window (or a shorter
	// parent deadline, as here) must surface as a timeout error.
	srv := newScriptServer(t, scriptedReply{hang: 2 * time.Second})
	tool := NewSubagentTool(&Agent{Endpoint: srv.endpoint(), APIKey: "k", Model: "m"})

	ctx, cancel := context.WithTimeout(context.Background(), 150*time.Millisecond)
	defer cancel()
	start := time.Now()
	_, err := tool.Handler(ctx, map[string]any{"task": "slow"})
	elapsed := time.Since(start)
	if err == nil {
		t.Fatal("hanging subagent should fail, not block the caller")
	}
	if elapsed > time.Second {
		t.Errorf("handler took %v; cancellation should propagate promptly", elapsed)
	}
	if err == nil || !strings.Contains(err.Error(), "subagent timeout:") {
		t.Errorf("err = %v, want subagent timeout: ...", err)
	}
}

func TestSubagentMaxIterations(t *testing.T) {
	// The child never stops calling tools; its configured leash (the
	// caller's wiring decision) must end the delegation with an
	// actionable error the parent can match.
	srv := newScriptServer(t, scriptedReply{tool: "note", toolArg: `{"text":"again"}`})
	note, _ := newNoteTool(t)
	tool := NewSubagentTool(&Agent{
		Endpoint:          srv.endpoint(),
		APIKey:            "k",
		Model:             "m",
		Tools:             []Tool{note},
		MaxToolIterations: 3,
	})

	_, err := tool.Handler(context.Background(), map[string]any{"task": "loop forever"})
	if err == nil {
		t.Fatal("runaway subagent should hit its configured cap")
	}
	if !errors.Is(err, ErrMaxIterations) {
		t.Errorf("run error = %v, want ErrMaxIterations (errors.Is through the wrapping)", err)
	}
	if got := srv.reqCount(); got != 3 {
		t.Errorf("child made %d requests, want 3 (configured leash)", got)
	}
}

// ---------------------------------------------------------------------------
// Failure reporting.
// ---------------------------------------------------------------------------

func TestSubagentInitFailures(t *testing.T) {
	srv := newScriptServer(t, scriptedReply{content: "unused"})
	args := map[string]any{"task": "t"}
	ctx := context.Background()

	// Nil agent (miswired constructor).
	_, err := NewSubagentTool(nil).Handler(ctx, args)
	if err == nil || !strings.Contains(err.Error(), "subagent init: agent is nil") {
		t.Errorf("nil-agent failure = %v, want subagent init: agent is nil", err)
	}

	// Missing endpoint.
	_, err = NewSubagentTool(&Agent{Model: "m"}).Handler(ctx, args)
	if err == nil || !strings.Contains(err.Error(), "subagent init: no endpoint") {
		t.Errorf("endpoint failure = %v, want subagent init: no endpoint...", err)
	}

	// Missing model.
	_, err = NewSubagentTool(&Agent{Endpoint: srv.endpoint()}).Handler(ctx, args)
	if err == nil || !strings.Contains(err.Error(), "subagent init: no model") {
		t.Errorf("model failure = %v, want subagent init: no model...", err)
	}

	if srv.reqCount() != 0 {
		t.Errorf("init failures must not reach the endpoint; got %d requests", srv.reqCount())
	}
}

func TestSubagentUpstreamFailure(t *testing.T) {
	srv := newScriptServer(t, scriptedReply{status: http.StatusBadRequest})
	tool := NewSubagentTool(&Agent{Endpoint: srv.endpoint(), APIKey: "k", Model: "m"})

	_, err := tool.Handler(context.Background(), map[string]any{"task": "t"})
	if err == nil {
		t.Fatal("upstream failure should fail the delegation")
	}
	if err == nil || !strings.Contains(err.Error(), "scripted failure") {
		t.Errorf("run error = %v, want the upstream message carried through", err)
	}
}

func TestSubagentEmptyFinalAnswer(t *testing.T) {
	// The child finishes "successfully" with only whitespace to show: an
	// empty answer is a failure the parent can act on, not an empty
	// success.
	srv := newScriptServer(t, scriptedReply{content: "   "})
	tool := NewSubagentTool(&Agent{Endpoint: srv.endpoint(), APIKey: "k", Model: "m"})

	out, err := tool.Handler(context.Background(), map[string]any{"task": "t"})
	if err == nil || out != "" {
		t.Fatalf("whitespace answer = (%q, %v), want an error", out, err)
	}
	if err == nil || !strings.Contains(err.Error(), "empty final answer") {
		t.Errorf("run error = %v, want empty-final-answer message", err)
	}
}

// ---------------------------------------------------------------------------
// End to end: the parent delegates through one tool call and uses the
// result in its own final reply.
// ---------------------------------------------------------------------------

func TestSubagentParentRoundTrip(t *testing.T) {
	// Chronological script across both agents:
	//   1. parent request -> call subagent with a task
	//   2. child request  -> final answer "3 files"
	//   3. parent request -> final reply built on that answer
	srv := newScriptServer(t,
		scriptedReply{tool: "subagent", toolArg: `{"task":"count the files","context":"in /tmp"}`},
		scriptedReply{content: "3 files"},
		scriptedReply{content: "The subagent counted 3 files."},
	)
	note, _ := newNoteTool(t)
	ag := &Agent{
		Name:     "root",
		Endpoint: srv.endpoint(),
		APIKey:   "k",
		Model:    "m",
		Tools:    []Tool{note},
	}
	// A separately constructed subagent agent whose registry simply has
	// no delegation tool — recursion stays impossible by construction.
	sub := &Agent{
		Endpoint: srv.endpoint(),
		APIKey:   "k",
		Model:    "m",
		Tools:    []Tool{note},
	}
	ag.Tools = append(ag.Tools, NewSubagentTool(sub))

	s := NewSession()
	var reply strings.Builder
	err := ag.Run(context.Background(), s, "how many files are in /tmp?",
		nil,
		func(c string) { reply.WriteString(c) },
		nil, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if got, want := reply.String(), "The subagent counted 3 files."; got != want {
		t.Errorf("parent reply = %q, want %q", got, want)
	}

	// Three requests total: parent, child, parent.
	if got := srv.reqCount(); got != 3 {
		t.Fatalf("%d requests, want 3 (parent, child, parent)", got)
	}

	// The parent advertises the delegation tool; the child must not.
	if names := reqToolNames(t, srv.request(t, 0)); !contains(names, "subagent") {
		t.Errorf("parent tools = %v, want the delegation tool present", names)
	}
	if names := reqToolNames(t, srv.request(t, 1)); contains(names, "subagent") {
		t.Errorf("child tools = %v, delegation tool must be absent", names)
	}

	// The delegation arguments the model sent reached the child intact
	// (the subagent carries no system prompt, so its history opens with
	// the user message).
	childUser, _ := reqMessages(t, srv.request(t, 1))[0]["content"].(string)
	if !strings.Contains(childUser, "count the files") || !strings.Contains(childUser, "in /tmp") {
		t.Errorf("child task message = %q, want task and context passed through", childUser)
	}

	// The parent's follow-up carried the child's answer as the tool
	// result, which is how the model "used" it in its final reply.
	var toolResult string
	for _, m := range reqMessages(t, srv.request(t, 2)) {
		if m["role"] == "tool" {
			toolResult, _ = m["content"].(string)
		}
	}
	if toolResult != "3 files" {
		t.Errorf("parent tool result = %q, want the child's final answer", toolResult)
	}
}

func TestSessionFinalAnswer(t *testing.T) {
	var nilSess *Session
	if got := nilSess.FinalAnswer(); got != "" {
		t.Errorf("nil session FinalAnswer = %q, want empty", got)
	}

	if got := NewSession().FinalAnswer(); got != "" {
		t.Errorf("empty session FinalAnswer = %q, want empty", got)
	}

	// Only an intermediate assistant message with tool_calls: must not be
	// mistaken for the final answer.
	midOnly := &Session{Messages: []map[string]any{
		{"role": "user", "content": "hi"},
		{
			"role":       "assistant",
			"content":    "Let me check that first.",
			"tool_calls": []any{map[string]any{"id": "1", "type": "function"}},
		},
		{"role": "tool", "tool_call_id": "1", "content": "ok"},
	}}
	if got := midOnly.FinalAnswer(); got != "" {
		t.Errorf("tool-call-only session FinalAnswer = %q, want empty", got)
	}

	// Normal multi-step turn: intermediate narration alongside tool calls is
	// skipped and only the closing assistant reply is returned.
	s := &Session{Messages: append(append([]map[string]any{}, midOnly.Messages...), map[string]any{
		"role":    "assistant",
		"content": "Final result.",
	})}
	if got := s.FinalAnswer(); got != "Final result." {
		t.Errorf("FinalAnswer = %q, want %q", got, "Final result.")
	}

	// A whitespace-only closing message must not fall back to earlier
	// intermediate narration emitted with tool calls.
	ws := &Session{Messages: append(append([]map[string]any{}, midOnly.Messages...), map[string]any{
		"role":    "assistant",
		"content": "   ",
	})}
	if got := ws.FinalAnswer(); got != "   " {
		t.Errorf("whitespace closing FinalAnswer = %q, want %q", got, "   ")
	}
}

func contains(list []string, s string) bool {
	for _, v := range list {
		if v == s {
			return true
		}
	}
	return false
}

// ---------------------------------------------------------------------------
// Context compaction tests.
// ---------------------------------------------------------------------------

func boolPtr(b bool) *bool { return &b }

func TestLLMCallStreamAPIErrorRetryPolicy(t *testing.T) {
	// 400 and 413 must fail fast in 1 attempt with *APIError carrying status + body.
	for _, code := range []int{http.StatusBadRequest, http.StatusRequestEntityTooLarge} {
		var hits int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			atomic.AddInt32(&hits, 1)
			http.Error(w, "prompt is too long: body detail", code)
		}))
		defer srv.Close()

		_, err := llmCallStream(context.Background(), srv.URL, "k", nil, map[string]any{"model": "m", "messages": []any{}}, nil, nil, nil)
		if err == nil {
			t.Fatalf("status %d: expected error", code)
		}
		if got := atomic.LoadInt32(&hits); got != 1 {
			t.Errorf("status %d: attempts = %d, want 1 (no retries on non-429 4xx)", code, got)
		}
		var apiErr *APIError
		if !errors.As(err, &apiErr) {
			t.Fatalf("status %d: err = %T, want *APIError", code, err)
		}
		if apiErr.StatusCode != code || !strings.Contains(apiErr.Body, "body detail") || !strings.Contains(err.Error(), "body detail") {
			t.Errorf("status %d: apiErr = %+v, Error() = %q", code, apiErr, err.Error())
		}
	}

	// 429 and 500 still retry up to maxRetries and surface *APIError when exhausted.
	// Use Retry-After: 0 so the test runs instantaneously.
	for _, code := range []int{http.StatusTooManyRequests, http.StatusInternalServerError} {
		var hits int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			atomic.AddInt32(&hits, 1)
			w.Header().Set("Retry-After", "0")
			http.Error(w, "temporary overload", code)
		}))
		defer srv.Close()

		_, err := llmCallStream(context.Background(), srv.URL, "k", nil, map[string]any{"model": "m", "messages": []any{}}, nil, nil, nil)
		if err == nil {
			t.Fatalf("status %d: expected error", code)
		}
		if got := atomic.LoadInt32(&hits); got != int32(maxRetries+1) {
			t.Errorf("status %d: attempts = %d, want %d", code, got, maxRetries+1)
		}
		var apiErr *APIError
		if !errors.As(err, &apiErr) || apiErr.StatusCode != code || !strings.Contains(apiErr.Body, "temporary overload") {
			t.Errorf("status %d: got %v (%T), want *APIError with status and body", code, err, err)
		}
	}
}

func TestCompactionClamping(t *testing.T) {
	cases := []struct {
		name          string
		window        int
		wantWindow    int
		wantReserve   int
		wantKeep      int
		wantThreshold int64
	}{
		{"default unset", 0, DefaultContextWindow, DefaultCompactionReserve, DefaultCompactionKeepRecent, DefaultContextWindow - DefaultCompactionReserve},
		{"small 8192", 8192, 8192, 2048, 3072, 6144},
		{"tiny 4", 4, 4, 1, 1, 3},
		{"minimal 1", 1, 1, 0, 0, 1},
	}
	for _, tc := range cases {
		ag := &Agent{ContextWindow: tc.window}
		if got := ag.effectiveContextWindow(); got != tc.wantWindow {
			t.Errorf("%s: window = %d, want %d", tc.name, got, tc.wantWindow)
		}
		if got := ag.effectiveReserveTokens(); got != tc.wantReserve {
			t.Errorf("%s: reserve = %d, want %d", tc.name, got, tc.wantReserve)
		}
		if got := ag.effectiveKeepRecentTokens(); got != tc.wantKeep {
			t.Errorf("%s: keep = %d, want %d", tc.name, got, tc.wantKeep)
		}
		if got := ag.compactionThreshold(); got != tc.wantThreshold || got <= 0 {
			t.Errorf("%s: threshold = %d, want %d (>0)", tc.name, got, tc.wantThreshold)
		}
	}
}

func TestIsContextOverflow(t *testing.T) {
	longPad := strings.Repeat("x", 1500)
	cases := []struct {
		name         string
		err          error
		finishReason string
		usage        Usage
		msgEmpty     bool
		window       int
		want         bool
	}{
		{"openai context_length_exceeded", &APIError{StatusCode: 400, Status: "400 Bad Request", Body: `{"error":{"code":"context_length_exceeded"}}`}, "", Usage{}, false, 100000, true},
		{"openai max context mixed case", &APIError{StatusCode: 400, Status: "400 Bad Request", Body: "This model's MAXIMUM CONTEXT LENGTH is 128000"}, "", Usage{}, false, 100000, true},
		{"anthropic prompt too long", &APIError{StatusCode: 400, Status: "400 Bad Request", Body: "Prompt is too long: 210000 tokens"}, "", Usage{}, false, 100000, true},
		{"openrouter exceeds maximum", &APIError{StatusCode: 400, Status: "400 Bad Request", Body: "Input length 200000 exceeds the maximum context"}, "", Usage{}, false, 100000, true},
		{"gemini token count exceeds", &APIError{StatusCode: 400, Status: "400 Bad Request", Body: "The input token count (1200000) exceeds the maximum number of tokens"}, "", Usage{}, false, 100000, true},
		{"llamacpp available context", &APIError{StatusCode: 400, Status: "400 Bad Request", Body: "the request exceeds the available context size"}, "", Usage{}, false, 100000, true},
		{"http 413 status", &APIError{StatusCode: 413, Status: "413 Payload Too Large", Body: "too big"}, "", Usage{}, false, 100000, true},
		{"match past 1024 byte truncation in APIError.Body", &APIError{StatusCode: 400, Status: "400 Bad Request", Body: longPad + " prompt is too long"}, "", Usage{}, false, 100000, true},
		{"silent overflow", nil, "length", Usage{PromptTokens: 100000, CompletionTokens: 0}, true, 100000, true},
		{"silent overflow ignored when content present", nil, "length", Usage{PromptTokens: 100000, CompletionTokens: 0}, false, 100000, false},
		{"http 429 never overflow", &APIError{StatusCode: 429, Status: "429 Too Many Requests", Body: "prompt is too long"}, "", Usage{}, false, 100000, false},
		{"throttle too many tokens wait", &APIError{StatusCode: 400, Status: "400 Bad Request", Body: "Too many tokens, please wait before retrying"}, "", Usage{}, false, 100000, false},
		{"throttle multiline wait", &APIError{StatusCode: 400, Status: "400 Bad Request", Body: "Too many tokens\nplease wait and retry"}, "", Usage{}, false, 100000, false},
		{"tokens per minute rate limit", &APIError{StatusCode: 400, Status: "400 Bad Request", Body: "Rate limit exceeded: tokens per minute"}, "", Usage{}, false, 100000, false},
		{"quota exceeded", &APIError{StatusCode: 400, Status: "400 Bad Request", Body: "Quota exceeded for project"}, "", Usage{}, false, 100000, false},
		{"benign 400", &APIError{StatusCode: 400, Status: "400 Bad Request", Body: "invalid JSON in request"}, "", Usage{}, false, 100000, false},
	}
	for _, tc := range cases {
		if got := isContextOverflow(tc.err, tc.finishReason, tc.usage, tc.msgEmpty, tc.window); got != tc.want {
			t.Errorf("%s: isContextOverflow = %v, want %v", tc.name, got, tc.want)
		}
	}
}

func TestEstimateContextTokens(t *testing.T) {
	var nilSess *Session
	if got := nilSess.EstimateContextTokens(); got != 0 {
		t.Errorf("nil session tokens = %d, want 0", got)
	}

	// Base64 image part must count as fixed compactionImageTokens, not len(url)/4.
	hugeBase64 := "data:image/webp;base64," + strings.Repeat("A", 400_000)
	s := &Session{Messages: []map[string]any{
		{"role": "user", "content": strings.Repeat("a", 400)}, // 4 + 100 = 104
		{"role": "assistant", "tool_calls": []any{
			map[string]any{"id": "c1", "type": "function", "function": map[string]any{"name": "read", "arguments": `{"path":"a.png"}`}},
		}}, // 4 + ceil(20/4) = 9
		{"role": "tool", "tool_call_id": "c1", "content": []any{
			map[string]any{"type": "text", "text": "a.png: image"},                              // 12 -> 3
			map[string]any{"type": "image_url", "image_url": map[string]any{"url": hugeBase64}}, // 1200
		}}, // 4 + 3 + 1200 = 1207
	}}
	est := s.EstimateContextTokens()
	if est != 104+9+1207 {
		t.Errorf("estimate with image = %d, want %d (base64 must not inflate)", est, 104+9+1207)
	}

	// Hybrid baseline: LastContextTokens + trailing messages only.
	s.LastContextTokens = 5000
	s.LastUsageMsgCount = 2
	if got := s.EstimateContextTokens(); got != 5000+1207 {
		t.Errorf("hybrid estimate = %d, want %d", got, 5000+1207)
	}
}

func TestParseCompactCommand(t *testing.T) {
	cases := []struct {
		in       string
		wantOK   bool
		wantInst string
	}{
		{"/compact", true, ""},
		{"  /compact  ", true, ""},
		{"/compact focus on auth", true, "focus on auth"},
		{"/compact\tkeep SQL schema", true, "keep SQL schema"},
		{"/compact\nline two", true, "line two"},
		{"/compact/file.go", false, ""},
		{"/compactfoo", false, ""},
		{"/compaction", false, ""},
		{"please /compact", false, ""},
	}
	for _, tc := range cases {
		inst, ok := parseCompactCommand(tc.in)
		if ok != tc.wantOK || inst != tc.wantInst {
			t.Errorf("parseCompactCommand(%q) = (%q, %v), want (%q, %v)", tc.in, inst, ok, tc.wantInst, tc.wantOK)
		}
	}
}

func TestPlanCompactionCutPointsAndKeepZero(t *testing.T) {
	// Never cut on a tool message; keep=0 crossing on a trailing tool must pick
	// the preceding assistant(tool_calls), keeping the tool batch atomically.
	s := &Session{Messages: []map[string]any{
		{"role": "system", "content": "sys"},
		{"role": "user", "content": "turn 1"},
		{"role": "assistant", "tool_calls": []any{map[string]any{"id": "c1", "type": "function", "function": map[string]any{"name": "read", "arguments": `{"path":"a.go"}`}}}},
		{"role": "tool", "tool_call_id": "c1", "content": "file contents"},
	}}
	plan := planCompaction(s, 0, false)
	if plan == nil {
		t.Fatal("expected split-turn plan for keep=0 on trailing tool")
	}
	if plan.systemMsg == nil || plan.systemMsg["content"] != "sys" {
		t.Errorf("systemMsg not preserved: %#v", plan.systemMsg)
	}
	if !plan.isSplitTurn {
		t.Errorf("expected isSplitTurn=true, got false")
	}
	if len(plan.keptMsgs) != 2 || plan.keptMsgs[0]["role"] != "assistant" || plan.keptMsgs[1]["role"] != "tool" {
		t.Errorf("keptMsgs = %#v, want [assistant, tool]", plan.keptMsgs)
	}
	if len(plan.turnPrefixMsgs) != 1 || plan.turnPrefixMsgs[0]["content"] != "turn 1" {
		t.Errorf("turnPrefixMsgs = %#v, want [turn 1]", plan.turnPrefixMsgs)
	}

	// Lone user message must never be dropped when allowFullCompact is false.
	solo := &Session{Messages: []map[string]any{
		{"role": "system", "content": "sys"},
		{"role": "user", "content": strings.Repeat("x", 1000)},
	}}
	if got := planCompaction(solo, 0, false); got != nil {
		t.Errorf("lone user with keep=0, allowFullCompact=false should return nil, got %+v", got)
	}

	// After a prior split-turn compaction (no user message before cutIdx),
	// split-turn fallback sets turnStartIdx = historyStart.
	priorSplit := &Session{Messages: []map[string]any{
		{"role": "system", "content": "sys"},
		{"role": "user", "content": compactionSummaryPrefix + "prev" + compactionSummarySuffix},
		{"role": "assistant", "tool_calls": []any{map[string]any{"id": "c1", "type": "function", "function": map[string]any{"name": "read", "arguments": `{"path":"a.go"}`}}}},
		{"role": "tool", "tool_call_id": "c1", "content": strings.Repeat("a", 400)},
		{"role": "assistant", "tool_calls": []any{map[string]any{"id": "c2", "type": "function", "function": map[string]any{"name": "read", "arguments": `{"path":"b.go"}`}}}},
		{"role": "tool", "tool_call_id": "c2", "content": strings.Repeat("b", 400)},
	}}
	p2 := planCompaction(priorSplit, 50, false)
	if p2 == nil || !p2.isSplitTurn || len(p2.historyMsgs) != 0 || len(p2.turnPrefixMsgs) != 2 || len(p2.keptMsgs) != 2 {
		t.Fatalf("prior-split plan = %+v, want isSplitTurn=true, history=0, prefix=2, kept=2", p2)
	}
}

func TestSerializeMessagesAndFileOps(t *testing.T) {
	// Oversized tool-call argument, oversized tool result, image part, reasoning_details.
	msgs := []map[string]any{
		{"role": "user", "content": "please edit"},
		{
			"role":              "assistant",
			"content":           "working",
			"reasoning_details": []any{map[string]any{"type": "reasoning.text", "text": "secret cot"}},
			"tool_calls": []any{
				map[string]any{"id": "c1", "type": "function", "function": map[string]any{"name": "read", "arguments": `{"path":"keep_read.go"}`}},
				map[string]any{"id": "c2", "type": "function", "function": map[string]any{"name": "read", "arguments": `{"path":"edited.go"}`}},
				map[string]any{"id": "c3", "type": "function", "function": map[string]any{"name": "write", "arguments": `{"path":"edited.go","content":"` + strings.Repeat("Z", 10_000) + `"}`}},
			},
		},
		{"role": "tool", "tool_call_id": "c1", "content": []any{
			map[string]any{"type": "text", "text": strings.Repeat("R", 20_000)},
			map[string]any{"type": "image_url", "image_url": map[string]any{"url": "data:image/png;base64,AAAA"}},
		}},
	}
	out := serializeMessages(msgs, 50_000)
	if strings.Contains(out, "secret cot") {
		t.Errorf("reasoning_details leaked into transcript")
	}
	if strings.Contains(out, "data:image/png") || !strings.Contains(out, "[image omitted]") {
		t.Errorf("image not replaced in transcript: %q", out)
	}
	if len(out) > 12_000 {
		t.Errorf("per-item caps did not bound transcript length: %d", len(out))
	}

	// Single oversized line hard-truncated under tight maxBytes.
	single := []map[string]any{{"role": "user", "content": strings.Repeat("X", 5000)}}
	tight := serializeMessages(single, 120)
	if len(tight) > 120 {
		t.Errorf("tight serialize length = %d, want <= 120", len(tight))
	}

	// File ops: merges with prev, moves edited.go out of readOnly into modified.
	prev := CompactionState{ReadFiles: []string{"old_read.go", "edited.go"}, ModifiedFiles: []string{"old_mod.go"}}
	ro, mod := extractFileOps(msgs, prev)
	wantRO := []string{"keep_read.go", "old_read.go"}
	wantMod := []string{"edited.go", "old_mod.go"}
	if !reflect.DeepEqual(ro, wantRO) {
		t.Errorf("readOnly = %v, want %v", ro, wantRO)
	}
	if !reflect.DeepEqual(mod, wantMod) {
		t.Errorf("modified = %v, want %v", mod, wantMod)
	}
}

func TestSessionCheckpointRollbackAndFinalAnswer(t *testing.T) {
	s := &Session{
		Messages: []map[string]any{
			{"role": "system", "content": "sys"},
			{"role": "user", "content": "u1"},
			{"role": "assistant", "content": "a1"},
		},
		LastContextTokens: 123,
		LastUsageMsgCount: 3,
		Compaction: CompactionState{
			Summary:        "sum",
			ReadFiles:      []string{"r1.go"},
			ModifiedFiles:  []string{"m1.go"},
			Count:          1,
			PostCompactLen: 3,
		},
	}
	cp := s.Checkpoint()

	// Mutate backing slices and shrink + reappend (simulating mid-turn compaction + new msg).
	s.Compaction.ReadFiles[0] = "mutated.go"
	s.Compaction.ModifiedFiles[0] = "mutated_mod.go"
	s.Messages = s.Messages[:1]
	s.Messages = append(s.Messages, map[string]any{"role": "user", "content": "replacement"})
	s.Usage.add(Usage{PromptTokens: 50, CompletionTokens: 10})

	// First rollback.
	s.Rollback(cp)
	if len(s.Messages) != 3 || s.Messages[1]["content"] != "u1" || s.Messages[2]["content"] != "a1" {
		t.Fatalf("after rollback 1, messages = %#v", s.Messages)
	}
	if s.Compaction.ReadFiles[0] != "r1.go" || s.Compaction.ModifiedFiles[0] != "m1.go" {
		t.Fatalf("checkpoint did not deep-copy file lists: %+v", s.Compaction)
	}
	if s.Usage.PromptTokens != 50 {
		t.Errorf("Usage should remain cumulative after rollback: %+v", s.Usage)
	}

	// Mutate again and reuse the same checkpoint a second time.
	s.Messages = nil
	s.Compaction.ReadFiles[0] = "mutated2.go"
	s.Rollback(cp)
	if len(s.Messages) != 3 || s.Compaction.ReadFiles[0] != "r1.go" {
		t.Fatalf("checkpoint not reusable: msgs=%d read=%v", len(s.Messages), s.Compaction.ReadFiles)
	}

	// FinalAnswer skips synthetic compaction ack.
	compactedOnly := &Session{Messages: []map[string]any{
		{"role": "system", "content": "sys"},
		{"role": "user", "content": compactionSummaryPrefix + "## Goal\nfoo" + compactionSummarySuffix},
		{"role": "assistant", "content": compactionAckContent},
	}}
	if got := compactedOnly.FinalAnswer(); got != "" {
		t.Errorf("FinalAnswer on compacted-only session = %q, want empty", got)
	}
}

func TestCompactRequestShapeAtomicityAndSkipRules(t *testing.T) {
	// Nil session and nil onSystem are safe.
	ag := &Agent{Endpoint: "http://127.0.0.1:0", APIKey: "k", Model: "m"}
	res, err := ag.Compact(context.Background(), nil, "", nil)
	if err != nil || !res.Skipped {
		t.Fatalf("Compact(nil) = (%+v, %v), want Skipped=true, nil", res, err)
	}

	// Verify request shape: no tools/tool_choice, max_tokens omitted when
	// SummaryMaxTokens==0 even if Agent.MaxTokens>0, Extra forwarded, Model override honored.
	var gotReq map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewDecoder(r.Body).Decode(&gotReq)
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"## Goal\\nSummarized\"}}]}\n\n"+
			"data: {\"choices\":[{\"delta\":{},\"finish_reason\":\"stop\"}],\"usage\":{\"prompt_tokens\":40,\"completion_tokens\":10}}\n\ndata: [DONE]\n\n")
	}))
	defer srv.Close()

	ag = &Agent{
		Endpoint:  srv.URL,
		APIKey:    "k",
		Model:     "main-model",
		MaxTokens: 512, // must NOT be inherited when SummaryMaxTokens == 0
		Extra:     map[string]any{"provider": map[string]any{"order": []string{"Google"}}},
		Compaction: CompactionConfig{
			Model:            "summary-model",
			KeepRecentTokens: 25,
		},
	}
	s := &Session{Messages: []map[string]any{
		{"role": "system", "content": "sys"},
		{"role": "user", "content": strings.Repeat("old user ", 40)},
		{"role": "assistant", "tool_calls": []any{
			map[string]any{"id": "c1", "type": "function", "function": map[string]any{"name": "read", "arguments": `{"path":"old.go"}`}},
		}},
		{"role": "tool", "tool_call_id": "c1", "content": "old body"},
		{"role": "user", "content": "recent question"},
		{"role": "assistant", "tool_calls": []any{
			map[string]any{"id": "c2", "type": "function", "function": map[string]any{"name": "write", "arguments": `{"path":"kept_only.go","content":"x"}`}},
		}},
		{"role": "tool", "tool_call_id": "c2", "content": "ok"},
	}}

	res, err = ag.Compact(context.Background(), s, "focus on old.go", nil)
	if err != nil || res.Skipped {
		t.Fatalf("Compact = (%+v, %v), want success", res, err)
	}
	if gotReq["model"] != "summary-model" {
		t.Errorf("summary model = %v, want summary-model", gotReq["model"])
	}
	if _, has := gotReq["tools"]; has {
		t.Errorf("summary request must omit tools")
	}
	if _, has := gotReq["tool_choice"]; has {
		t.Errorf("summary request must omit tool_choice")
	}
	if _, has := gotReq["max_tokens"]; has {
		t.Errorf("summary request must omit max_tokens when SummaryMaxTokens==0 (even with Agent.MaxTokens>0)")
	}
	if gotReq["provider"] == nil {
		t.Errorf("summary request dropped Extra.provider")
	}
	// Summary must include old.go from compacted msgs, NOT kept_only.go from keptMsgs.
	if !strings.Contains(res.Summary, "old.go") || strings.Contains(res.Summary, "kept_only.go") {
		t.Errorf("file tracking mismatch: %q", res.Summary)
	}
	// kept[0] is "user" -> synthetic assistant ack must be inserted.
	if len(s.Messages) < 4 || !isCompactionSummaryMessage(s.Messages[1]) || !isCompactionAckAt(s.Messages, 2) || s.Messages[3]["role"] != "user" {
		t.Fatalf("unexpected rewritten messages: %#v", s.Messages)
	}
	if s.Usage.PromptTokens != 40 || s.Usage.CompletionTokens != 10 {
		t.Errorf("summary usage not added: %+v", s.Usage)
	}

	// Second /compact with no new messages (even with new instructions) -> Skipped=true, 0 LLM calls.
	gotReq = nil
	res2, err := ag.Compact(context.Background(), s, "new focus", nil)
	if err != nil || !res2.Skipped || res2.TokensBefore != 0 || res2.CompactedMsgs != 0 {
		t.Fatalf("second compact = (%+v, %v), want zero-valued Skipped=true", res2, err)
	}
	if gotReq != nil {
		t.Errorf("skipped compact made an LLM call")
	}

	// SummaryMaxTokens > 0 is sent on the request; summary failure leaves session untouched.
	var gotMaxTokens float64
	failSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req map[string]any
		_ = json.NewDecoder(r.Body).Decode(&req)
		gotMaxTokens, _ = req["max_tokens"].(float64)
		http.Error(w, "bad summary", http.StatusBadRequest)
	}))
	defer failSrv.Close()

	s.Messages = append(s.Messages, map[string]any{"role": "user", "content": "brand new message"})
	beforeLen := len(s.Messages)
	beforeCount := s.Compaction.Count
	ag.Endpoint = failSrv.URL
	ag.Compaction.SummaryMaxTokens = 2048
	if _, err := ag.Compact(context.Background(), s, "", nil); err == nil {
		t.Fatal("expected summary error")
	}
	if gotMaxTokens != 2048 {
		t.Errorf("max_tokens = %v, want 2048", gotMaxTokens)
	}
	if len(s.Messages) != beforeLen || s.Compaction.Count != beforeCount {
		t.Errorf("failed compact mutated session: len=%d (want %d), count=%d (want %d)",
			len(s.Messages), beforeLen, s.Compaction.Count, beforeCount)
	}
}

func TestSplitTurnCompactionMergeAndIterative(t *testing.T) {
	var prompts []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req map[string]any
		_ = json.NewDecoder(r.Body).Decode(&req)
		msgs := req["messages"].([]any)
		prompts = append(prompts, msgs[1].(map[string]any)["content"].(string))
		reply := "## Goal\nHistory summary"
		if strings.Contains(prompts[len(prompts)-1], "split mid-turn") {
			reply = "### Original Request\nMid-turn prefix"
		}
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprintf(w, "data: {\"choices\":[{\"delta\":{\"content\":%q}}]}\n\n"+
			"data: {\"choices\":[{\"delta\":{},\"finish_reason\":\"stop\"}],\"usage\":{\"prompt_tokens\":10,\"completion_tokens\":5}}\n\ndata: [DONE]\n\n", reply)
	}))
	defer srv.Close()

	ag := &Agent{
		Endpoint:   srv.URL,
		APIKey:     "k",
		Model:      "m",
		Compaction: CompactionConfig{KeepRecentTokens: 40},
	}
	s := &Session{Messages: []map[string]any{
		{"role": "system", "content": "sys"},
		{"role": "user", "content": "old turn"},
		{"role": "assistant", "content": "old reply"},
		{"role": "user", "content": "long turn start"},
		{"role": "assistant", "tool_calls": []any{map[string]any{"id": "c1", "type": "function", "function": map[string]any{"name": "read", "arguments": `{"path":"a.go"}`}}}},
		{"role": "tool", "tool_call_id": "c1", "content": strings.Repeat("x", 200)},
		{"role": "assistant", "tool_calls": []any{map[string]any{"id": "c2", "type": "function", "function": map[string]any{"name": "edit", "arguments": `{"path":"b.go"}`}}}},
		{"role": "tool", "tool_call_id": "c2", "content": strings.Repeat("y", 200)},
	}}

	res, err := ag.Compact(context.Background(), s, "keep b.go", nil)
	if err != nil || res.Skipped {
		t.Fatalf("split compact = (%+v, %v)", res, err)
	}
	if len(prompts) != 2 {
		t.Fatalf("split turn with history expected 2 summary calls, got %d", len(prompts))
	}
	if !strings.Contains(prompts[0], "<additional-focus>") || !strings.Contains(prompts[1], "<additional-focus>") {
		t.Errorf("additional focus missing from split-turn calls")
	}
	if !strings.Contains(res.Summary, "## Current Turn Context") || strings.Count(res.Summary, "<read-files>") != 1 {
		t.Errorf("unexpected merged split-turn summary:\n%s", res.Summary)
	}
	// kept[0] is assistant -> NO synthetic ack inserted.
	if isCompactionAckAt(s.Messages, 2) || s.Messages[2]["role"] != "assistant" {
		t.Fatalf("split turn kept assistant should not have synthetic ack: %#v", s.Messages)
	}
	if s.Usage.PromptTokens != 20 {
		t.Errorf("both split-turn calls should add usage: got %+v", s.Usage)
	}

	// Second iterative compaction: passes <previous-summary> and merges file ops.
	prompts = nil
	s.Messages = append(s.Messages,
		map[string]any{"role": "user", "content": "follow up"},
		map[string]any{"role": "assistant", "content": "done"},
	)
	res2, err := ag.Compact(context.Background(), s, "", nil)
	if err != nil || res2.Skipped {
		t.Fatalf("iterative compact = (%+v, %v)", res2, err)
	}
	if len(prompts) == 0 || !strings.Contains(prompts[0], "<previous-summary>") {
		t.Errorf("iterative compact missing <previous-summary>: %v", prompts)
	}
	if !strings.Contains(res2.Summary, "a.go") || !strings.Contains(res2.Summary, "b.go") {
		t.Errorf("iterative compact dropped tracked files:\n%s", res2.Summary)
	}
}

func TestAgentRunProactiveReactiveSilentOverflowAndSlashCompact(t *testing.T) {
	// 1. Proactive mid-turn threshold compaction inside a tool loop.
	t.Run("proactive mid-turn", func(t *testing.T) {
		var reqCount int
		var sawSummary bool
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			reqCount++
			var req map[string]any
			_ = json.NewDecoder(r.Body).Decode(&req)
			w.Header().Set("Content-Type", "text/event-stream")
			// Summarization call has no tools.
			if _, hasTools := req["tools"]; !hasTools {
				sawSummary = true
				fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"## Goal\\nCompacted\"}}]}\n\n"+
					"data: {\"choices\":[{\"delta\":{},\"finish_reason\":\"stop\"}],\"usage\":{\"prompt_tokens\":10,\"completion_tokens\":5}}\n\ndata: [DONE]\n\n")
				return
			}
			msgs := req["messages"].([]any)
			hasTool := false
			for _, m := range msgs {
				if m.(map[string]any)["role"] == "tool" {
					hasTool = true
				}
			}
			if !hasTool {
				fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"tool_calls\":[{\"index\":0,\"id\":\"c1\",\"type\":\"function\",\"function\":{\"name\":\"big\",\"arguments\":\"{}\"}}]}}]}\n\n"+
					"data: {\"choices\":[{\"delta\":{},\"finish_reason\":\"tool_calls\"}],\"usage\":{\"prompt_tokens\":100,\"completion_tokens\":10}}\n\ndata: [DONE]\n\n")
				return
			}
			fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"all done\"}}]}\n\n"+
				"data: {\"choices\":[{\"delta\":{},\"finish_reason\":\"stop\"}],\"usage\":{\"prompt_tokens\":50,\"completion_tokens\":5}}\n\ndata: [DONE]\n\n")
		}))
		defer srv.Close()

		ag := &Agent{
			Endpoint:      srv.URL,
			APIKey:        "k",
			Model:         "m",
			ContextWindow: 400,
			Compaction:    CompactionConfig{ReserveTokens: 50, KeepRecentTokens: 50},
			Tools: []Tool{{
				Name:    "big",
				Handler: func(ctx context.Context, args map[string]any) (string, error) { return strings.Repeat("B", 2000), nil },
			}},
		}
		s := NewSession()
		// Seed a prior turn so there's history before the big tool turn.
		s.Messages = []map[string]any{
			{"role": "system", "content": "sys"},
			{"role": "user", "content": "earlier"},
			{"role": "assistant", "content": "earlier reply"},
		}
		if err := ag.Run(context.Background(), s, "run big tool", nil, nil, nil, nil, nil); err != nil {
			t.Fatalf("Run failed: %v", err)
		}
		if !sawSummary || s.Compaction.Count != 1 {
			t.Fatalf("expected proactive mid-turn compaction: sawSummary=%v count=%d reqCount=%d", sawSummary, s.Compaction.Count, reqCount)
		}
	})

	// 2. Reactive 400 overflow -> compact -> retry succeeds, no double compaction.
	t.Run("reactive 400 overflow no double compact", func(t *testing.T) {
		var mainCalls, summaryCalls int
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var req map[string]any
			_ = json.NewDecoder(r.Body).Decode(&req)
			if _, hasTools := req["tools"]; !hasTools {
				summaryCalls++
				w.Header().Set("Content-Type", "text/event-stream")
				fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"## Goal\\nRecovered\"}}]}\n\n"+
					"data: {\"choices\":[{\"delta\":{},\"finish_reason\":\"stop\"}],\"usage\":{\"prompt_tokens\":10,\"completion_tokens\":5}}\n\ndata: [DONE]\n\n")
				return
			}
			mainCalls++
			if mainCalls == 1 {
				http.Error(w, `{"error":{"message":"prompt is too long"}}`, http.StatusBadRequest)
				return
			}
			w.Header().Set("Content-Type", "text/event-stream")
			fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"recovered ok\"}}]}\n\n"+
				"data: {\"choices\":[{\"delta\":{},\"finish_reason\":\"stop\"}],\"usage\":{\"prompt_tokens\":30,\"completion_tokens\":4}}\n\ndata: [DONE]\n\n")
		}))
		defer srv.Close()

		ag := &Agent{
			Endpoint:      srv.URL,
			APIKey:        "k",
			Model:         "m",
			ContextWindow: 1000, // threshold 750; seed below threshold so proactive doesn't fire first
			Compaction:    CompactionConfig{KeepRecentTokens: 100},
		}
		s := &Session{Messages: []map[string]any{
			{"role": "system", "content": "sys"},
			{"role": "user", "content": strings.Repeat("a", 400)},
			{"role": "assistant", "content": strings.Repeat("b", 400)},
		}}
		if err := ag.Run(context.Background(), s, "next", nil, nil, nil, nil, nil); err != nil {
			t.Fatalf("Run failed: %v", err)
		}
		if mainCalls != 2 || summaryCalls != 1 {
			t.Errorf("mainCalls=%d summaryCalls=%d, want 2 and 1", mainCalls, summaryCalls)
		}
		if s.FinalAnswer() != "recovered ok" {
			t.Errorf("FinalAnswer = %q, want recovered ok", s.FinalAnswer())
		}
	})

	// 3. Silent overflow -> compact -> retry succeeds without triggering empty-reply nudge.
	t.Run("silent overflow no nudge", func(t *testing.T) {
		var mainCalls, summaryCalls int
		var notices []string
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var req map[string]any
			_ = json.NewDecoder(r.Body).Decode(&req)
			w.Header().Set("Content-Type", "text/event-stream")
			if _, hasTools := req["tools"]; !hasTools {
				summaryCalls++
				fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"## Goal\\nSilent recovered\"}}]}\n\n"+
					"data: {\"choices\":[{\"delta\":{},\"finish_reason\":\"stop\"}],\"usage\":{\"prompt_tokens\":10,\"completion_tokens\":5}}\n\ndata: [DONE]\n\n")
				return
			}
			mainCalls++
			if mainCalls == 1 {
				fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{},\"finish_reason\":\"length\"}],\"usage\":{\"prompt_tokens\":1000,\"completion_tokens\":0}}\n\ndata: [DONE]\n\n")
				return
			}
			fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"after silent\"}}]}\n\n"+
				"data: {\"choices\":[{\"delta\":{},\"finish_reason\":\"stop\"}],\"usage\":{\"prompt_tokens\":50,\"completion_tokens\":5}}\n\ndata: [DONE]\n\n")
		}))
		defer srv.Close()

		ag := &Agent{Endpoint: srv.URL, APIKey: "k", Model: "m", ContextWindow: 1000, Compaction: CompactionConfig{KeepRecentTokens: 100}}
		s := &Session{Messages: []map[string]any{
			{"role": "system", "content": "sys"},
			{"role": "user", "content": strings.Repeat("a", 300)},
			{"role": "assistant", "content": strings.Repeat("b", 300)},
		}}
		err := ag.Run(context.Background(), s, "go", nil, nil, func(n string) { notices = append(notices, n) }, nil, nil)
		if err != nil {
			t.Fatalf("silent overflow Run failed: %v", err)
		}
		if mainCalls != 2 || summaryCalls != 1 {
			t.Errorf("mainCalls=%d summaryCalls=%d, want 2 and 1", mainCalls, summaryCalls)
		}
		for _, n := range notices {
			if strings.Contains(n, "nudging") {
				t.Errorf("empty-reply nudge fired during silent overflow: %v", notices)
			}
		}
	})

	// 4. Mid-stream failure after tokens streamed must NOT trigger reactive compaction.
	t.Run("mid-stream failure does not retry overflow", func(t *testing.T) {
		var calls int
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			calls++
			w.Header().Set("Content-Type", "text/event-stream")
			hj, ok := w.(http.Hijacker)
			if !ok {
				return
			}
			conn, buf, err := hj.Hijack()
			if err != nil {
				return
			}
			_, _ = buf.WriteString("HTTP/1.1 200 OK\r\nContent-Type: text/event-stream\r\nTransfer-Encoding: chunked\r\n\r\n")
			chunk := "data: {\"choices\":[{\"delta\":{\"content\":\"partial\"}}]}\n\n"
			_, _ = fmt.Fprintf(buf, "%x\r\n%s\r\n", len(chunk), chunk)
			_ = buf.Flush()
			// Abrupt close mid-chunked-stream triggers stream read error after streamed==true.
			_ = conn.Close()
		}))
		defer srv.Close()

		ag := &Agent{Endpoint: srv.URL, APIKey: "k", Model: "m", ContextWindow: 1000}
		s := &Session{Messages: []map[string]any{
			{"role": "user", "content": "old"},
			{"role": "assistant", "content": "old reply"},
		}}
		if err := ag.Run(context.Background(), s, "hi", nil, func(string) {}, nil, nil, nil); err == nil {
			t.Fatal("expected stream read error")
		}
		if calls != 1 {
			t.Errorf("calls = %d, want 1 (must not compact/retry after partial output)", calls)
		}
	})

	// 5. Impossible-to-shrink single oversized message terminates after 1 attempt with 0 summary calls.
	t.Run("impossible to shrink terminates", func(t *testing.T) {
		var calls int
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			calls++
			http.Error(w, "maximum context length exceeded", http.StatusBadRequest)
		}))
		defer srv.Close()

		ag := &Agent{Endpoint: srv.URL, APIKey: "k", Model: "m", ContextWindow: 100000}
		s := NewSession()
		err := ag.Run(context.Background(), s, strings.Repeat("huge ", 1000), nil, nil, nil, nil, nil)
		if err == nil {
			t.Fatal("expected overflow error")
		}
		if calls != 1 {
			t.Errorf("calls = %d, want 1 (0 summarization calls when nothing can be cut)", calls)
		}
	})

	// 6. /compact short-circuit, disabled flag, and non-matching paths.
	t.Run("slash compact short-circuit and disabled", func(t *testing.T) {
		var hits int
		var lastPrompt string
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			hits++
			var req map[string]any
			_ = json.NewDecoder(r.Body).Decode(&req)
			msgs := req["messages"].([]any)
			lastPrompt, _ = msgs[len(msgs)-1].(map[string]any)["content"].(string)
			w.Header().Set("Content-Type", "text/event-stream")
			fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"## Goal\\nManual\"}}]}\n\n"+
				"data: {\"choices\":[{\"delta\":{},\"finish_reason\":\"stop\"}],\"usage\":{\"prompt_tokens\":10,\"completion_tokens\":5}}\n\ndata: [DONE]\n\n")
		}))
		defer srv.Close()

		// Disabled: emits notice, makes 0 LLM calls, does not add user message.
		var notices []string
		disabled := &Agent{Endpoint: srv.URL, APIKey: "k", Model: "m", Compaction: CompactionConfig{Enabled: boolPtr(false)}}
		s := &Session{Messages: []map[string]any{{"role": "user", "content": "hi"}, {"role": "assistant", "content": "yo"}}}
		if err := disabled.Run(context.Background(), s, "/compact", nil, nil, func(n string) { notices = append(notices, n) }, nil, nil); err != nil {
			t.Fatalf("disabled /compact failed: %v", err)
		}
		if hits != 0 || len(s.Messages) != 2 || !contains(notices, "compaction is disabled") {
			t.Errorf("disabled /compact: hits=%d msgs=%d notices=%v", hits, len(s.Messages), notices)
		}

		// Enabled: short-circuits, does not append "/compact ..." as a user message.
		enabled := &Agent{Endpoint: srv.URL, APIKey: "k", Model: "m"}
		if err := enabled.Run(context.Background(), s, "/compact focus on auth", nil, nil, nil, nil, nil); err != nil {
			t.Fatalf("enabled /compact failed: %v", err)
		}
		if hits != 1 || !strings.Contains(lastPrompt, "focus on auth") {
			t.Errorf("hits=%d lastPrompt=%q", hits, lastPrompt)
		}
		for _, m := range s.Messages {
			if c, _ := m["content"].(string); strings.HasPrefix(c, "/compact") {
				t.Errorf("/compact message leaked into session history: %q", c)
			}
		}

		// Non-command "/compact/file.go" passes through as a normal user prompt.
		if err := enabled.Run(context.Background(), s, "/compact/file.go", nil, nil, nil, nil, nil); err != nil {
			t.Fatalf("path prompt failed: %v", err)
		}
		if hits != 2 || lastPrompt != "/compact/file.go" {
			t.Errorf("path prompt did not pass through: hits=%d lastPrompt=%q", hits, lastPrompt)
		}
	})
}

// ---------------------------------------------------------------------------
// Opt-in live API compaction test.
//
// Skipped during normal `go test ./...`. Run against a real endpoint with:
//
//	NEMO_LIVE_CONFIG=~/.nemo/config.json go test -v -run TestLiveCompaction .
//
// NEMO_LIVE_CONFIG accepts either a path to a JSON config file or inline JSON
// (matching cmd/nemo's -config flag; both "endpoint" and "base_url" work).
// ---------------------------------------------------------------------------

type liveTestConfig struct {
	Endpoint      string            `json:"endpoint"`
	BaseURL       string            `json:"base_url"`
	APIKey        string            `json:"api_key"`
	Model         string            `json:"model"`
	Temperature   *float64          `json:"temperature"`
	MaxTokens     int               `json:"max_tokens"`
	ContextWindow int               `json:"context_window"`
	Compaction    CompactionConfig  `json:"compaction"`
	SystemPrompt  string            `json:"system_prompt"`
	Extra         map[string]any    `json:"extra"`
	Headers       map[string]string `json:"headers"`
}

func loadLiveTestConfig(t *testing.T) liveTestConfig {
	t.Helper()
	raw := strings.TrimSpace(os.Getenv("NEMO_LIVE_CONFIG"))
	if raw == "" {
		t.Skip("set NEMO_LIVE_CONFIG=<path-or-json> to run live compaction tests")
	}

	var data []byte
	if strings.HasPrefix(raw, "{") {
		data = []byte(raw)
	} else {
		path := raw
		if strings.HasPrefix(path, "~/") {
			if home, err := os.UserHomeDir(); err == nil {
				path = filepath.Join(home, path[2:])
			}
		}
		b, err := os.ReadFile(path)
		if err != nil {
			t.Fatalf("read NEMO_LIVE_CONFIG %s: %v", path, err)
		}
		data = b
	}

	var cfg liveTestConfig
	if err := json.Unmarshal(data, &cfg); err != nil {
		t.Fatalf("parse NEMO_LIVE_CONFIG JSON: %v", err)
	}
	if err := ValidateExtra(&Agent{Extra: cfg.Extra}); err != nil {
		t.Fatalf("invalid NEMO_LIVE_CONFIG extra: %v", err)
	}
	if err := ValidateHeaders(&Agent{Headers: cfg.Headers}); err != nil {
		t.Fatalf("invalid NEMO_LIVE_CONFIG headers: %v", err)
	}
	if cfg.Endpoint == "" {
		cfg.Endpoint = cfg.BaseURL
	}
	cfg.Endpoint = strings.TrimRight(cfg.Endpoint, "/")
	if cfg.Endpoint == "" {
		t.Fatal("NEMO_LIVE_CONFIG needs base_url or endpoint")
	}
	if !strings.HasSuffix(cfg.Endpoint, "/chat/completions") && !strings.HasSuffix(cfg.Endpoint, "/completions") {
		cfg.Endpoint += "/chat/completions"
	}
	if cfg.Model == "" {
		t.Fatal("NEMO_LIVE_CONFIG needs model")
	}
	return cfg
}

func TestLiveCompaction(t *testing.T) {
	cfg := loadLiveTestConfig(t)

	newAgent := func(window int, comp CompactionConfig, tools ...Tool) *Agent {
		if len(tools) == 0 {
			tools = []Tool{NewReadTool(nil)}
		}
		return &Agent{
			Name:              "live-test",
			Endpoint:          cfg.Endpoint,
			APIKey:            cfg.APIKey,
			Model:             cfg.Model,
			Tools:             tools,
			Extra:             cfg.Extra,
			Headers:           cfg.Headers,
			Temperature:       cfg.Temperature,
			MaxTokens:         cfg.MaxTokens,
			MaxToolIterations: 10,
			ContextWindow:     window,
			Compaction:        comp,
			SystemPrompt:      ResolveSystemPrompt(cfg.SystemPrompt),
		}
	}

	hasFileBase := func(paths []string, base string) bool {
		for _, p := range paths {
			if filepath.Base(p) == base {
				return true
			}
		}
		return false
	}

	t.Run("manual_compact_and_recall", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
		defer cancel()

		ag := newAgent(cfg.ContextWindow, cfg.Compaction)
		s := NewSession()
		logSys := func(msg string) { t.Logf("[system] %s", msg) }

		// Turn 1: read go.mod and establish a concrete constraint to preserve.
		if err := ag.Run(ctx, s,
			"Use the read tool to read go.mod. Remember this exact constraint token: NEVER_TOUCH_DOCKERFILE. Reply in one short sentence.",
			nil, nil, logSys, nil, nil); err != nil {
			t.Fatalf("turn 1 failed: %v", err)
		}
		t.Logf("turn 1 answer: %s (usage: %s)", s.FinalAnswer(), s.Usage)

		// Turn 2: manual /compact via Agent.Run short-circuit.
		var compactNotices []string
		if err := ag.Run(ctx, s, "/compact focus on the constraint token and files read",
			nil, nil, func(msg string) {
				t.Logf("[system] %s", msg)
				compactNotices = append(compactNotices, msg)
			}, nil, nil); err != nil {
			t.Fatalf("/compact failed: %v", err)
		}
		if s.Compaction.Count != 1 {
			t.Fatalf("Compaction.Count = %d, want 1 (notices: %v)", s.Compaction.Count, compactNotices)
		}
		if !hasFileBase(s.Compaction.ReadFiles, "go.mod") {
			t.Errorf("ReadFiles = %v, want go.mod tracked", s.Compaction.ReadFiles)
		}
		if ans := s.FinalAnswer(); ans != "" {
			t.Errorf("FinalAnswer after full /compact = %q, want empty (synthetic ack must be skipped)", ans)
		}
		t.Logf("compacted summary:\n%s", s.Compaction.Summary)

		// Turn 3: immediate repeat /compact must be a no-op.
		var repeatNotices []string
		usageBeforeRepeat := s.Usage
		if err := ag.Run(ctx, s, "/compact", nil, nil, func(msg string) {
			t.Logf("[system] %s", msg)
			repeatNotices = append(repeatNotices, msg)
		}, nil, nil); err != nil {
			t.Fatalf("repeat /compact failed: %v", err)
		}
		if s.Compaction.Count != 1 || s.Usage != usageBeforeRepeat || !contains(repeatNotices, "nothing to compact") {
			t.Errorf("repeat /compact should skip: count=%d notices=%v", s.Compaction.Count, repeatNotices)
		}

		// Turn 4: follow-up turn confirms provider accepts compacted history and retains context.
		if err := ag.Run(ctx, s,
			"Without calling any tools, state the exact constraint token I gave you and the file we read.",
			nil, nil, logSys, nil, nil); err != nil {
			t.Fatalf("post-compact follow-up failed: %v", err)
		}
		ans := s.FinalAnswer()
		t.Logf("post-compact answer: %s (total usage: %s)", ans, s.Usage)
		if !strings.Contains(ans, "NEVER_TOUCH_DOCKERFILE") {
			t.Errorf("post-compact answer lost constraint token: %q", ans)
		}
		if !strings.Contains(ans, "go.mod") {
			t.Errorf("post-compact answer lost file path go.mod: %q", ans)
		}
	})

	t.Run("proactive_mid_turn_compaction", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
		defer cancel()

		// Tiny context_window (8192 -> reserve 2048, threshold 6144, keep 3072)
		// triggers proactive mid-turn compaction on a few read calls without
		// spending 1M tokens.
		ag := newAgent(8192, cfg.Compaction)
		s := NewSession()
		var notices []string
		logSys := func(msg string) {
			t.Logf("[system] %s", msg)
			notices = append(notices, msg)
		}

		// Seed a short initial exchange so there is prior turn history too.
		if err := ag.Run(ctx, s, "Say OK.", nil, nil, logSys, nil, nil); err != nil {
			t.Fatalf("seed turn failed: %v", err)
		}

		err := ag.Run(ctx, s,
			"Read nemo.go lines 1-350 (offset=1, limit=350) and lines 351-700 (offset=351, limit=350), "+
				"then in one brief sentence name two constants defined in those lines.",
			nil, nil, logSys,
			func(id, name, args string) { t.Logf("[tool start] %s %s %s", id, name, args) },
			func(id, name, args string, ok bool, detail string) {
				t.Logf("[tool end] %s %s ok=%v (%d bytes)", id, name, ok, len(detail))
			},
		)
		if err != nil {
			t.Fatalf("proactive mid-turn run failed: %v", err)
		}
		if s.Compaction.Count < 1 {
			t.Fatalf("expected proactive mid-turn compaction (window=8192), got Compaction.Count=%d (notices: %v)",
				s.Compaction.Count, notices)
		}
		if strings.TrimSpace(s.FinalAnswer()) == "" {
			t.Errorf("empty FinalAnswer after proactive mid-turn compaction")
		}
		t.Logf("proactive answer: %s (compactions=%d, total usage: %s)", s.FinalAnswer(), s.Compaction.Count, s.Usage)
	})

	t.Run("iterative_compaction_and_file_promotion", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
		defer cancel()

		notePath := filepath.Join(t.TempDir(), "note.txt")
		if err := os.WriteFile(notePath, []byte("status: draft\nowner: nemo\n"), 0o644); err != nil {
			t.Fatal(err)
		}

		ag := newAgent(cfg.ContextWindow, cfg.Compaction, NewReadTool(nil), NewEditTool())
		s := NewSession()
		logSys := func(msg string) { t.Logf("[system] %s", msg) }

		// Turn 1: read note.txt and plant ALPHA_CONSTRAINT.
		if err := ag.Run(ctx, s,
			fmt.Sprintf("Use the read tool to read %s. Remember this exact constraint token: ALPHA_CONSTRAINT. Reply in one short sentence.", notePath),
			nil, nil, logSys, nil, nil); err != nil {
			t.Fatalf("turn 1 failed: %v", err)
		}

		// Compaction #1: note.txt tracked in ReadFiles only.
		if err := ag.Run(ctx, s, "/compact preserve ALPHA_CONSTRAINT and tracked files", nil, nil, logSys, nil, nil); err != nil {
			t.Fatalf("compaction #1 failed: %v", err)
		}
		if s.Compaction.Count != 1 {
			t.Fatalf("Compaction.Count = %d, want 1", s.Compaction.Count)
		}
		if !hasFileBase(s.Compaction.ReadFiles, "note.txt") || hasFileBase(s.Compaction.ModifiedFiles, "note.txt") {
			t.Fatalf("after compaction #1: ReadFiles=%v ModifiedFiles=%v, want note.txt in ReadFiles only",
				s.Compaction.ReadFiles, s.Compaction.ModifiedFiles)
		}

		// Turn 2: edit note.txt and plant BETA_CONSTRAINT.
		if err := ag.Run(ctx, s,
			fmt.Sprintf("Use the edit tool on %s to replace \"status: draft\" with \"status: ready\". Also remember this exact constraint token: BETA_CONSTRAINT. Reply in one short sentence.", notePath),
			nil, nil, logSys, nil, nil); err != nil {
			t.Fatalf("turn 2 failed: %v", err)
		}
		disk, err := os.ReadFile(notePath)
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(string(disk), "status: ready") {
			t.Fatalf("note.txt on disk = %q, want status: ready", string(disk))
		}

		// Compaction #2 (iterative update via <previous-summary>): note.txt promoted to ModifiedFiles.
		if err := ag.Run(ctx, s, "/compact preserve both ALPHA_CONSTRAINT and BETA_CONSTRAINT and file edits", nil, nil, logSys, nil, nil); err != nil {
			t.Fatalf("compaction #2 failed: %v", err)
		}
		if s.Compaction.Count != 2 {
			t.Fatalf("Compaction.Count = %d, want 2", s.Compaction.Count)
		}
		if hasFileBase(s.Compaction.ReadFiles, "note.txt") || !hasFileBase(s.Compaction.ModifiedFiles, "note.txt") {
			t.Errorf("after compaction #2: ReadFiles=%v ModifiedFiles=%v, want note.txt promoted to ModifiedFiles",
				s.Compaction.ReadFiles, s.Compaction.ModifiedFiles)
		}
		t.Logf("iterative summary:\n%s", s.Compaction.Summary)

		// Turn 3: recall both constraints across two compactions.
		if err := ag.Run(ctx, s,
			"Without calling any tools, list both exact constraint tokens I gave you in this session.",
			nil, nil, logSys, nil, nil); err != nil {
			t.Fatalf("turn 3 failed: %v", err)
		}
		ans := s.FinalAnswer()
		t.Logf("iterative recall answer: %s (total usage: %s)", ans, s.Usage)
		if !strings.Contains(ans, "ALPHA_CONSTRAINT") || !strings.Contains(ans, "BETA_CONSTRAINT") {
			t.Errorf("answer lost one of the constraints: %q", ans)
		}
	})

	t.Run("proactive_clean_boundary_with_kept_recent", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
		defer cancel()

		// Window 8192 -> reserve 2048, threshold 6144; KeepRecentTokens 2500 (< maxKeep 3072).
		// Turn 1 reads ~3.5-4.5k tokens (< 6144); Turn 2 adds ~450 tokens (< 6144);
		// Turn 3 adds ~2300 tokens (> 6144), so the backward walk (2300 + ~50 + 450 >= 2500)
		// cuts cleanly at Turn 2's user message, inserting the synthetic ack and keeping
		// Turn 2 verbatim while summarizing Turn 1.
		comp := cfg.Compaction
		comp.ReserveTokens = 2048
		comp.KeepRecentTokens = 2500
		ag := newAgent(8192, comp)
		s := NewSession()
		logSys := func(msg string) { t.Logf("[system] %s", msg) }

		if err := ag.Run(ctx, s,
			"Use the read tool to read nemo.go lines 1-350 (offset=1, limit=350) and remember older token OLD_EPOCH_TOKEN. Reply in one short sentence.",
			nil, nil, logSys, nil, nil); err != nil {
			t.Fatalf("turn 1 failed: %v", err)
		}
		if s.Compaction.Count != 0 {
			t.Fatalf("unexpected compaction during turn 1: count=%d", s.Compaction.Count)
		}

		// Turn 2: ~1800 bytes (~450 tokens), kept verbatim after proactive compaction in turn 3.
		turn2Prompt := "Remember recent token RECENT_TOKEN_42. Reply with just OK.\n" +
			strings.Repeat("Background note for turn two keeping context around four hundred tokens. ", 24)
		if err := ag.Run(ctx, s, turn2Prompt, nil, nil, logSys, nil, nil); err != nil {
			t.Fatalf("turn 2 failed: %v", err)
		}
		if s.Compaction.Count != 0 {
			t.Fatalf("unexpected compaction during turn 2: count=%d", s.Compaction.Count)
		}

		// Turn 3: ~9200 bytes (~2300 tokens) crosses threshold 6144 before Turn 3's LLM call.
		turn3Prompt := "Without calling any tools, reply with both exact tokens I gave you: the older one and the recent one.\n" +
			strings.Repeat("Padding sentence to push prompt past the small 6144-token test threshold cleanly. ", 110)
		if err := ag.Run(ctx, s, turn3Prompt, nil, nil, logSys, nil, nil); err != nil {
			t.Fatalf("turn 3 failed: %v", err)
		}
		if s.Compaction.Count < 1 {
			t.Fatalf("expected proactive clean-boundary compaction in turn 3, got count=%d", s.Compaction.Count)
		}
		// Clean user boundary must have [system, summary(user), ack(assistant), kept(user)...].
		if len(s.Messages) < 5 || !isCompactionSummaryMessage(s.Messages[1]) || !isCompactionAckAt(s.Messages, 2) || s.Messages[3]["role"] != "user" {
			t.Errorf("expected clean user boundary with synthetic ack; roles=%v", messageRoles(s.Messages))
		}
		// Turn 2's user message must remain verbatim in kept messages.
		keptTurn2 := false
		for _, m := range s.Messages[3:] {
			if c, _ := m["content"].(string); m["role"] == "user" && strings.Contains(c, "RECENT_TOKEN_42") {
				keptTurn2 = true
				break
			}
		}
		if !keptTurn2 {
			t.Errorf("expected Turn 2 (RECENT_TOKEN_42) kept verbatim after clean-boundary compaction")
		}
		ans := s.FinalAnswer()
		t.Logf("clean-boundary answer: %s (compactions=%d, roles=%v, usage: %s)", ans, s.Compaction.Count, messageRoles(s.Messages), s.Usage)
		if !strings.Contains(ans, "OLD_EPOCH_TOKEN") || !strings.Contains(ans, "RECENT_TOKEN_42") {
			t.Errorf("answer lost one of the tokens: %q", ans)
		}
	})

	t.Run("mid_turn_compaction_cancel_rollback_and_continue", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
		defer cancel()

		ag := newAgent(8192, cfg.Compaction)
		s := NewSession()
		logSys := func(msg string) { t.Logf("[system] %s", msg) }

		// Turn 1: seed a small valid session with a token to verify post-rollback continuity.
		if err := ag.Run(ctx, s,
			"Remember token ROLLBACK_SURVIVED and reply with just OK.",
			nil, nil, logSys, nil, nil); err != nil {
			t.Fatalf("seed turn failed: %v", err)
		}
		cp := s.Checkpoint()
		preLen := len(s.Messages)

		// Turn 2: trigger mid-turn compaction, then cancel synchronously from onSystem
		// right after compaction completes (before the post-compaction LLM call starts).
		turnCtx, cancelTurn := context.WithCancel(ctx)
		defer cancelTurn()
		compacted := false
		err := ag.Run(turnCtx, s,
			"Read nemo.go lines 1-350 (offset=1, limit=350) and lines 351-700 (offset=351, limit=350), then name two constants.",
			nil, nil, func(msg string) {
				t.Logf("[system] %s", msg)
				if strings.HasPrefix(msg, "compacted ") {
					compacted = true
					cancelTurn()
				}
			}, nil, nil)
		if !compacted {
			t.Fatalf("expected mid-turn compaction notice before cancel; err=%v", err)
		}
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("expected context.Canceled after cancel in onSystem, got %v", err)
		}

		// Roll back to pre-turn checkpoint and verify clean restoration.
		s.Rollback(cp)
		if len(s.Messages) != preLen || s.Compaction.Count != 0 {
			t.Fatalf("rollback did not restore pre-turn state: len=%d (want %d) count=%d",
				len(s.Messages), preLen, s.Compaction.Count)
		}

		// Turn 3: verify the rolled-back session is accepted cleanly by the live provider.
		if err := ag.Run(ctx, s,
			"Without calling any tools, repeat the exact token I asked you to remember.",
			nil, nil, logSys, nil, nil); err != nil {
			t.Fatalf("post-rollback turn failed: %v", err)
		}
		ans := s.FinalAnswer()
		t.Logf("post-rollback answer: %s (total usage: %s)", ans, s.Usage)
		if !strings.Contains(ans, "ROLLBACK_SURVIVED") {
			t.Errorf("post-rollback answer lost token: %q", ans)
		}
	})
}

func messageRoles(msgs []map[string]any) []string {
	out := make([]string, len(msgs))
	for i, m := range msgs {
		out[i], _ = m["role"].(string)
	}
	return out
}
