// Package portforward opens ports on the router of a home network, for the ports
// that the Panel asks for. Routers call this UPnP or NAT-PMP, and many have it turned
// off. It says nothing about whether a port can be reached from outside.
package portforward

import (
	"context"
	"encoding/json"
	"net/netip"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"emperror.dev/errors"
	"github.com/apex/log"

	"github.com/pelican/wings/config"
)

const (
	// Interval is how often the ports are renewed. A router that restarted has
	// forgotten them.
	Interval = 10 * time.Minute

	// checkTime is how often is checked whether that is due. Some routers want it
	// sooner.
	checkTime = time.Minute

	// updateTime is how long everything may take together.
	updateTime = 45 * time.Second

	// closeTime is the part of that for closing ports, so that the ones to keep open
	// are always reached.
	closeTime = updateTime / 3
)

// ErrDisabled is returned if the owner of this machine does not allow it.
var ErrDisabled = errors.Sentinel("portforward: disabled in the configuration")

// Port is a port and its protocol, either tcp or udp.
type Port struct {
	Port     int    `json:"port"`
	Protocol string `json:"protocol"`
}

// Valid returns whether the port exists.
func (p Port) Valid() bool {
	return p.Port > 0 && p.Port < 65536 && (p.Protocol == "tcp" || p.Protocol == "udp")
}

// State is what became of a port.
type State string

const (
	// StateOpen is a port that the router forwards to this machine.
	StateOpen State = "open"
	// StateConflict is a port that the router forwards to another device.
	StateConflict State = "conflict"
	// StateRefused is a port that the router does not want to open.
	StateRefused State = "refused"
	// StateFailed is a port that could not be opened for another reason.
	StateFailed State = "failed"
)

// Result is what became of one port.
type Result struct {
	Port
	State State `json:"state"`
}

// Status is what the router said the last time it was asked.
type Status struct {
	// Available is whether the router answers at all.
	Available bool `json:"available"`
	// Protocol is how the router is talked to, "upnp" or "nat-pmp".
	Protocol string `json:"protocol,omitempty"`
	// ExternalIP is the address the router has on its other side. If it is not the
	// one that the internet sees, there is another router behind it, for example the
	// one of an internet provider that shares an address between homes.
	ExternalIP string   `json:"external_ip,omitempty"`
	Ports      []Result `json:"ports"`
}

// saved is what is kept on the disk.
type saved struct {
	// Ports are the ones to keep open.
	Ports []Port `json:"ports"`
	// Opened are the ones that Wings opened, which it has to close again.
	Opened []Port `json:"opened"`
}

// Manager keeps ports open on the router.
type Manager struct {
	path string
	find func(ctx context.Context) (Router, error)

	// mu is held while the router is asked, so that only one thing happens at a time.
	mu     sync.Mutex
	saved  saved
	loaded bool
	// due is when the ports have to be renewed.
	due time.Time
	// first is the port to begin with, if there was no time for all of them.
	first int
	// answered is whether the router answered the last time, so that a change is only
	// logged once.
	answered bool

	// lastMu guards last, which can be read while the router is asked.
	lastMu sync.Mutex
	last   Status
}

// New returns a manager that keeps the ports it is given in a file.
func New() *Manager {
	return &Manager{
		path: config.Get().System.GetPortForwardsPath(),
		find: func(ctx context.Context) (Router, error) {
			network, err := findNetwork()
			if err != nil {
				log.WithField("error", err).Debug("portforward: could not find the router")
				return nil, errors.WithStack(ErrNoRouter)
			}
			return findRouter(ctx, network, mappingName(config.Get().Uuid))
		},
	}
}

// mappingName is shown in the router. Two machines can be behind the same one.
func mappingName(uuid string) string {
	id, _, _ := strings.Cut(uuid, "-")
	return strings.TrimSpace("Wings " + id)
}

// Run renews the ports until the context is canceled.
func (m *Manager) Run(ctx context.Context) {
	ticker := time.NewTicker(checkTime)
	defer ticker.Stop()
	for {
		if m.isDue() {
			m.renew(ctx)
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

func (m *Manager) isDue() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	if time.Now().Before(m.due) {
		return false
	}
	m.due = time.Now().Add(Interval)
	return true
}

// renewIn makes the next renewal come sooner than usual.
func (m *Manager) renewIn(wait time.Duration) {
	if due := time.Now().Add(wait); due.Before(m.due) {
		m.due = due
	}
}

// load reads the ports from before a restart, once. It has to be called with the
// lock held, and nothing may be saved until it worked: the file is the only place
// that knows which ports are still open.
func (m *Manager) load() error {
	if m.loaded {
		return nil
	}
	b, err := os.ReadFile(m.path)
	if err != nil && !os.IsNotExist(err) {
		return errors.Wrap(err, "portforward: failed to read the ports")
	}
	if err == nil {
		var data saved
		if err := json.Unmarshal(b, &data); err != nil {
			return errors.Wrapf(err, "portforward: failed to read the ports in %s", m.path)
		}
		m.saved = data
	}
	m.loaded = true
	return nil
}

// renew does nothing if there is nothing to open or close, so that the router of
// somebody who does not use this is never asked.
func (m *Manager) renew(ctx context.Context) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := m.load(); err != nil {
		log.WithField("error", err).Error("failed to read the ports to open on the router")
		return
	}
	if len(m.saved.Ports) == 0 && len(m.saved.Opened) == 0 {
		return
	}
	if config.Get().PortForwarding.Disabled {
		return
	}
	m.update(ctx)
}

// Set replaces the ports to keep open, and returns what became of each one. Ports
// that are no longer in the list are closed.
func (m *Manager) Set(ctx context.Context, ports []Port) (Status, error) {
	if config.Get().PortForwarding.Disabled {
		return Status{}, errors.WithStack(ErrDisabled)
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := m.load(); err != nil {
		return Status{}, err
	}

	previous := m.saved.Ports
	m.saved.Ports = unique(ports)
	// Before the router is asked, or a restart in between would forget a port.
	if err := m.save(); err != nil {
		m.saved.Ports = previous
		return Status{}, err
	}
	// The Panel may give up waiting, but half of the ports would be of no use.
	return m.update(context.WithoutCancel(ctx)), nil
}

// Last returns what became of the ports the last time, without asking the router.
func (m *Manager) Last() Status {
	m.lastMu.Lock()
	defer m.lastMu.Unlock()
	status := m.last
	status.Ports = append([]Result{}, status.Ports...)
	return status
}

func (m *Manager) update(ctx context.Context) Status {
	status := m.ask(ctx)
	m.lastMu.Lock()
	defer m.lastMu.Unlock()
	m.last = status
	return status
}

// ask opens and closes ports until the router matches the list. It has to be
// called with the lock held.
func (m *Manager) ask(ctx context.Context) Status {
	ctx, cancel := context.WithTimeout(ctx, updateTime)
	defer cancel()

	status := Status{Ports: make([]Result, 0, len(m.saved.Ports))}
	router, err := m.find(ctx)
	if err != nil {
		if m.answered {
			log.WithField("error", err).Warn("the router no longer answers, so its ports can't be renewed")
		}
		m.answered = false
		if len(m.saved.Opened) > 0 {
			// It may only be restarting, and has forgotten its ports then.
			m.renewIn(checkTime)
		}
		for _, port := range m.saved.Ports {
			status.Ports = append(status.Ports, Result{port, StateFailed})
		}
		return status
	}
	m.answered = true
	status.Available, status.Protocol = true, router.Protocol()
	if ip := router.ExternalIP(ctx); ip != (netip.Addr{}) {
		status.ExternalIP = ip.String()
	}

	closing, stop := context.WithTimeout(ctx, closeTime)
	defer stop()
	var opened, waiting, failed []Port
	for _, port := range m.saved.Opened {
		if slices.Contains(m.saved.Ports, port) {
			opened = append(opened, port)
			continue
		}
		if closing.Err() != nil {
			waiting = append(waiting, port)
			status.Ports = append(status.Ports, Result{port, StateOpen})
			continue
		}
		if err := router.Close(closing, port); err != nil {
			// It is tried again the next time, and open until then.
			failed = append(failed, port)
			status.Ports = append(status.Ports, Result{port, StateOpen})
			log.WithFields(log.Fields{"port": port, "error": err}).Warn("failed to close a port on the router")
			continue
		}
		log.WithField("port", port).Info("closed a port on the router")
	}
	// The ones that there was no time for are the first to be closed the next time.
	opened = slices.Concat(opened, waiting, failed)
	if len(waiting)+len(failed) > 0 {
		m.renewIn(checkTime)
	}

	// Remembered before they are opened, or a restart in between would leave a port
	// open that nobody closes.
	before := opened
	opened = unique(append(slices.Clone(opened), m.saved.Ports...))
	if err := m.remember(opened); err != nil {
		log.WithField("error", err).Error("failed to remember the ports to open on the router")
		for _, port := range m.saved.Ports {
			status.Ports = append(status.Ports, Result{port, StateFailed})
		}
		return status
	}

	results := make([]Result, len(m.saved.Ports))
	for i, port := range m.saved.Ports {
		results[i] = Result{port, StateFailed}
	}
	for n := range results {
		i := (m.first + n) % len(results)
		port := results[i].Port
		granted, err := router.Open(ctx, port)
		if err != nil && ctx.Err() != nil {
			// The next time begins here, so that the last ports get their turn too.
			m.first = i
			m.renewIn(checkTime)
			break
		}
		switch {
		case err == nil && granted > 0:
			m.renewIn(granted / 2)
			if !slices.Contains(before, port) {
				log.WithField("port", port).Info("opened a port on the router")
			}
		case errors.Is(err, ErrRefused) && slices.Contains(before, port):
			// Only the renewal was refused, so it can still be open.
		case err == nil, errors.Is(err, ErrConflict), errors.Is(err, ErrRefused):
			// It is not ours to close. After any other error it could be open.
			opened = slices.DeleteFunc(opened, func(p Port) bool { return p == port })
		case slices.Contains(before, port):
			// It may run out before the usual renewal.
			m.renewIn(checkTime)
		}
		results[i].State = stateOf(err)
		if err != nil {
			log.WithFields(log.Fields{"port": port, "error": err}).Debug("failed to open a port on the router")
		}
	}

	status.Ports = append(status.Ports, results...)

	if err := m.remember(opened); err != nil {
		log.WithField("error", err).Error("failed to remember the ports that are open on the router")
	}
	return status
}

// remember saves which ports Wings may have open on the router.
func (m *Manager) remember(opened []Port) error {
	if slices.Equal(opened, m.saved.Opened) {
		return nil
	}
	previous := m.saved.Opened
	m.saved.Opened = slices.Clone(opened)
	if err := m.save(); err != nil {
		m.saved.Opened = previous
		return err
	}
	return nil
}

func stateOf(err error) State {
	switch {
	case err == nil:
		return StateOpen
	case errors.Is(err, ErrConflict):
		return StateConflict
	case errors.Is(err, ErrRefused):
		return StateRefused
	}
	return StateFailed
}

// save replaces the file at once, so that it is never half written.
func (m *Manager) save() error {
	b, err := json.Marshal(m.saved)
	if err != nil {
		return errors.WithStack(err)
	}
	temporary := m.path + ".tmp"
	if err := os.WriteFile(temporary, b, 0o600); err != nil {
		return errors.Wrap(err, "portforward: failed to save the ports")
	}
	return errors.Wrap(os.Rename(temporary, m.path), "portforward: failed to save the ports")
}

func unique(ports []Port) []Port {
	result := make([]Port, 0, len(ports))
	for _, port := range ports {
		if !slices.Contains(result, port) {
			result = append(result, port)
		}
	}
	return result
}

// String returns the port like "25565/tcp".
func (p Port) String() string {
	return strconv.Itoa(p.Port) + "/" + p.Protocol
}
