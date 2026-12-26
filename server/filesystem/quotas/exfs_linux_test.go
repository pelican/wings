package quotas

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/parkervcp/fsquota"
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

func TestVerifyProjectLimit(t *testing.T) {
	missing := os.NewSyscallError("quotactl", unix.ESRCH)
	for _, tc := range []struct {
		name                  string
		setErr                error
		hard, soft            uint64
		readErr               error
		wantRead, wantSuccess bool
	}{
		{"user quotas disabled", missing, 4096, 0, nil, true, true},
		{"user quota missing", os.NewSyscallError("quotactl", unix.ENOENT), 4096, 0, nil, true, true},
		{"wrong hard limit", missing, 8192, 0, nil, true, false},
		{"unexpected soft limit", missing, 4096, 1024, nil, true, false},
		{"project read failed", missing, 0, 0, unix.EIO, true, false},
		{"permission denied", os.NewSyscallError("quotactl", unix.EPERM), 4096, 0, nil, false, false},
		{"missing path", os.NewSyscallError("stat", unix.ENOENT), 4096, 0, nil, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			read := false
			err := verifyProjectLimit(tc.setErr, 4096, func() (*fsquota.Info, error) {
				read = true
				if tc.readErr != nil {
					return nil, tc.readErr
				}
				info := &fsquota.Info{}
				info.Bytes.SetHard(tc.hard)
				info.Bytes.SetSoft(tc.soft)
				return info, nil
			})
			if read != tc.wantRead {
				t.Fatalf("read project quota = %v, want %v", read, tc.wantRead)
			}
			if tc.wantSuccess && err != nil || !tc.wantSuccess && err != tc.setErr {
				t.Fatalf("unexpected verification result: %v", err)
			}
		})
	}
}
