package portforward

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"regexp"
	"strings"
	"testing"

	"emperror.dev/errors"
	"github.com/huin/goupnp"
)

type mapping struct{ client, name, lease string }

// upnpServer is a router that only knows what is needed here.
type upnpServer struct {
	ports     map[string]mapping
	permanent bool
	control   string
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
		if !exists {
			fail(upnpNoSuchEntry)
			return
		}
		result = "<NewInternalPort>1</NewInternalPort><NewInternalClient>" + entry.client + "</NewInternalClient><NewEnabled>1</NewEnabled><NewPortMappingDescription>" + entry.name + "</NewPortMappingDescription><NewLeaseDuration>0</NewLeaseDuration>"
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
		s.ports[key] = mapping{args["NewInternalClient"], args["NewPortMappingDescription"], args["NewLeaseDuration"]}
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
		"25566/TCP": {"192.168.1.20", "by hand", "0"},
		"25567/TCP": {"192.168.1.30", "Wings other", "0"},
		"25568/TCP": {"192.168.1.19", "Wings 1234", "0"},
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
	} {
		ours, err := r.Open(ctx, Port{port, "tcp"})
		if ours != want.ours || !errors.Is(err, want.err) {
			t.Errorf("%d: got %v, %v", port, ours, err)
		}
	}
	if got := s.ports["25565/TCP"]; got != (mapping{"192.168.1.20", "Wings 1234", "3600"}) {
		t.Errorf("got %+v", got)
	}
	if got := s.ports["25568/TCP"].client; got != "192.168.1.20" {
		t.Errorf("the port still leads to %s", got)
	}

	// Renewing one works too, and closing leaves the ports of others alone.
	if ours, err := r.Open(ctx, java); !ours || err != nil {
		t.Errorf("got %v, %v", ours, err)
	}
	for _, port := range []int{25565, 25566, 25567, 25568, 25569} {
		if err := r.Close(ctx, Port{port, "tcp"}); err != nil {
			t.Errorf("%d: %v", port, err)
		}
	}
	if len(s.ports) != 2 {
		t.Errorf("got %v left", s.ports)
	}
}

func TestUPnPRouterWithPermanentPorts(t *testing.T) {
	s := &upnpServer{control: "/control", ports: map[string]mapping{}, permanent: true}
	r := &upnpRouter{wan: connect(t, s), machine: "192.168.1.20", name: "Wings 1234"}
	if ours, err := r.Open(t.Context(), java); !ours || err != nil {
		t.Fatalf("got %v, %v", ours, err)
	}
	if got := s.ports["25565/TCP"].lease; got != "0" {
		t.Fatalf("got a lease of %s", got)
	}
}

func TestDescriptionCannotNameAnotherAddress(t *testing.T) {
	if wan := connect(t, &upnpServer{control: "http://192.0.2.1/control"}); wan != nil {
		t.Fatal("used an address that is not the router")
	}
}
