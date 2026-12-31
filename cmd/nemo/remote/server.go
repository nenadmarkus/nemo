package remote

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"crypto/tls"
	"embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net"
	"net/http"
	"strconv"
	"strings"
	"time"
)

//go:embed web/index.html web/app.css web/app.js
var webFS embed.FS

const cspHeader = "default-src 'none'; script-src 'self'; style-src 'self'; connect-src 'self'; base-uri 'none'; form-action 'none'; frame-ancestors 'none'"

// GenerateToken returns 32 random bytes encoded as 64 lowercase hex characters.
func GenerateToken() (string, error) {
	var buf [32]byte
	if _, err := rand.Read(buf[:]); err != nil {
		return "", fmt.Errorf("generate token: %w", err)
	}
	return hex.EncodeToString(buf[:]), nil
}

// ValidateListenAddr verifies that addr is an explicit host:port listen
// address (IPv4, bracketed IPv6, or hostname plus numeric port 0..65535),
// rejecting URLs, missing/empty/invalid ports, and the bare ":port" shorthand.
func ValidateListenAddr(addr string) error {
	if addr == "" {
		return errors.New("listen address is empty")
	}
	if strings.Contains(addr, "://") {
		return fmt.Errorf("listen address %q must be host:port, not a URL", addr)
	}
	host, portStr, err := net.SplitHostPort(addr)
	if err != nil {
		return fmt.Errorf("invalid listen address %q: %w", addr, err)
	}
	if host == "" {
		return fmt.Errorf("listen address %q must specify an explicit host (e.g. 127.0.0.1:%s or 0.0.0.0:%s)", addr, portStr, portStr)
	}
	if portStr == "" {
		return fmt.Errorf("listen address %q is missing a port", addr)
	}
	for i := 0; i < len(portStr); i++ {
		if portStr[i] < '0' || portStr[i] > '9' {
			return fmt.Errorf("listen address %q has invalid port %q", addr, portStr)
		}
	}
	port, err := strconv.Atoi(portStr)
	if err != nil || port < 0 || port > 65535 {
		return fmt.Errorf("listen address %q has out-of-range port %q", addr, portStr)
	}
	return nil
}

// ServerOptions configures a remote HTTP Server.
type ServerOptions struct {
	Token             string // empty disables built-in auth (-no-auth)
	Broker            BrokerOptions
	HeartbeatInterval time.Duration
	WriteTimeout      time.Duration
	ShutdownGrace     time.Duration
	FlushWindow       time.Duration
}

// Server serves the embedded status page, SSE event stream, and command API.
type Server struct {
	broker            *Broker
	token             string
	heartbeatInterval time.Duration
	writeTimeout      time.Duration
	shutdownGrace     time.Duration
	flushWindow       time.Duration
	handler           http.Handler
}

// NewServer constructs a Server backed by a fresh Broker and nemo.Session.
func NewServer(runner Runner, opts ServerOptions) (*Server, error) {
	b, err := NewBroker(runner, opts.Broker)
	if err != nil {
		return nil, err
	}
	s := &Server{
		broker:            b,
		token:             opts.Token,
		heartbeatInterval: orDefaultDuration(opts.HeartbeatInterval, DefaultHeartbeatInterval),
		writeTimeout:      orDefaultDuration(opts.WriteTimeout, DefaultWriteTimeout),
		shutdownGrace:     orDefaultDuration(opts.ShutdownGrace, DefaultShutdownGrace),
		flushWindow:       orDefaultDuration(opts.FlushWindow, DefaultFlushWindow),
	}
	s.handler = s.buildHandler()
	return s, nil
}

// Broker returns the server's underlying broker.
func (s *Server) Broker() *Broker { return s.broker }

// Handler returns the root http.Handler (useful for httptest).
func (s *Server) Handler() http.Handler { return s.handler }

func (s *Server) buildHandler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /{$}", s.handleAsset("web/index.html", "text/html; charset=utf-8"))
	mux.HandleFunc("GET /app.css", s.handleAsset("web/app.css", "text/css; charset=utf-8"))
	mux.HandleFunc("GET /app.js", s.handleAsset("web/app.js", "text/javascript; charset=utf-8"))

	apiMux := http.NewServeMux()
	apiMux.HandleFunc("GET /events", s.handleEvents)
	apiMux.HandleFunc("POST /message", s.handleMessage)
	apiMux.HandleFunc("POST /cancel", s.handleCancel)
	apiMux.HandleFunc("POST /attachments", s.handleUploadAttachment)
	apiMux.HandleFunc("DELETE /attachments/{id}", s.handleDeleteAttachment)

	cop := http.NewCrossOriginProtection()
	cop.SetDenyHandler(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		writeJSONError(w, http.StatusForbidden, "cross-origin request blocked")
	}))
	apiHandler := cop.Handler(s.requireAuth(apiMux))

	mux.Handle("GET /events", apiHandler)
	mux.Handle("POST /message", apiHandler)
	mux.Handle("POST /cancel", apiHandler)
	mux.Handle("POST /attachments", apiHandler)
	mux.Handle("DELETE /attachments/{id}", apiHandler)

	// Exact route table wrapper ensures unknown paths return JSON 404 and wrong
	// methods return JSON 405 with Allow, never ServeMux's default text/plain.
	allowedMethods := map[string]string{
		"/":            http.MethodGet,
		"/app.css":     http.MethodGet,
		"/app.js":      http.MethodGet,
		"/events":      http.MethodGet,
		"/message":     http.MethodPost,
		"/cancel":      http.MethodPost,
		"/attachments": http.MethodPost,
	}

	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		want, ok := allowedMethods[r.URL.Path]
		if !ok && isAttachmentItemPath(r.URL.Path) {
			want, ok = http.MethodDelete, true
		}
		if !ok {
			writeJSONError(w, http.StatusNotFound, "not found")
			return
		}
		if r.Method != want {
			w.Header().Set("Allow", want)
			writeJSONError(w, http.StatusMethodNotAllowed, "method not allowed")
			return
		}
		mux.ServeHTTP(w, r)
	})
}

func isAttachmentItemPath(p string) bool {
	rest, ok := strings.CutPrefix(p, "/attachments/")
	return ok && rest != "" && !strings.Contains(rest, "/")
}

func setAPISecurityHeaders(w http.ResponseWriter) {
	h := w.Header()
	h.Set("Cache-Control", "no-store")
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Referrer-Policy", "no-referrer")
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	setAPISecurityHeaders(w)
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeJSONError(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, map[string]string{"error": msg})
}

func (s *Server) handleAsset(path, contentType string) http.HandlerFunc {
	data, err := webFS.ReadFile(path)
	if err != nil {
		panic("embedded asset missing: " + path + ": " + err.Error())
	}
	return func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("Content-Type", contentType)
		h.Set("Content-Security-Policy", cspHeader)
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("X-Frame-Options", "DENY")
		h.Set("Referrer-Policy", "no-referrer")
		h.Set("Cache-Control", "no-cache")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(data)
	}
}

func (s *Server) requireAuth(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if s.token == "" {
			next.ServeHTTP(w, r)
			return
		}
		if r.URL.Query().Get("token") != "" {
			writeJSONError(w, http.StatusBadRequest, "token query parameter is not allowed")
			return
		}
		scheme, cred, ok := strings.Cut(r.Header.Get("Authorization"), " ")
		if !ok || !strings.EqualFold(scheme, "Bearer") || cred == "" ||
			subtle.ConstantTimeCompare([]byte(cred), []byte(s.token)) != 1 {
			w.Header().Set("WWW-Authenticate", "Bearer")
			writeJSONError(w, http.StatusUnauthorized, "unauthorized")
			return
		}
		next.ServeHTTP(w, r)
	})
}

func decodeJSONBody(w http.ResponseWriter, r *http.Request, dst any) (int, string) {
	ct := r.Header.Get("Content-Type")
	mediaType, _, err := mime.ParseMediaType(ct)
	if err != nil || mediaType != "application/json" {
		return http.StatusUnsupportedMediaType, "content-type must be application/json"
	}
	r.Body = http.MaxBytesReader(w, r.Body, MaxRequestBodyBytes)
	dec := json.NewDecoder(r.Body)
	if err := dec.Decode(dst); err != nil {
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) {
			return http.StatusRequestEntityTooLarge, "request body too large"
		}
		return http.StatusBadRequest, "malformed JSON body"
	}
	if err := dec.Decode(&struct{}{}); err != io.EOF {
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) {
			return http.StatusRequestEntityTooLarge, "request body too large"
		}
		return http.StatusBadRequest, "malformed JSON body"
	}
	return 0, ""
}

func (s *Server) handleUploadAttachment(w http.ResponseWriter, r *http.Request) {
	ct := r.Header.Get("Content-Type")
	mediaType, params, err := mime.ParseMediaType(ct)
	if err != nil {
		writeJSONError(w, http.StatusUnsupportedMediaType, "content-type must be text/plain, application/octet-stream, or a supported document/image type")
		return
	}
	var maxBody int
	switch {
	case mediaType == "text/plain":
		if cs := strings.TrimSpace(params["charset"]); cs != "" && !strings.EqualFold(cs, "utf-8") && !strings.EqualFold(cs, "utf8") {
			writeJSONError(w, http.StatusUnsupportedMediaType, "charset must be utf-8")
			return
		}
		maxBody = s.broker.MaxAttachmentBytes()
	case isSupportedImageMediaType(mediaType):
		maxBody = s.broker.MaxImageAttachmentBytes()
	case isSupportedFileMediaType(mediaType):
		maxBody = s.broker.MaxAttachmentBytes()
	default:
		writeJSONError(w, http.StatusUnsupportedMediaType, "content-type must be text/plain, application/octet-stream, or a supported document/image type")
		return
	}

	r.Body = http.MaxBytesReader(w, r.Body, int64(maxBody))
	meta, err := s.broker.CreateAttachmentFromReader(r.Context(), r.Body, r.ContentLength, mediaType, r.Header.Get("X-Filename"))
	if err != nil {
		switch {
		case errors.Is(err, ErrEmptyAttachment), errors.Is(err, ErrInvalidAttachment), errors.Is(err, ErrInvalidImage):
			writeJSONError(w, http.StatusBadRequest, err.Error())
		case errors.Is(err, ErrUnsupportedMedia):
			writeJSONError(w, http.StatusUnsupportedMediaType, err.Error())
		case errors.Is(err, ErrAttachmentTooLarge):
			writeJSONError(w, http.StatusRequestEntityTooLarge, err.Error())
		case errors.Is(err, ErrAttachmentLimit):
			w.Header().Set("Retry-After", "60")
			writeJSONError(w, http.StatusTooManyRequests, err.Error())
		case errors.Is(err, ErrShuttingDown):
			writeJSONError(w, http.StatusServiceUnavailable, err.Error())
		case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
			writeJSONError(w, http.StatusRequestTimeout, "attachment upload aborted")
		default:
			writeJSONError(w, http.StatusInternalServerError, "failed to store attachment")
		}
		return
	}
	writeJSON(w, http.StatusCreated, meta)
}

func (s *Server) handleDeleteAttachment(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if err := s.broker.DeleteAttachment(id); err != nil {
		switch {
		case errors.Is(err, ErrAttachmentNotFound):
			writeJSONError(w, http.StatusNotFound, err.Error())
		case errors.Is(err, ErrShuttingDown):
			writeJSONError(w, http.StatusServiceUnavailable, err.Error())
		default:
			writeJSONError(w, http.StatusInternalServerError, "failed to delete attachment")
		}
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"id": id})
}

func (s *Server) handleMessage(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Prompt      string   `json:"prompt"`
		Attachments []string `json:"attachments,omitempty"`
	}
	if status, msg := decodeJSONBody(w, r, &req); status != 0 {
		writeJSONError(w, status, msg)
		return
	}
	turnID, err := s.broker.StartTurnWithAttachments(r.Context(), req.Prompt, req.Attachments)
	if err != nil {
		switch {
		case errors.Is(err, ErrEmptyPrompt),
			errors.Is(err, ErrAttachmentNotFound),
			errors.Is(err, ErrTooManyAttachments),
			errors.Is(err, ErrDuplicateAttachment):
			writeJSONError(w, http.StatusBadRequest, err.Error())
		case errors.Is(err, ErrBusy):
			writeJSONError(w, http.StatusConflict, err.Error())
		case errors.Is(err, ErrShuttingDown):
			writeJSONError(w, http.StatusServiceUnavailable, err.Error())
		default:
			writeJSONError(w, http.StatusBadRequest, err.Error())
		}
		return
	}
	writeJSON(w, http.StatusAccepted, map[string]string{"turn": turnID})
}

func (s *Server) handleCancel(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Turn string `json:"turn"`
	}
	if status, msg := decodeJSONBody(w, r, &req); status != 0 {
		writeJSONError(w, status, msg)
		return
	}
	if strings.TrimSpace(req.Turn) == "" {
		writeJSONError(w, http.StatusBadRequest, "turn is required")
		return
	}
	if err := s.broker.CancelTurn(r.Context(), req.Turn); err != nil {
		switch {
		case errors.Is(err, ErrConflict):
			writeJSONError(w, http.StatusConflict, err.Error())
		case errors.Is(err, ErrShuttingDown):
			writeJSONError(w, http.StatusServiceUnavailable, err.Error())
		default:
			writeJSONError(w, http.StatusConflict, err.Error())
		}
		return
	}
	writeJSON(w, http.StatusAccepted, map[string]string{"turn": req.Turn})
}

func (s *Server) handleEvents(w http.ResponseWriter, r *http.Request) {
	cursor := ""
	if r.URL.Query().Has("since") {
		cursor = r.URL.Query().Get("since")
	} else {
		cursor = r.Header.Get("Last-Event-ID")
	}

	client, snap, backlog, err := s.broker.Subscribe(r.Context(), cursor)
	if err != nil {
		writeJSONError(w, http.StatusServiceUnavailable, err.Error())
		return
	}
	defer s.broker.Unsubscribe(client)

	h := w.Header()
	h.Set("Content-Type", "text/event-stream; charset=utf-8")
	h.Set("Cache-Control", "no-store, no-transform")
	h.Set("X-Accel-Buffering", "no")
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Referrer-Policy", "no-referrer")
	w.WriteHeader(http.StatusOK)

	rc := http.NewResponseController(w)
	writeFrame := func(frame []byte) error {
		if err := rc.SetWriteDeadline(time.Now().Add(s.writeTimeout)); err != nil && !errors.Is(err, errors.ErrUnsupported) {
			return err
		}
		if _, err := w.Write(frame); err != nil {
			return err
		}
		if err := rc.Flush(); err != nil && !errors.Is(err, errors.ErrUnsupported) {
			return err
		}
		if err := rc.SetWriteDeadline(time.Time{}); err != nil && !errors.Is(err, errors.ErrUnsupported) {
			return err
		}
		return nil
	}

	if snap != nil {
		frame, err := marshalSSEFrame(snap.Cursor, "snapshot", snap)
		if err != nil || writeFrame(frame) != nil {
			return
		}
	} else {
		for _, ev := range backlog {
			frame, err := marshalSSEFrame(ev.ID, ev.Type, ev.Payload)
			if err != nil || writeFrame(frame) != nil {
				return
			}
		}
		// Flush headers immediately even when replay backlog is empty.
		if err := writeFrame([]byte(": connected\n\n")); err != nil {
			return
		}
	}

	hb := time.NewTicker(s.heartbeatInterval)
	defer hb.Stop()

	for {
		for {
			ev, ok := client.pop()
			if !ok {
				break
			}
			frame, err := marshalSSEFrame(ev.ID, ev.Type, ev.Payload)
			if err != nil || writeFrame(frame) != nil {
				return
			}
		}
		select {
		case <-r.Context().Done():
			return
		case <-client.closeCh:
			return
		case <-client.notify:
		case <-hb.C:
			if writeFrame([]byte(": keepalive\n\n")) != nil {
				return
			}
		}
	}
}

// ListenAndServe binds addr, prints startup information to out/errOut, serves
// plain HTTP until ctx is cancelled, and performs a bounded graceful shutdown.
func (s *Server) ListenAndServe(ctx context.Context, addr string, out, errOut io.Writer) error {
	return s.listenAndServe(ctx, addr, nil, false, out, errOut)
}

// ListenAndServeTLS binds addr, loads the PEM certificate and private key, and
// serves HTTPS until ctx is cancelled. TLS 1.2 is the minimum accepted version;
// HTTP/2 is enabled automatically by net/http.
func (s *Server) ListenAndServeTLS(ctx context.Context, addr, certFile, keyFile string, out, errOut io.Writer) error {
	if certFile == "" || keyFile == "" {
		return errors.New("TLS certificate and key files are required")
	}
	cert, err := tls.LoadX509KeyPair(certFile, keyFile)
	if err != nil {
		return fmt.Errorf("load TLS certificate: %w", err)
	}
	return s.listenAndServe(ctx, addr, tlsConfigForCertificate(cert), false, out, errOut)
}

func (s *Server) listenAndServe(ctx context.Context, addr string, tlsConfig *tls.Config, selfSignedTLS bool, out, errOut io.Writer) error {
	if err := ValidateListenAddr(addr); err != nil {
		return err
	}
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return err
	}
	return s.serve(ctx, ln, tlsConfig, selfSignedTLS, out, errOut)
}

// Serve serves on an already-bound listener until ctx is cancelled.
func (s *Server) Serve(ctx context.Context, ln net.Listener, out, errOut io.Writer) error {
	return s.serve(ctx, ln, nil, false, out, errOut)
}

func (s *Server) serve(ctx context.Context, ln net.Listener, tlsConfig *tls.Config, selfSignedTLS bool, out, errOut io.Writer) error {
	bound := ln.Addr().String()
	isTLS := tlsConfig != nil
	protocol := "http"
	if isTLS {
		protocol = "https"
	}
	isLoopback := false
	if tcp, ok := ln.Addr().(*net.TCPAddr); ok && tcp.IP != nil {
		isLoopback = tcp.IP.IsLoopback()
	}

	if out != nil {
		fmt.Fprintf(out, "nemo: listening on %s://%s\n", protocol, bound)
		if s.token != "" {
			fmt.Fprintln(out, "nemo: authentication enabled (bearer token)")
			fmt.Fprintf(out, "nemo: token=%s\n", s.token)
		} else {
			fmt.Fprintln(out, "nemo: authentication disabled (-no-auth)")
		}
	}
	if errOut != nil {
		if s.token == "" {
			fmt.Fprintln(errOut, "warning: authentication is disabled (-no-auth); anyone able to reach this listener — including local users and browser pages via DNS rebinding even on loopback — can run commands via the agent")
		}
		if selfSignedTLS {
			fmt.Fprintln(errOut, "warning: using an ephemeral self-signed TLS certificate; clients must trust it or skip certificate verification")
		}
		if !isLoopback && !isTLS {
			fmt.Fprintf(errOut, "warning: listening on non-loopback address %s over plain HTTP; put behind TLS, Tailscale or a trusted tunnel\n", bound)
		}
	}

	httpSrv := &http.Server{
		Handler:           s.handler,
		TLSConfig:         tlsConfig,
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       30 * time.Second,
		IdleTimeout:       2 * time.Minute,
	}

	serveErr := make(chan error, 1)
	go func() {
		var err error
		if isTLS {
			err = httpSrv.ServeTLS(ln, "", "")
		} else {
			err = httpSrv.Serve(ln)
		}
		if errors.Is(err, http.ErrServerClosed) {
			err = nil
		}
		serveErr <- err
	}()

	select {
	case err := <-serveErr:
		s.broker.Shutdown(s.shutdownGrace, s.flushWindow)
		return err
	case <-ctx.Done():
	}

	// Start http.Server.Shutdown concurrently so the listener closes
	// immediately, while the broker cancels any active turn, drains callbacks
	// and completion during the grace period, flushes turnEnd, and then closes
	// SSE streams so Shutdown can complete without deadlocking.
	shutdownCtx, shutdownCancel := context.WithTimeout(context.Background(), s.shutdownGrace+s.flushWindow+2*time.Second)
	defer shutdownCancel()

	shutdownDone := make(chan error, 1)
	go func() {
		shutdownDone <- httpSrv.Shutdown(shutdownCtx)
	}()

	s.broker.Shutdown(s.shutdownGrace, s.flushWindow)

	select {
	case <-shutdownDone:
	case <-shutdownCtx.Done():
		_ = httpSrv.Close()
	}
	<-serveErr
	return nil
}
