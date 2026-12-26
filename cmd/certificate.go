package cmd

import (
	"crypto/tls"
	"crypto/x509"
	"os"
	"sync"
	"sync/atomic"
	"time"

	"emperror.dev/errors"
	"github.com/apex/log"
)

// certificateRetryInterval is how long to wait before reading files again that did not
// give a usable certificate and have not changed since.
const certificateRetryInterval = time.Minute

// certificateReloader serves the TLS certificate stored in a pair of files, and
// picks up a new one when those files change. Without it a renewed certificate is
// only used after a restart, which drops every open console and SFTP session.
type certificateReloader struct {
	certFile, keyFile string

	cert atomic.Pointer[tls.Certificate]

	// Held while the files are checked, and guards the fields below.
	mu sync.Mutex
	// The state of both files when they were last read, whether or not that gave a
	// usable certificate, so a broken pair is not read again for every connection.
	certState, keyState fileState
	// When the files were last read without success, or zero if that worked.
	failedAt time.Time
}

type fileState struct {
	modTime time.Time
	size    int64
}

// newCertificateReloader reads the certificate, and returns an error if there is no
// usable one to start with.
func newCertificateReloader(certFile, keyFile string) (*certificateReloader, error) {
	r := &certificateReloader{certFile: certFile, keyFile: keyFile}
	if _, err := r.reload(); err != nil {
		return nil, err
	}
	return r, nil
}

// GetCertificate can be used as the GetCertificate function of a tls.Config. If the
// files can not be read, or do not hold a matching certificate and key that are valid now,
// the previous certificate stays in use. Only one connection at a time checks the files, and the others
// do not wait for it, so slow storage can not hold up every new connection.
func (r *certificateReloader) GetCertificate(*tls.ClientHelloInfo) (*tls.Certificate, error) {
	if !r.mu.TryLock() {
		return r.cert.Load(), nil
	}
	defer r.mu.Unlock()

	if reloaded, err := r.reload(); err != nil {
		log.WithField("error", err).Warn("failed to load the changed SSL certificate, still using the previous one")
	} else if reloaded {
		log.WithField("cert", r.certFile).Info("loaded the changed SSL certificate")
	}
	return r.cert.Load(), nil
}

// reload reads the certificate if either file changed since it was last read, or if that
// failed a while ago, and returns if a new one is now in use. A failure can clear up
// without a change to the files, such as when their permissions are corrected.
func (r *certificateReloader) reload() (bool, error) {
	// The state is read before the contents. If a file is replaced in between, the
	// next call sees another change and reads both files again.
	certState, certErr := statFile(r.certFile)
	keyState, keyErr := statFile(r.keyFile)
	unchanged := certState == r.certState && keyState == r.keyState
	if r.cert.Load() != nil && unchanged &&
		(r.failedAt.IsZero() || time.Since(r.failedAt) < certificateRetryInterval) {
		return false, nil
	}
	r.certState, r.keyState = certState, keyState
	r.failedAt = time.Now()

	if err := errors.Combine(certErr, keyErr); err != nil {
		return false, errors.WithStack(err)
	}
	cert, err := tls.LoadX509KeyPair(r.certFile, r.keyFile)
	if err != nil {
		return false, errors.WithStack(err)
	}
	// Files that hold an expired certificate, or one that is not valid yet, do not replace
	// one that still works.
	now := time.Now()
	if current := r.cert.Load(); current != nil && isValidAt(current.Leaf, now) && !isValidAt(cert.Leaf, now) {
		return false, errors.Errorf("the certificate is only valid from %s to %s",
			cert.Leaf.NotBefore.Format(time.RFC3339), cert.Leaf.NotAfter.Format(time.RFC3339))
	}
	r.cert.Store(&cert)
	r.failedAt = time.Time{}
	return true, nil
}

func isValidAt(cert *x509.Certificate, t time.Time) bool {
	return !t.Before(cert.NotBefore) && !t.After(cert.NotAfter)
}

// statFile returns the zero state for a file that can not be read, so that a file
// that stays missing counts as unchanged.
func statFile(name string) (fileState, error) {
	st, err := os.Stat(name)
	if err != nil {
		return fileState{}, err
	}
	return fileState{modTime: st.ModTime(), size: st.Size()}, nil
}
