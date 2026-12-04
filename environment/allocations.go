package environment

import (
	"fmt"
	"net/netip"
	"strconv"
	"strings"

	"github.com/apex/log"
	"github.com/moby/moby/api/types/network"

	"github.com/pelican/wings/config"
)

// The transport protocols an allocation can be exposed over.
const (
	ProtocolTCP  = "tcp"
	ProtocolUDP  = "udp"
	ProtocolBoth = "both"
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

	// Protocols optionally restricts the transport protocol of individual ports listed in
	// Mappings, keyed by IP and then by port. Valid values are "tcp", "udp" and "both". Any
	// port that is not listed here, or that has an unrecognised value, is exposed over both
	// TCP and UDP, which keeps payloads from Panels that predate this field working as before.
	Protocols map[string]map[int]string `json:"protocols,omitempty"`
}

// protocolsFor returns the transport protocols that the given IP and port should be exposed
// over. Anything other than an explicit "tcp" or "udp" results in both being exposed.
func (a *Allocations) protocolsFor(ip string, port int) []network.IPProtocol {
	switch strings.ToLower(a.Protocols[ip][port]) {
	case ProtocolTCP:
		return []network.IPProtocol{network.TCP}
	case ProtocolUDP:
		return []network.IPProtocol{network.UDP}
	default:
		return []network.IPProtocol{network.TCP, network.UDP}
	}
}

// Converts the server allocation mappings into a format that can be understood by Docker. While
// we do strive to support multiple environments, using Docker's standardized format for the
// bindings certainly makes life a little easier for managing things.
//
// You'll want to use DockerBindings() if you need to re-map 127.0.0.1 to the Docker interface.
func (a *Allocations) Bindings() network.PortMap {
	out := network.PortMap{}

	for rawIP, ports := range a.Mappings {
		ip := rawIP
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

			for _, proto := range a.protocolsFor(rawIP, port) {
				key, _ := network.PortFrom(uint16(port), proto)
				out[key] = append(out[key], binding)
			}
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
