package router

import (
	"context"
	"crypto/sha1"
	"encoding/hex"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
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

// backupStores holds the backups that are being downloaded from another node, or
// deleted, by their final path.
var backupStores = &backupStoreTracker{running: make(map[string]*backupStore)}

type backupStore struct {
	// Nil while the backup is being deleted, there is no download then.
	cancel  context.CancelFunc
	done    chan struct{}
	stopped bool
}

type backupStoreTracker struct {
	mu      sync.Mutex
	running map[string]*backupStore
}

// start registers a download and returns a function that ends it, or false if
// the path is in use. That function reports whether the download was stopped.
func (t *backupStoreTracker) start(path string, cancel context.CancelFunc) (func() bool, bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if _, ok := t.running[path]; ok {
		return nil, false
	}
	return t.add(path, cancel), true
}

func (t *backupStoreTracker) add(path string, cancel context.CancelFunc) func() bool {
	s := &backupStore{cancel: cancel, done: make(chan struct{})}
	t.running[path] = s
	return func() bool {
		if cancel != nil {
			cancel()
		}
		t.mu.Lock()
		defer t.mu.Unlock()
		delete(t.running, path)
		close(s.done)
		return s.stopped
	}
}

// stop cancels the download to path, waits until it has cleaned up and keeps new
// ones from starting until release is called. It reports whether there was one.
func (t *backupStoreTracker) stop(path string) (release func() bool, stopped bool) {
	for {
		t.mu.Lock()
		s, ok := t.running[path]
		if !ok {
			release = t.add(path, nil)
			t.mu.Unlock()
			return release, stopped
		}
		s.stopped = true
		t.mu.Unlock()
		if s.cancel != nil {
			s.cancel()
			stopped = true
		}
		<-s.done
	}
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
	// The download goes on after this request has been answered.
	ctx, cancel := context.WithCancel(context.Background())
	finish, ok := backupStores.start(b.Path(), cancel)
	if !ok {
		cancel()
		c.AbortWithStatusJSON(http.StatusConflict, gin.H{"error": "This backup is already being downloaded."})
		return
	}
	// Not before it is registered, or a download that just finished is replaced.
	if _, _, err := backup.LocateLocal(client, backupUuid, serverUuid); err == nil {
		finish()
		c.AbortWithStatusJSON(http.StatusConflict, gin.H{"error": "This backup already exists on this node."})
		return
	} else if !errors.Is(err, os.ErrNotExist) {
		finish()
		middleware.CaptureAndAbort(c, err)
		return
	}

	httpClient := backupRestoreHttpClient(true, restoreTLSConfig(c))
	logger := log.WithFields(log.Fields{"server": serverUuid, "backup": backupUuid})

	go func() {
		logger.Info("downloading backup from another node")
		ad, err := storeBackup(ctx, &httpClient, data.DownloadUrl, data.Checksum, b)
		if finish() {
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

// storeBackup downloads the archive at downloadUrl to the path of the given backup. The
// file only gets its final name once all of it has arrived and was checked, and
// nothing is left behind on an error.
func storeBackup(ctx context.Context, client *http.Client, downloadUrl, checksum string, b *backup.LocalBackup) (ad *backup.ArchiveDetails, err error) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	// Also covers the request itself: a redirect can stall after its headers.
	idle := time.AfterFunc(backupStoreIdleTimeout, cancel)
	defer idle.Stop()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, downloadUrl, nil)
	if err != nil {
		return nil, err
	}
	res, err := client.Do(req)
	if err != nil {
		return nil, withoutUrlQuery(err)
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
	f, err := createPartialBackup(partial)
	if err != nil {
		return nil, errors.WrapIf(err, "failed to create backup file")
	}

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

// createPartialBackup opens the file and creates its directory. Deleting the last
// other backup of the server removes that directory, possibly right in between.
func createPartialBackup(path string) (f *os.File, err error) {
	for range 5 {
		if err = os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			return nil, err
		}
		f, err = os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600)
		if !errors.Is(err, os.ErrNotExist) {
			return f, err
		}
	}
	return nil, err
}

// urlQuery matches the query of a quoted URL in an error message.
var urlQuery = regexp.MustCompile(`\?(\\.|[^"\\])*`)

// withoutUrlQuery removes the query from the URLs in an error of the HTTP client.
// It has the token for the download, which should not end up in the logs. The inner
// error has a URL too when the other node redirects to one that can't be parsed.
func withoutUrlQuery(err error) error {
	var e *url.Error
	if errors.As(err, &e) {
		e.URL, _, _ = strings.Cut(e.URL, "?")
		if e.Err != nil && strings.Contains(e.Err.Error(), "?") {
			e.Err = errors.New(urlQuery.ReplaceAllString(e.Err.Error(), ""))
		}
	}
	return err
}

type readerFunc func(p []byte) (int, error)

func (f readerFunc) Read(p []byte) (int, error) { return f(p) }
