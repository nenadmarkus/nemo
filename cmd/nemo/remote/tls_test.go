package remote

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"net"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"

	"nemo"
)

func newTLSStubServer(t *testing.T) *Server {
	t.Helper()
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
	return srv
}

func TestSelfSignedCertificate(t *testing.T) {
	for _, tc := range []struct {
		addr    string
		hosts   []string
		notHost string
	}{
		{"192.0.2.10:8787", []string{"192.0.2.10", "127.0.0.1", "::1", "localhost"}, "example.invalid"},
		{"example.test:8787", []string{"example.test", "localhost", "127.0.0.1"}, "192.0.2.10"},
		{"0.0.0.0:8787", []string{"localhost", "127.0.0.1", "::1"}, "0.0.0.0"},
		{"[::]:8787", []string{"localhost", "127.0.0.1", "::1"}, "::"},
		{"[fe80::1%eth0]:8787", []string{"fe80::1", "localhost", "127.0.0.1"}, "fe80::2"},
	} {
		cert, err := selfSignedCertificate(tc.addr)
		if err != nil {
			t.Fatalf("%s: selfSignedCertificate failed: %v", tc.addr, err)
		}
		leaf := cert.Leaf
		if leaf == nil {
			t.Fatalf("%s: certificate has no parsed Leaf", tc.addr)
		}
		if !leaf.IsCA || !leaf.BasicConstraintsValid {
			t.Errorf("%s: certificate is not a valid CA/trust anchor", tc.addr)
		}
		if !leaf.MaxPathLenZero || leaf.MaxPathLen != 0 {
			t.Errorf("%s: MaxPathLen=%d MaxPathLenZero=%v, want path length zero", tc.addr, leaf.MaxPathLen, leaf.MaxPathLenZero)
		}
		for _, name := range leaf.DNSNames {
			if strings.Contains(name, "%") || net.ParseIP(name) != nil {
				t.Errorf("%s: DNS SAN %q looks like an IP or contains a zone", tc.addr, name)
			}
		}
		if leaf.KeyUsage&x509.KeyUsageDigitalSignature == 0 || leaf.KeyUsage&x509.KeyUsageCertSign == 0 {
			t.Errorf("%s: KeyUsage = %v, want digital signature and cert sign", tc.addr, leaf.KeyUsage)
		}
		now := time.Now()
		if now.Before(leaf.NotBefore) || now.After(leaf.NotAfter) {
			t.Errorf("%s: certificate validity [%s, %s] does not cover now", tc.addr, leaf.NotBefore, leaf.NotAfter)
		}
		for _, host := range tc.hosts {
			if err := leaf.VerifyHostname(host); err != nil {
				t.Errorf("%s: VerifyHostname(%q) failed: %v", tc.addr, host, err)
			}
		}
		if err := leaf.VerifyHostname(tc.notHost); err == nil {
			t.Errorf("%s: VerifyHostname(%q) succeeded, want error", tc.addr, tc.notHost)
		}
		if hostname, err := os.Hostname(); err == nil && hostname != "" {
			if err := leaf.VerifyHostname(hostname); err != nil {
				t.Errorf("%s: VerifyHostname(os.Hostname=%q) failed: %v", tc.addr, hostname, err)
			}
		}
		if err := leaf.CheckSignature(leaf.SignatureAlgorithm, leaf.RawTBSCertificate, leaf.Signature); err != nil {
			t.Errorf("%s: self-signature does not verify: %v", tc.addr, err)
		}
		roots := x509.NewCertPool()
		roots.AddCert(leaf)
		if _, err := leaf.Verify(x509.VerifyOptions{Roots: roots, DNSName: tc.hosts[0]}); err != nil {
			t.Errorf("%s: certificate does not verify as its own trust anchor: %v", tc.addr, err)
		}
	}
}

func TestSelfSignedWarningOnlyAfterBind(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()

	var out, errOut lockedBuffer
	err = newTLSStubServer(t).ListenAndServeSelfSignedTLS(context.Background(), ln.Addr().String(), &out, &errOut)
	if err == nil {
		t.Fatal("ListenAndServeSelfSignedTLS succeeded on an already-bound address, want error")
	}
	if out.String() != "" {
		t.Errorf("startup output written despite bind failure: %q", out.String())
	}
	if errOut.String() != "" {
		t.Errorf("startup warnings written despite bind failure: %q", errOut.String())
	}
}

func TestListenAndServeSelfSignedTLS(t *testing.T) {
	srv := newTLSStubServer(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var out, errOut lockedBuffer
	done := make(chan error, 1)
	go func() {
		// Bind the wildcard address so the absence of the plain-HTTP warning
		// is meaningful, then connect over loopback.
		done <- srv.ListenAndServeSelfSignedTLS(ctx, "0.0.0.0:0", &out, &errOut)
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
	baseURL = "https://" + net.JoinHostPort("127.0.0.1", port)

	tr := &http.Transport{
		// Test only: the served certificate is inspected and verified below.
		TLSClientConfig:   &tls.Config{InsecureSkipVerify: true},
		ForceAttemptHTTP2: true,
	}
	defer tr.CloseIdleConnections()
	resp, err := (&http.Client{Transport: tr}).Get(baseURL + "/")
	if err != nil {
		t.Fatalf("HTTPS GET / with self-signed certificate failed: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("HTTPS GET / = %d, want 200", resp.StatusCode)
	}
	if resp.ProtoMajor != 2 {
		t.Fatalf("HTTPS GET / used %s, want HTTP/2", resp.Proto)
	}
	if resp.TLS == nil || len(resp.TLS.PeerCertificates) == 0 {
		t.Fatal("HTTPS response did not include the server certificate")
	}
	leaf := resp.TLS.PeerCertificates[0]
	if err := leaf.VerifyHostname("127.0.0.1"); err != nil {
		t.Errorf("served certificate does not cover 127.0.0.1: %v", err)
	}
	if err := leaf.VerifyHostname("localhost"); err != nil {
		t.Errorf("served certificate does not cover localhost: %v", err)
	}
	if err := leaf.CheckSignature(leaf.SignatureAlgorithm, leaf.RawTBSCertificate, leaf.Signature); err != nil {
		t.Errorf("served certificate is not self-signed: %v", err)
	}
	resp.Body.Close()

	if !strings.Contains(errOut.String(), "self-signed") {
		t.Errorf("startup warnings did not mention self-signed TLS: %q", errOut.String())
	}
	if strings.Contains(errOut.String(), "plain HTTP") {
		t.Errorf("HTTPS startup emitted plain HTTP warning: %q", errOut.String())
	}

	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("ListenAndServeSelfSignedTLS returned error: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("ListenAndServeSelfSignedTLS did not shut down")
	}
}

func TestListenAndServeSelfSignedTLSAuthHTTP2SSEAndErrors(t *testing.T) {
	// Invalid address rejected before generating cert or listening.
	srvErr := newTLSStubServer(t)
	defer srvErr.Broker().Shutdown(time.Second, 0)
	if err := srvErr.ListenAndServeSelfSignedTLS(context.Background(), ":8787", nil, nil); err == nil {
		t.Fatal("expected invalid addr error for ListenAndServeSelfSignedTLS")
	}

	// Authenticated HTTP/2 SSE + TLS 1.1 rejection.
	tok, err := GenerateToken()
	if err != nil {
		t.Fatal(err)
	}
	srv, err := NewServer(funcRunner{fn: func(
		context.Context, *nemo.Session, string,
		func(string), func(string), func(string),
		func(string, string, string),
		func(string, string, string, bool, string),
	) error {
		return nil
	}}, ServerOptions{Token: tok})
	if err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var out, errOut lockedBuffer
	done := make(chan error, 1)
	go func() {
		done <- srv.ListenAndServeSelfSignedTLS(ctx, "127.0.0.1:0", &out, &errOut)
	}()

	baseURL := ""
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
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
		t.Fatalf("did not log https URL: out=%q err=%q", out.String(), errOut.String())
	}
	boundAddr := strings.TrimPrefix(baseURL, "https://")

	tr := &http.Transport{
		TLSClientConfig:   &tls.Config{InsecureSkipVerify: true},
		ForceAttemptHTTP2: true,
	}
	defer tr.CloseIdleConnections()
	client := &http.Client{Transport: tr}

	// Unauthenticated /events -> 401.
	r401, err := client.Get(baseURL + "/events")
	if err != nil {
		t.Fatal(err)
	}
	r401.Body.Close()
	if r401.StatusCode != http.StatusUnauthorized {
		t.Fatalf("unauthenticated HTTPS /events = %d, want 401", r401.StatusCode)
	}

	// Authenticated HTTP/2 SSE delivers snapshot.
	sseCtx, sseCancel := context.WithTimeout(ctx, 3*time.Second)
	defer sseCancel()
	sseReq, _ := http.NewRequestWithContext(sseCtx, http.MethodGet, baseURL+"/events", nil)
	sseReq.Header.Set("Authorization", "Bearer "+tok)
	sseResp, err := client.Do(sseReq)
	if err != nil {
		t.Fatalf("authenticated HTTPS /events failed: %v", err)
	}
	if sseResp.StatusCode != http.StatusOK || sseResp.ProtoMajor != 2 {
		sseResp.Body.Close()
		t.Fatalf("authenticated HTTPS /events = %d over %s, want 200 HTTP/2", sseResp.StatusCode, sseResp.Proto)
	}
	frames := readSSEFrames(t, sseResp.Body, func(f sseFrame) bool { return f.Event == "snapshot" })
	sseResp.Body.Close()
	if len(frames) == 0 || frames[0].Event != "snapshot" {
		t.Fatalf("expected snapshot frame over HTTP/2 SSE, got %+v", frames)
	}

	// TLS 1.1 client must be rejected.
	conn, err := tls.DialWithDialer(&net.Dialer{Timeout: 2 * time.Second}, "tcp", boundAddr, &tls.Config{
		InsecureSkipVerify: true,
		MaxVersion:         tls.VersionTLS11,
	})
	if err == nil {
		conn.Close()
		t.Fatal("TLS 1.1 handshake succeeded on self-signed server, want rejection")
	}

	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("ListenAndServeSelfSignedTLS returned error: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("ListenAndServeSelfSignedTLS did not shut down")
	}
}

func TestListenAndServeTLSInvalidAddrAndPortInUse(t *testing.T) {
	certFile, keyFile, _ := writeSelfSignedCert(t)
	srv := newTLSStubServer(t)
	defer srv.Broker().Shutdown(time.Second, 0)

	if err := srv.ListenAndServeTLS(context.Background(), ":8787", certFile, keyFile, nil, nil); err == nil {
		t.Fatal("expected invalid addr error from ListenAndServeTLS")
	}

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()

	if err := srv.ListenAndServeTLS(context.Background(), ln.Addr().String(), certFile, keyFile, nil, nil); err == nil {
		t.Fatal("expected port-in-use error from ListenAndServeTLS")
	}
}
