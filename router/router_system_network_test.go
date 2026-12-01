package router

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"

	"github.com/pelican/wings/config"
)

// dockerStub is a Docker API stub that records the requests it receives and
// answers them through handler.
type dockerStub struct {
	mu       sync.Mutex
	requests []string
}

// newDockerStub starts the stub and points the Docker client environment at it.
func newDockerStub(t *testing.T, handler http.HandlerFunc) *dockerStub {
	t.Helper()

	stub := &dockerStub{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		stub.mu.Lock()
		stub.requests = append(stub.requests, r.Method+" "+r.URL.RequestURI())
		stub.mu.Unlock()

		if strings.HasSuffix(r.URL.Path, "/_ping") {
			w.Header().Set("Api-Version", "1.47")
			w.WriteHeader(http.StatusOK)
			return
		}
		handler(w, r)
	}))
	t.Cleanup(srv.Close)

	t.Setenv("DOCKER_HOST", "tcp://"+srv.Listener.Addr().String())
	t.Setenv("DOCKER_API_VERSION", "1.47")
	return stub
}

// requestPath returns the request path without the API version prefix.
func requestPath(r *http.Request) string {
	return strings.TrimPrefix(r.URL.Path, "/v1.47")
}

func (s *dockerStub) recorded() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.requests...)
}

func writeJSON(w http.ResponseWriter, status int, body any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(body)
}

// setNetworkConfig installs a configuration whose default network is
// pelican_nw, so the delete guard has something to compare against.
func setNetworkConfig(t *testing.T) {
	t.Helper()

	t.Setenv("WINGS_TOKEN_ID", "")
	t.Setenv("WINGS_TOKEN", "")

	cfg, err := config.NewAtPath(filepath.Join(t.TempDir(), "config.yml"))
	require.NoError(t, err)
	cfg.AuthenticationTokenId = "id"
	cfg.AuthenticationToken = "token"
	require.NoError(t, cfg.ResolveToken(false))
	cfg.Docker.Network.Name = "pelican_nw"
	config.Set(cfg)
}

// networkRouter serves only the network routes, with the handlers under test.
func networkRouter() *gin.Engine {
	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.POST("/api/system/docker/networks", postDockerNetwork)
	r.DELETE("/api/system/docker/networks/:network", deleteDockerNetwork)
	return r
}

func serveNetworkRequest(t *testing.T, method, target, body string) *httptest.ResponseRecorder {
	t.Helper()

	recorder := httptest.NewRecorder()
	req := httptest.NewRequest(method, target, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	networkRouter().ServeHTTP(recorder, req)
	return recorder
}

func TestPostDockerNetwork(t *testing.T) {
	var created struct {
		name string
		opts map[string]any
	}
	stub := newDockerStub(t, func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && strings.HasSuffix(requestPath(r), "/networks/create"):
			require.NoError(t, json.NewDecoder(r.Body).Decode(&created.opts))
			created.name, _ = created.opts["Name"].(string)
			writeJSON(w, http.StatusCreated, map[string]any{"Id": "abc", "Warning": ""})
		case r.Method == http.MethodGet && strings.HasSuffix(requestPath(r), "/networks/abc"):
			writeJSON(w, http.StatusOK, map[string]any{
				"Id":         "abc",
				"Name":       "foobar",
				"EnableIPv4": true,
				"IPAM": map[string]any{"Config": []any{map[string]any{
					"Subnet":  "10.27.0.0/24",
					"Gateway": "10.27.0.1",
				}}},
			})
		default:
			writeJSON(w, http.StatusNotFound, map[string]any{"message": "unexpected request"})
		}
	})
	setNetworkConfig(t)

	recorder := serveNetworkRequest(t, http.MethodPost, "/api/system/docker/networks",
		`{"name":"foobar","internal":true,"ipv4_range":"10.27.0.0/24","ipv4_gateway":"10.27.0.1"}`)

	require.Equal(t, http.StatusCreated, recorder.Code, "requests: %v, body: %s", stub.recorded(), recorder.Body.String())
	require.Equal(t, "foobar", created.name, "requests: %v", stub.recorded())
	require.Equal(t, "bridge", created.opts["Driver"])
	require.Equal(t, true, created.opts["Internal"])
	require.Equal(t, true, created.opts["EnableIPv4"])

	var body struct {
		ID        string `json:"id"`
		Name      string `json:"name"`
		IPv4Range string `json:"ipv4_range"`
	}
	require.NoError(t, json.Unmarshal(recorder.Body.Bytes(), &body))
	require.Equal(t, "abc", body.ID)
	require.Equal(t, "foobar", body.Name)
	require.Equal(t, "10.27.0.0/24", body.IPv4Range)
	require.Len(t, stub.recorded(), 2, "only the create and its inspect should be made")
}

func TestPostDockerNetworkErrors(t *testing.T) {
	t.Run("invalid request is refused before Docker is called", func(t *testing.T) {
		stub := newDockerStub(t, func(w http.ResponseWriter, r *http.Request) {
			writeJSON(w, http.StatusInternalServerError, map[string]any{"message": "should not be called"})
		})
		recorder := serveNetworkRequest(t, http.MethodPost, "/api/system/docker/networks", `{"name":"foo bar"}`)

		require.Equal(t, http.StatusUnprocessableEntity, recorder.Code)
		require.Contains(t, recorder.Body.String(), "invalid network name")
		require.Empty(t, stub.recorded())
	})

	t.Run("a name that is taken is a conflict", func(t *testing.T) {
		newDockerStub(t, func(w http.ResponseWriter, r *http.Request) {
			writeJSON(w, http.StatusConflict, map[string]any{"message": "network with name foobar already exists"})
		})
		recorder := serveNetworkRequest(t, http.MethodPost, "/api/system/docker/networks", `{"name":"foobar"}`)

		require.Equal(t, http.StatusConflict, recorder.Code)
		require.Contains(t, recorder.Body.String(), "already exists")
	})
}

func TestDeleteDockerNetwork(t *testing.T) {
	// inspected serves a network inspect response for name, then answers the
	// delete of its ID with deleteStatus. It returns the requests it received.
	newDeleteStub := func(t *testing.T, name string, deleteStatus int) *dockerStub {
		t.Helper()
		return newDockerStub(t, func(w http.ResponseWriter, r *http.Request) {
			if r.Method == http.MethodGet && strings.HasSuffix(requestPath(r), "/networks/"+name) {
				writeJSON(w, http.StatusOK, map[string]any{"Id": name + "-id", "Name": name})
				return
			}
			if r.Method == http.MethodDelete && strings.HasSuffix(requestPath(r), "/networks/"+name+"-id") {
				w.WriteHeader(deleteStatus)
				return
			}
			writeJSON(w, http.StatusNotFound, map[string]any{"message": "unexpected request"})
		})
	}

	t.Run("removes the network by its ID", func(t *testing.T) {
		// The name can be reused by another network between the inspect and the
		// removal, so the inspected ID is what gets deleted.
		stub := newDeleteStub(t, "netbird-ips", http.StatusNoContent)
		setNetworkConfig(t)

		recorder := serveNetworkRequest(t, http.MethodDelete, "/api/system/docker/networks/netbird-ips", "")

		require.Equal(t, http.StatusNoContent, recorder.Code, "requests: %v", stub.recorded())
		require.Equal(t, []string{
			"GET /v1.47/networks/netbird-ips",
			"DELETE /v1.47/networks/netbird-ips-id",
		}, stub.recorded())
	})

	t.Run("a missing network is not found", func(t *testing.T) {
		stub := newDockerStub(t, func(w http.ResponseWriter, r *http.Request) {
			writeJSON(w, http.StatusNotFound, map[string]any{"message": "network netbird-ips not found"})
		})
		setNetworkConfig(t)

		recorder := serveNetworkRequest(t, http.MethodDelete, "/api/system/docker/networks/netbird-ips", "")

		require.Equal(t, http.StatusNotFound, recorder.Code)
		require.Len(t, stub.recorded(), 1, "a missing network must not be deleted")
	})

	t.Run("a network that is still in use is a conflict", func(t *testing.T) {
		newDeleteStub(t, "netbird-ips", http.StatusConflict)
		setNetworkConfig(t)

		recorder := serveNetworkRequest(t, http.MethodDelete, "/api/system/docker/networks/netbird-ips", "")

		require.Equal(t, http.StatusConflict, recorder.Code)
	})

	t.Run("the network Wings runs servers on is refused", func(t *testing.T) {
		stub := newDeleteStub(t, "pelican_nw", http.StatusNoContent)
		setNetworkConfig(t)

		recorder := serveNetworkRequest(t, http.MethodDelete, "/api/system/docker/networks/pelican_nw", "")

		require.Equal(t, http.StatusConflict, recorder.Code)
		require.Contains(t, recorder.Body.String(), "cannot be removed")
		require.Len(t, stub.recorded(), 1, "only the inspect should be made")
	})

	t.Run("the network Wings runs servers on is refused by ID", func(t *testing.T) {
		stub := newDockerStub(t, func(w http.ResponseWriter, r *http.Request) {
			if r.Method == http.MethodGet {
				writeJSON(w, http.StatusOK, map[string]any{"Id": "abc", "Name": "pelican_nw"})
				return
			}
			writeJSON(w, http.StatusNotFound, map[string]any{"message": "unexpected request"})
		})
		setNetworkConfig(t)

		recorder := serveNetworkRequest(t, http.MethodDelete, "/api/system/docker/networks/abc", "")

		require.Equal(t, http.StatusConflict, recorder.Code)
		require.Len(t, stub.recorded(), 1)
	})

	t.Run("Docker's built-in networks are refused", func(t *testing.T) {
		for _, name := range []string{"bridge", "host", "none"} {
			stub := newDeleteStub(t, name, http.StatusNoContent)
			setNetworkConfig(t)

			recorder := serveNetworkRequest(t, http.MethodDelete, "/api/system/docker/networks/"+name, "")

			require.Equal(t, http.StatusConflict, recorder.Code, "network %s", name)
			require.Contains(t, recorder.Body.String(), "built-in "+name)
			require.Len(t, stub.recorded(), 1, "only the inspect should be made for %s", name)
		}
	})
}
