//go:build linux

package filesystem

import (
	"bytes"
	"fmt"
	"math/rand"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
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
