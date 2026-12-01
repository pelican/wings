//go:build unix

package system

import (
	"context"
	"fmt"
	"net"
	"net/netip"
	"regexp"
	"runtime"
	"strings"

	"golang.org/x/sys/unix"

	"emperror.dev/errors"
	"github.com/containerd/errdefs"
	"github.com/moby/moby/api/types/image"
	"github.com/moby/moby/api/types/network"

	"github.com/acobaugh/osrelease"

	"github.com/moby/moby/api/types/system"
	"github.com/moby/moby/client"
	"github.com/moby/moby/client/pkg/versions"
	"github.com/shirou/gopsutil/v3/cpu"
	"github.com/shirou/gopsutil/v3/disk"
	"github.com/shirou/gopsutil/v3/load"
	"github.com/shirou/gopsutil/v3/mem"
)

type Information struct {
	Version string            `json:"version"`
	Docker  DockerInformation `json:"docker"`
	System  System            `json:"system"`
}

type DockerInformation struct {
	Version    string           `json:"version"`
	Cgroups    DockerCgroups    `json:"cgroups"`
	Containers DockerContainers `json:"containers"`
	Storage    DockerStorage    `json:"storage"`
	Runc       DockerRunc       `json:"runc"`
}

type DockerCgroups struct {
	Driver  string `json:"driver"`
	Version string `json:"version"`
}

type DockerContainers struct {
	Total   int `json:"total"`
	Running int `json:"running"`
	Paused  int `json:"paused"`
	Stopped int `json:"stopped"`
}

type DockerStorage struct {
	Driver     string `json:"driver"`
	Filesystem string `json:"filesystem"`
}

type DockerRunc struct {
	Version string `json:"version"`
}

type System struct {
	Architecture  string `json:"architecture"`
	CPUThreads    int    `json:"cpu_threads"`
	MemoryBytes   int64  `json:"memory_bytes"`
	KernelVersion string `json:"kernel_version"`
	OS            string `json:"os"`
	OSType        string `json:"os_type"`
}

type IpAddresses struct {
	IpAddresses []string `json:"ip_addresses"`
}

type DiskInfo struct {
	Device     string   `json:"device"`
	Mountpoint string   `json:"mountpoint"`
	TotalSpace uint64   `json:"total_space"`
	UsedSpace  uint64   `json:"used_space"`
	Tags       []string `json:"tags"`
}

type Utilization struct {
	MemoryTotal uint64     `json:"memory_total"`
	MemoryUsed  uint64     `json:"memory_used"`
	SwapTotal   uint64     `json:"swap_total"`
	SwapUsed    uint64     `json:"swap_used"`
	LoadAvg1    float64    `json:"load_average1"`
	LoadAvg5    float64    `json:"load_average5"`
	LoadAvg15   float64    `json:"load_average15"`
	CpuPercent  float64    `json:"cpu_percent"`
	DiskTotal   uint64     `json:"disk_total"`
	DiskUsed    uint64     `json:"disk_used"`
	DiskDetails []DiskInfo `json:"disk_details"`
}

type DockerDiskUsage struct {
	ContainersSize int64 `json:"containers_size"`
	ImagesTotal    int   `json:"images_total"`
	ImagesActive   int64 `json:"images_active"`
	ImagesSize     int64 `json:"images_size"`
	BuildCacheSize int64 `json:"build_cache_size"`
}

type DockerNetwork struct {
	ID          string `json:"id"`
	Name        string `json:"name"`
	IPv4Enabled bool   `json:"ipv4_enabled"`
	IPv6Enabled bool   `json:"ipv6_enabled"`
	IPv4Range   string `json:"ipv4_range"`
	IPv6Range   string `json:"ipv6_range"`
	IPv4Gateway string `json:"ipv4_gateway"`
	IPv6Gateway string `json:"ipv6_gateway"`
}

func GetSystemInformation() (*Information, error) {
	k, err := KernelVersion()
	if err != nil {
		return nil, err
	}

	version, info, err := GetDockerInfo(context.Background())
	if err != nil {
		return nil, err
	}

	var os string
	if runtime.GOOS == "darwin" {
		os = "macOS"
	} else {
		release, err := osrelease.Read()
		if err != nil {
			return nil, err
		}
		if release["PRETTY_NAME"] != "" {
			os = release["PRETTY_NAME"]
		} else if release["NAME"] != "" {
			os = release["NAME"]
		} else {
			os = info.OperatingSystem
		}
	}

	var filesystem string
	for _, v := range info.DriverStatus {
		if v[0] != "Backing Filesystem" {
			continue
		}
		filesystem = v[1]
		break
	}

	return &Information{
		Version: Version,
		Docker: DockerInformation{
			Version: version.Version,
			Cgroups: DockerCgroups{
				Driver:  info.CgroupDriver,
				Version: info.CgroupVersion,
			},
			Containers: DockerContainers{
				Total:   info.Containers,
				Running: info.ContainersRunning,
				Paused:  info.ContainersPaused,
				Stopped: info.ContainersStopped,
			},
			Storage: DockerStorage{
				Driver:     info.Driver,
				Filesystem: filesystem,
			},
			Runc: DockerRunc{
				Version: info.RuncCommit.ID,
			},
		},
		System: System{
			Architecture:  runtime.GOARCH,
			CPUThreads:    runtime.NumCPU(),
			MemoryBytes:   info.MemTotal,
			KernelVersion: k,
			OS:            os,
			OSType:        runtime.GOOS,
		},
	}, nil
}

func GetSystemIps() ([]string, error) {
	var ip_addrs []string
	iface_addrs, err := net.InterfaceAddrs()
	if err != nil {
		return nil, err
	}
	for _, addr := range iface_addrs {
		ipNet, valid := addr.(*net.IPNet)
		if valid && !ipNet.IP.IsLoopback() && (len(ipNet.IP) == net.IPv6len && !ipNet.IP.IsLinkLocalUnicast()) {
			ip_addrs = append(ip_addrs, ipNet.IP.String())
		}
	}
	return ip_addrs, nil
}

// getDiskForPath finds the mountpoint where the given path is stored
func getDiskForPath(path string, partitions []disk.PartitionStat) (string, string, error) {
	var stat unix.Statfs_t
	if err := unix.Statfs(path, &stat); err != nil {
		return "", "", err
	}

	for _, part := range partitions {
		var pStat unix.Statfs_t
		if err := unix.Statfs(part.Mountpoint, &pStat); err != nil {
			continue
		}
		if stat.Fsid == pStat.Fsid {
			return part.Device, part.Mountpoint, nil
		}
	}

	return "", "", nil // No error, but couldn't find the disk
}

// Gets the system release name.
func getSystemName() (string, error) {
	if runtime.GOOS == "darwin" {
		return "darwin", nil
	}
	// use osrelease to get release version and ID
	release, err := osrelease.Read()
	if err != nil {
		return "", err
	}
	return release["ID"], nil
}

func GetSystemUtilization(root, logs, data, archive, backup, temp string) (*Utilization, error) {
	c, err := cpu.Percent(0, false)
	if err != nil {
		return nil, err
	}
	m, err := mem.VirtualMemory()
	if err != nil {
		return nil, err
	}
	s, err := mem.SwapMemory()
	if err != nil {
		return nil, err
	}
	l, err := load.Avg()
	if err != nil {
		return nil, err
	}

	// Define paths to check with their tags
	paths := map[string]string{
		"Root":    root,
		"Logs":    logs,
		"Data":    data,
		"Archive": archive,
		"Backup":  backup,
		"Temp":    temp,
	}

	partitions, err := disk.Partitions(false)
	if err != nil {
		return nil, err
	}

	sysName, err := getSystemName()
	if err != nil {
		return nil, err
	}

	// We are in docker
	runningInContainer := (sysName == "distroless")

	diskMap := make(map[string]*DiskInfo)
	seenDevices := make(map[string]bool)
	var totalDiskSpace uint64
	var usedDiskSpace uint64

	// Collect disk usage from valid partitions and avoid overcounting
	for _, partition := range partitions {
		// Skip pseudo or irrelevant filesystems
		if strings.HasPrefix(partition.Fstype, "tmpfs") ||
			strings.HasPrefix(partition.Fstype, "devtmpfs") ||
			(strings.HasPrefix(partition.Fstype, "overlay") && !runningInContainer) ||
			strings.HasPrefix(partition.Fstype, "squashfs") ||
			partition.Fstype == "" {
			continue
		}

		// Avoid counting the same physical device multiple times
		if _, seen := seenDevices[partition.Device]; seen {
			continue
		}

		usage, err := disk.Usage(partition.Mountpoint)
		if err != nil {
			continue
		}

		totalDiskSpace += usage.Total
		usedDiskSpace += usage.Used
		seenDevices[partition.Device] = true

		diskMap[partition.Mountpoint] = &DiskInfo{
			Device:     partition.Device,
			Mountpoint: partition.Mountpoint,
			TotalSpace: usage.Total,
			UsedSpace:  usage.Used,
			Tags:       []string{},
		}
	}

	// Add tags to corresponding disks based on paths
	for tag, path := range paths {
		_, mountpoint, err := getDiskForPath(path, partitions)
		if err == nil && mountpoint != "" {
			if disk, exists := diskMap[mountpoint]; exists {
				disk.Tags = append(disk.Tags, tag)
			}
		}
	}

	// Convert disk map to slice for return
	var diskDetails []DiskInfo
	for _, disk := range diskMap {
		diskDetails = append(diskDetails, *disk)
	}

	return &Utilization{
		MemoryTotal: m.Total,
		MemoryUsed:  m.Used,
		SwapTotal:   s.Total,
		SwapUsed:    s.Used,
		CpuPercent:  c[0],
		LoadAvg1:    l.Load1,
		LoadAvg5:    l.Load5,
		LoadAvg15:   l.Load15,
		DiskTotal:   totalDiskSpace,
		DiskUsed:    usedDiskSpace,
		DiskDetails: diskDetails,
	}, nil
}

func GetDockerNetworks(ctx context.Context) ([]DockerNetwork, error) {
	c, err := client.New(client.FromEnv)
	if err != nil {
		return []DockerNetwork{}, err
	}
	defer c.Close()

	nets, err := c.NetworkList(ctx, client.NetworkListOptions{})
	if err != nil {
		return []DockerNetwork{}, err
	}

	out := make([]DockerNetwork, len(nets.Items))
	ipv4Supported := apiVersionAtLeast(c, minEnableIPv4API)
	for i := range nets.Items {
		out[i] = dockerNetworkInfo(&nets.Items[i].Network, ipv4Supported)
	}

	return out, nil
}

// DockerNetworkCreate is the request to create a network. Validate must be
// called before it is passed on.
type DockerNetworkCreate struct {
	// Name of the network, matching Docker's network naming rules.
	Name string `json:"name"`

	// Driver of the network. Defaults to bridge.
	Driver string `json:"driver"`

	// EnableIPv4 defaults to enabled, EnableIPv6 defaults to disabled.
	EnableIPv4 *bool `json:"enable_ipv4"`
	EnableIPv6 *bool `json:"enable_ipv6"`

	// IPv4Range and IPv6Range are the subnets to assign addresses from, with
	// an optional gateway inside them.
	IPv4Range   string `json:"ipv4_range"`
	IPv4Gateway string `json:"ipv4_gateway"`
	IPv6Range   string `json:"ipv6_range"`
	IPv6Gateway string `json:"ipv6_gateway"`

	// Internal restricts the network to containers on it.
	Internal bool `json:"internal"`

	// Attachable allows regular containers to attach to the network on swarm
	// workers.
	Attachable bool `json:"attachable"`

	// Options are driver specific, for example an MTU for the bridge driver.
	Options map[string]string `json:"options"`
}

var (
	networkNamePattern   = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_.-]*$`)
	networkDriverPattern = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_.\-/]*$`)
)

const (
	maxNetworkNameLength = 255
	maxNetworkOptions    = 32
	maxNetworkOptionSize = 128
)

// Validate checks the request and fills in its defaults.
func (c *DockerNetworkCreate) Validate() error {
	c.Name = strings.TrimSpace(c.Name)
	if len(c.Name) > maxNetworkNameLength || !networkNamePattern.MatchString(c.Name) {
		return fmt.Errorf("invalid network name %q, expected letters, digits, '_', '.' or '-'", c.Name)
	}

	c.Driver = strings.TrimSpace(c.Driver)
	if c.Driver == "" {
		c.Driver = "bridge"
	} else if len(c.Driver) > maxNetworkNameLength || !networkDriverPattern.MatchString(c.Driver) {
		return fmt.Errorf("invalid network driver %q", c.Driver)
	}

	// Normalise the address fields so a whitespace-only value counts as unset,
	// the same as the creation path reads them.
	c.IPv4Range = strings.TrimSpace(c.IPv4Range)
	c.IPv4Gateway = strings.TrimSpace(c.IPv4Gateway)
	c.IPv6Range = strings.TrimSpace(c.IPv6Range)
	c.IPv6Gateway = strings.TrimSpace(c.IPv6Gateway)

	if err := validateNetworkRange("ipv4", c.IPv4Range, c.IPv4Gateway, c.IPv4Enabled()); err != nil {
		return err
	}
	if err := validateNetworkRange("ipv6", c.IPv6Range, c.IPv6Gateway, c.IPv6Enabled()); err != nil {
		return err
	}

	if len(c.Options) > maxNetworkOptions {
		return fmt.Errorf("at most %d network options are supported", maxNetworkOptions)
	}
	for key, value := range c.Options {
		if strings.TrimSpace(key) == "" || len(key) > maxNetworkOptionSize || len(value) > maxNetworkOptionSize {
			return fmt.Errorf("invalid network option %q", key)
		}
	}

	return nil
}

// IPv4Enabled reports whether IPv4 is enabled, which it is by default.
func (c *DockerNetworkCreate) IPv4Enabled() bool {
	return c.EnableIPv4 == nil || *c.EnableIPv4
}

// IPv6Enabled reports whether IPv6 is enabled, which it is not by default.
func (c *DockerNetworkCreate) IPv6Enabled() bool {
	return c.EnableIPv6 != nil && *c.EnableIPv6
}

// validateNetworkRange checks that a subnet and gateway are valid for the
// family and that both are meaningful for the enabled families.
func validateNetworkRange(family, subnet, gateway string, enabled bool) error {
	subnet, gateway = strings.TrimSpace(subnet), strings.TrimSpace(gateway)
	if subnet == "" {
		if gateway != "" {
			return fmt.Errorf("%s_gateway requires %s_range", family, family)
		}
		return nil
	}
	if !enabled {
		return fmt.Errorf("%s_range was given but %s is disabled", family, family)
	}

	prefix, err := netip.ParsePrefix(subnet)
	if err != nil {
		return fmt.Errorf("invalid %s_range %q: %w", family, subnet, err)
	}
	if (family == "ipv4") != prefix.Addr().Is4() {
		return fmt.Errorf("%s_range %q is not %s", family, subnet, family)
	}

	if gateway != "" {
		addr, err := netip.ParseAddr(gateway)
		if err != nil {
			return fmt.Errorf("invalid %s_gateway %q: %w", family, gateway, err)
		}
		if (family == "ipv4") != addr.Is4() {
			return fmt.Errorf("%s_gateway %q is not %s", family, gateway, family)
		}
		if !prefix.Contains(addr) {
			return fmt.Errorf("%s_gateway %q is outside %s_range %q", family, gateway, family, subnet)
		}
	}

	return nil
}

// CreateDockerNetwork creates the network described by req, which must have
// been validated, and returns it as the daemon describes it.
func CreateDockerNetwork(ctx context.Context, req DockerNetworkCreate) (DockerNetwork, error) {
	c, err := client.New(client.FromEnv)
	if err != nil {
		return DockerNetwork{}, err
	}
	defer c.Close()

	enableIPv4, enableIPv6 := req.IPv4Enabled(), req.IPv6Enabled()
	create := client.NetworkCreateOptions{
		Driver:     req.Driver,
		EnableIPv4: &enableIPv4,
		EnableIPv6: &enableIPv6,
		Internal:   req.Internal,
		Attachable: req.Attachable,
		Options:    req.Options,
	}

	var ipam []network.IPAMConfig
	for _, r := range []struct{ subnet, gateway string }{
		{req.IPv4Range, req.IPv4Gateway},
		{req.IPv6Range, req.IPv6Gateway},
	} {
		if r.subnet == "" {
			continue
		}
		prefix, err := netip.ParsePrefix(strings.TrimSpace(r.subnet))
		if err != nil {
			return DockerNetwork{}, err
		}
		pool := network.IPAMConfig{Subnet: prefix}
		if r.gateway != "" {
			if pool.Gateway, err = netip.ParseAddr(strings.TrimSpace(r.gateway)); err != nil {
				return DockerNetwork{}, err
			}
		}
		ipam = append(ipam, pool)
	}
	if len(ipam) > 0 {
		// Without a config Docker assigns a subnet from its default pools.
		create.IPAM = &network.IPAM{Config: ipam}
	}

	res, err := c.NetworkCreate(ctx, req.Name, create)
	if err != nil {
		return DockerNetwork{}, err
	}

	inspect, err := c.NetworkInspect(ctx, res.ID, client.NetworkInspectOptions{})
	if err != nil {
		return DockerNetwork{}, err
	}
	return dockerNetworkInfo(&inspect.Network.Network, apiVersionAtLeast(c, minEnableIPv4API)), nil
}

// DockerNetworkIdentity returns the ID and name of the network with the given
// name or ID.
func DockerNetworkIdentity(ctx context.Context, idOrName string) (id, name string, err error) {
	c, err := client.New(client.FromEnv)
	if err != nil {
		return "", "", err
	}
	defer c.Close()

	inspect, err := c.NetworkInspect(ctx, idOrName, client.NetworkInspectOptions{})
	if err != nil {
		return "", "", err
	}
	return inspect.Network.ID, inspect.Network.Name, nil
}

// DeleteDockerNetwork removes the network with the given name or ID.
func DeleteDockerNetwork(ctx context.Context, idOrName string) error {
	if strings.TrimSpace(idOrName) == "" {
		return errors.Wrap(errdefs.ErrInvalidArgument, "system: no network given")
	}

	c, err := client.New(client.FromEnv)
	if err != nil {
		return err
	}
	defer c.Close()

	_, err = c.NetworkRemove(ctx, idOrName, client.NetworkRemoveOptions{})
	return err
}

// minEnableIPv4API is the first API version that accepts and reports a disabled
// IPv4 stack on a network. Below it, every network has IPv4.
const minEnableIPv4API = "1.48"

// apiVersionAtLeast reports whether the daemon negotiated an API version of at
// least min. Until the first request has been made the client reports its own
// maximum version rather than the daemon's, so only trust this after a request.
func apiVersionAtLeast(c *client.Client, min string) bool {
	return !versions.LessThan(c.ClientVersion(), min)
}

// dockerNetworkInfo maps a network to its API representation. Before API 1.48
// the daemon cannot report a disabled IPv4 stack, so IPv4 is assumed there.
func dockerNetworkInfo(nw *network.Network, ipv4Supported bool) DockerNetwork {
	target := DockerNetwork{
		ID:          nw.ID,
		Name:        nw.Name,
		IPv4Enabled: nw.EnableIPv4 || !ipv4Supported,
		IPv6Enabled: nw.EnableIPv6,
	}

	for _, cfg := range nw.IPAM.Config {
		if cfg.Subnet.IsValid() {
			if cfg.Subnet.Addr().Is4() {
				target.IPv4Range = cfg.Subnet.String()
			} else if cfg.Subnet.Addr().Is6() {
				target.IPv6Range = cfg.Subnet.String()
			}
		}
		if cfg.Gateway.IsValid() {
			if cfg.Gateway.Is4() {
				target.IPv4Gateway = cfg.Gateway.String()
			} else if cfg.Gateway.Is6() {
				target.IPv6Gateway = cfg.Gateway.String()
			}
		}
	}

	return target
}

func GetDockerDiskUsage(ctx context.Context) (*DockerDiskUsage, error) {
	// TODO: find a way to re-use the client from the docker environment.
	c, err := client.New(client.FromEnv)
	if err != nil {
		return &DockerDiskUsage{}, err
	}
	defer c.Close()

	d, err := c.DiskUsage(ctx, client.DiskUsageOptions{
		Containers: true,
		Images:     true,
		BuildCache: true,
	})
	if err != nil {
		return &DockerDiskUsage{}, err
	}

	return &DockerDiskUsage{
		ImagesTotal:    int(d.Images.TotalCount),
		ImagesActive:   d.Images.ActiveCount,
		ImagesSize:     d.Images.TotalSize,
		ContainersSize: d.Containers.TotalSize,
		BuildCacheSize: d.BuildCache.TotalSize,
	}, nil
}

func PruneDockerImages(ctx context.Context) (image.PruneReport, error) {
	// TODO: find a way to re-use the client from the docker environment.
	c, err := client.New(client.FromEnv)
	if err != nil {
		return image.PruneReport{}, err
	}
	defer c.Close()

	prune, err := c.ImagePrune(ctx, client.ImagePruneOptions{})
	if err != nil {
		return image.PruneReport{}, err
	}
	return prune.Report, nil
}

func GetDockerInfo(ctx context.Context) (client.ServerVersionResult, system.Info, error) {
	// TODO: find a way to re-use the client from the docker environment.
	c, err := client.New(client.FromEnv)
	if err != nil {
		return client.ServerVersionResult{}, system.Info{}, err
	}
	defer c.Close()

	dockerVersion, err := c.ServerVersion(ctx, client.ServerVersionOptions{})
	if err != nil {
		return client.ServerVersionResult{}, system.Info{}, err
	}

	dockerInfo, err := c.Info(ctx, client.InfoOptions{})
	if err != nil {
		return client.ServerVersionResult{}, system.Info{}, err
	}

	return dockerVersion, dockerInfo.Info, nil
}
