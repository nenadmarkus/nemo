package remote

import (
	"bufio"
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"nemo"
)

// sseFrame is one parsed SSE frame from GET /events.
type sseFrame struct {
	ID    string
	Event string
	Data  string
}

func readSSEFrames(t *testing.T, r io.Reader, stop func(sseFrame) bool) []sseFrame {
	t.Helper()
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)
	var frames []sseFrame
	var cur sseFrame
	var dataLines []string
	for sc.Scan() {
		line := sc.Text()
		if line == "" {
			if len(dataLines) > 0 {
				cur.Data = strings.Join(dataLines, "\n")
				frames = append(frames, cur)
				if stop(cur) {
					return frames
				}
			}
			cur = sseFrame{}
			dataLines = nil
			continue
		}
		if strings.HasPrefix(line, ":") {
			continue
		}
		field, val, ok := strings.Cut(line, ":")
		if !ok {
			continue
		}
		val = strings.TrimPrefix(val, " ")
		switch field {
		case "id":
			cur.ID = val
		case "event":
			cur.Event = val
		case "data":
			dataLines = append(dataLines, val)
		}
	}
	return frames
}

// scriptedUpstream is a tiny local OpenAI-compatible SSE upstream fixture.
type scriptedUpstream struct {
	mu       sync.Mutex
	requests []map[string]any
	handlers []func(w http.ResponseWriter, r *http.Request)
}

func (u *scriptedUpstream) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	var req map[string]any
	_ = json.Unmarshal(body, &req)
	u.mu.Lock()
	idx := len(u.requests)
	u.requests = append(u.requests, req)
	var h func(http.ResponseWriter, *http.Request)
	if idx < len(u.handlers) {
		h = u.handlers[idx]
	}
	u.mu.Unlock()
	if h == nil {
		http.Error(w, "no scripted response", http.StatusInternalServerError)
		return
	}
	h(w, r)
}

func writeOpenAIContentSSE(w http.ResponseWriter, content string, promptTok, compTok int) {
	w.Header().Set("Content-Type", "text/event-stream")
	chunk1, _ := json.Marshal(map[string]any{
		"choices": []any{map[string]any{"delta": map[string]any{"content": content}}},
	})
	chunk2, _ := json.Marshal(map[string]any{
		"choices": []any{},
		"usage":   map[string]any{"prompt_tokens": promptTok, "completion_tokens": compTok},
	})
	fmt.Fprintf(w, "data: %s\n\ndata: %s\n\ndata: [DONE]\n\n", chunk1, chunk2)
}

func writeOpenAIToolSSE(w http.ResponseWriter, callID, name, args string) {
	w.Header().Set("Content-Type", "text/event-stream")
	chunk, _ := json.Marshal(map[string]any{
		"choices": []any{map[string]any{
			"delta": map[string]any{
				"tool_calls": []any{map[string]any{
					"index": 0,
					"id":    callID,
					"type":  "function",
					"function": map[string]any{
						"name":      name,
						"arguments": args,
					},
				}},
			},
		}},
	})
	fmt.Fprintf(w, "data: %s\n\ndata: [DONE]\n\n", chunk)
}

func TestServerRealAgentLifecycleCancelAndRollback(t *testing.T) {
	toolStarted := make(chan struct{})
	upstream := &scriptedUpstream{}
	upstream.handlers = []func(http.ResponseWriter, *http.Request){
		// Turn 1: calls blocking tool, gets cancelled.
		func(w http.ResponseWriter, r *http.Request) {
			writeOpenAIToolSSE(w, "tc1", "blocker", `{}`)
		},
		// Turn 2: succeeds with plain answer; must NOT see Turn 1 in messages.
		func(w http.ResponseWriter, r *http.Request) {
			writeOpenAIContentSSE(w, "clean answer", 12, 4)
		},
	}
	upSrv := httptest.NewServer(upstream)
	defer upSrv.Close()

	ag := &nemo.Agent{
		Endpoint: upSrv.URL,
		Model:    "test-model",
		Tools: []nemo.Tool{{
			Name: "blocker",
			Handler: func(ctx context.Context, args map[string]any) (string, error) {
				close(toolStarted)
				<-ctx.Done()
				return "", ctx.Err()
			},
		}},
	}

	tok, err := GenerateToken()
	if err != nil || len(tok) != 64 {
		t.Fatalf("bad token: len=%d err=%v", len(tok), err)
	}
	srv, err := NewServer(ag, ServerOptions{Token: tok})
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Broker().Shutdown(time.Second, 0)

	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	// Open SSE stream.
	req, _ := http.NewRequest("GET", ts.URL+"/events", nil)
	req.Header.Set("Authorization", "Bearer "+tok)
	sseResp, err := http.DefaultClient.Do(req)
	if err != nil || sseResp.StatusCode != 200 {
		t.Fatalf("events open failed: status=%v err=%v", sseResp, err)
	}
	defer sseResp.Body.Close()
	if got := sseResp.Header.Get("X-Accel-Buffering"); got != "no" {
		t.Fatalf("want X-Accel-Buffering: no, got %q", got)
	}
	if got := sseResp.Header.Get("Cache-Control"); got != "no-store, no-transform" {
		t.Fatalf("want Cache-Control: no-store, no-transform, got %q", got)
	}

	// Start turn 1 with a request whose context we cancel immediately after
	// response — closing the submitting request must not cancel the turn.
	postCtx, postCancel := context.WithCancel(context.Background())
	postReq, _ := http.NewRequestWithContext(postCtx, "POST", ts.URL+"/message", strings.NewReader(`{"prompt":"cancel me"}`))
	postReq.Header.Set("Authorization", "Bearer "+tok)
	postReq.Header.Set("Content-Type", "application/json")
	postResp, err := http.DefaultClient.Do(postReq)
	if err != nil || postResp.StatusCode != http.StatusAccepted {
		t.Fatalf("POST /message failed: %v %v", postResp, err)
	}
	var m1 struct{ Turn string }
	_ = json.NewDecoder(postResp.Body).Decode(&m1)
	postResp.Body.Close()
	postCancel()

	select {
	case <-toolStarted:
	case <-time.After(3 * time.Second):
		t.Fatal("tool did not start")
	}

	// Cancel turn 1.
	cReq, _ := http.NewRequest("POST", ts.URL+"/cancel", strings.NewReader(fmt.Sprintf(`{"turn":%q}`, m1.Turn)))
	cReq.Header.Set("Authorization", "Bearer "+tok)
	cReq.Header.Set("Content-Type", "application/json")
	cResp, err := http.DefaultClient.Do(cReq)
	if err != nil || cResp.StatusCode != http.StatusAccepted {
		t.Fatalf("POST /cancel failed: %v %v", cResp, err)
	}
	cResp.Body.Close()

	// Wait for turn 1 turnEnd over SSE.
	frames1 := readSSEFrames(t, sseResp.Body, func(f sseFrame) bool { return f.Event == "turnEnd" })
	var te1 TurnEndEvent
	_ = json.Unmarshal([]byte(frames1[len(frames1)-1].Data), &te1)
	if te1.Status != TurnCancelled || te1.InContext {
		t.Fatalf("want cancelled + !in_context, got %+v", te1)
	}

	// Start turn 2.
	p2Req, _ := http.NewRequest("POST", ts.URL+"/message", strings.NewReader(`{"prompt":"fresh turn"}`))
	p2Req.Header.Set("Authorization", "Bearer "+tok)
	p2Req.Header.Set("Content-Type", "application/json; charset=utf-8")
	p2Resp, err := http.DefaultClient.Do(p2Req)
	if err != nil || p2Resp.StatusCode != http.StatusAccepted {
		t.Fatalf("turn 2 failed: %v %v", p2Resp, err)
	}
	p2Resp.Body.Close()

	frames2 := readSSEFrames(t, sseResp.Body, func(f sseFrame) bool { return f.Event == "turnEnd" })
	var te2 TurnEndEvent
	_ = json.Unmarshal([]byte(frames2[len(frames2)-1].Data), &te2)
	if te2.Status != TurnOK || !te2.InContext || te2.Usage.PromptTokens != 12 {
		t.Fatalf("want turn 2 ok + usage, got %+v", te2)
	}

	// Verify upstream request for turn 2 did NOT include cancelled turn 1!
	upstream.mu.Lock()
	req2Msgs, _ := upstream.requests[1]["messages"].([]any)
	upstream.mu.Unlock()
	rawMsgs, _ := json.Marshal(req2Msgs)
	if strings.Contains(string(rawMsgs), "cancel me") {
		t.Fatalf("cancelled turn leaked into next turn context: %s", rawMsgs)
	}
}

func TestServerAuthHeadersRoutingAndSecurity(t *testing.T) {
	tok, _ := GenerateToken()
	runner := funcRunner{fn: func(
		ctx context.Context, s *nemo.Session, msg string,
		onR, onC, onS func(string),
		onTS func(string, string, string),
		onTE func(string, string, string, bool, string),
	) error {
		onC("ok")
		return nil
	}}

	srv, err := NewServer(runner, ServerOptions{Token: tok})
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Broker().Shutdown(time.Second, 0)
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	// Static page & assets reachable without auth, carry security headers, never contain token.
	for _, p := range []string{"/", "/app.css", "/app.js"} {
		resp, err := http.Get(ts.URL + p)
		if err != nil || resp.StatusCode != 200 {
			t.Fatalf("GET %s: status=%v err=%v", p, resp, err)
		}
		body, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if strings.Contains(string(body), tok) {
			t.Fatalf("token leaked into %s", p)
		}
		if resp.Header.Get("Content-Security-Policy") == "" ||
			resp.Header.Get("X-Frame-Options") != "DENY" ||
			resp.Header.Get("X-Content-Type-Options") != "nosniff" ||
			resp.Header.Get("Referrer-Policy") != "no-referrer" {
			t.Fatalf("missing security headers on %s: %+v", p, resp.Header)
		}
	}

	// Missing & wrong tokens -> 401 with WWW-Authenticate: Bearer.
	for _, tc := range []struct {
		method, path, auth string
	}{
		{"GET", "/events", ""},
		{"GET", "/events", "Bearer wrong"},
		{"POST", "/message", ""},
		{"POST", "/cancel", "Bearer wrong"},
	} {
		req, _ := http.NewRequest(tc.method, ts.URL+tc.path, strings.NewReader(`{}`))
		if tc.auth != "" {
			req.Header.Set("Authorization", tc.auth)
		}
		req.Header.Set("Content-Type", "application/json")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusUnauthorized {
			t.Fatalf("%s %s auth=%q: want 401, got %d", tc.method, tc.path, tc.auth, resp.StatusCode)
		}
		if resp.Header.Get("WWW-Authenticate") != "Bearer" {
			t.Fatalf("want WWW-Authenticate: Bearer, got %q", resp.Header.Get("WWW-Authenticate"))
		}
	}

	// Query-string token -> 400 even with valid Authorization header.
	qReq, _ := http.NewRequest("GET", ts.URL+"/events?token="+tok, nil)
	qReq.Header.Set("Authorization", "Bearer "+tok)
	qResp, _ := http.DefaultClient.Do(qReq)
	qResp.Body.Close()
	if qResp.StatusCode != http.StatusBadRequest {
		t.Fatalf("query token must return 400, got %d", qResp.StatusCode)
	}

	// Unknown path -> JSON 404; wrong method -> JSON 405 with Allow.
	r404, _ := http.Get(ts.URL + "/favicon.ico")
	b404, _ := io.ReadAll(r404.Body)
	r404.Body.Close()
	if r404.StatusCode != 404 || !strings.Contains(r404.Header.Get("Content-Type"), "application/json") || !strings.Contains(string(b404), `"error"`) {
		t.Fatalf("want JSON 404, got %d %s %s", r404.StatusCode, r404.Header.Get("Content-Type"), b404)
	}
	r405, _ := http.Get(ts.URL + "/message")
	b405, _ := io.ReadAll(r405.Body)
	r405.Body.Close()
	if r405.StatusCode != 405 || r405.Header.Get("Allow") != "POST" || !strings.Contains(string(b405), `"error"`) {
		t.Fatalf("want JSON 405 with Allow: POST, got %d allow=%q body=%s", r405.StatusCode, r405.Header.Get("Allow"), b405)
	}

	// Non-JSON POST -> 415.
	r415Req, _ := http.NewRequest("POST", ts.URL+"/message", strings.NewReader("prompt=hi"))
	r415Req.Header.Set("Authorization", "Bearer "+tok)
	r415Req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	r415, _ := http.DefaultClient.Do(r415Req)
	r415.Body.Close()
	if r415.StatusCode != http.StatusUnsupportedMediaType {
		t.Fatalf("want 415, got %d", r415.StatusCode)
	}

	// Oversized body (> 1 MiB) -> 413.
	bigBody := `{"prompt":"` + strings.Repeat("a", MaxRequestBodyBytes+100) + `"}`
	r413Req, _ := http.NewRequest("POST", ts.URL+"/message", strings.NewReader(bigBody))
	r413Req.Header.Set("Authorization", "Bearer "+tok)
	r413Req.Header.Set("Content-Type", "application/json")
	r413, _ := http.DefaultClient.Do(r413Req)
	r413.Body.Close()
	if r413.StatusCode != http.StatusRequestEntityTooLarge {
		t.Fatalf("want 413, got %d", r413.StatusCode)
	}

	// Cross-origin browser-shaped POST -> JSON 403.
	r403Req, _ := http.NewRequest("POST", ts.URL+"/message", strings.NewReader(`{"prompt":"hi"}`))
	r403Req.Header.Set("Authorization", "Bearer "+tok)
	r403Req.Header.Set("Content-Type", "application/json")
	r403Req.Header.Set("Origin", "https://evil.example")
	r403Req.Header.Set("Sec-Fetch-Site", "cross-site")
	r403, _ := http.DefaultClient.Do(r403Req)
	b403, _ := io.ReadAll(r403.Body)
	r403.Body.Close()
	if r403.StatusCode != http.StatusForbidden || !strings.Contains(string(b403), `"error"`) {
		t.Fatalf("want JSON 403 for cross-origin POST, got %d %s", r403.StatusCode, b403)
	}
}

func TestServerLastEventIDStreamLimitHeartbeatAndNoAuth(t *testing.T) {
	runner := funcRunner{fn: func(
		ctx context.Context, s *nemo.Session, msg string,
		onR, onC, onS func(string),
		onTS func(string, string, string),
		onTE func(string, string, string, bool, string),
	) error {
		onC("hi")
		return nil
	}}

	// -no-auth mode (Token == ""), short heartbeat & writeTimeout to test deadline clearing.
	srv, err := NewServer(runner, ServerOptions{
		Broker:            BrokerOptions{MaxStreams: 2},
		HeartbeatInterval: 40 * time.Millisecond,
		WriteTimeout:      25 * time.Millisecond,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Broker().Shutdown(time.Second, 0)
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	// Stream 1: verify healthy idle stream survives past WriteTimeout and emits keepalive.
	s1, err := http.Get(ts.URL + "/events")
	if err != nil || s1.StatusCode != 200 {
		t.Fatalf("no-auth /events failed: %v %v", s1, err)
	}
	defer s1.Body.Close()

	// Stream 2.
	s2, err := http.Get(ts.URL + "/events")
	if err != nil || s2.StatusCode != 200 {
		t.Fatalf("stream 2 failed: %v %v", s2, err)
	}
	defer s2.Body.Close()

	// Stream 3 exceeds MaxStreams=2 -> 503.
	s3, err := http.Get(ts.URL + "/events")
	if err != nil {
		t.Fatal(err)
	}
	s3.Body.Close()
	if s3.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("want 503 over stream limit, got %d", s3.StatusCode)
	}

	// Wait > WriteTimeout so at least one heartbeat arrives on s1 without dropping it.
	buf := make([]byte, 4096)
	deadline := time.Now().Add(time.Second)
	var seen strings.Builder
	for time.Now().Before(deadline) {
		n, err := s1.Body.Read(buf)
		if err != nil {
			t.Fatalf("idle stream dropped unexpectedly: %v", err)
		}
		seen.Write(buf[:n])
		if strings.Contains(seen.String(), ": keepalive") {
			break
		}
	}
	if !strings.Contains(seen.String(), ": keepalive") {
		t.Fatalf("did not receive heartbeat on idle stream: %q", seen.String())
	}

	// Close s2 and test Last-Event-ID + since precedence.
	s2.Body.Close()
	time.Sleep(30 * time.Millisecond)

	// Run a turn to advance cursor.
	pResp, _ := http.Post(ts.URL+"/message", "application/json", strings.NewReader(`{"prompt":"hello"}`))
	pResp.Body.Close()
	if pResp.StatusCode != http.StatusAccepted {
		t.Fatalf("no-auth POST failed: %d", pResp.StatusCode)
	}
	time.Sleep(50 * time.Millisecond)

	// Reconnect using Last-Event-ID at seq 0 -> replays events (no snapshot).
	req, _ := http.NewRequest("GET", ts.URL+"/events", nil)
	req.Header.Set("Last-Event-ID", srv.Broker().Epoch()+":0")
	rLast, err := http.DefaultClient.Do(req)
	if err != nil || rLast.StatusCode != 200 {
		t.Fatalf("Last-Event-ID connect failed: %v %v", rLast, err)
	}
	defer rLast.Body.Close()
	frames := readSSEFrames(t, rLast.Body, func(f sseFrame) bool { return f.Event == "turnEnd" })
	if len(frames) == 0 || frames[0].Event == "snapshot" {
		t.Fatalf("expected replay via Last-Event-ID, got %+v", frames)
	}

	// Verify since wins over Last-Event-ID (malformed since -> snapshot even with valid Last-Event-ID).
	s1.Body.Close()
	rLast.Body.Close()
	time.Sleep(80 * time.Millisecond)

	sinceReq, _ := http.NewRequest("GET", ts.URL+"/events?since=bad", nil)
	sinceReq.Header.Set("Last-Event-ID", srv.Broker().Epoch()+":0")
	rSince, err := http.DefaultClient.Do(sinceReq)
	if err != nil || rSince.StatusCode != 200 {
		t.Fatalf("since precedence connect failed: %v %v", rSince, err)
	}
	framesSince := readSSEFrames(t, rSince.Body, func(f sseFrame) bool { return true })
	rSince.Body.Close()
	if len(framesSince) == 0 || framesSince[0].Event != "snapshot" {
		t.Fatalf("expected snapshot when since is malformed, got %+v", framesSince)
	}
	time.Sleep(80 * time.Millisecond)

	// Verify ResponseRecorder (ErrUnsupported on SetWriteDeadline) works cleanly.
	rec := httptest.NewRecorder()
	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		time.Sleep(20 * time.Millisecond)
		cancel()
	}()
	recReq := httptest.NewRequest("GET", "/events", nil).WithContext(ctx)
	srv.Handler().ServeHTTP(rec, recReq)
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), "event: snapshot") {
		t.Fatalf("ResponseRecorder SSE failed: code=%d body=%s", rec.Code, rec.Body.String())
	}
}

func TestValidateListenAddrAndStartupWarnings(t *testing.T) {
	valid := []string{"127.0.0.1:8787", "[::1]:8787", "localhost:8787", "127.0.0.1:0", "0.0.0.0:8787", "[::]:8787"}
	for _, a := range valid {
		if err := ValidateListenAddr(a); err != nil {
			t.Fatalf("expected valid %q, got %v", a, err)
		}
	}
	invalid := []string{"", ":8787", "127.0.0.1", "http://127.0.0.1:8787", "127.0.0.1:", "127.0.0.1:abc", "127.0.0.1:70000", "127.0.0.1:-1"}
	for _, a := range invalid {
		if err := ValidateListenAddr(a); err == nil {
			t.Fatalf("expected invalid %q to fail", a)
		}
	}

	// Startup output & shutdown with active turn + live SSE client.
	started := make(chan struct{})
	runner := funcRunner{fn: func(
		ctx context.Context, s *nemo.Session, msg string,
		onR, onC, onS func(string),
		onTS func(string, string, string),
		onTE func(string, string, string, bool, string),
	) error {
		close(started)
		<-ctx.Done()
		return ctx.Err()
	}}

	// Test default auth + localhost:0 (resolves to loopback -> no plain-HTTP warning, prints token once).
	tok, _ := GenerateToken()
	srv, _ := NewServer(runner, ServerOptions{
		Token:         tok,
		ShutdownGrace: time.Second,
		FlushWindow:   50 * time.Millisecond,
	})
	ln, err := net.Listen("tcp", "localhost:0")
	if err != nil {
		t.Fatal(err)
	}
	var out, errOut bytes.Buffer
	ctx, cancel := context.WithCancel(context.Background())
	serveDone := make(chan error, 1)
	go func() {
		serveDone <- srv.Serve(ctx, ln, &out, &errOut)
	}()

	// Connect SSE client and start a turn before cancelling ctx.
	baseURL := "http://" + ln.Addr().String()
	sseReq, _ := http.NewRequest("GET", baseURL+"/events", nil)
	sseReq.Header.Set("Authorization", "Bearer "+tok)
	sseResp, err := http.DefaultClient.Do(sseReq)
	if err != nil || sseResp.StatusCode != 200 {
		t.Fatalf("SSE open failed: %v %v", sseResp, err)
	}
	defer sseResp.Body.Close()

	pReq, _ := http.NewRequest("POST", baseURL+"/message", strings.NewReader(`{"prompt":"wait"}`))
	pReq.Header.Set("Authorization", "Bearer "+tok)
	pReq.Header.Set("Content-Type", "application/json")
	pResp, err := http.DefaultClient.Do(pReq)
	if err != nil || pResp.StatusCode != http.StatusAccepted {
		t.Fatalf("POST /message failed: %v %v", pResp, err)
	}
	pResp.Body.Close()
	<-started

	// Trigger shutdown; must not deadlock and must deliver cancelled turnEnd.
	cancel()
	frames := readSSEFrames(t, sseResp.Body, func(f sseFrame) bool { return f.Event == "turnEnd" })
	if len(frames) == 0 || frames[len(frames)-1].Event != "turnEnd" {
		t.Fatalf("expected turnEnd on shutdown, got %+v", frames)
	}
	var te TurnEndEvent
	_ = json.Unmarshal([]byte(frames[len(frames)-1].Data), &te)
	if te.Status != TurnCancelled {
		t.Fatalf("want cancelled on shutdown, got %+v", te)
	}
	select {
	case err := <-serveDone:
		if err != nil {
			t.Fatalf("Serve returned error: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("Serve deadlocked on shutdown")
	}

	if strings.Count(out.String(), tok) != 1 {
		t.Fatalf("expected token printed exactly once, got:\n%s", out.String())
	}
	if errOut.Len() != 0 {
		t.Fatalf("expected no warnings on authenticated loopback, got:\n%s", errOut.String())
	}

	// Test -no-auth on loopback: emits DNS-rebinding warning, no plain-HTTP warning.
	srvNoAuth, _ := NewServer(runner, ServerOptions{})
	ln2, _ := net.Listen("tcp", "127.0.0.1:0")
	var out2, errOut2 bytes.Buffer
	ctx2, cancel2 := context.WithCancel(context.Background())
	cancel2()
	_ = srvNoAuth.Serve(ctx2, ln2, &out2, &errOut2)
	if !strings.Contains(errOut2.String(), "DNS rebinding") || strings.Contains(errOut2.String(), "plain HTTP") {
		t.Fatalf("unexpected loopback -no-auth warnings:\n%s", errOut2.String())
	}

	// Test non-loopback bind (0.0.0.0:0): emits plain-HTTP warning.
	srvWild, _ := NewServer(runner, ServerOptions{Token: tok})
	ln3, err := net.Listen("tcp", "0.0.0.0:0")
	if err == nil {
		var out3, errOut3 bytes.Buffer
		ctx3, cancel3 := context.WithCancel(context.Background())
		cancel3()
		_ = srvWild.Serve(ctx3, ln3, &out3, &errOut3)
		if !strings.Contains(errOut3.String(), "plain HTTP") {
			t.Fatalf("expected plain HTTP warning on non-loopback bind, got:\n%s", errOut3.String())
		}
	}
}

func writeSelfSignedCert(t *testing.T) (certFile, keyFile string, roots *x509.CertPool) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "127.0.0.1"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(time.Hour),
		KeyUsage:              x509.KeyUsageDigitalSignature,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		BasicConstraintsValid: true,
		IPAddresses:           []net.IP{net.ParseIP("127.0.0.1")},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	keyDER, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	certFile = filepath.Join(dir, "cert.pem")
	keyFile = filepath.Join(dir, "key.pem")
	if err := os.WriteFile(certFile, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(keyFile, pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: keyDER}), 0o600); err != nil {
		t.Fatal(err)
	}
	cert, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	roots = x509.NewCertPool()
	roots.AddCert(cert)
	return certFile, keyFile, roots
}

type lockedBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.b.Write(p)
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.b.String()
}

func TestListenAndServeTLS(t *testing.T) {
	certFile, keyFile, roots := writeSelfSignedCert(t)
	srv, err := NewServer(funcRunner{fn: func(
		context.Context, *nemo.Session, string,
		func(string), func(string), func(string),
		func(string, string, string),
		func(string, string, string, bool, string),
	) error {
		return nil
	}}, ServerOptions{}) // no auth so startup also emits the DNS-rebinding warning
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var out, errOut lockedBuffer
	done := make(chan error, 1)
	go func() {
		// Bind the wildcard address so the listener is non-loopback; this is
		// what makes the "plain HTTP" warning suppression meaningful.
		done <- srv.ListenAndServeTLS(ctx, "0.0.0.0:0", certFile, keyFile, &out, &errOut)
	}()

	baseURL := ""
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		select {
		case err := <-done:
			t.Fatalf("server exited before reporting an https URL: %v; stdout=%q stderr=%q", err, out.String(), errOut.String())
		default:
		}
		text := out.String()
		if i := strings.Index(text, "nemo: listening on https://"); i >= 0 {
			rest := text[i+len("nemo: listening on "):]
			if j := strings.IndexByte(rest, '\n'); j >= 0 {
				baseURL = rest[:j]
				break
			}
		}
		time.Sleep(10 * time.Millisecond)
	}
	if baseURL == "" {
		select {
		case err := <-done:
			t.Fatalf("server exited before reporting an https URL: %v; stdout=%q stderr=%q", err, out.String(), errOut.String())
		default:
		}
		t.Fatalf("server did not report an https URL; stdout=%q stderr=%q", out.String(), errOut.String())
	}
	boundAddr := strings.TrimPrefix(baseURL, "https://")
	_, port, err := net.SplitHostPort(boundAddr)
	if err != nil {
		t.Fatalf("parse bound address %q: %v", boundAddr, err)
	}
	// The wildcard bind is not a useful destination; connect over loopback,
	// which is covered by the test certificate's IP SAN.
	baseURL = "https://" + net.JoinHostPort("127.0.0.1", port)

	tr := &http.Transport{
		TLSClientConfig:   &tls.Config{RootCAs: roots},
		ForceAttemptHTTP2: true,
	}
	defer tr.CloseIdleConnections()
	client := &http.Client{Transport: tr}
	resp, err := client.Get(baseURL + "/")
	if err != nil {
		t.Fatalf("HTTPS GET / failed: %v", err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || !strings.Contains(string(body), "<!doctype html>") {
		t.Fatalf("HTTPS GET / = %d %q", resp.StatusCode, string(body))
	}
	if resp.ProtoMajor != 2 {
		t.Fatalf("HTTPS GET / used %s, want HTTP/2", resp.Proto)
	}

	// Exercise SSE flushing over HTTP/2, not just a regular response.
	sseCtx, sseCancel := context.WithTimeout(ctx, 3*time.Second)
	defer sseCancel()
	sseReq, _ := http.NewRequestWithContext(sseCtx, http.MethodGet, baseURL+"/events", nil)
	sseResp, err := client.Do(sseReq)
	if err != nil {
		t.Fatalf("HTTPS GET /events failed: %v", err)
	}
	if sseResp.StatusCode != http.StatusOK || sseResp.ProtoMajor != 2 {
		sseResp.Body.Close()
		t.Fatalf("HTTPS GET /events = %d over %s, want 200 over HTTP/2", sseResp.StatusCode, sseResp.Proto)
	}
	frames := readSSEFrames(t, sseResp.Body, func(f sseFrame) bool { return f.Event == "snapshot" })
	sseResp.Body.Close()
	if len(frames) == 0 || frames[len(frames)-1].Event != "snapshot" {
		t.Fatalf("HTTPS /events did not deliver a snapshot frame: %+v", frames)
	}

	// The listener advertises TLS 1.2 minimum, so a TLS 1.1-only client must fail.
	dialer := &net.Dialer{Timeout: 2 * time.Second}
	conn, err := tls.DialWithDialer(dialer, "tcp", net.JoinHostPort("127.0.0.1", port), &tls.Config{
		RootCAs:    roots,
		MaxVersion: tls.VersionTLS11,
	})
	if err == nil {
		conn.Close()
		t.Fatal("TLS 1.1 handshake succeeded, want TLS 1.2 minimum")
	}

	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("ListenAndServeTLS returned error: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("ListenAndServeTLS did not shut down")
	}

	// Read errOut only after shutdown so the startup writes are complete. The
	// -no-auth warning proves errOut was actually written to; the absence of a
	// plain-HTTP warning proves TLS suppresses it even on a non-loopback bind.
	if !strings.Contains(errOut.String(), "DNS rebinding") {
		t.Fatalf("expected -no-auth startup warning, got: %q", errOut.String())
	}
	if strings.Contains(errOut.String(), "plain HTTP") {
		t.Fatalf("HTTPS startup emitted plain HTTP warning: %q", errOut.String())
	}

	// Empty certificate/key pairs are rejected before attempting to listen.
	var ignored bytes.Buffer
	for _, tc := range []struct {
		name, cert, key string
	}{
		{"empty cert", "", keyFile},
		{"empty key", certFile, ""},
	} {
		if err := srv.ListenAndServeTLS(context.Background(), "127.0.0.1:0", tc.cert, tc.key, &ignored, &ignored); err == nil {
			t.Errorf("%s: ListenAndServeTLS succeeded, want error", tc.name)
		}
	}

	// A malformed certificate fails while loading, before a listener is created.
	bad := filepath.Join(t.TempDir(), "bad.pem")
	if err := os.WriteFile(bad, []byte("not a certificate"), 0o600); err != nil {
		t.Fatal(err)
	}
	err = srv.ListenAndServeTLS(context.Background(), "127.0.0.1:0", bad, keyFile, &ignored, &ignored)
	if err == nil || !strings.Contains(err.Error(), "load TLS certificate") {
		t.Fatalf("ListenAndServeTLS malformed certificate error = %v, want load TLS certificate error", err)
	}
}

func TestListenAndServeTLSCombinedPEMFile(t *testing.T) {
	certFile, keyFile, roots := writeSelfSignedCert(t)
	certPEM, err := os.ReadFile(certFile)
	if err != nil {
		t.Fatal(err)
	}
	keyPEM, err := os.ReadFile(keyFile)
	if err != nil {
		t.Fatal(err)
	}
	combined := filepath.Join(t.TempDir(), "combined.pem")
	if err := os.WriteFile(combined, append(certPEM, keyPEM...), 0o600); err != nil {
		t.Fatal(err)
	}

	srv, err := NewServer(funcRunner{fn: func(
		context.Context, *nemo.Session, string,
		func(string), func(string), func(string),
		func(string, string, string),
		func(string, string, string, bool, string),
	) error {
		return nil
	}}, ServerOptions{})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var out, errOut lockedBuffer
	done := make(chan error, 1)
	go func() {
		done <- srv.ListenAndServeTLS(ctx, "127.0.0.1:0", combined, combined, &out, &errOut)
	}()

	baseURL := ""
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		select {
		case err := <-done:
			t.Fatalf("server exited before reporting an https URL: %v; stdout=%q stderr=%q", err, out.String(), errOut.String())
		default:
		}
		text := out.String()
		if i := strings.Index(text, "nemo: listening on https://"); i >= 0 {
			rest := text[i+len("nemo: listening on "):]
			if j := strings.IndexByte(rest, '\n'); j >= 0 {
				baseURL = rest[:j]
				break
			}
		}
		time.Sleep(10 * time.Millisecond)
	}
	if baseURL == "" {
		select {
		case err := <-done:
			t.Fatalf("server exited before reporting an https URL: %v; stdout=%q stderr=%q", err, out.String(), errOut.String())
		default:
		}
		t.Fatalf("server did not report an https URL; stdout=%q stderr=%q", out.String(), errOut.String())
	}

	tr := &http.Transport{TLSClientConfig: &tls.Config{RootCAs: roots}}
	defer tr.CloseIdleConnections()
	resp, err := (&http.Client{Transport: tr}).Get(baseURL + "/")
	if err != nil {
		t.Fatalf("HTTPS GET / with combined PEM file failed: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("HTTPS GET / = %d, want 200", resp.StatusCode)
	}

	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("ListenAndServeTLS returned error: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("ListenAndServeTLS did not shut down")
	}
}

func TestListenAndServeDirectAndErrors(t *testing.T) {
	noop := funcRunner{fn: func(
		context.Context, *nemo.Session, string,
		func(string), func(string), func(string),
		func(string, string, string),
		func(string, string, string, bool, string),
	) error {
		return nil
	}}

	t.Run("binds, logs URL, serves request, shuts down cleanly", func(t *testing.T) {
		srv, err := NewServer(noop, ServerOptions{ShutdownGrace: 200 * time.Millisecond})
		if err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		var out, errOut lockedBuffer
		done := make(chan error, 1)
		go func() {
			done <- srv.ListenAndServe(ctx, "127.0.0.1:0", &out, &errOut)
		}()

		baseURL := ""
		deadline := time.Now().Add(3 * time.Second)
		for time.Now().Before(deadline) {
			text := out.String()
			if i := strings.Index(text, "nemo: listening on http://"); i >= 0 {
				rest := text[i+len("nemo: listening on "):]
				if j := strings.IndexByte(rest, '\n'); j >= 0 {
					baseURL = rest[:j]
					break
				}
			}
			time.Sleep(10 * time.Millisecond)
		}
		if baseURL == "" {
			t.Fatalf("server did not log http URL; out=%q err=%q", out.String(), errOut.String())
		}

		resp, err := http.Get(baseURL + "/")
		if err != nil || resp.StatusCode != http.StatusOK {
			t.Fatalf("GET / failed: %v %v", resp, err)
		}
		resp.Body.Close()

		cancel()
		select {
		case err := <-done:
			if err != nil {
				t.Fatalf("ListenAndServe returned error: %v", err)
			}
		case <-time.After(3 * time.Second):
			t.Fatal("ListenAndServe did not shut down")
		}
	})

	t.Run("invalid addr, already-bound addr, nil out/errOut", func(t *testing.T) {
		srv1, _ := NewServer(noop, ServerOptions{})
		if err := srv1.ListenAndServe(context.Background(), ":8787", nil, nil); err == nil {
			t.Fatal("expected invalid addr error")
		}
		srv1.Broker().Shutdown(time.Second, 0)

		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		defer ln.Close()
		srv2, _ := NewServer(noop, ServerOptions{})
		if err := srv2.ListenAndServe(context.Background(), ln.Addr().String(), nil, nil); err == nil {
			t.Fatal("expected already-bound error")
		}
		srv2.Broker().Shutdown(time.Second, 0)

		// nil out and errOut with cancelled ctx must not panic.
		srv3, _ := NewServer(noop, ServerOptions{})
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		if err := srv3.ListenAndServe(ctx, "127.0.0.1:0", nil, nil); err != nil {
			t.Fatalf("ListenAndServe with nil writers: %v", err)
		}
	})

	t.Run("IPv6 loopback emits no plain-HTTP warning", func(t *testing.T) {
		ln, err := net.Listen("tcp", "[::1]:0")
		if err != nil {
			t.Skipf("IPv6 loopback unavailable: %v", err)
		}
		tok, _ := GenerateToken()
		srv, _ := NewServer(noop, ServerOptions{Token: tok})
		var out, errOut bytes.Buffer
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		if err := srv.Serve(ctx, ln, &out, &errOut); err != nil {
			t.Fatalf("Serve IPv6 loopback failed: %v", err)
		}
		if strings.Contains(errOut.String(), "plain HTTP") {
			t.Fatalf("IPv6 loopback emitted plain HTTP warning: %q", errOut.String())
		}
	})

	t.Run("unexpected listener error in serve returns error and shuts down broker", func(t *testing.T) {
		srv, _ := NewServer(noop, ServerOptions{})
		errLn := &failingListener{err: fmt.Errorf("accept exploded")}
		err := srv.Serve(context.Background(), errLn, nil, nil)
		if err == nil || !strings.Contains(err.Error(), "accept exploded") {
			t.Fatalf("want accept error, got %v", err)
		}
		// Broker must have been shut down.
		if _, err := srv.Broker().StartTurn(context.Background(), "after"); err != ErrShuttingDown {
			t.Fatalf("expected broker shut down after listener error, got %v", err)
		}
	})
}

type failingListener struct {
	err error
}

func (l *failingListener) Accept() (net.Conn, error) { return nil, l.err }
func (l *failingListener) Close() error              { return nil }
func (l *failingListener) Addr() net.Addr {
	return &net.TCPAddr{IP: net.ParseIP("127.0.0.1"), Port: 12345}
}

func TestServerMessageCancelDecodeAuthAndCrossOrigin(t *testing.T) {
	started := make(chan struct{}, 1)
	release := make(chan struct{})
	var blockMu sync.Mutex
	shouldBlock := false

	runner := funcRunner{fn: func(
		ctx context.Context, s *nemo.Session, msg string,
		onR, onC, onS func(string),
		onTS func(string, string, string),
		onTE func(string, string, string, bool, string),
	) error {
		blockMu.Lock()
		blk := shouldBlock
		blockMu.Unlock()
		if blk {
			select {
			case started <- struct{}{}:
			default:
			}
			select {
			case <-release:
			case <-ctx.Done():
				return ctx.Err()
			}
		}
		onC("ok")
		return nil
	}}

	tok, _ := GenerateToken()
	srv, err := NewServer(runner, ServerOptions{Token: tok})
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Broker().Shutdown(time.Second, 0)
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	doReq := func(method, path, body, auth, ct string, extraHeaders map[string]string) *http.Response {
		t.Helper()
		var r io.Reader
		if body != "" {
			r = strings.NewReader(body)
		}
		req, err := http.NewRequest(method, ts.URL+path, r)
		if err != nil {
			t.Fatal(err)
		}
		if auth != "" {
			req.Header.Set("Authorization", auth)
		}
		if ct != "" {
			req.Header.Set("Content-Type", ct)
		}
		for k, v := range extraHeaders {
			req.Header.Set(k, v)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		return resp
	}

	waitTurnDone := func(t *testing.T, resp *http.Response) {
		t.Helper()
		var body struct {
			Turn string `json:"turn"`
		}
		if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
			t.Fatalf("decode turn response: %v", err)
		}
		resp.Body.Close()
		deadline := time.Now().Add(2 * time.Second)
		for time.Now().Before(deadline) {
			var running bool
			_ = srv.Broker().do(context.Background(), func() {
				running = srv.Broker().active != nil && srv.Broker().active.id == body.Turn
			})
			if !running {
				return
			}
			time.Sleep(2 * time.Millisecond)
		}
		t.Fatalf("timed out waiting for turn %s to finish", body.Turn)
	}

	assertAPISecurityHeaders := func(t *testing.T, h http.Header) {
		t.Helper()
		if h.Get("Cache-Control") != "no-store" ||
			h.Get("X-Content-Type-Options") != "nosniff" ||
			h.Get("Referrer-Policy") != "no-referrer" {
			t.Fatalf("missing API security headers: %+v", h)
		}
	}

	t.Run("auth schemes, case-insensitive Bearer, query token on POST", func(t *testing.T) {
		// Case-insensitive bearer accepted.
		for _, scheme := range []string{"bearer", "BEARER", "BeArEr"} {
			resp := doReq("POST", "/cancel", `{"turn":"nope"}`, scheme+" "+tok, "application/json", nil)
			assertAPISecurityHeaders(t, resp.Header)
			resp.Body.Close()
			if resp.StatusCode != http.StatusConflict {
				t.Fatalf("scheme %q: want 409 (passed auth), got %d", scheme, resp.StatusCode)
			}
		}
		// Invalid auth headers -> 401.
		for _, badAuth := range []string{"Basic abc", "Bearer", "Bearer ", "Bearer  " + tok} {
			resp := doReq("POST", "/message", `{"prompt":"hi"}`, badAuth, "application/json", nil)
			resp.Body.Close()
			if resp.StatusCode != http.StatusUnauthorized {
				t.Fatalf("auth %q: want 401, got %d", badAuth, resp.StatusCode)
			}
		}
		// ?token= on POST /message and POST /cancel -> 400.
		for _, p := range []string{"/message?token=" + tok, "/cancel?token=" + tok} {
			resp := doReq("POST", p, `{}`, "Bearer "+tok, "application/json", nil)
			resp.Body.Close()
			if resp.StatusCode != http.StatusBadRequest {
				t.Fatalf("POST %s: want 400, got %d", p, resp.StatusCode)
			}
		}
	})

	t.Run("cross-origin, same-origin, unauthenticated cross-origin 403 before 401, 405 methods", func(t *testing.T) {
		// Cross-origin POST /cancel -> 403.
		r1 := doReq("POST", "/cancel", `{"turn":"t1"}`, "Bearer "+tok, "application/json", map[string]string{
			"Origin":         "https://evil.example",
			"Sec-Fetch-Site": "cross-site",
		})
		r1.Body.Close()
		if r1.StatusCode != http.StatusForbidden {
			t.Fatalf("cross-origin POST /cancel: want 403, got %d", r1.StatusCode)
		}

		// Origin-only cross-origin (no Sec-Fetch-Site) -> 403.
		r2 := doReq("POST", "/message", `{"prompt":"hi"}`, "Bearer "+tok, "application/json", map[string]string{
			"Origin": "https://evil.example",
		})
		r2.Body.Close()
		if r2.StatusCode != http.StatusForbidden {
			t.Fatalf("Origin-only cross-origin POST /message: want 403, got %d", r2.StatusCode)
		}

		// Unauthenticated cross-origin -> 403 before 401.
		r3 := doReq("POST", "/message", `{"prompt":"hi"}`, "", "application/json", map[string]string{
			"Origin":         "https://evil.example",
			"Sec-Fetch-Site": "cross-site",
		})
		r3.Body.Close()
		if r3.StatusCode != http.StatusForbidden {
			t.Fatalf("unauthenticated cross-origin: want 403 before 401, got %d", r3.StatusCode)
		}

		// Same-origin POST /message -> 202.
		r4 := doReq("POST", "/message", `{"prompt":"same-origin"}`, "Bearer "+tok, "application/json", map[string]string{
			"Origin":         ts.URL,
			"Sec-Fetch-Site": "same-origin",
		})
		if r4.StatusCode != http.StatusAccepted {
			r4.Body.Close()
			t.Fatalf("same-origin POST /message: want 202, got %d", r4.StatusCode)
		}
		waitTurnDone(t, r4)

		// OPTIONS /message -> 405 with Allow: POST; POST / -> 405 with Allow: GET.
		rOpt := doReq("OPTIONS", "/message", "", "", "", nil)
		rOpt.Body.Close()
		if rOpt.StatusCode != http.StatusMethodNotAllowed || rOpt.Header.Get("Allow") != "POST" {
			t.Fatalf("OPTIONS /message: want 405 Allow:POST, got %d %q", rOpt.StatusCode, rOpt.Header.Get("Allow"))
		}
		rPostRoot := doReq("POST", "/", "", "", "", nil)
		rPostRoot.Body.Close()
		if rPostRoot.StatusCode != http.StatusMethodNotAllowed || rPostRoot.Header.Get("Allow") != "GET" {
			t.Fatalf("POST /: want 405 Allow:GET, got %d %q", rPostRoot.StatusCode, rPostRoot.Header.Get("Allow"))
		}
	})

	t.Run("decodeJSONBody edge cases on /message and /cancel", func(t *testing.T) {
		cases := []struct {
			name   string
			path   string
			ct     string
			body   string
			status int
		}{
			{"missing content-type", "/message", "", `{"prompt":"hi"}`, http.StatusUnsupportedMediaType},
			{"invalid content-type", "/message", ";;;", `{"prompt":"hi"}`, http.StatusUnsupportedMediaType},
			{"malformed json", "/message", "application/json", `{bad`, http.StatusBadRequest},
			{"wrong json type", "/message", "application/json", `{"prompt":123}`, http.StatusBadRequest},
			{"multiple json objects", "/message", "application/json", `{"prompt":"a"}{"prompt":"b"}`, http.StatusBadRequest},
			{"trailing tokens", "/message", "application/json", `{"prompt":"a"} trailing`, http.StatusBadRequest},
			{"oversized trailing bytes", "/message", "application/json", `{"prompt":"a"}` + strings.Repeat(" ", MaxRequestBodyBytes), http.StatusRequestEntityTooLarge},
			{"blank prompt", "/message", "application/json", `{"prompt":"   \t\n"}`, http.StatusBadRequest},
			{"cancel missing turn", "/cancel", "application/json", `{}`, http.StatusBadRequest},
			{"cancel blank turn", "/cancel", "application/json", `{"turn":"  "}`, http.StatusBadRequest},
			{"cancel bad json", "/cancel", "application/json", `{bad`, http.StatusBadRequest},
			{"cancel wrong content-type", "/cancel", "text/plain", `{"turn":"t1"}`, http.StatusUnsupportedMediaType},
			{"cancel oversized body", "/cancel", "application/json", `{"turn":"` + strings.Repeat("a", MaxRequestBodyBytes+10) + `"}`, http.StatusRequestEntityTooLarge},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				resp := doReq("POST", tc.path, tc.body, "Bearer "+tok, tc.ct, nil)
				assertAPISecurityHeaders(t, resp.Header)
				resp.Body.Close()
				if resp.StatusCode != tc.status {
					t.Fatalf("%s: got %d, want %d", tc.name, resp.StatusCode, tc.status)
				}
			})
		}

		// Exact MaxRequestBodyBytes (1 MiB) accepted.
		prefix := `{"prompt":"`
		suffix := `"}`
		exactBody := prefix + strings.Repeat("x", MaxRequestBodyBytes-len(prefix)-len(suffix)) + suffix
		if len(exactBody) != MaxRequestBodyBytes {
			t.Fatalf("test setup error: len=%d", len(exactBody))
		}
		rExact := doReq("POST", "/message", exactBody, "Bearer "+tok, "application/json", nil)
		if rExact.StatusCode != http.StatusAccepted {
			rExact.Body.Close()
			t.Fatalf("exact 1 MiB body: got %d, want 202", rExact.StatusCode)
		}
		waitTurnDone(t, rExact)
	})

	t.Run("busy 409, wrong turn cancel 409, and shutdown 503", func(t *testing.T) {
		blockMu.Lock()
		shouldBlock = true
		blockMu.Unlock()

		r1 := doReq("POST", "/message", `{"prompt":"hold"}`, "Bearer "+tok, "application/json", nil)
		r1.Body.Close()
		if r1.StatusCode != http.StatusAccepted {
			t.Fatalf("start blocking turn: got %d", r1.StatusCode)
		}
		<-started

		// Busy 409 on /message.
		rBusy := doReq("POST", "/message", `{"prompt":"second"}`, "Bearer "+tok, "application/json", nil)
		rBusy.Body.Close()
		if rBusy.StatusCode != http.StatusConflict {
			t.Fatalf("busy POST /message: got %d, want 409", rBusy.StatusCode)
		}

		// Wrong turn 409 on /cancel.
		rWrong := doReq("POST", "/cancel", `{"turn":"wrong-id"}`, "Bearer "+tok, "application/json", nil)
		rWrong.Body.Close()
		if rWrong.StatusCode != http.StatusConflict {
			t.Fatalf("wrong turn POST /cancel: got %d, want 409", rWrong.StatusCode)
		}

		close(release)
		srv.Broker().Shutdown(time.Second, 0)

		// Post-shutdown: 503 on /message, /cancel, /events.
		for _, tc := range []struct{ method, path, body string }{
			{"POST", "/message", `{"prompt":"after"}`},
			{"POST", "/cancel", `{"turn":"t1"}`},
			{"GET", "/events", ""},
		} {
			resp := doReq(tc.method, tc.path, tc.body, "Bearer "+tok, "application/json", nil)
			resp.Body.Close()
			if resp.StatusCode != http.StatusServiceUnavailable {
				t.Fatalf("shutdown %s %s: got %d, want 503", tc.method, tc.path, resp.StatusCode)
			}
		}
	})
}

type stalledResponseWriter struct {
	header   http.Header
	code     int
	deadline time.Time
	writes   int
}

func (w *stalledResponseWriter) Header() http.Header {
	if w.header == nil {
		w.header = make(http.Header)
	}
	return w.header
}
func (w *stalledResponseWriter) WriteHeader(code int) { w.code = code }
func (w *stalledResponseWriter) Flush()               {}
func (w *stalledResponseWriter) SetWriteDeadline(t time.Time) error {
	w.deadline = t
	return nil
}
func (w *stalledResponseWriter) Write(p []byte) (int, error) {
	w.writes++
	if w.writes == 1 {
		return len(p), nil
	}
	// Simulate write hitting deadline.
	return 0, os.ErrDeadlineExceeded
}

func TestServerEventsReplayHeadEmptySinceTimeoutOverflowAndRealDisplay(t *testing.T) {
	t.Run("valid ?since=, ?since=<head> immediate : connected, empty ?since= overrides Last-Event-ID, SSE headers", func(t *testing.T) {
		runner := funcRunner{fn: func(
			ctx context.Context, s *nemo.Session, msg string,
			onR, onC, onS func(string),
			onTS func(string, string, string),
			onTE func(string, string, string, bool, string),
		) error {
			onC("hello")
			return nil
		}}
		srv, _ := NewServer(runner, ServerOptions{})
		defer srv.Broker().Shutdown(time.Second, 0)
		ts := httptest.NewServer(srv.Handler())
		defer ts.Close()

		// Run one turn and wait deterministically for it to finish so seq advances.
		pResp, err := http.Post(ts.URL+"/message", "application/json", strings.NewReader(`{"prompt":"go"}`))
		if err != nil || pResp.StatusCode != http.StatusAccepted {
			t.Fatalf("POST /message failed: %v %v", pResp, err)
		}
		var startedTurn struct {
			Turn string `json:"turn"`
		}
		_ = json.NewDecoder(pResp.Body).Decode(&startedTurn)
		pResp.Body.Close()
		deadline := time.Now().Add(2 * time.Second)
		for time.Now().Before(deadline) {
			var active bool
			_ = srv.Broker().do(context.Background(), func() {
				active = srv.Broker().active != nil && srv.Broker().active.id == startedTurn.Turn
			})
			if !active {
				break
			}
			time.Sleep(2 * time.Millisecond)
		}

		// Valid ?since=<epoch>:0 replays missed events without snapshot and sets SSE headers.
		r1, err := http.Get(ts.URL + "/events?since=" + srv.Broker().Epoch() + ":0")
		if err != nil || r1.StatusCode != 200 {
			t.Fatalf("GET /events?since=0 failed: %v %v", r1, err)
		}
		if r1.Header.Get("Content-Type") != "text/event-stream; charset=utf-8" ||
			r1.Header.Get("Cache-Control") != "no-store, no-transform" ||
			r1.Header.Get("X-Accel-Buffering") != "no" ||
			r1.Header.Get("X-Content-Type-Options") != "nosniff" ||
			r1.Header.Get("Referrer-Policy") != "no-referrer" {
			t.Fatalf("unexpected SSE headers: %+v", r1.Header)
		}
		frames1 := readSSEFrames(t, r1.Body, func(f sseFrame) bool { return f.Event == "turnEnd" })
		r1.Body.Close()
		if len(frames1) == 0 || frames1[0].Event == "snapshot" {
			t.Fatalf("expected replay via ?since=, got %+v", frames1)
		}
		headCursor := frames1[len(frames1)-1].ID

		// ?since=<head> immediately flushes ": connected\n\n".
		rHead, err := http.Get(ts.URL + "/events?since=" + headCursor)
		if err != nil || rHead.StatusCode != 200 {
			t.Fatalf("GET /events?since=head failed: %v %v", rHead, err)
		}
		br := bufio.NewReader(rHead.Body)
		line, err := br.ReadString('\n')
		rHead.Body.Close()
		if err != nil || line != ": connected\n" {
			t.Fatalf("expected immediate ': connected\\n' at head cursor, got %q err=%v", line, err)
		}

		// Empty ?since= overrides valid Last-Event-ID -> sends snapshot.
		reqEmpty, _ := http.NewRequest("GET", ts.URL+"/events?since=", nil)
		reqEmpty.Header.Set("Last-Event-ID", srv.Broker().Epoch()+":0")
		rEmpty, err := http.DefaultClient.Do(reqEmpty)
		if err != nil || rEmpty.StatusCode != 200 {
			t.Fatalf("GET /events?since= failed: %v %v", rEmpty, err)
		}
		framesEmpty := readSSEFrames(t, rEmpty.Body, func(f sseFrame) bool { return true })
		rEmpty.Body.Close()
		if len(framesEmpty) == 0 || framesEmpty[0].Event != "snapshot" {
			t.Fatalf("empty ?since= should override Last-Event-ID with snapshot, got %+v", framesEmpty)
		}
	})

	t.Run("stalled client hits WriteTimeout and unsubscribes cleanly", func(t *testing.T) {
		srv, _ := NewServer(funcRunner{fn: func(
			context.Context, *nemo.Session, string,
			func(string), func(string), func(string),
			func(string, string, string),
			func(string, string, string, bool, string),
		) error {
			return nil
		}}, ServerOptions{
			Broker:            BrokerOptions{MaxStreams: 1},
			HeartbeatInterval: 20 * time.Millisecond,
			WriteTimeout:      25 * time.Millisecond,
		})
		defer srv.Broker().Shutdown(time.Second, 0)

		rw := &stalledResponseWriter{}
		req := httptest.NewRequest("GET", "/events", nil)
		done := make(chan struct{})
		go func() {
			srv.Handler().ServeHTTP(rw, req)
			close(done)
		}()
		select {
		case <-done:
		case <-time.After(2 * time.Second):
			t.Fatal("stalled client did not exit on WriteTimeout")
		}
		if rw.deadline.IsZero() {
			t.Fatal("SetWriteDeadline was not called")
		}
		// Stream slot must now be free.
		c, _, _, err := srv.Broker().Subscribe(context.Background(), "")
		if err != nil {
			t.Fatalf("stream slot not freed after WriteTimeout exit: %v", err)
		}
		srv.Broker().Unsubscribe(c)
	})

	t.Run("client overflow frees MaxStreams slot", func(t *testing.T) {
		runner := funcRunner{fn: func(
			ctx context.Context, s *nemo.Session, msg string,
			onR, onC, onS func(string),
			onTS func(string, string, string),
			onTE func(string, string, string, bool, string),
		) error {
			for i := 0; i < 8; i++ {
				onC("delta ")
			}
			return nil
		}}
		srv, _ := NewServer(runner, ServerOptions{
			Broker: BrokerOptions{MaxStreams: 1, MaxClientEvents: 2},
		})
		defer srv.Broker().Shutdown(time.Second, 0)

		slow, _, _, err := srv.Broker().Subscribe(context.Background(), "")
		if err != nil {
			t.Fatal(err)
		}
		// Slot is full.
		if _, _, _, err := srv.Broker().Subscribe(context.Background(), ""); err != ErrStreamLimit {
			t.Fatalf("expected ErrStreamLimit while slot occupied, got %v", err)
		}

		// Burst events so slow client overflows and is removed from broker.clients.
		_, err = srv.Broker().StartTurn(context.Background(), "burst")
		if err != nil {
			t.Fatal(err)
		}
		select {
		case <-slow.closeCh:
		case <-time.After(2 * time.Second):
			t.Fatal("slow client did not overflow")
		}

		// New client can now subscribe because overflow freed MaxStreams.
		c2, _, _, err := srv.Broker().Subscribe(context.Background(), "")
		if err != nil {
			t.Fatalf("expected MaxStreams slot freed after overflow, got %v", err)
		}
		srv.Broker().Unsubscribe(c2)
	})

	t.Run("real nemo.Agent write tool emits display event over /events", func(t *testing.T) {
		targetPath := filepath.Join(t.TempDir(), "hello.txt")
		argsJSON, _ := json.Marshal(map[string]string{
			"path":    targetPath,
			"content": "display line 1\ndisplay line 2\n",
		})
		upstream := &scriptedUpstream{}
		upstream.handlers = []func(http.ResponseWriter, *http.Request){
			func(w http.ResponseWriter, r *http.Request) {
				writeOpenAIToolSSE(w, "tc_write", "write", string(argsJSON))
			},
			func(w http.ResponseWriter, r *http.Request) {
				writeOpenAIContentSSE(w, "file written", 10, 5)
			},
		}
		upSrv := httptest.NewServer(upstream)
		defer upSrv.Close()

		ag := &nemo.Agent{
			Endpoint: upSrv.URL,
			Model:    "test-model",
			Tools:    []nemo.Tool{nemo.NewWriteTool()},
		}
		srv, err := NewServer(ag, ServerOptions{})
		if err != nil {
			t.Fatal(err)
		}
		defer srv.Broker().Shutdown(time.Second, 0)
		ts := httptest.NewServer(srv.Handler())
		defer ts.Close()

		sseResp, err := http.Get(ts.URL + "/events")
		if err != nil || sseResp.StatusCode != 200 {
			t.Fatalf("GET /events failed: %v %v", sseResp, err)
		}
		defer sseResp.Body.Close()

		pResp, err := http.Post(ts.URL+"/message", "application/json", strings.NewReader(`{"prompt":"write file"}`))
		if err != nil || pResp.StatusCode != http.StatusAccepted {
			t.Fatalf("POST /message failed: %v %v", pResp, err)
		}
		pResp.Body.Close()

		frames := readSSEFrames(t, sseResp.Body, func(f sseFrame) bool { return f.Event == "turnEnd" })
		sawDisplay := false
		for _, f := range frames {
			if f.Event == "display" {
				var te TextEvent
				if err := json.Unmarshal([]byte(f.Data), &te); err != nil {
					t.Fatalf("unmarshal display: %v", err)
				}
				if strings.Contains(te.Text, "display line 1") {
					sawDisplay = true
				}
			}
		}
		if !sawDisplay {
			t.Fatalf("expected real display event over /events, got frames: %+v", frames)
		}
	})
}
