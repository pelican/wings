package router

import (
	"context"
	"crypto/sha1"
	"encoding/hex"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"emperror.dev/errors"
	"github.com/apex/log"
	"github.com/gin-gonic/gin"

	"github.com/pelican/wings/router/middleware"
	"github.com/pelican/wings/server/backup"
)

// backupStoreIdleTimeout is how long the other node may send nothing before the
// download of a backup is given up.
var backupStoreIdleTimeout = 2 * time.Minute

// backupStores holds the backups that are being downloaded from another node, by
// their final path.
var backupStores = &backupStoreTracker{running: make(map[string]*backupStore)}

type backupStore struct {
	cancel context.CancelFunc
	done   chan struct{}
}

type backupStoreTracker struct {
	mu      sync.Mutex
	running map[string]*backupStore
}

// start registers a download and returns a function that ends it, or false if
// one to the same path is already running.
func (t *backupStoreTracker) start(path string, cancel context.CancelFunc) (func(), bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if _, ok := t.running[path]; ok {
		return nil, false
	}
	s := &backupStore{cancel: cancel, done: make(chan struct{})}
	t.running[path] = s
	return func() {
		cancel()
		t.mu.Lock()
		delete(t.running, path)
		t.mu.Unlock()
		close(s.done)
	}, true
}

// stop cancels the download to path and waits until it has cleaned up. It
// reports whether there was one.
func (t *backupStoreTracker) stop(path string) bool {
	t.mu.Lock()
	s, ok := t.running[path]
	t.mu.Unlock()
	if !ok {
		return false
	}
	s.cancel()
	<-s.done
	return true
}

// postStoreBackup downloads a backup from another node and keeps it as a local
// backup on this one. The server the backup was made of does not have to exist
// on this node. The Panel is told how it went the same way as for a new backup.
func postStoreBackup(c *gin.Context) {
	client := middleware.ExtractApiClient(c)

	var data struct {
		DownloadUrl string `binding:"required" json:"download_url"`
		// The SHA-1 checksum the Panel has for the backup. It is not checked when empty.
		Checksum string `json:"checksum"`
	}
	if err := c.BindJSON(&data); err != nil {
		return
	}
	serverUuid := c.Param("server")
	if !isCanonicalUuid(serverUuid) {
		c.AbortWithStatusJSON(http.StatusBadRequest, gin.H{"error": "The server identifier must be a valid UUID."})
		return
	}
	backupUuid, ok := parseBackupUuid(c, c.Param("backup"))
	if !ok {
		return
	}
	// Nodes are commonly reached over a private network, see postServerRestoreBackup.
	if err := validateBackupDownloadUrl(data.DownloadUrl, true); err != nil {
		c.AbortWithStatusJSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}

	b := backup.NewLocal(client, backupUuid, serverUuid, "")
	if _, err := os.Stat(b.Path()); err == nil {
		c.AbortWithStatusJSON(http.StatusConflict, gin.H{"error": "This backup already exists on this node."})
		return
	} else if !errors.Is(err, os.ErrNotExist) {
		middleware.CaptureAndAbort(c, err)
		return
	}

	// The download goes on after this request has been answered.
	ctx, cancel := context.WithCancel(context.Background())
	finish, ok := backupStores.start(b.Path(), cancel)
	if !ok {
		cancel()
		c.AbortWithStatusJSON(http.StatusConflict, gin.H{"error": "This backup is already being downloaded."})
		return
	}

	httpClient := backupRestoreHttpClient(true, restoreTLSConfig(c))
	logger := log.WithFields(log.Fields{"server": serverUuid, "backup": backupUuid})

	go func() {
		logger.Info("downloading backup from another node")
		ad, err := storeBackup(ctx, &httpClient, data.DownloadUrl, data.Checksum, b)
		canceled := ctx.Err() != nil
		finish()
		if canceled {
			// Only deleting the backup cancels it, and then the Panel is not waiting for it.
			logger.Info("canceled the download of a backup from another node")
			return
		}
		if err != nil {
			logger.WithField("error", err).Error("failed to store backup from another node")
			ad = &backup.ArchiveDetails{}
		} else {
			logger.Info("stored backup from another node")
		}
		if err := client.SetBackupStatus(context.Background(), backupUuid, ad.ToRequest(err == nil)); err != nil {
			logger.WithField("error", err).Error("failed to notify panel of backup status")
		}
	}()

	c.Status(http.StatusAccepted)
}

// storeBackup downloads the archive at url to the path of the given backup. The
// file only gets its final name once all of it has arrived and was checked, and
// nothing is left behind on an error.
func storeBackup(ctx context.Context, client *http.Client, url, checksum string, b *backup.LocalBackup) (ad *backup.ArchiveDetails, err error) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	res, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return nil, errors.New("the other node answered with status " + res.Status)
	}
	archive, err := openRestoreArchive(res)
	if err != nil {
		return nil, err
	}

	dir := filepath.Dir(b.Path())
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, errors.WrapIf(err, "failed to create backup directory")
	}
	// The same name every time, so a file left by a node that stopped halfway is
	// overwritten by the next try and removed with the backup.
	partial := partialBackupPath(b)
	defer func() {
		if err != nil {
			_ = os.Remove(partial)
			// Fails when there are other backups in it, which is fine.
			_ = os.Remove(dir)
		}
	}()
	f, err := os.OpenFile(partial, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600)
	if err != nil {
		return nil, err
	}

	idle := time.AfterFunc(backupStoreIdleTimeout, cancel)
	defer idle.Stop()
	hasher := sha1.New()
	size, err := io.Copy(io.MultiWriter(f, hasher), readerFunc(func(p []byte) (int, error) {
		n, err := archive.Read(p)
		idle.Reset(backupStoreIdleTimeout)
		return n, err
	}))
	if err == nil {
		err = f.Sync()
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return nil, errors.WrapIf(err, "failed to download backup")
	}

	sum := hex.EncodeToString(hasher.Sum(nil))
	if checksum != "" && !strings.EqualFold(checksum, sum) {
		return nil, errors.New("the downloaded backup does not match its checksum")
	}
	if err := os.Rename(partial, b.Path()); err != nil {
		return nil, err
	}
	return &backup.ArchiveDetails{Checksum: sum, ChecksumType: "sha1", Size: size}, nil
}

func partialBackupPath(b *backup.LocalBackup) string {
	return b.Path() + ".part"
}

type readerFunc func(p []byte) (int, error)

func (f readerFunc) Read(p []byte) (int, error) { return f(p) }
