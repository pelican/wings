package config

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"math/big"
	"net"
	"testing"
	"time"
)

// The API offers the hybrid post-quantum X25519MLKEM768 key exchange to clients
// that support it, such as current browsers and Go's default client, and keeps
// the classical curves for everyone else.
func TestDefaultTLSConfigKeyExchange(t *testing.T) {
	cert, roots := testCertificate(t)
	tests := []struct {
		name       string
		curves     []tls.CurveID
		maxVersion uint16
		want       tls.CurveID
	}{
		{name: "X25519MLKEM768 only", curves: []tls.CurveID{tls.X25519MLKEM768}, want: tls.X25519MLKEM768},
		{name: "client defaults", want: tls.X25519MLKEM768},
		{name: "X25519 only", curves: []tls.CurveID{tls.X25519}, want: tls.X25519},
		{name: "P-256 only", curves: []tls.CurveID{tls.CurveP256}, want: tls.CurveP256},
		{name: "TLS 1.2", maxVersion: tls.VersionTLS12, want: tls.X25519},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			server := DefaultTLSConfig.Clone()
			server.Certificates = []tls.Certificate{cert}
			client := &tls.Config{
				RootCAs:          roots,
				ServerName:       "localhost",
				CurvePreferences: tc.curves,
				MaxVersion:       tc.maxVersion,
			}

			sc, cc := net.Pipe()
			t.Cleanup(func() {
				_ = sc.Close()
				_ = cc.Close()
			})
			srv := tls.Server(sc, server)
			errs := make(chan error, 1)
			go func() { errs <- srv.Handshake() }()
			cli := tls.Client(cc, client)
			if err := cli.Handshake(); err != nil {
				t.Fatalf("client handshake: %v", err)
			}
			if err := <-errs; err != nil {
				t.Fatalf("server handshake: %v", err)
			}
			if got := cli.ConnectionState().CurveID; got != tc.want {
				t.Errorf("negotiated %v, expected %v", got, tc.want)
			}
		})
	}
}

// testCertificate returns a self-signed certificate for "localhost" and a pool
// that trusts it.
func testCertificate(t *testing.T) (tls.Certificate, *x509.CertPool) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: "localhost"},
		DNSNames:     []string{"localhost"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	leaf, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	roots := x509.NewCertPool()
	roots.AddCert(leaf)
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key, Leaf: leaf}, roots
}
