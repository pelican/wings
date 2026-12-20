//go:build linux

package filesystem

import (
	"bytes"
	"errors"
	"fmt"
	"math/rand"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/pelican/wings/config"
)

// needPlainShared skips the test when a reflink copy on the test volume does
// not read as plain shared extents. That is so where the filesystem compresses
// the data (btrfs with compression on): such extents are counted in full (see
// leftOut), so there is nothing left out to test.
func needPlainShared(t *testing.T, reflinked string) {
	t.Helper()
	exec.Command("sync", "-f", reflinked).Run()
	f, err := os.Open(reflinked)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		t.Fatal(err)
	}
	if shared, err := sharedExtentBytes(f, 0, st.Size(), true, nil); err != nil || shared == 0 {
		t.Skipf("a reflink copy on this volume has no plain shared extents (compressed?): %d bytes, err %v", shared, err)
	}
}

// TestDirectorySizeSkipSharedExtents needs a reflink-capable filesystem: set
// WINGS_TEST_REFLINK_DIR to a directory on XFS (mkfs.xfs -m reflink=1) or btrfs.
func TestDirectorySizeSkipSharedExtents(t *testing.T) {
	base := os.Getenv("WINGS_TEST_REFLINK_DIR")
	if base == "" {
		t.Skip("WINGS_TEST_REFLINK_DIR not set (needs XFS with reflink or btrfs)")
	}
	const mb = 1 << 20
	// Everything lives in a directory of its own that is removed afterwards.
	dir, err := os.MkdirTemp(base, "walk")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	// Two base files outside the server, as a base install would be.
	src := filepath.Join(dir, "base1.bin")
	src2 := filepath.Join(dir, "base2.bin")
	for _, f := range []string{src, src2} {
		if err := os.WriteFile(f, bytes.Repeat([]byte{7}, 64*mb), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	vol := filepath.Join(dir, "vol")
	if err := os.Mkdir(vol, 0o755); err != nil {
		t.Fatal(err)
	}
	// 64 MB reflinked from the base copy, 8 MB of the server's own, and a second
	// reflink of which 4 MB is then overwritten (copy on write: those 4 MB are owned).
	if out, err := exec.Command("cp", "--reflink=always", src, filepath.Join(vol, "game.vpk")).CombinedOutput(); err != nil {
		t.Fatalf("reflink copy: %v %s", err, out)
	}
	needPlainShared(t, filepath.Join(vol, "game.vpk"))
	if err := os.WriteFile(filepath.Join(vol, "own.dat"), bytes.Repeat([]byte{1}, 8*mb), 0o644); err != nil {
		t.Fatal(err)
	}
	part := filepath.Join(vol, "part.vpk")
	if out, err := exec.Command("cp", "--reflink=always", src2, part).CombinedOutput(); err != nil {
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
	needPlainShared(t, filepath.Join(vol, "game.vpk"))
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
	// As in NewFs: no chown, so the tests also run as an ordinary user.
	fs.isTest = true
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

// volumeBlockSize is the block size of the filesystem the test volume is on.
func volumeBlockSize(t *testing.T, fs *Filesystem) int64 {
	t.Helper()
	f, err := os.Open(fs.Path())
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	return blockSize(f)
}

// Writing into the shared part of a file makes the filesystem copy the blocks
// written, and those are the server's own. Exactly they are counted, whichever
// handle writes them and however often, and a write that cannot fit that way
// is refused and changes nothing.
func TestSharedExtentsQuotaOverwriteInPlace(t *testing.T) {
	const mb = 1 << 20
	fs, walk := sharedVolume(t, true, 0)
	bs := volumeBlockSize(t, fs)
	check := func(what string, want int64) {
		t.Helper()
		kept, walked := fs.CachedUsage(), walk()
		if walked != want {
			t.Errorf("%s: a walk counts %d bytes, want %d", what, walked, want)
		}
		if kept != walked {
			t.Errorf("%s: usage kept between walks = %d bytes, a walk counts %d", what, kept, walked)
		}
	}
	open := func() File {
		t.Helper()
		f, err := fs.Touch("game.vpk", os.O_WRONLY, 0o644)
		if err != nil {
			t.Fatal(err)
		}
		return f
	}
	write := func(f File, n int, off int64) {
		t.Helper()
		if _, err := f.WriteAt(bytes.Repeat([]byte{5}, n), off); err != nil {
			t.Fatal(err)
		}
	}
	a, b := open(), open()
	write(a, mb, 2*mb)
	check("1 MB at 2 MB", 5*mb)
	write(a, mb, 2*mb)
	check("the same bytes again", 5*mb)
	write(b, mb, 2*mb)
	check("the same bytes through a second handle", 5*mb)
	write(b, 100, 8*mb+bs/4)
	check("100 bytes inside one block", 5*mb+bs)
	write(a, 10, 9*mb+bs-5)
	check("10 bytes across two blocks", 5*mb+3*bs)
	if _, err := fs.recalculateDiskUsage(true); err != nil {
		t.Fatal(err)
	}
	write(a, mb, 12*mb)
	check("1 MB more after a usage walk with the file open", 6*mb+3*bs)
	write(b, mb, 15*mb+mb/2)
	check("1 MB across the end of the file", 7*mb+3*bs)
	write(a, mb, 16*mb)
	check("1 MB through the other handle, which last saw the file at 16 MB", 7*mb+mb/2+3*bs)
	for _, f := range []File{a, b} {
		if err := f.Close(); err != nil {
			t.Fatal(err)
		}
	}
	check("after closing both", 7*mb+mb/2+3*bs)

	// 4 MB used and 4.5 MB allowed: 1 MB into shared bytes does not fit.
	fs, _ = sharedVolume(t, true, 4*mb+mb/2)
	a = open()
	if _, err := a.WriteAt(bytes.Repeat([]byte{5}, mb), 2*mb); !IsErrorCode(err, ErrCodeDiskSpace) {
		t.Errorf("write into shared bytes over the limit: err = %v, want a disk space error", err)
	}
	if got := fs.CachedUsage(); got != 4*mb {
		t.Errorf("usage after the refused write = %d bytes, want 4 MB", got)
	}
	// Half of it fits.
	write(a, mb/2, 2*mb)
	if got := fs.CachedUsage(); got != 4*mb+mb/2 {
		t.Errorf("usage after a write that fits = %d bytes, want 4.5 MB", got)
	}
	if err := a.Close(); err != nil {
		t.Fatal(err)
	}
}

// A write into shared bytes that also grows the file past the limit, and a
// write that writes nothing, leave the usage as it was.
func TestSharedExtentsQuotaFailedWrite(t *testing.T) {
	const mb = 1 << 20
	// 4 MB used, 5.5 MB allowed: 2 MB at 15 MB needs 1 MB of shared bytes and 1 MB of growth.
	fs, _ := sharedVolume(t, true, 5*mb+mb/2)
	f, err := fs.Touch("game.vpk", os.O_WRONLY, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteAt(bytes.Repeat([]byte{6}, 2*mb), 15*mb); !IsErrorCode(err, ErrCodeDiskSpace) {
		t.Errorf("write over the limit: err = %v, want a disk space error", err)
	}
	if got := fs.CachedUsage(); got != 4*mb {
		t.Errorf("usage after the refused write = %d bytes, want 4 MB", got)
	}
	if _, err := f.WriteAt(bytes.Repeat([]byte{6}, mb), 2*mb); err != nil {
		t.Fatal(err)
	}
	if got := fs.CachedUsage(); got != 5*mb {
		t.Errorf("usage after a write that fits = %d bytes, want 5 MB", got)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}

	fs, _ = sharedVolume(t, true, 0)
	f, err = fs.Touch("game.vpk", os.O_RDONLY, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	if n, err := f.WriteAt(bytes.Repeat([]byte{6}, mb), 2*mb); err == nil || n != 0 {
		t.Fatalf("write to a read-only handle: n = %d, err = %v, want 0 and an error", n, err)
	}
	if got := fs.CachedUsage(); got != 4*mb {
		t.Errorf("usage after a write that wrote nothing = %d bytes, want 4 MB", got)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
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

// A server that reflinks a file inside its own directory must not get both
// copies for free: bytes shared inside the server are counted once.
func TestSharedExtentsInsideOneServer(t *testing.T) {
	const mb = 1 << 20
	fs, walk := sharedVolume(t, true, 0)
	vol := fs.Path()
	clone := func(from, to string) {
		t.Helper()
		if out, err := exec.Command("cp", "--reflink=always", filepath.Join(vol, from), filepath.Join(vol, to)).CombinedOutput(); err != nil {
			t.Fatalf("reflink copy: %v %s", err, out)
		}
	}
	// own.dat is 4 MB of the server's own. Two reflink copies of it still take 4 MB.
	clone("own.dat", "own2.dat")
	clone("own.dat", "own3.dat")
	if got := walk(); got != 4*mb {
		t.Errorf("own file with two reflink copies: a walk counts %d MB, want 4 MB", got/mb)
	}
	// The filesystem takes a moment to notice that a deleted copy no longer
	// shares the bytes (XFS frees a removed file in the background).
	walkUntil := func(want int64) int64 {
		t.Helper()
		got := walk()
		for i := 0; i < 50 && got != want; i++ {
			time.Sleep(100 * time.Millisecond)
			got = walk()
		}
		return got
	}
	// Deleting copies gives nothing back while another copy holds the bytes, and
	// the kept usage stays equal to a walk.
	fs.quota.SetUsage(walk())
	for _, name := range []string{"own.dat", "own2.dat"} {
		if err := fs.Delete(name); err != nil {
			t.Fatal(err)
		}
		if kept, walked := fs.CachedUsage(), walkUntil(4*mb); kept != 4*mb || walked != 4*mb {
			t.Errorf("after deleting %s: kept %d MB, walk %d MB, want 4 MB both", name, kept/mb, walked/mb)
		}
	}
	// game.vpk is 16 MB shared with the base copy outside the server: not counted.
	// A second copy of it inside the server makes those bytes shared inside the
	// server too, and they are counted once. Which of the two reasons a byte is
	// shared for cannot be told apart, so this counts on the safe side.
	clone("game.vpk", "game2.vpk")
	if got := walkUntil((4 + 16) * mb); got != (4+16)*mb {
		t.Errorf("base file copied inside the server: a walk counts %d MB, want 20 MB", got/mb)
	}
}

func TestSharedMoreThanOnce(t *testing.T) {
	for _, tc := range []struct {
		runs []sharedRun
		want int64
	}{
		{nil, 0},
		{[]sharedRun{{0, 10}}, 0},
		{[]sharedRun{{0, 10}, {10, 20}}, 0},
		{[]sharedRun{{0, 10}, {0, 10}}, 10},
		{[]sharedRun{{0, 10}, {0, 10}, {0, 10}}, 10},
		{[]sharedRun{{5, 15}, {0, 10}}, 5},
		{[]sharedRun{{0, 100}, {10, 20}, {30, 40}, {35, 60}}, 40},
		{[]sharedRun{{0, 10}, {20, 30}, {5, 25}}, 10},
	} {
		if got := sharedMoreThanOnce(tc.runs); got != tc.want {
			t.Errorf("sharedMoreThanOnce(%v) = %d, want %d", tc.runs, got, tc.want)
		}
	}
}

// Cutting a shared file to an end inside a block makes the filesystem copy
// that block. With the limit reached, that is refused and changes nothing;
// with room, the block is counted, and the kept usage equals a walk.
func TestSharedExtentsQuotaTruncateInsideBlock(t *testing.T) {
	const mb = 1 << 20
	fs, walk := sharedVolume(t, true, 4*mb)
	f, err := fs.Touch("game.vpk", os.O_WRONLY, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.Truncate(8*mb + 100); !IsErrorCode(err, ErrCodeDiskSpace) {
		t.Errorf("cut to 8 MB + 100 with the limit reached: err = %v, want a disk space error", err)
	}
	if st, _ := f.Stat(); st.Size() != 16*mb {
		t.Errorf("file size after the refused cut = %d, want 16 MB", st.Size())
	}
	if got := fs.CachedUsage(); got != 4*mb {
		t.Errorf("usage after the refused cut = %d bytes, want 4 MB", got)
	}
	if err := f.Truncate(8 * mb); err != nil {
		t.Errorf("cut to 8 MB, on a block edge: %v", err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	if kept, walked := fs.CachedUsage(), walk(); kept != walked || walked != 4*mb {
		t.Errorf("after the cut on a block edge: kept %d bytes, a walk %d, want 4 MB both", kept, walked)
	}

	fs, walk = sharedVolume(t, true, 0)
	f, err = fs.Touch("game.vpk", os.O_WRONLY, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.Truncate(8*mb + 100); err != nil {
		t.Fatal(err)
	}
	if err := f.Truncate(8*mb + 5000); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	if kept, walked := fs.CachedUsage(), walk(); kept != walked {
		t.Errorf("after cutting and growing inside blocks: kept %d bytes, a walk counts %d", kept, walked)
	}

	// Cutting a shared file down to its first byte needs room for that byte, not
	// for the block it is in.
	fs, walk = sharedVolume(t, true, 4*mb+100)
	f, err = fs.Touch("game.vpk", os.O_WRONLY, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.Truncate(1); err != nil {
		t.Errorf("cut to 1 byte with room for 100: %v", err)
	}
	// Cutting to the size the file already has changes nothing and needs no room.
	if err := f.Truncate(1); err != nil {
		t.Errorf("cut to the size it has: %v", err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	// XFS copies the block for the new end at once and counts the byte; btrfs
	// leaves it shared until it is written.
	if kept, walked := fs.CachedUsage(), walk(); kept != walked || walked < 4*mb || walked > 4*mb+1 {
		t.Errorf("after the cut to 1 byte: kept %d bytes, a walk %d, want the same, 4 MB or 4 MB + 1", kept, walked)
	}
}

// A handle that was opened before the file changed through another handle
// counts from the file as it is, not as it was when the handle was opened.
func TestSharedExtentsQuotaOldHandle(t *testing.T) {
	const mb = 1 << 20
	same := func(t *testing.T, fs *Filesystem, walk func() int64, what string, want int64) {
		t.Helper()
		kept, walked := fs.CachedUsage(), walk()
		if walked != want {
			t.Errorf("%s: a walk counts %d bytes, want %d", what, walked, want)
		}
		if kept != walked {
			t.Errorf("%s: usage kept = %d bytes, a walk counts %d", what, kept, walked)
		}
	}
	open := func(t *testing.T, fs *Filesystem, name string, flag int) File {
		t.Helper()
		f, err := fs.Touch(name, flag, 0o644)
		if err != nil {
			t.Fatal(err)
		}
		return f
	}

	t.Run("emptied through another handle", func(t *testing.T) {
		fs, walk := sharedVolume(t, true, 0)
		a := open(t, fs, "game.vpk", os.O_WRONLY)
		b := open(t, fs, "game.vpk", os.O_WRONLY|os.O_TRUNC)
		same(t, fs, walk, "after the other handle emptied it", 4*mb)
		if err := a.Truncate(0); err != nil {
			t.Fatal(err)
		}
		same(t, fs, walk, "after cutting the empty file through the old handle", 4*mb)
		if err := a.Close(); err != nil {
			t.Fatal(err)
		}
		same(t, fs, walk, "after closing the old handle", 4*mb)
		if err := b.Close(); err != nil {
			t.Fatal(err)
		}
		same(t, fs, walk, "after closing both", 4*mb)
	})
	t.Run("an own file emptied through another handle", func(t *testing.T) {
		fs, walk := sharedVolume(t, true, 0)
		a := open(t, fs, "own.dat", os.O_WRONLY)
		b := open(t, fs, "own.dat", os.O_WRONLY|os.O_TRUNC)
		same(t, fs, walk, "after the other handle emptied it", 0)
		for _, f := range []File{a, b} {
			if err := f.Close(); err != nil {
				t.Fatal(err)
			}
		}
		same(t, fs, walk, "after closing both", 0)
	})
	t.Run("cut twice to the same size", func(t *testing.T) {
		fs, walk := sharedVolume(t, true, 0)
		a := open(t, fs, "game.vpk", os.O_WRONLY)
		b := open(t, fs, "game.vpk", os.O_WRONLY)
		// 1 MB of the file's own, so that a wrong refund would show.
		if _, err := a.WriteAt(bytes.Repeat([]byte{3}, mb), 0); err != nil {
			t.Fatal(err)
		}
		if err := a.Truncate(8 * mb); err != nil {
			t.Fatal(err)
		}
		same(t, fs, walk, "after the first cut", 5*mb)
		if err := b.Truncate(8 * mb); err != nil {
			t.Fatal(err)
		}
		same(t, fs, walk, "after the same cut through the other handle", 5*mb)
		for _, f := range []File{a, b} {
			if err := f.Close(); err != nil {
				t.Fatal(err)
			}
		}
		same(t, fs, walk, "after closing both", 5*mb)
	})
	t.Run("shared after it was opened", func(t *testing.T) {
		fs, walk := sharedVolume(t, true, 0)
		a := open(t, fs, "own.dat", os.O_WRONLY)
		// Something outside the server takes a reflink copy of the file, and a
		// usage walk then leaves its bytes out.
		outside := filepath.Join(filepath.Dir(fs.Path()), "copy.bin")
		if out, err := exec.Command("cp", "--reflink=always", filepath.Join(fs.Path(), "own.dat"), outside).CombinedOutput(); err != nil {
			t.Fatalf("reflink copy: %v %s", err, out)
		}
		exec.Command("sync", "-f", fs.Path()).Run()
		if _, err := fs.recalculateDiskUsage(true); err != nil {
			t.Fatal(err)
		}
		same(t, fs, walk, "after the walk", 0)
		if _, err := a.WriteAt(bytes.Repeat([]byte{4}, mb), mb); err != nil {
			t.Fatal(err)
		}
		same(t, fs, walk, "after 1 MB through the handle opened before", mb)
		if err := a.Close(); err != nil {
			t.Fatal(err)
		}
		same(t, fs, walk, "after closing", mb)
	})
}

// An append is counted where it lands, at the end of the file, before it is
// written: one that does not fit is refused then, not found out at Close.
func TestSharedExtentsQuotaAppend(t *testing.T) {
	fs, walk := sharedVolume(t, true, 0)
	bs := volumeBlockSize(t, fs)
	cut, err := fs.Touch("game.vpk", os.O_WRONLY, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	// End the shared file one byte into a block: that byte is its own now.
	if err := cut.Truncate(2*bs + 1); err != nil {
		t.Fatal(err)
	}
	if err := cut.Close(); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"game.vpk", "own.dat"} {
		f, err := fs.Touch(name, os.O_WRONLY|os.O_APPEND, 0o644)
		if err != nil {
			t.Fatal(err)
		}
		before := fs.CachedUsage()
		fs.SetDiskLimit(before + 5000)
		if _, err := f.Write(bytes.Repeat([]byte{8}, 6000)); !IsErrorCode(err, ErrCodeDiskSpace) {
			t.Errorf("%s: append of 6000 bytes with room for 5000: err = %v, want a disk space error", name, err)
		}
		if got := fs.CachedUsage(); got != before {
			t.Errorf("%s: usage after the refused append = %d bytes, want %d", name, got, before)
		}
		for i := 0; i < 2; i++ {
			if _, err := f.Write(bytes.Repeat([]byte{8}, 100)); err != nil {
				t.Fatalf("%s: append of 100 bytes: %v", name, err)
			}
		}
		// Counted before the handle is closed. The block the file ended in may
		// have been copied by the append too, where the filesystem had left it
		// shared.
		if kept, walked := fs.CachedUsage(), walk(); kept != walked || kept < before+200 || kept > before+200+bs {
			t.Errorf("%s: after two appends of 100 bytes: kept %d bytes, a walk %d, want the same, %d plus at most a block", name, kept, walked, before+200)
		}
		if err := f.Close(); err != nil {
			t.Fatal(err)
		}
		if kept, walked := fs.CachedUsage(), walk(); kept != walked {
			t.Errorf("%s: after closing: kept %d bytes, a walk counts %d", name, kept, walked)
		}
	}
}

// failExtents makes every read of an extent map fail with err, until the
// returned function is called or the test ends.
func failExtents(t *testing.T, err error) (restore func()) {
	t.Helper()
	old := readExtents
	readExtents = func(*os.File, int64, int64, bool, func(logical, physical, length uint64)) (int64, error) {
		return 0, err
	}
	restore = func() { readExtents = old }
	t.Cleanup(restore)
	return restore
}

// When the extent map of a file cannot be read, nothing may get past the disk
// limit uncounted and nothing may be given back that was not counted: a write
// or truncate through a handle is refused, and removing or emptying a file
// gives nothing back and has the usage counted again.
func TestSharedExtentsLookupFails(t *testing.T) {
	const mb = 1 << 20
	old := recountDelay
	recountDelay = 0
	t.Cleanup(func() { recountDelay = old })

	t.Run("write and truncate are refused", func(t *testing.T) {
		fs, _ := sharedVolume(t, true, 0)
		f, err := fs.Touch("game.vpk", os.O_WRONLY, 0o644)
		if err != nil {
			t.Fatal(err)
		}
		defer f.Close()
		failExtents(t, syscall.EIO)
		if n, err := f.WriteAt(bytes.Repeat([]byte{2}, mb), 2*mb); !errors.Is(err, syscall.EIO) || n != 0 {
			t.Errorf("write into the file: n = %d, err = %v, want 0 and the lookup error", n, err)
		}
		if err := f.Truncate(8*mb + 100); !errors.Is(err, syscall.EIO) {
			t.Errorf("truncate: err = %v, want the lookup error", err)
		}
		if st, _ := f.Stat(); st.Size() != 16*mb {
			t.Errorf("file size = %d, want 16 MB as before", st.Size())
		}
		if got := fs.CachedUsage(); got != 4*mb {
			t.Errorf("usage = %d bytes, want 4 MB as before", got)
		}
		// A write past the end touches no existing block: no lookup, no refusal.
		if _, err := f.WriteAt(bytes.Repeat([]byte{2}, mb), 16*mb); err != nil {
			t.Errorf("write past the end: %v", err)
		}
		if got := fs.CachedUsage(); got != 5*mb {
			t.Errorf("usage after 1 MB past the end = %d bytes, want 5 MB", got)
		}
	})
	for name, remove := range map[string]func(fs *Filesystem) error{
		"delete a file": func(fs *Filesystem) error { return fs.Delete("own.dat") },
		"delete a directory": func(fs *Filesystem) error {
			if err := fs.Rename("own.dat", "d/own.dat"); err != nil {
				return err
			}
			return fs.Delete("d")
		},
		"open with truncate": func(fs *Filesystem) error {
			f, err := fs.Touch("own.dat", os.O_WRONLY|os.O_TRUNC, 0o644)
			if err != nil {
				return err
			}
			return f.Close()
		},
		"replace the content": func(fs *Filesystem) error {
			return fs.Write("own.dat", bytes.NewReader(nil), 0, 0o644)
		},
	} {
		t.Run(name, func(t *testing.T) {
			fs, walk := sharedVolume(t, true, 0)
			if err := os.Mkdir(filepath.Join(fs.Path(), "d"), 0o755); err != nil {
				t.Fatal(err)
			}
			// A fresh lookup, so that only a recount makes the next one walk again.
			if _, err := fs.recalculateDiskUsage(true); err != nil {
				t.Fatal(err)
			}
			restore := failExtents(t, syscall.EIO)
			if err := remove(fs); err != nil {
				t.Fatal(err)
			}
			// The 4 MB of own.dat are gone but could not be measured: still counted.
			if got := fs.CachedUsage(); got != 4*mb {
				t.Errorf("usage = %d bytes, want the 4 MB still counted", got)
			}
			restore()
			walked := walk()
			if got, err := fs.DiskUsage(false); err != nil || got != walked || walked != 0 {
				t.Errorf("the next lookup gives %d bytes (err %v), a walk %d, want 0 both", got, err, walked)
			}
		})
	}
	t.Run("the walk counts the whole file", func(t *testing.T) {
		fs, _ := sharedVolume(t, true, 0)
		failExtents(t, syscall.EIO)
		if got, err := fs.DirectorySize("."); err != nil || got != 20*mb {
			t.Errorf("walk = %d bytes (err %v), want all 20 MB", got, err)
		}
	})
}

// On a filesystem without an extent map there are no shared bytes to leave
// out: with the key on everything is counted in full, and nothing is refused.
func TestSharedExtentsNoExtentMap(t *testing.T) {
	const mb = 1 << 20
	fs, _ := sharedVolume(t, true, 0)
	failExtents(t, syscall.EOPNOTSUPP)
	same := func(what string, want int64) {
		t.Helper()
		walked, err := fs.DirectorySize(".")
		if err != nil {
			t.Fatal(err)
		}
		if kept := fs.CachedUsage(); kept != walked || walked != want {
			t.Errorf("%s: kept %d bytes, a walk %d, want %d both", what, kept, walked, want)
		}
	}
	if _, err := fs.recalculateDiskUsage(true); err != nil {
		t.Fatal(err)
	}
	same("at the start", 20*mb)
	f, err := fs.Touch("game.vpk", os.O_WRONLY, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteAt(bytes.Repeat([]byte{2}, mb), 2*mb); err != nil {
		t.Fatal(err)
	}
	same("after a write in place", 20*mb)
	if err := f.Truncate(8*mb + 100); err != nil {
		t.Fatal(err)
	}
	same("after a truncate", 12*mb+100)
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	if err := fs.Delete("game.vpk"); err != nil {
		t.Fatal(err)
	}
	same("after a delete", 4*mb)
}

// A shared extent that is encoded (compressed) is counted like one that is not
// shared: where it sits on the disk says nothing about its length there.
func TestLeftOut(t *testing.T) {
	for _, c := range []struct {
		flags uint32
		want  bool
	}{
		{0, false},
		{fiemapExtentLast, false},
		{fiemapExtentShare, true},
		{fiemapExtentShare | fiemapExtentLast, true},
		{fiemapExtentShare | fiemapExtentEncoded, false},
		{fiemapExtentEncoded, false},
	} {
		if got := leftOut(c.flags); got != c.want {
			t.Errorf("leftOut(%#x) = %v, want %v", c.flags, got, c.want)
		}
	}
}

// Bytes shared between a server's own files are counted once by the walk. What
// a change to one copy does to that depends on the other copies, so between
// walks it is counted on the safe side, and the stored usage is marked as out
// of date so that the next lookup walks again.
func TestSharedExtentsQuotaInsideCopies(t *testing.T) {
	const mb = 1 << 20
	old := recountDelay
	recountDelay = 0
	t.Cleanup(func() { recountDelay = old })

	setup := func(t *testing.T) (*Filesystem, func() int64, string) {
		fs, walk := sharedVolume(t, true, 0)
		vol := fs.Path()
		if err := os.Mkdir(filepath.Join(vol, "d"), 0o755); err != nil {
			t.Fatal(err)
		}
		// Two copies of own.dat inside d: 4 MB that is shared inside the server only.
		for _, n := range []string{"d/c1", "d/c2"} {
			if out, err := exec.Command("cp", "--reflink=always", filepath.Join(vol, "own.dat"), filepath.Join(vol, n)).CombinedOutput(); err != nil {
				t.Fatalf("reflink copy: %v %s", err, out)
			}
		}
		if _, err := fs.recalculateDiskUsage(true); err != nil {
			t.Fatal(err)
		}
		if got := fs.CachedUsage(); got != 4*mb {
			t.Fatalf("usage with three copies of 4 MB = %d bytes, want 4 MB", got)
		}
		return fs, walk, vol
	}
	// settled waits for the filesystem to finish freeing what was removed, then
	// compares the kept usage with a walk, before and after the next lookup.
	settled := func(t *testing.T, fs *Filesystem, walk func() int64, what string, want int64) {
		t.Helper()
		time.Sleep(300 * time.Millisecond)
		kept, walked := fs.CachedUsage(), walk()
		if walked != want {
			t.Errorf("%s: a walk counts %d bytes, want %d", what, walked, want)
		}
		if kept < walked {
			t.Errorf("%s: usage kept = %d bytes, below a walk's %d", what, kept, walked)
		}
		if got, err := fs.DiskUsage(false); err != nil || got != walked {
			t.Errorf("%s: the next lookup gives %d bytes (err %v), want a walk's %d", what, got, err, walked)
		}
	}

	t.Run("delete the directory, one copy stays", func(t *testing.T) {
		fs, walk, _ := setup(t)
		if err := fs.Delete("d"); err != nil {
			t.Fatal(err)
		}
		settled(t, fs, walk, "after the delete", 4*mb)
	})
	t.Run("delete every copy", func(t *testing.T) {
		fs, walk, _ := setup(t)
		if err := fs.Delete("own.dat"); err != nil {
			t.Fatal(err)
		}
		if err := fs.Delete("d"); err != nil {
			t.Fatal(err)
		}
		settled(t, fs, walk, "after the deletes", 0)
	})
	t.Run("delete one copy", func(t *testing.T) {
		fs, walk, _ := setup(t)
		if err := fs.Delete("d/c1"); err != nil {
			t.Fatal(err)
		}
		settled(t, fs, walk, "after the delete", 4*mb)
	})
	t.Run("write into one copy", func(t *testing.T) {
		fs, walk, _ := setup(t)
		f, err := fs.Touch("d/c1", os.O_WRONLY, 0o644)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := f.WriteAt(bytes.Repeat([]byte{9}, mb), mb); err != nil {
			t.Fatal(err)
		}
		if err := f.Close(); err != nil {
			t.Fatal(err)
		}
		settled(t, fs, walk, "after the write", 5*mb)
	})
	t.Run("empty one copy", func(t *testing.T) {
		fs, walk, _ := setup(t)
		f, err := fs.Touch("d/c2", os.O_WRONLY|os.O_TRUNC, 0o644)
		if err != nil {
			t.Fatal(err)
		}
		if err := f.Close(); err != nil {
			t.Fatal(err)
		}
		settled(t, fs, walk, "after the truncate", 4*mb)
	})
}

// Many random changes to files reflinked from a base, through Wings. After
// every one the usage Wings keeps has to equal what a fresh walk counts.
func TestSharedExtentsQuotaRandom(t *testing.T) {
	base := os.Getenv("WINGS_TEST_REFLINK_DIR")
	if base == "" {
		t.Skip("WINGS_TEST_REFLINK_DIR not set (needs XFS with reflink or btrfs)")
	}
	dir, err := os.MkdirTemp(base, "random")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	vol := filepath.Join(dir, "vol")
	if err := os.Mkdir(vol, 0o755); err != nil {
		t.Fatal(err)
	}
	// Sizes that are not a whole number of blocks, on purpose.
	sizes := map[string]int{"a.vpk": 2<<20 + 1234, "b.vpk": 3<<20 + 4000}
	names := []string{"a.vpk", "b.vpk", "own.dat"}
	for n, size := range sizes {
		if err := os.WriteFile(filepath.Join(dir, n), bytes.Repeat([]byte{7}, size), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	config.Set(&config.Configuration{AuthenticationToken: "abc", System: config.SystemConfiguration{
		RootDirectory: "/server", DiskCheckInterval: 150, SkipSharedExtents: true}})
	fs, err := New(vol, 0, []string{})
	if err != nil {
		t.Fatal(err)
	}
	fs.isTest = true
	// restore puts a fresh reflink copy of the base file in place, the way an
	// installer outside Wings would, and has Wings count again.
	restore := func(n string) {
		t.Helper()
		os.Remove(filepath.Join(vol, n))
		if out, err := exec.Command("cp", "--reflink=always", filepath.Join(dir, n), filepath.Join(vol, n)).CombinedOutput(); err != nil {
			t.Fatalf("reflink copy: %v %s", err, out)
		}
		exec.Command("sync", "-f", vol).Run()
		if _, err := fs.recalculateDiskUsage(true); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(vol, "own.dat"), bytes.Repeat([]byte{1}, 300<<10+77), 0o644); err != nil {
		t.Fatal(err)
	}
	restore("a.vpk")
	restore("b.vpk")
	needPlainShared(t, filepath.Join(vol, "a.vpk"))

	seed := time.Now().UnixNano()
	if v := os.Getenv("WINGS_TEST_SEED"); v != "" {
		fmt.Sscan(v, &seed)
	}
	t.Logf("seed %d (set WINGS_TEST_SEED to repeat)", seed)
	rng := rand.New(rand.NewSource(seed))
	size := func(n string) int64 {
		st, err := os.Stat(filepath.Join(vol, n))
		if err != nil {
			return 0
		}
		return st.Size()
	}
	data := func(n int) []byte { return bytes.Repeat([]byte{byte(rng.Intn(250) + 1)}, n) }
	steps := 400
	if testing.Short() {
		steps = 60
	}
	// Handles that stay open over many steps, while the files change under them
	// through other handles and other calls.
	type held struct {
		name    string
		f       File
		appends bool
	}
	var pool []held
	closeAll := func(name string) {
		t.Helper()
		kept := pool[:0]
		for _, h := range pool {
			if h.name != name {
				kept = append(kept, h)
				continue
			}
			if err := h.f.Close(); err != nil {
				t.Fatal(err)
			}
		}
		pool = kept
	}
	t.Cleanup(func() {
		for _, h := range pool {
			h.f.Close()
		}
	})
	for i := 0; i < steps; i++ {
		n := names[rng.Intn(len(names))]
		var what string
		switch op := rng.Intn(14); op {
		case 9: // open a handle and keep it
			if len(pool) >= 5 {
				h := pool[0]
				pool = pool[1:]
				what = "close the oldest kept handle, on " + h.name
				if err := h.f.Close(); err != nil {
					t.Fatal(err)
				}
				break
			}
			h := held{name: n, appends: rng.Intn(3) == 0}
			flag := os.O_RDWR | os.O_CREATE
			if h.appends {
				flag = os.O_WRONLY | os.O_CREATE | os.O_APPEND
			}
			what = fmt.Sprintf("open and keep a handle on %s (append %v)", n, h.appends)
			var err error
			if h.f, err = fs.Touch(n, flag, 0o644); err != nil {
				t.Fatal(err)
			}
			pool = append(pool, h)
		case 10, 11, 12: // write or cut through a kept handle
			if len(pool) == 0 {
				what = "nothing kept"
				break
			}
			h := pool[rng.Intn(len(pool))]
			l := 1 + rng.Intn(150<<10)
			switch {
			case h.appends:
				what = fmt.Sprintf("append %d to %s through a kept handle", l, h.name)
				if _, err := h.f.Write(data(l)); err != nil {
					t.Fatalf("step %d %s: %v", i, what, err)
				}
			case op == 12:
				to := rng.Int63n(size(h.name) + 100<<10)
				what = fmt.Sprintf("truncate %s from %d to %d through a kept handle", h.name, size(h.name), to)
				if err := h.f.Truncate(to); err != nil {
					t.Fatalf("step %d %s: %v", i, what, err)
				}
			default:
				off := rng.Int63n(size(h.name) + 8192)
				what = fmt.Sprintf("write %d at %d to %s (%d bytes) through a kept handle", l, off, h.name, size(h.name))
				if _, err := h.f.WriteAt(data(l), off); err != nil {
					t.Fatalf("step %d %s: %v", i, what, err)
				}
			}
		case 13: // close a kept handle
			if len(pool) == 0 {
				what = "nothing kept"
				break
			}
			k := rng.Intn(len(pool))
			what = "close a kept handle on " + pool[k].name
			if err := pool[k].f.Close(); err != nil {
				t.Fatal(err)
			}
			pool = append(pool[:k], pool[k+1:]...)
		case 0, 1, 2: // write somewhere in or just past the file, through one or two handles
			handles := 1 + rng.Intn(2)
			var fl []File
			for h := 0; h < handles; h++ {
				f, err := fs.Touch(n, os.O_RDWR|os.O_CREATE, 0o644)
				if err != nil {
					t.Fatal(err)
				}
				fl = append(fl, f)
			}
			what = fmt.Sprintf("%d handle(s) on %s:", handles, n)
			for w := 0; w < 1+rng.Intn(4); w++ {
				off, l := rng.Int63n(size(n)+8192), 1+rng.Intn(200<<10)
				if rng.Intn(3) == 0 {
					off -= off % 4096
				}
				what += fmt.Sprintf(" write %d at %d;", l, off)
				if _, err := fl[rng.Intn(handles)].WriteAt(data(l), off); err != nil {
					t.Fatalf("step %d %s: %v", i, what, err)
				}
			}
			for _, f := range fl {
				if err := f.Close(); err != nil {
					t.Fatal(err)
				}
			}
		case 3: // append
			l := 1 + rng.Intn(100<<10)
			what = fmt.Sprintf("append %d to %s", l, n)
			f, err := fs.Touch(n, os.O_WRONLY|os.O_APPEND|os.O_CREATE, 0o644)
			if err != nil {
				t.Fatal(err)
			}
			for w := 0; w < 1+rng.Intn(3); w++ {
				if _, err := f.Write(data(l)); err != nil {
					t.Fatal(err)
				}
			}
			if err := f.Close(); err != nil {
				t.Fatal(err)
			}
		case 4: // cut or extend
			to := rng.Int63n(size(n) + 100<<10)
			what = fmt.Sprintf("truncate %s from %d to %d", n, size(n), to)
			f, err := fs.Touch(n, os.O_WRONLY|os.O_CREATE, 0o644)
			if err != nil {
				t.Fatal(err)
			}
			if err := f.Truncate(to); err != nil {
				t.Fatal(err)
			}
			if rng.Intn(2) == 0 {
				l := 1 + rng.Intn(50<<10)
				what += fmt.Sprintf(", then write %d at the end", l)
				if _, err := f.WriteAt(data(l), to); err != nil {
					t.Fatal(err)
				}
			}
			if err := f.Close(); err != nil {
				t.Fatal(err)
			}
		case 5: // replace the content
			l := rng.Intn(1 << 20)
			what = fmt.Sprintf("replace %s with %d bytes", n, l)
			if err := fs.Write(n, bytes.NewReader(data(l)), int64(l), 0o644); err != nil {
				t.Fatal(err)
			}
		case 6: // open with truncate and write
			l := rng.Intn(300 << 10)
			what = fmt.Sprintf("open %s with truncate, write %d", n, l)
			f, err := fs.Touch(n, os.O_WRONLY|os.O_TRUNC|os.O_CREATE, 0o644)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := f.Write(data(l)); err != nil {
				t.Fatal(err)
			}
			if err := f.Close(); err != nil {
				t.Fatal(err)
			}
		case 7: // delete
			what = "delete " + n
			// A write to a file that is gone from the tree is not what is tested here.
			closeAll(n)
			if err := fs.Delete(n); err != nil {
				t.Fatal(err)
			}
		case 8: // a usage walk, or a fresh copy of a base file
			if n == "own.dat" || rng.Intn(2) == 0 {
				what = "usage walk"
				if _, err := fs.recalculateDiskUsage(true); err != nil {
					t.Fatal(err)
				}
			} else {
				what = "fresh reflink copy of " + n
				closeAll(n)
				restore(n)
			}
		}
		kept := fs.CachedUsage()
		walked, err := fs.DirectorySize(".")
		if err != nil {
			t.Fatal(err)
		}
		if kept != walked {
			t.Fatalf("step %d (%s): usage kept = %d bytes, a walk counts %d (off by %d)", i, what, kept, walked, kept-walked)
		}
	}
}

// Usage walks running while files are written in place: a walk sees each write
// either not at all or whole, so when everything has stopped the kept usage
// equals a fresh walk without one having to run last.
func TestSharedExtentsQuotaWalkDuringWrites(t *testing.T) {
	const mb = 1 << 20
	fs, walk := sharedVolume(t, true, 0)
	stop := make(chan struct{})
	walks := make(chan int, 1)
	go func() {
		n := 0
		for {
			select {
			case <-stop:
				walks <- n
				return
			default:
			}
			if _, err := fs.recalculateDiskUsage(true); err != nil {
				t.Error(err)
			}
			n++
		}
	}()
	var wg sync.WaitGroup
	for w := 0; w < 4; w++ {
		wg.Add(1)
		go func(w int) {
			defer wg.Done()
			rng := rand.New(rand.NewSource(int64(w)))
			f, err := fs.Touch("game.vpk", os.O_WRONLY, 0o644)
			if err != nil {
				t.Error(err)
				return
			}
			defer f.Close()
			for i := 0; i < 150; i++ {
				l := 1 + rng.Intn(64<<10)
				if _, err := f.WriteAt(bytes.Repeat([]byte{byte(w + 1)}, l), rng.Int63n(16*mb-int64(l))); err != nil {
					t.Error(err)
					return
				}
			}
		}(w)
	}
	wg.Wait()
	close(stop)
	n := <-walks
	kept, walked := fs.CachedUsage(), walk()
	t.Logf("%d walks ran during 600 writes", n)
	if kept != walked {
		t.Errorf("usage kept = %d bytes, a walk counts %d (off by %d)", kept, walked, kept-walked)
	}
}

// TestSharedExtentsQuotaManyAtOnce runs many changes to the same few files at
// the same time, through everything Wings changes a file with: handles that
// write, append and truncate, opens with truncate, replacements and, in the
// second half of the rounds, deletes. Every change is measured, made and
// settled as one step, so without deletes the kept usage equals a fresh walk
// when they have all finished. A handle that goes on changing a file after it
// was deleted stays counted for what it adds until it is closed: the kept
// usage is then never below a walk, and the next lookup counts again and
// agrees with it.
func TestSharedExtentsQuotaManyAtOnce(t *testing.T) {
	const mb = 1 << 20
	old := recountDelay
	recountDelay = 0
	t.Cleanup(func() { recountDelay = old })
	rounds := 12
	if testing.Short() {
		rounds = 4
	}
	for round := 0; round < rounds; round++ {
		deletes := round >= rounds/2
		fs, walk := sharedVolume(t, true, 0)
		if _, err := fs.recalculateDiskUsage(true); err != nil {
			t.Fatal(err)
		}
		names := []string{"game.vpk", "own.dat", "new.dat"}
		ops := 7
		if deletes {
			ops = 9
		}
		var wg sync.WaitGroup
		for w := 0; w < 8; w++ {
			wg.Add(1)
			go func(seed int64) {
				defer wg.Done()
				rng := rand.New(rand.NewSource(seed))
				for i := 0; i < 60; i++ {
					n := names[rng.Intn(len(names))]
					var err error
					switch rng.Intn(ops) {
					case 0, 1, 2:
						var f File
						if f, err = fs.Touch(n, os.O_RDWR|os.O_CREATE, 0o644); err != nil {
							break
						}
						for k := 0; k < 1+rng.Intn(3) && err == nil; k++ {
							_, err = f.WriteAt(bytes.Repeat([]byte{byte(seed)}, 1+rng.Intn(100<<10)), rng.Int63n(17*mb))
						}
						if cerr := f.Close(); err == nil {
							err = cerr
						}
					case 3:
						var f File
						if f, err = fs.Touch(n, os.O_WRONLY|os.O_CREATE|os.O_APPEND, 0o644); err != nil {
							break
						}
						_, err = f.Write(bytes.Repeat([]byte{byte(seed)}, 1+rng.Intn(50<<10)))
						if cerr := f.Close(); err == nil {
							err = cerr
						}
					case 4:
						var f File
						if f, err = fs.Touch(n, os.O_WRONLY|os.O_CREATE, 0o644); err != nil {
							break
						}
						err = f.Truncate(rng.Int63n(17 * mb))
						if cerr := f.Close(); err == nil {
							err = cerr
						}
					case 5:
						var f File
						if f, err = fs.Touch(n, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o644); err != nil {
							break
						}
						err = f.Close()
					case 6:
						l := rng.Intn(200 << 10)
						err = fs.Write(n, bytes.NewReader(bytes.Repeat([]byte{byte(seed)}, l)), int64(l), 0o644)
					case 7:
						err = fs.Delete(n)
					case 8:
						l := rng.Intn(200 << 10)
						err = fs.Writefile(n, bytes.NewReader(bytes.Repeat([]byte{byte(seed)}, l)))
					}
					if err != nil && !errors.Is(err, os.ErrNotExist) {
						t.Errorf("round %d: %v", round, err)
						return
					}
				}
			}(int64(round*100 + w + 1))
		}
		wg.Wait()
		kept, walked := fs.CachedUsage(), walk()
		if !deletes && kept != walked {
			t.Fatalf("round %d: usage kept = %d bytes, a walk counts %d (off by %d)", round, kept, walked, kept-walked)
		}
		if kept < walked {
			t.Fatalf("round %d: usage kept = %d bytes is below the %d a walk counts", round, kept, walked)
		}
		if got, err := fs.DiskUsage(false); err != nil || got != walked {
			t.Fatalf("round %d: the next lookup gives %d bytes (err %v), a walk counts %d", round, got, err, walked)
		}
	}
}

// TestSharedExtentsChangesWaitForUsageLock checks that, with the key on,
// every change that gives space back (delete, replace, replace in place,
// symlink over a file) waits for the usage lock, so a usage walk never runs in
// the middle of one, and that each still works once the lock is free.
func TestSharedExtentsChangesWaitForUsageLock(t *testing.T) {
	changes := []struct {
		name string
		do   func(fs *Filesystem) error
	}{
		{"delete a file", func(fs *Filesystem) error { return fs.Delete("own.dat") }},
		{"delete a directory", func(fs *Filesystem) error { return fs.Delete("dir") }},
		{"replace a file", func(fs *Filesystem) error { return fs.Writefile("own.dat", bytes.NewReader(nil)) }},
		{"replace a file in place", func(fs *Filesystem) error {
			return fs.Write("own.dat", bytes.NewReader([]byte("new")), 3, 0o644)
		}},
		{"symlink over a file", func(fs *Filesystem) error { return fs.RestoreSymlink("own.dat", "game.vpk") }},
	}
	for _, c := range changes {
		t.Run(c.name, func(t *testing.T) {
			fs, walk := sharedVolume(t, true, 0)
			if err := fs.CreateDirectory("dir", "."); err != nil {
				t.Fatal(err)
			}
			if err := fs.Writefile("dir/a.dat", bytes.NewReader(bytes.Repeat([]byte{2}, 1<<20))); err != nil {
				t.Fatal(err)
			}
			fs.quota.SetUsage(walk())
			before := fs.CachedUsage()

			fs.mu.Lock()
			done := make(chan error, 1)
			go func() { done <- c.do(fs) }()
			select {
			case err := <-done:
				fs.mu.Unlock()
				t.Fatalf("finished while the usage lock was held (err = %v)", err)
			case <-time.After(150 * time.Millisecond):
			}
			if got := fs.CachedUsage(); got != before {
				fs.mu.Unlock()
				t.Fatalf("usage changed while the usage lock was held: %d, was %d", got, before)
			}
			fs.mu.Unlock()
			select {
			case err := <-done:
				if err != nil {
					t.Fatal(err)
				}
			case <-time.After(10 * time.Second):
				t.Fatal("did not finish once the usage lock was free")
			}
			if kept, walked := fs.CachedUsage(), walk(); kept != walked {
				t.Fatalf("usage kept = %d bytes, a walk counts %d", kept, walked)
			}
		})
	}
}

// TestSharedExtentsWriteSmallerOverLimit checks that, with the key on, a
// server that is over its limit can still replace a file of its own with
// smaller content, cannot replace it with larger content, and cannot replace a
// shared file at all.
func TestSharedExtentsWriteSmallerOverLimit(t *testing.T) {
	fs, walk := sharedVolume(t, true, 1<<20)
	// A second file of the server's own keeps it over the limit throughout.
	if err := os.WriteFile(filepath.Join(fs.Path(), "big.dat"), bytes.Repeat([]byte{4}, 2<<20), 0o644); err != nil {
		t.Fatal(err)
	}
	fs.quota.SetUsage(walk())
	if fs.CachedUsage() <= fs.MaxDisk() {
		t.Fatalf("setup: usage %d is not over the limit %d", fs.CachedUsage(), fs.MaxDisk())
	}
	if err := fs.Write("own.dat", bytes.NewReader(bytes.Repeat([]byte{3}, 1<<10)), 1<<10, 0o644); err != nil {
		t.Fatalf("smaller content was refused: %v", err)
	}
	if kept, walked := fs.CachedUsage(), walk(); kept != walked {
		t.Fatalf("usage kept = %d bytes, a walk counts %d", kept, walked)
	}
	err := fs.Write("own.dat", bytes.NewReader(bytes.Repeat([]byte{3}, 2<<10)), 2<<10, 0o644)
	if !IsErrorCode(err, ErrCodeDiskSpace) {
		t.Fatalf("larger content: err = %v, want no space", err)
	}
	if kept, walked := fs.CachedUsage(), walk(); kept != walked {
		t.Fatalf("after the refusal: usage kept = %d bytes, a walk counts %d", kept, walked)
	}
	// Replacing a shared file gives nothing back, so even content smaller than
	// the file does not fit, and the file is left as it was.
	err = fs.Write("game.vpk", bytes.NewReader(bytes.Repeat([]byte{3}, 1<<10)), 1<<10, 0o644)
	if !IsErrorCode(err, ErrCodeDiskSpace) {
		t.Fatalf("smaller content over a shared file: err = %v, want no space", err)
	}
	if st, err := os.Stat(filepath.Join(fs.Path(), "game.vpk")); err != nil || st.Size() != 16<<20 {
		t.Fatalf("the shared file was changed by the refused write (size %d, err %v)", st.Size(), err)
	}
	if kept, walked := fs.CachedUsage(), walk(); kept != walked {
		t.Fatalf("after the second refusal: usage kept = %d bytes, a walk counts %d", kept, walked)
	}
}

// TestSharedExtentsWriteShort checks that, with the key on, replacing a file
// with content that turns out shorter than announced leaves the file at the
// length that arrived, and counted at that length.
func TestSharedExtentsWriteShort(t *testing.T) {
	for _, name := range []string{"own.dat", "game.vpk", "new.dat"} {
		t.Run(name, func(t *testing.T) {
			fs, walk := sharedVolume(t, true, 0)
			fs.quota.SetUsage(walk())
			if err := fs.Write(name, bytes.NewReader(bytes.Repeat([]byte{5}, 10<<10)), 100<<10, 0o644); err != nil {
				t.Fatal(err)
			}
			st, err := os.Stat(filepath.Join(fs.Path(), name))
			if err != nil {
				t.Fatal(err)
			}
			if st.Size() != 10<<10 {
				t.Fatalf("file is %d bytes, want the %d that arrived", st.Size(), 10<<10)
			}
			if kept, walked := fs.CachedUsage(), walk(); kept != walked {
				t.Fatalf("usage kept = %d bytes, a walk counts %d", kept, walked)
			}
		})
	}
}

// TestSharedExtentsQuotaHandleOnRemovedFile checks a handle that stays open on
// a file after Wings removed or replaced it. What removed the file gave its
// bytes back, so cutting the file down through the handle gives nothing back a
// second time. What the handle adds is counted while it is open, and once it
// is closed the usage is counted again.
func TestSharedExtentsQuotaHandleOnRemovedFile(t *testing.T) {
	const mb = 1 << 20
	old := recountDelay
	recountDelay = 0
	t.Cleanup(func() { recountDelay = old })
	removals := map[string]func(fs *Filesystem) error{
		"deleted":  func(fs *Filesystem) error { return fs.Delete("own.dat") },
		"replaced": func(fs *Filesystem) error { return fs.Writefile("own.dat", bytes.NewReader(nil)) },
	}
	for name, remove := range removals {
		// The handle writes inside the removed file without cutting it down first.
		t.Run(name+", written to", func(t *testing.T) {
			fs, walk := sharedVolume(t, true, 0)
			if _, err := fs.recalculateDiskUsage(true); err != nil {
				t.Fatal(err)
			}
			f, err := fs.Touch("own.dat", os.O_RDWR, 0o644)
			if err != nil {
				t.Fatal(err)
			}
			if err := remove(fs); err != nil {
				t.Fatal(err)
			}
			if _, err := f.WriteAt(bytes.Repeat([]byte{7}, mb), 4*mb); err != nil {
				t.Fatal(err)
			}
			if got := fs.CachedUsage(); got != mb {
				t.Fatalf("usage after adding 1 MB to the removed file = %d bytes, want 1 MB", got)
			}
			if err := f.Close(); err != nil {
				t.Fatal(err)
			}
			walked := walk()
			if got, err := fs.DiskUsage(false); err != nil || got != walked || walked != 0 {
				t.Fatalf("after the close the next lookup gives %d bytes (err %v), a walk %d, want 0 both", got, err, walked)
			}
		})
		t.Run(name, func(t *testing.T) {
			fs, walk := sharedVolume(t, true, 0)
			if err := fs.Writefile("keep.dat", bytes.NewReader(bytes.Repeat([]byte{6}, 2*mb))); err != nil {
				t.Fatal(err)
			}
			if _, err := fs.recalculateDiskUsage(true); err != nil {
				t.Fatal(err)
			}
			f, err := fs.Touch("own.dat", os.O_RDWR, 0o644)
			if err != nil {
				t.Fatal(err)
			}
			if err := remove(fs); err != nil {
				t.Fatal(err)
			}
			if got := fs.CachedUsage(); got != 2*mb {
				t.Fatalf("usage once own.dat is gone = %d bytes, want the 2 MB of keep.dat", got)
			}
			if err := f.Truncate(mb); err != nil {
				t.Fatal(err)
			}
			if got := fs.CachedUsage(); got != 2*mb {
				t.Fatalf("usage after cutting the removed file down = %d bytes, want 2 MB still", got)
			}
			if _, err := f.WriteAt(bytes.Repeat([]byte{7}, mb), mb); err != nil {
				t.Fatal(err)
			}
			if got := fs.CachedUsage(); got != 3*mb {
				t.Fatalf("usage after adding 1 MB to the removed file = %d bytes, want 3 MB", got)
			}
			if err := f.Close(); err != nil {
				t.Fatal(err)
			}
			walked := walk()
			if got, err := fs.DiskUsage(false); err != nil || got != walked || walked != 2*mb {
				t.Fatalf("after the close the next lookup gives %d bytes (err %v), a walk %d, want 2 MB both", got, err, walked)
			}
		})
	}
}

// TestSharedExtentsQuotaWriteToRemovedFile checks Write on a file that is
// removed between Write opening it and Write measuring it. What removed the
// file gave its bytes back, so Write gives nothing back for the old content a
// second time, counts the new content while it writes it, and has the usage
// counted again when it is done.
func TestSharedExtentsQuotaWriteToRemovedFile(t *testing.T) {
	const mb = 1 << 20
	old := recountDelay
	recountDelay = 0
	t.Cleanup(func() { recountDelay = old })
	fs, walk := sharedVolume(t, true, 0)
	if err := fs.Writefile("keep.dat", bytes.NewReader(bytes.Repeat([]byte{6}, 2*mb))); err != nil {
		t.Fatal(err)
	}
	if _, err := fs.recalculateDiskUsage(true); err != nil {
		t.Fatal(err)
	}

	// Write opens own.dat and then waits for the usage lock.
	fs.mu.Lock()
	done := make(chan error, 1)
	go func() { done <- fs.Write("own.dat", bytes.NewReader(bytes.Repeat([]byte{8}, mb)), mb, 0o644) }()
	time.Sleep(150 * time.Millisecond)
	// Meanwhile the file is removed and its 4 MB are given back, as Delete does.
	if err := os.Remove(filepath.Join(fs.Path(), "own.dat")); err != nil {
		fs.mu.Unlock()
		t.Fatal(err)
	}
	fs.quota.Add(-4 * mb)
	fs.mu.Unlock()
	if err := <-done; err != nil {
		t.Fatal(err)
	}

	if got := fs.CachedUsage(); got != 3*mb {
		t.Fatalf("usage after the write = %d bytes, want 3 MB: keep.dat and the 1 MB written", got)
	}
	walked := walk()
	if got, err := fs.DiskUsage(false); err != nil || got != walked || walked != 2*mb {
		t.Fatalf("the next lookup gives %d bytes (err %v), a walk %d, want 2 MB both", got, err, walked)
	}
}
