package portforward

import (
	"context"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strings"
	"sync"
	"time"

	"emperror.dev/errors"
	"github.com/huin/goupnp"
	"github.com/huin/goupnp/dcps/internetgateway2"
	"github.com/huin/goupnp/httpu"
	"github.com/huin/goupnp/soap"
	natpmp "github.com/jackpal/go-nat-pmp"
)

const (
	// lease is how long the router keeps a port open unless it is renewed, so a
	// machine that is gone does not leave its ports open.
	lease = time.Hour

	// searchTime is how long routers have to answer.
	searchTime = 2 * time.Second
	// requestTime is how long the router has for each request after that.
	requestTime = 5 * time.Second

	multicast = "239.255.255.250:1900"
)

// Errors that say why a port could not be opened.
var (
	// ErrNoRouter is returned if the router does not answer, because it has no
	// automatic port forwarding or it is turned off.
	ErrNoRouter = errors.Sentinel("portforward: the router does not answer")
	// ErrConflict is returned if the port is forwarded to another device.
	ErrConflict = errors.Sentinel("portforward: another device uses the port")
	// ErrRefused is returned if the router does not want to open the port.
	ErrRefused = errors.Sentinel("portforward: the router refuses to open the port")
)

// Error codes of the UPnP Internet Gateway Device protocol.
const (
	upnpInvalidArgs         = 402
	upnpActionFailed        = 501
	upnpNotAuthorized       = 606
	upnpNoSuchEntry         = 714
	upnpConflict            = 718
	upnpOnlyPermanentLeases = 725
)

// Router opens and closes ports on the router of the network.
type Router interface {
	// Protocol is how the router is talked to.
	Protocol() string
	// ExternalIP returns the address the router has on its other side. It is not
	// valid if the router has none, or does not tell.
	ExternalIP(ctx context.Context) netip.Addr
	// Open forwards a port to this machine, or renews that. It returns how long the
	// port stays open, or zero if somebody else already forwarded it to this machine.
	Open(ctx context.Context, port Port) (time.Duration, error)
	// Close removes a port that was opened by Open.
	Close(ctx context.Context, port Port) error
}

// httpClient talks to routers. They are on the local network, so never through a
// proxy, and have no reason to send Wings somewhere else.
var httpClient = &http.Client{
	Timeout:   requestTime,
	Transport: limitedTransport{&http.Transport{DisableKeepAlives: true}},
	CheckRedirect: func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	},
}

// limitedTransport limits how much of an answer is read.
type limitedTransport struct{ http.RoundTripper }

func (t limitedTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	res, err := t.RoundTripper.RoundTrip(r)
	if err == nil {
		res.Body = struct {
			io.Reader
			io.Closer
		}{io.LimitReader(res.Body, 1<<20), res.Body}
	}
	return res, err
}

func init() {
	goupnp.HTTPClientDefault = httpClient
}

// findRouter looks for a way to open ports on the router. UPnP is preferred, since
// it tells which device has a port.
func findRouter(ctx context.Context, network Network, name string) (Router, error) {
	var wg sync.WaitGroup
	var viaUPnP, viaPMP Router
	wg.Go(func() { viaUPnP = findUPnP(ctx, network, name) })
	wg.Go(func() { viaPMP = findPMP(ctx, network) })
	wg.Wait()

	if viaUPnP != nil {
		return viaUPnP, nil
	}
	if viaPMP != nil {
		return viaPMP, nil
	}
	if err := ctx.Err(); err != nil {
		return nil, errors.WithStack(err)
	}
	return nil, errors.WithStack(ErrNoRouter)
}

// wanConnection is the part that the different versions of UPnP have in common.
type wanConnection interface {
	GetExternalIPAddressCtx(ctx context.Context) (string, error)
	AddPortMappingCtx(ctx context.Context, remoteHost string, externalPort uint16, protocol string, internalPort uint16, internalClient string, enabled bool, description string, seconds uint32) error
	GetSpecificPortMappingEntryCtx(ctx context.Context, remoteHost string, externalPort uint16, protocol string) (internalPort uint16, internalClient string, enabled bool, description string, seconds uint32, err error)
	DeletePortMappingCtx(ctx context.Context, remoteHost string, externalPort uint16, protocol string) error
}

type upnpRouter struct {
	wan     wanConnection
	machine string
	// name is what the router shows next to the port, and tells our ports from others.
	name string
}

// findUPnP asks the router itself, and everybody on the network in case it only
// answers to that. The answer to a multicast does not reach Wings if a firewall is
// strict or if it runs in a container.
func findUPnP(ctx context.Context, network Network, name string) Router {
	direct := netip.AddrPortFrom(network.Router, 1900).String()
	searches := []struct{ host, target string }{
		{direct, "urn:schemas-upnp-org:device:InternetGatewayDevice:1"},
		{direct, "ssdp:all"},
		{multicast, "urn:schemas-upnp-org:device:InternetGatewayDevice:1"},
	}

	found := make([][]string, len(searches))
	var wg sync.WaitGroup
	for i, search := range searches {
		wg.Go(func() { found[i] = searchUPnP(search.host, search.target) })
	}
	wg.Wait()

	tried := map[string]bool{}
	for _, locations := range found {
		for _, location := range locations {
			u, err := url.Parse(location)
			// Any device can answer, but only the router is of interest.
			if err != nil || tried[location] || !isHost(u, network.Router) {
				continue
			}
			tried[location] = true
			root, err := goupnp.DeviceByURLCtx(ctx, u)
			if err != nil {
				continue
			}
			if wan := connection(ctx, root, u, network.Router); wan != nil {
				return &upnpRouter{wan: wan, machine: network.Machine.String(), name: name}
			}
		}
	}
	return nil
}

func searchUPnP(host, target string) []string {
	client, err := httpu.NewHTTPUClient()
	if err != nil {
		return nil
	}
	defer client.Close()
	answers, err := client.Do(&http.Request{
		Method: "M-SEARCH",
		Host:   host,
		URL:    &url.URL{Opaque: "*"},
		// Some routers only understand these names in upper case.
		Header: http.Header{
			"HOST": []string{host},
			"MAN":  []string{`"ssdp:discover"`},
			"MX":   []string{"1"},
			"ST":   []string{target},
		},
	}, searchTime, 2)
	if err != nil {
		return nil
	}
	var locations []string
	for _, answer := range answers {
		if answer.Body != nil {
			_ = answer.Body.Close()
		}
		if location := answer.Header.Get("Location"); location != "" {
			locations = append(locations, location)
		}
	}
	return locations
}

func isHost(u *url.URL, addr netip.Addr) bool {
	host, err := netip.ParseAddr(u.Hostname())
	return err == nil && host == addr && u.Scheme == "http"
}

// connection returns the first connection to the internet of the router that works.
func connection(ctx context.Context, root *goupnp.RootDevice, u *url.URL, router netip.Addr) wanConnection {
	var all []wanConnection
	add := func(client *goupnp.ServiceClient, wan wanConnection) {
		// The description of the device could name any address here.
		if isHost(&client.SOAPClient.EndpointURL, router) {
			client.SOAPClient.HTTPClient = *httpClient
			all = append(all, wan)
		}
	}
	ip2, _ := internetgateway2.NewWANIPConnection2ClientsFromRootDevice(root, u)
	for _, c := range ip2 {
		add(&c.ServiceClient, c)
	}
	ip1, _ := internetgateway2.NewWANIPConnection1ClientsFromRootDevice(root, u)
	for _, c := range ip1 {
		add(&c.ServiceClient, c)
	}
	ppp, _ := internetgateway2.NewWANPPPConnection1ClientsFromRootDevice(root, u)
	for _, c := range ppp {
		add(&c.ServiceClient, c)
	}

	// A router can have several connections, of which only one is in use.
	for _, wan := range all {
		if ip, err := wan.GetExternalIPAddressCtx(ctx); err == nil && ip != "" && ip != "0.0.0.0" {
			return wan
		}
	}
	if len(all) > 0 {
		return all[0]
	}
	return nil
}

func (r *upnpRouter) Protocol() string { return "upnp" }

func (r *upnpRouter) ExternalIP(ctx context.Context) netip.Addr {
	ip, err := r.wan.GetExternalIPAddressCtx(ctx)
	if err != nil {
		return netip.Addr{}
	}
	return usable(ip)
}

func (r *upnpRouter) Open(ctx context.Context, port Port) (time.Duration, error) {
	protocol := strings.ToUpper(port.Protocol)
	internal, client, enabled, name, _, err := r.wan.GetSpecificPortMappingEntryCtx(ctx, "", uint16(port.Port), protocol)
	if err != nil && upnpCode(err) == 0 {
		// Without an answer, opening it could replace what somebody set up by hand.
		// Routers that do answer use different codes for a port that is free.
		return 0, errors.WithStack(err)
	}
	if err == nil && client != "" && name != r.name {
		// Something else opened it for this machine, which only helps if it leads to
		// the same port.
		if client == r.machine && enabled && internal == uint16(port.Port) {
			return 0, nil
		}
		return 0, errors.WithStack(ErrConflict)
	}
	if err == nil && client != "" && client != r.machine {
		// This machine had another address before. Not every router lets it change
		// that, and then the port has to run out first.
		_ = r.wan.DeletePortMappingCtx(ctx, "", uint16(port.Port), protocol)
	}

	add := func(seconds uint32) error {
		return r.wan.AddPortMappingCtx(ctx, "", uint16(port.Port), protocol, uint16(port.Port), r.machine, true, r.name, seconds)
	}
	err = add(uint32(lease / time.Second))
	switch upnpCode(err) {
	case upnpOnlyPermanentLeases, upnpInvalidArgs, upnpActionFailed:
		// Older routers only know ports that stay open until they are closed.
		err = add(0)
	}
	switch upnpCode(err) {
	case upnpConflict:
		return 0, errors.WithStack(ErrConflict)
	case upnpNotAuthorized, upnpActionFailed:
		return 0, errors.WithStack(ErrRefused)
	}
	if err != nil {
		return 0, errors.WithStack(err)
	}
	return lease, nil
}

func (r *upnpRouter) Close(ctx context.Context, port Port) error {
	protocol := strings.ToUpper(port.Protocol)
	_, client, _, name, _, err := r.wan.GetSpecificPortMappingEntryCtx(ctx, "", uint16(port.Port), protocol)
	if err != nil && upnpCode(err) != upnpNoSuchEntry {
		// It could belong to another device by now.
		return errors.WithStack(err)
	}
	// The name is enough: this machine may have had another address back then.
	if err != nil || (client != "" && name != r.name) {
		return nil
	}
	if err := r.wan.DeletePortMappingCtx(ctx, "", uint16(port.Port), protocol); err != nil && upnpCode(err) != upnpNoSuchEntry {
		return errors.WithStack(err)
	}
	return nil
}

// upnpCode returns the error code that the router answered, or 0.
func upnpCode(err error) int {
	var fault *soap.SOAPFaultError
	if errors.As(err, &fault) {
		return fault.Detail.UPnPError.Errorcode
	}
	return 0
}

type pmpRouter struct {
	address net.IP
}

// client returns a client that does not wait longer than the context allows. The
// library does not know contexts.
func (r *pmpRouter) client(ctx context.Context) (*natpmp.Client, error) {
	if err := ctx.Err(); err != nil {
		return nil, errors.WithStack(err)
	}
	timeout := searchTime
	if deadline, ok := ctx.Deadline(); ok {
		timeout = min(timeout, time.Until(deadline))
	}
	if timeout <= 0 {
		return nil, errors.WithStack(context.DeadlineExceeded)
	}
	return natpmp.NewClientWithTimeout(r.address, timeout), nil
}

// pmpCode returns the result code that the router answered. The library has no type
// for those errors.
func pmpCode(err error) (string, bool) {
	code, ok := strings.CutPrefix(err.Error(), "Non-zero result code ")
	return code, ok
}

func findPMP(ctx context.Context, network Network) Router {
	r := &pmpRouter{address: net.IP(network.Router.AsSlice())}
	client, err := r.client(ctx)
	if err != nil {
		return nil
	}
	// A router without an address on the internet answers too, with an error. The
	// first one is a version it does not speak.
	if _, err := client.GetExternalAddress(); err != nil {
		if code, ok := pmpCode(err); !ok || strings.HasPrefix(code, "1 ") {
			return nil
		}
	}
	return r
}

func (r *pmpRouter) Protocol() string { return "nat-pmp" }

func (r *pmpRouter) ExternalIP(ctx context.Context) netip.Addr {
	client, err := r.client(ctx)
	if err != nil {
		return netip.Addr{}
	}
	res, err := client.GetExternalAddress()
	if err != nil {
		return netip.Addr{}
	}
	return usable(netip.AddrFrom4(res.ExternalIPAddress).String())
}

func (r *pmpRouter) Open(ctx context.Context, port Port) (time.Duration, error) {
	if port.Port < 1024 {
		// Most routers do not allow these. A router that offers another port instead
		// can take minutes to go through them all, and does not answer until then.
		return 0, errors.WithStack(ErrRefused)
	}
	client, err := r.client(ctx)
	if err != nil {
		return 0, err
	}
	res, err := client.AddPortMapping(port.Protocol, port.Port, port.Port, int(lease/time.Second))
	if err != nil {
		if _, ok := pmpCode(err); ok {
			return 0, errors.WithStack(ErrRefused)
		}
		return 0, errors.WithStack(err)
	}
	if int(res.MappedExternalPort) != port.Port {
		// The router picks another port if somebody has this one, which is of no use.
		// It is left to run out, because something else on this machine may have asked
		// for it, and the router does not tell.
		return 0, errors.WithStack(ErrConflict)
	}
	return time.Duration(res.PortMappingLifetimeInSeconds) * time.Second, nil
}

func (r *pmpRouter) Close(ctx context.Context, port Port) error {
	client, err := r.client(ctx)
	if err != nil {
		return err
	}
	_, err = client.AddPortMapping(port.Protocol, port.Port, 0, 0)
	return errors.WithStackIf(err)
}

func usable(ip string) netip.Addr {
	addr, err := netip.ParseAddr(ip)
	if err != nil || addr.IsUnspecified() {
		return netip.Addr{}
	}
	return addr
}
