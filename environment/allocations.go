package environment

import (
	"context"
	"fmt"
	"net/netip"
	"strconv"
	"strings"

	"github.com/apex/log"
	"github.com/moby/moby/api/types/network"
	docker_client "github.com/moby/moby/client"

	"github.com/pelican/wings/config"
)

// DefaultAllocationMapping defines the IP and port mapping for a server
type DefaultAllocationMapping struct {
	Ip   string `json:"ip"`
	Port int    `json:"port"`
}

// Defines the allocations available for a given server. When using the Docker environment
// driver these correspond to mappings for the container that allow external connections.
type Allocations struct {
	// ForceOutgoingIP causes a dedicated bridge network to be created for the
	// server with a special option, causing Docker to SNAT outgoing traffic to
	// the DefaultMapping's IP. This is important to servers which rely on external
	// services that check the IP of the server (Source Engine servers, for example).
	ForceOutgoingIP bool `json:"force_outgoing_ip"`

	// Defines the default allocation that should be used for this server. This is
	// what will be used for {SERVER_IP} and {SERVER_PORT} when modifying configuration
	// files or the startup arguments for a server.
	DefaultMapping *DefaultAllocationMapping `json:"default"`

	// Mappings contains all the ports that should be assigned to a given server
	// attached to the IP they correspond to.
	Mappings map[string][]int `json:"mappings"`

	// AdditionalNetworks provides additional networks for the docker container to be attached to,
	// providing the network name and the IP configuration
	AdditionalNetworks map[string]AdditionalNetwork `json:"additional_networks"`
}

type AdditionalNetwork struct {
	IPv4Address string `json:"ipv4_address"`
	IPv6Address string `json:"ipv6_address"`
}

// ApplyNetworks adds the server's additional networks to cfg, with the static
// addresses and gateways they are given. An endpoint that is already configured
// for a network, such as the environment's default network or the macvlan
// endpoint, is configured in place, so a static address on the default network
// is honoured instead of replacing it with an empty endpoint.
func (a *Allocations) ApplyNetworks(ctx context.Context, cfg *network.NetworkingConfig, client *docker_client.Client) error {
	if cfg.EndpointsConfig == nil {
		cfg.EndpointsConfig = make(map[string]*network.EndpointSettings)
	}

	for networkId, details := range a.AdditionalNetworks {
		// first, look up the network and fetch the gateway.
		result, err := client.NetworkInspect(ctx, networkId, docker_client.NetworkInspectOptions{})
		if err != nil {
			return fmt.Errorf("failed to look up network %s: %s", networkId, err)
		}

		endpoint := cfg.EndpointsConfig[networkId]
		if endpoint == nil {
			endpoint = &network.EndpointSettings{}
		}
		if endpoint.IPAMConfig == nil {
			endpoint.IPAMConfig = &network.EndpointIPAMConfig{}
		}

		v4Gateway, v6Gateway := networkGateways(result.Network.IPAM.Config)
		if v4Gateway.IsValid() {
			endpoint.Gateway = v4Gateway
		}
		if v6Gateway.IsValid() {
			endpoint.IPv6Gateway = v6Gateway
		}

		if applyIPv4(result.Network.Network, client) && details.IPv4Address != "" {
			addr, err := netip.ParseAddr(details.IPv4Address)
			if err != nil {
				return fmt.Errorf("failed to parse IPv4 address %s: %s", details.IPv4Address, err)
			}

			endpoint.IPAddress = addr
			endpoint.IPAMConfig.IPv4Address = addr
		} else if details.IPv4Address != "" {
			log.WithField("network", networkId).WithField("ip", details.IPv4Address).
				Debug("skipping IPv4 address on a network without IPv4")
		}

		if result.Network.EnableIPv6 && details.IPv6Address != "" {
			addr, err := netip.ParseAddr(details.IPv6Address)
			if err != nil {
				return fmt.Errorf("failed to parse IPv6 address %s: %s", details.IPv6Address, err)
			}

			endpoint.GlobalIPv6Address = addr
			endpoint.IPAMConfig.IPv6Address = addr
		}

		cfg.EndpointsConfig[networkId] = endpoint
	}

	return nil
}

// minEnableIPv4API is the first API version that accepts and reports a disabled
// IPv4 stack on a network. Below it, every network has IPv4.
const minEnableIPv4API = "1.48"

// applyIPv4 reports whether a static IPv4 address can be set on the network.
// The EnableIPv4 field only exists from API 1.48, and inspect simply omits it
// before that, so a false is only meaningful on a daemon that can set it.
func applyIPv4(nw network.Network, client *docker_client.Client) bool {
	return nw.EnableIPv4 || !APIVersionAtLeast(client, minEnableIPv4API)
}

// networkGateways returns the first IPv4 and IPv6 gateway the network is
// configured with. Docker fills the gateways in when the container connects,
// but they are set here so an endpoint is complete before it is inspected.
func networkGateways(ipam []network.IPAMConfig) (v4, v6 netip.Addr) {
	for _, cfg := range ipam {
		if !cfg.Gateway.IsValid() {
			continue
		}
		if cfg.Gateway.Is4() && !v4.IsValid() {
			v4 = cfg.Gateway
		} else if cfg.Gateway.Is6() && !v6.IsValid() {
			v6 = cfg.Gateway
		}
	}
	return v4, v6
}

// Converts the server allocation mappings into a format that can be understood by Docker. While
// we do strive to support multiple environments, using Docker's standardized format for the
// bindings certainly makes life a little easier for managing things.
//
// You'll want to use DockerBindings() if you need to re-map 127.0.0.1 to the Docker interface.
func (a *Allocations) Bindings() network.PortMap {
	out := network.PortMap{}

	for ip, ports := range a.Mappings {
		// An empty IP binds on all interfaces, which the Docker API represents
		// with the zero netip.Addr.
		var hostIP netip.Addr
		if ip = strings.TrimSpace(ip); ip != "" {
			addr, err := netip.ParseAddr(ip)
			if err != nil {
				log.WithField("ip", ip).WithField("error", err).Warn("skipping allocations with an invalid IP address")
				continue
			}
			hostIP = addr
		}

		for _, port := range ports {
			// Skip over invalid ports.
			if port < 1 || port > 65535 {
				continue
			}

			binding := network.PortBinding{
				HostIP:   hostIP,
				HostPort: strconv.Itoa(port),
			}

			tcp, _ := network.PortFrom(uint16(port), network.TCP)
			udp, _ := network.PortFrom(uint16(port), network.UDP)

			out[tcp] = append(out[tcp], binding)
			out[udp] = append(out[udp], binding)
		}
	}

	return out
}

// Returns the bindings for the server in a way that is supported correctly by Docker. This replaces
// any reference to 127.0.0.1 with the IP of the pelican0 network interface which will allow the
// server to operate on a local address while still being accessible by other containers.
func (a *Allocations) DockerBindings() (network.PortMap, error) {
	// An empty interface leaves the zero address, which binds on all interfaces,
	// matching how Docker treated an empty HostIP string. A malformed interface
	// is rejected rather than also falling back to the zero address, which would
	// publish loopback-only allocations on every host interface.
	var iface netip.Addr
	var ifaceErr error
	if s := strings.TrimSpace(config.Get().Docker.Network.Interface); s != "" {
		iface, ifaceErr = netip.ParseAddr(s)
		if ifaceErr != nil {
			ifaceErr = fmt.Errorf("environment: invalid docker.network.interface %q: %w", s, ifaceErr)
		}
	}
	loopback := netip.AddrFrom4([4]byte{127, 0, 0, 1})

	out := a.Bindings()
	// Loop over all the bindings for this container, and convert any that reference 127.0.0.1
	// to use the pelican0 network interface IP, as that is the true local for what people are
	// trying to do when creating servers.
	ispn := config.Get().Docker.Network.ISPN
	for p, binds := range out {
		// Filter into a fresh slice: deleting from binds while ranging over it
		// skips the element that slides into the deleted slot.
		kept := make([]network.PortBinding, 0, len(binds))
		for _, alloc := range binds {
			if alloc.HostIP != loopback {
				kept = append(kept, alloc)
				continue
			}

			// If using ISPN just delete the local allocation from the server.
			if ispn {
				continue
			}
			if ifaceErr != nil {
				return nil, ifaceErr
			}
			kept = append(kept, network.PortBinding{
				HostIP:   iface,
				HostPort: alloc.HostPort,
			})
		}
		// Docker treats a port with an empty binding list as "publish on a random
		// host port", which would expose an ISPN loopback allocation publicly.
		if len(kept) == 0 {
			delete(out, p)
			continue
		}
		out[p] = kept
	}

	return out, nil
}
