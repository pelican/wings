package server

import (
	"encoding/json"
	"maps"
	"sync"

	"github.com/pelican/wings/environment"
)

// ServerNameLabel is the container label holding the name of the server, so that
// containers can be told apart in other Docker tools.
const ServerNameLabel = "pelican.server.name"

type EggConfiguration struct {
	// The internal UUID of the Egg on the Panel.
	ID string `json:"id"`

	// Maintains a list of files that are blacklisted for opening/editing/downloading
	// or basically any type of access on the server by any user. This is NOT the same
	// as a per-user denylist, this is defined at the Egg level.
	FileDenylist []string `json:"file_denylist"`

	// Features is a map of feature identifiers to a list of console output strings
	// that should trigger a match (e.g., for things like EULA prompts).
	Features map[string][]string `json:"features"`
}

func (egg *EggConfiguration) UnmarshalJSON(b []byte) (err error) {
	type Alias EggConfiguration
	var AliasEggConfiguration Alias

	// try unmarshalling first
	if err := json.Unmarshal(b, &AliasEggConfiguration); err != nil {
		egg.Features = nil
	} else {
		egg.Features = AliasEggConfiguration.Features
	}

	egg.ID = AliasEggConfiguration.ID
	egg.FileDenylist = AliasEggConfiguration.FileDenylist

	return nil
}

type ConfigurationMeta struct {
	Name        string `json:"name"`
	Description string `json:"description"`
}

// Configuration is the configuration of a server, as provided by the Panel. The
// values are kept in an embedded struct so that a new configuration can replace
// them without also overwriting the mutex that guards them.
type Configuration struct {
	mu sync.RWMutex

	configurationData
}

type configurationData struct {
	// P_ID is the database id from the panel that is guaranteed to be unique
	// this is being used for quotas
	Pid int `json:"id"`

	// The unique identifier for the server that should be used when referencing
	// it against the Panel API (and internally). This will be used when naming
	// docker containers as well as in log output.
	Uuid string `json:"uuid"`

	Meta ConfigurationMeta `json:"meta"`

	// Whether or not the server is in a suspended state. Suspended servers cannot
	// be started or modified except in certain scenarios by an admin user.
	Suspended bool `json:"suspended"`

	// The command that should be used when booting up the server instance.
	Invocation string `json:"invocation"`

	// By default this is false, however if selected within the Panel while installing or re-installing a
	// server, specific installation scripts will be skipped for the server process.
	SkipEggScripts bool `json:"skip_egg_scripts"`

	// An array of environment variables that should be passed along to the running
	// server process.
	EnvVars environment.Variables `json:"environment"`

	// Labels is a map of container labels that should be applied to the running server process.
	Labels map[string]string `json:"labels"`

	Allocations           environment.Allocations `json:"allocations"`
	Build                 environment.Limits      `json:"build"`
	CrashDetectionEnabled bool                    `json:"crash_detection_enabled"`
	Mounts                []Mount                 `json:"mounts"`
	Egg                   EggConfiguration        `json:"egg,omitempty"`

	Container struct {
		// Defines the Docker image that will be used for this server
		Image string `json:"image,omitempty"`
	} `json:"container,omitempty"`
}

func (s *Server) Config() *Configuration {
	s.cfg.mu.RLock()
	defer s.cfg.mu.RUnlock()
	return &s.cfg
}

// snapshot returns a copy of the configuration that is read while holding the
// lock, so it is consistent and safe to use without holding the lock.
func (c *Configuration) snapshot() Configuration {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return Configuration{configurationData: c.configurationData}
}

// ContainerLabels returns the labels set for the server on the Panel, along with
// the label holding its name.
func (c *Configuration) ContainerLabels() map[string]string {
	c.mu.RLock()
	defer c.mu.RUnlock()

	labels := make(map[string]string, len(c.Labels)+1)
	maps.Copy(labels, c.Labels)
	labels[ServerNameLabel] = c.Meta.Name
	return labels
}

// DiskSpace returns the amount of disk space available to a server in bytes.
func (s *Server) DiskSpace() int64 {
	s.cfg.mu.RLock()
	defer s.cfg.mu.RUnlock()
	return s.cfg.Build.DiskSpace * 1024.0 * 1024.0
}

func (s *Server) MemoryLimit() int64 {
	s.cfg.mu.RLock()
	defer s.cfg.mu.RUnlock()
	return s.cfg.Build.MemoryLimit
}

func (c *Configuration) GetUuid() string {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.Uuid
}

func (c *Configuration) GetPID() int {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.Pid
}

func (c *Configuration) SetSuspended(s bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.Suspended = s
}

// SwapSuspended atomically sets the suspended flag under c.mu and returns its
// previous value.
func (c *Configuration) SwapSuspended(s bool) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	prev := c.Suspended
	c.Suspended = s
	return prev
}
