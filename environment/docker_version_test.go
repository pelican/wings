package environment

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/moby/moby/client"
	"github.com/stretchr/testify/require"
)

// versionStubClient returns a client whose daemon reports the given version,
// serving GET /version with it.
func versionStubClient(t *testing.T, status int, version, apiVersion string) *client.Client {
	t.Helper()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if status != http.StatusOK {
			w.WriteHeader(status)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		require.NoError(t, json.NewEncoder(w).Encode(map[string]string{
			"Version":    version,
			"ApiVersion": apiVersion,
		}))
	}))
	t.Cleanup(srv.Close)

	c, err := client.New(
		client.WithHost("tcp://"+srv.Listener.Addr().String()),
		client.WithAPIVersion(apiVersion),
	)
	require.NoError(t, err)
	t.Cleanup(func() { _ = c.Close() })

	return c
}

func TestCheckDockerVersion(t *testing.T) {
	t.Run("accepts the minimum version", func(t *testing.T) {
		// Docker 29.0 is API 1.52.
		c := versionStubClient(t, http.StatusOK, "29.0.0", minDockerAPIVersion)
		require.NoError(t, checkDockerVersion(context.Background(), c))
	})

	t.Run("accepts a newer version", func(t *testing.T) {
		c := versionStubClient(t, http.StatusOK, "29.10.1", "1.57")
		require.NoError(t, checkDockerVersion(context.Background(), c))
	})

	t.Run("refuses an older version", func(t *testing.T) {
		c := versionStubClient(t, http.StatusOK, "28.5.2", "1.51")

		err := checkDockerVersion(context.Background(), c)

		require.ErrorContains(t, err, "version 29.0 or newer is required")
		require.ErrorContains(t, err, "28.5.2")
	})

	t.Run("reports a daemon that cannot be reached", func(t *testing.T) {
		c := versionStubClient(t, http.StatusInternalServerError, "", "")

		require.ErrorContains(t, checkDockerVersion(context.Background(), c), "could not read the docker version")
	})
}
