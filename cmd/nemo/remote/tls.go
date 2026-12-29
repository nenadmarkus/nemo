package remote

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"fmt"
	"io"
	"math/big"
	"net"
	"os"
	"sort"
	"strings"
	"time"
)

const selfSignedCertLifetime = 365 * 24 * time.Hour

func tlsConfigForCertificate(cert tls.Certificate) *tls.Config {
	return &tls.Config{
		Certificates: []tls.Certificate{cert},
		MinVersion:   tls.VersionTLS12,
	}
}

// ListenAndServeSelfSignedTLS binds addr and serves HTTPS using an ephemeral,
// newly generated self-signed certificate. The certificate covers loopback,
// the local hostname, and the host named in addr when it is not a wildcard.
func (s *Server) ListenAndServeSelfSignedTLS(ctx context.Context, addr string, out, errOut io.Writer) error {
	if err := ValidateListenAddr(addr); err != nil {
		return err
	}
	cert, err := selfSignedCertificate(addr)
	if err != nil {
		return err
	}
	return s.listenAndServe(ctx, addr, tlsConfigForCertificate(cert), true, out, errOut)
}

func selfSignedCertificate(listenAddr string) (tls.Certificate, error) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return tls.Certificate{}, fmt.Errorf("generate self-signed TLS key: %w", err)
	}
	serial, err := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 128))
	if err != nil {
		return tls.Certificate{}, fmt.Errorf("generate self-signed TLS serial: %w", err)
	}
	if serial.Sign() == 0 {
		serial = big.NewInt(1)
	}

	now := time.Now()
	dnsNames, ipAddrs := selfSignedSANs(listenAddr)
	template := &x509.Certificate{
		SerialNumber:          serial,
		Subject:               pkix.Name{CommonName: "nemo self-signed"},
		NotBefore:             now.Add(-time.Hour),
		NotAfter:              now.Add(selfSignedCertLifetime),
		KeyUsage:              x509.KeyUsageDigitalSignature | x509.KeyUsageCertSign,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		BasicConstraintsValid: true,
		IsCA:                  true,
		MaxPathLenZero:        true,
		DNSNames:              dnsNames,
		IPAddresses:           ipAddrs,
	}
	der, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	if err != nil {
		return tls.Certificate{}, fmt.Errorf("create self-signed TLS certificate: %w", err)
	}
	leaf, err := x509.ParseCertificate(der)
	if err != nil {
		return tls.Certificate{}, fmt.Errorf("parse self-signed TLS certificate: %w", err)
	}
	return tls.Certificate{
		Certificate: [][]byte{der},
		PrivateKey:  key,
		Leaf:        leaf,
	}, nil
}

func selfSignedSANs(listenAddr string) ([]string, []net.IP) {
	dnsSet := map[string]bool{"localhost": true}
	ipSet := map[string]net.IP{
		"127.0.0.1": net.ParseIP("127.0.0.1"),
		"::1":       net.ParseIP("::1"),
	}
	if hostname, err := os.Hostname(); err == nil && hostname != "" {
		if ip := net.ParseIP(hostname); ip != nil {
			ipSet[ip.String()] = ip
		} else {
			dnsSet[hostname] = true
		}
	}
	if host, _, err := net.SplitHostPort(listenAddr); err == nil {
		if i := strings.IndexByte(host, '%'); i >= 0 {
			host = host[:i] // zone is not valid in a certificate IP SAN
		}
		if ip := net.ParseIP(host); ip != nil {
			if !ip.IsUnspecified() {
				ipSet[ip.String()] = ip
			}
		} else if host != "" {
			dnsSet[host] = true
		}
	}

	dnsNames := make([]string, 0, len(dnsSet))
	for name := range dnsSet {
		dnsNames = append(dnsNames, name)
	}
	sort.Strings(dnsNames)

	ipKeys := make([]string, 0, len(ipSet))
	for key := range ipSet {
		ipKeys = append(ipKeys, key)
	}
	sort.Strings(ipKeys)
	ipAddrs := make([]net.IP, 0, len(ipKeys))
	for _, key := range ipKeys {
		ipAddrs = append(ipAddrs, ipSet[key])
	}
	return dnsNames, ipAddrs
}
