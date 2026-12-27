// Package portcheck lets the Panel find out whether ports are forwarded to this
// machine. Wings cannot see that by itself, as somebody has to connect from
// outside of the network. For a short time a container answers on the ports, and
// whoever connects to them can tell from the answer that it came from here.
//
// The ports are published by Docker, like the ports of a server, so that a
// firewall treats them the same way and it works if Wings runs in a container.
package portcheck

import (
	"archive/tar"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"debug/elf"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"runtime"
	"slices"
	"strings"
	"sync"
	"time"

	"emperror.dev/errors"
	"github.com/apex/log"
	cerrdefs "github.com/containerd/errdefs"
	"github.com/google/uuid"
	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/network"
	"github.com/moby/moby/client"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"

	"github.com/pelican/wings/config"
	"github.com/pelican/wings/environment"
)

const (
	// CommandName is the hidden command that runs in the container.
	CommandName = "port-responder"
	// KeyVariable is the environment variable with the key for the answers.
	KeyVariable = "PORT_RESPONDER_KEY"

	imageName  = "pelican-port-responder:latest"
	hashLabel  = "WingsHash"
	executable = "/proc/self/exe"

	// startTimeout is the time all the containers of a check have to start.
	startTimeout = 20 * time.Second
	// readyTimeout is the time a started container has to listen on its ports.
	readyTimeout = 5 * time.Second
	// removeTimeout is the time a container has to be removed.
	removeTimeout = 10 * time.Second
)

// ErrNotSupported is returned if the ports cannot be checked on this machine.
var ErrNotSupported = errors.Sentinel("portcheck: not supported on this machine")

// Result says whether a port is answered during the check. It is not if
// something else uses it, for example a running server.
type Result struct {
	Port
	Ready bool `json:"ready"`
}

// Check is a check that is in progress.
type Check struct {
	ID    string   `json:"id"`
	Key   string   `json:"key"`
	Ports []Result `json:"ports"`

	containers []string
	timer      *time.Timer
}

var (
	mu     sync.Mutex
	checks = map[string]*Check{}
)

// Start answers on the ports that are not in use until Stop is called, or until
// the duration is over.
func Start(ctx context.Context, ports []Port, duration time.Duration) (*Check, error) {
	// The responder gets the ports of its container, which only match the ones of
	// the machine if Docker publishes them.
	if config.Get().Docker.Network.Driver == "macvlan" {
		return nil, errors.WithStack(ErrNotSupported)
	}
	cli, err := environment.Docker()
	if err != nil {
		return nil, err
	}

	mu.Lock()
	defer mu.Unlock()
	ctx, cancel := context.WithTimeout(ctx, startTimeout)
	defer cancel()

	if err := ensureImage(ctx, cli); err != nil {
		return nil, err
	}

	key := make([]byte, 32)
	if _, err := rand.Read(key); err != nil {
		return nil, errors.WithStack(err)
	}
	c := &Check{ID: uuid.NewString(), Key: hex.EncodeToString(key)}

	id, err := run(ctx, cli, c.Key, ports, duration)
	if err == nil {
		c.containers = append(c.containers, id)
	}
	for _, port := range ports {
		ready := err == nil
		// A single port that is in use keeps the whole container from starting, so
		// find out which ones are free.
		if err != nil && len(ports) > 1 {
			id, perr := run(ctx, cli, c.Key, []Port{port}, duration)
			if ready = perr == nil; ready {
				c.containers = append(c.containers, id)
			} else {
				log.WithField("port", port.String()).WithField("error", perr).Debug("portcheck: port is not available")
			}
		}
		c.Ports = append(c.Ports, Result{Port: port, Ready: ready})
	}
	if err != nil && ctx.Err() != nil {
		c.remove()
		return nil, errors.WrapIf(err, "portcheck: could not start in time")
	}

	checks[c.ID] = c
	c.timer = time.AfterFunc(duration, func() { Stop(c.ID) })
	return c, nil
}

// Stop ends a check, and returns false if it had already ended.
func Stop(id string) bool {
	mu.Lock()
	defer mu.Unlock()
	c, ok := checks[id]
	if ok {
		c.remove()
	}
	return ok
}

// Release ends all the checks that use one of the ports, so that a server can
// start on them.
func Release(ports []int) {
	mu.Lock()
	defer mu.Unlock()
	for _, c := range checks {
		if slices.ContainsFunc(c.Ports, func(r Result) bool { return r.Ready && slices.Contains(ports, r.Port.Port) }) {
			c.remove()
		}
	}
}

// remove deletes the containers of the check. The lock must be held.
func (c *Check) remove() {
	delete(checks, c.ID)
	if c.timer != nil {
		c.timer.Stop()
	}
	cli, err := environment.Docker()
	if err != nil {
		return
	}
	for _, id := range c.containers {
		removeContainer(cli, id)
	}
}

func removeContainer(cli *client.Client, id string) {
	ctx, cancel := context.WithTimeout(context.Background(), removeTimeout)
	defer cancel()
	if _, err := cli.ContainerRemove(ctx, id, client.ContainerRemoveOptions{Force: true}); err != nil && !cerrdefs.IsNotFound(err) && !cerrdefs.IsConflict(err) {
		log.WithField("container_id", id).WithField("error", err).Warn("portcheck: failed to remove container")
	}
}

// run starts a container that answers on the ports, and returns once it does.
func run(ctx context.Context, cli *client.Client, key string, ports []Port, duration time.Duration) (string, error) {
	bindings, err := portBindings(ports)
	if err != nil {
		return "", err
	}
	exposed := network.PortSet{}
	for port := range bindings {
		exposed[port] = struct{}{}
	}

	// It also ends by itself, in case Wings is stopped before it can remove it.
	args := []string{"/wings", CommandName, "--duration", (duration + removeTimeout).String()}
	for _, port := range ports {
		args = append(args, port.String())
	}

	cfg := config.Get()
	pids := int64(64)
	created, err := cli.ContainerCreate(ctx, client.ContainerCreateOptions{
		Config: &container.Config{
			Image:        imageName,
			Entrypoint:   args,
			Env:          []string{KeyVariable + "=" + key},
			User:         "65534:65534",
			ExposedPorts: exposed,
			AttachStdout: true,
			Labels:       map[string]string{"Service": "Pelican", "ContainerType": "port_responder"},
		},
		HostConfig: &container.HostConfig{
			AutoRemove:     true,
			PortBindings:   bindings,
			NetworkMode:    container.NetworkMode(cfg.Docker.Network.Mode),
			UsernsMode:     container.UsernsMode(cfg.Docker.UsernsMode),
			LogConfig:      cfg.Docker.ContainerLogConfig(),
			ReadonlyRootfs: true,
			SecurityOpt:    []string{"no-new-privileges"},
			CapDrop:        []string{"ALL"},
			Resources:      container.Resources{Memory: 128 << 20, PidsLimit: &pids},
		},
	})
	if err != nil {
		return "", errors.WrapIf(err, "portcheck: failed to create container")
	}

	if err := startAndWait(ctx, cli, created.ID); err != nil {
		removeContainer(cli, created.ID)
		return "", err
	}
	return created.ID, nil
}

func startAndWait(ctx context.Context, cli *client.Client, id string) error {
	stream, err := cli.ContainerAttach(ctx, id, client.ContainerAttachOptions{Stream: true, Stdout: true})
	if err != nil {
		return errors.WrapIf(err, "portcheck: failed to attach to container")
	}
	defer stream.Close()
	if _, err := cli.ContainerStart(ctx, id, client.ContainerStartOptions{}); err != nil {
		return errors.WrapIf(err, "portcheck: failed to start container")
	}

	_ = stream.Conn.SetReadDeadline(time.Now().Add(readyTimeout))
	// Docker puts a header of 8 bytes in front of the output.
	if _, err := stream.Reader.Discard(8); err != nil {
		return errors.WrapIf(err, "portcheck: container has no output")
	}
	line, err := stream.Reader.ReadString('\n')
	if err != nil || strings.TrimSpace(line) != readyLine {
		return errors.Errorf("portcheck: container is not listening: %s", strings.TrimSpace(line))
	}
	return nil
}

// portBindings publishes the ports the same way as the ones of a server.
func portBindings(ports []Port) (network.PortMap, error) {
	allocations := environment.Allocations{Mappings: map[string][]int{}}
	for _, port := range ports {
		allocations.Mappings[port.IP] = append(allocations.Mappings[port.IP], port.Port)
	}
	all, err := allocations.DockerBindings()
	if err != nil {
		return nil, err
	}

	out := network.PortMap{}
	for _, port := range ports {
		p, err := network.ParsePort(port.String())
		if err != nil {
			return nil, errors.WithStack(err)
		}
		// The bindings of a server have both protocols, and list a port twice if it
		// is asked for with both.
		for _, binding := range all[p] {
			if !slices.Contains(out[p], binding) {
				out[p] = append(out[p], binding)
			}
		}
	}
	return out, nil
}

// ensureImage makes an image with nothing but the running Wings executable in it,
// so that nothing has to be downloaded.
func ensureImage(ctx context.Context, cli *client.Client) error {
	hash, err := executableHash()
	if err != nil {
		return err
	}

	old, err := cli.ImageInspect(ctx, imageName)
	if err != nil && !cerrdefs.IsNotFound(err) {
		return errors.WrapIf(err, "portcheck: failed to inspect image")
	}
	if err == nil && old.Config != nil && old.Config.Labels[hashLabel] == hash {
		return nil
	}

	f, err := os.Open(executable)
	if err != nil {
		return errors.WithStack(err)
	}
	defer f.Close()
	r, w := io.Pipe()
	defer r.Close()
	go func() { _ = w.CloseWithError(writeImage(w, f)) }()

	res, err := cli.ImageImport(ctx, client.ImageImportSource{Source: r, SourceName: "-"}, imageName, client.ImageImportOptions{
		Changes:  []string{fmt.Sprintf("LABEL %s=%s", hashLabel, hash)},
		Platform: ocispec.Platform{OS: "linux", Architecture: runtime.GOARCH},
	})
	if err != nil {
		return errors.WrapIf(err, "portcheck: failed to import image")
	}
	defer res.Close()
	for decoder := json.NewDecoder(res); ; {
		var message struct {
			Error string `json:"error"`
		}
		if err := decoder.Decode(&message); errors.Is(err, io.EOF) {
			break
		} else if err != nil {
			return errors.WrapIf(err, "portcheck: failed to import image")
		}
		if message.Error != "" {
			return errors.Errorf("portcheck: failed to import image: %s", message.Error)
		}
	}

	// The image of an older version of Wings has no name anymore.
	if old.ID != "" {
		if _, err := cli.ImageRemove(ctx, old.ID, client.ImageRemoveOptions{}); err != nil && !cerrdefs.IsNotFound(err) {
			log.WithField("error", err).Debug("portcheck: failed to remove the previous image")
		}
	}
	return nil
}

// executableHash returns the hash of the running executable, which does not
// change if the file is replaced by an update.
var executableHash = sync.OnceValues(func() (string, error) {
	f, err := os.Open(executable)
	if err != nil {
		return "", errors.WithStack(err)
	}
	defer f.Close()

	// The image has no libraries, so only a static build runs in it. That is how
	// releases are built.
	binary, err := elf.NewFile(f)
	if err != nil {
		return "", errors.WithStack(err)
	}
	if libraries, err := binary.ImportedLibraries(); err != nil || len(libraries) > 0 {
		return "", errors.WithMessage(ErrNotSupported, "wings was built with CGO enabled")
	}

	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", errors.WithStack(err)
	}
	return hex.EncodeToString(h.Sum(nil)), nil
})

func writeImage(w io.Writer, f *os.File) error {
	st, err := f.Stat()
	if err != nil {
		return err
	}
	t := tar.NewWriter(w)
	if err := t.WriteHeader(&tar.Header{Name: "wings", Mode: 0o755, Size: st.Size(), Typeflag: tar.TypeReg}); err != nil {
		return err
	}
	if _, err := io.Copy(t, f); err != nil {
		return err
	}
	return t.Close()
}
