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

	typeLabel = "ContainerType"
	typeValue = "port_responder"

	// startTimeout is the time all the containers of a check have to start.
	startTimeout = 20 * time.Second
	// readyTimeout is the time a started container has to listen on its ports.
	readyTimeout = 5 * time.Second
	// removeTimeout is the time a container has to be removed.
	removeTimeout = 10 * time.Second
	// reserveTimeout is how long a server that starts keeps trying to remove one.
	reserveTimeout = 5 * time.Second
)

var (
	// ErrNotSupported is returned if the ports cannot be checked on this machine.
	ErrNotSupported = errors.Sentinel("portcheck: not supported on this machine")
	// ErrInterrupted is returned if a server starts on one of the ports before the
	// check is ready.
	ErrInterrupted = errors.Sentinel("portcheck: a server is starting on one of the ports")
)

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

	// cancel stops the containers from being started.
	cancel context.CancelFunc
	// uses has the ports the check may have containers on, and ended says that it
	// is over. Both are guarded by mu.
	uses  []int
	ended bool

	// work is held while containers are started or removed. It can take a while,
	// so mu is never held at the same time, except to look something up.
	work       sync.Mutex
	containers []string
	timer      *time.Timer
	// stuck says that a container that does not answer could not be removed.
	stuck bool
}

var (
	mu sync.Mutex
	// checks has all the checks that may still have containers.
	checks = map[string]*Check{}
	// reserved counts the servers that are starting on a port.
	reserved = map[int]int{}

	imageMu sync.Mutex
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

	ctx, cancel := context.WithTimeout(ctx, startTimeout)
	defer cancel()
	if err := ensureImage(ctx, cli); err != nil {
		return nil, err
	}

	key := make([]byte, 32)
	if _, err := rand.Read(key); err != nil {
		return nil, errors.WithStack(err)
	}
	c := &Check{ID: uuid.NewString(), Key: hex.EncodeToString(key), cancel: cancel}
	c.work.Lock()
	defer c.work.Unlock()

	ready := c.start(ctx, cli, c.register(ports), duration)
	for _, port := range ports {
		c.Ports = append(c.Ports, Result{Port: port, Ready: slices.Contains(ready, port)})
	}

	if !c.started(ctx, ready) {
		c.remove()
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			return nil, errors.WrapIf(ctx.Err(), "portcheck: could not start in time")
		}
		return nil, errors.WithStack(ErrInterrupted)
	}
	c.timer = time.AfterFunc(duration, func() { c.end() })
	return c, nil
}

// register adds the check, and returns the ports no server is starting on.
func (c *Check) register(ports []Port) []Port {
	mu.Lock()
	defer mu.Unlock()
	var free []Port
	for _, port := range ports {
		if reserved[port.Port] == 0 {
			free = append(free, port)
			c.uses = append(c.uses, port.Port)
		}
	}
	checks[c.ID] = c
	return free
}

// started keeps only the ports that are answered as the ones in use. It returns
// false if the check was over before that.
func (c *Check) started(ctx context.Context, ready []Port) bool {
	mu.Lock()
	defer mu.Unlock()
	if c.ended || ctx.Err() != nil {
		c.ended = true
		return false
	}
	if c.stuck {
		// That one may be on any of the ports.
		return true
	}
	c.uses = nil
	for _, port := range ready {
		c.uses = append(c.uses, port.Port)
	}
	return true
}

// start starts the containers, and returns the ports they answer on.
func (c *Check) start(ctx context.Context, cli *client.Client, ports []Port, duration time.Duration) []Port {
	bindings := map[Port]network.PortBinding{}
	var published []Port
	for _, port := range ports {
		binding, ok, err := portBinding(port)
		if err != nil {
			log.WithField("port", port.String()).WithField("error", err).Warn("portcheck: port cannot be published")
		}
		if ok {
			bindings[port] = binding
			published = append(published, port)
		}
	}
	if len(published) == 0 {
		return nil
	}

	err := c.run(ctx, cli, published, bindings, duration)
	if err == nil {
		return published
	}
	if len(published) == 1 {
		log.WithField("port", published[0].String()).WithField("error", err).Debug("portcheck: port is not available")
		return nil
	}

	// A single port that is in use keeps the whole container from starting, so
	// find out which ones are free.
	var ready []Port
	for _, port := range published {
		if ctx.Err() != nil {
			break
		}
		if err := c.run(ctx, cli, []Port{port}, bindings, duration); err != nil {
			log.WithField("port", port.String()).WithField("error", err).Debug("portcheck: port is not available")
			continue
		}
		ready = append(ready, port)
	}
	return ready
}

// Stop ends a check, and returns false if it had already ended.
func Stop(id string) bool {
	mu.Lock()
	c, ok := checks[id]
	mu.Unlock()
	return ok && c.end()
}

// Reserve ends all the checks that use one of the ports, on any address, so that
// a server can start on them. New checks leave the ports alone until the returned
// function is called.
func Reserve(ports []int) func() {
	mu.Lock()
	var conflicts []*Check
	for _, c := range checks {
		if slices.ContainsFunc(c.uses, func(port int) bool { return slices.Contains(ports, port) }) {
			conflicts = append(conflicts, c)
		}
	}
	for _, port := range ports {
		reserved[port]++
	}
	mu.Unlock()

	var wg sync.WaitGroup
	for _, c := range conflicts {
		wg.Go(func() {
			// Docker refuses to start the server while a container is on its port.
			for giveUp := time.Now().Add(reserveTimeout); ; time.Sleep(250 * time.Millisecond) {
				c.end()
				if c.isRemoved() || time.Now().After(giveUp) {
					return
				}
			}
		})
	}
	wg.Wait()

	return func() {
		mu.Lock()
		defer mu.Unlock()
		for _, port := range ports {
			if reserved[port]--; reserved[port] <= 0 {
				delete(reserved, port)
			}
		}
	}
}

// RemoveLeftovers removes the containers of checks that were in progress when
// Wings was stopped, as nothing else knows about them.
func RemoveLeftovers(ctx context.Context) error {
	cli, err := environment.Docker()
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, removeTimeout)
	defer cancel()
	found, err := cli.ContainerList(ctx, client.ContainerListOptions{
		All:     true,
		Filters: make(client.Filters).Add("label", typeLabel+"="+typeValue),
	})
	if err != nil {
		return errors.WrapIf(err, "portcheck: failed to list containers")
	}
	for _, item := range found.Items {
		err = errors.Append(err, removeContainer(cli, item.ID))
	}
	return err
}

// end ends the check, and returns false if it had already ended. Even then it
// removes the containers that could not be removed before.
func (c *Check) end() bool {
	mu.Lock()
	first := !c.ended
	c.ended = true
	mu.Unlock()

	c.cancel()
	c.work.Lock()
	defer c.work.Unlock()
	c.remove()
	return first
}

// remove deletes the containers of the check, and tries again later if that
// fails. The work lock must be held.
func (c *Check) remove() {
	if c.timer != nil {
		c.timer.Stop()
	}
	c.containers = slices.DeleteFunc(c.containers, func(name string) bool {
		cli, err := environment.Docker()
		if err == nil {
			err = removeContainer(cli, name)
		}
		if err != nil {
			log.WithField("container", name).WithField("error", err).Warn("portcheck: failed to remove container")
		}
		return err == nil
	})
	if len(c.containers) > 0 {
		c.timer = time.AfterFunc(removeTimeout, func() { c.end() })
		return
	}
	mu.Lock()
	defer mu.Unlock()
	delete(checks, c.ID)
}

func (c *Check) isRemoved() bool {
	mu.Lock()
	defer mu.Unlock()
	return checks[c.ID] != c
}

func removeContainer(cli *client.Client, id string) error {
	ctx, cancel := context.WithTimeout(context.Background(), removeTimeout)
	defer cancel()
	_, err := cli.ContainerRemove(ctx, id, client.ContainerRemoveOptions{Force: true})
	// It is a conflict if the container ended and Docker is removing it already.
	if cerrdefs.IsNotFound(err) || cerrdefs.IsConflict(err) {
		return nil
	}
	return errors.WithStack(err)
}

// run starts a container that answers on the ports, and returns once it does.
func (c *Check) run(ctx context.Context, cli *client.Client, ports []Port, bindings map[Port]network.PortBinding, duration time.Duration) error {
	// It also ends by itself, in case Wings is stopped before it can remove it.
	// That has to be after the check, no matter how long the other containers take.
	args := []string{"/wings", CommandName, "--duration", (duration + startTimeout + removeTimeout).String()}
	exposed, published := network.PortSet{}, network.PortMap{}
	for _, port := range ports {
		p, err := network.ParsePort(port.String())
		if err != nil {
			return errors.WithStack(err)
		}
		if _, ok := exposed[p]; !ok {
			exposed[p] = struct{}{}
			args = append(args, port.String())
		}
		if !slices.Contains(published[p], bindings[port]) {
			published[p] = append(published[p], bindings[port])
		}
	}

	cfg := config.Get()
	pids := int64(64)
	// The name is known before Docker answers, so it can always be removed.
	name := "port-responder-" + uuid.NewString()
	c.containers = append(c.containers, name)
	// Docker would still create the container after a request that is canceled,
	// and then it could not be removed yet.
	createCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), removeTimeout)
	defer cancel()
	_, err := cli.ContainerCreate(createCtx, client.ContainerCreateOptions{
		Name: name,
		Config: &container.Config{
			Image:        imageName,
			Entrypoint:   args,
			Env:          []string{KeyVariable + "=" + c.Key},
			User:         "65534:65534",
			ExposedPorts: exposed,
			AttachStdout: true,
			Labels:       map[string]string{"Service": "Pelican", typeLabel: typeValue},
		},
		HostConfig: &container.HostConfig{
			AutoRemove:     true,
			PortBindings:   published,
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
		err = errors.WrapIf(err, "portcheck: failed to create container")
	} else {
		err = startAndWait(ctx, cli, name)
	}
	if err != nil {
		if removeContainer(cli, name) == nil {
			c.containers = c.containers[:len(c.containers)-1]
		} else {
			c.stuck = true
		}
	}
	return err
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

	// The connection does not end with the context by itself.
	ctx, cancel := context.WithTimeout(ctx, readyTimeout)
	defer cancel()
	defer context.AfterFunc(ctx, func() { _ = stream.Conn.SetReadDeadline(time.Now()) })()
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

// portBinding publishes the port the same way as one of a server. It returns
// false if such a port would not be published.
func portBinding(port Port) (network.PortBinding, bool, error) {
	p, err := network.ParsePort(port.String())
	if err != nil {
		return network.PortBinding{}, false, errors.WithStack(err)
	}
	allocations := environment.Allocations{Mappings: map[string][]int{port.IP: {port.Port}}}
	all, err := allocations.DockerBindings()
	if err != nil || len(all[p]) == 0 {
		return network.PortBinding{}, false, err
	}
	return all[p][0], true, nil
}

// ensureImage makes an image with nothing but the running Wings executable in it,
// so that nothing has to be downloaded.
func ensureImage(ctx context.Context, cli *client.Client) error {
	hash, err := executableHash()
	if err != nil {
		return err
	}

	imageMu.Lock()
	defer imageMu.Unlock()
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
