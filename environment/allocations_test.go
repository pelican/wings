package environment

import (
	"encoding/json"
	"net/netip"
	"path/filepath"
	"testing"

	"github.com/moby/moby/api/types/network"
	"github.com/stretchr/testify/require"

	"github.com/pelican/wings/config"
)

func setDockerNetwork(t *testing.T, iface string, ispn bool) {
	t.Helper()

	cfg, err := config.NewAtPath(filepath.Join(t.TempDir(), "config.yml"))
	require.NoError(t, err)
	cfg.AuthenticationTokenId = "id"
	cfg.AuthenticationToken = "token"
	cfg.Docker.Network.Interface = iface
	cfg.Docker.Network.ISPN = ispn
	config.Set(cfg)
}

func TestDockerBindings(t *testing.T) {
	tcp := func(p uint16) network.Port {
		port, _ := network.PortFrom(p, network.TCP)
		return port
	}
	addr := netip.MustParseAddr

	tests := []struct {
		name      string
		iface     string
		ispn      bool
		mappings  map[string][]int
		wantErr   bool
		wantTCP   map[network.Port][]network.PortBinding
		wantPorts int
	}{
		{
			name:      "no allocations",
			iface:     "172.18.0.1",
			mappings:  nil,
			wantPorts: 0,
		},
		{
			name:      "no allocations with a malformed interface",
			iface:     "not-an-ip",
			mappings:  map[string][]int{},
			wantPorts: 0,
		},
		{
			name:     "loopback rewritten to the interface",
			iface:    "172.18.0.1",
			mappings: map[string][]int{"127.0.0.1": {25565}},
			wantTCP: map[network.Port][]network.PortBinding{
				tcp(25565): {{HostIP: addr("172.18.0.1"), HostPort: "25565"}},
			},
			wantPorts: 2,
		},
		{
			name:     "empty interface binds loopback on all interfaces",
			iface:    "",
			mappings: map[string][]int{"127.0.0.1": {25565}},
			wantTCP: map[network.Port][]network.PortBinding{
				tcp(25565): {{HostPort: "25565"}},
			},
			wantPorts: 2,
		},
		{
			name:     "malformed interface rejects loopback allocations",
			iface:    "not-an-ip",
			mappings: map[string][]int{"127.0.0.1": {25565}},
			wantErr:  true,
		},
		{
			name:     "malformed interface leaves public allocations alone",
			iface:    "not-an-ip",
			mappings: map[string][]int{"10.0.0.5": {25565}},
			wantTCP: map[network.Port][]network.PortBinding{
				tcp(25565): {{HostIP: addr("10.0.0.5"), HostPort: "25565"}},
			},
			wantPorts: 2,
		},
		{
			// The port must be removed, not left with an empty binding list,
			// which Docker would publish on a random host port.
			name:      "ISPN removes a loopback-only port",
			iface:     "not-an-ip",
			ispn:      true,
			mappings:  map[string][]int{"127.0.0.1": {25565}},
			wantPorts: 0,
		},
		{
			name:      "ISPN drops every loopback binding on a port",
			iface:     "172.18.0.1",
			ispn:      true,
			mappings:  map[string][]int{"127.0.0.1": {25565, 25565}},
			wantPorts: 0,
		},
		{
			name:     "ISPN keeps a port that still has a public binding",
			iface:    "172.18.0.1",
			ispn:     true,
			mappings: map[string][]int{"127.0.0.1": {25565}, "10.0.0.5": {25565}},
			wantTCP: map[network.Port][]network.PortBinding{
				tcp(25565): {{HostIP: addr("10.0.0.5"), HostPort: "25565"}},
			},
			wantPorts: 2,
		},
		{
			name:     "every loopback binding on a port is rewritten",
			iface:    "172.18.0.1",
			mappings: map[string][]int{"127.0.0.1": {25565, 25565}},
			wantTCP: map[network.Port][]network.PortBinding{
				tcp(25565): {
					{HostIP: addr("172.18.0.1"), HostPort: "25565"},
					{HostIP: addr("172.18.0.1"), HostPort: "25565"},
				},
			},
			wantPorts: 2,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			setDockerNetwork(t, tc.iface, tc.ispn)
			a := &Allocations{Mappings: tc.mappings}

			got, err := a.DockerBindings()
			if tc.wantErr {
				require.Error(t, err)
				require.Nil(t, got)
				return
			}
			require.NoError(t, err)
			require.Len(t, got, tc.wantPorts)
			for port, want := range tc.wantTCP {
				require.Equal(t, want, got[port])
			}
		})
	}
}

func bindingPorts(t *testing.T, m network.PortMap) map[string]int {
	t.Helper()
	out := map[string]int{}
	for p, b := range m {
		out[p.String()] = len(b)
	}
	return out
}

func TestAllocationsBindings(t *testing.T) {
	cases := []struct {
		name string
		in   Allocations
		want map[string]int
	}{
		{
			name: "no protocols defaults to tcp and udp",
			in:   Allocations{Mappings: map[string][]int{"0.0.0.0": {25565}}},
			want: map[string]int{"25565/tcp": 1, "25565/udp": 1},
		},
		{
			name: "tcp only",
			in: Allocations{
				Mappings:  map[string][]int{"0.0.0.0": {25565}},
				Protocols: map[string]map[int]string{"0.0.0.0": {25565: ProtocolTCP}},
			},
			want: map[string]int{"25565/tcp": 1},
		},
		{
			name: "udp only",
			in: Allocations{
				Mappings:  map[string][]int{"0.0.0.0": {19132}},
				Protocols: map[string]map[int]string{"0.0.0.0": {19132: ProtocolUDP}},
			},
			want: map[string]int{"19132/udp": 1},
		},
		{
			name: "explicit both",
			in: Allocations{
				Mappings:  map[string][]int{"0.0.0.0": {7777}},
				Protocols: map[string]map[int]string{"0.0.0.0": {7777: ProtocolBoth}},
			},
			want: map[string]int{"7777/tcp": 1, "7777/udp": 1},
		},
		{
			name: "protocol is matched case-insensitively",
			in: Allocations{
				Mappings:  map[string][]int{"0.0.0.0": {7777}},
				Protocols: map[string]map[int]string{"0.0.0.0": {7777: "TCP"}},
			},
			want: map[string]int{"7777/tcp": 1},
		},
		{
			name: "unknown protocol falls back to tcp and udp",
			in: Allocations{
				Mappings:  map[string][]int{"0.0.0.0": {7777}},
				Protocols: map[string]map[int]string{"0.0.0.0": {7777: "sctp"}},
			},
			want: map[string]int{"7777/tcp": 1, "7777/udp": 1},
		},
		{
			name: "protocol only applies to its own ip and port",
			in: Allocations{
				Mappings: map[string][]int{
					"1.1.1.1": {8000, 8001},
					"2.2.2.2": {8000},
				},
				Protocols: map[string]map[int]string{"1.1.1.1": {8000: ProtocolUDP}},
			},
			want: map[string]int{
				"8000/udp": 2, // 1.1.1.1 (udp only) and 2.2.2.2 (default: both)
				"8000/tcp": 1, // 2.2.2.2 only
				"8001/tcp": 1,
				"8001/udp": 1,
			},
		},
		{
			name: "same port on two ips accumulates bindings",
			in: Allocations{
				Mappings: map[string][]int{
					"1.1.1.1": {8000},
					"2.2.2.2": {8000},
				},
				Protocols: map[string]map[int]string{
					"1.1.1.1": {8000: ProtocolTCP},
					"2.2.2.2": {8000: ProtocolTCP},
				},
			},
			want: map[string]int{"8000/tcp": 2},
		},
		{
			name: "invalid ports are skipped",
			in:   Allocations{Mappings: map[string][]int{"0.0.0.0": {0, 70000, 80}}},
			want: map[string]int{"80/tcp": 1, "80/udp": 1},
		},
		{
			name: "empty mapping produces nothing",
			in:   Allocations{Mappings: map[string][]int{"": {}}},
			want: map[string]int{},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := bindingPorts(t, tc.in.Bindings())
			if len(got) != len(tc.want) {
				t.Fatalf("got %v, want %v", got, tc.want)
			}
			for k, v := range tc.want {
				if got[k] != v {
					t.Fatalf("got %v, want %v", got, tc.want)
				}
			}
		})
	}
}

func TestAllocationsBindingsHostPort(t *testing.T) {
	a := Allocations{
		Mappings:  map[string][]int{"10.0.0.5": {25565}},
		Protocols: map[string]map[int]string{"10.0.0.5": {25565: ProtocolUDP}},
	}
	udp, _ := network.PortFrom(25565, network.UDP)
	tcp, _ := network.PortFrom(25565, network.TCP)
	b := a.Bindings()[udp]
	if len(b) != 1 || b[0].HostIP != netip.MustParseAddr("10.0.0.5") || b[0].HostPort != "25565" {
		t.Fatalf("unexpected binding: %+v", b)
	}
	if _, ok := a.Bindings()[tcp]; ok {
		t.Fatal("tcp binding must not exist for a udp-only allocation")
	}
}

func TestAllocationsUnmarshal(t *testing.T) {
	t.Run("legacy payload without protocols", func(t *testing.T) {
		var a Allocations
		raw := `{"force_outgoing_ip":false,"default":{"ip":"0.0.0.0","port":1},"mappings":{"0.0.0.0":[1]}}`
		if err := json.Unmarshal([]byte(raw), &a); err != nil {
			t.Fatal(err)
		}
		if a.Protocols != nil {
			t.Fatalf("expected nil protocols, got %v", a.Protocols)
		}
		if got := bindingPorts(t, a.Bindings()); len(got) != 2 {
			t.Fatalf("legacy payload must still open tcp and udp, got %v", got)
		}
	})

	t.Run("payload with protocols", func(t *testing.T) {
		var a Allocations
		raw := `{"mappings":{"0.0.0.0":[25565,19132]},"protocols":{"0.0.0.0":{"25565":"tcp","19132":"udp"}}}`
		if err := json.Unmarshal([]byte(raw), &a); err != nil {
			t.Fatal(err)
		}
		got := bindingPorts(t, a.Bindings())
		want := map[string]int{"25565/tcp": 1, "19132/udp": 1}
		if len(got) != len(want) {
			t.Fatalf("got %v, want %v", got, want)
		}
		for k := range want {
			if got[k] != 1 {
				t.Fatalf("got %v, want %v", got, want)
			}
		}
	})
}
