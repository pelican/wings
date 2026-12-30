package portcheck

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/moby/moby/api/types/network"
	"github.com/stretchr/testify/require"

	"github.com/pelican/wings/config"
)

func configure(t *testing.T, change func(*config.Configuration)) {
	t.Helper()
	cfg, err := config.NewAtPath("")
	require.NoError(t, err)
	cfg.Token.Token = "token"
	cfg.Docker.Network.Interface = "172.18.0.1"
	change(cfg)
	config.Set(cfg)
}

func TestPortBinding(t *testing.T) {
	configure(t, func(*config.Configuration) {})
	for ip, expected := range map[string]string{
		"0.0.0.0":   "0.0.0.0",
		"192.0.2.1": "192.0.2.1",
		// The interface servers use.
		"127.0.0.1": "172.18.0.1",
	} {
		binding, ok, err := portBinding(Port{IP: ip, Port: 25565, Protocol: "udp"})
		require.NoError(t, err)
		require.True(t, ok)
		require.Equal(t, network.PortBinding{HostIP: netip.MustParseAddr(expected), HostPort: "25565"}, binding)
	}
}

func TestPortBindingThatIsNotPublished(t *testing.T) {
	configure(t, func(cfg *config.Configuration) { cfg.Docker.Network.ISPN = true })
	_, ok, err := portBinding(Port{IP: "127.0.0.1", Port: 25565, Protocol: "tcp"})
	require.NoError(t, err)
	require.False(t, ok)
}

func add(t *testing.T, id string, port int) (*Check, context.Context) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	c := &Check{ID: id, cancel: cancel}
	c.register([]Port{{Port: port, Protocol: "tcp"}})
	t.Cleanup(func() { c.end() })
	return c, ctx
}

func TestReserveEndsChecksOnThePorts(t *testing.T) {
	add(t, "same", 25565)
	add(t, "other", 25566)
	c, ctx := add(t, "unavailable", 25565)
	require.True(t, c.started(ctx, nil))

	Reserve([]int{25565})()

	require.False(t, Stop("same"))
	require.True(t, Stop("other"))
	require.True(t, Stop("unavailable"))
	require.False(t, Stop("other"))
}

func TestReserveEndsACheckThatIsStarting(t *testing.T) {
	c, ctx := add(t, "starting", 25565)
	Reserve([]int{25565})()
	require.Error(t, ctx.Err())
	require.False(t, c.started(ctx, []Port{{Port: 25565, Protocol: "tcp"}}))
}

func TestReservedPortsAreNotChecked(t *testing.T) {
	ports := []Port{{Port: 25565, Protocol: "tcp"}, {Port: 25566, Protocol: "tcp"}}
	first, second := Reserve([]int{25565}), Reserve([]int{25565})
	c := &Check{ID: "check", cancel: func() {}}
	defer c.end()

	require.Equal(t, ports[1:], c.register(ports))
	first()
	require.Equal(t, ports[1:], c.register(ports))
	second()
	require.Equal(t, ports, c.register(ports))
	require.Empty(t, reserved)
}

// failingRemovals is how often the stand-in for Docker fails to remove a container.
var failingRemovals atomic.Int32

// The client is only made once, so all the tests share the same stand-in.
func TestMain(m *testing.M) {
	docker := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Api-Version", "1.47")
		if r.Method == http.MethodDelete && failingRemovals.Add(-1) >= 0 {
			w.WriteHeader(http.StatusInternalServerError)
		}
	}))
	_ = os.Setenv("DOCKER_HOST", strings.Replace(docker.URL, "http", "tcp", 1))
	code := m.Run()
	docker.Close()
	os.Exit(code)
}

func TestContainersThatCannotBeRemovedAreTriedAgain(t *testing.T) {
	failingRemovals.Store(2)
	c, _ := add(t, "stuck", 25565)
	c.containers = []string{"container"}

	require.True(t, Stop("stuck"))
	require.Equal(t, []string{"container"}, c.containers)

	// It is over, but a server on the port waits until it is gone.
	Reserve([]int{25565})()
	require.Empty(t, c.containers)
	require.True(t, c.isRemoved())
	require.False(t, Stop("stuck"))
}

func TestPortsOfAStuckContainerStayInUse(t *testing.T) {
	failingRemovals.Store(0)
	c, ctx := add(t, "stuck", 25565)
	c.stuck = true
	require.True(t, c.started(ctx, nil))
	Reserve([]int{25565})()
	require.False(t, Stop("stuck"))
}
