package docker

import (
	"net/netip"
	"testing"

	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/network"
	"github.com/stretchr/testify/require"
)

func TestPrimaryEndpointKey(t *testing.T) {
	tests := []struct {
		mode container.NetworkMode
		want string
	}{
		{mode: "pelican_nw", want: "pelican_nw"},
		{mode: "ip-10-0-0-5", want: "ip-10-0-0-5"},
		{mode: "bridge", want: "bridge"},
		// Docker replaces an empty mode with the default network.
		{mode: "", want: "default"},
		// These are not networks, so they cannot be listed as an endpoint.
		{mode: "host", want: ""},
		{mode: "none", want: ""},
		{mode: "container:abc123", want: ""},
	}

	for _, tc := range tests {
		t.Run(string(tc.mode), func(t *testing.T) {
			require.Equal(t, tc.want, primaryEndpointKey(tc.mode))
		})
	}
}

func TestAddPrimaryNetwork(t *testing.T) {
	t.Run("adds an endpoint for a user-defined network", func(t *testing.T) {
		cfg := &network.NetworkingConfig{}

		addPrimaryNetwork(cfg, "pelican_nw", false)

		require.Equal(t, map[string]*network.EndpointSettings{
			"pelican_nw": {},
		}, cfg.EndpointsConfig)
	})

	t.Run("gives the primary network the highest gateway priority", func(t *testing.T) {
		cfg := &network.NetworkingConfig{}

		addPrimaryNetwork(cfg, "ip-10-0-0-5", true)

		require.Equal(t, 1, cfg.EndpointsConfig["ip-10-0-0-5"].GwPriority)
	})

	t.Run("keeps an existing endpoint and only adds the priority", func(t *testing.T) {
		// The macvlan endpoint carries the server's static IP, so it must not
		// be replaced by an empty one.
		ip := netip.MustParseAddr("10.0.0.42")
		want := &network.EndpointSettings{
			IPAMConfig: &network.EndpointIPAMConfig{IPv4Address: ip},
			IPAddress:  ip,
		}
		cfg := &network.NetworkingConfig{
			EndpointsConfig: map[string]*network.EndpointSettings{"pelican_nw": want},
		}

		addPrimaryNetwork(cfg, "pelican_nw", true)

		require.Same(t, want, cfg.EndpointsConfig["pelican_nw"])
		require.Equal(t, 1, want.GwPriority)
		require.Equal(t, ip, want.IPAddress)
		require.Len(t, cfg.EndpointsConfig, 1)
	})

	t.Run("adds the primary network next to other networks", func(t *testing.T) {
		// The outgoing IP network is the primary network when it is forced, so
		// it has to be added next to the extra ones rather than replacing them.
		cfg := &network.NetworkingConfig{
			EndpointsConfig: map[string]*network.EndpointSettings{
				"foobar": {},
			},
		}

		addPrimaryNetwork(cfg, "ip-10-0-0-5", true)

		require.Equal(t, map[string]*network.EndpointSettings{
			"ip-10-0-0-5": {GwPriority: 1},
			"foobar":      {},
		}, cfg.EndpointsConfig)
	})

	for _, mode := range []container.NetworkMode{"host", "none", "container:abc123"} {
		t.Run("does nothing for "+string(mode), func(t *testing.T) {
			// A container sharing the host or another namespace cannot be
			// attached to anything else.
			cfg := &network.NetworkingConfig{}
			addPrimaryNetwork(cfg, mode, true)
			require.Empty(t, cfg.EndpointsConfig)
		})
	}
}
