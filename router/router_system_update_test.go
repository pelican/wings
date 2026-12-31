package router

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"emperror.dev/errors"
	"github.com/stretchr/testify/require"

	"github.com/pelican/wings/config"
	"github.com/pelican/wings/internal/work"
	"github.com/pelican/wings/server"
	"github.com/pelican/wings/system"
)

type fakeUpdater struct {
	latest     string
	err        error
	path       string
	replaced   chan string
	replaceErr error
}

func (u *fakeUpdater) Latest(context.Context) (string, error)           { return u.latest, u.err }
func (u *fakeUpdater) Download(context.Context, string) (string, error) { return u.path, nil }
func (u *fakeUpdater) Replace(path string) error {
	u.replaced <- path
	return u.replaceErr
}

// newUpdateTest returns a handler with a running version of 1.0.0, a function
// that requests an update, and a channel that receives when Wings restarts.
func newUpdateTest(t *testing.T, u *fakeUpdater, servers ...*server.Server) (func(token string) *httptest.ResponseRecorder, chan struct{}) {
	t.Helper()
	cfg, err := config.NewAtPath(filepath.Join(t.TempDir(), "config.yml"))
	require.NoError(t, err)
	cfg.Token.Token = "secret"
	config.Set(cfg)

	u.path = filepath.Join(t.TempDir(), "new")
	require.NoError(t, os.WriteFile(u.path, nil, 0o600))
	u.replaced = make(chan string, 1)
	restarted := make(chan struct{}, 1)
	OnUpdated(func() { restarted <- struct{}{} })
	version, create := system.Version, newUpdater
	system.Version = "1.0.0"
	newUpdater = func() (wingsUpdater, error) { return u, nil }
	t.Cleanup(func() {
		system.Version, newUpdater = version, create
		onUpdated.Store(nil)
		updating.Store(false)
		work.Resume()
	})

	manager := server.NewEmptyManager(nil)
	manager.Put(servers)
	handler := Configure(manager, nil)
	return func(token string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(http.MethodPost, "/api/system/update", nil)
		r.Header.Set("Authorization", "Bearer "+token)
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, r)
		return w
	}, restarted
}

func TestPostSystemUpdateReplacesAndRestarts(t *testing.T) {
	u := &fakeUpdater{latest: "v1.1.0"}
	request, restarted := newUpdateTest(t, u)

	w := request("secret")
	require.Equal(t, http.StatusAccepted, w.Code)
	require.JSONEq(t, `{"updating":true,"current_version":"1.0.0","latest_version":"v1.1.0"}`, w.Body.String())
	select {
	case <-restarted:
	case <-time.After(5 * time.Second):
		t.Fatal("expected Wings to restart")
	}
	require.Equal(t, u.path, <-u.replaced)
	_, ok := work.Begin()
	require.False(t, ok, "expected no new work before the restart")

	require.Equal(t, http.StatusServiceUnavailable, request("secret").Code, "expected no request to be handled before the restart")
}

func TestPostSystemUpdateIsRefused(t *testing.T) {
	finish := func() {}
	for name, tc := range map[string]struct {
		updater *fakeUpdater
		token   string
		prepare func()
		status  int
	}{
		"wrong token": {&fakeUpdater{latest: "v1.1.0"}, "wrong", func() {}, http.StatusForbidden},
		"turned off in the configuration": {&fakeUpdater{latest: "v1.1.0"}, "secret", func() {
			config.Update(func(c *config.Configuration) { c.IgnorePanelUpdateRequests = true })
		}, http.StatusForbidden},
		"nothing restarts Wings": {&fakeUpdater{latest: "v1.1.0"}, "secret", func() { onUpdated.Store(nil) }, http.StatusNotImplemented},
		"up to date":             {&fakeUpdater{latest: "v1.0.0"}, "secret", func() {}, http.StatusOK},
		"older release":          {&fakeUpdater{latest: "v0.9.0"}, "secret", func() {}, http.StatusOK},
		"built from source":      {&fakeUpdater{latest: "v1.1.0"}, "secret", func() { system.Version = "develop" }, http.StatusOK},
		"no release found":       {&fakeUpdater{err: errors.New("offline")}, "secret", func() {}, http.StatusBadGateway},
		"work in the background": {&fakeUpdater{latest: "v1.1.0"}, "secret", func() {
			done, ok := work.Begin()
			require.True(t, ok)
			finish = done
		}, http.StatusConflict},
	} {
		t.Run(name, func(t *testing.T) {
			request, _ := newUpdateTest(t, tc.updater)
			t.Cleanup(func() { finish(); finish = func() {} })
			tc.prepare()
			require.Equal(t, tc.status, request(tc.token).Code)
			require.False(t, updating.Load())
			require.Empty(t, tc.updater.replaced)
		})
	}
}

// Work is accepted again when the update fails after everything else has stopped.
func TestPostSystemUpdateResumesWorkAfterFailure(t *testing.T) {
	u := &fakeUpdater{latest: "v1.1.0", replaceErr: errors.New("read-only file system")}
	request, restarted := newUpdateTest(t, u)

	require.Equal(t, http.StatusAccepted, request("secret").Code)
	require.Equal(t, u.path, <-u.replaced)
	require.Eventually(t, func() bool { return !updating.Load() }, 5*time.Second, time.Millisecond)
	done, ok := work.Begin()
	require.True(t, ok)
	done()
	require.Empty(t, restarted)
}

// A server that is still marked as transferring after a failed transfer would be
// able to start once Wings has restarted.
func TestPostSystemUpdateIsRefusedWhileServerIsProtected(t *testing.T) {
	s, err := server.New(nil)
	require.NoError(t, err)
	s.SetTransferring(true)
	u := &fakeUpdater{latest: "v1.1.0"}
	request, _ := newUpdateTest(t, u, s)
	require.Equal(t, http.StatusConflict, request("secret").Code)
	require.Empty(t, u.replaced)
}
