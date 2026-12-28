package docker

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/client"
	"github.com/stretchr/testify/require"

	"github.com/pelican/wings/config"
	"github.com/pelican/wings/environment"
	"github.com/pelican/wings/events"
	"github.com/pelican/wings/system"
)

const testUuid = "51e52c43-2817-4a30-8105-c2f97fff6271"

func TestContainerName(t *testing.T) {
	valid := regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_.-]+$`)

	tests := []struct {
		name     string
		naming   string
		server   string
		expected string
	}{
		{"uuid naming", config.ContainerNamingUuid, "Survival", testUuid},
		{"unset naming", "", "Survival", testUuid},
		{"unknown naming", "other", "Survival", testUuid},
		{"name naming", config.ContainerNamingName, "SERVER_NAME", "SERVER_NAME-51e52c43"},
		{"replaces invalid characters", config.ContainerNamingName, "My  Server! #1", "My-Server-1-51e52c43"},
		{"trims separators", config.ContainerNamingName, "[EU] ..Survival..", "EU-..Survival-51e52c43"},
		{"empty name", config.ContainerNamingName, "", testUuid},
		{"no valid characters", config.ContainerNamingName, "Сервер", testUuid},
		{"only separators", config.ContainerNamingName, "-_.", testUuid},
		{"long name", config.ContainerNamingName, strings.Repeat("a", 255), strings.Repeat("a", 54) + "-51e52c43"},
		{"long name cut at separator", config.ContainerNamingName, strings.Repeat("a", 53) + " bcd", strings.Repeat("a", 53) + "-51e52c43"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			name := containerName(tt.naming, tt.server, testUuid)
			require.Equal(t, tt.expected, name)
			require.Regexp(t, valid, name)
			require.LessOrEqual(t, len(name), maxContainerNameLength)
		})
	}
}

// fakeDocker serves the parts of the Docker API used to look up and remove
// containers, and records the containers that were asked to be removed.
type fakeDocker struct {
	containers []container.Summary
	listStatus int
	// removeStatus holds the response status by container reference, any other
	// container is not found.
	removeStatus map[string]int
	// running holds whether a container is running by reference, any other container
	// is not found when it is inspected.
	running map[string]bool
	// createdAt is the creation time returned when inspecting a container.
	createdAt string
	onList    func()
	filters   string
	all       string
	removed   []string
}

func (f *fakeDocker) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	switch {
	case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/containers/json"):
		f.filters = r.URL.Query().Get("filters")
		f.all = r.URL.Query().Get("all")
		if f.listStatus != 0 {
			w.WriteHeader(f.listStatus)
			_, _ = w.Write([]byte(`{"message":"failed"}`))
			return
		}
		_ = json.NewEncoder(w).Encode(f.containers)
		if f.onList != nil {
			f.onList()
		}
	case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/json"):
		parts := strings.Split(r.URL.Path, "/")
		ref := parts[len(parts)-2]
		running, ok := f.running[ref]
		if !ok {
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"message":"not found"}`))
			return
		}
		_ = json.NewEncoder(w).Encode(container.InspectResponse{ID: ref, Created: f.createdAt, State: &container.State{Running: running}})
	case r.Method == http.MethodDelete:
		ref := r.URL.Path[strings.LastIndex(r.URL.Path, "/")+1:]
		f.removed = append(f.removed, ref)
		status, ok := f.removeStatus[ref]
		if !ok {
			status = http.StatusNotFound
		}
		w.WriteHeader(status)
		if status >= 400 {
			_, _ = w.Write([]byte(`{"message":"failed"}`))
		}
	default:
		w.WriteHeader(http.StatusNotImplemented)
	}
}

func newFakeEnvironment(t *testing.T, f *fakeDocker) *Environment {
	t.Helper()
	srv := httptest.NewServer(f)
	t.Cleanup(srv.Close)

	cli, err := client.New(
		client.WithHost("tcp://"+srv.Listener.Addr().String()),
		client.WithAPIVersion("1.44"),
	)
	require.NoError(t, err)
	return &Environment{Id: testUuid, client: cli, meta: &Metadata{}}
}

func TestContainerRef(t *testing.T) {
	t.Run("uses the labeled container", func(t *testing.T) {
		f := &fakeDocker{containers: []container.Summary{{ID: "abc", State: container.StateExited}}}
		ref, err := newFakeEnvironment(t, f).containerRef(context.Background())
		require.NoError(t, err)
		require.Equal(t, "abc", ref)
		require.Equal(t, "1", f.all, "stopped containers must be included")
		require.Contains(t, f.filters, ServerUuidLabel+"="+testUuid)
	})

	t.Run("prefers a running container", func(t *testing.T) {
		f := &fakeDocker{containers: []container.Summary{
			{ID: "old", State: container.StateExited},
			{ID: "live", State: container.StateRunning},
		}}
		ref, err := newFakeEnvironment(t, f).containerRef(context.Background())
		require.NoError(t, err)
		require.Equal(t, "live", ref)
	})

	t.Run("prefers a running container without a label", func(t *testing.T) {
		f := &fakeDocker{
			containers: []container.Summary{{ID: "old", State: container.StateExited}},
			running:    map[string]bool{testUuid: true},
		}
		ref, err := newFakeEnvironment(t, f).containerRef(context.Background())
		require.NoError(t, err)
		require.Equal(t, testUuid, ref)
	})

	t.Run("uses the container created last when none are running", func(t *testing.T) {
		for createdAt, expected := range map[string]string{
			"2026-12-28T12:00:01.5Z": testUuid,
			"2026-12-28T11:59:59.5Z": "labeled",
			"":                       "labeled",
		} {
			f := &fakeDocker{
				containers: []container.Summary{
					{ID: "older", State: container.StateExited, Created: time.Date(2026, 12, 27, 12, 0, 0, 0, time.UTC).Unix()},
					{ID: "labeled", State: container.StateExited, Created: time.Date(2026, 12, 28, 12, 0, 0, 0, time.UTC).Unix()},
				},
				running:   map[string]bool{testUuid: false},
				createdAt: createdAt,
			}
			ref, err := newFakeEnvironment(t, f).containerRef(context.Background())
			require.NoError(t, err)
			require.Equal(t, expected, ref, createdAt)
		}
	})

	t.Run("falls back to the uuid", func(t *testing.T) {
		ref, err := newFakeEnvironment(t, &fakeDocker{}).containerRef(context.Background())
		require.NoError(t, err)
		require.Equal(t, testUuid, ref)
	})

	t.Run("returns lookup errors", func(t *testing.T) {
		f := &fakeDocker{listStatus: http.StatusInternalServerError}
		_, err := newFakeEnvironment(t, f).containerRef(context.Background())
		require.Error(t, err)
	})
}

// TestContainerInspectReplaced checks that a container that is replaced between
// looking it up and inspecting it is not reported as missing.
func TestContainerInspectReplaced(t *testing.T) {
	config.Set(&config.Configuration{AuthenticationToken: "test"})

	f := &fakeDocker{
		containers: []container.Summary{{ID: "old", State: container.StateRunning}},
		running:    map[string]bool{"new": true},
	}
	f.onList = func() {
		f.containers = []container.Summary{{ID: "new", State: container.StateRunning}}
	}

	running, err := newFakeEnvironment(t, f).IsRunning(context.Background())
	require.NoError(t, err)
	require.True(t, running)
}

// TestDestroyLookupFailure checks that a server keeps its state when its
// containers cannot be looked up, since none of them are removed.
func TestDestroyLookupFailure(t *testing.T) {
	f := &fakeDocker{listStatus: http.StatusInternalServerError}
	e := newFakeEnvironment(t, f)
	e.st = system.NewAtomicString(environment.ProcessRunningState)
	e.emitter = events.NewBus()

	require.Error(t, e.Destroy())
	require.Equal(t, environment.ProcessRunningState, e.State())
	require.Empty(t, f.removed)
}

func removeAll(e *Environment) error {
	refs, err := e.containerRefs(context.Background())
	if err != nil {
		return err
	}
	return e.removeContainers(context.Background(), refs, client.ContainerRemoveOptions{})
}

func TestRemoveContainers(t *testing.T) {
	t.Run("removes labeled and uuid named containers", func(t *testing.T) {
		f := &fakeDocker{
			containers:   []container.Summary{{ID: "abc"}, {ID: "def"}},
			removeStatus: map[string]int{"abc": 204, "def": 204, testUuid: 204},
		}
		err := removeAll(newFakeEnvironment(t, f))
		require.NoError(t, err)
		require.Equal(t, []string{"abc", "def", testUuid}, f.removed)
	})

	t.Run("ignores missing containers", func(t *testing.T) {
		f := &fakeDocker{}
		err := removeAll(newFakeEnvironment(t, f))
		require.NoError(t, err)
	})

	t.Run("returns other errors", func(t *testing.T) {
		f := &fakeDocker{
			containers:   []container.Summary{{ID: "abc"}},
			removeStatus: map[string]int{"abc": http.StatusConflict},
		}
		err := removeAll(newFakeEnvironment(t, f))
		require.Error(t, err)
		require.Equal(t, []string{"abc", testUuid}, f.removed)
	})
}
