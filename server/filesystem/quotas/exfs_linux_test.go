package quotas

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"golang.org/x/sys/unix"
)

// A server directory replaced by a symlink must not cause a sync to
// change the project ID of the directory it points to.
func TestSetQuotaRejectsSymlink(t *testing.T) {
	q := exfsProject{BasePath: t.TempDir(), Name: "server"}
	if err := os.Symlink(t.TempDir(), filepath.Join(q.BasePath, q.Name)); err != nil {
		t.Fatal(err)
	}
	if err := q.setQuota(1024); !errors.Is(err, unix.ENOTDIR) && !errors.Is(err, unix.ELOOP) {
		t.Fatalf("expected a symlink to be refused, got %v", err)
	}
}
