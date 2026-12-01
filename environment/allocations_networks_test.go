package environment

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"testing"

	"github.com/moby/moby/api/types/network"
	"github.com/moby/moby/client"
	"github.com/stretchr/testify/require"
)

// networkStubClient returns a Docker client for API 1.50 backed by a stub API
// that only implements GET /networks/{name}, serving the given networks and
// recording the inspected names. Anything else is answered with 404.
func networkStubClient(t *testing.T, networks map[string]network.Inspect) (*client.Client, *[]string) {
	t.Helper()
	return networkStubClientAt(t, "1.50", networks)
}

// networkStubClientAt is networkStubClient for a specific API version, so the
// version-dependent behaviour can be exercised.
func networkStubClientAt(t *testing.T, apiVersion string, networks map[string]network.Inspect) (*client.Client, *[]string) {
	t.Helper()

	var inspected []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path := strings.TrimPrefix(r.URL.Path, "/v"+apiVersion)
		name, ok := strings.CutPrefix(path, "/networks/")
		if r.Method != http.MethodGet || !ok {
			w.WriteHeader(http.StatusNotFound)
			return
		}

		inspected = append(inspected, name)
		nw, ok := networks[name]
		if !ok {
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"message":"network ` + name + ` not found"}`))
			return
		}

		w.Header().Set("Content-Type", "application/json")
		require.NoError(t, json.NewEncoder(w).Encode(nw))
	}))
	t.Cleanup(srv.Close)

	c, err := client.New(
		client.WithHost("tcp://"+srv.Listener.Addr().String()),
		client.WithAPIVersion(apiVersion),
	)
	require.NoError(t, err)
	t.Cleanup(func() { _ = c.Close() })

	return c, &inspected
}

// v4Network and v6Network return network inspect payloads with a single subnet
// and gateway for the given family.
func v4Network(name, subnet, gateway string) network.Inspect {
	return network.Inspect{Network: network.Network{
		Name:       name,
		EnableIPv4: true,
		IPAM: network.IPAM{Config: []network.IPAMConfig{{
			Subnet:  netip.MustParsePrefix(subnet),
			Gateway: netip.MustParseAddr(gateway),
		}}},
	}}
}

func TestApplyNetworks(t *testing.T) {
	t.Run("adds a static IPv4 address and its gateway", func(t *testing.T) {
		c, inspected := networkStubClient(t, map[string]network.Inspect{
			"foobar": v4Network("foobar", "10.27.0.0/24", "10.27.0.1"),
		})
		a := &Allocations{AdditionalNetworks: map[string]AdditionalNetwork{
			"foobar": {IPv4Address: "10.27.0.42"},
		}}
		cfg := &network.NetworkingConfig{}

		require.NoError(t, a.ApplyNetworks(context.Background(), cfg, c))

		require.Equal(t, []string{"foobar"}, *inspected, "the network name is looked up as given")
		require.Equal(t, map[string]*network.EndpointSettings{
			"foobar": {
				IPAMConfig: &network.EndpointIPAMConfig{IPv4Address: netip.MustParseAddr("10.27.0.42")},
				IPAddress:  netip.MustParseAddr("10.27.0.42"),
				Gateway:    netip.MustParseAddr("10.27.0.1"),
			},
		}, cfg.EndpointsConfig)
	})

	t.Run("adds a static IPv6 address and its gateway", func(t *testing.T) {
		c, _ := networkStubClient(t, map[string]network.Inspect{
			"foobar": {Network: network.Network{
				Name:       "foobar",
				EnableIPv6: true,
				IPAM: network.IPAM{Config: []network.IPAMConfig{{
					Subnet:  netip.MustParsePrefix("fd00:27::/64"),
					Gateway: netip.MustParseAddr("fd00:27::1"),
				}}},
			}},
		})
		a := &Allocations{AdditionalNetworks: map[string]AdditionalNetwork{
			"foobar": {IPv6Address: "fd00:27::42"},
		}}
		cfg := &network.NetworkingConfig{}

		require.NoError(t, a.ApplyNetworks(context.Background(), cfg, c))

		require.Equal(t, map[string]*network.EndpointSettings{
			"foobar": {
				IPAMConfig:        &network.EndpointIPAMConfig{IPv6Address: netip.MustParseAddr("fd00:27::42")},
				GlobalIPv6Address: netip.MustParseAddr("fd00:27::42"),
				IPv6Gateway:       netip.MustParseAddr("fd00:27::1"),
				// The IPv6 gateway must not land in the IPv4 gateway field.
				Gateway: netip.Addr{},
			},
		}, cfg.EndpointsConfig)
	})

	t.Run("sets both gateways and addresses on a dual stack network", func(t *testing.T) {
		c, _ := networkStubClient(t, map[string]network.Inspect{
			"foobar": {Network: network.Network{
				Name:       "foobar",
				EnableIPv4: true,
				EnableIPv6: true,
				IPAM: network.IPAM{Config: []network.IPAMConfig{
					{
						Subnet:  netip.MustParsePrefix("fd00:27::/64"),
						Gateway: netip.MustParseAddr("fd00:27::1"),
					},
					{
						Subnet:  netip.MustParsePrefix("10.27.0.0/24"),
						Gateway: netip.MustParseAddr("10.27.0.1"),
					},
				}},
			}},
		})
		a := &Allocations{AdditionalNetworks: map[string]AdditionalNetwork{
			"foobar": {IPv4Address: "10.27.0.42", IPv6Address: "fd00:27::42"},
		}}
		cfg := &network.NetworkingConfig{}

		require.NoError(t, a.ApplyNetworks(context.Background(), cfg, c))

		endpoint := cfg.EndpointsConfig["foobar"]
		require.NotNil(t, endpoint)
		require.Equal(t, netip.MustParseAddr("10.27.0.1"), endpoint.Gateway)
		require.Equal(t, netip.MustParseAddr("fd00:27::1"), endpoint.IPv6Gateway)
		require.Equal(t, netip.MustParseAddr("10.27.0.42"), endpoint.IPAMConfig.IPv4Address)
		require.Equal(t, netip.MustParseAddr("fd00:27::42"), endpoint.IPAMConfig.IPv6Address)
	})

	t.Run("uses the first gateway of each family", func(t *testing.T) {
		c, _ := networkStubClient(t, map[string]network.Inspect{
			"foobar": {Network: network.Network{
				Name:       "foobar",
				EnableIPv4: true,
				IPAM: network.IPAM{Config: []network.IPAMConfig{
					{
						Subnet:  netip.MustParsePrefix("10.27.0.0/24"),
						Gateway: netip.MustParseAddr("10.27.0.1"),
					},
					{
						Subnet:  netip.MustParsePrefix("10.28.0.0/24"),
						Gateway: netip.MustParseAddr("10.28.0.1"),
					},
				}},
			}},
		})
		a := &Allocations{AdditionalNetworks: map[string]AdditionalNetwork{
			"foobar": {},
		}}
		cfg := &network.NetworkingConfig{}

		require.NoError(t, a.ApplyNetworks(context.Background(), cfg, c))

		require.Equal(t, netip.MustParseAddr("10.27.0.1"), cfg.EndpointsConfig["foobar"].Gateway)
	})

	t.Run("leaves an endpoint of another network alone", func(t *testing.T) {
		c, _ := networkStubClient(t, map[string]network.Inspect{
			"foobar": v4Network("foobar", "10.27.0.0/24", "10.27.0.1"),
		})
		a := &Allocations{
			AdditionalNetworks: map[string]AdditionalNetwork{
				"foobar": {IPv4Address: "10.27.0.42"},
			},
		}
		existing := &network.EndpointSettings{
			IPAMConfig: &network.EndpointIPAMConfig{IPv4Address: netip.MustParseAddr("10.27.0.7")},
		}
		cfg := &network.NetworkingConfig{
			EndpointsConfig: map[string]*network.EndpointSettings{
				"pelican_nw": existing,
			},
		}

		require.NoError(t, a.ApplyNetworks(context.Background(), cfg, c))

		require.Same(t, existing, cfg.EndpointsConfig["pelican_nw"])
		require.Contains(t, cfg.EndpointsConfig, "foobar")
		require.Len(t, cfg.EndpointsConfig, 2)
	})

	t.Run("configures a static address on the default network", func(t *testing.T) {
		// The default network is already in the config as an empty endpoint, so
		// the address has to be set on it rather than on a second entry.
		c, _ := networkStubClient(t, map[string]network.Inspect{
			"pelican_nw": v4Network("pelican_nw", "10.27.0.0/24", "10.27.0.1"),
		})
		a := &Allocations{AdditionalNetworks: map[string]AdditionalNetwork{
			"pelican_nw": {IPv4Address: "10.27.0.42"},
		}}
		cfg := &network.NetworkingConfig{
			EndpointsConfig: map[string]*network.EndpointSettings{
				"pelican_nw": {},
			},
		}

		require.NoError(t, a.ApplyNetworks(context.Background(), cfg, c))

		require.Len(t, cfg.EndpointsConfig, 1)
		require.Equal(t, &network.EndpointSettings{
			IPAMConfig: &network.EndpointIPAMConfig{IPv4Address: netip.MustParseAddr("10.27.0.42")},
			IPAddress:  netip.MustParseAddr("10.27.0.42"),
			Gateway:    netip.MustParseAddr("10.27.0.1"),
		}, cfg.EndpointsConfig["pelican_nw"])
	})

	t.Run("keeps the address of an existing endpoint", func(t *testing.T) {
		// Listing a network only to attach to it, for example to give the
		// macvlan endpoint the gateway, must not drop its static address.
		c, _ := networkStubClient(t, map[string]network.Inspect{
			"pelican_nw": v4Network("pelican_nw", "10.27.0.0/24", "10.27.0.1"),
		})
		a := &Allocations{AdditionalNetworks: map[string]AdditionalNetwork{
			"pelican_nw": {},
		}}
		ip := netip.MustParseAddr("10.27.0.7")
		cfg := &network.NetworkingConfig{
			EndpointsConfig: map[string]*network.EndpointSettings{
				"pelican_nw": {IPAMConfig: &network.EndpointIPAMConfig{IPv4Address: ip}, IPAddress: ip},
			},
		}

		require.NoError(t, a.ApplyNetworks(context.Background(), cfg, c))

		require.Equal(t, ip, cfg.EndpointsConfig["pelican_nw"].IPAddress)
		require.Equal(t, ip, cfg.EndpointsConfig["pelican_nw"].IPAMConfig.IPv4Address)
		require.Equal(t, netip.MustParseAddr("10.27.0.1"), cfg.EndpointsConfig["pelican_nw"].Gateway)
	})

	t.Run("skips an address the network has disabled", func(t *testing.T) {
		c, _ := networkStubClient(t, map[string]network.Inspect{
			"foobar": v4Network("foobar", "10.27.0.0/24", "10.27.0.1"),
		})
		a := &Allocations{AdditionalNetworks: map[string]AdditionalNetwork{
			// A leftover IPv6 entry on an IPv4-only network must not fail or be set.
			"foobar": {IPv4Address: "10.27.0.42", IPv6Address: "fd00:27::42"},
		}}
		cfg := &network.NetworkingConfig{}

		require.NoError(t, a.ApplyNetworks(context.Background(), cfg, c))

		require.Equal(t, netip.Addr{}, cfg.EndpointsConfig["foobar"].GlobalIPv6Address)
		require.Equal(t, netip.Addr{}, cfg.EndpointsConfig["foobar"].IPv6Gateway)
	})

	t.Run("skips an IPv4 address on a network that has IPv4 disabled", func(t *testing.T) {
		c, _ := networkStubClient(t, map[string]network.Inspect{
			"foobar": {Network: network.Network{
				Name:       "foobar",
				EnableIPv6: true,
				IPAM: network.IPAM{Config: []network.IPAMConfig{{
					Subnet:  netip.MustParsePrefix("fd00:27::/64"),
					Gateway: netip.MustParseAddr("fd00:27::1"),
				}}},
			}},
		})
		a := &Allocations{AdditionalNetworks: map[string]AdditionalNetwork{
			"foobar": {IPv4Address: "10.27.0.42", IPv6Address: "fd00:27::42"},
		}}
		cfg := &network.NetworkingConfig{}

		require.NoError(t, a.ApplyNetworks(context.Background(), cfg, c))

		endpoint := cfg.EndpointsConfig["foobar"]
		require.Equal(t, netip.Addr{}, endpoint.IPAddress)
		require.Equal(t, netip.Addr{}, endpoint.IPAMConfig.IPv4Address)
		require.Equal(t, netip.MustParseAddr("fd00:27::42"), endpoint.IPAMConfig.IPv6Address)
	})

	t.Run("applies an IPv4 address before API 1.48 where the flag is absent", func(t *testing.T) {
		// The daemon cannot report a disabled IPv4 stack, so a zero
		// EnableIPv4 must not drop the requested address.
		c, _ := networkStubClientAt(t, "1.47", map[string]network.Inspect{
			"foobar": {Network: network.Network{
				Name: "foobar",
				IPAM: network.IPAM{Config: []network.IPAMConfig{{
					Subnet:  netip.MustParsePrefix("10.27.0.0/24"),
					Gateway: netip.MustParseAddr("10.27.0.1"),
				}}},
			}},
		})
		a := &Allocations{AdditionalNetworks: map[string]AdditionalNetwork{
			"foobar": {IPv4Address: "10.27.0.42"},
		}}
		cfg := &network.NetworkingConfig{}

		require.NoError(t, a.ApplyNetworks(context.Background(), cfg, c))

		require.Equal(t, netip.MustParseAddr("10.27.0.42"), cfg.EndpointsConfig["foobar"].IPAddress)
		require.Equal(t, netip.MustParseAddr("10.27.0.42"), cfg.EndpointsConfig["foobar"].IPAMConfig.IPv4Address)
	})

	t.Run("attaches to a network without a static address", func(t *testing.T) {
		c, _ := networkStubClient(t, map[string]network.Inspect{
			"foobar": v4Network("foobar", "10.27.0.0/24", "10.27.0.1"),
		})
		a := &Allocations{AdditionalNetworks: map[string]AdditionalNetwork{
			"foobar": {},
		}}
		cfg := &network.NetworkingConfig{}

		require.NoError(t, a.ApplyNetworks(context.Background(), cfg, c))

		require.Equal(t, &network.EndpointSettings{
			IPAMConfig: &network.EndpointIPAMConfig{},
			Gateway:    netip.MustParseAddr("10.27.0.1"),
		}, cfg.EndpointsConfig["foobar"])
	})

	t.Run("reports an unknown network", func(t *testing.T) {
		c, _ := networkStubClient(t, nil)
		a := &Allocations{AdditionalNetworks: map[string]AdditionalNetwork{
			"missing-net": {},
		}}

		err := a.ApplyNetworks(context.Background(), &network.NetworkingConfig{}, c)

		require.ErrorContains(t, err, "missing-net")
	})

	t.Run("rejects a malformed IPv4 address", func(t *testing.T) {
		c, _ := networkStubClient(t, map[string]network.Inspect{
			"foobar": v4Network("foobar", "10.27.0.0/24", "10.27.0.1"),
		})
		a := &Allocations{AdditionalNetworks: map[string]AdditionalNetwork{
			"foobar": {IPv4Address: "10.27.0.999"},
		}}

		err := a.ApplyNetworks(context.Background(), &network.NetworkingConfig{}, c)

		require.ErrorContains(t, err, "10.27.0.999")
	})

	t.Run("reports the IPv6 address for a malformed IPv6 address", func(t *testing.T) {
		c, _ := networkStubClient(t, map[string]network.Inspect{
			"foobar": {Network: network.Network{
				Name:       "foobar",
				EnableIPv6: true,
			}},
		})
		a := &Allocations{AdditionalNetworks: map[string]AdditionalNetwork{
			"foobar": {IPv6Address: "fd00:27::zz"},
		}}

		err := a.ApplyNetworks(context.Background(), &network.NetworkingConfig{}, c)

		require.ErrorContains(t, err, "fd00:27::zz")
	})

	t.Run("does nothing without additional networks", func(t *testing.T) {
		c, inspected := networkStubClient(t, nil)
		cfg := &network.NetworkingConfig{}

		require.NoError(t, (&Allocations{}).ApplyNetworks(context.Background(), cfg, c))

		require.Empty(t, *inspected)
		require.Empty(t, cfg.EndpointsConfig)
	})
}
