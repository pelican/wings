package updater

import (
	"context"
	"crypto/sha256"
	"crypto/tls"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/stretchr/testify/require"
)

const working = "#!/bin/sh\necho \"wings v1.2.0\"\necho \"Copyright\"\n"

// newTestUpdater returns an updater for a release with the given binary, and the
// path of the binary it replaces.
func newTestUpdater(t *testing.T, binary, checksum string) (*Updater, string) {
	t.Helper()
	name := fmt.Sprintf("wings_%s_%s", runtime.GOOS, runtime.GOARCH)
	if checksum == "" {
		checksum = fmt.Sprintf("%x", sha256.Sum256([]byte(binary)))
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/repos/pelican/wings/releases/latest", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, `{"tag_name":"v1.2.0"}`)
	})
	mux.HandleFunc("/pelican/wings/releases/download/v1.2.0/checksums.txt", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = fmt.Fprintf(w, "aaaa  other_%s\n%s  %s\n", name, checksum, name)
	})
	mux.HandleFunc("/pelican/wings/releases/download/v1.2.0/"+name, func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, binary)
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)

	executable := filepath.Join(t.TempDir(), "wings")
	require.NoError(t, os.WriteFile(executable, []byte("current"), 0o755))
	return &Updater{
		Owner: DefaultOwner, Repo: DefaultRepo, Out: io.Discard,
		apiURL: srv.URL, releaseURL: srv.URL, executable: executable,
	}, executable
}

func TestUpdateReplacesTheExecutable(t *testing.T) {
	u, executable := newTestUpdater(t, working, "")

	tag, err := u.Latest(context.Background())
	require.NoError(t, err)
	require.Equal(t, "v1.2.0", tag)

	path, err := u.Download(context.Background(), tag)
	require.NoError(t, err)
	current, err := os.ReadFile(executable)
	require.NoError(t, err)
	require.Equal(t, "current", string(current), "expected a download to leave the executable alone")

	require.NoError(t, u.Replace(path))
	current, err = os.ReadFile(executable)
	require.NoError(t, err)
	require.Equal(t, working, string(current))
	st, err := os.Stat(executable)
	require.NoError(t, err)
	require.Equal(t, os.FileMode(0o755), st.Mode().Perm())
}

// Whatever is wrong with a release, nothing is left behind and the current
// binary is untouched.
func TestDownloadRefusesABadRelease(t *testing.T) {
	for name, tc := range map[string]struct{ binary, checksum, err string }{
		"checksum":      {working, "bbbb", "checksum mismatch"},
		"does not run":  {"#!/bin/sh\nexit 1\n", "", "does not run"},
		"other version": {"#!/bin/sh\necho \"wings v1.1.0\"\n", "", "expected version v1.2.0"},
	} {
		t.Run(name, func(t *testing.T) {
			u, executable := newTestUpdater(t, tc.binary, tc.checksum)
			_, err := u.Download(context.Background(), "v1.2.0")
			require.ErrorContains(t, err, tc.err)

			files, err := os.ReadDir(filepath.Dir(executable))
			require.NoError(t, err)
			require.Len(t, files, 1)
		})
	}
}

// --ignore-certificate-errors changes http.DefaultTransport, which must not
// affect where a binary is downloaded from.
func TestDownloadsAlwaysVerifyCertificates(t *testing.T) {
	transport := http.DefaultTransport.(*http.Transport)
	previous := transport.TLSClientConfig
	transport.TLSClientConfig = &tls.Config{InsecureSkipVerify: true}
	t.Cleanup(func() { transport.TLSClientConfig = previous })

	srv := httptest.NewTLSServer(http.NotFoundHandler())
	defer srv.Close()
	u := &Updater{Owner: DefaultOwner, Repo: DefaultRepo, apiURL: srv.URL}
	_, err := u.Latest(context.Background())
	require.ErrorContains(t, err, "certificate")
}

func TestIsNewer(t *testing.T) {
	for _, tc := range []struct {
		tag, current string
		newer        bool
	}{
		{"v1.0.1", "1.0.0", true},
		{"v1.10.0", "1.9.0", true},
		{"v1.0.0", "1.0.0-rc.4", true},
		{"v1.0.0", "1.0.0", false},
		{"v1.0.0", "1.1.0", false},
		{"v1.0.0", "develop", false},
		{"nightly", "1.0.0", false},
	} {
		require.Equal(t, tc.newer, IsNewer(tc.tag, tc.current), "%s from %s", tc.tag, tc.current)
	}
}

func TestClientRefusesRedirectsWithoutHTTPS(t *testing.T) {
	srv := httptest.NewServer(http.RedirectHandler("http://127.0.0.1/", http.StatusFound))
	t.Cleanup(srv.Close)
	res, err := client.Get(srv.URL)
	if err == nil {
		_ = res.Body.Close()
	}
	require.ErrorContains(t, err, "without HTTPS")
}
