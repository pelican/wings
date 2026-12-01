//go:build unix

package system

import (
	"net/netip"
	"strings"
	"testing"

	"github.com/moby/moby/api/types/network"
	"github.com/stretchr/testify/require"
)

func boolp(v bool) *bool { return &v }

func TestDockerNetworkCreateValidate(t *testing.T) {
	t.Run("fills in the defaults", func(t *testing.T) {
		req := &DockerNetworkCreate{Name: "foobar"}

		require.NoError(t, req.Validate())

		require.Equal(t, "bridge", req.Driver)
		require.True(t, req.IPv4Enabled())
		require.False(t, req.IPv6Enabled())
	})

	t.Run("accepts a full request", func(t *testing.T) {
		req := &DockerNetworkCreate{
			Name:        "foobar",
			Driver:      "bridge",
			EnableIPv6:  boolp(true),
			IPv4Range:   "10.27.0.0/24",
			IPv4Gateway: "10.27.0.1",
			IPv6Range:   "fd00:27::/64",
			IPv6Gateway: "fd00:27::1",
			Internal:    true,
			Options:     map[string]string{"com.docker.network.driver.mtu": "1400"},
		}

		require.NoError(t, req.Validate())
	})

	t.Run("trims surrounding whitespace", func(t *testing.T) {
		req := &DockerNetworkCreate{
			Name:        "  foobar  ",
			IPv4Range:   " 10.27.0.0/24 ",
			IPv4Gateway: " 10.27.0.1 ",
		}

		require.NoError(t, req.Validate())
		require.Equal(t, "foobar", req.Name)
		require.Equal(t, "10.27.0.0/24", req.IPv4Range)
		require.Equal(t, "10.27.0.1", req.IPv4Gateway)
	})

	t.Run("treats a whitespace-only address as unset", func(t *testing.T) {
		// Creation reads the stored fields, so they have to be trimmed rather
		// than only checked on trimmed copies.
		req := &DockerNetworkCreate{Name: "foobar", IPv4Range: " ", IPv4Gateway: " "}

		require.NoError(t, req.Validate())
		require.Empty(t, req.IPv4Range)
		require.Empty(t, req.IPv4Gateway)
	})

	tests := []struct {
		name string
		req  DockerNetworkCreate
		want string
	}{
		{name: "no name", req: DockerNetworkCreate{}, want: "invalid network name"},
		{name: "name with a space", req: DockerNetworkCreate{Name: "foo bar"}, want: "invalid network name"},
		{name: "name with a slash", req: DockerNetworkCreate{Name: "foo/bar"}, want: "invalid network name"},
		{name: "name starting with punctuation", req: DockerNetworkCreate{Name: ".foobar"}, want: "invalid network name"},
		{
			name: "name that is too long",
			req:  DockerNetworkCreate{Name: strings.Repeat("a", maxNetworkNameLength+1)},
			want: "invalid network name",
		},
		{name: "driver with a space", req: DockerNetworkCreate{Name: "foobar", Driver: "br idge"}, want: "invalid network driver"},
		{
			name: "gateway without a range",
			req:  DockerNetworkCreate{Name: "foobar", IPv4Gateway: "10.27.0.1"},
			want: "ipv4_gateway requires ipv4_range",
		},
		{
			name: "range while the family is disabled",
			req:  DockerNetworkCreate{Name: "foobar", EnableIPv6: boolp(false), IPv6Range: "fd00:27::/64"},
			want: "ipv6 is disabled",
		},
		{
			name: "malformed range",
			req:  DockerNetworkCreate{Name: "foobar", IPv4Range: "10.27.0.0"},
			want: "invalid ipv4_range",
		},
		{
			name: "range of the wrong family",
			req:  DockerNetworkCreate{Name: "foobar", IPv4Range: "fd00:27::/64"},
			want: "is not ipv4",
		},
		{
			name: "malformed gateway",
			req:  DockerNetworkCreate{Name: "foobar", IPv4Range: "10.27.0.0/24", IPv4Gateway: "10.27.0.999"},
			want: "invalid ipv4_gateway",
		},
		{
			name: "gateway of the wrong family",
			req:  DockerNetworkCreate{Name: "foobar", IPv4Range: "10.27.0.0/24", IPv4Gateway: "fd00:27::1"},
			want: "is not ipv4",
		},
		{
			name: "gateway outside the range",
			req:  DockerNetworkCreate{Name: "foobar", IPv4Range: "10.27.0.0/24", IPv4Gateway: "10.28.0.1"},
			want: "is outside ipv4_range",
		},
		{
			name: "too many options",
			req: DockerNetworkCreate{Name: "foobar", Options: func() map[string]string {
				out := make(map[string]string, maxNetworkOptions+1)
				for i := 0; i <= maxNetworkOptions; i++ {
					out[string(rune('a'+i))] = "value"
				}
				return out
			}()},
			want: "network options",
		},
		{
			name: "oversized option",
			req: DockerNetworkCreate{Name: "foobar", Options: map[string]string{
				"com.docker.network.driver.mtu": strings.Repeat("1", maxNetworkOptionSize+1),
			}},
			want: "invalid network option",
		},
		{
			name: "empty option key",
			req:  DockerNetworkCreate{Name: "foobar", Options: map[string]string{" ": "value"}},
			want: "invalid network option",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			require.ErrorContains(t, tc.req.Validate(), tc.want)
		})
	}
}

func TestDockerNetworkCreateEnabled(t *testing.T) {
	require.True(t, (&DockerNetworkCreate{}).IPv4Enabled())
	require.True(t, (&DockerNetworkCreate{EnableIPv4: boolp(true)}).IPv4Enabled())
	require.False(t, (&DockerNetworkCreate{EnableIPv4: boolp(false)}).IPv4Enabled())

	require.False(t, (&DockerNetworkCreate{}).IPv6Enabled())
	require.True(t, (&DockerNetworkCreate{EnableIPv6: boolp(true)}).IPv6Enabled())
}

func TestDockerNetworkInfo(t *testing.T) {
	nw := &network.Network{
		ID:         "abc",
		Name:       "foobar",
		EnableIPv6: true,
		IPAM: network.IPAM{Config: []network.IPAMConfig{{
			Subnet:  netip.MustParsePrefix("fd00:27::/64"),
			Gateway: netip.MustParseAddr("fd00:27::1"),
		}}},
	}

	t.Run("reports the addresses of the network", func(t *testing.T) {
		got := dockerNetworkInfo(nw, true)

		require.Equal(t, "abc", got.ID)
		require.Equal(t, "foobar", got.Name)
		require.Equal(t, "fd00:27::/64", got.IPv6Range)
		require.Equal(t, "fd00:27::1", got.IPv6Gateway)
		require.True(t, got.IPv6Enabled)
	})

	t.Run("reports the IPv4 state the daemon gave", func(t *testing.T) {
		// A network without the flag on a daemon that can set it has IPv4 off.
		require.False(t, dockerNetworkInfo(nw, true).IPv4Enabled)

		nw.EnableIPv4 = true
		require.True(t, dockerNetworkInfo(nw, true).IPv4Enabled)
	})

	t.Run("assumes IPv4 when the daemon cannot report it", func(t *testing.T) {
		// Before API 1.48 the field is absent, and every network has IPv4.
		require.True(t, dockerNetworkInfo(nw, false).IPv4Enabled)
	})
}
