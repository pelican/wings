package portforward

import (
	"context"
	"encoding/binary"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"regexp"
	"strings"
	"testing"
	"time"

	"emperror.dev/errors"
	"github.com/huin/goupnp"
)

type mapping struct{ client, name, lease, internal, enabled string }

// upnpServer is a router that only knows what is needed here.
type upnpServer struct {
	ports     map[string]mapping
	permanent bool
	// broken makes the router fail to say who has a port.
	broken bool
	// silent makes it drop that question instead.
	silent  bool
	control string
}

var tag = regexp.MustCompile(`<(New\w+)>([^<]*)</`)

func (s *upnpServer) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodGet {
		_, _ = fmt.Fprintf(w, `<?xml version="1.0"?><root xmlns="urn:schemas-upnp-org:device-1-0"><device><deviceType>urn:schemas-upnp-org:device:InternetGatewayDevice:1</deviceType><serviceList><service><serviceType>urn:schemas-upnp-org:service:WANIPConnection:1</serviceType><serviceId>a</serviceId><SCPDURL>/scpd</SCPDURL><controlURL>%s</controlURL><eventSubURL>/event</eventSubURL></service></serviceList></device></root>`, s.control)
		return
	}
	body, _ := io.ReadAll(r.Body)
	args := map[string]string{}
	for _, match := range tag.FindAllStringSubmatch(string(body), -1) {
		args[match[1]] = match[2]
	}
	action := strings.Trim(r.Header.Get("SOAPAction"), `"`)
	action = action[strings.Index(action, "#")+1:]
	key := args["NewExternalPort"] + "/" + args["NewProtocol"]
	entry, exists := s.ports[key]

	fail := func(code int) {
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = fmt.Fprintf(w, `<?xml version="1.0"?><s:Envelope xmlns:s="http://schemas.xmlsoap.org/soap/envelope/"><s:Body><s:Fault><faultcode>s:Client</faultcode><faultstring>UPnPError</faultstring><detail><UPnPError xmlns="urn:schemas-upnp-org:control-1-0"><errorCode>%d</errorCode></UPnPError></detail></s:Fault></s:Body></s:Envelope>`, code)
	}
	result := ""
	switch action {
	case "GetExternalIPAddress":
		result = "<NewExternalIPAddress>203.0.113.5</NewExternalIPAddress>"
	case "GetSpecificPortMappingEntry":
		if s.silent {
			panic(http.ErrAbortHandler)
		}
		if s.broken {
			fail(upnpActionFailed)
			return
		}
		if !exists {
			fail(upnpNoSuchEntry)
			return
		}
		result = "<NewInternalPort>" + entry.internal + "</NewInternalPort><NewInternalClient>" + entry.client + "</NewInternalClient><NewEnabled>" + entry.enabled + "</NewEnabled><NewPortMappingDescription>" + entry.name + "</NewPortMappingDescription><NewLeaseDuration>0</NewLeaseDuration>"
	case "AddPortMapping":
		switch {
		case args["NewExternalPort"] == "80":
			fail(upnpNotAuthorized)
			return
		case exists && entry.client != args["NewInternalClient"]:
			fail(upnpConflict)
			return
		case s.permanent && args["NewLeaseDuration"] != "0":
			fail(upnpOnlyPermanentLeases)
			return
		}
		s.ports[key] = mapping{args["NewInternalClient"], args["NewPortMappingDescription"], args["NewLeaseDuration"], args["NewInternalPort"], args["NewEnabled"]}
	case "DeletePortMapping":
		if !exists {
			fail(upnpNoSuchEntry)
			return
		}
		delete(s.ports, key)
	}
	_, _ = fmt.Fprintf(w, `<?xml version="1.0"?><s:Envelope xmlns:s="http://schemas.xmlsoap.org/soap/envelope/"><s:Body><u:%[1]sResponse xmlns:u="urn:schemas-upnp-org:service:WANIPConnection:1">%[2]s</u:%[1]sResponse></s:Body></s:Envelope>`, action, result)
}

func connect(t *testing.T, s *upnpServer) wanConnection {
	t.Helper()
	server := httptest.NewServer(s)
	t.Cleanup(server.Close)
	u, err := url.Parse(server.URL)
	if err != nil {
		t.Fatal(err)
	}
	root, err := goupnp.DeviceByURLCtx(t.Context(), u)
	if err != nil {
		t.Fatal(err)
	}
	return connection(t.Context(), root, u, netip.MustParseAddr("127.0.0.1"))
}

func TestUPnPRouter(t *testing.T) {
	s := &upnpServer{control: "/control", ports: map[string]mapping{
		"25566/TCP": {"192.168.1.20", "by hand", "0", "25566", "1"},
		"25567/TCP": {"192.168.1.30", "Wings other", "0", "25567", "1"},
		"25568/TCP": {"192.168.1.19", "Wings 1234", "0", "25568", "1"},
		"25570/TCP": {"192.168.1.20", "by hand", "0", "80", "1"},
		"25571/TCP": {"192.168.1.20", "by hand", "0", "25571", "0"},
	}}
	r := &upnpRouter{wan: connect(t, s), machine: "192.168.1.20", name: "Wings 1234"}
	ctx := t.Context()

	if ip := r.ExternalIP(ctx); ip.String() != "203.0.113.5" {
		t.Errorf("got %v as the external address", ip)
	}
	for port, want := range map[int]struct {
		ours bool
		err  error
	}{
		25565: {true, nil},
		25566: {false, nil},
		25567: {false, ErrConflict},
		// From before this machine got another address.
		25568: {true, nil},
		80:    {false, ErrRefused},
		// These lead to this machine, but not to this port, or they are switched off.
		25570: {false, ErrConflict},
		25571: {false, ErrConflict},
	} {
		granted, err := r.Open(ctx, Port{port, "tcp"})
		if granted > 0 != want.ours || !errors.Is(err, want.err) {
			t.Errorf("%d: got %v, %v", port, granted, err)
		}
	}
	if got := s.ports["25565/TCP"]; got != (mapping{"192.168.1.20", "Wings 1234", "3600", "25565", "1"}) {
		t.Errorf("got %+v", got)
	}
	if got := s.ports["25568/TCP"].client; got != "192.168.1.20" {
		t.Errorf("the port still leads to %s", got)
	}

	// Renewing one works too, and closing leaves the ports of others alone.
	if granted, err := r.Open(ctx, java); granted == 0 || err != nil {
		t.Errorf("got %v, %v", granted, err)
	}
	for _, port := range []int{25565, 25566, 25567, 25568, 25569} {
		if err := r.Close(ctx, Port{port, "tcp"}); err != nil {
			t.Errorf("%d: %v", port, err)
		}
	}
	if len(s.ports) != 4 {
		t.Errorf("got %v left", s.ports)
	}
}

func TestUPnPRouterWithPermanentPorts(t *testing.T) {
	s := &upnpServer{control: "/control", ports: map[string]mapping{}, permanent: true}
	r := &upnpRouter{wan: connect(t, s), machine: "192.168.1.20", name: "Wings 1234"}
	if granted, err := r.Open(t.Context(), java); granted == 0 || err != nil {
		t.Fatalf("got %v, %v", granted, err)
	}
	if got := s.ports["25565/TCP"].lease; got != "0" {
		t.Fatalf("got a lease of %s", got)
	}
}

func TestUPnPPortIsKeptIfItsOwnerIsUnknown(t *testing.T) {
	s := &upnpServer{control: "/control", ports: map[string]mapping{
		"25565/TCP": {"192.168.1.30", "Wings other", "0", "25565", "1"},
	}, broken: true}
	r := &upnpRouter{wan: connect(t, s), machine: "192.168.1.20", name: "Wings 1234"}
	if err := r.Close(t.Context(), java); err == nil {
		t.Error("closing worked without knowing whose port it is")
	}
	if len(s.ports) != 1 {
		t.Error("the port of another device was closed")
	}
}

// pmpServer answers NAT-PMP requests on this machine. It opens ports for 5 minutes,
// has another port for java, and does not answer when a port is closed.
func pmpServer(t *testing.T) {
	t.Helper()
	conn, err := net.ListenPacket("udp4", "127.0.0.1:5351")
	if err != nil {
		t.Skip("the port of NAT-PMP is in use:", err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	go func() {
		request := make([]byte, 64)
		for {
			n, from, err := conn.ReadFrom(request)
			if err != nil {
				return
			}
			if n != 12 || binary.BigEndian.Uint32(request[8:12]) == 0 {
				continue
			}
			answer := make([]byte, 16)
			answer[1] = 128 + request[1]
			copy(answer[8:10], request[4:6])
			copy(answer[10:12], request[4:6])
			if binary.BigEndian.Uint16(request[4:6]) == uint16(java.Port) {
				binary.BigEndian.PutUint16(answer[10:12], 40000)
			}
			binary.BigEndian.PutUint32(answer[12:16], 300)
			_, _ = conn.WriteTo(answer, from)
		}
	}()
}

func TestNATPMPRouter(t *testing.T) {
	pmpServer(t)
	r := &pmpRouter{address: net.IPv4(127, 0, 0, 1)}
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()

	if _, err := r.Open(ctx, website); !errors.Is(err, ErrRefused) {
		t.Errorf("got %v for a port below 1024", err)
	}
	if granted, err := r.Open(ctx, valheim); err != nil || granted != 5*time.Minute {
		t.Errorf("got %s, %v", granted, err)
	}
	// The other port may belong to something else, so it is not closed.
	start := time.Now()
	if _, err := r.Open(ctx, java); !errors.Is(err, ErrConflict) || time.Since(start) > 500*time.Millisecond {
		t.Errorf("got %v after %s", err, time.Since(start))
	}

	if err := r.Close(ctx, valheim); err == nil {
		t.Error("closing worked without an answer")
	}
	// The time of the context is up now, so nothing else is asked.
	if _, err := r.Open(ctx, valheim); err == nil {
		t.Error("the router was asked after the time was up")
	}
	if took := time.Since(start); took > 1500*time.Millisecond {
		t.Errorf("took %s", took)
	}
}

func TestUPnPPortFromAnOldAddressIsClosed(t *testing.T) {
	s := &upnpServer{control: "/control", ports: map[string]mapping{
		"25565/TCP": {"192.168.1.19", "Wings 1234", "0", "25565", "1"},
	}}
	r := &upnpRouter{wan: connect(t, s), machine: "192.168.1.20", name: "Wings 1234"}
	if err := r.Close(t.Context(), java); err != nil || len(s.ports) != 0 {
		t.Errorf("got %v, with %v left", err, s.ports)
	}
}

func TestUPnPPortIsNotReplacedWithoutAnAnswer(t *testing.T) {
	s := &upnpServer{control: "/control", ports: map[string]mapping{}, silent: true}
	r := &upnpRouter{wan: connect(t, s), machine: "192.168.1.20", name: "Wings 1234"}
	if _, err := r.Open(t.Context(), java); err == nil || len(s.ports) != 0 {
		t.Errorf("got %v, with %v open", err, s.ports)
	}
}

func TestDescriptionCannotNameAnotherAddress(t *testing.T) {
	if wan := connect(t, &upnpServer{control: "http://192.0.2.1/control"}); wan != nil {
		t.Fatal("used an address that is not the router")
	}
}
