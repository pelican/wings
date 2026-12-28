package docker

import (
	"context"
	"regexp"
	"strings"
	"time"

	"emperror.dev/errors"
	cerrdefs "github.com/containerd/errdefs"
	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/client"

	"github.com/pelican/wings/config"
)

// ServerUuidLabel is the label holding the UUID of the server a container was
// created for. Containers are looked up by it, so that their name is free to
// change without Wings losing track of them.
const ServerUuidLabel = "pelican.server.uuid"

// maxContainerNameLength keeps container names within the length of a DNS label,
// since Docker also resolves containers by name on user-defined networks.
const maxContainerNameLength = 63

var invalidContainerNameChars = regexp.MustCompile(`[^a-zA-Z0-9_.-]+`)

// containerName returns the name to create the container of a server with. This
// is the server UUID, unless naming containers after their server is enabled and
// the server's name has characters that Docker allows in a container name.
func containerName(naming string, name string, uuid string) string {
	if naming != config.ContainerNamingName || len(uuid) < 8 {
		return uuid
	}

	// The short UUID keeps names unique when servers share the same name.
	suffix := "-" + uuid[:8]

	// Only ASCII characters are left after replacing the invalid ones, so the
	// name can be safely cut at any byte.
	name = strings.Trim(invalidContainerNameChars.ReplaceAllString(name, "-"), "-_.")
	if limit := maxContainerNameLength - len(suffix); len(name) > limit {
		name = strings.TrimRight(name[:limit], "-_.")
	}
	if name == "" {
		return uuid
	}
	return name + suffix
}

// labeledContainers returns the containers, running or not, that were created
// for this environment's server.
func (e *Environment) labeledContainers(ctx context.Context) ([]container.Summary, error) {
	res, err := e.client.ContainerList(ctx, client.ContainerListOptions{
		All:     true,
		Filters: make(client.Filters).Add("label", ServerUuidLabel+"="+e.Id),
	})
	if err != nil {
		return nil, errors.Wrap(err, "environment/docker: failed to look up container")
	}
	return res.Items, nil
}

// containerRef returns the reference to use for this environment's container in
// calls to the Docker API.
//
// If there is no labeled container the server UUID is returned. That is the name
// of containers created before the label was introduced, and if there is no such
// container either, Docker responds with the usual "not found" error.
//
// A failed lookup must not be treated as a missing container, otherwise a server
// that is still running could be considered offline.
func (e *Environment) containerRef(ctx context.Context) (string, error) {
	containers, err := e.labeledContainers(ctx)
	if err != nil {
		return "", err
	}
	if len(containers) == 0 {
		return e.Id, nil
	}
	// There should only ever be one, but never pick a stopped container over one
	// that is running.
	latest := containers[0]
	for _, c := range containers {
		if c.State == container.StateRunning {
			return c.ID, nil
		}
		if c.Created > latest.Created {
			latest = c
		}
	}

	// A version of Wings without the label may have started a container since the
	// labeled one was created, for example after a downgrade.
	res, err := e.client.ContainerInspect(ctx, e.Id, client.ContainerInspectOptions{})
	if err != nil && !cerrdefs.IsNotFound(err) {
		return "", errors.Wrap(err, "environment/docker: failed to look up container")
	}
	if err == nil {
		if res.Container.State != nil && res.Container.State.Running {
			return res.Container.ID, nil
		}
		// Neither is running, so use the one created last. This keeps referring to the
		// same container after it stops, which its exit state and logs are read from.
		created, err := time.Parse(time.RFC3339Nano, res.Container.Created)
		if err == nil && created.Unix() > latest.Created {
			return res.Container.ID, nil
		}
	}
	return latest.ID, nil
}

// containerRefs returns the references of every container that can belong to this
// environment's server, whatever its name is. Not all of them have to exist.
func (e *Environment) containerRefs(ctx context.Context) ([]string, error) {
	containers, err := e.labeledContainers(ctx)
	if err != nil {
		return nil, err
	}

	refs := make([]string, 0, len(containers)+1)
	for _, c := range containers {
		refs = append(refs, c.ID)
	}
	// Also covers a container created before the label was introduced.
	return append(refs, e.Id), nil
}

// removeContainers removes the given containers. Containers that do not exist are
// ignored.
func (e *Environment) removeContainers(ctx context.Context, refs []string, opts client.ContainerRemoveOptions) error {
	var errs error
	for _, ref := range refs {
		if _, err := e.client.ContainerRemove(ctx, ref, opts); err != nil && !cerrdefs.IsNotFound(err) {
			errs = errors.Append(errs, err)
		}
	}
	return errs
}
