package server

import (
	"context"
	"crypto/tls"
	"fmt"
	"io"
	"os"
	"runtime"
	"sync"
	"time"

	"emperror.dev/errors"
	"github.com/apex/log"
	"github.com/gammazero/workerpool"
	"github.com/goccy/go-json"
	"github.com/pelican/wings/config"
	"github.com/pelican/wings/environment"
	"github.com/pelican/wings/remote"
	"github.com/pelican/wings/server/filesystem"
	"github.com/pelican/wings/server/filesystem/quotas"
)

type Manager struct {
	mu      sync.RWMutex
	client  remote.Client
	servers []*Server

	// envFactory builds the process environment for every server initialized
	// through this manager. Defaults to DockerEnvironmentFactory.
	envFactory EnvironmentFactory
	// installer runs installation scripts for servers initialized through this
	// manager. Defaults to the Docker based installer.
	installer Installer
	// transfersIntoExisting lets an incoming transfer fill a server the manager
	// already has, see WithTransfersIntoExistingServers.
	transfersIntoExisting bool
	// restoreTLSConfig returns the TLS configuration of a backup restore
	// download, see WithRestoreTLSConfig.
	restoreTLSConfig func() *tls.Config
}

// ManagerOption configures optional behaviour of a Manager.
type ManagerOption func(m *Manager)

// WithEnvironmentFactory sets the factory used to create the process
// environment of every server initialized by the manager. When not set, the
// Docker environment is used.
func WithEnvironmentFactory(f EnvironmentFactory) ManagerOption {
	return func(m *Manager) {
		m.envFactory = f
	}
}

// WithInstaller sets the installer used to run installation scripts for every
// server initialized by the manager. When not set, scripts run in a Docker
// container.
func WithInstaller(i Installer) ManagerOption {
	return func(m *Manager) {
		m.installer = i
	}
}

// WithTransfersIntoExistingServers lets an incoming transfer fill a server the
// manager already has, instead of refusing it. It is meant for embedders that
// create the server before the transfer arrives. The server must be offline and
// not busy, and its data directory empty; the transfer holds the server's power
// lock while it runs (see Server.LockForIncomingTransfer). A failed transfer
// keeps the server and its environment, empties the data directory again and
// removes the backups the transfer received.
func WithTransfersIntoExistingServers() ManagerOption {
	return func(m *Manager) {
		m.transfersIntoExisting = true
	}
}

// WithRestoreTLSConfig sets the TLS configuration a backup restore uses to
// download its archive, for embedders whose download links lead to hosts that
// a private CA certifies. f is called for every restore, so a configuration
// that follows a CA bundle on disk is current for each download. When not set,
// or when f returns nil, the restore client keeps http.DefaultTransport's TLS
// configuration. The restore client's address checks apply either way.
func WithRestoreTLSConfig(f func() *tls.Config) ManagerOption {
	return func(m *Manager) {
		m.restoreTLSConfig = f
	}
}

// RestoreTLSConfig returns the TLS configuration for the next backup restore
// download, or nil for the default, see WithRestoreTLSConfig.
func (m *Manager) RestoreTLSConfig() *tls.Config {
	if m.restoreTLSConfig == nil {
		return nil
	}
	return m.restoreTLSConfig()
}

// TransfersIntoExistingServers reports whether an incoming transfer may fill a
// server the manager already has, see WithTransfersIntoExistingServers.
func (m *Manager) TransfersIntoExistingServers() bool {
	return m.transfersIntoExisting
}

// NewManager returns a new server manager instance. This will boot up all the
// servers that are currently present on the filesystem and set them into the
// manager.
func NewManager(ctx context.Context, client remote.Client, opts ...ManagerOption) (*Manager, error) {
	m := NewEmptyManager(client, opts...)
	if err := m.init(ctx); err != nil {
		return nil, err
	}
	return m, nil
}

// NewEmptyManager returns a new empty manager collection without actually
// loading any of the servers from the disk. This allows the caller to set their
// own servers into the collection as needed.
func NewEmptyManager(client remote.Client, opts ...ManagerOption) *Manager {
	m := &Manager{client: client}
	for _, opt := range opts {
		opt(m)
	}
	return m
}

// Client returns the HTTP client interface that allows interaction with the
// Panel API.
func (m *Manager) Client() remote.Client {
	return m.client
}

// Len returns the count of servers stored in the manager instance.
func (m *Manager) Len() int {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return len(m.servers)
}

// Keys returns all of the server UUIDs stored in the manager set.
func (m *Manager) Keys() []string {
	m.mu.RLock()
	defer m.mu.RUnlock()
	keys := make([]string, len(m.servers))
	for i, s := range m.servers {
		keys[i] = s.ID()
	}
	return keys
}

// Put replaces all the current values in the collection with the value that
// is passed through.
func (m *Manager) Put(s []*Server) {
	m.mu.Lock()
	m.servers = s
	m.mu.Unlock()
}

// All returns all the items in the collection.
func (m *Manager) All() []*Server {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.servers
}

// Add adds an item to the collection store.
func (m *Manager) Add(s *Server) {
	m.mu.Lock()
	m.servers = append(m.servers, s)
	m.mu.Unlock()
}

// AddIfMissing adds an item to the collection store unless a server with the
// same ID is already present, returning false if it was not added.
func (m *Manager) AddIfMissing(s *Server) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, v := range m.servers {
		if v.ID() == s.ID() {
			return false
		}
	}
	m.servers = append(m.servers, s)
	return true
}

// Get returns a single server instance and a boolean value indicating if it was
// found in the global collection or not.
func (m *Manager) Get(uuid string) (*Server, bool) {
	match := m.Find(func(server *Server) bool {
		return server.ID() == uuid
	})
	return match, match != nil
}

// Filter returns only those items matching the filter criteria.
func (m *Manager) Filter(filter func(match *Server) bool) []*Server {
	m.mu.RLock()
	defer m.mu.RUnlock()
	r := make([]*Server, 0)
	for _, v := range m.servers {
		if filter(v) {
			r = append(r, v)
		}
	}
	return r
}

// Find returns a single element from the collection matching the filter. If
// nothing is found a nil result is returned.
func (m *Manager) Find(filter func(match *Server) bool) *Server {
	m.mu.RLock()
	defer m.mu.RUnlock()
	for _, v := range m.servers {
		if filter(v) {
			return v
		}
	}
	return nil
}

// Remove removes all items from the collection that match the filter function.
func (m *Manager) Remove(filter func(match *Server) bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	r := make([]*Server, 0)
	for _, v := range m.servers {
		if !filter(v) {
			r = append(r, v)
		}
	}
	m.servers = r
}

// PersistStates writes the current environment states to the disk for each
// server. This is generally called at a specific interval defined in the root
// runner command to avoid hammering disk I/O when tons of server switch states
// at once. It is fine if this file falls slightly out of sync, it is just here
// to make recovering from an unexpected system reboot a little easier.
func (m *Manager) PersistStates() error {
	states := map[string]string{}
	for _, s := range m.All() {
		states[s.ID()] = s.Environment.State()
		if s.startPending.Load() {
			// Wings starts the server when it is back.
			states[s.ID()] = environment.ProcessRunningState
		}
	}
	data, err := json.Marshal(states)
	if err != nil {
		return errors.WithStack(err)
	}
	if err := os.WriteFile(config.Get().System.GetStatesPath(), data, 0o600); err != nil {
		return errors.WithStack(err)
	}
	return nil
}

// ReadStates returns the state of the servers.
func (m *Manager) ReadStates() (map[string]string, error) {
	f, err := os.OpenFile(config.Get().System.GetStatesPath(), os.O_RDONLY|os.O_CREATE, 0o600)
	if err != nil {
		return nil, errors.WithStack(err)
	}
	defer f.Close()
	var states map[string]string
	if err := json.NewDecoder(f).Decode(&states); err != nil && err != io.EOF {
		return nil, errors.WithStack(err)
	}
	out := make(map[string]string, 0)
	// Only return states for servers that we're currently tracking in the system.
	for id, state := range states {
		if _, ok := m.Get(id); ok {
			out[id] = state
		}
	}
	return out, nil
}

// InitServer initializes the server with the given uuid using a data byte
// array. This will be marshaled into the given struct using a YAML marshaler.
// This will also configure the given environment for a server.
//
// The configuration returned by the Panel must be for the requested server,
// since its UUID is used to build paths on the host.
func (m *Manager) InitServer(uuid string, data remote.ServerConfigurationResponse) (*Server, error) {
	s, err := New(m.client)
	if err != nil {
		return nil, err
	}

	// Setup the base server configuration data which will be used for all of the
	// remaining functionality in this call.
	if err = s.SyncWithConfiguration(data); err != nil {
		return nil, errors.WithStackIf(err)
	}
	if s.ID() != uuid {
		return nil, errors.New("server: configuration returned by the Panel is for a different server")
	}

	d, err := s.EnsureDataDirectoryExists()
	if err != nil {
		return nil, err
	}

	fs, err := filesystem.New(d, s.DiskSpace(), s.Config().Egg.FileDenylist)
	if err != nil {
		return nil, err
	}

	s.fs = fs

	// Close the filesystem root again if the server cannot be initialized, so that
	// the file descriptor is not leaked.
	initialized := false
	defer func() {
		if !initialized {
			_ = fs.Close()
		}
	}()

	// if quotas are enabled ensure quotas are configured
	if config.Get().System.Quotas.Enabled {
		if err = quotas.AddQuota(s.Config().Pid, s.Config().Uuid); err != nil {
			return nil, errors.WithStackIf(err)
		}
	}

	settings := environment.Settings{
		Mounts:      s.Mounts(),
		Allocations: s.cfg.Allocations,
		Limits:      s.cfg.Build,
		Labels:      s.cfg.ContainerLabels(),
	}

	envCfg := environment.NewConfiguration(settings, s.GetEnvironmentVariables())

	// Build the process environment through the configured factory. The default
	// is the Docker environment, alternative environments are registered with
	// WithEnvironmentFactory.
	factory := m.envFactory
	if factory == nil {
		factory = DockerEnvironmentFactory
	}
	if env, err := factory(s, envCfg); err != nil {
		return nil, err
	} else {
		s.Environment = env
		s.installer = m.installer
		s.StartEventListeners()
	}

	// If the server's data directory exists, force disk usage calculation.
	if _, err := os.Stat(s.Filesystem().Path()); err == nil {
		s.Filesystem().HasSpaceAvailable(true)
	}

	initialized = true
	return s, nil
}

// initializeFromRemoteSource iterates over a given directory and loads all
// the servers listed before returning them to the calling function.
func (m *Manager) init(ctx context.Context) error {
	log.Info("fetching list of servers from API")
	servers, err := m.client.GetServers(ctx, config.Get().RemoteQuery.BootServersPerPage)
	if err != nil {
		if !remote.IsRequestError(err) {
			return errors.WithStackIf(err)
		}
		return errors.WrapIf(err, "manager: failed to retrieve server configurations")
	}

	start := time.Now()
	log.WithField("total_configs", len(servers)).Info("processing servers returned by the API")

	pool := workerpool.New(runtime.NumCPU())
	log.Debugf("using %d workerpools to instantiate server instances", runtime.NumCPU())
	for _, data := range servers {
		pool.Submit(func() {
			// Parse the json.RawMessage into an expected struct value. We do this here so that a single broken
			// server does not cause the entire boot process to hang, and allows us to show more useful error
			// messaging in the output.
			d := remote.ServerConfigurationResponse{
				Settings: data.Settings,
			}
			log.WithField("server", data.Uuid).Info("creating new server object from API response")
			if err := json.Unmarshal(data.ProcessConfiguration, &d.ProcessConfiguration); err != nil {
				log.WithField("server", data.Uuid).WithField("error", err).Error("failed to parse server configuration from API response, skipping...")
				return
			}
			s, err := m.InitServer(data.Uuid, d)
			if err != nil {
				log.WithField("server", data.Uuid).WithField("error", err).Error("failed to load server, skipping...")
				return
			}
			if !m.AddIfMissing(s) {
				s.Discard()
				log.WithField("server", data.Uuid).Error("server was returned by the API more than once, skipping...")
			}
		})
	}

	// Wait until we've processed all the configuration files in the directory
	// before continuing.
	pool.StopWait()

	diff := time.Now().Sub(start)
	log.WithField("duration", fmt.Sprintf("%s", diff)).Info("finished processing server configurations")

	return nil
}
