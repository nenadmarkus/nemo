package remote

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"image"
	"image/color"
	"image/png"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"nemo"
	"nemo/cmd/nemo/internal/pastemarker"
)

type chunkReader struct {
	data      []byte
	chunkSize int
	pos       int
}

func (c *chunkReader) Read(p []byte) (int, error) {
	if c.pos >= len(c.data) {
		return 0, io.EOF
	}
	n := min(c.chunkSize, len(p), len(c.data)-c.pos)
	copy(p[:n], c.data[c.pos:c.pos+n])
	c.pos += n
	return n, nil
}

type blockingReader struct {
	first   []byte
	sent    bool
	started chan struct{}
	release chan struct{}
}

func (b *blockingReader) Read(p []byte) (int, error) {
	if !b.sent {
		b.sent = true
		n := copy(p, b.first)
		close(b.started)
		return n, nil
	}
	<-b.release
	return 0, io.EOF
}

func TestAttachmentStoreLifecycleAndQuotas(t *testing.T) {
	store := newAttachmentStore(1024, 512, 2, 1500, 4096, 2, time.Minute)
	defer store.close()

	// Validation errors.
	if _, err := store.create(nil); !errors.Is(err, ErrEmptyAttachment) {
		t.Fatalf("empty: got %v, want ErrEmptyAttachment", err)
	}
	if _, err := store.create(bytes.Repeat([]byte("a"), 1025)); !errors.Is(err, ErrAttachmentTooLarge) {
		t.Fatalf("too large: got %v, want ErrAttachmentTooLarge", err)
	}
	if _, err := store.create([]byte{0xff, 0xfe}); !errors.Is(err, ErrInvalidAttachment) {
		t.Fatalf("invalid utf8: got %v, want ErrInvalidAttachment", err)
	}

	// Create first attachment (600 bytes, 3 lines).
	payload1 := strings.Repeat("x", 199) + "\n" + strings.Repeat("y", 199) + "\n" + strings.Repeat("z", 200)
	meta1, err := store.create([]byte(payload1))
	if err != nil {
		t.Fatalf("create 1: %v", err)
	}
	if meta1.ID == "" || meta1.Lines != 3 || meta1.Bytes != len(payload1) {
		t.Fatalf("meta1 = %+v, want non-empty ID, 3 lines, %d bytes", meta1, len(payload1))
	}

	// Create second attachment (600 bytes) -> hits count limit (2).
	meta2, err := store.create(bytes.Repeat([]byte("b"), 600))
	if err != nil {
		t.Fatalf("create 2: %v", err)
	}
	if _, err := store.create([]byte("third")); !errors.Is(err, ErrAttachmentLimit) {
		t.Fatalf("count limit: got %v, want ErrAttachmentLimit", err)
	}

	// Delete second attachment; verify file removed and quota freed.
	store.mu.Lock()
	path1 := store.pending[meta1.ID].path
	path2 := store.pending[meta2.ID].path
	dir := store.dir
	store.mu.Unlock()

	info, err := os.Stat(path1)
	if err != nil {
		t.Fatalf("stat path1: %v", err)
	}
	if perm := info.Mode().Perm(); perm != 0o600 {
		t.Fatalf("file perm = %o, want 0600", perm)
	}

	if err := store.delete(meta2.ID); err != nil {
		t.Fatalf("delete 2: %v", err)
	}
	if _, err := os.Stat(path2); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("deleted attachment file still exists: err=%v", err)
	}
	if err := store.delete(meta2.ID); !errors.Is(err, ErrAttachmentNotFound) {
		t.Fatalf("double delete: got %v, want ErrAttachmentNotFound", err)
	}

	// Byte quota check: 600 pending + 901 > 1500 -> ErrAttachmentLimit.
	if _, err := store.create(bytes.Repeat([]byte("c"), 901)); !errors.Is(err, ErrAttachmentLimit) {
		t.Fatalf("byte limit: got %v, want ErrAttachmentLimit", err)
	}

	// Exact fit (600 + 900 == 1500) succeeds.
	meta3, err := store.create(bytes.Repeat([]byte("c"), 900))
	if err != nil {
		t.Fatalf("create exact byte limit: %v", err)
	}

	// Consume atomicity: errors must not consume any valid sibling ID.
	if _, err := store.consume([]string{meta1.ID, meta3.ID, "extra"}); !errors.Is(err, ErrTooManyAttachments) {
		t.Fatalf("too many: got %v, want ErrTooManyAttachments", err)
	}
	if _, err := store.consume([]string{meta1.ID, meta1.ID}); !errors.Is(err, ErrDuplicateAttachment) {
		t.Fatalf("dup: got %v, want ErrDuplicateAttachment", err)
	}
	if _, err := store.consume([]string{meta1.ID, "missing"}); !errors.Is(err, ErrAttachmentNotFound) {
		t.Fatalf("missing: got %v, want ErrAttachmentNotFound", err)
	}

	// Valid consume returns entries in order and leaves files readable on disk.
	consumed, err := store.consume([]string{meta3.ID, meta1.ID})
	if err != nil {
		t.Fatalf("consume valid: %v", err)
	}
	if len(consumed) != 2 || consumed[0].id != meta3.ID || consumed[1].id != meta1.ID {
		t.Fatalf("consumed order mismatch: %+v", consumed)
	}
	got1, err := os.ReadFile(consumed[1].path)
	if err != nil || string(got1) != payload1 {
		t.Fatalf("consumed file 1 mismatch: err=%v len=%d", err, len(got1))
	}

	// Consumed attachment can no longer be deleted or re-consumed.
	if err := store.delete(meta1.ID); !errors.Is(err, ErrAttachmentNotFound) {
		t.Fatalf("delete consumed: got %v, want ErrAttachmentNotFound", err)
	}
	if _, err := store.consume([]string{meta1.ID}); !errors.Is(err, ErrAttachmentNotFound) {
		t.Fatalf("re-consume: got %v, want ErrAttachmentNotFound", err)
	}

	// Close removes entire temp directory and blocks further operations.
	store.close()
	if _, err := os.Stat(dir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("temp dir still exists after close: err=%v", err)
	}
	if _, err := store.create([]byte("after close")); !errors.Is(err, ErrShuttingDown) {
		t.Fatalf("create after close: got %v, want ErrShuttingDown", err)
	}
	if err := store.delete("x"); !errors.Is(err, ErrShuttingDown) {
		t.Fatalf("delete after close: got %v, want ErrShuttingDown", err)
	}
	if _, err := store.consume([]string{"x"}); !errors.Is(err, ErrShuttingDown) {
		t.Fatalf("consume after close: got %v, want ErrShuttingDown", err)
	}
}

func TestAttachmentStreamingUTF8Boundaries(t *testing.T) {
	store := newAttachmentStore(4096, 4096, 16, 16384, 16384, 16, time.Minute)
	defer store.close()

	valid := []byte("ascii\né\n中\n🚀\n\ufffd\nend")
	for _, chunkSize := range []int{1, 2, 3, 4, 5, 7} {
		meta, err := store.createFromReader(context.Background(), &chunkReader{data: valid, chunkSize: chunkSize}, -1, "text/plain", "")
		if err != nil {
			t.Fatalf("chunkSize=%d: unexpected err %v", chunkSize, err)
		}
		if meta.Bytes != len(valid) || meta.Lines != 6 {
			t.Fatalf("chunkSize=%d: meta=%+v", chunkSize, meta)
		}
		consumed, err := store.consume([]string{meta.ID})
		if err != nil {
			t.Fatalf("consume chunkSize=%d: %v", chunkSize, err)
		}
		got, err := os.ReadFile(consumed[0].path)
		if err != nil || !bytes.Equal(got, valid) {
			t.Fatalf("chunkSize=%d: file mismatch err=%v", chunkSize, err)
		}
	}

	invalidCases := []struct {
		name string
		data []byte
	}{
		{"truncated 3-byte at EOF", []byte{'a', 0xe4, 0xb8}},
		{"truncated 4-byte at EOF", []byte{'a', 0xf0, 0x9f, 0x9a}},
		{"stray continuation", []byte{'a', 0x80, 'b'}},
		{"overlong 2-byte", []byte{'a', 0xc0, 0xaf, 'b'}},
		{"overlong 3-byte", []byte{'a', 0xe0, 0x80, 0xaf}},
		{"invalid 0xff", []byte{'a', 0xff}},
	}
	for _, tc := range invalidCases {
		for _, chunkSize := range []int{1, 2, 3} {
			if _, err := store.createFromReader(context.Background(), &chunkReader{data: tc.data, chunkSize: chunkSize}, -1, "text/plain", ""); !errors.Is(err, ErrInvalidAttachment) {
				t.Fatalf("%s (chunk=%d): got %v, want ErrInvalidAttachment", tc.name, chunkSize, err)
			}
		}
	}

	// Verify no orphaned files remain in pending after rejected streams.
	store.mu.Lock()
	defer store.mu.Unlock()
	if len(store.pending) != 0 || store.pendingBytes != 0 || store.inFlight != 0 || store.inFlightBytes != 0 {
		t.Fatalf("dirty store accounting after failed streams: pending=%d bytes=%d inFlight=%d inFlightBytes=%d",
			len(store.pending), store.pendingBytes, store.inFlight, store.inFlightBytes)
	}
}

func TestAttachmentRetainedBytesPruning(t *testing.T) {
	// Retained cap is 100 bytes; pending cap is larger so uploads succeed.
	store := newAttachmentStore(1024, 1024, 16, 4096, 100, 16, time.Minute)
	defer store.close()

	uploadAndConsume := func(size int) string {
		m, err := store.create(bytes.Repeat([]byte("a"), size))
		if err != nil {
			t.Fatalf("create(%d): %v", size, err)
		}
		out, err := store.consume([]string{m.ID})
		if err != nil {
			t.Fatalf("consume(%d): %v", size, err)
		}
		return out[0].path
	}

	p1 := uploadAndConsume(60) // retained=60
	p2 := uploadAndConsume(60) // retained=120 > 100 -> evicts p1, retained=60
	if _, err := os.Stat(p1); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("p1 should have been pruned: err=%v", err)
	}
	if _, err := os.Stat(p2); err != nil {
		t.Fatalf("p2 should remain: err=%v", err)
	}

	// A single newly consumed batch exceeding maxRetainedBytes prunes all older
	// files (p2) but never deletes its own freshly consumed file (p3).
	p3 := uploadAndConsume(150)
	if _, err := os.Stat(p2); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("p2 should have been pruned: err=%v", err)
	}
	if _, err := os.Stat(p3); err != nil {
		t.Fatalf("current turn's file p3 must not be pruned: err=%v", err)
	}
}

func TestAttachmentUploadContextCancelCleansUpFile(t *testing.T) {
	store := newAttachmentStore(4096, 4096, 4, 8192, 8192, 4, time.Minute)
	defer store.close()

	ctx, cancel := context.WithCancel(context.Background())
	br := &blockingReader{
		first:   []byte("partial data"),
		started: make(chan struct{}),
		release: make(chan struct{}),
	}

	errCh := make(chan error, 1)
	go func() {
		_, err := store.createFromReader(ctx, br, -1, "text/plain", "")
		errCh <- err
	}()

	<-br.started
	cancel()
	close(br.release)

	err := <-errCh
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("got %v, want context.Canceled", err)
	}

	store.mu.Lock()
	dir := store.dir
	inFlight := store.inFlight
	inFlightBytes := store.inFlightBytes
	pending := len(store.pending)
	store.mu.Unlock()

	if inFlight != 0 || inFlightBytes != 0 || pending != 0 {
		t.Fatalf("leak after cancel: inFlight=%d bytes=%d pending=%d", inFlight, inFlightBytes, pending)
	}
	if dir != "" {
		entries, _ := os.ReadDir(dir)
		if len(entries) != 0 {
			t.Fatalf("expected temp file removed on cancel, found %d entries", len(entries))
		}
	}
}

func TestAttachmentTTLExpirationAndBrokerSweep(t *testing.T) {
	var (
		mu         sync.Mutex
		gotPrompts []string
	)
	runner := funcRunner{fn: func(
		ctx context.Context, s *nemo.Session, msg string,
		onR, onC, onS func(string),
		onTS func(string, string, string),
		onTE func(string, string, string, bool, string),
	) error {
		mu.Lock()
		gotPrompts = append(gotPrompts, msg)
		mu.Unlock()
		return nil
	}}

	b, err := NewBroker(runner, BrokerOptions{
		AttachmentTTL: 80 * time.Millisecond,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer b.Shutdown(time.Second, 0)

	// Upload one abandoned attachment and one consumed attachment.
	abandoned, err := b.CreateAttachment([]byte("abandoned content"))
	if err != nil {
		t.Fatal(err)
	}
	consumedMeta, err := b.CreateAttachment([]byte("consumed content"))
	if err != nil {
		t.Fatal(err)
	}

	b.attachments.mu.Lock()
	abandonedPath := b.attachments.pending[abandoned.ID].path
	consumedPath := b.attachments.pending[consumedMeta.ID].path
	b.attachments.mu.Unlock()

	// Consume the second attachment immediately.
	if _, err := b.StartTurnWithAttachments(context.Background(), "", []string{consumedMeta.ID}); err != nil {
		t.Fatalf("StartTurnWithAttachments: %v", err)
	}

	// Wait for background TTL sweep to delete the abandoned file.
	deadline := time.Now().Add(2 * time.Second)
	for {
		if _, err := os.Stat(abandonedPath); errors.Is(err, os.ErrNotExist) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("abandoned attachment %s was not swept after TTL", abandonedPath)
		}
		time.Sleep(20 * time.Millisecond)
	}

	// Consumed attachment must still exist on disk past TTL!
	data, err := os.ReadFile(consumedPath)
	if err != nil || string(data) != "consumed content" {
		t.Fatalf("consumed attachment should survive TTL: err=%v data=%q", err, data)
	}

	// Attempting to submit the expired attachment fails cleanly.
	if _, err := b.StartTurnWithAttachments(context.Background(), "hi", []string{abandoned.ID}); !errors.Is(err, ErrAttachmentNotFound) {
		t.Fatalf("submit expired attachment: got %v, want ErrAttachmentNotFound", err)
	}

	// Shutdown removes the entire directory (including consumed files).
	dir := filepath.Dir(consumedPath)
	b.Shutdown(time.Second, 0)
	if _, err := os.Stat(dir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("dir %s still exists after broker Shutdown: err=%v", dir, err)
	}
}

func TestBrokerStartTurnWithAttachmentsBusyPreservesPending(t *testing.T) {
	started := make(chan struct{})
	release := make(chan struct{})
	var (
		mu      sync.Mutex
		prompts []string
	)
	runner := funcRunner{fn: func(
		ctx context.Context, s *nemo.Session, msg string,
		onR, onC, onS func(string),
		onTS func(string, string, string),
		onTE func(string, string, string, bool, string),
	) error {
		mu.Lock()
		prompts = append(prompts, msg)
		n := len(prompts)
		mu.Unlock()
		if n == 1 {
			close(started)
			<-release
		}
		return nil
	}}

	b, err := NewBroker(runner, BrokerOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defer b.Shutdown(time.Second, 0)

	if _, err := b.StartTurn(context.Background(), "turn 1"); err != nil {
		t.Fatal(err)
	}
	<-started

	// Upload while turn 1 is running.
	att, err := b.CreateAttachment([]byte("hello\nworld"))
	if err != nil {
		t.Fatalf("upload while running: %v", err)
	}

	// Submitting while busy must fail with ErrBusy WITHOUT consuming the attachment.
	if _, err := b.StartTurnWithAttachments(context.Background(), "turn 2", []string{att.ID}); !errors.Is(err, ErrBusy) {
		t.Fatalf("busy submit: got %v, want ErrBusy", err)
	}

	// Finish turn 1.
	close(release)
	deadline := time.Now().Add(2 * time.Second)
	for {
		_, err := b.StartTurnWithAttachments(context.Background(), "turn 2", []string{att.ID})
		if err == nil {
			break
		}
		if !errors.Is(err, ErrBusy) {
			t.Fatalf("retry after busy: unexpected error %v", err)
		}
		if time.Now().After(deadline) {
			t.Fatal("turn 1 did not finish in time")
		}
		time.Sleep(10 * time.Millisecond)
	}

	// Wait for turn 2 to invoke runner.
	deadline = time.Now().Add(2 * time.Second)
	for {
		mu.Lock()
		n := len(prompts)
		mu.Unlock()
		if n >= 2 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("turn 2 did not run")
		}
		time.Sleep(10 * time.Millisecond)
	}

	mu.Lock()
	p2 := prompts[1]
	mu.Unlock()
	if !strings.HasPrefix(p2, "turn 2\n\n[pasted text saved to ") {
		t.Fatalf("unexpected formatted prompt: %q", p2)
	}
	m := pastemarker.Pattern.FindStringSubmatch(p2)
	if len(m) != 4 || m[2] != "2" || m[3] != "11" {
		t.Fatalf("marker mismatch in %q: %v", p2, m)
	}
	got, err := os.ReadFile(m[1])
	if err != nil || string(got) != "hello\nworld" {
		t.Fatalf("materialized file: err=%v got=%q", err, got)
	}
}

func TestServerAttachmentsHTTPFlowAndSecurity(t *testing.T) {
	var (
		mu      sync.Mutex
		prompts []string
		doneCh  = make(chan string, 8)
	)
	runner := funcRunner{fn: func(
		ctx context.Context, s *nemo.Session, msg string,
		onR, onC, onS func(string),
		onTS func(string, string, string),
		onTE func(string, string, string, bool, string),
	) error {
		mu.Lock()
		prompts = append(prompts, msg)
		mu.Unlock()
		doneCh <- msg
		return nil
	}}

	tok := "test-attachment-token"
	srv, err := NewServer(runner, ServerOptions{
		Token: tok,
		Broker: BrokerOptions{
			MaxAttachmentBytes:        2 << 20, // 2 MiB (explicitly > MaxRequestBodyBytes = 1 MiB)
			MaxPendingAttachments:     3,
			MaxPendingAttachmentBytes: 2<<20 + 512,
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Broker().Shutdown(time.Second, 0)

	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	doReq := func(method, path, body, auth, ct string, extra map[string]string) *http.Response {
		req, err := http.NewRequest(method, ts.URL+path, strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		if auth != "" {
			req.Header.Set("Authorization", auth)
		}
		if ct != "" {
			req.Header.Set("Content-Type", ct)
		}
		for k, v := range extra {
			req.Header.Set(k, v)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		return resp
	}

	// Auth & routing checks.
	t.Run("auth, CORS, 404, 405, 415", func(t *testing.T) {
		for _, tc := range []struct {
			name   string
			method string
			path   string
			auth   string
			ct     string
			extra  map[string]string
			status int
			allow  string
		}{
			{"upload no auth", "POST", "/attachments", "", "text/plain", nil, 401, ""},
			{"upload query token", "POST", "/attachments?token=" + tok, "Bearer " + tok, "text/plain", nil, 400, ""},
			{"delete no auth", "DELETE", "/attachments/abc", "", "", nil, 401, ""},
			{"upload cross-origin", "POST", "/attachments", "Bearer " + tok, "text/plain", map[string]string{"Origin": "https://evil.example", "Sec-Fetch-Site": "cross-site"}, 403, ""},
			{"delete cross-origin", "DELETE", "/attachments/abc", "Bearer " + tok, "", map[string]string{"Origin": "https://evil.example", "Sec-Fetch-Site": "cross-site"}, 403, ""},
			{"GET /attachments -> 405", "GET", "/attachments", "Bearer " + tok, "", nil, 405, "POST"},
			{"GET /attachments/abc -> 405", "GET", "/attachments/abc", "Bearer " + tok, "", nil, 405, "DELETE"},
			{"POST /attachments/abc -> 405", "POST", "/attachments/abc", "Bearer " + tok, "", nil, 405, "DELETE"},
			{"DELETE /attachments/ -> 404", "DELETE", "/attachments/", "Bearer " + tok, "", nil, 404, ""},
			{"DELETE /attachments/a/b -> 404", "DELETE", "/attachments/a/b", "Bearer " + tok, "", nil, 404, ""},
			{"upload wrong content-type", "POST", "/attachments", "Bearer " + tok, "application/json", nil, 415, ""},
			{"upload missing content-type", "POST", "/attachments", "Bearer " + tok, "", nil, 415, ""},
			{"upload non-utf8 charset", "POST", "/attachments", "Bearer " + tok, "text/plain; charset=iso-8859-1", nil, 415, ""},
		} {
			t.Run(tc.name, func(t *testing.T) {
				resp := doReq(tc.method, tc.path, "abc", tc.auth, tc.ct, tc.extra)
				defer resp.Body.Close()
				if resp.StatusCode != tc.status {
					b, _ := io.ReadAll(resp.Body)
					t.Fatalf("got %d (%s), want %d", resp.StatusCode, b, tc.status)
				}
				if tc.allow != "" && resp.Header.Get("Allow") != tc.allow {
					t.Fatalf("Allow = %q, want %q", resp.Header.Get("Allow"), tc.allow)
				}
				if !strings.Contains(resp.Header.Get("Content-Type"), "application/json") {
					t.Fatalf("want JSON error response, got %q", resp.Header.Get("Content-Type"))
				}
			})
		}
	})

	// Validation errors: empty, invalid UTF-8, oversized.
	t.Run("validation and limits", func(t *testing.T) {
		rEmpty := doReq("POST", "/attachments", "", "Bearer "+tok, "text/plain; charset=utf-8", nil)
		rEmpty.Body.Close()
		if rEmpty.StatusCode != http.StatusBadRequest {
			t.Fatalf("empty upload: got %d, want 400", rEmpty.StatusCode)
		}

		rBadUTF8 := doReq("POST", "/attachments", "\xff\xfe", "Bearer "+tok, "text/plain", nil)
		rBadUTF8.Body.Close()
		if rBadUTF8.StatusCode != http.StatusBadRequest {
			t.Fatalf("invalid UTF-8 upload: got %d, want 400", rBadUTF8.StatusCode)
		}

		rTooBig := doReq("POST", "/attachments", strings.Repeat("a", (2<<20)+10), "Bearer "+tok, "text/plain", nil)
		rTooBig.Body.Close()
		if rTooBig.StatusCode != http.StatusRequestEntityTooLarge {
			t.Fatalf("oversize upload: got %d, want 413", rTooBig.StatusCode)
		}
	})

	// Upload > 1 MiB (exceeds MaxRequestBodyBytes of /message), delete one, submit another.
	t.Run("large upload, delete, and submit round-trip", func(t *testing.T) {
		bigText := strings.Repeat("line of log data\n", 80000) // ~1.36 MiB (> 1 MiB)
		r1 := doReq("POST", "/attachments", bigText, "Bearer "+tok, "text/plain; charset=utf-8", nil)
		if r1.StatusCode != http.StatusCreated {
			b, _ := io.ReadAll(r1.Body)
			r1.Body.Close()
			t.Fatalf("large upload: got %d %s, want 201", r1.StatusCode, b)
		}
		var m1 AttachmentMeta
		if err := json.NewDecoder(r1.Body).Decode(&m1); err != nil {
			r1.Body.Close()
			t.Fatal(err)
		}
		r1.Body.Close()
		if m1.ID == "" || m1.Bytes != len(bigText) || m1.Lines != 80001 {
			t.Fatalf("unexpected meta1: %+v", m1)
		}

		// Exceeding MaxPendingAttachmentBytes (2 MiB + 512 B) via HTTP returns 429 with Retry-After.
		rByteCap := doReq("POST", "/attachments", strings.Repeat("z", 1<<20), "Bearer "+tok, "text/plain", nil)
		rByteCap.Body.Close()
		if rByteCap.StatusCode != http.StatusTooManyRequests {
			t.Fatalf("pending byte cap (known CL): got %d, want 429", rByteCap.StatusCode)
		}
		if rByteCap.Header.Get("Retry-After") == "" {
			t.Fatal("expected Retry-After header on 429")
		}

		// Same check with chunked transfer encoding (ContentLength == -1).
		chunkedReq, _ := http.NewRequest("POST", ts.URL+"/attachments", io.NopCloser(&chunkReader{
			data:      bytes.Repeat([]byte("z"), 1<<20),
			chunkSize: 16 << 10,
		}))
		chunkedReq.ContentLength = -1
		chunkedReq.Header.Set("Authorization", "Bearer "+tok)
		chunkedReq.Header.Set("Content-Type", "text/plain")
		rChunkCap, err := http.DefaultClient.Do(chunkedReq)
		if err != nil {
			t.Fatal(err)
		}
		rChunkCap.Body.Close()
		if rChunkCap.StatusCode != http.StatusTooManyRequests {
			t.Fatalf("pending byte cap (chunked): got %d, want 429", rChunkCap.StatusCode)
		}

		// Upload a second attachment and delete it.
		r2 := doReq("POST", "/attachments", "to be removed", "Bearer "+tok, "text/plain", nil)
		var m2 AttachmentMeta
		_ = json.NewDecoder(r2.Body).Decode(&m2)
		r2.Body.Close()
		if r2.StatusCode != http.StatusCreated {
			t.Fatalf("upload 2: got %d", r2.StatusCode)
		}

		rDel := doReq("DELETE", "/attachments/"+m2.ID, "", "Bearer "+tok, "", nil)
		rDel.Body.Close()
		if rDel.StatusCode != http.StatusOK {
			t.Fatalf("delete 2: got %d, want 200", rDel.StatusCode)
		}
		rDelAgain := doReq("DELETE", "/attachments/"+m2.ID, "", "Bearer "+tok, "", nil)
		rDelAgain.Body.Close()
		if rDelAgain.StatusCode != http.StatusNotFound {
			t.Fatalf("delete 2 again: got %d, want 404", rDelAgain.StatusCode)
		}

		// Submitting the deleted attachment fails with 400 and does NOT consume m1.
		badBody, _ := json.Marshal(map[string]any{"prompt": "hi", "attachments": []string{m1.ID, m2.ID}})
		rBadMsg := doReq("POST", "/message", string(badBody), "Bearer "+tok, "application/json", nil)
		rBadMsg.Body.Close()
		if rBadMsg.StatusCode != http.StatusBadRequest {
			t.Fatalf("message with deleted attachment: got %d, want 400", rBadMsg.StatusCode)
		}

		// Submitting valid m1 with empty prompt succeeds with 202.
		okBody, _ := json.Marshal(map[string]any{"prompt": "", "attachments": []string{m1.ID}})
		rOK := doReq("POST", "/message", string(okBody), "Bearer "+tok, "application/json", nil)
		rOK.Body.Close()
		if rOK.StatusCode != http.StatusAccepted {
			t.Fatalf("message with attachment only: got %d, want 202", rOK.StatusCode)
		}

		gotPrompt := <-doneCh
		match := pastemarker.Pattern.FindStringSubmatch(gotPrompt)
		if len(match) != 4 {
			t.Fatalf("missing paste marker in %q", gotPrompt)
		}
		content, err := os.ReadFile(match[1])
		if err != nil || string(content) != bigText {
			t.Fatalf("file content mismatch: err=%v len=%d want=%d", err, len(content), len(bigText))
		}
	})

	// Pending count quota -> 429 with Retry-After.
	t.Run("pending quota returns 429", func(t *testing.T) {
		var ids []string
		for i := 0; i < 3; i++ {
			r := doReq("POST", "/attachments", "small", "Bearer "+tok, "text/plain", nil)
			var m AttachmentMeta
			_ = json.NewDecoder(r.Body).Decode(&m)
			r.Body.Close()
			if r.StatusCode != http.StatusCreated {
				t.Fatalf("upload %d: got %d", i, r.StatusCode)
			}
			ids = append(ids, m.ID)
		}
		r429 := doReq("POST", "/attachments", "fourth", "Bearer "+tok, "text/plain", nil)
		r429.Body.Close()
		if r429.StatusCode != http.StatusTooManyRequests || r429.Header.Get("Retry-After") == "" {
			t.Fatalf("4th upload: got %d retry-after=%q, want 429 with Retry-After", r429.StatusCode, r429.Header.Get("Retry-After"))
		}
		for _, id := range ids {
			r := doReq("DELETE", "/attachments/"+id, "", "Bearer "+tok, "", nil)
			r.Body.Close()
		}
	})
}

func TestAttachmentStoreConcurrentRace(t *testing.T) {
	store := newAttachmentStore(1024, 1024, 64, 64<<10, 64<<10, 16, time.Second)
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 20; j++ {
				m, err := store.create([]byte("concurrent payload\nline 2"))
				if err != nil {
					continue
				}
				if j%2 == 0 {
					_ = store.delete(m.ID)
				} else {
					_, _ = store.consume([]string{m.ID})
				}
			}
		}()
	}
	time.Sleep(5 * time.Millisecond)
	store.close()
	wg.Wait()
}

func makeTestPNG(t *testing.T, w, h int) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			img.Set(x, y, color.RGBA{R: 0x33, G: 0x99, B: 0xcc, A: 0xff})
		}
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func TestServerImageAndNamedAttachments(t *testing.T) {
	doneCh := make(chan string, 4)
	runner := funcRunner{fn: func(
		ctx context.Context, s *nemo.Session, msg string,
		onR, onC, onS func(string),
		onTS func(string, string, string),
		onTE func(string, string, string, bool, string),
	) error {
		doneCh <- msg
		return nil
	}}

	tok := "img-tok"
	srv, err := NewServer(runner, ServerOptions{
		Token: tok,
		Broker: BrokerOptions{
			MaxImageAttachmentBytes: 2048,
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Broker().Shutdown(time.Second, 0)

	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	doUpload := func(body []byte, ct, filename string) *http.Response {
		req, err := http.NewRequest("POST", ts.URL+"/attachments", bytes.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer "+tok)
		req.Header.Set("Content-Type", ct)
		if filename != "" {
			req.Header.Set("X-Filename", filename)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		return resp
	}

	// Unsupported SVG image type -> 415.
	rSVG := doUpload([]byte("<svg></svg>"), "image/svg+xml", "icon.svg")
	rSVG.Body.Close()
	if rSVG.StatusCode != http.StatusUnsupportedMediaType {
		t.Fatalf("svg as image: got %d, want 415", rSVG.StatusCode)
	}

	// Spoofed image bytes -> 400.
	rFake := doUpload([]byte("definitely not an image"), "image/png", "fake.png")
	rFake.Body.Close()
	if rFake.StatusCode != http.StatusBadRequest {
		t.Fatalf("spoofed png: got %d, want 400", rFake.StatusCode)
	}

	// Oversized image (> MaxImageAttachmentBytes = 2048) -> 413.
	pngBytes := makeTestPNG(t, 4, 4)
	bigPNG := append(append([]byte(nil), pngBytes...), bytes.Repeat([]byte{0}, 2050)...)
	rBig := doUpload(bigPNG, "image/png", "huge.png")
	rBig.Body.Close()
	if rBig.StatusCode != http.StatusRequestEntityTooLarge {
		t.Fatalf("oversized image: got %d, want 413", rBig.StatusCode)
	}

	// Valid PNG with adversarial X-Filename -> sanitized display name, safe server path.
	rImg := doUpload(pngBytes, "image/png", "../../secret/my%20shot%5B1%5D.png")
	if rImg.StatusCode != http.StatusCreated {
		b, _ := io.ReadAll(rImg.Body)
		rImg.Body.Close()
		t.Fatalf("valid png upload: got %d %s, want 201", rImg.StatusCode, b)
	}
	var imgMeta AttachmentMeta
	if err := json.NewDecoder(rImg.Body).Decode(&imgMeta); err != nil {
		rImg.Body.Close()
		t.Fatal(err)
	}
	rImg.Body.Close()
	if imgMeta.Kind != AttachmentKindImage || imgMeta.MediaType != "image/png" || imgMeta.Bytes != len(pngBytes) {
		t.Fatalf("unexpected imgMeta: %+v", imgMeta)
	}
	if imgMeta.Name != "my shot1.png" {
		t.Fatalf("sanitized name = %q, want %q", imgMeta.Name, "my shot1.png")
	}

	// Named text file upload.
	rTxt := doUpload([]byte("line1\nline2"), "text/plain; charset=utf-8", "logs/app.log")
	if rTxt.StatusCode != http.StatusCreated {
		rTxt.Body.Close()
		t.Fatalf("named text upload: got %d", rTxt.StatusCode)
	}
	var txtMeta AttachmentMeta
	_ = json.NewDecoder(rTxt.Body).Decode(&txtMeta)
	rTxt.Body.Close()
	if txtMeta.Kind != AttachmentKindText || txtMeta.Name != "app.log" || txtMeta.Lines != 2 {
		t.Fatalf("unexpected txtMeta: %+v", txtMeta)
	}

	// Submit both attachments together and verify markers + readability via nemo.NewReadTool!
	msgBody, _ := json.Marshal(map[string]any{
		"prompt":      "inspect these",
		"attachments": []string{imgMeta.ID, txtMeta.ID},
	})
	req, _ := http.NewRequest("POST", ts.URL+"/message", bytes.NewReader(msgBody))
	req.Header.Set("Authorization", "Bearer "+tok)
	req.Header.Set("Content-Type", "application/json")
	rMsg, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	rMsg.Body.Close()
	if rMsg.StatusCode != http.StatusAccepted {
		t.Fatalf("submit message: got %d, want 202", rMsg.StatusCode)
	}

	prompt := <-doneCh
	if !strings.Contains(prompt, `[attached image "my shot1.png" saved to `) || !strings.Contains(prompt, `(image/png,`) {
		t.Fatalf("missing image marker in prompt: %q", prompt)
	}
	if !strings.Contains(prompt, `[attached file "app.log" saved to `) || !strings.Contains(prompt, `(2 lines, 11 bytes)`) {
		t.Fatalf("missing named file marker in prompt: %q", prompt)
	}

	// Verify the saved image path is actually readable by nemo's read tool.
	idx := strings.Index(prompt, "saved to ")
	rest := prompt[idx+len("saved to "):]
	imgPath := rest[:strings.IndexByte(rest, ' ')]
	var attachedURLs []string
	readTool := nemo.NewReadTool(nemo.DefaultImageURL)
	toolCtx := nemo.WithAttachments(context.Background(), func(u string) { attachedURLs = append(attachedURLs, u) })
	out, err := readTool.Handler(toolCtx, map[string]any{"path": imgPath})
	if err != nil {
		t.Fatalf("read tool on uploaded image: %v", err)
	}
	if !strings.Contains(out, "image/png") || len(attachedURLs) != 1 || !strings.HasPrefix(attachedURLs[0], "data:image/png;base64,") {
		t.Fatalf("unexpected read tool result: out=%q urls=%d", out, len(attachedURLs))
	}

	// Binary/document uploads: PDF (with CRLF preserved), XLSX, and direct application/pdf.
	pdfBytes := []byte("%PDF-1.7\r\n1 0 obj\r\n<<>>\r\nendobj\r\n\x00\x01%%EOF\r\n")
	rPDF := doUpload(pdfBytes, "application/octet-stream", "chat-article.pdf")
	if rPDF.StatusCode != http.StatusCreated {
		b, _ := io.ReadAll(rPDF.Body)
		rPDF.Body.Close()
		t.Fatalf("pdf upload: got %d %s, want 201", rPDF.StatusCode, b)
	}
	var pdfMeta AttachmentMeta
	_ = json.NewDecoder(rPDF.Body).Decode(&pdfMeta)
	rPDF.Body.Close()
	if pdfMeta.Kind != AttachmentKindFile || pdfMeta.MediaType != "application/pdf" || pdfMeta.Name != "chat-article.pdf" || pdfMeta.Bytes != len(pdfBytes) {
		t.Fatalf("unexpected pdfMeta: %+v", pdfMeta)
	}

	xlsxBytes := []byte{'P', 'K', 0x03, 0x04, 0x00, 0x01, 0x02}
	rXLSX := doUpload(xlsxBytes, "application/octet-stream", "budget.xlsx")
	if rXLSX.StatusCode != http.StatusCreated {
		rXLSX.Body.Close()
		t.Fatalf("xlsx upload: got %d", rXLSX.StatusCode)
	}
	var xlsxMeta AttachmentMeta
	_ = json.NewDecoder(rXLSX.Body).Decode(&xlsxMeta)
	rXLSX.Body.Close()
	wantXLSXType := "application/vnd.openxmlformats-officedocument.spreadsheetml.sheet"
	if xlsxMeta.Kind != AttachmentKindFile || xlsxMeta.MediaType != wantXLSXType || xlsxMeta.Name != "budget.xlsx" {
		t.Fatalf("unexpected xlsxMeta: %+v", xlsxMeta)
	}

	rDirectPDF := doUpload(pdfBytes, "application/pdf", "paper.pdf")
	rDirectPDF.Body.Close()
	if rDirectPDF.StatusCode != http.StatusCreated {
		t.Fatalf("direct application/pdf upload: got %d, want 201", rDirectPDF.StatusCode)
	}

	// Submit PDF + XLSX and verify extensions, prompt markers, and verbatim bytes on disk.
	docMsg, _ := json.Marshal(map[string]any{
		"prompt":      "summarize",
		"attachments": []string{pdfMeta.ID, xlsxMeta.ID},
	})
	docReq, _ := http.NewRequest("POST", ts.URL+"/message", bytes.NewReader(docMsg))
	docReq.Header.Set("Authorization", "Bearer "+tok)
	docReq.Header.Set("Content-Type", "application/json")
	rDocMsg, err := http.DefaultClient.Do(docReq)
	if err != nil {
		t.Fatal(err)
	}
	rDocMsg.Body.Close()
	if rDocMsg.StatusCode != http.StatusAccepted {
		t.Fatalf("submit docs: got %d, want 202", rDocMsg.StatusCode)
	}

	docPrompt := <-doneCh
	if !strings.Contains(docPrompt, `[attached file "chat-article.pdf" saved to `) ||
		!strings.Contains(docPrompt, `.pdf (application/pdf,`) ||
		!strings.Contains(docPrompt, `inspect it with your tools]`) {
		t.Fatalf("unexpected pdf marker in %q", docPrompt)
	}
	if !strings.Contains(docPrompt, `[attached file "budget.xlsx" saved to `) ||
		!strings.Contains(docPrompt, `.xlsx (`+wantXLSXType) {
		t.Fatalf("unexpected xlsx marker in %q", docPrompt)
	}
	pdfIdx := strings.Index(docPrompt, "saved to ")
	pdfRest := docPrompt[pdfIdx+len("saved to "):]
	pdfPath := pdfRest[:strings.IndexByte(pdfRest, ' ')]
	gotPDF, err := os.ReadFile(pdfPath)
	if err != nil || !bytes.Equal(gotPDF, pdfBytes) {
		t.Fatalf("saved pdf bytes mismatch: err=%v len=%d", err, len(gotPDF))
	}
}
