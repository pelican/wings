package router

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha1"
	"encoding/hex"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/pelican/wings/remote"
	"github.com/pelican/wings/server/backup"
)

type backupStoreTestClient struct {
	backupTestRemoteClient
	status chan remote.BackupRequest
}

func (c backupStoreTestClient) SetBackupStatus(_ context.Context, _ string, r remote.BackupRequest) error {
	c.status <- r
	return nil
}

func gzipped(t *testing.T) []byte {
	t.Helper()
	var b bytes.Buffer
	w := gzip.NewWriter(&b)
	if _, err := w.Write([]byte("world")); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	return b.Bytes()
}

func storeTestBackup(t *testing.T, client backupStoreTestClient, url, checksum string) *httptest.ResponseRecorder {
	t.Helper()
	gin.SetMode(gin.TestMode)
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodPost, "/", strings.NewReader(fmt.Sprintf(`{"download_url":%q,"checksum":%q}`, url, checksum)))
	c.Params = gin.Params{{Key: "server", Value: keptTestServer}, {Key: "backup", Value: downloadTestBackup}}
	c.Set("api_client", client)
	postStoreBackup(c)
	c.Writer.WriteHeaderNow()
	return w
}

func waitForStatus(t *testing.T, client backupStoreTestClient) remote.BackupRequest {
	t.Helper()
	select {
	case r := <-client.status:
		return r
	case <-time.After(10 * time.Second):
		t.Fatal("the Panel was not told how it went")
		return remote.BackupRequest{}
	}
}

func TestPostStoreBackup(t *testing.T) {
	dir := setBackupDirectory(t)
	setBackupRestoreAllowlist(t, []string{"127.0.0.1"})
	archive := gzipped(t)
	h := sha1.Sum(archive)
	sum := hex.EncodeToString(h[:])
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/download/backup" {
			http.Error(w, "missing", http.StatusNotFound)
			return
		}
		w.Header().Set("Content-Type", "application/gzip")
		_, _ = w.Write(archive)
	}))
	defer other.Close()
	client := backupStoreTestClient{status: make(chan remote.BackupRequest, 1)}
	serverDir := filepath.Join(dir, keptTestServer)

	for name, tt := range map[string][2]string{
		"wrong checksum": {"/download/backup", "0000"},
		"missing":        {"/gone", ""},
	} {
		if w := storeTestBackup(t, client, other.URL+tt[0], tt[1]); w.Code != http.StatusAccepted {
			t.Fatalf("%s: expected 202, got %d: %s", name, w.Code, w.Body.String())
		}
		if waitForStatus(t, client).Successful {
			t.Fatalf("%s: expected a failure to be reported", name)
		}
		if _, err := os.Stat(serverDir); !os.IsNotExist(err) {
			t.Fatalf("%s: expected nothing to be left behind, got %v", name, err)
		}
	}

	storeTestBackup(t, client, other.URL+"/download/backup", sum)
	r := waitForStatus(t, client)
	if !r.Successful || r.Checksum != sum || r.ChecksumType != "sha1" || r.Size != int64(len(archive)) {
		t.Fatalf("unexpected report %+v", r)
	}
	stored, err := os.ReadFile(filepath.Join(serverDir, downloadTestBackup+".tar.gz"))
	if err != nil || !bytes.Equal(stored, archive) {
		t.Fatalf("the backup was not stored as it is: %v", err)
	}

	if w := storeTestBackup(t, client, other.URL+"/download/backup", sum); w.Code != http.StatusConflict {
		t.Fatalf("expected a backup that is already here to be refused, got %d", w.Code)
	}
}

// Deleting a backup that is still being downloaded ends the download.
func TestDeleteBackupBeingStored(t *testing.T) {
	dir := setBackupDirectory(t)
	setBackupRestoreAllowlist(t, []string{"127.0.0.1"})
	started := make(chan struct{})
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/gzip")
		_, _ = w.Write([]byte{0x1f, 0x8b})
		w.(http.Flusher).Flush()
		close(started)
		<-r.Context().Done()
	}))
	defer other.Close()
	client := backupStoreTestClient{status: make(chan remote.BackupRequest, 1)}

	storeTestBackup(t, client, other.URL, "")
	<-started
	if w := storeTestBackup(t, client, other.URL, ""); w.Code != http.StatusConflict {
		t.Fatalf("expected a second download to be refused, got %d", w.Code)
	}
	c, w := newKeptBackupDeleteContext(keptTestServer, downloadTestBackup)
	deleteKeptBackup(c)
	if c.Writer.Status() != http.StatusNoContent {
		t.Fatalf("expected the download to be stopped, got %d: %s", c.Writer.Status(), w.Body.String())
	}
	if _, err := os.Stat(filepath.Join(dir, keptTestServer)); !os.IsNotExist(err) {
		t.Fatalf("expected nothing to be left behind, got %v", err)
	}
	if len(client.status) != 0 {
		t.Fatal("expected no report for a backup that was deleted")
	}
}

// Another node that stops sending does not keep the download open forever.
func TestStoreBackupIdleTimeout(t *testing.T) {
	setBackupDirectory(t)
	setBackupRestoreAllowlist(t, []string{"127.0.0.1"})
	previous := backupStoreIdleTimeout
	backupStoreIdleTimeout = 50 * time.Millisecond
	t.Cleanup(func() { backupStoreIdleTimeout = previous })
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/gzip")
		_, _ = w.Write([]byte{0x1f, 0x8b})
		w.(http.Flusher).Flush()
		<-r.Context().Done()
	}))
	defer other.Close()
	client := backupStoreTestClient{status: make(chan remote.BackupRequest, 1)}

	storeTestBackup(t, client, other.URL, "")
	if waitForStatus(t, client).Successful {
		t.Fatal("expected a failure to be reported")
	}
}

// The time limit also holds for a redirect that stalls after its headers.
func TestStoreBackupStalledRedirect(t *testing.T) {
	setBackupDirectory(t)
	setBackupRestoreAllowlist(t, []string{"127.0.0.1"})
	previous := backupStoreIdleTimeout
	backupStoreIdleTimeout = 50 * time.Millisecond
	t.Cleanup(func() { backupStoreIdleTimeout = previous })
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Location", "/elsewhere")
		w.Header().Set("Content-Length", "1")
		w.WriteHeader(http.StatusFound)
		w.(http.Flusher).Flush()
		<-r.Context().Done()
	}))
	defer other.Close()
	client := backupStoreTestClient{status: make(chan remote.BackupRequest, 1)}

	storeTestBackup(t, client, other.URL, "")
	if waitForStatus(t, client).Successful {
		t.Fatal("expected a failure to be reported")
	}
}

// While a backup is being deleted, it can't be downloaded again.
func TestBackupStoreTracker(t *testing.T) {
	tracker := &backupStoreTracker{running: make(map[string]*backupStore)}
	ctx, cancel := context.WithCancel(context.Background())
	finish, ok := tracker.start("a", cancel)
	if !ok {
		t.Fatal("expected the download to start")
	}
	told := make(chan bool, 1)
	go func() {
		<-ctx.Done()
		told <- finish()
	}()
	release, stopped := tracker.stop("a")
	if !stopped || !<-told {
		t.Fatal("expected the download to be stopped and to know about it")
	}
	if _, ok := tracker.start("a", func() {}); ok {
		t.Fatal("expected no new download during the deletion")
	}
	waited := make(chan bool, 1)
	go func() {
		release, stopped := tracker.stop("a")
		release()
		waited <- stopped
	}()
	time.Sleep(20 * time.Millisecond)
	release()
	if <-waited {
		t.Fatal("expected a second deletion not to count the first one as a download")
	}
	finish, ok = tracker.start("a", func() {})
	if !ok {
		t.Fatal("expected a new download after the deletion")
	}
	if finish() {
		t.Fatal("expected a download that nobody stopped")
	}
}

// A backup that is still where older versions of Wings kept it is here already.
func TestPostStoreBackupLegacyLocation(t *testing.T) {
	dir := setBackupDirectory(t)
	setBackupRestoreAllowlist(t, []string{"127.0.0.1"})
	if err := os.WriteFile(filepath.Join(dir, downloadTestBackup+".tar.gz"), gzipped(t), 0o600); err != nil {
		t.Fatal(err)
	}
	client := backupStoreTestClient{status: make(chan remote.BackupRequest, 1)}
	if w := storeTestBackup(t, client, "http://127.0.0.1:1/", ""); w.Code != http.StatusConflict {
		t.Fatalf("expected a backup that is already here to be refused, got %d", w.Code)
	}
}

func TestStoreBackupErrorHasNoToken(t *testing.T) {
	setBackupDirectory(t)
	other := httptest.NewServer(http.NotFoundHandler())
	other.Close()
	b := backup.NewLocal(nil, downloadTestBackup, keptTestServer, "")
	_, err := storeBackup(context.Background(), other.Client(), other.URL+"/download/backup?token=secret", "", b)
	if err == nil || strings.Contains(err.Error(), "secret") || !strings.Contains(err.Error(), "/download/backup") {
		t.Fatalf("expected an error without the token, got %v", err)
	}
}

func TestStoreBackupErrorOmitsTokenOfBrokenRedirect(t *testing.T) {
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Location", "/moved/%zz?token=secret value")
		w.WriteHeader(http.StatusFound)
	}))
	defer other.Close()

	req, err := http.NewRequest(http.MethodGet, other.URL+"/download/backup?token=secret", nil)
	if err != nil {
		t.Fatal(err)
	}
	_, err = other.Client().Do(req)
	if err == nil || !strings.Contains(err.Error(), "secret") {
		t.Fatalf("expected the HTTP client to report the whole URL, got %v", err)
	}
	err = withoutUrlQuery(err)
	if strings.Contains(err.Error(), "secret") || strings.Contains(err.Error(), "value") || !strings.Contains(err.Error(), "/moved/%zz") {
		t.Fatalf("expected an error without the token, got %v", err)
	}
}
