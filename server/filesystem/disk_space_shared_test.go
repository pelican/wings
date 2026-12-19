//go:build linux

package filesystem

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/pelican/wings/config"
)

// TestDirectorySizeSkipSharedExtents needs a reflink-capable filesystem: set
// WINGS_TEST_REFLINK_DIR to a directory on XFS (mkfs.xfs -m reflink=1) or btrfs.
func TestDirectorySizeSkipSharedExtents(t *testing.T) {
	base := os.Getenv("WINGS_TEST_REFLINK_DIR")
	if base == "" {
		t.Skip("WINGS_TEST_REFLINK_DIR not set (needs XFS with reflink or btrfs)")
	}
	const mb = 1 << 20
	src := filepath.Join(base, "base.bin")
	if err := os.WriteFile(src, bytes.Repeat([]byte{7}, 64*mb), 0o644); err != nil {
		t.Fatal(err)
	}
	vol, err := os.MkdirTemp(base, "vol")
	if err != nil {
		t.Fatal(err)
	}
	// 64 MB reflinked from the base copy, 8 MB of the server's own, and a second
	// reflink of which 4 MB is then overwritten (copy on write: those 4 MB are owned).
	if out, err := exec.Command("cp", "--reflink=always", src, filepath.Join(vol, "game.vpk")).CombinedOutput(); err != nil {
		t.Fatalf("reflink copy: %v %s", err, out)
	}
	if err := os.WriteFile(filepath.Join(vol, "own.dat"), bytes.Repeat([]byte{1}, 8*mb), 0o644); err != nil {
		t.Fatal(err)
	}
	part := filepath.Join(vol, "part.vpk")
	if out, err := exec.Command("cp", "--reflink=always", src, part).CombinedOutput(); err != nil {
		t.Fatalf("reflink copy: %v %s", err, out)
	}
	f, err := os.OpenFile(part, os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteAt(bytes.Repeat([]byte{9}, 4*mb), 0); err != nil {
		t.Fatal(err)
	}
	f.Sync()
	f.Close()

	for _, tc := range []struct {
		skip bool
		want int64
	}{
		{false, (64 + 8 + 64) * mb}, // upstream behaviour: every byte counts
		{true, (8 + 4) * mb},        // only what the server owns alone
	} {
		config.Set(&config.Configuration{AuthenticationToken: "abc", System: config.SystemConfiguration{
			RootDirectory: "/server", DiskCheckInterval: 150, SkipSharedExtents: tc.skip}})
		fs, err := New(vol, 0, []string{})
		if err != nil {
			t.Fatal(err)
		}
		got, err := fs.DirectorySize(".")
		if err != nil {
			t.Fatal(err)
		}
		if got != tc.want {
			t.Errorf("skip_shared_extents=%v: DirectorySize = %d MB, want %d MB", tc.skip, got/mb, tc.want/mb)
		} else {
			t.Logf("skip_shared_extents=%v: DirectorySize = %d MB (as expected)", tc.skip, got/mb)
		}
		freed, err := fs.freedByDirectory(".")
		if err != nil {
			t.Fatal(err)
		}
		if freed != tc.want {
			t.Errorf("skip_shared_extents=%v: freedByDirectory = %d MB, want %d MB", tc.skip, freed/mb, tc.want/mb)
		}
	}
}

// sharedVolume makes a server directory holding game.vpk, 16 MB reflinked from a
// base copy, and own.dat, 4 MB of the server's own, and returns a Filesystem on
// it whose usage has been counted.
func sharedVolume(t *testing.T, skip bool, limit int64) (*Filesystem, func() int64) {
	t.Helper()
	base := os.Getenv("WINGS_TEST_REFLINK_DIR")
	if base == "" {
		t.Skip("WINGS_TEST_REFLINK_DIR not set (needs XFS with reflink or btrfs)")
	}
	dir, err := os.MkdirTemp(base, "quota")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	src := filepath.Join(dir, "base.bin")
	if err := os.WriteFile(src, bytes.Repeat([]byte{7}, 16<<20), 0o644); err != nil {
		t.Fatal(err)
	}
	vol := filepath.Join(dir, "vol")
	if err := os.Mkdir(vol, 0o755); err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command("cp", "--reflink=always", src, filepath.Join(vol, "game.vpk")).CombinedOutput(); err != nil {
		t.Fatalf("reflink copy: %v %s", err, out)
	}
	if err := os.WriteFile(filepath.Join(vol, "own.dat"), bytes.Repeat([]byte{1}, 4<<20), 0o644); err != nil {
		t.Fatal(err)
	}
	exec.Command("sync", "-f", vol).Run()
	config.Set(&config.Configuration{AuthenticationToken: "abc", System: config.SystemConfiguration{
		RootDirectory: "/server", DiskCheckInterval: 150, SkipSharedExtents: skip}})
	fs, err := New(vol, limit, []string{})
	if err != nil {
		t.Fatal(err)
	}
	walk := func() int64 {
		t.Helper()
		exec.Command("sync", "-f", vol).Run()
		n, err := fs.DirectorySize(".")
		if err != nil {
			t.Fatal(err)
		}
		return n
	}
	fs.quota.SetUsage(walk())
	return fs, walk
}

// The usage Wings keeps between walks must follow the same rule as the walk.
// After each of these it has to equal what a fresh walk counts.
func TestSharedExtentsQuotaMatchesWalk(t *testing.T) {
	const mb = 1 << 20
	for _, tc := range []struct {
		name string
		do   func(t *testing.T, fs *Filesystem)
		want int64 // MB counted afterwards, with the key on
	}{
		{"delete a shared file", func(t *testing.T, fs *Filesystem) {
			if err := fs.Delete("game.vpk"); err != nil {
				t.Fatal(err)
			}
		}, 4},
		{"delete the directory holding it", func(t *testing.T, fs *Filesystem) {
			if err := fs.CreateDirectory("d", "/"); err != nil {
				t.Fatal(err)
			}
			if err := fs.Rename("game.vpk", "d/game.vpk"); err != nil {
				t.Fatal(err)
			}
			if err := fs.Delete("d"); err != nil {
				t.Fatal(err)
			}
		}, 4},
		{"open with truncate and write 1 MB", func(t *testing.T, fs *Filesystem) {
			f, err := fs.Touch("game.vpk", os.O_WRONLY|os.O_TRUNC, 0o644)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := f.Write(bytes.Repeat([]byte{2}, mb)); err != nil {
				t.Fatal(err)
			}
			if err := f.Close(); err != nil {
				t.Fatal(err)
			}
		}, 5},
		{"replace the content with 2 MB", func(t *testing.T, fs *Filesystem) {
			if err := fs.Write("game.vpk", bytes.NewReader(bytes.Repeat([]byte{3}, 2*mb)), 2*mb, 0o644); err != nil {
				t.Fatal(err)
			}
		}, 6},
		{"append 1 MB", func(t *testing.T, fs *Filesystem) {
			f, err := fs.Touch("game.vpk", os.O_WRONLY|os.O_APPEND, 0o644)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := f.Write(bytes.Repeat([]byte{4}, mb)); err != nil {
				t.Fatal(err)
			}
			if err := f.Close(); err != nil {
				t.Fatal(err)
			}
		}, 5},
		{"shrink to 8 MB", func(t *testing.T, fs *Filesystem) {
			f, err := fs.Touch("game.vpk", os.O_WRONLY, 0o644)
			if err != nil {
				t.Fatal(err)
			}
			if err := f.Truncate(8 * mb); err != nil {
				t.Fatal(err)
			}
			if err := f.Close(); err != nil {
				t.Fatal(err)
			}
		}, 4},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fs, walk := sharedVolume(t, true, 0)
			if got := fs.CachedUsage(); got != 4*mb {
				t.Fatalf("usage at the start = %d MB, want 4 MB", got/mb)
			}
			tc.do(t, fs)
			kept, walked := fs.CachedUsage(), walk()
			if walked != tc.want*mb {
				t.Errorf("a walk counts %d MB afterwards, want %d MB", walked/mb, tc.want)
			}
			if kept != walked {
				t.Errorf("usage kept between walks = %d MB, a walk counts %d MB", kept/mb, walked/mb)
			}
		})
	}
}

// Writing into the shared part of a file makes those bytes the server's own.
// Wings does not track which bytes: it counts all of the file's shared bytes on
// the first such write, so the kept usage is never below a walk, and a write
// that cannot fit that way is refused.
func TestSharedExtentsQuotaOverwriteInPlace(t *testing.T) {
	const mb = 1 << 20
	fs, walk := sharedVolume(t, true, 0)
	f, err := fs.Touch("game.vpk", os.O_WRONLY, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteAt(bytes.Repeat([]byte{5}, mb), 2*mb); err != nil {
		t.Fatal(err)
	}
	if err := f.Sync(); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	kept, walked := fs.CachedUsage(), walk()
	if walked != 5*mb {
		t.Errorf("a walk counts %d MB afterwards, want 5 MB (4 own + 1 rewritten)", walked/mb)
	}
	if kept != 20*mb {
		t.Errorf("usage kept between walks = %d MB, want 20 MB (the whole file counted)", kept/mb)
	}

	// With 6 MB allowed and 4 MB used, the same write does not fit and changes nothing.
	fs, _ = sharedVolume(t, true, 6*mb)
	f, err = fs.Touch("game.vpk", os.O_WRONLY, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteAt(bytes.Repeat([]byte{5}, mb), 2*mb); !IsErrorCode(err, ErrCodeDiskSpace) {
		t.Errorf("write into shared bytes over the limit: err = %v, want a disk space error", err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	if got := fs.CachedUsage(); got != 4*mb {
		t.Errorf("usage after the refused write = %d MB, want 4 MB", got/mb)
	}
}

// With the key off nothing changes: every byte counts, in the walk and between walks.
func TestSharedExtentsQuotaKeyOff(t *testing.T) {
	const mb = 1 << 20
	fs, walk := sharedVolume(t, false, 0)
	if got := fs.CachedUsage(); got != 20*mb {
		t.Fatalf("usage at the start = %d MB, want 20 MB", got/mb)
	}
	if err := fs.Delete("game.vpk"); err != nil {
		t.Fatal(err)
	}
	if kept, walked := fs.CachedUsage(), walk(); kept != 4*mb || walked != 4*mb {
		t.Errorf("after deleting the shared file: kept %d MB, walk %d MB, want 4 MB both", kept/mb, walked/mb)
	}
}
