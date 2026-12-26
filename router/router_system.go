package router

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"

	"github.com/apex/log"
	cerrdefs "github.com/containerd/errdefs"
	"github.com/gin-gonic/gin"

	"github.com/pelican/wings/config"
	"github.com/pelican/wings/internal/diagnostics"
	"github.com/pelican/wings/router/middleware"
	"github.com/pelican/wings/router/tokens"
	"github.com/pelican/wings/server"
	"github.com/pelican/wings/server/installer"
	"github.com/pelican/wings/system"
)

// Returns information about the system that wings is running on.
func getSystemInformation(c *gin.Context) {
	i, err := system.GetSystemInformation()
	if err != nil {
		middleware.CaptureAndAbort(c, err)
		return
	}

	if c.Query("v") == "2" {
		c.JSON(http.StatusOK, i)
		return
	}

	c.JSON(http.StatusOK, struct {
		Architecture  string `json:"architecture"`
		CPUCount      int    `json:"cpu_count"`
		KernelVersion string `json:"kernel_version"`
		OS            string `json:"os"`
		Version       string `json:"version"`
	}{
		Architecture:  i.System.Architecture,
		CPUCount:      i.System.CPUThreads,
		KernelVersion: i.System.KernelVersion,
		OS:            i.System.OSType,
		Version:       i.Version,
	})
}
func getDiagnostics(c *gin.Context) {
	// Optional query params: ?include_endpoints=true&include_logs=true&log_lines=300

	// Parse boolean query parameter with default
	parseBoolQuery := func(param string, defaultVal bool) bool {
		q := strings.ToLower(c.Query(param))
		switch q {
		case "true":
			return true
		case "false":
			return false
		default:
			return defaultVal
		}
	}

	includeEndpoints := parseBoolQuery("include_endpoints", false)
	includeLogs := parseBoolQuery("include_logs", true)

	// Parse log_lines query parameter with bounds
	logLines := 200
	if q := c.Query("log_lines"); q != "" {
		if n, err := strconv.Atoi(q); err == nil {
			if n > 500 {
				logLines = 500
			} else if n > 0 {
				logLines = n
			}
		}
	}

	report, err := diagnostics.GenerateDiagnosticsReport(includeEndpoints, includeLogs, logLines)
	if err != nil {
		middleware.CaptureAndAbort(c, err)
		return
	}

	c.Data(http.StatusOK, "text/plain; charset=utf-8", []byte(report))
}

// Returns list of host machine IP addresses
func getSystemIps(c *gin.Context) {
	interfaces, err := system.GetSystemIps()
	if err != nil {
		middleware.CaptureAndAbort(c, err)
		return
	}

	// Append config defined ips as well
	for i := range config.Get().Docker.SystemIps {
		targetIp := config.Get().Docker.SystemIps[i]
		if slices.Contains(interfaces, targetIp) {
			continue
		}

		interfaces = append(interfaces, targetIp)
	}

	c.JSON(http.StatusOK, &system.IpAddresses{IpAddresses: interfaces})
}

// Returns resource utilization info for the system wings is running on.
func getSystemUtilization(c *gin.Context) {
	cfg := config.Get()
	u, err := system.GetSystemUtilization(
		cfg.System.RootDirectory,
		cfg.System.LogDirectory,
		cfg.System.Data,
		cfg.System.ArchiveDirectory,
		cfg.System.BackupDirectory,
		cfg.System.TmpDirectory,
	)
	if err != nil {
		middleware.CaptureAndAbort(c, err)
		return
	}
	c.JSON(http.StatusOK, u)
}

func getDockerNetworks(c *gin.Context) {
	nets, err := system.GetDockerNetworks(c)
	if err != nil {
		middleware.CaptureAndAbort(c, err)
		return
	}
	c.JSON(http.StatusOK, nets)
}

// maxDockerNetworkBodySize is the largest network creation request that is read.
const maxDockerNetworkBodySize = 1 << 16

// Creates a docker network.
func postDockerNetwork(c *gin.Context) {
	var req system.DockerNetworkCreate
	c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, maxDockerNetworkBodySize)
	if err := c.BindJSON(&req); err != nil {
		return
	}
	if err := req.Validate(); err != nil {
		c.AbortWithStatusJSON(http.StatusUnprocessableEntity, gin.H{"error": err.Error()})
		return
	}

	nw, err := system.CreateDockerNetwork(c, req)
	if err != nil {
		abortNetworkError(c, err)
		return
	}
	c.JSON(http.StatusCreated, nw)
}

// builtinNetworks are Docker's predefined networks, which cannot be removed.
var builtinNetworks = map[string]struct{}{
	"bridge": {},
	"host":   {},
	"none":   {},
}

// Deletes the docker network with the given name or ID. Docker's built-in
// networks and the network Wings runs servers on cannot be removed.
func deleteDockerNetwork(c *gin.Context) {
	// Resolve the network first so that one given by its ID is protected the
	// same way as one given by name, and so the removal below targets the
	// network that was guarded rather than a later one reusing its name.
	id, name, err := system.DockerNetworkIdentity(c, c.Param("network"))
	if err != nil {
		abortNetworkError(c, err)
		return
	}

	// Docker refuses to remove its own networks too, but then the caller only
	// gets a generic daemon error rather than being told why.
	if _, builtin := builtinNetworks[name]; builtin {
		c.AbortWithStatusJSON(http.StatusConflict, gin.H{
			"error": "Docker's built-in " + name + " network cannot be removed.",
		})
		return
	}

	// Wings only recreates the network it uses for servers on boot, so removing
	// it while running would leave every server created afterwards without one.
	if name == config.Get().Docker.Network.Name {
		c.AbortWithStatusJSON(http.StatusConflict, gin.H{
			"error": "This network is the one Wings runs servers on and cannot be removed.",
		})
		return
	}

	// Delete by ID: the name may have been reused by another network since the
	// inspect above, and that replacement is not what the guards checked.
	if err := system.DeleteDockerNetwork(c, id); err != nil {
		abortNetworkError(c, err)
		return
	}
	c.Status(http.StatusNoContent)
}

// abortNetworkError answers a docker network error with the closest HTTP status
// rather than a generic server error, so the caller can tell a missing network
// from one that is still in use.
func abortNetworkError(c *gin.Context, err error) {
	switch {
	case cerrdefs.IsNotFound(err):
		c.AbortWithStatusJSON(http.StatusNotFound, gin.H{"error": err.Error()})
	case cerrdefs.IsAlreadyExists(err), cerrdefs.IsConflict(err),
		cerrdefs.IsPermissionDenied(err), cerrdefs.IsFailedPrecondition(err):
		c.AbortWithStatusJSON(http.StatusConflict, gin.H{"error": err.Error()})
	case cerrdefs.IsInvalidArgument(err):
		c.AbortWithStatusJSON(http.StatusUnprocessableEntity, gin.H{"error": err.Error()})
	default:
		middleware.CaptureAndAbort(c, err)
	}
}

// Returns docker disk utilization
func getDockerDiskUsage(c *gin.Context) {
	d, err := system.GetDockerDiskUsage(c)
	if err != nil {
		middleware.CaptureAndAbort(c, err)
		return
	}
	c.JSON(http.StatusOK, d)
}

// Prunes the docker image cache
func pruneDockerImages(c *gin.Context) {
	p, err := system.PruneDockerImages(c)
	if err != nil {
		middleware.CaptureAndAbort(c, err)
		return
	}
	c.JSON(http.StatusOK, p)
}

// Returns all the servers that are registered and configured correctly on
// this wings instance.
func getAllServers(c *gin.Context) {
	servers := middleware.ExtractManager(c).All()
	out := make([]server.APIResponse, len(servers), len(servers))
	for i, v := range servers {
		out[i] = v.ToAPIResponse()
	}
	c.JSON(http.StatusOK, out)
}

// Creates a new server on the wings daemon and begins the installation process
// for it.
func postCreateServer(c *gin.Context) {
	manager := middleware.ExtractManager(c)

	details := installer.ServerDetails{}
	if err := c.BindJSON(&details); err != nil {
		return
	}

	// A server can only exist once on an instance.
	if _, ok := manager.Get(details.UUID); ok {
		c.AbortWithStatusJSON(http.StatusConflict, gin.H{
			"error": "A server with this identifier already exists on this instance.",
		})
		return
	}

	install, err := installer.New(c.Request.Context(), manager, details)
	if err != nil {
		if installer.IsValidationError(err) {
			c.AbortWithStatusJSON(http.StatusUnprocessableEntity, gin.H{
				"error": "The data provided in the request could not be validated.",
			})
			return
		}

		middleware.CaptureAndAbort(c, err)
		return
	}

	// Plop that server instance onto the request so that it can be referenced in
	// requests from here-on out.
	if !manager.AddIfMissing(install.Server()) {
		install.Server().Discard()
		c.AbortWithStatusJSON(http.StatusConflict, gin.H{
			"error": "A server with this identifier already exists on this instance.",
		})
		return
	}

	// Begin the installation process in the background to not block the request
	// cycle. If there are any errors they will be logged and communicated back
	// to the Panel where a reinstall may take place.
	go func(i *installer.Installer) {
		if err := i.Server().CreateEnvironment(); err != nil {
			i.Server().Log().WithField("error", err).Error("failed to create server environment during install process")
			return
		}

		if err := i.Server().Install(); err != nil {
			log.WithFields(log.Fields{"server": i.Server().ID(), "error": err}).Error("failed to run install process for server")
			return
		}

		if i.StartOnCompletion {
			log.WithField("server_id", i.Server().ID()).Debug("starting server after successful installation")
			if err := i.Server().HandlePowerAction(server.PowerActionStart, 30); err != nil {
				if errors.Is(err, context.DeadlineExceeded) {
					log.WithFields(log.Fields{"server_id": i.Server().ID(), "action": "start"}).Warn("could not acquire a lock while attempting to perform a power action")
				} else {
					log.WithFields(log.Fields{"server_id": i.Server().ID(), "action": "start", "error": err}).Error("encountered error processing a server power action in the background")
				}
			}
		} else {
			log.WithField("server_id", i.Server().ID()).Debug("skipping automatic start after successful server installation")
		}
	}(install)

	c.Status(http.StatusAccepted)
}

type postUpdateConfigurationResponse struct {
	Applied bool `json:"applied"`
}

// updateConfigMu serializes the whole configuration update, from reading the
// current config through writing it to disk, setting it globally and rotating
// the Panel client credentials. Without it, overlapping requests can leave the
// global config on one token while the shared client uses another.
var updateConfigMu sync.Mutex

// maxPanelConfigurationSize is the largest configuration update that is read
// from the Panel.
const maxPanelConfigurationSize = 1 << 20

// Updates the running configuration for this Wings instance.
func postUpdateConfiguration(c *gin.Context) {
	updateConfigMu.Lock()
	defer updateConfigMu.Unlock()
	cfg := config.Get()

	if cfg.IgnorePanelConfigUpdates {
		c.JSON(http.StatusOK, postUpdateConfigurationResponse{
			Applied: false,
		})
		return
	}

	// Only the values the Panel is allowed to set are read from the request, and
	// all of them are validated before anything is applied (GHSA-8rw4-fw83-3rv7).
	// Values missing from the request keep their current value.
	c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, maxPanelConfigurationSize)
	var update config.PanelConfiguration
	if err := c.BindJSON(&update); err != nil {
		return
	}
	if err := update.Validate(); err != nil {
		c.AbortWithStatusJSON(http.StatusUnprocessableEntity, gin.H{
			"error": "The configuration provided by the Panel is not valid: " + err.Error(),
		})
		return
	}

	// Keep the SSL certificates the same since the Panel will send through Lets Encrypt
	// default locations. However, if we picked a different location manually we don't
	// want to override that.
	//
	// If you pass through manual locations in the API call this logic will be skipped.
	if v := update.Api.Ssl.KeyFile; v != nil && strings.HasPrefix(*v, "/etc/letsencrypt/live/") {
		update.Api.Ssl.KeyFile = nil
		update.Api.Ssl.CertificateFile = nil
	}
	cfg.ApplyPanelConfiguration(update)

	// The token that everything authenticates against is a derived value that is
	// not part of the payload sent by the Panel, so it has to be re-resolved from
	// the new token values.
	if err := cfg.ResolveToken(true); err != nil {
		if !errors.Is(err, config.ErrTokenEnvMismatch) {
			middleware.CaptureAndAbort(c, err)
			return
		}
		// An environment override pins the credentials and keeps winning at
		// runtime. Rejecting the push would leave the Panel and Wings permanently
		// out of sync after a token reset, so accept and persist the Panel's
		// configuration and tell the operator that the override is stale.
		log.WithField("error", err).Warn("the Panel pushed a token that differs from the WINGS_TOKEN/WINGS_TOKEN_ID environment override; the override is still in use, update or remove it to use the new token")
	}

	// Refuse to go any further with a token we could never authenticate against.
	if cfg.Token.ID == "" || cfg.Token.Token == "" {
		middleware.CaptureAndAbort(c, errors.New("config: refusing to apply an update with an empty authentication token"))
		return
	}

	tokenId, token := cfg.Token.ID, cfg.Token.Token

	// Try to write this new configuration to the disk before updating our global
	// state with it.
	if err := config.WriteToDisk(cfg); err != nil {
		middleware.CaptureAndAbort(c, err)
		return
	}
	// Since we wrote it to the disk successfully now update the global configuration
	// state to use this new configuration struct.
	config.Set(cfg)

	// Requests we make back to the Panel use credentials that were captured when
	// the client was created at boot, so they have to be rotated explicitly.
	middleware.ExtractManager(c).Client().SetCredentials(tokenId, token)

	c.JSON(http.StatusOK, postUpdateConfigurationResponse{
		Applied: true,
	})
}

func postDeauthorizeUser(c *gin.Context) {
	var data struct {
		User    string   `json:"user"`
		Servers []string `json:"servers"`
	}

	if err := c.BindJSON(&data); err != nil {
		return
	}

	m := middleware.ExtractManager(c)
	// Deny the user's tokens before disconnecting them, so that a reconnect racing
	// the disconnect cannot authenticate with a token issued before the revocation.
	if len(data.Servers) > 0 {
		for _, uuid := range data.Servers {
			if s, ok := m.Get(uuid); ok {
				tokens.DenyForServer(s.ID(), data.User)
				s.Websockets().CancelUser(data.User)
				s.Sftp().Cancel(data.User)
			}
		}
	} else {
		for _, s := range m.All() {
			tokens.DenyForServer(s.ID(), data.User)
			s.Websockets().CancelUser(data.User)
			s.Sftp().Cancel(data.User)
		}
	}

	c.Status(http.StatusNoContent)
}
