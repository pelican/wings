package cmd

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"math/big"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/pelican/wings/config"
)

// writeCertificate writes a new self-signed certificate and key to the directory.
// Every call gives the files a later modification time, so that a test does not
// depend on the resolution of the filesystem's timestamps.
func writeCertificate(t *testing.T, dir, name string, modTime time.Time) (string, string) {
	t.Helper()
	return writeCertificateValid(t, dir, name, modTime, time.Now().Add(-time.Hour), time.Now().Add(time.Hour))
}

func writeCertificateValid(t *testing.T, dir, name string, modTime, notBefore, notAfter time.Time) (string, string) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	template := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: name},
		NotBefore:    notBefore,
		NotAfter:     notAfter,
	}
	der, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	require.NoError(t, err)
	keyDer, err := x509.MarshalECPrivateKey(key)
	require.NoError(t, err)

	certFile, keyFile := filepath.Join(dir, "fullchain.pem"), filepath.Join(dir, "privkey.pem")
	writeFile(t, certFile, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), modTime)
	writeFile(t, keyFile, pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDer}), modTime)
	return certFile, keyFile
}

func writeFile(t *testing.T, name string, data []byte, modTime time.Time) {
	t.Helper()
	require.NoError(t, os.WriteFile(name, data, 0o600))
	require.NoError(t, os.Chtimes(name, modTime, modTime))
}

// servedName connects to the address and returns the name on the certificate it gets.
func servedName(t *testing.T, addr string) string {
	t.Helper()
	conn, err := tls.Dial("tcp", addr, &tls.Config{InsecureSkipVerify: true})
	require.NoError(t, err)
	defer conn.Close()
	return conn.ConnectionState().PeerCertificates[0].Subject.CommonName
}

// A certificate that changes on the disk is served to new connections without a
// restart, and connections that are already open stay open.
func TestCertificateIsReloadedWhenItChanges(t *testing.T) {
	dir, now := t.TempDir(), time.Now()
	certFile, keyFile := writeCertificate(t, dir, "first", now)

	reloader, err := newCertificateReloader(certFile, keyFile)
	require.NoError(t, err)

	l, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	tlsConfig := config.DefaultTLSConfig.Clone()
	tlsConfig.GetCertificate = reloader.GetCertificate
	srv := &http.Server{TLSConfig: tlsConfig, ReadHeaderTimeout: 5 * time.Second}
	go func() { _ = srv.ServeTLS(l, "", "") }()
	defer srv.Close()

	open, err := tls.Dial("tcp", l.Addr().String(), &tls.Config{InsecureSkipVerify: true})
	require.NoError(t, err)
	defer open.Close()
	require.Equal(t, "first", servedName(t, l.Addr().String()))

	writeCertificate(t, dir, "second", now.Add(time.Minute))
	require.Equal(t, "second", servedName(t, l.Addr().String()))

	_, err = open.Write([]byte("GET / HTTP/1.1\r\nHost: localhost\r\n\r\n"))
	require.NoError(t, err)
	_, err = open.Read(make([]byte, 1))
	require.NoError(t, err, "expected the open connection to survive the change")
}

// The previous certificate stays in use while the files are broken, missing or do not
// belong together, and the new one is used once they are complete.
func TestCertificateIsKeptWhenTheNewOneIsUnusable(t *testing.T) {
	dir, now := t.TempDir(), time.Now()
	certFile, keyFile := writeCertificate(t, dir, "first", now)
	reloader, err := newCertificateReloader(certFile, keyFile)
	require.NoError(t, err)
	first, err := reloader.GetCertificate(nil)
	require.NoError(t, err)

	requireFirst := func() {
		t.Helper()
		cert, err := reloader.GetCertificate(nil)
		require.NoError(t, err)
		require.Same(t, first, cert)
	}

	writeFile(t, certFile, []byte("not a certificate"), now.Add(time.Minute))
	requireFirst()

	require.NoError(t, os.Remove(certFile))
	requireFirst()

	// Only the certificate has been replaced so far, so the key does not match it.
	other := t.TempDir()
	newCert, newKey := writeCertificate(t, other, "second", now)
	data, err := os.ReadFile(newCert)
	require.NoError(t, err)
	writeFile(t, certFile, data, now.Add(2*time.Minute))
	requireFirst()

	data, err = os.ReadFile(newKey)
	require.NoError(t, err)
	writeFile(t, keyFile, data, now.Add(2*time.Minute))
	cert, err := reloader.GetCertificate(nil)
	require.NoError(t, err)
	require.NotSame(t, first, cert)
}

// A failure can clear up without a change to the modification time or size of the files,
// such as when their permissions are corrected, so they are read again after a while.
func TestCertificateIsReadAgainAfterAFailure(t *testing.T) {
	dir, now := t.TempDir(), time.Now()
	certFile, keyFile := writeCertificate(t, dir, "first", now)
	reloader, err := newCertificateReloader(certFile, keyFile)
	require.NoError(t, err)
	first, err := reloader.GetCertificate(nil)
	require.NoError(t, err)

	later := now.Add(time.Minute)
	writeCertificate(t, dir, "second", later)
	data, err := os.ReadFile(certFile)
	require.NoError(t, err)
	writeFile(t, certFile, make([]byte, len(data)), later)
	cert, err := reloader.GetCertificate(nil)
	require.NoError(t, err)
	require.Same(t, first, cert)

	writeFile(t, certFile, data, later)
	cert, err = reloader.GetCertificate(nil)
	require.NoError(t, err)
	require.Same(t, first, cert, "expected no new attempt right after the failure")

	reloader.failedAt = reloader.failedAt.Add(-certificateRetryInterval)
	cert, err = reloader.GetCertificate(nil)
	require.NoError(t, err)
	require.NotSame(t, first, cert)
}

// A certificate that is expired or not valid yet does not replace one that is valid, but
// replaces one that is not valid either.
func TestCertificateDatesAreChecked(t *testing.T) {
	dir, now := t.TempDir(), time.Now()
	certFile, keyFile := writeCertificate(t, dir, "valid", now)
	reloader, err := newCertificateReloader(certFile, keyFile)
	require.NoError(t, err)
	served := func() string {
		t.Helper()
		cert, err := reloader.GetCertificate(nil)
		require.NoError(t, err)
		return cert.Leaf.Subject.CommonName
	}

	writeCertificateValid(t, dir, "expired", now.Add(time.Minute), now.Add(-2*time.Hour), now.Add(-time.Hour))
	require.Equal(t, "valid", served())
	writeCertificateValid(t, dir, "future", now.Add(2*time.Minute), now.Add(time.Hour), now.Add(2*time.Hour))
	require.Equal(t, "valid", served())

	// A valid one is used even if it expires sooner, such as after a switch to
	// certificates with a shorter lifetime.
	writeCertificateValid(t, dir, "shorter", now.Add(3*time.Minute), now.Add(-2*time.Hour), now.Add(30*time.Minute))
	require.Equal(t, "shorter", served())

	other := t.TempDir()
	certFile, keyFile = writeCertificateValid(t, other, "expired", now, now.Add(-2*time.Hour), now.Add(-time.Hour))
	reloader, err = newCertificateReloader(certFile, keyFile)
	require.NoError(t, err)
	writeCertificateValid(t, other, "also expired", now.Add(time.Minute), now.Add(-2*time.Hour), now.Add(-time.Minute))
	require.Equal(t, "also expired", served())
}

// While one connection checks the files, others get the current certificate right away.
func TestCertificateIsServedWhileTheFilesAreChecked(t *testing.T) {
	certFile, keyFile := writeCertificate(t, t.TempDir(), "first", time.Now())
	reloader, err := newCertificateReloader(certFile, keyFile)
	require.NoError(t, err)

	reloader.mu.Lock()
	defer reloader.mu.Unlock()
	cert, err := reloader.GetCertificate(nil)
	require.NoError(t, err)
	require.NotNil(t, cert)
}

// Wings can not serve HTTPS without a certificate, so starting without one fails.
func TestCertificateIsRequiredToStart(t *testing.T) {
	_, err := newCertificateReloader(filepath.Join(t.TempDir(), "missing.pem"), filepath.Join(t.TempDir(), "missing.key"))
	require.Error(t, err)
}
