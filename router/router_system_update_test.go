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
	"github.com/pelican/wings/router/middleware"
	"github.com/pelican/wings/server"
	"github.com/pelican/wings/system"
)

type fakeUpdater struct {
	latest   string
	err      error
	path     string
	replaced chan string
}

func (u *fakeUpdater) Latest(context.Context) (string, error)           { return u.latest, u.err }
func (u *fakeUpdater) Download(context.Context, string) (string, error) { return u.path, nil }
func (u *fakeUpdater) Replace(path string) error {
	u.replaced <- path
	return nil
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
	require.Zero(t, middleware.ActiveRequests())

	require.Equal(t, http.StatusConflict, request("secret").Code, "expected no second update before the restart")
}

func TestPostSystemUpdateIsRefused(t *testing.T) {
	installing, err := server.New(nil)
	require.NoError(t, err)
	installing.SetInstalling(true)

	for name, tc := range map[string]struct {
		updater *fakeUpdater
		servers []*server.Server
		token   string
		prepare func()
		status  int
	}{
		"wrong token": {&fakeUpdater{latest: "v1.1.0"}, nil, "wrong", func() {}, http.StatusForbidden},
		"turned off in the configuration": {&fakeUpdater{latest: "v1.1.0"}, nil, "secret", func() {
			config.Update(func(c *config.Configuration) { c.IgnorePanelUpdateRequests = true })
		}, http.StatusForbidden},
		"nothing restarts Wings": {&fakeUpdater{latest: "v1.1.0"}, nil, "secret", func() { onUpdated.Store(nil) }, http.StatusNotImplemented},
		"up to date":             {&fakeUpdater{latest: "v1.0.0"}, nil, "secret", func() {}, http.StatusOK},
		"older release":          {&fakeUpdater{latest: "v0.9.0"}, nil, "secret", func() {}, http.StatusOK},
		"built from source":      {&fakeUpdater{latest: "v1.1.0"}, nil, "secret", func() { system.Version = "develop" }, http.StatusOK},
		"no release found":       {&fakeUpdater{err: errors.New("offline")}, nil, "secret", func() {}, http.StatusBadGateway},
		"server is installing":   {&fakeUpdater{latest: "v1.1.0"}, []*server.Server{installing}, "secret", func() {}, http.StatusConflict},
	} {
		t.Run(name, func(t *testing.T) {
			request, _ := newUpdateTest(t, tc.updater, tc.servers...)
			tc.prepare()
			require.Equal(t, tc.status, request(tc.token).Code)
			require.False(t, updating.Load())
			require.Empty(t, tc.updater.replaced)
		})
	}
}
