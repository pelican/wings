package config

import (
	"encoding/base64"
	"net/netip"
	"net/url"
	"sort"
	"strings"
	"sync"

	"github.com/apex/log"
	"github.com/distribution/reference"
	"github.com/goccy/go-json"
	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/registry"
)

type dockerNetworkInterfaces struct {
	V4 struct {
		Subnet  string `default:"172.18.0.0/16"`
		Gateway string `default:"172.18.0.1"`
	}
	V6 struct {
		Subnet  string `default:"fdba:17c8:6c94::/64"`
		Gateway string `default:"fdba:17c8:6c94::1011"`
	}
}

type DockerNetworkConfiguration struct {
	// The interface that should be used to create the network. Must not conflict
	// with any other interfaces in use by Docker or on the system.
	Interface string `default:"172.18.0.1" json:"interface" yaml:"interface"`

	// The DNS settings for containers.
	Dns []string `default:"[\"1.1.1.1\", \"1.0.0.1\"]"`

	// The name of the network to use. If this network already exists it will not
	// be created. If it is not found, a new network will be created using the interface
	// defined.
	Name       string                  `default:"pelican_nw"`
	ISPN       bool                    `default:"false" yaml:"ispn"`
	IPv6       bool                    `default:"true" yaml:"IPv6"`
	Driver     string                  `default:"bridge"`
	Mode       string                  `default:"pelican_nw" yaml:"network_mode"`
	IsInternal bool                    `default:"false" yaml:"is_internal"`
	EnableICC  bool                    `default:"true" yaml:"enable_icc"`
	NetworkMTU int64                   `default:"1500" yaml:"network_mtu"`
	Interfaces dockerNetworkInterfaces `yaml:"interfaces"`
}

var warnedDns sync.Map

// DnsAddrs returns the configured DNS servers as addresses for the Docker API.
// Entries that are not valid IP addresses are logged and skipped.
func (c DockerNetworkConfiguration) DnsAddrs() []netip.Addr {
	out := make([]netip.Addr, 0, len(c.Dns))
	for _, v := range c.Dns {
		addr, err := netip.ParseAddr(strings.TrimSpace(v))
		if err != nil {
			// This runs on every container create, so only warn once per value.
			if _, seen := warnedDns.LoadOrStore(v, struct{}{}); !seen {
				log.WithField("dns", v).WithField("error", err).Warn("skipping invalid DNS server in docker network configuration")
			}
			continue
		}
		out = append(out, addr)
	}
	return out
}

const (
	// ContainerNamingUuid names server containers after the UUID of the server.
	ContainerNamingUuid = "uuid"
	// ContainerNamingName names server containers after the name of the server,
	// followed by the first part of its UUID.
	ContainerNamingName = "name"
)

// DockerConfiguration defines the docker configuration used by the daemon when
// interacting with containers and networks on the system.
type DockerConfiguration struct {
	// Network configuration that should be used when creating a new network
	// for containers run through the daemon.
	Network DockerNetworkConfiguration `json:"network" yaml:"network"`

	// Domainname is the Docker domainname for all containers.
	Domainname string `default:"" json:"domainname" yaml:"domainname"`

	// ContainerNaming controls how server containers are named. By default this is
	// "uuid", which uses the UUID of the server. Setting it to "name" uses the name of
	// the server followed by its short UUID, making containers easier to recognize in
	// other Docker tools. A change to this setting, or to the name of a server, applies
	// the next time that server is started.
	//
	// Versions of Wings without this setting cannot find or remove containers that are
	// named after their server. Before downgrading, stop all servers and then remove their
	// containers, which does not affect server files:
	//
	//	docker ps -aq --filter label=pelican.server.uuid | xargs -r docker rm
	ContainerNaming string `default:"uuid" json:"container_naming" yaml:"container_naming"`

	// Registries .
	Registries map[string]RegistryConfiguration `json:"registries" yaml:"registries"`

	// TmpfsSize specifies the size for the /tmp directory mounted into containers. Please be
	// aware that Docker utilizes the host's system memory for this value, and that we do not
	// keep track of the space used there, so avoid allocating too much to a server.
	TmpfsSize uint `default:"100" json:"tmpfs_size" yaml:"tmpfs_size"`

	// ContainerPidLimit sets the total number of processes that can be active in a container
	// at any given moment. This is a security concern in shared-hosting environments where a
	// malicious process could create enough processes to cause the host node to run out of
	// available pids and crash.
	ContainerPidLimit int64 `default:"512" json:"container_pid_limit" yaml:"container_pid_limit"`

	// InstallerLimits defines the limits on the installer containers that prevents a server's
	// installation process from unintentionally consuming more resources than expected. This
	// is used in conjunction with the server's defined limits. Whichever value is higher will
	// take precedence in the installer containers.
	InstallerLimits struct {
		Memory int64 `default:"1024" json:"memory" yaml:"memory"`
		Cpu    int64 `default:"100" json:"cpu" yaml:"cpu"`
	} `json:"installer_limits" yaml:"installer_limits"`

	// CpuPeriod is the length of a CFS scheduling window in microseconds. Server
	// quotas scale with it, so the configured CPU limits stay the same. A shorter
	// period reduces the worst case throttle latency at the cost of additional
	// scheduler overhead.
	CpuPeriod int64 `default:"100000" json:"cpu_period" yaml:"cpu_period"`

	// CpuBurst allows containers to bank unused CFS quota within a period and spend
	// it on short spikes without raising their long term CPU limit. Percent sizes the
	// burst relative to a server's quota and is capped at 100 by the kernel. Requires
	// Linux 5.14 or newer, it is skipped silently otherwise.
	CpuBurst struct {
		Enabled bool  `default:"true" json:"enabled" yaml:"enabled"`
		Percent int64 `default:"100" json:"percent" yaml:"percent"`
	} `json:"cpu_burst" yaml:"cpu_burst"`

	// CpuShares is the relative CFS weight of server containers when the host is
	// fully saturated, it limits nothing on an idle host. Zero leaves containers
	// at the engine default. Wings historically set 1024, which cgroup v2 converts
	// to less than half of the default weight, set that value to restore the old
	// bias towards host system services.
	CpuShares int64 `default:"0" json:"cpu_shares" yaml:"cpu_shares"`

	// Overhead controls the memory overhead given to all containers to circumvent certain
	// software such as the JVM not staying below the maximum memory limit.
	Overhead Overhead `json:"overhead" yaml:"overhead"`

	UsePerformantInspect bool `default:"true" json:"use_performant_inspect" yaml:"use_performant_inspect"`

	// Sets the user namespace mode for the container when user namespace remapping option is
	// enabled.
	//
	// If the value is blank, the daemon's user namespace remapping configuration is used,
	// if the value is "host", then the pelican containers are started with user namespace
	// remapping disabled
	UsernsMode string `default:"" json:"userns_mode" yaml:"userns_mode"`

	// Sets the IPS that the user is able to bind to
	SystemIps []string `default:"[]" json:"system_ips" yaml:"system_ips"`

	LogConfig DockerLogConfiguration `json:"log_config" yaml:"log_config"`
}

// DockerLogConfiguration is the Docker logging driver, and its options, used for
// server and installation containers.
type DockerLogConfiguration struct {
	Type   string            `default:"local" json:"type" yaml:"type"`
	Config map[string]string `default:"{\"max-size\":\"5m\",\"max-file\":\"1\",\"compress\":\"false\",\"mode\":\"non-blocking\"}" json:"config" yaml:"config"`
}

// UnmarshalYAML decodes the logging configuration without leaking the default
// options of the "local" driver into the options of a different driver. Those
// defaults are populated before the configuration file is decoded, and decoding
// into the existing map would merge them with the user's options, which other
// drivers (fluentd, loki, ...) reject as unknown log options.
//
// Options for the "local" driver are still merged with the defaults so existing
// configurations that only override some of them keep working.
func (l *DockerLogConfiguration) UnmarshalYAML(unmarshal func(interface{}) error) error {
	raw := struct {
		Type   string            `yaml:"type"`
		Config map[string]string `yaml:"config"`
	}{Type: l.Type}
	if err := unmarshal(&raw); err != nil {
		return err
	}

	if raw.Type == "local" {
		merged := make(map[string]string, len(l.Config)+len(raw.Config))
		for k, v := range l.Config {
			merged[k] = v
		}
		for k, v := range raw.Config {
			merged[k] = v
		}
		l.Config = merged
	} else {
		l.Config = raw.Config
	}
	l.Type = raw.Type
	return nil
}

// CpuPeriodMicroseconds returns the configured CFS period clamped to the range
// the kernel accepts.
func (c DockerConfiguration) CpuPeriodMicroseconds() int64 {
	return min(max(c.CpuPeriod, 1_000), 1_000_000)
}

func (c DockerConfiguration) ContainerLogConfig() container.LogConfig {
	if c.LogConfig.Type == "" {
		return container.LogConfig{}
	}

	return container.LogConfig{
		Type:   c.LogConfig.Type,
		Config: c.LogConfig.Config,
	}
}

// RegistryCredentialsForImage returns registry credentials for an image only
// when the configured registry and image reference share the same registry
// identity.
func (c DockerConfiguration) RegistryCredentialsForImage(img string) (string, *RegistryConfiguration) {
	named, err := reference.ParseNormalizedNamed(img)
	if err != nil {
		return "", nil
	}

	imageDomain := strings.ToLower(reference.Domain(named))
	imagePath := reference.Path(named)
	var matchedRegistry string
	var matchedCredentials RegistryConfiguration
	matchedScore := -1

	for registry, cfg := range c.Registries {
		domain, path, ok := parseDockerRegistryReference(registry)
		if !ok || domain != imageDomain || !registryPathMatchesImage(path, imagePath) {
			continue
		}

		score := len(domain) + len(path)
		if score > matchedScore {
			matchedRegistry = registry
			matchedCredentials = cfg
			matchedScore = score
		}
	}

	if matchedScore == -1 {
		return "", nil
	}

	return matchedRegistry, &matchedCredentials
}

func parseDockerRegistryReference(registry string) (string, string, bool) {
	registry = strings.TrimSpace(registry)
	if registry == "" {
		return "", "", false
	}

	if u, err := url.Parse(registry); err == nil && u.Host != "" {
		p := strings.Trim(u.Path, "/")
		if p == "" || p == "v1" || p == "v2" {
			registry = u.Host
		} else {
			registry = u.Host + "/" + p
		}
	}

	registry = strings.Trim(registry, "/")
	if registry == "" {
		return "", "", false
	}

	hasPath := strings.Contains(registry, "/")
	ref := registry
	if !hasPath {
		ref += "/wings"
	}

	named, err := reference.ParseNormalizedNamed(ref)
	if err != nil {
		return "", "", false
	}

	path := ""
	if hasPath {
		path = reference.Path(named)
	}
	domain := strings.ToLower(reference.Domain(named))
	if domain == "docker.io" && (path == "v1" || path == "v2") {
		path = ""
	}

	return domain, path, true
}

func registryPathMatchesImage(registryPath string, imagePath string) bool {
	if registryPath == "" {
		return true
	}

	return imagePath == registryPath || strings.HasPrefix(imagePath, registryPath+"/")
}

// RegistryConfiguration defines the authentication credentials for a given
// Docker registry.
type RegistryConfiguration struct {
	Username string `yaml:"username"`
	Password string `yaml:"password"`
}

// Base64 returns the authentication for a given registry as a base64 encoded
// string value.
func (c RegistryConfiguration) Base64() (string, error) {
	b, err := json.Marshal(registry.AuthConfig{
		Username: c.Username,
		Password: c.Password,
	})
	if err != nil {
		return "", err
	}
	return base64.URLEncoding.EncodeToString(b), nil
}

// Overhead controls the memory overhead given to all containers to circumvent certain
// software such as the JVM not staying below the maximum memory limit.
type Overhead struct {
	// Override controls if the overhead limits should be overridden by the values in the config file.
	Override bool `default:"false" json:"override" yaml:"override"`

	// DefaultMultiplier sets the default multiplier for if no Multipliers are able to be applied.
	DefaultMultiplier float64 `default:"1.05" json:"default_multiplier" yaml:"default_multiplier"`

	// Multipliers allows overriding DefaultMultiplier depending on the amount of memory
	// configured for a server.
	//
	// Default values (used if Override is `false`)
	// - Less than 2048 MB of memory, multiplier of 1.15 (15%)
	// - Less than 4096 MB of memory, multiplier of 1.10 (10%)
	// - Otherwise, multiplier of 1.05 (5%) - specified in DefaultMultiplier
	//
	// If the defaults were specified in the config they would look like:
	// ```yaml
	// multipliers:
	//   2048: 1.15
	//   4096: 1.10
	// ```
	Multipliers map[int]float64 `json:"multipliers" yaml:"multipliers"`
}

func (o Overhead) GetMultiplier(memoryLimit int64) float64 {
	// Default multiplier values.
	if !o.Override {
		if memoryLimit <= 2048 {
			return 1.15
		} else if memoryLimit <= 4096 {
			return 1.10
		}
		return 1.05
	}

	// This plucks the keys of the Multipliers map, so they can be sorted from
	// smallest to largest in order to correctly apply the proper multiplier.
	i := 0
	multipliers := make([]int, len(o.Multipliers))
	for k := range o.Multipliers {
		multipliers[i] = k
		i++
	}
	sort.Ints(multipliers)

	// Loop through the memory values in order (smallest to largest)
	for _, m := range multipliers {
		// If the server's memory limit exceeds the modifier's limit, don't apply it.
		if memoryLimit > int64(m) {
			continue
		}
		return o.Multipliers[m]
	}

	return o.DefaultMultiplier
}
