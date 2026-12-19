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
