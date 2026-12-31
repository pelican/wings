package portforward

import (
	"bufio"
	"context"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"emperror.dev/errors"

	"github.com/pelican/wings/config"
)

type fakeRouter struct {
	open   []Port
	errs   map[Port]error
	theirs map[Port]bool
	closes error
	// granted is how long ports stay open, if not as long as asked.
	granted time.Duration
	// opening is called before a port is opened.
	opening func()
	// closing is called before a port is closed.
	closing func(ctx context.Context)
}

func (r *fakeRouter) Protocol() string { return "upnp" }

func (r *fakeRouter) ExternalIP(context.Context) netip.Addr {
	return netip.MustParseAddr("100.64.7.1")
}

func (r *fakeRouter) Open(_ context.Context, port Port) (time.Duration, error) {
	if r.opening != nil {
		r.opening()
	}
	if err := r.errs[port]; err != nil {
		return 0, err
	}
	if r.theirs[port] {
		return 0, nil
	}
	if !slices.Contains(r.open, port) {
		r.open = append(r.open, port)
	}
	if r.granted > 0 {
		return r.granted, nil
	}
	return lease, nil
}

func (r *fakeRouter) Close(ctx context.Context, port Port) error {
	if r.closing != nil {
		r.closing(ctx)
	}
	if r.closes != nil {
		return r.closes
	}
	r.open = slices.DeleteFunc(r.open, func(p Port) bool { return p == port })
	return nil
}

func manager(t *testing.T, find func(context.Context) (Router, error)) *Manager {
	t.Helper()
	config.Set(&config.Configuration{AuthenticationToken: "test"})
	return &Manager{path: filepath.Join(t.TempDir(), "port-forwards.json"), find: find}
}

var (
	java    = Port{25565, "tcp"}
	valheim = Port{2456, "udp"}
	website = Port{80, "tcp"}
)

func TestSetOpensAndClosesPorts(t *testing.T) {
	router := &fakeRouter{errs: map[Port]error{website: ErrRefused}}
	m := manager(t, func(context.Context) (Router, error) { return router, nil })

	status, err := m.Set(t.Context(), []Port{java, website, java})
	if err != nil {
		t.Fatal(err)
	}
	if want := []Result{{java, StateOpen}, {website, StateRefused}}; !slices.Equal(status.Ports, want) {
		t.Fatalf("got %v, want %v", status.Ports, want)
	}
	if last := m.Last(); !slices.Equal(last.Ports, status.Ports) || !last.Available {
		t.Fatalf("remembered %+v", last)
	}
	if !status.Available || status.ExternalIP != "100.64.7.1" {
		t.Fatalf("unexpected status %+v", status)
	}

	if _, err := m.Set(t.Context(), []Port{valheim}); err != nil {
		t.Fatal(err)
	}
	if want := []Port{valheim}; !slices.Equal(router.open, want) {
		t.Fatalf("got %v open, want %v", router.open, want)
	}
}

func TestPortsAreOpenedAgainAfterRestarts(t *testing.T) {
	router := &fakeRouter{}
	find := func(context.Context) (Router, error) { return router, nil }
	m := manager(t, find)
	if _, err := m.Set(t.Context(), []Port{java}); err != nil {
		t.Fatal(err)
	}

	// Both the router and Wings start again.
	router.open = nil
	m = &Manager{path: m.path, find: find}
	m.renew(t.Context())
	if !slices.Equal(router.open, []Port{java}) {
		t.Fatalf("got %v open", router.open)
	}
}

func TestPortIsClosedLaterIfTheRouterIsAway(t *testing.T) {
	router := &fakeRouter{}
	away := false
	m := manager(t, func(context.Context) (Router, error) {
		if away {
			return nil, ErrNoRouter
		}
		return router, nil
	})
	if _, err := m.Set(t.Context(), []Port{java}); err != nil {
		t.Fatal(err)
	}

	away = true
	status, err := m.Set(t.Context(), []Port{valheim})
	if err != nil {
		t.Fatal(err)
	}
	if status.Available || !slices.Equal(status.Ports, []Result{{valheim, StateFailed}}) {
		t.Fatalf("unexpected status %+v", status)
	}

	away = false
	router.closes = errors.New("busy")
	m.renew(t.Context())
	router.closes = nil
	m.renew(t.Context())
	if !slices.Equal(router.open, []Port{valheim}) {
		t.Fatalf("got %v open", router.open)
	}
}

func TestPortOfSomebodyElseIsNotClosed(t *testing.T) {
	router := &fakeRouter{theirs: map[Port]bool{java: true}, open: []Port{java}}
	m := manager(t, func(context.Context) (Router, error) { return router, nil })

	status, err := m.Set(t.Context(), []Port{java})
	if err != nil || status.Ports[0].State != StateOpen {
		t.Fatalf("got %+v, %v", status, err)
	}
	if _, err := m.Set(t.Context(), nil); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(router.open, []Port{java}) {
		t.Fatal("a port that was opened by hand was closed")
	}
}

func TestPortIsRememberedBeforeItIsOpened(t *testing.T) {
	router := &fakeRouter{}
	find := func(context.Context) (Router, error) { return router, nil }
	m := manager(t, find)
	var saved []byte
	router.opening = func() { saved, _ = os.ReadFile(m.path) }
	if _, err := m.Set(t.Context(), []Port{java}); err != nil {
		t.Fatal(err)
	}

	// Wings stopped right after the port was opened, and then it left the list.
	if err := os.WriteFile(m.path, saved, 0o600); err != nil {
		t.Fatal(err)
	}
	m = &Manager{path: m.path, find: find}
	if _, err := m.Set(t.Context(), nil); err != nil {
		t.Fatal(err)
	}
	if len(router.open) != 0 {
		t.Fatalf("got %v open", router.open)
	}
}

func TestPortThatMayBeOpenIsClosedLater(t *testing.T) {
	router := &fakeRouter{errs: map[Port]error{java: errors.New("timeout")}, open: []Port{java}}
	m := manager(t, func(context.Context) (Router, error) { return router, nil })
	if _, err := m.Set(t.Context(), []Port{java}); err != nil {
		t.Fatal(err)
	}
	if _, err := m.Set(t.Context(), nil); err != nil {
		t.Fatal(err)
	}
	if len(router.open) != 0 {
		t.Fatalf("got %v open", router.open)
	}
}

func TestListIsKeptIfTheNewOneCannotBeSaved(t *testing.T) {
	router := &fakeRouter{}
	m := manager(t, func(context.Context) (Router, error) { return router, nil })
	if _, err := m.Set(t.Context(), []Port{java}); err != nil {
		t.Fatal(err)
	}
	path := m.path
	m.path = filepath.Join(t.TempDir(), "missing", "port-forwards.json")
	if _, err := m.Set(t.Context(), []Port{valheim}); err == nil {
		t.Fatal("saving did not fail")
	}
	m.path = path
	m.renew(t.Context())
	if !slices.Equal(router.open, []Port{java}) {
		t.Fatalf("got %v open", router.open)
	}
}

func TestUnreadableFileIsNotReplaced(t *testing.T) {
	router := &fakeRouter{}
	m := manager(t, func(context.Context) (Router, error) { return router, nil })
	if err := os.WriteFile(m.path, []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := m.Set(t.Context(), []Port{java}); err == nil || !strings.Contains(err.Error(), m.path) {
		t.Fatalf("got %v", err)
	}
	if b, _ := os.ReadFile(m.path); string(b) != "{" || len(router.open) != 0 {
		t.Fatalf("the file has %q, and %v is open", b, router.open)
	}
}

func TestPortWithARefusedRenewalIsClosedLater(t *testing.T) {
	router := &fakeRouter{errs: map[Port]error{}}
	m := manager(t, func(context.Context) (Router, error) { return router, nil })
	if _, err := m.Set(t.Context(), []Port{java}); err != nil {
		t.Fatal(err)
	}
	router.errs[java] = ErrRefused
	m.renew(t.Context())
	if _, err := m.Set(t.Context(), nil); err != nil {
		t.Fatal(err)
	}
	if len(router.open) != 0 {
		t.Fatalf("got %v open", router.open)
	}
}

func TestPortsAreRenewedBeforeTheyRunOut(t *testing.T) {
	router := &fakeRouter{granted: 5 * time.Minute}
	m := manager(t, func(context.Context) (Router, error) { return router, nil })
	if !m.isDue() || m.isDue() {
		t.Fatal("the first renewal is not due once")
	}
	if _, err := m.Set(t.Context(), []Port{java}); err != nil {
		t.Fatal(err)
	}
	if wait := time.Until(m.due); wait > 150*time.Second {
		t.Fatalf("the next renewal is in %s", wait)
	}
}

func TestNextTimeBeginsWhereTheTimeWasUp(t *testing.T) {
	router := &fakeRouter{errs: map[Port]error{}}
	m := manager(t, func(context.Context) (Router, error) { return router, nil })
	m.isDue()
	m.saved.Ports = []Port{java, valheim, website}

	ctx, cancel := context.WithCancel(t.Context())
	router.opening = func() {
		if len(router.open) == 1 {
			cancel()
			router.errs[valheim] = context.Canceled
		}
	}
	m.renew(ctx)
	if wait := time.Until(m.due); m.first != 1 || wait > checkTime {
		t.Fatalf("begins with port %d in %s", m.first, wait)
	}

	router.opening, router.errs, router.open = nil, nil, nil
	m.renew(t.Context())
	if !slices.Equal(router.open, []Port{valheim, website, java}) {
		t.Fatalf("got %v open", router.open)
	}
	if ports := m.Last().Ports; len(ports) != 3 || ports[0].Port != java || ports[0].State != StateOpen {
		t.Fatalf("got %v", ports)
	}
}

func TestRouterThatIsAwayIsAskedAgainSoon(t *testing.T) {
	router, away := &fakeRouter{}, error(ErrNoRouter)
	m := manager(t, func(context.Context) (Router, error) { return router, away })
	m.isDue()
	if _, err := m.Set(t.Context(), []Port{java}); err != nil {
		t.Fatal(err)
	}
	if wait := time.Until(m.due); wait <= checkTime {
		t.Fatalf("a router that never answered is asked again in %s", wait)
	}
	away = nil
	m.renew(t.Context())
	away = ErrNoRouter
	m.renew(t.Context())
	if wait := time.Until(m.due); wait > checkTime {
		t.Fatalf("the next renewal is in %s", wait)
	}
}

func TestClosingLeavesTimeForOtherPorts(t *testing.T) {
	router := &fakeRouter{}
	m := manager(t, func(context.Context) (Router, error) { return router, nil })
	if _, err := m.Set(t.Context(), []Port{java}); err != nil {
		t.Fatal(err)
	}
	router.closing = func(ctx context.Context) {
		if deadline, ok := ctx.Deadline(); !ok || time.Until(deadline) > closeTime {
			t.Errorf("closing may take until %s", deadline)
		}
	}
	if _, err := m.Set(t.Context(), []Port{valheim}); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(router.open, []Port{valheim}) {
		t.Fatalf("got %v open", router.open)
	}
}

func TestPortThatCouldNotBeClosedIsStillOpen(t *testing.T) {
	router := &fakeRouter{}
	m := manager(t, func(context.Context) (Router, error) { return router, nil })
	if _, err := m.Set(t.Context(), []Port{java}); err != nil {
		t.Fatal(err)
	}
	router.closes = errors.New("no answer")
	status, err := m.Set(t.Context(), nil)
	if err != nil || !slices.Equal(status.Ports, []Result{{java, StateOpen}}) {
		t.Fatalf("got %v, %v", status.Ports, err)
	}
}

func TestPortsThatWereNotClosedInTimeAreNext(t *testing.T) {
	router := &fakeRouter{}
	m := manager(t, func(context.Context) (Router, error) { return router, nil })
	m.isDue()
	if _, err := m.Set(t.Context(), []Port{java, valheim}); err != nil {
		t.Fatal(err)
	}
	m.saved.Ports = nil
	ctx, cancel := context.WithCancel(t.Context())
	router.closing = func(context.Context) { cancel() }
	router.closes = errors.New("no answer")
	status := m.update(ctx)
	if !slices.Equal(status.Ports, []Result{{java, StateOpen}, {valheim, StateOpen}}) {
		t.Fatalf("got %v", status.Ports)
	}
	if !slices.Equal(m.saved.Opened, []Port{valheim, java}) {
		t.Fatalf("closes %v the next time", m.saved.Opened)
	}
	if wait := time.Until(m.due); wait > checkTime {
		t.Fatalf("the next time is in %s", wait)
	}
}

func TestFailedRenewalIsTriedAgainSoon(t *testing.T) {
	router := &fakeRouter{}
	m := manager(t, func(context.Context) (Router, error) { return router, nil })
	m.isDue()
	if _, err := m.Set(t.Context(), []Port{java}); err != nil {
		t.Fatal(err)
	}
	if wait := time.Until(m.due); wait <= checkTime {
		t.Fatalf("the first renewal is in %s", wait)
	}
	router.errs = map[Port]error{java: errors.New("timeout")}
	m.renew(t.Context())
	if wait := time.Until(m.due); wait > checkTime {
		t.Fatalf("the next renewal is in %s", wait)
	}
}

func TestRouterIsLeftAloneWithoutPorts(t *testing.T) {
	m := manager(t, func(context.Context) (Router, error) {
		t.Error("the router was asked")
		return nil, ErrNoRouter
	})
	m.renew(t.Context())
}

func TestDisabled(t *testing.T) {
	m := manager(t, func(context.Context) (Router, error) {
		t.Error("the router was asked")
		return nil, ErrNoRouter
	})
	config.Set(&config.Configuration{
		AuthenticationToken: "test",
		PortForwarding:      config.PortForwardingConfiguration{Disabled: true},
	})
	if _, err := m.Set(t.Context(), []Port{java}); !errors.Is(err, ErrDisabled) {
		t.Fatalf("got %v", err)
	}
	if _, err := os.Stat(m.path); !os.IsNotExist(err) {
		t.Fatal("the ports were saved")
	}
}

func TestDefaultGateway(t *testing.T) {
	table := `Iface	Destination	Gateway 	Flags	RefCnt	Use	Metric	Mask		MTU	Window	IRTT
wlan0	00000000	0132A8C0	0003	0	0	600	00000000	0	0	0
eth0	00000000	0101A8C0	0003	0	0	100	00000000	0	0	0
eth0	0001A8C0	00000000	0001	0	0	100	00FFFFFF	0	0	0
`
	got, err := defaultGateway(bufio.NewScanner(strings.NewReader(table)))
	if err != nil || got.String() != "192.168.1.1" {
		t.Fatalf("got %v, %v", got, err)
	}
	if _, err := defaultGateway(bufio.NewScanner(strings.NewReader("Iface\n"))); err == nil {
		t.Fatal("found a gateway in an empty table")
	}
}

func TestParseNetworkFile(t *testing.T) {
	got, err := parseNetworkFile("192.168.1.1 192.168.1.20\n")
	if err != nil || got.Router.String() != "192.168.1.1" || got.Machine.String() != "192.168.1.20" {
		t.Fatalf("got %v, %v", got, err)
	}
	for _, content := range []string{"", "192.168.1.1", "router mac", "8.8.8.8 192.168.1.20", "fe80::1 192.168.1.20"} {
		if _, err := parseNetworkFile(content); err == nil {
			t.Errorf("accepted %q", content)
		}
	}
}
