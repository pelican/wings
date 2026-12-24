package cmd

import (
	"crypto/tls"
	"os"
	"sync"
	"time"

	"emperror.dev/errors"
	"github.com/apex/log"
)

// certificateReloader serves the TLS certificate stored in a pair of files, and
// picks up a new one when those files change. Without it a renewed certificate is
// only used after a restart, which drops every open console and SFTP session.
type certificateReloader struct {
	certFile, keyFile string

	mu   sync.Mutex
	cert *tls.Certificate
	// The state of both files when they were last read, whether or not that gave a
	// usable certificate, so a broken pair is not read again for every connection.
	certState, keyState fileState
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
// files can not be read, or do not hold a matching certificate and key, the previous
// certificate stays in use.
func (r *certificateReloader) GetCertificate(*tls.ClientHelloInfo) (*tls.Certificate, error) {
	r.mu.Lock()
	defer r.mu.Unlock()

	if reloaded, err := r.reload(); err != nil {
		log.WithField("error", err).Warn("failed to load the changed SSL certificate, still using the previous one")
	} else if reloaded {
		log.WithField("cert", r.certFile).Info("loaded the changed SSL certificate")
	}
	return r.cert, nil
}

// reload reads the certificate if either file changed since it was last read, and
// returns if a new one is now in use.
func (r *certificateReloader) reload() (bool, error) {
	// The state is read before the contents. If a file is replaced in between, the
	// next call sees another change and reads both files again.
	certState, certErr := statFile(r.certFile)
	keyState, keyErr := statFile(r.keyFile)
	if r.cert != nil && certState == r.certState && keyState == r.keyState {
		return false, nil
	}
	r.certState, r.keyState = certState, keyState

	if err := errors.Combine(certErr, keyErr); err != nil {
		return false, errors.WithStack(err)
	}
	cert, err := tls.LoadX509KeyPair(r.certFile, r.keyFile)
	if err != nil {
		return false, errors.WithStack(err)
	}
	r.cert = &cert
	return true, nil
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
