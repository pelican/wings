package router

import (
	"context"
	"io"
	"net/http"
	"os"
	"sync/atomic"
	"time"

	"emperror.dev/errors"
	"github.com/apex/log"
	"github.com/gin-gonic/gin"

	"github.com/pelican/wings/config"
	"github.com/pelican/wings/internal/updater"
	"github.com/pelican/wings/internal/work"
	"github.com/pelican/wings/router/middleware"
	"github.com/pelican/wings/server"
	"github.com/pelican/wings/system"
)

const (
	// updateTimeout is how long downloading a release may take.
	updateTimeout = 15 * time.Minute
	// updateIdleTimeout is how long a downloaded release waits for running
	// requests to finish.
	updateIdleTimeout = 30 * time.Second
)

var errUpdateBusy = errors.New("Wings is busy")

// wingsUpdater is implemented by updater.Updater.
type wingsUpdater interface {
	Latest(ctx context.Context) (string, error)
	Download(ctx context.Context, tag string) (string, error)
	Replace(path string) error
}

var (
	// updating is set while an update runs, and stays set once the binary has been
	// replaced, until Wings restarts.
	updating atomic.Bool
	// onUpdated restarts Wings.
	onUpdated atomic.Pointer[func()]

	newUpdater = func() (wingsUpdater, error) {
		return updater.New(updater.DefaultOwner, updater.DefaultRepo, io.Discard)
	}
)

// OnUpdated sets the function that restarts Wings after its binary has been
// replaced. Without one, requests from the Panel to update are refused.
func OnUpdated(restart func()) {
	onUpdated.Store(&restart)
}

type postSystemUpdateResponse struct {
	Updating bool   `json:"updating"`
	Current  string `json:"current_version"`
	Latest   string `json:"latest_version"`
}

// Updates Wings to the latest release and restarts it. Servers keep running. The
// Panel can not choose what is installed: it is always the latest release, and
// never an older version than the current one.
func postSystemUpdate(c *gin.Context) {
	if config.Get().IgnorePanelUpdateRequests {
		c.AbortWithStatusJSON(http.StatusForbidden, gin.H{"error": "This node does not accept update requests from the Panel."})
		return
	}
	restart := onUpdated.Load()
	if restart == nil {
		c.AbortWithStatusJSON(http.StatusNotImplemented, gin.H{"error": "This instance of Wings can not update itself."})
		return
	}
	if !updating.CompareAndSwap(false, true) {
		c.AbortWithStatusJSON(http.StatusConflict, gin.H{"error": "Wings is already updating."})
		return
	}
	started := false
	defer func() {
		if !started {
			updating.Store(false)
		}
	}()

	u, err := newUpdater()
	if err != nil {
		middleware.CaptureAndAbort(c, err)
		return
	}
	ctx, cancel := context.WithTimeout(c.Request.Context(), 15*time.Second)
	defer cancel()
	latest, err := u.Latest(ctx)
	if err != nil {
		middleware.ExtractLogger(c).WithField("error", err).Warn("failed to look up the latest release of Wings")
		c.AbortWithStatusJSON(http.StatusBadGateway, gin.H{"error": "The latest release of Wings could not be looked up."})
		return
	}
	if !updater.IsNewer(latest, system.Version) {
		c.JSON(http.StatusOK, postSystemUpdateResponse{Current: system.Version, Latest: latest})
		return
	}

	manager := middleware.ExtractManager(c)
	if work.InBackground() || isProtected(manager) {
		c.AbortWithStatusJSON(http.StatusConflict, gin.H{"error": "Wings can not update while it is working on a server."})
		return
	}

	started = true
	go func() {
		logger := log.WithFields(log.Fields{"current_version": system.Version, "latest_version": latest})
		logger.Info("updating Wings at the request of the Panel")
		if err := update(u, latest, manager); err != nil {
			logger.WithField("error", err).Error("failed to update Wings")
			updating.Store(false)
			return
		}
		logger.Info("updated Wings, restarting")
		(*restart)()
	}()

	c.JSON(http.StatusAccepted, postSystemUpdateResponse{Updating: true, Current: system.Version, Latest: latest})
}

// update downloads a release and replaces the current binary with it once nothing
// is running that a restart would interrupt. No new work is accepted from then on.
func update(u wingsUpdater, tag string, manager *server.Manager) error {
	ctx, cancel := context.WithTimeout(context.Background(), updateTimeout)
	defer cancel()

	path, err := u.Download(ctx, tag)
	if err != nil {
		return err
	}
	for deadline := time.Now().Add(updateIdleTimeout); isProtected(manager) || !work.Stop(); {
		if time.Now().After(deadline) {
			_ = os.Remove(path)
			return errUpdateBusy
		}
		time.Sleep(100 * time.Millisecond)
	}
	if err := u.Replace(path); err != nil {
		work.Resume()
		_ = os.Remove(path)
		return err
	}
	return nil
}

// isProtected reports whether a server is being installed, transferred or restored.
// A server stays marked as transferring after a transfer that could not be cleaned
// up, so that it can't start. That mark is lost when Wings restarts.
func isProtected(manager *server.Manager) bool {
	return manager.Find((*server.Server).IsInProtectedState) != nil
}
