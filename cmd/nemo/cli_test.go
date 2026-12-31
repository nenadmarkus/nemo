package main

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"flag"
	"fmt"
	"image"
	"image/color"
	"image/gif"
	"image/jpeg"
	"image/png"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/deepteams/webp"
	"golang.org/x/image/bmp"
	xwebp "golang.org/x/image/webp"

	"nemo"
)

// ---------------------------------------------------------------------------
// Test helpers.
// ---------------------------------------------------------------------------

// syncBuffer is a concurrency-safe bytes.Buffer for capturing stdout/stderr
// while runCLI runs in a goroutine under -race.
type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func waitForOutput(t *testing.T, buf *syncBuffer, substr string, timeout time.Duration) string {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		s := buf.String()
		if strings.Contains(s, substr) {
			return s
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %q in output:\n%s", substr, buf.String())
	return ""
}

func waitForCount(t *testing.T, buf *syncBuffer, substr string, want int, timeout time.Duration) string {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		s := buf.String()
		if strings.Count(s, substr) >= want {
			return s
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %d occurrences of %q in output:\n%s", want, substr, buf.String())
	return ""
}

func makeSolidImage(w, h int) *image.RGBA {
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	c := color.RGBA{R: 40, G: 120, B: 200, A: 255}
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			img.SetRGBA(x, y, c)
		}
	}
	return img
}

func decodeWebPDataURL(t *testing.T, dataURL string) image.Image {
	t.Helper()
	const prefix = "data:image/webp;base64,"
	if !strings.HasPrefix(dataURL, prefix) {
		t.Fatalf("data URL missing prefix %q: %.40q", prefix, dataURL)
	}
	raw, err := base64.StdEncoding.DecodeString(strings.TrimPrefix(dataURL, prefix))
	if err != nil {
		t.Fatalf("invalid base64 payload: %v", err)
	}
	img, err := xwebp.Decode(bytes.NewReader(raw))
	if err != nil {
		t.Fatalf("payload is not valid WebP: %v", err)
	}
	return img
}

// writeTestCertFiles generates a self-signed localhost ECDSA certificate and
// writes combined.pem, cert.pem, and key.pem into dir.
func writeTestCertFiles(t *testing.T, dir string) (combined, certPath, keyPath string) {
	t.Helper()
	priv, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: "127.0.0.1"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature | x509.KeyUsageKeyEncipherment,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		IPAddresses:  []net.IP{net.ParseIP("127.0.0.1")},
		DNSNames:     []string{"localhost"},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &priv.PublicKey, priv)
	if err != nil {
		t.Fatal(err)
	}
	keyDER, err := x509.MarshalECPrivateKey(priv)
	if err != nil {
		t.Fatal(err)
	}
	certPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	keyPEM := pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER})

	combined = filepath.Join(dir, "combined.pem")
	certPath = filepath.Join(dir, "cert.pem")
	keyPath = filepath.Join(dir, "key.pem")
	mustWrite(t, combined, string(certPEM)+string(keyPEM))
	mustWrite(t, certPath, string(certPEM))
	mustWrite(t, keyPath, string(keyPEM))
	return combined, certPath, keyPath
}

func sseTextResponse(content string) string {
	b, _ := json.Marshal(content)
	return fmt.Sprintf("data: {\"choices\":[{\"delta\":{\"content\":%s}}]}\n\n"+
		"data: {\"choices\":[{\"delta\":{},\"finish_reason\":\"stop\"}]}\n\n"+
		"data: [DONE]\n\n", b)
}

// ---------------------------------------------------------------------------
// 1. webpImageURL tests.
// ---------------------------------------------------------------------------

func TestWebpImageURLErrors(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()

	// Missing file -> OS error.
	missing := filepath.Join(dir, "does-not-exist.png")
	_, err := webpImageURL(ctx, missing)
	if err == nil || !errors.Is(err, os.ErrNotExist) {
		t.Errorf("missing file: got err=%v, want os.ErrNotExist", err)
	}

	// Non-image file -> "not a supported image".
	textFile := filepath.Join(dir, "not-an-image.png")
	mustWrite(t, textFile, "plain text pretending to be png")
	_, err = webpImageURL(ctx, textFile)
	if err == nil || !strings.Contains(err.Error(), "not a supported image") {
		t.Errorf("non-image file: got err=%v, want 'not a supported image'", err)
	}

	// Corrupt file with PNG header -> decode error.
	corruptPNG := filepath.Join(dir, "corrupt.png")
	if err := os.WriteFile(corruptPNG, []byte("\x89PNG\r\n\x1a\nnot-valid-png-chunks"), 0o644); err != nil {
		t.Fatal(err)
	}
	_, err = webpImageURL(ctx, corruptPNG)
	if err == nil || !strings.Contains(err.Error(), "decode image") {
		t.Errorf("corrupt PNG: got err=%v, want 'decode image'", err)
	}
}

func TestWebpImageURLFormats(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	src := makeSolidImage(24, 16)

	formats := []struct {
		name   string
		encode func(io.Writer, image.Image) error
	}{
		{"png", func(w io.Writer, img image.Image) error { return png.Encode(w, img) }},
		{"jpg", func(w io.Writer, img image.Image) error { return jpeg.Encode(w, img, &jpeg.Options{Quality: 90}) }},
		{"gif", func(w io.Writer, img image.Image) error { return gif.Encode(w, img, nil) }},
		{"bmp", func(w io.Writer, img image.Image) error { return bmp.Encode(w, img) }},
		{"webp", func(w io.Writer, img image.Image) error {
			return webp.Encode(w, img, &webp.EncoderOptions{Quality: 80, Method: 1})
		}},
	}

	for _, tc := range formats {
		t.Run(tc.name, func(t *testing.T) {
			p := filepath.Join(dir, "sample."+tc.name)
			var buf bytes.Buffer
			if err := tc.encode(&buf, src); err != nil {
				t.Fatalf("encode %s: %v", tc.name, err)
			}
			if err := os.WriteFile(p, buf.Bytes(), 0o644); err != nil {
				t.Fatal(err)
			}
			gotURL, err := webpImageURL(ctx, p)
			if err != nil {
				t.Fatalf("webpImageURL(%s): %v", tc.name, err)
			}
			decoded := decodeWebPDataURL(t, gotURL)
			b := decoded.Bounds()
			if b.Dx() != 24 || b.Dy() != 16 {
				t.Errorf("%s dims = %dx%d, want 24x16", tc.name, b.Dx(), b.Dy())
			}
		})
	}
}

func TestWebpImageURLResize(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()

	cases := []struct {
		name         string
		inW, inH     int
		wantW, wantH int
	}{
		{"landscape", 2400, 600, 2000, 500},
		{"portrait", 600, 2400, 500, 2000},
		{"exact_boundary", 2000, 2000, 2000, 2000},
		{"extreme_wide", 3000, 1, 2000, 1},
		{"extreme_tall", 1, 3000, 1, 2000},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			p := filepath.Join(dir, tc.name+".png")
			// Use fast solid RGBA image encoded as PNG.
			img := image.NewRGBA(image.Rect(0, 0, tc.inW, tc.inH))
			var buf bytes.Buffer
			enc := png.Encoder{CompressionLevel: png.NoCompression}
			if err := enc.Encode(&buf, img); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(p, buf.Bytes(), 0o644); err != nil {
				t.Fatal(err)
			}
			gotURL, err := webpImageURL(ctx, p)
			if err != nil {
				t.Fatalf("webpImageURL(%s %dx%d): %v", tc.name, tc.inW, tc.inH, err)
			}
			decoded := decodeWebPDataURL(t, gotURL)
			b := decoded.Bounds()
			if b.Dx() != tc.wantW || b.Dy() != tc.wantH {
				t.Errorf("%s dims = %dx%d, want %dx%d", tc.name, b.Dx(), b.Dy(), tc.wantW, tc.wantH)
			}
		})
	}
}

// ---------------------------------------------------------------------------
// 2. Plain REPL mode, TUI dispatch, & signal handling.
// ---------------------------------------------------------------------------

func TestREPLBasicAndMultiTurnContinuity(t *testing.T) {
	var mu sync.Mutex
	var requests [][]map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Messages []map[string]any `json:"messages"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Errorf("decode req: %v", err)
			http.Error(w, "bad", 400)
			return
		}
		mu.Lock()
		requests = append(requests, req.Messages)
		n := len(requests)
		mu.Unlock()

		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, sseTextResponse(fmt.Sprintf("reply-%d", n)))
	}))
	defer srv.Close()

	// Non-TTY fallback (piped stdin), custom system_prompt, blank lines ignored,
	// multi-turn continuity, and "exit".
	cfgJSON := fmt.Sprintf(`{"base_url":%q,"model":"test-m","api_key":"k","system_prompt":"be terse"}`, srv.URL+"/chat/completions")
	var stdout, stderr syncBuffer
	code := runCLI([]string{"-config", cfgJSON}, cliDeps{
		stdin:  strings.NewReader("\n   \nfirst turn\n\nsecond turn\nexit\nshould-not-run\n"),
		stdout: &stdout,
		stderr: &stderr,
		sigCh:  make(chan os.Signal, 1),
		isTTY:  func() bool { return false },
	})
	if code != 0 {
		t.Fatalf("exit code = %d, want 0\nstderr:\n%s", code, stderr.String())
	}

	out := stdout.String()
	for _, want := range []string{
		"nemo: turn-based coding assistant",
		"nemo: model=test-m base=" + srv.URL + "/chat/completions",
		"nemo: custom system prompt in effect",
		"reply-1",
		"reply-2",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("stdout missing %q:\n%s", want, out)
		}
	}

	mu.Lock()
	defer mu.Unlock()
	if len(requests) != 2 {
		t.Fatalf("got %d upstream requests, want 2 (blank lines and post-exit ignored)", len(requests))
	}
	// Verify second request carries first turn's user + assistant messages.
	var userContents, assistantContents []string
	for _, m := range requests[1] {
		role, _ := m["role"].(string)
		content, _ := m["content"].(string)
		switch role {
		case "user":
			userContents = append(userContents, content)
		case "assistant":
			assistantContents = append(assistantContents, content)
		}
	}
	if !reflect.DeepEqual(userContents, []string{"first turn", "second turn"}) {
		t.Errorf("turn 2 user history = %q, want [first turn, second turn]", userContents)
	}
	if !reflect.DeepEqual(assistantContents, []string{"reply-1"}) {
		t.Errorf("turn 2 assistant history = %q, want [reply-1]", assistantContents)
	}
}

func TestREPLPlainFlagQuitEOFAndDefaultPromptBanner(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, sseTextResponse("ok"))
	}))
	defer srv.Close()

	cfgJSON := fmt.Sprintf(`{"base_url":%q,"model":"m","api_key":"k"}`, srv.URL+"/chat/completions")

	// Explicit -plain bypasses TUI even when isTTY() returns true; "quit" exits 0;
	// no custom system prompt banner when system_prompt is empty.
	tuiCalled := false
	var stdout, stderr syncBuffer
	code := runCLI([]string{"-config", cfgJSON, "-plain"}, cliDeps{
		stdin:  strings.NewReader("quit\n"),
		stdout: &stdout,
		stderr: &stderr,
		sigCh:  make(chan os.Signal, 1),
		isTTY:  func() bool { return true },
		runTUI: func(*nemo.Agent) error { tuiCalled = true; return nil },
	})
	if code != 0 {
		t.Fatalf("-plain quit exit code = %d, want 0", code)
	}
	if tuiCalled {
		t.Error("-plain should not invoke TUI")
	}
	if strings.Contains(stdout.String(), "custom system prompt in effect") {
		t.Errorf("unexpected custom prompt banner:\n%s", stdout.String())
	}

	// EOF exits 0.
	stdout = syncBuffer{}
	stderr = syncBuffer{}
	code = runCLI([]string{"-config", cfgJSON}, cliDeps{
		stdin:  strings.NewReader(""),
		stdout: &stdout,
		stderr: &stderr,
		sigCh:  make(chan os.Signal, 1),
		isTTY:  func() bool { return false },
	})
	if code != 0 {
		t.Fatalf("EOF exit code = %d, want 0", code)
	}

	// TUI path when isTTY() == true and neither -plain nor -task.
	var gotAgent *nemo.Agent
	code = runCLI([]string{"-config", cfgJSON}, cliDeps{
		stdin:  strings.NewReader(""),
		stdout: &stdout,
		stderr: &stderr,
		isTTY:  func() bool { return true },
		runTUI: func(ag *nemo.Agent) error { gotAgent = ag; return nil },
	})
	if code != 0 || gotAgent == nil || gotAgent.Model != "m" {
		t.Fatalf("TUI success: code=%d agent=%v", code, gotAgent)
	}

	stderr = syncBuffer{}
	code = runCLI([]string{"-config", cfgJSON}, cliDeps{
		stdin:  strings.NewReader(""),
		stdout: &stdout,
		stderr: &stderr,
		isTTY:  func() bool { return true },
		runTUI: func(*nemo.Agent) error { return errors.New("tui boom") },
	})
	if code != 1 || !strings.Contains(stderr.String(), "tui boom") {
		t.Fatalf("TUI error: code=%d stderr=%q", code, stderr.String())
	}
}

func TestREPLIdleSignalHandling(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, sseTextResponse("pong"))
	}))
	defer srv.Close()

	cfgJSON := fmt.Sprintf(`{"base_url":%q,"model":"m","api_key":"k"}`, srv.URL+"/chat/completions")
	pr, pw := io.Pipe()
	defer pw.Close()
	sigCh := make(chan os.Signal, 2)
	var stdout, stderr syncBuffer

	done := make(chan int, 1)
	go func() {
		done <- runCLI([]string{"-config", cfgJSON}, cliDeps{
			stdin:  pr,
			stdout: &stdout,
			stderr: &stderr,
			sigCh:  sigCh,
			isTTY:  func() bool { return false },
		})
	}()

	// Wait for first prompt.
	waitForCount(t, &stdout, "> ", 1, 2*time.Second)

	// 1st idle SIGINT -> prints hint to stderr, stays alive, reprints prompt.
	sigCh <- os.Interrupt
	waitForCount(t, &stderr, "(to quit: Ctrl+D or \"exit\"", 1, 2*time.Second)
	waitForCount(t, &stdout, "> ", 2, 2*time.Second)

	// Enter a real prompt -> resets idleInterrupts.
	fmt.Fprintln(pw, "ping")
	waitForOutput(t, &stdout, "pong", 2*time.Second)
	waitForCount(t, &stdout, "> ", 3, 2*time.Second)

	// Another single SIGINT should still print hint (not exit!) because counter reset.
	sigCh <- os.Interrupt
	waitForCount(t, &stderr, "(to quit: Ctrl+D or \"exit\"", 2, 2*time.Second)
	waitForCount(t, &stdout, "> ", 4, 2*time.Second)

	// 2nd consecutive SIGINT -> prints "bye" and exits 0.
	sigCh <- os.Interrupt
	select {
	case code := <-done:
		if code != 0 {
			t.Fatalf("exit code = %d, want 0", code)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("REPL did not exit on 2nd consecutive idle SIGINT")
	}
	if !strings.Contains(stdout.String(), "bye") {
		t.Errorf("stdout missing 'bye':\n%s", stdout.String())
	}
}

func TestREPLActiveTurnInterruptAndRollback(t *testing.T) {
	var mu sync.Mutex
	var reqCount int
	var secondReqMsgs []map[string]any
	inFirstTurn := make(chan struct{})

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Messages []map[string]any `json:"messages"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		mu.Lock()
		reqCount++
		n := reqCount
		if n == 2 {
			secondReqMsgs = req.Messages
		}
		mu.Unlock()

		if n == 1 {
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(http.StatusOK)
			if fl, ok := w.(http.Flusher); ok {
				fl.Flush()
			}
			close(inFirstTurn)
			<-r.Context().Done()
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, sseTextResponse("second-ok"))
	}))
	defer srv.Close()

	cfgJSON := fmt.Sprintf(`{"base_url":%q,"model":"m","api_key":"k"}`, srv.URL+"/chat/completions")
	pr, pw := io.Pipe()
	defer pw.Close()
	sigCh := make(chan os.Signal, 2)
	var stdout, stderr syncBuffer

	done := make(chan int, 1)
	go func() {
		done <- runCLI([]string{"-config", cfgJSON}, cliDeps{
			stdin:  pr,
			stdout: &stdout,
			stderr: &stderr,
			sigCh:  sigCh,
			isTTY:  func() bool { return false },
		})
	}()

	waitForCount(t, &stdout, "> ", 1, 2*time.Second)
	fmt.Fprintln(pw, "cancelled-turn")
	select {
	case <-inFirstTurn:
	case <-time.After(2 * time.Second):
		t.Fatal("upstream never received turn 1")
	}

	// Send SIGINT during active turn -> cancels, rolls back, prints notice, stays alive.
	sigCh <- os.Interrupt
	waitForOutput(t, &stderr, "[interrupted; turn dropped]", 2*time.Second)
	waitForCount(t, &stdout, "> ", 2, 2*time.Second)

	// Run a subsequent turn and verify cancelled turn was rolled back.
	fmt.Fprintln(pw, "good-turn")
	waitForOutput(t, &stdout, "second-ok", 2*time.Second)
	waitForCount(t, &stdout, "> ", 3, 2*time.Second)

	fmt.Fprintln(pw, "exit")
	select {
	case code := <-done:
		if code != 0 {
			t.Fatalf("exit code = %d, want 0", code)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("REPL did not exit")
	}

	mu.Lock()
	defer mu.Unlock()
	for _, m := range secondReqMsgs {
		if c, _ := m["content"].(string); strings.Contains(c, "cancelled-turn") {
			t.Errorf("second turn saw rolled-back prompt: %#v", secondReqMsgs)
		}
	}
}

func TestREPLSecondInterruptWhileUnwinding(t *testing.T) {
	inTurn := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		if fl, ok := w.(http.Flusher); ok {
			fl.Flush()
		}
		close(inTurn)
		<-r.Context().Done()
	}))
	defer srv.Close()

	cfgJSON := fmt.Sprintf(`{"base_url":%q,"model":"m","api_key":"k"}`, srv.URL+"/chat/completions")
	pr, pw := io.Pipe()
	defer pw.Close()
	sigCh := make(chan os.Signal, 2)
	var stdout, stderr syncBuffer

	done := make(chan int, 1)
	go func() {
		done <- runCLI([]string{"-config", cfgJSON}, cliDeps{
			stdin:  pr,
			stdout: &stdout,
			stderr: &stderr,
			sigCh:  sigCh,
			isTTY:  func() bool { return false },
		})
	}()

	waitForCount(t, &stdout, "> ", 1, 2*time.Second)
	fmt.Fprintln(pw, "slow-turn")
	<-inTurn

	// Buffer two SIGINTs: first triggers cancel+unwind, second hits the unwind select and exits with "bye".
	sigCh <- os.Interrupt
	sigCh <- os.Interrupt

	select {
	case code := <-done:
		if code != 0 {
			t.Fatalf("exit code = %d, want 0", code)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("REPL did not exit on 2nd SIGINT while unwinding")
	}
	if !strings.Contains(stdout.String(), "bye") {
		t.Errorf("stdout missing 'bye':\n%s", stdout.String())
	}
}

func TestREPLCompletionBeforeInterruptRace(t *testing.T) {
	cfgJSON := `{"base_url":"https://example.test/v1","model":"m","api_key":"k"}`
	pr, pw := io.Pipe()
	defer pw.Close()
	sigCh := make(chan os.Signal, 2)
	var stdout, stderr syncBuffer

	started := make(chan struct{})
	turnNum := 0
	var historyOnTurn2 []map[string]any

	done := make(chan int, 1)
	go func() {
		done <- runCLI([]string{"-config", cfgJSON}, cliDeps{
			stdin:  pr,
			stdout: &stdout,
			stderr: &stderr,
			sigCh:  sigCh,
			isTTY:  func() bool { return false },
			runTurn: func(
				ctx context.Context,
				root *nemo.Agent,
				s *nemo.Session,
				input string,
				onReasoning, onContent, onSystem func(string),
				onToolStart func(callID, name, args string),
				onToolEnd func(callID, name, args string, ok bool, detail string),
			) error {
				turnNum++
				if turnNum == 1 {
					close(started)
					// Wait for cancel to fire, then return nil as if the turn
					// had already completed right before cancel took effect.
					<-ctx.Done()
					s.Messages = append(s.Messages,
						map[string]any{"role": "user", "content": input},
						map[string]any{"role": "assistant", "content": "kept-answer"},
					)
					onContent("kept-answer")
					return nil
				}
				historyOnTurn2 = append([]map[string]any(nil), s.Messages...)
				onContent("turn2-done")
				return nil
			},
		})
	}()

	waitForCount(t, &stdout, "> ", 1, 2*time.Second)
	fmt.Fprintln(pw, "turn1")
	<-started
	sigCh <- os.Interrupt

	waitForOutput(t, &stderr, "[turn completed before interrupt; kept]", 2*time.Second)
	waitForCount(t, &stdout, "> ", 2, 2*time.Second)

	fmt.Fprintln(pw, "turn2")
	waitForOutput(t, &stdout, "turn2-done", 2*time.Second)
	fmt.Fprintln(pw, "exit")

	select {
	case code := <-done:
		if code != 0 {
			t.Fatalf("exit code = %d, want 0", code)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("REPL did not exit")
	}

	if len(historyOnTurn2) != 2 {
		t.Fatalf("turn 1 was not kept in session history: %#v", historyOnTurn2)
	}
}

func TestREPLUpstreamErrorRollbackAndContinue(t *testing.T) {
	var mu sync.Mutex
	var calls int
	var secondReqMsgs []map[string]any

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Messages []map[string]any `json:"messages"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		mu.Lock()
		calls++
		n := calls
		if n == 2 {
			secondReqMsgs = req.Messages
		}
		mu.Unlock()

		if n == 1 {
			http.Error(w, `{"error":{"message":"bad request boom"}}`, http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, sseTextResponse("recovered"))
	}))
	defer srv.Close()

	cfgJSON := fmt.Sprintf(`{"base_url":%q,"model":"m","api_key":"k"}`, srv.URL+"/chat/completions")
	var stdout, stderr syncBuffer
	code := runCLI([]string{"-config", cfgJSON}, cliDeps{
		stdin:  strings.NewReader("bad-prompt\ngood-prompt\nexit\n"),
		stdout: &stdout,
		stderr: &stderr,
		sigCh:  make(chan os.Signal, 1),
		isTTY:  func() bool { return false },
	})
	if code != 0 {
		t.Fatalf("exit code = %d, want 0", code)
	}
	if !strings.Contains(stderr.String(), "error:") {
		t.Errorf("stderr missing error line:\n%s", stderr.String())
	}
	if !strings.Contains(stdout.String(), "recovered") {
		t.Errorf("stdout missing recovered reply:\n%s", stdout.String())
	}
	mu.Lock()
	defer mu.Unlock()
	for _, m := range secondReqMsgs {
		if c, _ := m["content"].(string); strings.Contains(c, "bad-prompt") {
			t.Errorf("failed turn was not rolled back before turn 2: %#v", secondReqMsgs)
		}
	}
}

// ---------------------------------------------------------------------------
// 3. --serve CLI wiring & shutdown.
// ---------------------------------------------------------------------------

var listenLineRe = regexp.MustCompile(`nemo: listening on (https?://[^\s]+)`)
var tokenLineRe = regexp.MustCompile(`nemo: token=([0-9a-f]+)`)

func startServeCLI(t *testing.T, args []string) (url, token string, stdout, stderr *syncBuffer, sigCh chan os.Signal, done chan int) {
	t.Helper()
	stdout = &syncBuffer{}
	stderr = &syncBuffer{}
	sigCh = make(chan os.Signal, 1)
	done = make(chan int, 1)
	go func() {
		done <- runCLI(args, cliDeps{
			stdout: stdout,
			stderr: stderr,
			sigCh:  sigCh,
		})
	}()
	out := waitForOutput(t, stdout, "nemo: authentication ", 3*time.Second)
	m := listenLineRe.FindStringSubmatch(out)
	if m == nil {
		t.Fatalf("could not parse listen URL from:\n%s", out)
	}
	url = m[1]
	if strings.Contains(out, "authentication enabled") {
		out = waitForOutput(t, stdout, "nemo: token=", 2*time.Second)
		tm := tokenLineRe.FindStringSubmatch(out)
		if tm == nil {
			t.Fatalf("could not parse token from:\n%s", out)
		}
		token = tm[1]
	}
	return url, token, stdout, stderr, sigCh, done
}

func stopServeCLI(t *testing.T, sigCh chan os.Signal, done chan int) {
	t.Helper()
	sigCh <- syscall.SIGTERM
	select {
	case code := <-done:
		if code != 0 {
			t.Fatalf("--serve shutdown exit code = %d, want 0", code)
		}
	case <-time.After(5 * time.Second):
		buf := make([]byte, 64*1024)
		n := runtime.Stack(buf, true)
		t.Fatalf("--serve did not shut down cleanly on signal\ngoroutines:\n%s", buf[:n])
	}
}

func TestServeDefaultAuth(t *testing.T) {
	cfgJSON := `{"base_url":"https://example.test/v1","model":"m","api_key":"k"}`
	url, token, _, _, sigCh, done := startServeCLI(t, []string{"-config", cfgJSON, "-serve", "127.0.0.1:0"})
	defer stopServeCLI(t, sigCh, done)

	if len(token) != 64 {
		t.Fatalf("token length = %d (%q), want 64 hex chars", len(token), token)
	}
	if _, err := hex.DecodeString(token); err != nil {
		t.Fatalf("token is not valid hex: %v", err)
	}

	client := &http.Client{Transport: &http.Transport{DisableKeepAlives: true}}

	// Unauthenticated API request -> 401.
	req, _ := http.NewRequest(http.MethodPost, url+"/cancel", strings.NewReader(`{"turn":"t1"}`))
	req.Header.Set("Content-Type", "application/json")
	resp, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Errorf("unauthenticated /cancel status = %d, want 401", resp.StatusCode)
	}

	// Authenticated API request passes auth (409 because no turn is running).
	req2, _ := http.NewRequest(http.MethodPost, url+"/cancel", strings.NewReader(`{"turn":"t1"}`))
	req2.Header.Set("Content-Type", "application/json")
	req2.Header.Set("Authorization", "Bearer "+token)
	resp2, err := client.Do(req2)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = io.Copy(io.Discard, resp2.Body)
	resp2.Body.Close()
	if resp2.StatusCode != http.StatusConflict {
		t.Errorf("authenticated /cancel status = %d, want 409", resp2.StatusCode)
	}
}

func TestServeNoAuth(t *testing.T) {
	cfgJSON := `{"base_url":"https://example.test/v1","model":"m","api_key":"k"}`
	url, token, _, stderr, sigCh, done := startServeCLI(t, []string{"-config", cfgJSON, "-serve", "127.0.0.1:0", "-no-auth"})
	defer stopServeCLI(t, sigCh, done)

	if token != "" {
		t.Errorf("expected no token with -no-auth, got %q", token)
	}
	waitForOutput(t, stderr, "-no-auth", 2*time.Second)

	client := &http.Client{Transport: &http.Transport{DisableKeepAlives: true}}
	req, _ := http.NewRequest(http.MethodPost, url+"/cancel", strings.NewReader(`{"turn":"t1"}`))
	req.Header.Set("Content-Type", "application/json")
	resp, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	resp.Body.Close()
	if resp.StatusCode == http.StatusUnauthorized {
		t.Errorf("-no-auth /cancel returned 401, expected unauthenticated access")
	}
}

func TestServeTLSSelfSignedAndPEMFiles(t *testing.T) {
	cfgJSON := `{"base_url":"https://example.test/v1","model":"m","api_key":"k"}`
	dir := t.TempDir()
	combined, certPath, keyPath := writeTestCertFiles(t, dir)

	insecureClient := &http.Client{
		Transport: &http.Transport{
			DisableKeepAlives: true,
			TLSClientConfig:   &tls.Config{InsecureSkipVerify: true},
		},
	}

	cases := []struct {
		name           string
		extraArgs      []string
		wantSelfSigned bool
	}{
		{"self_signed", []string{"-tls"}, true},
		{"combined_pem", []string{"-tls", combined}, false},
		{"separate_pem", []string{"-tls", certPath + "," + keyPath}, false},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			args := append([]string{"-config", cfgJSON, "-serve", "127.0.0.1:0"}, tc.extraArgs...)
			url, _, _, stderr, sigCh, done := startServeCLI(t, args)
			defer stopServeCLI(t, sigCh, done)

			if !strings.HasPrefix(url, "https://") {
				t.Fatalf("expected https:// URL, got %q", url)
			}
			if tc.wantSelfSigned {
				waitForOutput(t, stderr, "self-signed", 2*time.Second)
			}

			resp, err := insecureClient.Get(url + "/")
			if err != nil {
				t.Fatalf("HTTPS GET %s/: %v", url, err)
			}
			_, _ = io.Copy(io.Discard, resp.Body)
			resp.Body.Close()
			if resp.StatusCode != http.StatusOK {
				t.Errorf("HTTPS GET / status = %d, want 200", resp.StatusCode)
			}
		})
	}
}

func TestServeAndCLIErrorExits(t *testing.T) {
	dir := t.TempDir()

	// 1. Invalid -tls fails BEFORE config load.
	var stderr syncBuffer
	code := runCLI([]string{
		"-serve", "127.0.0.1:0",
		"-tls", filepath.Join(dir, "missing.pem"),
		"-config", filepath.Join(dir, "also-missing-config.json"),
	}, cliDeps{stderr: &stderr})
	if code != 1 {
		t.Errorf("invalid -tls exit code = %d, want 1", code)
	}
	if !strings.Contains(stderr.String(), "TLS") || strings.Contains(stderr.String(), "also-missing-config.json") {
		t.Errorf("invalid -tls should fail before config load; stderr=%q", stderr.String())
	}

	// 2. Missing/invalid -config exits non-zero.
	stderr = syncBuffer{}
	code = runCLI([]string{"-config", filepath.Join(dir, "nope.json")}, cliDeps{stderr: &stderr})
	if code != 1 || !strings.Contains(stderr.String(), "config") {
		t.Errorf("missing config: code=%d stderr=%q", code, stderr.String())
	}

	// 3. Port-in-use bind failure exits non-zero.
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	stderr = syncBuffer{}
	code = runCLI([]string{
		"-config", `{"base_url":"https://example.test/v1","model":"m","api_key":"k"}`,
		"-serve", ln.Addr().String(),
	}, cliDeps{stderr: &stderr, sigCh: make(chan os.Signal, 1)})
	if code != 1 || !strings.Contains(stderr.String(), "error:") {
		t.Errorf("port-in-use: code=%d stderr=%q", code, stderr.String())
	}

	// 4. Unknown flag exits 2; -help exits 0.
	stderr = syncBuffer{}
	if code := runCLI([]string{"-definitely-unknown-flag"}, cliDeps{stderr: &stderr}); code != 2 {
		t.Errorf("unknown flag exit code = %d, want 2", code)
	}
	stderr = syncBuffer{}
	if code := runCLI([]string{"-help"}, cliDeps{stderr: &stderr}); code != 0 {
		t.Errorf("-help exit code = %d, want 0", code)
	}
}

// ---------------------------------------------------------------------------
// 4. One-shot --task & stream callbacks.
// ---------------------------------------------------------------------------

func TestTaskFileEmptyDirInterruptAndOutputErrors(t *testing.T) {
	dir := t.TempDir()

	var gotUserPrompt string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Messages []map[string]any `json:"messages"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		for _, m := range req.Messages {
			if m["role"] == "user" {
				gotUserPrompt, _ = m["content"].(string)
			}
		}
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w,
			`data: {"choices":[{"delta":{"content":"task-ok"}}],"usage":{"prompt_tokens":12,"completion_tokens":5}}`+"\n\n"+
				`data: {"choices":[{"delta":{},"finish_reason":"stop"}]}`+"\n\n"+
				"data: [DONE]\n\n")
	}))
	defer srv.Close()
	cfgJSON := fmt.Sprintf(`{"base_url":%q,"model":"m","api_key":"k"}`, srv.URL+"/chat/completions")

	// 1. --task <existing-file> reads & trims prompt and prints usage.
	taskFile := filepath.Join(dir, "prompt.txt")
	mustWrite(t, taskFile, "  \n  do the thing  \n ")
	var stdout, stderr syncBuffer
	code := runCLI([]string{"-config", cfgJSON, "-task", taskFile}, cliDeps{
		stdout: &stdout,
		stderr: &stderr,
		sigCh:  make(chan os.Signal, 1),
	})
	if code != 0 {
		t.Fatalf("--task file failed: code=%d stderr=%q", code, stderr.String())
	}
	if gotUserPrompt != "do the thing" {
		t.Errorf("trimmed prompt = %q, want %q", gotUserPrompt, "do the thing")
	}
	if !strings.Contains(stderr.String(), "[usage] turn:") || !strings.Contains(stderr.String(), "| session:") {
		t.Errorf("stderr missing usage line:\n%s", stderr.String())
	}

	// 2. --task <empty-file> fails "instruction is empty".
	emptyFile := filepath.Join(dir, "empty.txt")
	mustWrite(t, emptyFile, "   \n\t  ")
	stderr = syncBuffer{}
	code = runCLI([]string{"-config", cfgJSON, "-task", emptyFile}, cliDeps{
		stderr: &stderr,
		sigCh:  make(chan os.Signal, 1),
	})
	if code != 1 || !strings.Contains(stderr.String(), "instruction is empty") {
		t.Errorf("empty task file: code=%d stderr=%q", code, stderr.String())
	}

	// 3. --task <dir> fails cleanly.
	stderr = syncBuffer{}
	code = runCLI([]string{"-config", cfgJSON, "-task", dir}, cliDeps{
		stderr: &stderr,
		sigCh:  make(chan os.Signal, 1),
	})
	if code != 1 || !strings.Contains(stderr.String(), "error:") {
		t.Errorf("dir task: code=%d stderr=%q", code, stderr.String())
	}

	// 4. --task + --output write failure (output is existing directory) exits non-zero.
	stderr = syncBuffer{}
	code = runCLI([]string{"-config", cfgJSON, "-task", "hi", "-output", dir}, cliDeps{
		stderr: &stderr,
		sigCh:  make(chan os.Signal, 1),
	})
	if code != 1 || !strings.Contains(stderr.String(), dir) {
		t.Errorf("output write failure: code=%d stderr=%q", code, stderr.String())
	}

	// 5. --task interrupted by signal cancels, rolls back, prints notice, exits 1, no --output created.
	inTask := make(chan struct{})
	slowSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		if fl, ok := w.(http.Flusher); ok {
			fl.Flush()
		}
		close(inTask)
		<-r.Context().Done()
	}))
	defer slowSrv.Close()
	slowCfg := fmt.Sprintf(`{"base_url":%q,"model":"m","api_key":"k"}`, slowSrv.URL+"/chat/completions")
	outNotCreated := filepath.Join(dir, "interrupted-out.md")
	sigCh := make(chan os.Signal, 1)
	stderr = syncBuffer{}
	done := make(chan int, 1)
	go func() {
		done <- runCLI([]string{"-config", slowCfg, "-task", "slow", "-output", outNotCreated}, cliDeps{
			stderr: &stderr,
			sigCh:  sigCh,
		})
	}()
	<-inTask
	sigCh <- os.Interrupt
	select {
	case code = <-done:
		if code != 1 {
			t.Fatalf("interrupted --task exit code = %d, want 1", code)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("interrupted --task did not exit")
	}
	if !strings.Contains(stderr.String(), "[interrupted; turn dropped]") {
		t.Errorf("stderr missing interrupted notice: %q", stderr.String())
	}
	if _, err := os.Stat(outNotCreated); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("interrupted --task should not create --output file")
	}
}

func TestReportUsage(t *testing.T) {
	s := nemo.NewSession()

	// Silent when usage delta is zero.
	var buf bytes.Buffer
	reportUsage(&buf, s, s.Usage)
	if buf.Len() != 0 {
		t.Errorf("expected silent output for zero usage, got %q", buf.String())
	}

	// Prints delta and session totals when PromptTokens > 0 or CompletionTokens > 0.
	before := nemo.Usage{PromptTokens: 10, CompletionTokens: 5}
	s.Usage = nemo.Usage{PromptTokens: 30, CompletionTokens: 15}
	reportUsage(&buf, s, before)
	got := buf.String()
	if !strings.HasPrefix(got, "[usage] turn: ") || !strings.Contains(got, " | session: ") {
		t.Errorf("reportUsage output = %q, want '[usage] turn: ... | session: ...'", got)
	}

	// Silent again when uBefore matches current s.Usage (zero delta despite non-zero session).
	buf.Reset()
	reportUsage(&buf, s, s.Usage)
	if buf.Len() != 0 {
		t.Errorf("expected silent output for zero delta, got %q", buf.String())
	}
}

func TestStreamRendererCallbacks(t *testing.T) {
	var stdout, stderr bytes.Buffer
	r := newStreamRenderer(&stdout, &stderr)

	// 0. onReasoning & onContent: streaming chunks share a single header, and
	// switching phases closes the open line and separates blocks with a blank line.
	r.onReasoning("step 1 ")
	r.onReasoning("step 2")
	r.onContent("hello")
	if got := stdout.String(); !strings.Contains(got, "[reasoning]\nstep 1 step 2\n\n[output]\nhello") {
		t.Errorf("reasoning->output transition unexpected:\n%q", got)
	}

	// 1. onSystem: writes to stderr, trims whitespace, collapses newlines, truncates at 1024B.
	longSys := "  line1\nline2\n" + strings.Repeat("s", 1100) + "  "
	r.onSystem(longSys)
	r.onSystem("second system line")

	errStr := stderr.String()
	if !strings.HasPrefix(errStr, "\n[system] line1 line2 ") {
		t.Errorf("onSystem formatting unexpected: %.80q", errStr)
	}
	firstLine, rest, ok := strings.Cut(strings.TrimPrefix(errStr, "\n"), "\n")
	if !ok {
		t.Fatalf("expected two system lines, got %q", errStr)
	}
	if !strings.HasSuffix(firstLine, " ...") {
		t.Errorf("long system line not truncated with ' ...': len=%d", len(firstLine))
	}
	// "[system] " is 9 bytes + 1024 truncated + " ..." (4 bytes) = 1037 bytes.
	if payload := strings.TrimPrefix(firstLine, "[system] "); len(payload) > 1024+len(" ...") {
		t.Errorf("onSystem payload too long: %d bytes", len(payload))
	}
	// Consecutive onSystem calls should not insert an extra blank line between them.
	if rest != "[system] second system line\n" {
		t.Errorf("second onSystem line = %q, want %q", rest, "[system] second system line\n")
	}

	// 2. onToolStart: with/without callID, newline collapse, 128B truncation.
	stdout.Reset()
	r = newStreamRenderer(&stdout, &stderr)
	longArg := "a\nb\n" + strings.Repeat("x", 200)
	r.onToolStart("call_1", "read", longArg)
	r.onToolStart("", "ls", "{}")
	out := stdout.String()
	if !strings.Contains(out, "[tool: call_1 read]\n") {
		t.Errorf("missing callID tool header:\n%s", out)
	}
	if !strings.Contains(out, "[tool: ls]\n{}\n") {
		t.Errorf("missing no-callID tool header:\n%s", out)
	}
	if strings.Contains(out, "a\nb\n") {
		t.Errorf("tool args newlines were not collapsed:\n%s", out)
	}
	// Verify truncated arg line has <= 128 + len(" ...") bytes.
	for _, line := range strings.Split(out, "\n") {
		if strings.HasPrefix(line, "a b ") {
			if !strings.HasSuffix(line, " ...") || len(line) > 128+len(" ...") {
				t.Errorf("onToolStart arg truncation wrong: len=%d line=%q", len(line), line)
			}
		}
	}

	// 3. onToolEnd: ok=true truncates at 128B; ok=false truncates at 512B; with/without callID.
	stdout.Reset()
	r = newStreamRenderer(&stdout, &stderr)
	r.onToolEnd("c1", "grep", "{}", true, strings.Repeat("g", 300))
	r.onToolEnd("", "bash", "{}", false, strings.Repeat("e", 700))
	out = stdout.String()
	if !strings.Contains(out, "[tool: c1 grep]\nok:\n"+strings.Repeat("g", 128)+" ...\n") {
		t.Errorf("ok=true truncation mismatch:\n%s", out)
	}
	if !strings.Contains(out, "[tool: bash]\nerror:\n"+strings.Repeat("e", 512)+" ...\n") {
		t.Errorf("ok=false truncation mismatch:\n%s", out)
	}

	// 4. onDiff: adds trailing newline when missing, avoids double newline when present,
	// and resets currentBlock so onToolEnd re-emits its [tool: ...] header.
	stdout.Reset()
	r = newStreamRenderer(&stdout, &stderr)
	r.onToolStart("c2", "write", `{"path":"a.txt"}`)
	r.onDiff("+hello") // no trailing newline
	if r.currentBlock != blockNone {
		t.Errorf("onDiff did not reset currentBlock: got %d", r.currentBlock)
	}
	r.onToolEnd("c2", "write", `{"path":"a.txt"}`, true, "wrote 5 bytes")
	out = stdout.String()
	if strings.Count(out, "[tool: c2 write]") != 2 {
		t.Errorf("expected [tool: c2 write] header re-emitted after onDiff, got:\n%s", out)
	}
	if !strings.Contains(out, "\n+hello\n\n[tool: c2 write]\n") {
		t.Errorf("onDiff trailing newline / spacing mismatch:\n%s", out)
	}

	stdout.Reset()
	r = newStreamRenderer(&stdout, &stderr)
	r.onDiff("+already-has-nl\n")
	if strings.HasSuffix(stdout.String(), "\n\n") {
		t.Errorf("onDiff doubled trailing newline: %q", stdout.String())
	}
}

func TestOnDiffEndToEndWithDisplay(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "hello.txt")
	argsJSON, _ := json.Marshal(map[string]any{"path": target, "content": "hello world\n"})
	argsEscaped, _ := json.Marshal(string(argsJSON))

	var turn atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		if turn.Add(1) == 1 {
			fmt.Fprintf(w,
				`data: {"choices":[{"delta":{"tool_calls":[{"index":0,"id":"w1","type":"function","function":{"name":"write","arguments":%s}}]}}]}`+"\n\n"+
					`data: {"choices":[{"delta":{},"finish_reason":"tool_calls"}]}`+"\n\n"+
					"data: [DONE]\n\n", argsEscaped)
			return
		}
		fmt.Fprint(w, sseTextResponse("written"))
	}))
	defer srv.Close()

	cfgJSON := fmt.Sprintf(`{"base_url":%q,"model":"m","api_key":"k"}`, srv.URL+"/chat/completions")
	var stdout, stderr syncBuffer
	code := runCLI([]string{"-config", cfgJSON, "-task", "write file"}, cliDeps{
		stdout: &stdout,
		stderr: &stderr,
		sigCh:  make(chan os.Signal, 1),
	})
	if code != 0 {
		t.Fatalf("code=%d stderr=%q", code, stderr.String())
	}
	out := stdout.String()
	// Diff emitted via nemo.WithDisplay -> onDiff, then [tool: w1 write] re-opened for ok:.
	if !strings.Contains(out, "[diff: ") || !strings.Contains(out, "+ hello world") {
		t.Errorf("stdout missing diff output from WithDisplay:\n%s", out)
	}
	if strings.Count(out, "[tool: w1 write]") != 2 {
		t.Errorf("expected tool header before and after diff, got:\n%s", out)
	}
}

// ---------------------------------------------------------------------------
// 5. loadConfig error & secret-leakage paths.
// ---------------------------------------------------------------------------

func TestLoadConfigErrorsAndSecretLeakage(t *testing.T) {
	dir := t.TempDir()

	// Invalid inline JSON: truncated JSON with api_key.
	_, err := loadConfig(`{"api_key":"sk-secret-truncated-999","model":`)
	if err == nil || !strings.HasPrefix(err.Error(), "config: invalid JSON:") {
		t.Errorf("truncated inline JSON: got %v, want 'config: invalid JSON: ...'", err)
	}
	if err != nil && strings.Contains(err.Error(), "sk-secret-truncated-999") {
		t.Errorf("truncated inline JSON leaked api_key: %v", err)
	}

	// Invalid inline JSON: wrong field type with api_key.
	_, err = loadConfig(`{"api_key":"sk-secret-type-888","max_tokens":"not-a-number"}`)
	if err == nil || !strings.HasPrefix(err.Error(), "config: invalid JSON:") {
		t.Errorf("wrong-type inline JSON: got %v, want 'config: invalid JSON: ...'", err)
	}
	if err != nil && strings.Contains(err.Error(), "sk-secret-type-888") {
		t.Errorf("wrong-type inline JSON leaked api_key: %v", err)
	}

	// Invalid JSON in file includes file path.
	badFile := filepath.Join(dir, "bad.json")
	mustWrite(t, badFile, `{not valid json`)
	_, err = loadConfig(badFile)
	if err == nil || !strings.Contains(err.Error(), badFile) {
		t.Errorf("invalid JSON file: got %v, want error naming %s", err, badFile)
	}

	// Empty -config "".
	if _, err := loadConfig(""); err == nil {
		t.Error("empty -config succeeded, want error")
	}

	// Missing file.
	missingFile := filepath.Join(dir, "missing.json")
	if _, err := loadConfig(missingFile); err == nil || !errors.Is(err, os.ErrNotExist) || !strings.Contains(err.Error(), missingFile) {
		t.Errorf("missing config file: got %v, want ErrNotExist naming %s", err, missingFile)
	}

	// Directory path.
	if _, err := loadConfig(dir); err == nil || !strings.Contains(err.Error(), dir) {
		t.Errorf("directory config path: got %v, want error naming %s", err, dir)
	}

	// Leading whitespace before inline JSON.
	cfg, err := loadConfig("  \n\t{\"model\":\"ws-model\"}")
	if err != nil || cfg.Model != "ws-model" {
		t.Errorf("leading whitespace inline JSON: cfg=%+v err=%v", cfg, err)
	}

	// Valid config from file checking all fields including Temperature 0.0 vs nil.
	fullFile := filepath.Join(dir, "full.json")
	mustWrite(t, fullFile, `{
		"base_url": "https://api.example.test/v1",
		"model": "full-model",
		"api_key": "sk-full",
		"temperature": 0.0,
		"max_tokens": 4096,
		"context_window": 200000,
		"compaction": {"enabled": true, "reserve_tokens": 4096},
		"system_prompt": "custom instructions",
		"extra": {"foo": "bar"}
	}`)
	cfg, err = loadConfig(fullFile)
	if err != nil {
		t.Fatalf("full config file: %v", err)
	}
	if cfg.BaseURL != "https://api.example.test/v1" || cfg.Model != "full-model" ||
		cfg.APIKey != "sk-full" || cfg.MaxTokens != 4096 || cfg.ContextWindow != 200000 ||
		cfg.SystemPrompt != "custom instructions" || cfg.Extra["foo"] != "bar" {
		t.Errorf("unexpected full config fields: %+v", cfg)
	}
	if cfg.Temperature == nil || *cfg.Temperature != 0.0 {
		t.Errorf("Temperature = %v, want non-nil pointer to 0.0", cfg.Temperature)
	}
	if cfg.Compaction.Enabled == nil || !*cfg.Compaction.Enabled || cfg.Compaction.ReserveTokens != 4096 {
		t.Errorf("Compaction = %+v", cfg.Compaction)
	}

	// Omitted temperature stays nil.
	nilTempFile := filepath.Join(dir, "niltemp.json")
	mustWrite(t, nilTempFile, `{"model":"m"}`)
	cfg, err = loadConfig(nilTempFile)
	if err != nil {
		t.Fatalf("niltemp config: %v", err)
	}
	if cfg.Temperature != nil {
		t.Errorf("omitted Temperature = %v, want nil", *cfg.Temperature)
	}
}

// ---------------------------------------------------------------------------
// 6. buildAgent isolation & config propagation.
// ---------------------------------------------------------------------------

func TestBuildAgentIsolationAndPropagation(t *testing.T) {
	zero := 0.0
	disabled := false
	cfg := config{
		BaseURL:       "https://example.test/v1",
		Model:         "prop-model",
		APIKey:        "sk-prop",
		Temperature:   &zero,
		MaxTokens:     2048,
		ContextWindow: 64000,
		Compaction: nemo.CompactionConfig{
			Enabled:          &disabled,
			ReserveTokens:    2048,
			KeepRecentTokens: 4096,
			SummaryMaxTokens: 1024,
			Model:            "compact-m",
		},
		SystemPrompt: "custom root prompt",
		Extra:        map[string]any{"tag": "v1"},
		Headers:      map[string]string{"X-Tag": "v1"},
	}

	root, sub := buildAgents(cfg)

	// Isolation: root has "subagent" tool and MaxToolIterations == 0;
	// sub omits "subagent" and has MaxToolIterations == 25.
	if root.MaxToolIterations != 0 {
		t.Errorf("root.MaxToolIterations = %d, want 0", root.MaxToolIterations)
	}
	if sub.MaxToolIterations != 25 {
		t.Errorf("sub.MaxToolIterations = %d, want 25", sub.MaxToolIterations)
	}
	rootHasSub := false
	for _, tt := range root.Tools {
		if tt.Name == "subagent" {
			rootHasSub = true
		}
	}
	if !rootHasSub {
		t.Error("root.Tools missing 'subagent'")
	}
	for _, tt := range sub.Tools {
		if tt.Name == "subagent" {
			t.Error("sub.Tools must NOT contain 'subagent'")
		}
	}

	// Config propagation to both root and sub.
	for _, ag := range []*nemo.Agent{root, sub} {
		if ag.Endpoint != cfg.BaseURL || ag.Model != cfg.Model || ag.APIKey != cfg.APIKey {
			t.Errorf("%s basic fields mismatch: %+v", ag.Name, ag)
		}
		if ag.Temperature == nil || *ag.Temperature != 0.0 {
			t.Errorf("%s Temperature = %v, want 0.0", ag.Name, ag.Temperature)
		}
		if ag.MaxTokens != 2048 || ag.ContextWindow != 64000 {
			t.Errorf("%s MaxTokens=%d ContextWindow=%d", ag.Name, ag.MaxTokens, ag.ContextWindow)
		}
		if !reflect.DeepEqual(ag.Compaction, cfg.Compaction) {
			t.Errorf("%s Compaction = %+v, want %+v", ag.Name, ag.Compaction, cfg.Compaction)
		}
		if !reflect.DeepEqual(ag.Extra, cfg.Extra) {
			t.Errorf("%s Extra = %+v, want %+v", ag.Name, ag.Extra, cfg.Extra)
		}
		if !reflect.DeepEqual(ag.Headers, cfg.Headers) {
			t.Errorf("%s Headers = %+v, want %+v", ag.Name, ag.Headers, cfg.Headers)
		}
	}
	wantRootPrompt := nemo.ResolveSystemPrompt(cfg.SystemPrompt)
	if root.SystemPrompt != wantRootPrompt {
		t.Errorf("root.SystemPrompt = %q, want %q", root.SystemPrompt, wantRootPrompt)
	}
	if sub.SystemPrompt != wantRootPrompt+"\n\n"+subagentAddendum {
		t.Errorf("sub.SystemPrompt = %q, want %q", sub.SystemPrompt, wantRootPrompt+"\n\n"+subagentAddendum)
	}

	// End-to-end check on subagent HTTP request: temperature 0.0, max_tokens,
	// no "subagent" in tools, and leash stops at 25 iterations.
	var reqCount atomic.Int32
	var gotReq map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		if reqCount.Add(1) == 1 {
			gotReq = body
		}
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w,
			`data: {"choices":[{"delta":{"tool_calls":[{"index":0,"id":"c","type":"function","function":{"name":"nonexistent_noop","arguments":"{}"}}]}}]}`+"\n\n"+
				`data: {"choices":[{"delta":{},"finish_reason":"tool_calls"}]}`+"\n\n"+
				"data: [DONE]\n\n")
	}))
	defer srv.Close()

	cfg.BaseURL = srv.URL + "/chat/completions"
	ag := buildAgent(cfg)
	var subTool nemo.Tool
	for _, tt := range ag.Tools {
		if tt.Name == "subagent" {
			subTool = tt
		}
	}
	_, err := subTool.Handler(context.Background(), map[string]any{"task": "loop forever"})
	if err == nil || !strings.Contains(err.Error(), "25") {
		t.Fatalf("subagent leash error = %v, want max iterations 25", err)
	}
	if reqCount.Load() != 25 {
		t.Errorf("subagent made %d requests, want 25", reqCount.Load())
	}
	if temp, ok := gotReq["temperature"].(float64); !ok || temp != 0.0 {
		t.Errorf("subagent request temperature = %#v, want 0.0", gotReq["temperature"])
	}
	if mt, ok := gotReq["max_tokens"].(float64); !ok || mt != 2048 {
		t.Errorf("subagent request max_tokens = %#v, want 2048", gotReq["max_tokens"])
	}
	if tools, ok := gotReq["tools"].([]any); ok {
		for _, raw := range tools {
			tm, _ := raw.(map[string]any)
			fn, _ := tm["function"].(map[string]any)
			if fn["name"] == "subagent" {
				t.Error("subagent request advertised 'subagent' tool")
			}
		}
	}
}

// ---------------------------------------------------------------------------
// 7. parseGitignore / gitFilter & helper edge cases.
// ---------------------------------------------------------------------------

func TestParseGitignoreAndGitFilterEdgeCases(t *testing.T) {
	// Degenerate lines only -> nil rules.
	if g := parseGitignore("!\n/\n!/\n   \r\n# comment\r\n"); g != nil {
		t.Errorf("degenerate lines parsed to %+v, want nil", g)
	}

	// CRLF, trailing spaces, mid-path slash anchoring, re-ignore after negation,
	// malformed glob "[unclosed".
	data := "*.log   \r\n" +
		"!keep.log  \r\n" +
		"keep.log\r\n" +
		"src/gen\r\n" +
		"src/gen/\r\n" +
		"src/out/*.go\r\n" +
		"!src/out/keep.go\r\n" +
		"[unclosed\r\n"
	g := parseGitignore(data)
	if g == nil {
		t.Fatal("expected non-nil gitignoreRules")
	}

	tests := []struct {
		rel   string
		isDir bool
		want  bool
	}{
		{"a.log", false, true},            // CRLF + trailing spaces stripped
		{"keep.log", false, true},         // re-ignored after negation
		{"src/gen", false, true},          // mid-path slash anchored
		{"src/gen", true, true},           // mid-path slash dirOnly
		{"nested/src/gen", false, false},  // anchored: does NOT match nested
		{"nested/src/gen", true, false},   // anchored dirOnly: does NOT match nested
		{"src/out/drop.go", false, true},  // anchored glob
		{"src/out/keep.go", false, false}, // anchored negation
		{"[unclosed", false, false},       // malformed glob does not match or panic
	}
	for _, tt := range tests {
		if got := g.ignored(tt.rel, tt.isDir); got != tt.want {
			t.Errorf("ignored(%q, isDir=%v) = %v, want %v", tt.rel, tt.isDir, got, tt.want)
		}
	}

	// Regular file named ".git" (e.g., git worktree pointer) is NOT skipped.
	tmp := t.TempDir()
	mustWrite(t, filepath.Join(tmp, ".git"), "gitdir: ../real/.git\n")
	ff := gitFilter(tmp)
	if !ff(".git", false) {
		t.Error("regular file .git should not be skipped")
	}
	if ff(".git", true) {
		t.Error("directory .git should be skipped")
	}

	// Directory named ".gitignore" degrades cleanly.
	tmp2 := t.TempDir()
	mustMkdir(t, filepath.Join(tmp2, ".gitignore"))
	ff2 := gitFilter(tmp2)
	if !ff2("a.go", false) || ff2(".git", true) {
		t.Error("directory .gitignore should degrade cleanly to no-rules filter")
	}
}

func TestHelperEdgeCases(t *testing.T) {
	dir := t.TempDir()

	// writeFinalAnswer: empty string, overwrite existing, MkdirAll failure when parent is file.
	p := filepath.Join(dir, "out.txt")
	if err := writeFinalAnswer(p, ""); err != nil {
		t.Fatalf("writeFinalAnswer empty: %v", err)
	}
	if data, err := os.ReadFile(p); err != nil || len(data) != 0 {
		t.Errorf("empty writeFinalAnswer = %q, err=%v", data, err)
	}
	if err := writeFinalAnswer(p, "overwritten"); err != nil {
		t.Fatalf("writeFinalAnswer overwrite: %v", err)
	}
	if data, err := os.ReadFile(p); err != nil || string(data) != "overwritten" {
		t.Errorf("overwrite writeFinalAnswer = %q, err=%v", data, err)
	}
	blocked := filepath.Join(p, "child.txt")
	if err := writeFinalAnswer(blocked, "x"); err == nil || !strings.Contains(err.Error(), blocked) {
		t.Errorf("writeFinalAnswer under file parent = %v, want error naming %s", err, blocked)
	}

	// validateFlags additional combinations.
	if err := validateFlags("", false, "", "", "out.md", false); err == nil || !strings.Contains(err.Error(), "--output requires --task") {
		t.Errorf("--output without --task = %v", err)
	}
	if err := validateFlags("127.0.0.1:8787", true, selfSignedTLSSentinel, "", "", false); err != nil {
		t.Errorf("--serve + --no-auth + --tls should be valid, got %v", err)
	}
	if err := validateFlags("", false, "", "do it", "", true); err != nil {
		t.Errorf("--plain + --task should be valid, got %v", err)
	}

	// resolveTLSFiles: non-ErrNotExist error (path through regular file -> ENOTDIR) and " , ".
	notDirSpec := filepath.Join(p, "cert.pem")
	if _, _, err := resolveTLSFiles(notDirSpec); err == nil || !strings.Contains(err.Error(), notDirSpec) {
		t.Errorf("resolveTLSFiles(ENOTDIR) = %v, want error naming %s", err, notDirSpec)
	}
	if _, _, err := resolveTLSFiles(" , "); err == nil || !strings.Contains(err.Error(), "non-empty") {
		t.Errorf("resolveTLSFiles(' , ') = %v, want non-empty error", err)
	}

	// normalizeTLSArgs additional edge cases.
	fs := flag.NewFlagSet("nemo", flag.ContinueOnError)
	fs.String("config", "", "")
	fs.String("task", "", "")
	fs.String("output", "", "")
	fs.Bool("plain", false, "")
	fs.String("serve", "", "")
	fs.Bool("no-auth", false, "")
	fs.String("tls", "", "")

	selfSigned := "-tls=" + selfSignedTLSSentinel
	cases := []struct {
		name     string
		in, want []string
	}{
		{"unknown flag before -tls", []string{"-unknown", "-tls"}, []string{"-unknown", "-tls"}},
		{"single dash positional before -tls", []string{"-", "-tls"}, []string{"-", "-tls"}},
		{"triple dash before -tls", []string{"---", "-tls"}, []string{"---", "-tls"}},
		{"dash equals before -tls", []string{"-=", "-tls"}, []string{"-=", "-tls"}},
		{"config=-tls then bare -tls", []string{"-config=-tls", "-tls"}, []string{"-config=-tls", selfSigned}},
		{"no-auth=true then bare -tls", []string{"-no-auth=true", "-tls"}, []string{"-no-auth=true", selfSigned}},
		{"repeated bare -tls", []string{"-tls", "-tls"}, []string{selfSigned, selfSigned}},
		{"path -tls then bare -tls", []string{"-tls", "a.pem", "-tls"}, []string{"-tls", "a.pem", selfSigned}},
		{"dangling value flag", []string{"-serve"}, []string{"-serve"}},
	}
	for _, tc := range cases {
		if got := normalizeTLSArgs(fs, tc.in); !reflect.DeepEqual(got, tc.want) {
			t.Errorf("%s: normalizeTLSArgs(%q) = %q, want %q", tc.name, tc.in, got, tc.want)
		}
	}
}
