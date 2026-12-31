package router

import (
	"crypto/tls"
	"net"
	"net/http"
	"net/netip"
	"regexp"
	"time"

	"emperror.dev/errors"
	"github.com/apex/log"
	"github.com/gin-gonic/gin"
	"github.com/pelican/wings/config"
	"github.com/pelican/wings/internal/portforward"
	"github.com/pelican/wings/remote"
	"github.com/pelican/wings/router/middleware"
	wserver "github.com/pelican/wings/server"
)

var tokenRegex = regexp.MustCompile(`([?|&]token=)([^&]+)($|&)`)

// Timeouts for the HTTP server.
var (
	// ReadHeaderTimeout is the time a client has to send the request headers.
	ReadHeaderTimeout = 10 * time.Second
	// IdleTimeout is the time an idle keep-alive connection is kept open.
	IdleTimeout = 2 * time.Minute
	// unauthenticatedTimeout is the time a client has to send the rest of its
	// request, and to read the response, if it has not authenticated.
	unauthenticatedTimeout = 30 * time.Second
)

// NewServer returns an HTTP server for the handler with the timeouts used by
// Wings, so that clients cannot hold connections open by sending requests slowly
// (GHSA-35pp-hxhw-x895).
func NewServer(addr string, handler http.Handler, tlsConfig *tls.Config) *http.Server {
	return &http.Server{
		Addr:              addr,
		Handler:           limitUnauthenticated(handler, unauthenticatedTimeout),
		TLSConfig:         tlsConfig,
		ReadHeaderTimeout: ReadHeaderTimeout,
		IdleTimeout:       IdleTimeout,
		// Pass "OPTIONS *" requests to the handler like any other request.
		DisableGeneralOptionsHandler: true,
	}
}

// limitUnauthenticated sets a deadline for reading the request and writing the
// response before any other code handles the request. middleware.ClearDeadlines
// removes the deadline once a request is authenticated, and upgrading to a
// websocket removes it for the websocket.
func limitUnauthenticated(next http.Handler, timeout time.Duration) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rc := http.NewResponseController(w)
		deadline := time.Now().Add(timeout)
		_ = rc.SetReadDeadline(deadline)
		_ = rc.SetWriteDeadline(deadline)
		next.ServeHTTP(w, r)
	})
}

// warnInvalidPanelAllowlist logs the entries of the Panel allowlist that are not
// IP addresses or CIDR ranges, which never match.
func warnInvalidPanelAllowlist(allowlist []string) {
	for _, entry := range allowlist {
		if net.ParseIP(entry) != nil {
			continue
		}
		if _, err := netip.ParsePrefix(entry); err == nil {
			continue
		}
		log.WithField("entry", entry).Warn("ignoring an entry in api.panel_allowlist that is not an IP address or CIDR range")
	}
}

// Configure configures the routing infrastructure for this daemon instance.
func Configure(m *wserver.Manager, client remote.Client, forwards *portforward.Manager) *gin.Engine {
	gin.SetMode("release")

	router := gin.New()
	router.Use(gin.Recovery())
	if err := router.SetTrustedProxies(config.Get().Api.TrustedProxies); err != nil {
		panic(errors.WithStack(err))
	}
	if allowlist := config.Get().Api.PanelAllowlist; len(allowlist) > 0 {
		warnInvalidPanelAllowlist(allowlist)
		log.WithField("allowlist", allowlist).Info("only accepting requests made with the node token from the addresses in api.panel_allowlist")
	}
	router.Use(middleware.AttachRequestID(), middleware.CaptureErrors(), middleware.SetAccessControlHeaders())
	router.Use(middleware.AttachServerManager(m), middleware.AttachApiClient(client))
	// @todo log this into a different file so you can setup IP blocking for abusive requests and such.
	// This should still dump requests in debug mode since it does help with understanding the request
	// lifecycle and quickly seeing what was called leading to the logs. However, it isn't feasible to mix
	// this output in production and still get meaningful logs from it since they'll likely just be a huge
	// spamfest.
	router.Use(gin.LoggerWithFormatter(func(params gin.LogFormatterParams) string {
		log.WithFields(log.Fields{
			"client_ip":  params.ClientIP,
			"status":     params.StatusCode,
			"latency":    params.Latency,
			"request_id": params.Keys["request_id"],
		}).Debugf("%s %s",
			params.Method,
			tokenRegex.ReplaceAllString(params.Path, "$1***$3"))

		return ""
	}))

	// These routes use signed URLs to validate access to the resource being requested.
	router.GET("/download/backup", getDownloadBackup)
	router.HEAD("/download/backup", getDownloadBackup)
	router.GET("/download/file", getDownloadFile)
	router.HEAD("/download/file", getDownloadFile)
	router.POST("/upload/file", postServerUploadFiles)

	// This route is special it sits above all the other requests because we are
	// using a JWT to authorize access to it, therefore it needs to be publicly
	// accessible.
	router.GET("/api/servers/:server/ws", middleware.ServerExists(), getServerWebsocket(maxWebsocketConnections, websocketAuthenticationTimeout))

	// This request is called by another daemon when a server is going to be transferred out.
	// This request does not need the AuthorizationMiddleware as the panel should never call it
	// and requests are authenticated through a JWT the panel issues to the other daemon.
	router.POST("/api/transfers", postTransfers)

	// All the routes beyond this mount will use an authorization middleware
	// and will not be accessible without the correct Authorization header provided.
	protected := router.Use(middleware.RequireAuthorization())
	protected.POST("/api/update", postUpdateConfiguration)
	protected.GET("/api/system", getSystemInformation)
	protected.GET("/api/diagnostics", getDiagnostics)
	protected.GET("/api/system/docker/disk", getDockerDiskUsage)
	protected.DELETE("/api/system/docker/image/prune", pruneDockerImages)
	protected.GET("/api/system/ips", getSystemIps)
	protected.GET("/api/system/utilization", getSystemUtilization)
	protected.GET("/api/system/port-forwards", getPortForwards(forwards))
	protected.PUT("/api/system/port-forwards", putPortForwards(forwards))
	protected.GET("/api/servers", getAllServers)
	protected.POST("/api/servers", postCreateServer)

	// Deletes a backup kept after its server was deleted from this node.
	protected.DELETE("/api/backups/:server/:backup", deleteKeptBackup)
	protected.DELETE("/api/transfers/:server", middleware.ServerExists(), deleteTransfer)
	protected.POST("/api/deauthorize-user", postDeauthorizeUser)

	// These are server specific routes, and require that the request be authorized, and
	// that the server exist on the Daemon.
	server := router.Group("/api/servers/:server")
	server.Use(middleware.ServerExists())
	{
		server.GET("", getServer)
		server.DELETE("", deleteServer)

		server.GET("/logs", getServerLogs)
		server.GET("/install-logs", getServerInstallLogs)
		server.POST("/power", postServerPower)
		server.POST("/commands", postServerCommands)
		server.POST("/install", postServerInstall)
		server.POST("/reinstall", postServerReinstall)
		server.POST("/sync", postServerSync)
		server.POST("/ws/deny", postServerDenyWSTokens)

		// This archive request causes the archive to start being created
		// this should only be triggered by the panel.
		server.POST("/transfer", postServerTransfer)
		server.DELETE("/transfer", deleteServerTransfer)

		// Deletes all backups for a server
		server.DELETE("deleteAllBackups", deleteAllServerBackups)

		files := server.Group("/files")
		{
			files.GET("/contents", getServerFileContents)
			files.GET("/list-directory", getServerListDirectory)
			files.PUT("/rename", putServerRenameFiles)
			files.POST("/copy", postServerCopyFile)
			files.POST("/write", postServerWriteFile)
			files.POST("/create-directory", postServerCreateDirectory)
			files.POST("/delete", postServerDeleteFiles)
			files.POST("/compress", postServerCompressFiles)
			files.POST("/decompress", postServerDecompressFiles)
			files.POST("/chmod", postServerChmodFile)
			files.GET("/search", getFilesBySearch)

			files.GET("/pull", middleware.RemoteDownloadEnabled(), getServerPullingFiles)
			files.POST("/pull", middleware.RemoteDownloadEnabled(), postServerPullRemoteFile)
			files.DELETE("/pull/:download", middleware.RemoteDownloadEnabled(), deleteServerPullRemoteFile)
		}

		backup := server.Group("/backup")
		{
			backup.POST("", postServerBackup)
			backup.POST("/:backup/restore", postServerRestoreBackup)
			backup.DELETE("/:backup", deleteServerBackup)
		}
	}

	return router
}
