package nemo

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// ===========================================================================
// 1. NewFetchTool & checkRedirect
// ===========================================================================

func TestCheckRedirectDirect(t *testing.T) {
	reqHTTP, _ := http.NewRequest("GET", "http://example.com/a", nil)
	reqHTTPS, _ := http.NewRequest("GET", "https://example.com/a", nil)
	reqFile, _ := http.NewRequest("GET", "file:///etc/passwd", nil)
	reqFTP, _ := http.NewRequest("GET", "ftp://example.com/a", nil)

	if err := checkRedirect(reqHTTP, make([]*http.Request, maxRedirects-1)); err != nil {
		t.Errorf("9 hops http = %v, want nil", err)
	}
	if err := checkRedirect(reqHTTPS, make([]*http.Request, 1)); err != nil {
		t.Errorf("https hop = %v, want nil", err)
	}
	if err := checkRedirect(reqHTTP, make([]*http.Request, maxRedirects)); err == nil || !strings.Contains(err.Error(), "stopped after 10 redirects") {
		t.Errorf("10 hops = %v, want stopped after 10 redirects", err)
	}
	if err := checkRedirect(reqFile, make([]*http.Request, 1)); err == nil || !strings.Contains(err.Error(), `blocked redirect to scheme "file"`) {
		t.Errorf("file redirect = %v, want blocked redirect", err)
	}
	if err := checkRedirect(reqFTP, make([]*http.Request, 1)); err == nil || !strings.Contains(err.Error(), `blocked redirect to scheme "ftp"`) {
		t.Errorf("ftp redirect = %v, want blocked redirect", err)
	}
}

func TestFetchToolValidationAndSchemes(t *testing.T) {
	tool := NewFetchTool()
	if tool.Mutating {
		t.Error("fetch tool should not be mutating")
	}

	// Missing / empty / non-string URL.
	for _, args := range []map[string]any{
		{},
		{"url": ""},
		{"url": 123},
	} {
		if _, err := callTool(t, tool, args); err == nil || !strings.Contains(err.Error(), "url is required") {
			t.Errorf("args %v: err = %v, want url is required", args, err)
		}
	}

	// Invalid URL syntax.
	if _, err := callTool(t, tool, map[string]any{"url": "http://[::1"}); err == nil || !strings.Contains(err.Error(), "invalid url") {
		t.Errorf("invalid url: err = %v, want invalid url", err)
	}

	// Disallowed schemes.
	for _, raw := range []string{"file:///etc/passwd", "ftp://example.com/file", "javascript:alert(1)"} {
		if _, err := callTool(t, tool, map[string]any{"url": raw}); err == nil || !strings.Contains(err.Error(), "not allowed") {
			t.Errorf("scheme %q: err = %v, want not allowed", raw, err)
		}
	}

	// Invalid HTTP method.
	if _, err := callTool(t, tool, map[string]any{"url": "http://127.0.0.1:1", "method": "BAD METHOD"}); err == nil {
		t.Errorf("invalid method: expected error")
	}
}

func TestFetchToolRedirects(t *testing.T) {
	tool := NewFetchTool()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/to-file":
			w.Header().Set("Location", "file:///etc/passwd")
			w.WriteHeader(http.StatusFound)
		case strings.HasPrefix(r.URL.Path, "/hop/"):
			n, _ := strconv.Atoi(strings.TrimPrefix(r.URL.Path, "/hop/"))
			if n > 0 {
				http.Redirect(w, r, fmt.Sprintf("/hop/%d", n-1), http.StatusFound)
				return
			}
			fmt.Fprint(w, "reached-end")
		}
	}))
	defer srv.Close()

	// Redirect to file:// blocked.
	if _, err := callTool(t, tool, map[string]any{"url": srv.URL + "/to-file"}); err == nil || !strings.Contains(err.Error(), "blocked redirect") {
		t.Errorf("redirect to file:// = %v, want blocked redirect", err)
	}

	// 9 redirects succeed (10 requests total: via lengths 1..9).
	out, err := callTool(t, tool, map[string]any{"url": srv.URL + "/hop/9"})
	if err != nil || out != "reached-end" {
		t.Errorf("9 redirects = (%q, %v), want (reached-end, nil)", out, err)
	}

	// 10 redirects fail on the 10th redirect hop.
	if _, err := callTool(t, tool, map[string]any{"url": srv.URL + "/hop/10"}); err == nil || !strings.Contains(err.Error(), "stopped after 10 redirects") {
		t.Errorf("10 redirects = %v, want stopped after 10 redirects", err)
	}
}

func TestFetchToolMethodBodyHeadersAndNon2xx(t *testing.T) {
	tool := NewFetchTool()

	var gotMethod, gotBody, gotUA, gotCustom string
	var gotHeaderKeys []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/echo":
			gotMethod = r.Method
			b, _ := io.ReadAll(r.Body)
			gotBody = string(b)
			gotUA = r.Header.Get("User-Agent")
			gotCustom = r.Header.Get("X-Custom")
			gotHeaderKeys = nil
			for k := range r.Header {
				gotHeaderKeys = append(gotHeaderKeys, k)
			}
			fmt.Fprint(w, "ok-echo")
		case "/notfound":
			w.WriteHeader(http.StatusNotFound)
			fmt.Fprint(w, "custom 404 body")
		}
	}))
	defer srv.Close()

	// Default User-Agent, lowercase method normalized to POST, body, custom & non-string headers.
	out, err := callTool(t, tool, map[string]any{
		"url":    srv.URL + "/echo",
		"method": "post",
		"body":   "hello-body",
		"headers": map[string]any{
			"X-Custom":  "val1",
			"X-Ignored": 42, // non-string ignored
		},
	})
	if err != nil || out != "ok-echo" {
		t.Fatalf("post echo = (%q, %v), want (ok-echo, nil)", out, err)
	}
	if gotMethod != "POST" || gotBody != "hello-body" || gotCustom != "val1" {
		t.Errorf("got method=%q body=%q custom=%q", gotMethod, gotBody, gotCustom)
	}
	if !strings.Contains(gotUA, "Mozilla/5.0") {
		t.Errorf("default UA = %q, want Mozilla/5.0...", gotUA)
	}
	if contains(gotHeaderKeys, "X-Ignored") {
		t.Errorf("non-string header X-Ignored should not be sent")
	}

	// Override User-Agent header.
	_, err = callTool(t, tool, map[string]any{
		"url":     srv.URL + "/echo",
		"headers": map[string]any{"User-Agent": "CustomBot/1.0"},
	})
	if err != nil || gotUA != "CustomBot/1.0" {
		t.Errorf("override UA = (%q, %v), want CustomBot/1.0", gotUA, err)
	}

	// Non-2xx returns body with nil error.
	out, err = callTool(t, tool, map[string]any{"url": srv.URL + "/notfound"})
	if err != nil || out != "custom 404 body" {
		t.Errorf("non-2xx = (%q, %v), want (custom 404 body, nil)", out, err)
	}
}

func TestFetchToolTruncationReadableAndCancel(t *testing.T) {
	tool := NewFetchTool()

	bigPayload := bytes.Repeat([]byte("a"), int(maxToolResponseBytes)+100)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/exact":
			fmt.Fprint(w, "12345")
		case "/over":
			fmt.Fprint(w, "123456")
		case "/utf8":
			// "ab" (2 bytes) + "é" (2 bytes: c3 a9) + "z" (1 byte) = 5 bytes
			fmt.Fprint(w, "abéz")
		case "/big":
			w.Write(bigPayload)
		case "/html":
			fmt.Fprint(w, "<html><head><style>body{color:red;\n}</style><script>var x=1;\nvar y=2;</script></head><body><h1>Hello</h1><p>World</p></body></html>")
		case "/hang":
			select {
			case <-r.Context().Done():
			case <-time.After(2 * time.Second):
			}
		}
	}))
	defer srv.Close()

	// Exact boundary len == maxBytes -> no truncation marker.
	out, err := callTool(t, tool, map[string]any{"url": srv.URL + "/exact", "max_bytes": float64(5)})
	if err != nil || out != "12345" {
		t.Errorf("exact max_bytes = (%q, %v), want 12345", out, err)
	}

	// Over boundary len == maxBytes+1 -> truncated.
	out, err = callTool(t, tool, map[string]any{"url": srv.URL + "/over", "max_bytes": float64(5)})
	if err != nil || out != "12345\n...[truncated]" {
		t.Errorf("over max_bytes = (%q, %v), want 12345\\n...[truncated]", out, err)
	}

	// UTF-8 boundary: max_bytes=3 splits "é" (bytes 2..3), must back up to "ab".
	out, err = callTool(t, tool, map[string]any{"url": srv.URL + "/utf8", "max_bytes": float64(3)})
	if err != nil || out != "ab\n...[truncated]" {
		t.Errorf("utf8 boundary = (%q, %v), want ab\\n...[truncated]", out, err)
	}

	// max_bytes > 2 MiB clamped to 2 MiB.
	out, err = callTool(t, tool, map[string]any{
		"url":       srv.URL + "/big",
		"max_bytes": float64(maxToolResponseBytes * 10),
	})
	if err != nil {
		t.Fatalf("clamped big fetch error: %v", err)
	}
	if !strings.HasSuffix(out, "\n...[truncated]") || len(out) != int(maxToolResponseBytes)+len("\n...[truncated]") {
		t.Errorf("clamped big fetch len=%d suffix=%q", len(out), out[max(0, len(out)-20):])
	}

	// readable: true strips script/style/tags and runs after truncation.
	out, err = callTool(t, tool, map[string]any{"url": srv.URL + "/html", "readable": true})
	if err != nil {
		t.Fatalf("readable fetch error: %v", err)
	}
	if strings.Contains(out, "var x") || strings.Contains(out, "color:red") || !strings.Contains(out, "Hello") || !strings.Contains(out, "World") {
		t.Errorf("readable output = %q", out)
	}
	// Readable + truncation: truncation marker survives extractText.
	out, err = callTool(t, tool, map[string]any{"url": srv.URL + "/html", "max_bytes": float64(110), "readable": true})
	if err != nil || !strings.Contains(out, "...[truncated]") {
		t.Errorf("readable truncated = (%q, %v), want ...[truncated]", out, err)
	}

	// Context cancellation.
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	if _, err := tool.Handler(ctx, map[string]any{"url": srv.URL + "/hang"}); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("cancelled fetch = %v, want DeadlineExceeded", err)
	}
}

// ===========================================================================
// 2. NewExecTool & shellCommand
// ===========================================================================

func TestExecToolBasicShellAndExitCodes(t *testing.T) {
	tool := NewExecTool()
	if !tool.Mutating {
		t.Error("exec tool must be Mutating: true")
	}

	// Missing / empty command.
	for _, args := range []map[string]any{{}, {"command": ""}} {
		if _, err := callTool(t, tool, args); err == nil || !strings.Contains(err.Error(), "command is required") {
			t.Errorf("empty command %v: err = %v", args, err)
		}
	}

	// Stdout + stderr + exit_code == 0.
	out, err := callTool(t, tool, map[string]any{"command": "echo out-line; echo err-line >&2"})
	if err != nil {
		t.Fatalf("exec stdout/stderr: %v", err)
	}
	var res ExecResult
	if err := json.Unmarshal([]byte(out), &res); err != nil {
		t.Fatalf("unmarshal ExecResult: %v (%q)", err, out)
	}
	if strings.TrimSpace(res.Stdout) != "out-line" || strings.TrimSpace(res.Stderr) != "err-line" || res.ExitCode != 0 {
		t.Errorf("ExecResult = %+v", res)
	}

	// Shell features: pipes and env vars.
	out, err = callTool(t, tool, map[string]any{"command": "FOO=hello; printf 'b\\na\\n' | sort; echo $FOO"})
	if err != nil {
		t.Fatalf("exec shell features: %v", err)
	}
	if err := json.Unmarshal([]byte(out), &res); err != nil {
		t.Fatal(err)
	}
	if res.Stdout != "a\nb\nhello\n" || res.ExitCode != 0 {
		t.Errorf("shell features = %+v", res)
	}

	// Non-zero exit code: err == nil, ExitCode == 42.
	out, err = callTool(t, tool, map[string]any{"command": "echo oops >&2; exit 42"})
	if err != nil {
		t.Fatalf("non-zero exit should return nil err, got: %v", err)
	}
	if err := json.Unmarshal([]byte(out), &res); err != nil {
		t.Fatal(err)
	}
	if res.ExitCode != 42 || strings.TrimSpace(res.Stderr) != "oops" {
		t.Errorf("non-zero ExecResult = %+v, want exit_code=42 stderr=oops", res)
	}
}

func TestExecToolTimeoutsAndChildProcessKill(t *testing.T) {
	tool := NewExecTool()

	// Child process (`sleep 30`) holding pipes open must be killed with process
	// group and return DeadlineExceeded promptly (< 2s, never hanging 30s).
	start := time.Now()
	_, err := tool.Handler(context.Background(), map[string]any{
		"command":    "sleep 30",
		"timeout_ms": float64(150),
	})
	elapsed := time.Since(start)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("timeout err = %v, want context.DeadlineExceeded", err)
	}
	if elapsed > 2*time.Second {
		t.Errorf("timeout took %v (hung on child process?)", elapsed)
	}

	// Parent context cancellation kills child process group promptly.
	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		time.Sleep(100 * time.Millisecond)
		cancel()
	}()
	start = time.Now()
	_, err = tool.Handler(ctx, map[string]any{
		"command": "sh -c 'sleep 30'",
	})
	elapsed = time.Since(start)
	if !errors.Is(err, context.Canceled) {
		t.Errorf("parent cancel err = %v, want context.Canceled", err)
	}
	if elapsed > 2*time.Second {
		t.Errorf("parent cancel took %v", elapsed)
	}
}

// ===========================================================================
// 3. llmCall, readCapped, sleepCtx, DefaultTools
// ===========================================================================

type errReader struct{ err error }

func (e errReader) Read([]byte) (int, error) { return 0, e.err }

func TestReadCapped(t *testing.T) {
	// Exact limit passes.
	b, err := readCapped(strings.NewReader("12345"), 5)
	if err != nil || string(b) != "12345" {
		t.Errorf("exact = (%q, %v), want (12345, nil)", b, err)
	}
	// limit+1 errors.
	if _, err := readCapped(strings.NewReader("123456"), 5); err == nil || !strings.Contains(err.Error(), "exceeds 5 byte limit") {
		t.Errorf("limit+1 = %v, want exceeds 5 byte limit", err)
	}
	// limit == 0.
	b, err = readCapped(strings.NewReader(""), 0)
	if err != nil || len(b) != 0 {
		t.Errorf("limit 0 empty = (%q, %v)", b, err)
	}
	if _, err := readCapped(strings.NewReader("x"), 0); err == nil {
		t.Errorf("limit 0 non-empty: expected error")
	}
	// Underlying reader error.
	sentinel := errors.New("boom")
	if _, err := readCapped(errReader{sentinel}, 10); !errors.Is(err, sentinel) {
		t.Errorf("reader error = %v, want %v", err, sentinel)
	}
}

func TestSleepCtx(t *testing.T) {
	if err := sleepCtx(context.Background(), 5*time.Millisecond); err != nil {
		t.Errorf("normal sleepCtx = %v, want nil", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		time.Sleep(20 * time.Millisecond)
		cancel()
	}()
	start := time.Now()
	err := sleepCtx(ctx, 5*time.Second)
	if !errors.Is(err, context.Canceled) {
		t.Errorf("cancelled sleepCtx = %v, want context.Canceled", err)
	}
	if time.Since(start) > time.Second {
		t.Errorf("sleepCtx did not return promptly on cancel")
	}
}

func TestLLMCall(t *testing.T) {
	// 200 OK + Authorization, Content-Type, Referer, and custom headers.
	var gotAuth, gotCT, gotRef, gotCustom string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		gotCT = r.Header.Get("Content-Type")
		gotRef = r.Header.Get("Referer")
		gotCustom = r.Header.Get("X-Test-Hdr")
		w.WriteHeader(http.StatusOK)
		fmt.Fprint(w, `{"ok":true}`)
	}))
	defer srv.Close()

	code, body, err := llmCall(context.Background(), srv.URL, "secret-key", map[string]string{"X-Test-Hdr": "v1"}, []byte(`{}`))
	if err != nil || code != 200 || string(body) != `{"ok":true}` {
		t.Fatalf("200 OK = (%d, %q, %v)", code, body, err)
	}
	if gotAuth != "Bearer secret-key" || gotCT != "application/json" || gotRef != defaultReferer || gotCustom != "v1" {
		t.Errorf("headers auth=%q ct=%q ref=%q custom=%q", gotAuth, gotCT, gotRef, gotCustom)
	}

	// 400 fail-fast (1 attempt, returns status & body with nil error).
	var hits400 int32
	srv400 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&hits400, 1)
		w.WriteHeader(http.StatusBadRequest)
		fmt.Fprint(w, `{"error":"bad"}`)
	}))
	defer srv400.Close()
	code, body, err = llmCall(context.Background(), srv400.URL, "k", nil, []byte(`{}`))
	if err != nil || code != 400 || string(body) != `{"error":"bad"}` || atomic.LoadInt32(&hits400) != 1 {
		t.Errorf("400 fail-fast = (%d, %q, %v, hits=%d)", code, body, err, atomic.LoadInt32(&hits400))
	}

	// 429 -> 500 -> 200 recovery with Retry-After: 0, re-applying custom headers on every attempt.
	var hitsRetry int32
	var retryMu sync.Mutex
	var retryHdrs []string
	srvRetry := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := atomic.AddInt32(&hitsRetry, 1)
		retryMu.Lock()
		retryHdrs = append(retryHdrs, r.Header.Get("X-Retry-Hdr"))
		retryMu.Unlock()
		w.Header().Set("Retry-After", "0")
		switch n {
		case 1:
			w.WriteHeader(http.StatusTooManyRequests)
			fmt.Fprint(w, "slow down")
		case 2:
			w.WriteHeader(http.StatusInternalServerError)
			fmt.Fprint(w, "oops")
		default:
			w.WriteHeader(http.StatusOK)
			fmt.Fprint(w, "recovered")
		}
	}))
	defer srvRetry.Close()
	code, body, err = llmCall(context.Background(), srvRetry.URL, "k", map[string]string{"X-Retry-Hdr": "keep"}, []byte(`{}`))
	if err != nil || code != 200 || string(body) != "recovered" || atomic.LoadInt32(&hitsRetry) != 3 {
		t.Errorf("retry recovery = (%d, %q, %v, hits=%d)", code, body, err, atomic.LoadInt32(&hitsRetry))
	}
	if len(retryHdrs) != 3 || retryHdrs[0] != "keep" || retryHdrs[1] != "keep" || retryHdrs[2] != "keep" {
		t.Errorf("retry headers = %v, want 3x keep", retryHdrs)
	}

	// Context cancel during backoff (Retry-After > maxBackoff clamps to 5s, cancelled after 30ms).
	srvBackoff := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Retry-After", "60")
		w.WriteHeader(http.StatusTooManyRequests)
		fmt.Fprint(w, "rate limited")
	}))
	defer srvBackoff.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 40*time.Millisecond)
	defer cancel()
	_, _, err = llmCall(ctx, srvBackoff.URL, "k", nil, []byte(`{}`))
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("backoff cancel = %v, want DeadlineExceeded", err)
	}

	// Invalid URL fails immediately.
	if _, _, err := llmCall(context.Background(), "http://[::1", "k", nil, []byte(`{}`)); err == nil {
		t.Errorf("invalid url: expected error")
	}

	// Oversized response triggers retry and exhausts.
	var hitsOver int32
	oversized := bytes.Repeat([]byte("x"), int(maxLLMResponseBytes)+10)
	srvOver := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&hitsOver, 1)
		w.Header().Set("Retry-After", "0")
		w.WriteHeader(http.StatusOK)
		w.Write(oversized)
	}))
	defer srvOver.Close()
	if _, _, err := llmCall(context.Background(), srvOver.URL, "k", nil, []byte(`{}`)); err == nil || !strings.Contains(err.Error(), "exceeds") {
		t.Errorf("oversized response = %v, want exceeds error", err)
	}
	if atomic.LoadInt32(&hitsOver) != int32(maxRetries+1) {
		t.Errorf("oversized attempts = %d, want %d", atomic.LoadInt32(&hitsOver), maxRetries+1)
	}
}

func TestDefaultToolsWiring(t *testing.T) {
	tmp := t.TempDir()
	mustWrite(t, filepath.Join(tmp, "keep.txt"), "needle")
	mustWrite(t, filepath.Join(tmp, "skip.txt"), "needle")
	imgPath := filepath.Join(tmp, "img.png")
	if err := os.WriteFile(imgPath, pngBytes(t), 0o644); err != nil {
		t.Fatal(err)
	}

	var imageCalled bool
	imgTransport := func(ctx context.Context, p string) (string, error) {
		imageCalled = true
		return "https://img.local/" + filepath.Base(p), nil
	}
	filterFactory := func(root string) PathFilter {
		return func(rel string, isDir bool) bool {
			return filepath.Base(rel) != "skip.txt"
		}
	}

	tools := DefaultTools(imgTransport, filterFactory)
	wantMutating := map[string]bool{
		"fetch":  false,
		"read":   false,
		"write":  true,
		"edit":   true,
		"delete": true,
		"grep":   false,
		"find":   false,
		"ls":     false,
		"exec":   true,
	}
	if len(tools) != len(wantMutating) {
		t.Fatalf("DefaultTools len = %d, want %d", len(tools), len(wantMutating))
	}
	byName := map[string]Tool{}
	for _, tl := range tools {
		byName[tl.Name] = tl
		want, ok := wantMutating[tl.Name]
		if !ok {
			t.Errorf("unexpected tool %q", tl.Name)
		} else if tl.Mutating != want {
			t.Errorf("tool %q Mutating = %v, want %v", tl.Name, tl.Mutating, want)
		}
	}

	// Verify imageURL wired into read.
	var attached []string
	ctx := WithAttachments(context.Background(), func(u string) { attached = append(attached, u) })
	out, err := byName["read"].Handler(ctx, map[string]any{"path": imgPath})
	if err != nil || !imageCalled || len(attached) != 1 || attached[0] != "https://img.local/img.png" {
		t.Errorf("read image wiring = (%q, %v, called=%v, attached=%v)", out, err, imageCalled, attached)
	}

	// Verify filterFactory wired into grep and find.
	out, err = callTool(t, byName["grep"], map[string]any{"pattern": "needle", "path": tmp})
	if err != nil || !strings.Contains(out, "keep.txt") || strings.Contains(out, "skip.txt") {
		t.Errorf("grep filter wiring = (%q, %v)", out, err)
	}
	out, err = callTool(t, byName["find"], map[string]any{"pattern": "*.txt", "path": tmp})
	if err != nil || out != "keep.txt" {
		t.Errorf("find filter wiring = (%q, %v), want keep.txt", out, err)
	}
}

// ===========================================================================
// 4. Agent.Run
// ===========================================================================

func writeSSEChunks(w http.ResponseWriter, chunks ...map[string]any) {
	w.Header().Set("Content-Type", "text/event-stream")
	for _, ch := range chunks {
		b, _ := json.Marshal(ch)
		fmt.Fprintf(w, "data: %s\n", b)
	}
	fmt.Fprint(w, "data: [DONE]\n")
}

func TestAgentRunEmptyReplyNudgeRecoveryAndExhaustion(t *testing.T) {
	// Case 1: 1st reply empty -> nudge -> 2nd succeeds.
	var calls1 int32
	srv1 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := atomic.AddInt32(&calls1, 1)
		if n == 1 {
			writeSSEChunks(w, map[string]any{
				"choices": []any{map[string]any{"delta": map[string]any{}, "finish_reason": "stop"}},
			})
			return
		}
		writeSSEChunks(w,
			map[string]any{"choices": []any{map[string]any{"delta": map[string]any{"content": "recovered answer"}}}},
			map[string]any{"choices": []any{map[string]any{"delta": map[string]any{}, "finish_reason": "stop"}}},
		)
	}))
	defer srv1.Close()

	ag := &Agent{Endpoint: srv1.URL, APIKey: "k", Model: "m"}
	s := NewSession()
	var sys []string
	var content strings.Builder
	err := ag.Run(context.Background(), s, "hi", nil, func(c string) { content.WriteString(c) }, func(m string) { sys = append(sys, m) }, nil, nil)
	if err != nil {
		t.Fatalf("nudge recovery err = %v", err)
	}
	if content.String() != "recovered answer" {
		t.Errorf("content = %q, want recovered answer", content.String())
	}
	if !strings.Contains(strings.Join(sys, "\n"), "nudging the model") {
		t.Errorf("expected nudge notice in system messages: %v", sys)
	}
	// History should be: user("hi"), user(nudge), assistant("recovered answer") — no empty assistant stub.
	for i, m := range s.Messages {
		if m["role"] == "assistant" && m["content"] == nil {
			t.Errorf("empty assistant stub at index %d: %v", i, m)
		}
	}

	// Case 2: 2nd reply ALSO empty (with usage) -> returns error, pops empty assistant stub,
	// and keeps LastUsageMsgCount aligned with len(s2.Messages).
	var calls2 int32
	srv2 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&calls2, 1)
		writeSSEChunks(w, map[string]any{
			"choices": []any{map[string]any{"delta": map[string]any{}, "finish_reason": "stop"}},
			"usage":   map[string]any{"prompt_tokens": 120, "completion_tokens": 5},
		})
	}))
	defer srv2.Close()

	ag2 := &Agent{Endpoint: srv2.URL, APIKey: "k", Model: "m"}
	s2 := NewSession()
	var sys2 []string
	err = ag2.Run(context.Background(), s2, "hi", nil, nil, func(m string) { sys2 = append(sys2, m) }, nil, nil)
	if err == nil || !strings.Contains(err.Error(), "empty assistant reply") {
		t.Fatalf("exhausted empty reply = %v, want empty assistant reply", err)
	}
	if atomic.LoadInt32(&calls2) != 2 {
		t.Errorf("calls = %d, want 2", atomic.LoadInt32(&calls2))
	}
	for i, m := range s2.Messages {
		if m["role"] == "assistant" && m["content"] == nil {
			t.Errorf("exhaustion left empty assistant stub at index %d: %v", i, s2.Messages)
		}
	}
	if len(s2.Messages) != 2 || s2.Messages[0]["role"] != "user" || s2.Messages[1]["role"] != "user" {
		t.Errorf("unexpected messages after empty-reply exhaustion: %v", messageRoles(s2.Messages))
	}
	if s2.LastUsageMsgCount != len(s2.Messages) {
		t.Errorf("LastUsageMsgCount = %d, want %d (aligned with len(Messages))", s2.LastUsageMsgCount, len(s2.Messages))
	}
}

func TestAgentRunProactiveCompactionErrors(t *testing.T) {
	// Non-cancel compaction failure emits onSystem and continues turn normally.
	var reqNum int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := atomic.AddInt32(&reqNum, 1)
		if n == 1 {
			// Compaction summary call fails with 400 (fast fail).
			http.Error(w, "summarizer unavailable", http.StatusBadRequest)
			return
		}
		writeSSEChunks(w,
			map[string]any{"choices": []any{map[string]any{"delta": map[string]any{"content": "turn ok"}}}},
			map[string]any{"choices": []any{map[string]any{"delta": map[string]any{}, "finish_reason": "stop"}}},
		)
	}))
	defer srv.Close()

	ag := &Agent{
		Endpoint:      srv.URL,
		APIKey:        "k",
		Model:         "m",
		ContextWindow: 1000,
		Compaction:    CompactionConfig{ReserveTokens: 200, KeepRecentTokens: 50},
	}
	s := &Session{
		Messages: []map[string]any{
			{"role": "user", "content": strings.Repeat("a", 2000)},
			{"role": "assistant", "content": strings.Repeat("b", 2000)},
		},
	}
	var sys []string
	var content strings.Builder
	err := ag.Run(context.Background(), s, "next", nil, func(c string) { content.WriteString(c) }, func(m string) { sys = append(sys, m) }, nil, nil)
	if err != nil {
		t.Fatalf("expected turn to continue after proactive compaction failure, got: %v", err)
	}
	if content.String() != "turn ok" {
		t.Errorf("content = %q, want turn ok", content.String())
	}
	if !strings.Contains(strings.Join(sys, "\n"), "auto-compaction failed:") {
		t.Errorf("expected auto-compaction failed notice, got: %v", sys)
	}

	// ctx.Canceled during proactive compaction aborts immediately without calling turn LLM.
	ctx, cancel := context.WithCancel(context.Background())
	var cancelHits int32
	srvCancel := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.Copy(io.Discard, r.Body)
		atomic.AddInt32(&cancelHits, 1)
		cancel()
		select {
		case <-r.Context().Done():
		case <-time.After(200 * time.Millisecond):
		}
	}))
	defer srvCancel.Close()

	ag2 := &Agent{
		Endpoint:      srvCancel.URL,
		APIKey:        "k",
		Model:         "m",
		ContextWindow: 1000,
		Compaction:    CompactionConfig{ReserveTokens: 200, KeepRecentTokens: 50},
	}
	s2 := &Session{
		Messages: []map[string]any{
			{"role": "user", "content": strings.Repeat("a", 2000)},
			{"role": "assistant", "content": strings.Repeat("b", 2000)},
		},
	}
	err = ag2.Run(ctx, s2, "next", nil, nil, nil, nil, nil)
	if !errors.Is(err, context.Canceled) {
		t.Errorf("proactive compaction cancel = %v, want context.Canceled", err)
	}
	if atomic.LoadInt32(&cancelHits) != 1 {
		t.Errorf("hits = %d, want 1 (should not make turn call after cancel)", atomic.LoadInt32(&cancelHits))
	}
}

func TestAgentRunReactiveOverflowBranches(t *testing.T) {
	makeBigSession := func() *Session {
		return &Session{
			Messages: []map[string]any{
				{"role": "user", "content": strings.Repeat("a", 800)},
				{"role": "assistant", "content": strings.Repeat("b", 800)},
				{"role": "user", "content": strings.Repeat("c", 800)},
				{"role": "assistant", "content": strings.Repeat("d", 800)},
			},
		}
	}

	// 1. Reactive compaction failure emits onSystem and returns original overflow error.
	var hits1 int32
	srv1 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := atomic.AddInt32(&hits1, 1)
		if n == 1 {
			http.Error(w, "maximum context length exceeded", http.StatusBadRequest)
			return
		}
		http.Error(w, "summarizer broken", http.StatusBadRequest)
	}))
	defer srv1.Close()
	ag1 := &Agent{Endpoint: srv1.URL, APIKey: "k", Model: "m", ContextWindow: 100000, Compaction: CompactionConfig{KeepRecentTokens: 100}}
	var sys1 []string
	err := ag1.Run(context.Background(), makeBigSession(), "go", nil, nil, func(m string) { sys1 = append(sys1, m) }, nil, nil)
	if err == nil || !strings.Contains(err.Error(), "maximum context length") {
		t.Errorf("reactive compaction fail = %v, want original overflow error", err)
	}
	if !strings.Contains(strings.Join(sys1, "\n"), "overflow compaction failed:") {
		t.Errorf("expected overflow compaction failed notice, got: %v", sys1)
	}

	// 2. ctx.Canceled during reactive overflow compaction aborts with context.Canceled.
	ctx2, cancel2 := context.WithCancel(context.Background())
	var hits2 int32
	srv2 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.Copy(io.Discard, r.Body)
		n := atomic.AddInt32(&hits2, 1)
		if n == 1 {
			http.Error(w, "context_length_exceeded", http.StatusBadRequest)
			return
		}
		cancel2()
		select {
		case <-r.Context().Done():
		case <-time.After(200 * time.Millisecond):
		}
	}))
	defer srv2.Close()
	ag2 := &Agent{Endpoint: srv2.URL, APIKey: "k", Model: "m", ContextWindow: 100000, Compaction: CompactionConfig{KeepRecentTokens: 100}}
	err = ag2.Run(ctx2, makeBigSession(), "go", nil, nil, nil, nil, nil)
	if !errors.Is(err, context.Canceled) {
		t.Errorf("reactive cancel = %v, want context.Canceled", err)
	}

	// 3. overflowRetried caps at 1 retry (2nd overflow returns error).
	var hits3 int32
	srv3 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := atomic.AddInt32(&hits3, 1)
		switch n {
		case 1:
			http.Error(w, "prompt is too long", http.StatusBadRequest)
		case 2:
			writeSSEChunks(w,
				map[string]any{"choices": []any{map[string]any{"delta": map[string]any{"content": "## Goal\nSummary"}}}},
				map[string]any{"choices": []any{map[string]any{"delta": map[string]any{}, "finish_reason": "stop"}}},
			)
		default:
			http.Error(w, "prompt is too long still", http.StatusBadRequest)
		}
	}))
	defer srv3.Close()
	ag3 := &Agent{Endpoint: srv3.URL, APIKey: "k", Model: "m", ContextWindow: 100000, Compaction: CompactionConfig{KeepRecentTokens: 220}}
	err = ag3.Run(context.Background(), makeBigSession(), "go", nil, nil, nil, nil, nil)
	if err == nil || !strings.Contains(err.Error(), "prompt is too long still") {
		t.Errorf("2nd overflow = %v, want prompt is too long still", err)
	}
	if atomic.LoadInt32(&hits3) != 3 {
		t.Errorf("hits = %d, want 3 (overflow, compact, 2nd overflow -> stop)", atomic.LoadInt32(&hits3))
	}

	// 4. Compaction.Enabled=false returns overflow immediately without summarizing.
	var hits4 int32
	srv4 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&hits4, 1)
		http.Error(w, "context_length_exceeded", http.StatusBadRequest)
	}))
	defer srv4.Close()
	ag4 := &Agent{Endpoint: srv4.URL, APIKey: "k", Model: "m", ContextWindow: 100000, Compaction: CompactionConfig{Enabled: boolPtr(false)}}
	err = ag4.Run(context.Background(), makeBigSession(), "go", nil, nil, nil, nil, nil)
	if err == nil || !strings.Contains(err.Error(), "context_length_exceeded") {
		t.Errorf("disabled compaction overflow = %v", err)
	}
	if atomic.LoadInt32(&hits4) != 1 {
		t.Errorf("disabled compaction hits = %d, want 1", atomic.LoadInt32(&hits4))
	}
}

func TestAgentRunCompactCommandSkippedAndError(t *testing.T) {
	var hits int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&hits, 1)
		http.Error(w, "summary failed", http.StatusBadRequest)
	}))
	defer srv.Close()

	ag := &Agent{Endpoint: srv.URL, APIKey: "k", Model: "m"}

	// Empty session -> skipped ("nothing to compact"), 0 LLM calls.
	var sys []string
	if err := ag.Run(context.Background(), NewSession(), "/compact", nil, nil, func(m string) { sys = append(sys, m) }, nil, nil); err != nil {
		t.Fatalf("/compact empty err = %v", err)
	}
	if atomic.LoadInt32(&hits) != 0 || !contains(sys, "nothing to compact") {
		t.Errorf("/compact skipped: hits=%d sys=%v", atomic.LoadInt32(&hits), sys)
	}

	// Non-empty session with failing summarizer -> returns error.
	s := &Session{Messages: []map[string]any{
		{"role": "user", "content": "hello"},
		{"role": "assistant", "content": "world"},
	}}
	if err := ag.Run(context.Background(), s, "/compact focus on bugs", nil, nil, nil, nil, nil); err == nil || !strings.Contains(err.Error(), "summary failed") {
		t.Errorf("/compact error = %v, want summary failed", err)
	}
}

func TestAgentRunCancelMaxIterCallbacksUsageAndSystemPrompt(t *testing.T) {
	// Pre-cancelled context -> 0 LLM calls.
	var hits0 int32
	srv0 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&hits0, 1)
	}))
	defer srv0.Close()
	preCtx, cancel := context.WithCancel(context.Background())
	cancel()
	ag0 := &Agent{Endpoint: srv0.URL, APIKey: "k", Model: "m"}
	if err := ag0.Run(preCtx, NewSession(), "hi", nil, nil, nil, nil, nil); !errors.Is(err, context.Canceled) {
		t.Errorf("pre-cancelled = %v, want context.Canceled", err)
	}
	if atomic.LoadInt32(&hits0) != 0 {
		t.Errorf("pre-cancelled made %d requests", atomic.LoadInt32(&hits0))
	}

	// Direct ErrMaxIterations.
	srvLoop := newScriptServer(t, scriptedReply{tool: "noop", toolArg: `{}`})
	noop := Tool{Name: "noop", Handler: func(ctx context.Context, args map[string]any) (string, error) { return "ok", nil }}
	agLoop := &Agent{Endpoint: srvLoop.endpoint(), APIKey: "k", Model: "m", Tools: []Tool{noop}, MaxToolIterations: 2}
	err := agLoop.Run(context.Background(), NewSession(), "loop", nil, nil, nil, nil, nil)
	if !errors.Is(err, ErrMaxIterations) {
		t.Errorf("max iter err = %v, want ErrMaxIterations", err)
	}
	if srvLoop.reqCount() != 2 {
		t.Errorf("max iter reqCount = %d, want 2", srvLoop.reqCount())
	}

	// Multi-turn callbacks, usage, PromptTokens == 0 not clobbering LastContextTokens, system prompt seeded once.
	var turn int32
	srvMulti := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := atomic.AddInt32(&turn, 1)
		switch n {
		case 1:
			// Turn 1 iter 1: reasoning + tool call + usage(100 in, 20 out)
			writeSSEChunks(w,
				map[string]any{"choices": []any{map[string]any{"delta": map[string]any{"reasoning": "thinking..."}}}},
				map[string]any{"choices": []any{map[string]any{"delta": map[string]any{"tool_calls": []any{map[string]any{
					"index": 0, "id": "t1", "type": "function",
					"function": map[string]any{"name": "noop", "arguments": `{}`},
				}}}}}},
				map[string]any{"choices": []any{map[string]any{"delta": map[string]any{}, "finish_reason": "tool_calls"}}},
				map[string]any{"choices": []any{}, "usage": map[string]any{"prompt_tokens": 100, "completion_tokens": 20}},
			)
		case 2:
			// Turn 1 iter 2: final answer + usage(150 in, 30 out)
			writeSSEChunks(w,
				map[string]any{"choices": []any{map[string]any{"delta": map[string]any{"content": "done1"}}}},
				map[string]any{"choices": []any{map[string]any{"delta": map[string]any{}, "finish_reason": "stop"}}},
				map[string]any{"choices": []any{}, "usage": map[string]any{"prompt_tokens": 150, "completion_tokens": 30}},
			)
		default:
			// Turn 2: no usage chunk (PromptTokens == 0)
			writeSSEChunks(w,
				map[string]any{"choices": []any{map[string]any{"delta": map[string]any{"content": "done2"}}}},
				map[string]any{"choices": []any{map[string]any{"delta": map[string]any{}, "finish_reason": "stop"}}},
			)
		}
	}))
	defer srvMulti.Close()

	agMulti := &Agent{Endpoint: srvMulti.URL, APIKey: "k", Model: "m", SystemPrompt: "be nice", Tools: []Tool{noop}}
	sess := NewSession()
	var reasoning, content strings.Builder
	var starts, ends []string
	err = agMulti.Run(context.Background(), sess, "turn1",
		func(r string) { reasoning.WriteString(r) },
		func(c string) { content.WriteString(c) },
		nil,
		func(id, name, args string) { starts = append(starts, id+":"+name) },
		func(id, name, args string, ok bool, detail string) {
			ends = append(ends, fmt.Sprintf("%s:%s:%v:%s", id, name, ok, detail))
		},
	)
	if err != nil {
		t.Fatalf("turn1 err = %v", err)
	}
	if reasoning.String() != "thinking..." || content.String() != "done1" {
		t.Errorf("reasoning=%q content=%q", reasoning.String(), content.String())
	}
	if !reflect.DeepEqual(starts, []string{"t1:noop"}) || !reflect.DeepEqual(ends, []string{"t1:noop:true:ok"}) {
		t.Errorf("starts=%v ends=%v", starts, ends)
	}
	if sess.Usage.PromptTokens != 250 || sess.Usage.CompletionTokens != 50 {
		t.Errorf("Usage = %+v, want 250/50", sess.Usage)
	}
	if sess.LastContextTokens != 180 || sess.LastUsageMsgCount != len(sess.Messages) {
		t.Errorf("LastContextTokens=%d LastUsageMsgCount=%d len=%d", sess.LastContextTokens, sess.LastUsageMsgCount, len(sess.Messages))
	}
	prevMsgCount := sess.LastUsageMsgCount

	// Turn 2: PromptTokens == 0 must NOT clobber LastContextTokens / LastUsageMsgCount; system prompt not duplicated.
	if err := agMulti.Run(context.Background(), sess, "turn2", nil, nil, nil, nil, nil); err != nil {
		t.Fatalf("turn2 err = %v", err)
	}
	if sess.LastContextTokens != 180 || sess.LastUsageMsgCount != prevMsgCount {
		t.Errorf("turn2 clobbered usage tracking: LastContextTokens=%d LastUsageMsgCount=%d (want 180, %d)",
			sess.LastContextTokens, sess.LastUsageMsgCount, prevMsgCount)
	}
	sysCount := 0
	for _, m := range sess.Messages {
		if m["role"] == "system" {
			sysCount++
		}
	}
	if sysCount != 1 {
		t.Errorf("system messages count = %d, want 1", sysCount)
	}
}

// ===========================================================================
// 5. llmCallStream & APIError.Error
// ===========================================================================

func TestAPIErrorTruncation(t *testing.T) {
	longBody := strings.Repeat("Z", 1500)
	e := &APIError{StatusCode: 400, Status: "400 Bad Request", Body: longBody}
	got := e.Error()
	if !strings.HasPrefix(got, "upstream 400 Bad Request: ") || !strings.HasSuffix(got, " ...[truncated]") {
		t.Errorf("APIError.Error() = %q", got[:min(80, len(got))])
	}
	if len(got) > len("upstream 400 Bad Request: ")+1024+len(" ...[truncated]") {
		t.Errorf("APIError.Error() too long: %d", len(got))
	}
}

func TestLLMCallStreamRetryRecoveryAndHeaders(t *testing.T) {
	var hits int32
	var gotAuth, gotCT string
	var gotReq map[string]any
	var hdrMu sync.Mutex
	var gotCustom []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := atomic.AddInt32(&hits, 1)
		gotAuth = r.Header.Get("Authorization")
		gotCT = r.Header.Get("Content-Type")
		hdrMu.Lock()
		gotCustom = append(gotCustom, r.Header.Get("X-Stream-Hdr"))
		hdrMu.Unlock()
		json.NewDecoder(r.Body).Decode(&gotReq)
		w.Header().Set("Retry-After", "0")
		switch n {
		case 1:
			http.Error(w, "err500", http.StatusInternalServerError)
		case 2:
			http.Error(w, "err429", http.StatusTooManyRequests)
		default:
			writeSSEChunks(w, map[string]any{"choices": []any{map[string]any{"delta": map[string]any{"content": "ok"}}}})
		}
	}))
	defer srv.Close()

	var sys []string
	res, err := llmCallStream(context.Background(), srv.URL, "tok123", map[string]string{"X-Stream-Hdr": "retry-ok"},
		map[string]any{"model": "m", "messages": []any{}},
		nil, nil, func(s string) { sys = append(sys, s) })
	if err != nil {
		t.Fatalf("retry recovery err = %v", err)
	}
	if res.assistant["content"] != "ok" || atomic.LoadInt32(&hits) != 3 {
		t.Errorf("res=%v hits=%d", res.assistant, atomic.LoadInt32(&hits))
	}
	if gotAuth != "Bearer tok123" || gotCT != "application/json" {
		t.Errorf("headers auth=%q ct=%q", gotAuth, gotCT)
	}
	if len(gotCustom) != 3 || gotCustom[0] != "retry-ok" || gotCustom[1] != "retry-ok" || gotCustom[2] != "retry-ok" {
		t.Errorf("stream retry headers = %v, want 3x retry-ok", gotCustom)
	}
	if gotReq["stream"] != true {
		t.Errorf("stream = %v, want true", gotReq["stream"])
	}
	if opts, ok := gotReq["stream_options"].(map[string]any); !ok || opts["include_usage"] != true {
		t.Errorf("stream_options = %#v, want include_usage:true", gotReq["stream_options"])
	}
	joined := strings.Join(sys, "\n")
	if !strings.Contains(joined, "attempt 1/3 failed") || !strings.Contains(joined, "attempt 2/3 failed") {
		t.Errorf("missing retry notices: %v", sys)
	}
}

func TestLLMCallStreamPreVsPostTokenErrors(t *testing.T) {
	// Pre-token mid-stream drop: retried and recovers on attempt 2.
	var preHits int32
	srvPre := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := atomic.AddInt32(&preHits, 1)
		if n == 1 {
			// Send chunked headers then hijack and close abruptly before any token.
			w.Header().Set("Content-Type", "text/event-stream")
			w.Header().Set("Transfer-Encoding", "chunked")
			w.WriteHeader(http.StatusOK)
			if f, ok := w.(http.Flusher); ok {
				f.Flush()
			}
			hj, ok := w.(http.Hijacker)
			if !ok {
				t.Error("ResponseWriter does not support Hijacker")
				return
			}
			conn, buf, err := hj.Hijack()
			if err == nil {
				// Write an invalid chunk size to trigger a guaranteed read error.
				buf.WriteString("ZZZ\r\n")
				buf.Flush()
				conn.Close()
			}
			return
		}
		writeSSEChunks(w, map[string]any{"choices": []any{map[string]any{"delta": map[string]any{"content": "recovered"}}}})
	}))
	defer srvPre.Close()

	// Note: pre-token stream drop uses default backoff (1s on attempt 0), which is fast enough (1s).
	res, err := llmCallStream(context.Background(), srvPre.URL, "k", nil, map[string]any{"model": "m"}, nil, nil, nil)
	if err != nil || res.assistant["content"] != "recovered" || atomic.LoadInt32(&preHits) != 2 {
		t.Errorf("pre-token retry = (%v, %v, hits=%d)", res.assistant, err, atomic.LoadInt32(&preHits))
	}

	// Post-token mid-stream drop: NOT retried (1 attempt), res.streamed == true.
	var postHits int32
	srvPost := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&postHits, 1)
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"partial\"}}]}\n")
		if f, ok := w.(http.Flusher); ok {
			f.Flush()
		}
		if hj, ok := w.(http.Hijacker); ok {
			if conn, buf, err := hj.Hijack(); err == nil {
				buf.WriteString("ZZZ\r\n")
				buf.Flush()
				conn.Close()
			}
		}
	}))
	defer srvPost.Close()

	var got strings.Builder
	res, err = llmCallStream(context.Background(), srvPost.URL, "k", nil, map[string]any{"model": "m"},
		nil, func(s string) { got.WriteString(s) }, nil)
	if err == nil || !res.streamed || got.String() != "partial" || atomic.LoadInt32(&postHits) != 1 {
		t.Errorf("post-token error = (streamed=%v, got=%q, err=%v, hits=%d)", res.streamed, got.String(), err, atomic.LoadInt32(&postHits))
	}
}

func TestLLMCallStreamRetryAfterClampInvalidCancelAndErrors(t *testing.T) {
	// 1. Retry-After > maxBackoff clamps to 5s (verified via onSystem notice, ctx cancelled immediately).
	ctx1, cancel1 := context.WithCancel(context.Background())
	srvClamp := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Retry-After", "999")
		http.Error(w, "rl", http.StatusTooManyRequests)
	}))
	defer srvClamp.Close()
	var sys1 []string
	_, err := llmCallStream(ctx1, srvClamp.URL, "k", nil, map[string]any{"model": "m"}, nil, nil, func(s string) {
		sys1 = append(sys1, s)
		if strings.Contains(s, "retrying in 5s") {
			cancel1()
		}
	})
	if !errors.Is(err, context.Canceled) {
		t.Errorf("clamp cancel = %v, want Canceled", err)
	}
	if !strings.Contains(strings.Join(sys1, "\n"), "retrying in 5s") {
		t.Errorf("expected clamped 5s notice, got %v", sys1)
	}

	// 2. Invalid Retry-After falls back to exponential backoff (1s on attempt 0).
	ctx2, cancel2 := context.WithCancel(context.Background())
	srvInvalidRA := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Retry-After", "not-a-number")
		http.Error(w, "rl", http.StatusTooManyRequests)
	}))
	defer srvInvalidRA.Close()
	var sys2 []string
	_, err = llmCallStream(ctx2, srvInvalidRA.URL, "k", nil, map[string]any{"model": "m"}, nil, nil, func(s string) {
		sys2 = append(sys2, s)
		if strings.Contains(s, "retrying in 1s") {
			cancel2()
		}
	})
	if !errors.Is(err, context.Canceled) || !strings.Contains(strings.Join(sys2, "\n"), "retrying in 1s") {
		t.Errorf("invalid Retry-After = (%v, %v)", err, sys2)
	}

	// 3. Network dial error retries (cancel on retry notice so test stays instant).
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	closedAddr := ln.Addr().String()
	ln.Close()
	ctx3, cancel3 := context.WithCancel(context.Background())
	var sys3 []string
	_, err = llmCallStream(ctx3, "http://"+closedAddr+"/v1", "k", nil, map[string]any{"model": "m"}, nil, nil, func(s string) {
		sys3 = append(sys3, s)
		if strings.Contains(s, "attempt 1/3 failed") {
			cancel3()
		}
	})
	if !errors.Is(err, context.Canceled) || !strings.Contains(strings.Join(sys3, "\n"), "attempt 1/3 failed") {
		t.Errorf("dial error retry = (%v, %v)", err, sys3)
	}

	// 4. Oversized 400 error body fails fast in 1 attempt with *APIError!
	var hits400 int32
	oversized := bytes.Repeat([]byte("E"), int(maxLLMResponseBytes)+1024)
	srvOver400 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&hits400, 1)
		w.WriteHeader(http.StatusBadRequest)
		w.Write(oversized)
	}))
	defer srvOver400.Close()
	_, err = llmCallStream(context.Background(), srvOver400.URL, "k", nil, map[string]any{"model": "m"}, nil, nil, nil)
	var apiErr *APIError
	if !errors.As(err, &apiErr) || apiErr.StatusCode != http.StatusBadRequest {
		t.Fatalf("oversized 400 err = %v (%T), want *APIError 400", err, err)
	}
	if atomic.LoadInt32(&hits400) != 1 {
		t.Errorf("oversized 400 attempts = %d, want 1 (fail fast)", atomic.LoadInt32(&hits400))
	}
	if !strings.HasSuffix(apiErr.Body, " ...[truncated]") {
		t.Errorf("oversized 400 body should be truncated")
	}

	// 5. Oversized 500 error body emits onSystem and retries.
	var hits500 int32
	srvOver500 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&hits500, 1)
		w.Header().Set("Retry-After", "0")
		w.WriteHeader(http.StatusInternalServerError)
		w.Write(oversized)
	}))
	defer srvOver500.Close()
	var sys500 []string
	_, err = llmCallStream(context.Background(), srvOver500.URL, "k", nil, map[string]any{"model": "m"}, nil, nil, func(s string) { sys500 = append(sys500, s) })
	if err == nil || atomic.LoadInt32(&hits500) != int32(maxRetries+1) {
		t.Errorf("oversized 500 = (%v, hits=%d)", err, atomic.LoadInt32(&hits500))
	}
	if !strings.Contains(strings.Join(sys500, "\n"), "exceeds") {
		t.Errorf("oversized 500 expected exceeds notice, got %v", sys500)
	}

	// 6. Invalid URL and unmarshalable reqBody fail immediately.
	if _, err := llmCallStream(context.Background(), "http://[::1", "k", nil, map[string]any{"model": "m"}, nil, nil, nil); err == nil {
		t.Errorf("invalid URL: expected error")
	}
	if _, err := llmCallStream(context.Background(), "http://127.0.0.1:1", "k", nil, map[string]any{"bad": make(chan int)}, nil, nil, nil); err == nil {
		t.Errorf("unmarshalable reqBody: expected error")
	}
}

// ===========================================================================
// 6. readSSEStream & reasoningDetailsAccumulator
// ===========================================================================

type partialErrReader struct {
	chunks []string
	idx    int
	err    error
}

func (p *partialErrReader) Read(b []byte) (int, error) {
	if p.idx < len(p.chunks) {
		n := copy(b, p.chunks[p.idx])
		p.chunks[p.idx] = p.chunks[p.idx][n:]
		if len(p.chunks[p.idx]) == 0 {
			p.idx++
		}
		return n, nil
	}
	return 0, p.err
}

func TestReadSSEStreamEdgeCasesAndSafety(t *testing.T) {
	// Malformed JSON skipped, comments/CRLF/no-space data:, reasoning_content,
	// message.content, finish_reason dedup, clean EOF without [DONE], final line without \n!
	stream := ": keepalive comment\r\n" +
		"event: message\r\n" +
		"\r\n" +
		"data: {not json\r\n" +
		"data:{\"choices\":[{\"delta\":{\"reasoning_content\":\"rc1\"}}]}\r\n" +
		"data: {\"choices\":[{\"delta\":{\"content\":\"hel\"},\"finish_reason\":\"stop\"}]}\r\n" +
		"data:{\"choices\":[{\"message\":{\"content\":\"lo\"},\"finish_reason\":\"stop\"}]}" // no trailing \n, no [DONE]

	var reasoning, content strings.Builder
	var sys []string
	res, err := readSSEStream(strings.NewReader(stream),
		func(s string) { reasoning.WriteString(s) },
		func(s string) { content.WriteString(s) },
		func(s string) { sys = append(sys, s) },
	)
	if err != nil {
		t.Fatalf("readSSEStream err = %v", err)
	}
	if reasoning.String() != "rc1" {
		t.Errorf("reasoning = %q, want rc1", reasoning.String())
	}
	if content.String() != "hello" || res.assistant["content"] != "hello" {
		t.Errorf("content = (%q, %v), want hello", content.String(), res.assistant["content"])
	}
	if res.finishReason != "stop" {
		t.Errorf("finishReason = %q, want stop", res.finishReason)
	}
	// finish_reason announced only once despite appearing twice; malformed chunk announced.
	frCount := 0
	sawMalformed := false
	for _, m := range sys {
		if m == "finish_reason: stop" {
			frCount++
		}
		if strings.HasPrefix(m, "skipped malformed stream chunk:") {
			sawMalformed = true
		}
	}
	if frCount != 1 || !sawMalformed {
		t.Errorf("sys = %v (frCount=%d, sawMalformed=%v)", sys, frCount, sawMalformed)
	}

	// Mid-stream reader error: before token (streamed=false) vs after token (streamed=true).
	rBefore := &partialErrReader{chunks: []string{": comment\n"}, err: errors.New("conn reset")}
	res, err = readSSEStream(rBefore, nil, nil, nil)
	if err == nil || res.streamed {
		t.Errorf("pre-token read err = (streamed=%v, err=%v), want (false, err)", res.streamed, err)
	}
	rAfter := &partialErrReader{
		chunks: []string{"data: {\"choices\":[{\"delta\":{\"content\":\"hi\"}}]}\n"},
		err:    errors.New("conn reset"),
	}
	res, err = readSSEStream(rAfter, nil, nil, nil)
	if err == nil || !res.streamed {
		t.Errorf("post-token read err = (streamed=%v, err=%v), want (true, err)", res.streamed, err)
	}

	// Sparse / out-of-order tool_calls + negative & huge indices guarded safely.
	tcStream := strings.Join([]string{
		`data: {"choices":[{"delta":{"tool_calls":[{"index":-1,"id":"neg","function":{"name":"bad","arguments":"{}"}}]}}]}`,
		`data: {"choices":[{"delta":{"tool_calls":[{"index":1024,"id":"big","function":{"name":"bad","arguments":"{}"}}]}}]}`,
		`data: {"choices":[{"delta":{"tool_calls":[{"index":999999999,"id":"huge","function":{"name":"bad","arguments":"{}"}}]}}]}`,
		`data: {"choices":[{"delta":{"tool_calls":[{"index":2,"id":"c2","function":{"name":"f2","arguments":"{}"}}]}}]}`,
		`data: {"choices":[{"delta":{"tool_calls":[{"index":0,"id":"c0","function":{"name":"f0","arguments":"{\"a\":"}}]}}]}`,
		`data: {"choices":[{"delta":{"tool_calls":[{"index":0,"function":{"arguments":"1}"}}]}}]}`,
		`data:[DONE]`,
	}, "\n") + "\n"

	var tcSys []string
	res, err = readSSEStream(strings.NewReader(tcStream), nil, nil, func(s string) { tcSys = append(tcSys, s) })
	if err != nil {
		t.Fatalf("tool_calls stream err = %v", err)
	}
	calls, ok := res.assistant["tool_calls"].([]any)
	if !ok || len(calls) != 3 {
		t.Fatalf("tool_calls = %#v, want len 3", res.assistant["tool_calls"])
	}
	c0 := calls[0].(map[string]any)
	c2 := calls[2].(map[string]any)
	if c0["id"] != "c0" || c0["function"].(map[string]any)["arguments"] != `{"a":1}` {
		t.Errorf("c0 = %#v", c0)
	}
	if c2["id"] != "c2" || c2["function"].(map[string]any)["name"] != "f2" {
		t.Errorf("c2 = %#v", c2)
	}
	outOfRangeWarnings := 0
	for _, s := range tcSys {
		if strings.Contains(s, "out-of-range index") {
			outOfRangeWarnings++
		}
	}
	if outOfRangeWarnings != 3 {
		t.Errorf("outOfRangeWarnings = %d, want 3 (sys=%v)", outOfRangeWarnings, tcSys)
	}
}

func TestReasoningDetailsAccumulatorEdgeCases(t *testing.T) {
	var empty reasoningDetailsAccumulator
	if empty.add(nil) || empty.add("not-slice") || empty.add([]any{}) || empty.add([]any{map[string]any{}, "bad"}) {
		t.Errorf("empty/invalid add should return false")
	}
	if empty.any() != nil {
		t.Errorf("empty.any() = %v, want nil", empty.any())
	}

	// Keyless merge + nil value preservation + string index + id-only fallback + sibling reuse.
	var acc reasoningDetailsAccumulator
	if !acc.add([]any{
		map[string]any{"type": "reasoning.text", "text": "part1"},
		map[string]any{"type": "reasoning.text", "text": "part2", "format": nil}, // nil must not wipe or add nil
		map[string]any{"text": "part3"},                                          // empty type continues latest non-encrypted
	}) {
		t.Fatal("expected add to return true")
	}
	// String index and id-only fallback.
	acc.add([]any{
		map[string]any{"index": "s1", "type": "reasoning.text", "text": "A", "format": "x"},
		map[string]any{"index": "s1", "type": "reasoning.text", "text": "B", "format": nil}, // nil preserves "x"
		map[string]any{"id": "only-id", "type": "reasoning.summary", "summary": "S1"},
		map[string]any{"id": "only-id", "type": "reasoning.summary", "summary": "S2"},
	})
	// Conflict at same index with sibling reuse on a 3rd chunk.
	acc.add([]any{
		map[string]any{"index": float64(7), "type": "reasoning.text", "text": "T1"},
		map[string]any{"index": float64(7), "type": "reasoning.summary", "summary": "M1"},
		map[string]any{"index": float64(7), "type": "reasoning.summary", "summary": "M2"},
	})

	items := acc.any()
	if len(items) != 5 {
		t.Fatalf("items len = %d, want 5: %#v", len(items), items)
	}
	if items[0].(map[string]any)["text"] != "part1part2part3" {
		t.Errorf("keyless merged = %#v", items[0])
	}
	s1 := items[1].(map[string]any)
	if s1["text"] != "AB" || s1["format"] != "x" {
		t.Errorf("string index merged = %#v", s1)
	}
	idOnly := items[2].(map[string]any)
	if idOnly["summary"] != "S1S2" {
		t.Errorf("id-only merged = %#v", idOnly)
	}
	if items[3].(map[string]any)["text"] != "T1" || items[4].(map[string]any)["summary"] != "M1M2" {
		t.Errorf("sibling conflict reuse = %#v / %#v", items[3], items[4])
	}

	// reasoningDetailsText edge cases.
	if got := reasoningDetailsText("bad"); got != "" {
		t.Errorf("non-slice = %q", got)
	}
	if got := reasoningDetailsText([]any{
		"bad",
		map[string]any{"type": "reasoning.encrypted", "data": "abc"},
		map[string]any{"type": "reasoning.summary", "summary": "sum"},
		map[string]any{"type": "reasoning.text", "text": "txt"},
	}); got != "sumtxt" {
		t.Errorf("reasoningDetailsText = %q, want sumtxt", got)
	}
}

// ===========================================================================
// 7. processToolCalls, handleToolCall, toolMessage
// ===========================================================================

func TestProcessToolCallsErrorsTruncationConcurrencyAndBarriers(t *testing.T) {
	// 1. Handler error reports ok=false while sibling call succeeds.
	reg := map[string]Tool{
		"fail": {Name: "fail", Handler: func(ctx context.Context, args map[string]any) (string, error) {
			return "", errors.New("handler boom")
		}},
		"ok": {Name: "ok", Handler: func(ctx context.Context, args map[string]any) (string, error) {
			return "all good", nil
		}},
	}
	type endEv struct {
		id, detail string
		ok         bool
	}
	var ends []endEv
	var msgs []map[string]any
	processToolCalls(context.Background(), reg, []any{
		batchCall("e1", "fail", `{}`),
		batchCall("e2", "ok", `{}`),
	}, nil, func(id, name, args string, ok bool, detail string) {
		ends = append(ends, endEv{id, detail, ok})
	}, func(m map[string]any) { msgs = append(msgs, m) })
	if len(ends) != 2 || ends[0] != (endEv{"e1", "handler boom", false}) || ends[1] != (endEv{"e2", "all good", true}) {
		t.Errorf("ends = %+v", ends)
	}
	if msgs[0]["content"] != "handler boom" || msgs[1]["content"] != "all good" {
		t.Errorf("msgs = %+v", msgs)
	}

	// 2. toolMessage 64 KiB truncation (plain, multimodal, multi-image).
	huge := strings.Repeat("A", maxToolResultBytes+1000)
	plainMsg := toolMessage("c1", huge, nil)
	plainStr := plainMsg["content"].(string)
	if !strings.HasSuffix(plainStr, "\n[...truncated...]") || len(plainStr) != maxToolResultBytes+len("\n[...truncated...]") {
		t.Errorf("plain truncated len=%d", len(plainStr))
	}
	multiMsg := toolMessage("c2", huge, []string{"https://a/1.png", "https://a/2.png"})
	parts := multiMsg["content"].([]any)
	if len(parts) != 3 {
		t.Fatalf("multi-image parts len = %d, want 3", len(parts))
	}
	if txt := parts[0].(map[string]any)["text"].(string); !strings.HasSuffix(txt, "\n[...truncated...]") {
		t.Errorf("multimodal text not truncated")
	}
	if parts[1].(map[string]any)["image_url"].(map[string]any)["url"] != "https://a/1.png" ||
		parts[2].(map[string]any)["image_url"].(map[string]any)["url"] != "https://a/2.png" {
		t.Errorf("multi-image URLs = %#v", parts[1:])
	}

	// 3. 8-way concurrency cap (maxConcurrentToolCalls).
	var inFlight, peak int32
	capReg := map[string]Tool{
		"slow": {Name: "slow", Handler: func(ctx context.Context, args map[string]any) (string, error) {
			cur := atomic.AddInt32(&inFlight, 1)
			for {
				p := atomic.LoadInt32(&peak)
				if cur <= p || atomic.CompareAndSwapInt32(&peak, p, cur) {
					break
				}
			}
			time.Sleep(25 * time.Millisecond)
			atomic.AddInt32(&inFlight, -1)
			return "done", nil
		}},
	}
	var capCalls []any
	for i := 0; i < 16; i++ {
		capCalls = append(capCalls, batchCall(fmt.Sprintf("c%d", i), "slow", `{}`))
	}
	processToolCalls(context.Background(), capReg, capCalls, nil, nil, func(map[string]any) {})
	if p := atomic.LoadInt32(&peak); p > maxConcurrentToolCalls || p < 2 {
		t.Errorf("peak concurrency = %d, want in [2, %d]", p, maxConcurrentToolCalls)
	}

	// 4. Mixed [read(f), write(f), read(f)] barrier: no race and read1 sees old, read2 sees new!
	f := filepath.Join(t.TempDir(), "race.txt")
	mustWrite(t, f, "old")
	mixReg := map[string]Tool{
		"read": {Name: "read", Mutating: false, Handler: func(ctx context.Context, args map[string]any) (string, error) {
			if args["slow"] == true {
				time.Sleep(40 * time.Millisecond)
			}
			b, err := os.ReadFile(f)
			return string(b), err
		}},
		"write": {Name: "write", Mutating: true, Handler: func(ctx context.Context, args map[string]any) (string, error) {
			return "written", os.WriteFile(f, []byte("new"), 0o644)
		}},
	}
	var mixMsgs []map[string]any
	processToolCalls(context.Background(), mixReg, []any{
		batchCall("r1", "read", `{"slow":true}`),
		batchCall("w1", "write", `{}`),
		batchCall("r2", "read", `{}`),
	}, nil, nil, func(m map[string]any) { mixMsgs = append(mixMsgs, m) })
	if mixMsgs[0]["content"] != "old" || mixMsgs[1]["content"] != "written" || mixMsgs[2]["content"] != "new" {
		t.Errorf("mixed batch results = [%v, %v, %v], want [old, written, new]",
			mixMsgs[0]["content"], mixMsgs[1]["content"], mixMsgs[2]["content"])
	}

	// 5. Malformed non-object tci ID consistency across onToolStart, onToolEnd, and toolMessage.
	var startIDs, endIDs, msgIDs []string
	processToolCalls(context.Background(), reg, []any{"junk", func() {}},
		func(id, name, args string) { startIDs = append(startIDs, id) },
		func(id, name, args string, ok bool, detail string) { endIDs = append(endIDs, id) },
		func(m map[string]any) { msgIDs = append(msgIDs, m["tool_call_id"].(string)) },
	)
	wantIDs := []string{"call_0", "call_1"}
	if !reflect.DeepEqual(startIDs, wantIDs) || !reflect.DeepEqual(endIDs, wantIDs) || !reflect.DeepEqual(msgIDs, wantIDs) {
		t.Errorf("malformed IDs mismatch: start=%v end=%v msg=%v (want %v)", startIDs, endIDs, msgIDs, wantIDs)
	}

	// 6. Empty / null arguments in handleToolCall and context cancellation.
	echoArgs := map[string]Tool{
		"ctxcheck": {Name: "ctxcheck", Handler: func(ctx context.Context, args map[string]any) (string, error) {
			if ctx.Err() != nil {
				return "", ctx.Err()
			}
			return fmt.Sprintf("len=%d", len(args)), nil
		}},
	}
	if _, out, err := handleToolCall(context.Background(), echoArgs, 0, batchCall("a", "ctxcheck", "")); err != nil || !strings.HasPrefix(out, "invalid tool arguments") {
		t.Errorf("empty args = (%q, %v)", out, err)
	}
	if _, out, err := handleToolCall(context.Background(), echoArgs, 0, batchCall("a", "ctxcheck", "null")); err != nil || out != "len=0" {
		t.Errorf("null args = (%q, %v), want (len=0, nil)", out, err)
	}
	cctx, ccancel := context.WithCancel(context.Background())
	ccancel()
	if _, out, err := handleToolCall(cctx, echoArgs, 0, batchCall("a", "ctxcheck", "{}")); !errors.Is(err, context.Canceled) || !strings.Contains(out, "canceled") {
		t.Errorf("cancelled handleToolCall = (%q, %v)", out, err)
	}
}

// ===========================================================================
// 8. Workspace Tools & Subagent
// ===========================================================================

func TestReadToolGaps(t *testing.T) {
	tool := NewReadTool(DefaultImageURL)
	tmp := t.TempDir()

	// Missing path & directory path.
	if _, err := callTool(t, tool, map[string]any{}); err == nil || !strings.Contains(err.Error(), "path is required") {
		t.Errorf("missing path = %v", err)
	}
	if _, err := callTool(t, tool, map[string]any{"path": tmp}); err == nil {
		t.Errorf("dir path should error")
	}

	// 2000-line truncation.
	var sb strings.Builder
	for i := 1; i <= 2005; i++ {
		fmt.Fprintf(&sb, "line %d\n", i)
	}
	p2005 := filepath.Join(tmp, "many.txt")
	mustWrite(t, p2005, sb.String())
	out, err := callTool(t, tool, map[string]any{"path": p2005})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "showing lines 1-2000 of 2006; use offset=2001 to continue") {
		t.Errorf("2000-line footer missing in:\n%s", out[max(0, len(out)-150):])
	}
	// Multi-digit line padding: total 2006 (width 4) -> "   1| line 1".
	if !strings.Contains(out, "   1| line 1\n") {
		t.Errorf("expected 4-wide padding for line 1")
	}

	// 48 KiB byte truncation with multiple lines.
	var bigLines strings.Builder
	for i := 0; i < 200; i++ {
		bigLines.WriteString(strings.Repeat("x", 500) + "\n")
	}
	p48k := filepath.Join(tmp, "48k.txt")
	mustWrite(t, p48k, bigLines.String())
	out, err = callTool(t, tool, map[string]any{"path": p48k})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "use offset=") || int64(len(out)) > maxReadBytes+256 {
		t.Errorf("48k truncation len=%d tail=%q", len(out), out[max(0, len(out)-100):])
	}

	// Single line > 48 KiB still emitted.
	pSingle := filepath.Join(tmp, "single.txt")
	mustWrite(t, pSingle, strings.Repeat("S", int(maxReadBytes)+500))
	out, err = callTool(t, tool, map[string]any{"path": pSingle})
	if err != nil || !strings.Contains(out, "1| SSSS") {
		t.Errorf("single long line = (len=%d, err=%v)", len(out), err)
	}

	// DefaultImageURL & NewReadTool exact 4 MiB boundary: 4 MiB passes, 4 MiB+1 fails.
	basePNG := pngBytes(t)
	exact4M := make([]byte, maxImageBytes)
	copy(exact4M, basePNG)
	over4M := make([]byte, maxImageBytes+1)
	copy(over4M, basePNG)

	pExact := filepath.Join(tmp, "exact4m.png")
	pOver := filepath.Join(tmp, "over4m.png")
	if err := os.WriteFile(pExact, exact4M, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(pOver, over4M, 0o644); err != nil {
		t.Fatal(err)
	}

	if u, err := DefaultImageURL(context.Background(), pExact); err != nil || !strings.HasPrefix(u, "data:image/png;base64,") {
		t.Errorf("DefaultImageURL 4MiB = (len=%d, err=%v)", len(u), err)
	}
	if _, err := DefaultImageURL(context.Background(), pOver); err == nil || !strings.Contains(err.Error(), "capped at") {
		t.Errorf("DefaultImageURL 4MiB+1 = %v, want capped error", err)
	}
	var gotURL string
	ctx := WithAttachments(context.Background(), func(u string) { gotURL = u })
	if out, err := tool.Handler(ctx, map[string]any{"path": pExact}); err != nil || !strings.Contains(out, "(image attached)") || gotURL == "" {
		t.Errorf("read 4MiB png = (%q, %v, urlLen=%d)", out, err, len(gotURL))
	}
	if _, err := tool.Handler(ctx, map[string]any{"path": pOver}); err == nil || !strings.Contains(err.Error(), "capped at") {
		t.Errorf("read 4MiB+1 png = %v, want capped error", err)
	}
}

func TestGrepAndFindExactBoundariesAndGaps(t *testing.T) {
	// Filtered descriptions.
	ff := func(root string) PathFilter {
		return func(rel string, isDir bool) bool { return !strings.HasPrefix(rel, "ignored") }
	}
	grepFiltered := NewGrepTool(ff)
	findFiltered := NewFindTool(ff)
	if !strings.Contains(grepFiltered.Description, "filtered paths are skipped") {
		t.Errorf("grepFiltered desc = %q", grepFiltered.Description)
	}
	if !strings.Contains(findFiltered.Description, "filtered paths are skipped") {
		t.Errorf("findFiltered desc = %q", findFiltered.Description)
	}

	// Missing pattern / invalid regex / invalid glob.
	if _, err := callTool(t, grepFiltered, map[string]any{}); err == nil {
		t.Errorf("grep missing pattern should error")
	}
	if _, err := callTool(t, grepFiltered, map[string]any{"pattern": "["}); err == nil || !strings.Contains(err.Error(), "invalid pattern") {
		t.Errorf("grep invalid regex = %v", err)
	}
	if _, err := callTool(t, findFiltered, map[string]any{}); err == nil {
		t.Errorf("find missing pattern should error")
	}

	// Default path "." & single-file grep & invalid glob in find.
	tmp := t.TempDir()
	mustWrite(t, filepath.Join(tmp, "a.go"), "matchme\n"+strings.Repeat("L", 600)+" matchme\n")
	mustMkdir(t, filepath.Join(tmp, "sub"))
	mustWrite(t, filepath.Join(tmp, "sub", "b.go"), "matchme\n")
	mustMkdir(t, filepath.Join(tmp, "ignored"))
	mustWrite(t, filepath.Join(tmp, "ignored", "c.go"), "matchme\n")

	t.Chdir(tmp)
	out, err := callTool(t, grepFiltered, map[string]any{"pattern": "matchme"})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(out, "ignored") || !strings.Contains(out, "a.go:1: matchme") || !strings.Contains(out, " ...") {
		t.Errorf("grep default path = %q", out)
	}
	// Single-file grep.
	out, err = callTool(t, grepFiltered, map[string]any{"pattern": "matchme", "path": "sub/b.go"})
	if err != nil || out != "sub/b.go:1: matchme" {
		t.Errorf("single-file grep = (%q, %v)", out, err)
	}
	// Find with path glob sub/*.go, default path ".", and invalid glob.
	out, err = callTool(t, findFiltered, map[string]any{"pattern": "sub/*.go"})
	if err != nil || out != "sub/b.go" {
		t.Errorf("find sub/*.go = (%q, %v), want sub/b.go", out, err)
	}
	out, err = callTool(t, findFiltered, map[string]any{"pattern": "[bad"})
	if err != nil || out != "no matches" {
		t.Errorf("find invalid glob = (%q, %v), want no matches", out, err)
	}

	// Binary NUL boundary: NUL at offset 8191 skipped; NUL at offset 8192 NOT skipped.
	binDir := t.TempDir()
	nulInside := append(bytes.Repeat([]byte("a"), 8191), 0)
	nulInside = append(nulInside, []byte("\nneedle\n")...)
	nulOutside := append(bytes.Repeat([]byte("a"), 8192), '\n')
	nulOutside = append(nulOutside, []byte("needle\n\x00")...)
	os.WriteFile(filepath.Join(binDir, "inside.txt"), nulInside, 0o644)
	os.WriteFile(filepath.Join(binDir, "outside.txt"), nulOutside, 0o644)
	out, err = callTool(t, NewGrepTool(nil), map[string]any{"pattern": "needle", "path": binDir})
	if err != nil || strings.Contains(out, "inside.txt") || !strings.Contains(out, "outside.txt") {
		t.Errorf("binary NUL boundary grep = (%q, %v)", out, err)
	}

	// Exact-boundary grep: 100 matches -> NO truncation marker; 101 matches -> HAS marker.
	grepDir := t.TempDir()
	lines100 := strings.Repeat("hit\n", 100)
	mustWrite(t, filepath.Join(grepDir, "m.txt"), lines100)
	out, err = callTool(t, NewGrepTool(nil), map[string]any{"pattern": "hit", "path": grepDir})
	if err != nil || strings.Contains(out, "truncated") || len(strings.Split(out, "\n")) != 100 {
		t.Errorf("grep 100 matches: truncated=%v lines=%d err=%v", strings.Contains(out, "truncated"), len(strings.Split(out, "\n")), err)
	}
	mustWrite(t, filepath.Join(grepDir, "m.txt"), lines100+"hit\n")
	out, err = callTool(t, NewGrepTool(nil), map[string]any{"pattern": "hit", "path": grepDir})
	if err != nil || !strings.HasSuffix(out, "...[truncated at 100 matches]") || len(strings.Split(out, "\n")) != 101 {
		t.Errorf("grep 101 matches: lines=%d suffix=%q err=%v", len(strings.Split(out, "\n")), out[max(0, len(out)-35):], err)
	}

	// Exact-boundary find: 1000 matches -> NO marker; 1001 matches -> HAS marker.
	findDir := t.TempDir()
	for i := 0; i < 1000; i++ {
		mustWrite(t, filepath.Join(findDir, fmt.Sprintf("f%04d.txt", i)), "")
	}
	// Also add a non-matching file to confirm it does not trigger false truncation.
	mustWrite(t, filepath.Join(findDir, "zzz.other"), "")
	out, err = callTool(t, NewFindTool(nil), map[string]any{"pattern": "*.txt", "path": findDir})
	if err != nil || strings.Contains(out, "truncated") || len(strings.Split(out, "\n")) != 1000 {
		t.Errorf("find 1000 matches: truncated=%v lines=%d err=%v", strings.Contains(out, "truncated"), len(strings.Split(out, "\n")), err)
	}
	mustWrite(t, filepath.Join(findDir, "f1000.txt"), "")
	out, err = callTool(t, NewFindTool(nil), map[string]any{"pattern": "*.txt", "path": findDir})
	if err != nil || !strings.HasSuffix(out, "...[truncated at 1000 results]") || len(strings.Split(out, "\n")) != 1001 {
		t.Errorf("find 1001 matches: lines=%d err=%v", len(strings.Split(out, "\n")), err)
	}
}

func TestDeleteWriteEditLsGaps(t *testing.T) {
	del := NewDeleteTool()
	wr := NewWriteTool()
	ed := NewEditTool()
	ls := NewLsTool()

	// Delete: missing path, non-existent, dangling symlink, relative ancestors, recursive on file, sibling prefix collision.
	if _, err := callTool(t, del, map[string]any{}); err == nil {
		t.Errorf("delete missing path should error")
	}
	if _, err := callTool(t, del, map[string]any{"path": filepath.Join(t.TempDir(), "nope")}); err == nil {
		t.Errorf("delete non-existent should error")
	}

	parent := t.TempDir()
	work := filepath.Join(parent, "work")
	work2 := filepath.Join(parent, "work2")
	mustMkdir(t, work)
	mustMkdir(t, work2)
	mustWrite(t, filepath.Join(work2, "a.txt"), "hi")
	t.Chdir(work)

	// Sibling prefix collision: work2 starts with work, must NOT be treated as containing cwd!
	if containsCwd(work2) {
		t.Errorf("containsCwd(%q) = true when cwd is %q", work2, work)
	}
	if out, err := callTool(t, del, map[string]any{"path": work2, "recursive": true}); err != nil || !strings.Contains(out, "deleted directory") {
		t.Errorf("delete sibling dir = (%q, %v)", out, err)
	}
	// Relative cwd ancestors refused.
	for _, rel := range []string{".", ".."} {
		if _, err := callTool(t, del, map[string]any{"path": rel, "recursive": true}); err == nil || !strings.Contains(err.Error(), "refusing to delete") {
			t.Errorf("delete %q = %v, want refusing to delete", rel, err)
		}
	}
	// Dangling symlink deleted cleanly.
	dangling := filepath.Join(work, "dangling")
	if err := os.Symlink(filepath.Join(work, "does-not-exist"), dangling); err != nil {
		t.Fatal(err)
	}
	if _, err := callTool(t, del, map[string]any{"path": dangling}); err != nil {
		t.Errorf("delete dangling symlink = %v", err)
	}
	// recursive: true on regular file deletes file.
	regFile := filepath.Join(work, "plain.txt")
	mustWrite(t, regFile, "x")
	if out, err := callTool(t, del, map[string]any{"path": regFile, "recursive": true}); err != nil || !strings.Contains(out, "deleted ") {
		t.Errorf("delete recursive on file = (%q, %v)", out, err)
	}

	// Write: empty content, unchanged diff, no display callback, errors.
	if _, err := callTool(t, wr, map[string]any{"content": "a"}); err == nil {
		t.Errorf("write missing path should error")
	}
	if _, err := callTool(t, wr, map[string]any{"path": "x.txt"}); err == nil {
		t.Errorf("write missing content should error")
	}
	emptyP := filepath.Join(work, "empty.txt")
	if out, err := callTool(t, wr, map[string]any{"path": emptyP, "content": ""}); err != nil || !strings.Contains(out, "wrote 0 bytes") {
		t.Errorf("write empty = (%q, %v)", out, err)
	}
	var diffs []string
	ctxDisp := WithDisplay(context.Background(), func(s string) { diffs = append(diffs, s) })
	if _, err := wr.Handler(ctxDisp, map[string]any{"path": emptyP, "content": ""}); err != nil {
		t.Fatal(err)
	}
	if len(diffs) != 1 || !strings.Contains(diffs[0], "(unchanged)") {
		t.Errorf("unchanged diff = %v", diffs)
	}
	// Writing to an existing directory errors.
	if _, err := callTool(t, wr, map[string]any{"path": work, "content": "x"}); err == nil {
		t.Errorf("write to dir should error")
	}

	// Edit: empty new_text deletes old_text; missing args & non-existent file errors; no display callback.
	editP := filepath.Join(work, "ed.txt")
	mustWrite(t, editP, "hello world")
	if out, err := callTool(t, ed, map[string]any{"path": editP, "old_text": " world", "new_text": ""}); err != nil || out != "ok" {
		t.Errorf("edit empty new_text = (%q, %v)", out, err)
	}
	if b, _ := os.ReadFile(editP); string(b) != "hello" {
		t.Errorf("edited content = %q, want hello", b)
	}
	if _, err := callTool(t, ed, map[string]any{"path": "", "old_text": "a"}); err == nil {
		t.Errorf("edit missing path should error")
	}
	if _, err := callTool(t, ed, map[string]any{"path": filepath.Join(work, "missing.txt"), "old_text": "a"}); err == nil {
		t.Errorf("edit missing file should error")
	}

	// Ls: empty dir, default ".", symlink-to-dir, non-existent, exact 500 vs 501 truncation.
	emptyDir := t.TempDir()
	if out, err := callTool(t, ls, map[string]any{"path": emptyDir}); err != nil || out != "" {
		t.Errorf("ls empty dir = (%q, %v)", out, err)
	}
	if _, err := callTool(t, ls, map[string]any{"path": filepath.Join(emptyDir, "nope")}); err == nil {
		t.Errorf("ls non-existent should error")
	}
	// Symlink to dir in ls (os.ReadDir reports DirEntry.IsDir()==false for symlinks).
	subDir := filepath.Join(emptyDir, "realdir")
	mustMkdir(t, subDir)
	if err := os.Symlink(subDir, filepath.Join(emptyDir, "linkdir")); err != nil {
		t.Fatal(err)
	}
	if out, err := callTool(t, ls, map[string]any{"path": emptyDir}); err != nil || out != "linkdir\nrealdir/" {
		t.Errorf("ls symlink-to-dir = (%q, %v), want linkdir\\nrealdir/", out, err)
	}
	// Default path "."
	if out, err := callTool(t, ls, map[string]any{}); err != nil || !strings.Contains(out, "ed.txt") {
		t.Errorf("ls default . = (%q, %v)", out, err)
	}
	// Exact 500 entries -> NO marker; 501 entries -> HAS marker.
	ls500 := t.TempDir()
	for i := 0; i < 500; i++ {
		mustWrite(t, filepath.Join(ls500, fmt.Sprintf("e%03d", i)), "")
	}
	out, err := callTool(t, ls, map[string]any{"path": ls500})
	if err != nil || strings.Contains(out, "truncated") || len(strings.Split(out, "\n")) != 500 {
		t.Errorf("ls 500 = (truncated=%v, lines=%d, err=%v)", strings.Contains(out, "truncated"), len(strings.Split(out, "\n")), err)
	}
	mustWrite(t, filepath.Join(ls500, "e500"), "")
	out, err = callTool(t, ls, map[string]any{"path": ls500})
	if err != nil || !strings.HasSuffix(out, "...[truncated at 500 entries]") || len(strings.Split(out, "\n")) != 501 {
		t.Errorf("ls 501 = (lines=%d, err=%v)", len(strings.Split(out, "\n")), err)
	}
}

func TestSubagentGaps(t *testing.T) {
	// 1. Mutating flag & parent context.Canceled NOT misclassified as timeout.
	srvHang := newScriptServer(t, scriptedReply{hang: 5 * time.Second})
	subTool := NewSubagentTool(&Agent{Endpoint: srvHang.endpoint(), APIKey: "k", Model: "m"})
	if !subTool.Mutating {
		t.Error("subagent tool must be Mutating: true")
	}
	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		time.Sleep(40 * time.Millisecond)
		cancel()
	}()
	_, err := subTool.Handler(ctx, map[string]any{"task": "wait"})
	if err == nil || !errors.Is(err, context.Canceled) || !strings.HasPrefix(err.Error(), "subagent run:") {
		t.Errorf("parent cancel err = %v, want 'subagent run: ... context canceled'", err)
	}

	// 2. Child-to-parent display & image attachment propagation + streaming silence.
	tmp := t.TempDir()
	imgPath := filepath.Join(tmp, "p.png")
	os.WriteFile(imgPath, pngBytes(t), 0o644)
	filePath := filepath.Join(tmp, "out.txt")

	srvProp := newScriptServer(t,
		scriptedReply{tool: "subagent", toolArg: `{"task":"write and view"}`},
		scriptedReply{tool: "write", toolArg: fmt.Sprintf(`{"path":%q,"content":"hi"}`, filePath)},
		scriptedReply{tool: "read", toolArg: fmt.Sprintf(`{"path":%q}`, imgPath)},
		scriptedReply{content: "child done", details: []any{map[string]any{"type": "reasoning.text", "text": "secret child thought"}}},
		scriptedReply{content: "parent done"},
	)
	childAgent := &Agent{
		Endpoint: srvProp.endpoint(),
		APIKey:   "k",
		Model:    "m",
		Tools:    []Tool{NewWriteTool(), NewReadTool(DefaultImageURL)},
	}
	parentAgent := &Agent{
		Endpoint: srvProp.endpoint(),
		APIKey:   "k",
		Model:    "m",
		Tools:    []Tool{NewSubagentTool(childAgent)},
	}
	var displays []string
	var parentReasoning, parentContent strings.Builder
	pCtx := WithDisplay(context.Background(), func(s string) { displays = append(displays, s) })
	pSess := NewSession()
	err = parentAgent.Run(pCtx, pSess, "delegate",
		func(r string) { parentReasoning.WriteString(r) },
		func(c string) { parentContent.WriteString(c) },
		nil, nil, nil,
	)
	if err != nil {
		t.Fatalf("propagation run err = %v", err)
	}
	// Streaming silence: parent callbacks saw only parent's reply, NOT child's reasoning or content.
	if parentReasoning.String() != "" || parentContent.String() != "parent done" {
		t.Errorf("streaming silence violated: reasoning=%q content=%q", parentReasoning.String(), parentContent.String())
	}
	// Display preview (diff from child's write) propagated to parent display.
	if len(displays) == 0 || !strings.Contains(displays[0], "[diff:") {
		t.Errorf("child display not propagated: %v", displays)
	}
	// Image attachment from child's read propagated into parent's tool message.
	foundImagePart := false
	for _, m := range pSess.Messages {
		if m["role"] == "tool" {
			if parts, ok := m["content"].([]any); ok {
				for _, p := range parts {
					if pm, ok := p.(map[string]any); ok && pm["type"] == "image_url" {
						foundImagePart = true
					}
				}
			}
		}
	}
	if !foundImagePart {
		t.Errorf("child image attachment not propagated to parent tool message: %#v", pSess.Messages)
	}

	// 3. End-to-end recursive delegation refusal (child has subagent tool in registry).
	srvRec := newScriptServer(t,
		scriptedReply{tool: "subagent", toolArg: `{"task":"nested"}`},
		scriptedReply{content: "handled refusal"},
	)
	recAgent := &Agent{Endpoint: srvRec.endpoint(), APIKey: "k", Model: "m"}
	recTool := NewSubagentTool(recAgent)
	recAgent.Tools = []Tool{recTool}

	out, err := recTool.Handler(context.Background(), map[string]any{"task": "outer"})
	if err != nil || out != "handled refusal" {
		t.Fatalf("recursive refusal = (%q, %v)", out, err)
	}
	if srvRec.reqCount() != 2 {
		t.Fatalf("recursive refusal reqCount = %d, want 2 (no 3rd grandchild LLM call)", srvRec.reqCount())
	}
	// Verify child received the recursive refusal error as tool result in req 1.
	var sawRefusal bool
	for _, m := range reqMessages(t, srvRec.request(t, 1)) {
		if m["role"] == "tool" {
			if s, _ := m["content"].(string); strings.Contains(s, "recursive delegation is not supported") {
				sawRefusal = true
			}
		}
	}
	if !sawRefusal {
		t.Errorf("child did not receive recursive delegation refusal")
	}
}

// ===========================================================================
// 9. Compaction, Checkpoint/Rollback & Utilities
// ===========================================================================

func TestCompactionSplitTurnZeroHistoryAndPartialFailureAtomicity(t *testing.T) {
	// 1. isSplitTurn && len(historyMsgs) == 0 with empty Summary and with existing Summary.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		writeSSEChunks(w,
			map[string]any{"choices": []any{map[string]any{"delta": map[string]any{"content": "### Original Request\nSplit prefix"}}}},
			map[string]any{"choices": []any{map[string]any{"delta": map[string]any{}, "finish_reason": "stop"}}},
			map[string]any{"choices": []any{}, "usage": map[string]any{"prompt_tokens": 50, "completion_tokens": 10}},
		)
	}))
	defer srv.Close()

	ag := &Agent{Endpoint: srv.URL, APIKey: "k", Model: "m", ContextWindow: 4000}
	plan := &compactionPlan{
		isSplitTurn: true,
		historyMsgs: nil,
		turnPrefixMsgs: []map[string]any{
			{"role": "user", "content": "big task"},
			{"role": "assistant", "content": "step 1"},
		},
		keptMsgs:     []map[string]any{{"role": "assistant", "content": "step 2"}},
		tokensBefore: 1200,
	}

	// Empty prior summary.
	sEmpty := &Session{Messages: append(append([]map[string]any{}, plan.turnPrefixMsgs...), plan.keptMsgs...)}
	res, err := ag.executeCompaction(context.Background(), sEmpty, plan, "focus", nil)
	if err != nil {
		t.Fatalf("split zero-history empty summary err = %v", err)
	}
	if res.Summary != "### Original Request\nSplit prefix" {
		t.Errorf("summary = %q", res.Summary)
	}

	// Existing prior summary.
	sPrior := &Session{
		Messages:   append(append([]map[string]any{}, plan.turnPrefixMsgs...), plan.keptMsgs...),
		Compaction: CompactionState{Summary: "## Goal\nExisting", Count: 1},
	}
	res, err = ag.executeCompaction(context.Background(), sPrior, plan, "", nil)
	if err != nil {
		t.Fatalf("split zero-history prior summary err = %v", err)
	}
	if !strings.Contains(res.Summary, "## Goal\nExisting") || !strings.Contains(res.Summary, "## Current Turn Context") {
		t.Errorf("merged summary = %q", res.Summary)
	}

	// 2. Two-call partial failure atomicity: 1st call succeeds with usage, 2nd fails ->
	// s.Messages & s.Compaction unchanged, 1st call's Usage IS kept!
	var callNum int32
	srvPart := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := atomic.AddInt32(&callNum, 1)
		if n == 1 {
			writeSSEChunks(w,
				map[string]any{"choices": []any{map[string]any{"delta": map[string]any{"content": "## Goal\nHistory ok"}}}},
				map[string]any{"choices": []any{map[string]any{"delta": map[string]any{}, "finish_reason": "stop"}}},
				map[string]any{"choices": []any{}, "usage": map[string]any{"prompt_tokens": 77, "completion_tokens": 11}},
			)
			return
		}
		http.Error(w, "second call failed", http.StatusBadRequest)
	}))
	defer srvPart.Close()

	agPart := &Agent{Endpoint: srvPart.URL, APIKey: "k", Model: "m", ContextWindow: 4000}
	sPart := &Session{
		Messages: []map[string]any{
			{"role": "user", "content": "old u"},
			{"role": "assistant", "content": "old a"},
			{"role": "user", "content": "cur u"},
			{"role": "assistant", "content": "cur a1"},
			{"role": "assistant", "content": "cur a2"},
		},
		Compaction: CompactionState{Summary: "orig", Count: 1},
	}
	plan2 := &compactionPlan{
		isSplitTurn:    true,
		historyMsgs:    sPart.Messages[:2],
		turnPrefixMsgs: sPart.Messages[2:4],
		keptMsgs:       sPart.Messages[4:],
		tokensBefore:   500,
	}
	_, err = agPart.executeCompaction(context.Background(), sPart, plan2, "", nil)
	if err == nil || !strings.Contains(err.Error(), "second call failed") {
		t.Fatalf("expected 2nd call failure, got %v", err)
	}
	if len(sPart.Messages) != 5 || sPart.Compaction.Summary != "orig" || sPart.Compaction.Count != 1 {
		t.Errorf("partial failure mutated session: len=%d compaction=%+v", len(sPart.Messages), sPart.Compaction)
	}
	if sPart.Usage.PromptTokens != 77 || sPart.Usage.CompletionTokens != 11 {
		t.Errorf("1st call usage not preserved: %+v", sPart.Usage)
	}
}

func TestSummarizeCallEmptyAndExtraFiltering(t *testing.T) {
	var gotReq map[string]any
	var calls int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := atomic.AddInt32(&calls, 1)
		json.NewDecoder(r.Body).Decode(&gotReq)
		if n == 1 {
			writeSSEChunks(w,
				map[string]any{"choices": []any{map[string]any{"delta": map[string]any{"content": "   "}}}},
				map[string]any{"choices": []any{map[string]any{"delta": map[string]any{}, "finish_reason": "stop"}}},
			)
			return
		}
		writeSSEChunks(w,
			map[string]any{"choices": []any{map[string]any{"delta": map[string]any{"content": "good summary"}}}},
			map[string]any{"choices": []any{map[string]any{"delta": map[string]any{}, "finish_reason": "stop"}}},
		)
	}))
	defer srv.Close()

	ag := &Agent{
		Endpoint: srv.URL,
		APIKey:   "k",
		Model:    "main-model",
		Compaction: CompactionConfig{
			Model:            "summary-model",
			SummaryMaxTokens: 512,
		},
		Extra: map[string]any{
			"model":      "hijack",
			"max_tokens": 99999,
			"provider":   map[string]any{"order": []string{"fast"}},
		},
	}

	// Empty/whitespace summary returns error.
	if _, err := ag.summarizeCall(context.Background(), NewSession(), "p", nil); err == nil || !strings.Contains(err.Error(), "compaction summary was empty") {
		t.Errorf("empty summary err = %v", err)
	}

	// Valid summary verifies model override, SummaryMaxTokens, and Extra reserved-key filtering.
	sum, err := ag.summarizeCall(context.Background(), NewSession(), "p", nil)
	if err != nil || sum != "good summary" {
		t.Fatalf("summarizeCall = (%q, %v)", sum, err)
	}
	if gotReq["model"] != "summary-model" || gotReq["max_tokens"] != float64(512) {
		t.Errorf("model=%v max_tokens=%v", gotReq["model"], gotReq["max_tokens"])
	}
	if gotReq["provider"] == nil {
		t.Errorf("non-reserved Extra key 'provider' missing")
	}
}

func TestPlanOverflowCompactionSerializeFileOpsAndOverflowRules(t *testing.T) {
	// planOverflowCompaction halving fallback.
	ag := &Agent{ContextWindow: 10000, Compaction: CompactionConfig{KeepRecentTokens: 4000}}
	// Total tokens ~ 1500: keep=4000 fails, keep/2=2000 fails, keep/4=1000 succeeds!
	s := &Session{
		Messages: []map[string]any{
			{"role": "user", "content": strings.Repeat("a", 1600)},      // ~404 tok
			{"role": "assistant", "content": strings.Repeat("b", 1600)}, // ~404 tok
			{"role": "user", "content": strings.Repeat("c", 1600)},      // ~404 tok
			{"role": "assistant", "content": strings.Repeat("d", 1600)}, // ~404 tok
		},
	}
	plan := ag.planOverflowCompaction(s)
	if plan == nil || (len(plan.historyMsgs)+len(plan.turnPrefixMsgs)) == 0 || len(plan.keptMsgs) == 0 {
		t.Fatalf("planOverflowCompaction = %+v, want non-nil cut via halving fallback", plan)
	}
	// Nothing to compact returns nil.
	if ag.planOverflowCompaction(NewSession()) != nil {
		t.Errorf("empty session planOverflowCompaction should be nil")
	}

	// serializeMessages omission banner, single giant entry, tiny maxBytes, malformed tool, no tool_call_id, multimodal images.
	if got := serializeMessages(nil, 100); got != "" {
		t.Errorf("empty serializeMessages = %q", got)
	}
	msgs := []map[string]any{
		{"role": "user", "content": strings.Repeat("1", 100)},
		{"role": "assistant", "tool_calls": []any{"bad-tc"}},
		{"role": "tool", "content": []any{
			map[string]any{"type": "text", "text": strings.Repeat("T", 80)},
			map[string]any{"type": "image_url", "image_url": map[string]any{"url": "data:image/png;base64,abc"}},
			map[string]any{"type": "image_url", "image_url": map[string]any{"url": "data:image/png;base64,def"}},
			"non-map-part",
		}},
	}
	// Omission banner when older entries dropped.
	ser := serializeMessages(msgs, 180)
	if !strings.HasPrefix(ser, "[...earlier transcript omitted due to size...]") {
		t.Errorf("expected omission banner, got: %q", ser)
	}
	if !strings.Contains(ser, "[image omitted]") {
		t.Errorf("expected [image omitted] in %q", ser)
	}
	// Single newest entry exceeds maxBytes with multiple entries.
	serGiant := serializeMessages(msgs, 90)
	if !strings.HasPrefix(serGiant, "[...earlier transcript omitted due to size...]") || !strings.HasSuffix(serGiant, " ...[truncated]") {
		t.Errorf("giant multi-entry serialize = %q", serGiant)
	}
	// Single entry exceeding tiny maxBytes <= len(" ...[truncated]").
	serTiny := serializeMessages([]map[string]any{{"role": "user", "content": "abcdefghijklmnopqrstuvwxyz"}}, 10)
	if len(serTiny) > 10 {
		t.Errorf("tiny maxBytes len=%d > 10: %q", len(serTiny), serTiny)
	}
	// Malformed tool call name in full serialization.
	serAll := serializeMessages(msgs, 0)
	if !strings.Contains(serAll, "(malformed)()") || !strings.Contains(serAll, "[Tool result]: ") {
		t.Errorf("serAll = %q", serAll)
	}

	// extractFileOps: delete, non-file tools, malformed args, empty path, nil msg.
	ro, mod := extractFileOps([]map[string]any{
		nil,
		{"role": "user", "content": "hi"},
		{"role": "assistant", "tool_calls": []any{
			batchCall("1", "read", `{"path":"a.go"}`),
			batchCall("2", "delete", `{"path":"a.go"}`),
			batchCall("3", "delete", `{"path":"b.go"}`),
			batchCall("4", "exec", `{"command":"ls"}`),
			batchCall("5", "read", `{invalid json`),
			batchCall("6", "write", `{"path":"   "}`),
			batchCall("7", "read", `{"path":"c.go"}`),
		}},
	}, CompactionState{ReadFiles: []string{"prev.go"}, ModifiedFiles: []string{"prevmod.go"}})
	if !reflect.DeepEqual(ro, []string{"c.go", "prev.go"}) || !reflect.DeepEqual(mod, []string{"a.go", "b.go", "prevmod.go"}) {
		t.Errorf("extractFileOps = (ro=%v, mod=%v)", ro, mod)
	}

	// isContextOverflow: non-*APIError, nonOverflowPatterns precedence, silent overflow boundaries.
	if !isContextOverflow(errors.New("request payload is too large"), "", Usage{}, false, 1000) {
		t.Errorf("plain error overflow should be true")
	}
	if isContextOverflow(&APIError{StatusCode: 400, Status: "400", Body: "rate limit: token count exceeds limit"}, "", Usage{}, false, 1000) {
		t.Errorf("nonOverflowPatterns should take precedence over overflowPatterns")
	}
	// Silent overflow boundaries.
	if !isContextOverflow(nil, "length", Usage{PromptTokens: 1000, CompletionTokens: 0}, true, 1000) {
		t.Errorf("silent overflow at exact window should be true")
	}
	if isContextOverflow(nil, "length", Usage{PromptTokens: 999, CompletionTokens: 0}, true, 1000) {
		t.Errorf("silent overflow below window should be false")
	}
	if isContextOverflow(nil, "length", Usage{PromptTokens: 1000, CompletionTokens: 1}, true, 1000) {
		t.Errorf("silent overflow with completion > 0 should be false")
	}
	if isContextOverflow(nil, "length", Usage{PromptTokens: 1000, CompletionTokens: 0}, false, 1000) {
		t.Errorf("silent overflow with non-empty msg should be false")
	}
	if isContextOverflow(nil, "length", Usage{PromptTokens: 1000, CompletionTokens: 0}, true, 0) {
		t.Errorf("silent overflow with window == 0 should be false")
	}
}

func TestCheckpointRollbackFormatAndUtilities(t *testing.T) {
	// nil Session Checkpoint/Rollback must not panic.
	var nilS *Session
	cpNil := nilS.Checkpoint()
	nilS.Rollback(cpNil)

	// Empty session & LastContextTokens / LastUsageMsgCount restoration + double Rollback.
	s := NewSession()
	cpEmpty := s.Checkpoint()
	s.Messages = append(s.Messages, map[string]any{"role": "user", "content": "x"})
	s.LastContextTokens = 500
	s.LastUsageMsgCount = 1
	s.Usage.PromptTokens = 500
	cp1 := s.Checkpoint()

	s.Messages = append(s.Messages, map[string]any{"role": "assistant", "content": "y"})
	s.LastContextTokens = 900
	s.LastUsageMsgCount = 2
	s.Usage.PromptTokens = 900

	s.Rollback(cp1)
	if len(s.Messages) != 1 || s.LastContextTokens != 500 || s.LastUsageMsgCount != 1 || s.Usage.PromptTokens != 900 {
		t.Errorf("after rollback1: len=%d last=%d count=%d usage=%d", len(s.Messages), s.LastContextTokens, s.LastUsageMsgCount, s.Usage.PromptTokens)
	}
	// Mutate again and rollback a second time to same checkpoint.
	s.Messages = append(s.Messages, map[string]any{"role": "assistant", "content": "z"})
	s.Rollback(cp1)
	if len(s.Messages) != 1 {
		t.Errorf("second rollback len=%d, want 1", len(s.Messages))
	}
	// Rollback to zero checkpoint sets Messages = nil.
	s.Rollback(SessionCheckpoint{})
	if s.Messages != nil {
		t.Errorf("rollback to zero cp should set Messages=nil, got %v", s.Messages)
	}
	s.Rollback(cpEmpty)
	if len(s.Messages) != 0 {
		t.Errorf("rollback to cpEmpty len=%d", len(s.Messages))
	}

	// formatCompactTokens.
	for _, tc := range []struct {
		in   int64
		want string
	}{
		{0, "~0"},
		{420, "~420"},
		{999, "~999"},
		{1000, "~1k"},
		{1500, "~2k"},
		{12400, "~12k"},
	} {
		if got := formatCompactTokens(tc.in); got != tc.want {
			t.Errorf("formatCompactTokens(%d) = %q, want %q", tc.in, got, tc.want)
		}
	}

	// GroundedPrompt: cwd, os/arch, date.
	gp := GroundedPrompt("BASE")
	cwd, _ := os.Getwd()
	if !strings.HasPrefix(gp, "BASE\n\n") ||
		!strings.Contains(gp, "Current working directory: "+cwd) ||
		!strings.Contains(gp, "Platform: "+runtime.GOOS+"/"+runtime.GOARCH) ||
		!strings.Contains(gp, "Date: "+time.Now().Format("Monday, January 2, 2006")) {
		t.Errorf("GroundedPrompt = %q", gp)
	}

	// diffLines: p > 3, s > 3, 200-byte line truncation, maxOutput = 80.
	oldL := []string{"p1", "p2", "p3", "p4", "old-mid", "s1", "s2", "s3", "s4"}
	newL := []string{"p1", "p2", "p3", "p4", strings.Repeat("Q", 250), "s1", "s2", "s3", "s4"}
	d := diffLines("f.txt", oldL, newL, false)
	if strings.Contains(d, " p1\n") || !strings.Contains(d, " p2\n") || !strings.Contains(d, " p4\n") ||
		!strings.Contains(d, " s1\n") || !strings.Contains(d, " s3\n") || strings.Contains(d, " s4\n") ||
		!strings.Contains(d, " ...\n") {
		t.Errorf("diffLines framing/truncation unexpected:\n%s", d)
	}
	var manyOld, manyNew []string
	for i := 0; i < 100; i++ {
		manyOld = append(manyOld, fmt.Sprintf("o%d", i))
		manyNew = append(manyNew, fmt.Sprintf("n%d", i))
	}
	d80 := diffLines("big.txt", manyOld, manyNew, false)
	if !strings.Contains(d80, "[...diff truncated...]") {
		t.Errorf("diffLines >80 lines missing truncation marker")
	}

	// walkTree: non-existent root, single-file root (filter not called), unreadable dir.
	if err := walkTree(filepath.Join(t.TempDir(), "missing"), nil, func(string) {}); err == nil {
		t.Errorf("walkTree missing root should error")
	}
	singleFile := filepath.Join(t.TempDir(), "one.txt")
	mustWrite(t, singleFile, "hi")
	filterCalled := false
	var walked []string
	err := walkTree(singleFile, func(string, bool) bool { filterCalled = true; return false }, func(p string) { walked = append(walked, p) })
	if err != nil || filterCalled || !reflect.DeepEqual(walked, []string{singleFile}) {
		t.Errorf("walkTree single file = (err=%v, filterCalled=%v, walked=%v)", err, filterCalled, walked)
	}
	if os.Geteuid() != 0 {
		unreadableDir := t.TempDir()
		secret := filepath.Join(unreadableDir, "secret")
		mustMkdir(t, secret)
		mustWrite(t, filepath.Join(secret, "x.txt"), "x")
		os.Chmod(secret, 0o000)
		t.Cleanup(func() { os.Chmod(secret, 0o755) })
		var got []string
		if err := walkTree(unreadableDir, nil, func(p string) { got = append(got, p) }); err != nil || len(got) != 0 {
			t.Errorf("walkTree unreadable dir = (%v, %v)", got, err)
		}
	}

	// SniffImage: GIF and other raster formats.
	gifHeader := []byte("GIF89a\x01\x00\x01\x00\x00\x00\x00;")
	if got := SniffImage(gifHeader); got != "image/gif" {
		t.Errorf("SniffImage(GIF) = %q, want image/gif", got)
	}

	// extractText: multi-line script & style stripped cleanly.
	html := "<div>Top</div>\n<script type=\"text/javascript\">\nfunction f() {\n  return 1 < 2;\n}\n</script>\n<style>\n.a {\n  display: none;\n}\n</style>\n<p>Bottom   Text</p>"
	if got := extractText(html); got != "Top\nBottom Text" {
		t.Errorf("extractText multiline = %q, want %q", got, "Top\nBottom Text")
	}
}
