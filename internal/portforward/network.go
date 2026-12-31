package portforward

import (
	"bufio"
	"encoding/binary"
	"encoding/hex"
	"net"
	"net/netip"
	"os"
	"strconv"
	"strings"

	"emperror.dev/errors"

	"github.com/pelican/wings/config"
)

const routeTable = "/proc/net/route"

// Network has the addresses on the home network that a port is forwarded between.
type Network struct {
	Router  netip.Addr
	Machine netip.Addr
}

// findNetwork returns the address of the router and the one this machine has on the
// same network. Wings sees neither when it runs in a container, so a file with both
// of them comes first.
func findNetwork() (Network, error) {
	if path := config.Get().PortForwarding.NetworkFile; path != "" {
		b, err := os.ReadFile(path)
		if err == nil {
			return parseNetworkFile(string(b))
		}
		if !os.IsNotExist(err) {
			return Network{}, errors.Wrap(err, "portforward: failed to read the network file")
		}
	}

	f, err := os.Open(routeTable)
	if err != nil {
		return Network{}, errors.Wrap(err, "portforward: failed to read the routes of this machine")
	}
	defer f.Close()
	router, err := defaultGateway(bufio.NewScanner(f))
	if err != nil {
		return Network{}, err
	}

	// Nothing is sent, this only picks the address that the router would see.
	conn, err := net.Dial("udp4", netip.AddrPortFrom(router, 9).String())
	if err != nil {
		return Network{}, errors.Wrap(err, "portforward: failed to find the address of this machine")
	}
	defer conn.Close()
	machine := conn.LocalAddr().(*net.UDPAddr).AddrPort().Addr().Unmap()
	return Network{Router: router, Machine: machine}, nil
}

// parseNetworkFile reads the address of the router and the address of this machine,
// separated by whitespace.
func parseNetworkFile(content string) (Network, error) {
	fields := strings.Fields(content)
	if len(fields) != 2 {
		return Network{}, errors.New("portforward: the network file needs the address of the router and of this machine")
	}
	router, err := netip.ParseAddr(fields[0])
	if err != nil {
		return Network{}, errors.Wrap(err, "portforward: the network file has an invalid router address")
	}
	machine, err := netip.ParseAddr(fields[1])
	if err != nil {
		return Network{}, errors.Wrap(err, "portforward: the network file has an invalid machine address")
	}
	// Anything else is no home network, and must not be asked to open ports.
	for _, addr := range []netip.Addr{router, machine} {
		if !addr.Is4() || !addr.IsPrivate() {
			return Network{}, errors.New("portforward: the network file needs private IPv4 addresses")
		}
	}
	return Network{Router: router, Machine: machine}, nil
}

// defaultGateway finds the gateway with the lowest metric in the route table of Linux.
func defaultGateway(table *bufio.Scanner) (netip.Addr, error) {
	var gateway netip.Addr
	best := int64(-1)
	for table.Scan() {
		// Iface Destination Gateway Flags RefCnt Use Metric Mask ...
		f := strings.Fields(table.Text())
		if len(f) < 8 || f[1] != "00000000" || f[7] != "00000000" || f[2] == "00000000" {
			continue
		}
		b, err := hex.DecodeString(f[2])
		if err != nil || len(b) != 4 {
			continue
		}
		// The addresses are in the byte order of the machine, which is little endian
		// everywhere that Wings is built for.
		var ip [4]byte
		binary.BigEndian.PutUint32(ip[:], binary.LittleEndian.Uint32(b))
		metric, err := strconv.ParseInt(f[6], 10, 64)
		if err != nil {
			continue
		}
		if best < 0 || metric < best {
			best, gateway = metric, netip.AddrFrom4(ip)
		}
	}
	if err := table.Err(); err != nil {
		return gateway, errors.Wrap(err, "portforward: failed to read the routes of this machine")
	}
	if !gateway.IsValid() {
		return gateway, errors.New("portforward: this machine has no default gateway")
	}
	return gateway, nil
}
