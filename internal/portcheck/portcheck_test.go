package portcheck

import (
	"net/netip"
	"testing"

	"github.com/moby/moby/api/types/network"
	"github.com/stretchr/testify/require"

	"github.com/pelican/wings/config"
)

func TestPortBindings(t *testing.T) {
	cfg, err := config.NewAtPath("")
	require.NoError(t, err)
	cfg.Token.Token = "token"
	cfg.Docker.Network.Interface = "172.18.0.1"
	config.Set(cfg)

	bindings, err := portBindings([]Port{
		{IP: "0.0.0.0", Port: 25565, Protocol: "tcp"},
		{IP: "0.0.0.0", Port: 25565, Protocol: "udp"},
		{IP: "127.0.0.1", Port: 2456, Protocol: "udp"},
	})
	require.NoError(t, err)

	binding := func(ip, port string) []network.PortBinding {
		return []network.PortBinding{{HostIP: netip.MustParseAddr(ip), HostPort: port}}
	}
	require.Equal(t, network.PortMap{
		network.MustParsePort("25565/tcp"): binding("0.0.0.0", "25565"),
		network.MustParsePort("25565/udp"): binding("0.0.0.0", "25565"),
		// Only the protocol that was asked for, on the interface servers use.
		network.MustParsePort("2456/udp"): binding("172.18.0.1", "2456"),
	}, bindings)
}

func TestReleaseEndsChecksOnThePorts(t *testing.T) {
	add := func(id string, port int, ready bool) {
		checks[id] = &Check{ID: id, Ports: []Result{{Port: Port{Port: port, Protocol: "tcp"}, Ready: ready}}}
	}
	add("same", 25565, true)
	add("other", 25566, true)
	add("unavailable", 25565, false)

	Release([]int{25565})

	require.False(t, Stop("same"))
	require.True(t, Stop("other"))
	require.True(t, Stop("unavailable"))
	require.False(t, Stop("other"))
}
