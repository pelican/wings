//go:build linux

package filesystem

import (
	"os"
	"unsafe"

	"golang.org/x/sys/unix"
)

// FS_IOC_FIEMAP and its structures, from linux/fiemap.h and linux/fs.h.
const (
	fiemapIoctl       = 0xC020660B // _IOWR('f', 11, struct fiemap)
	fiemapFlagSync    = 0x00000001
	fiemapExtentLast  = 0x00000001
	fiemapExtentShare = 0x00002000
	fiemapBatch       = 64
)

type fiemapHeader struct {
	Start         uint64
	Length        uint64
	Flags         uint32
	MappedExtents uint32
	ExtentCount   uint32
	Reserved      uint32
}

type fiemapExtent struct {
	Logical    uint64
	Physical   uint64
	Length     uint64
	Reserved64 [2]uint64
	Flags      uint32
	Reserved   [3]uint32
}

type fiemapBuf struct {
	hdr     fiemapHeader
	extents [fiemapBatch]fiemapExtent
}

// sharedExtentBytes returns how many of the file's bytes in [start, end) sit in
// extents the filesystem flags as shared (FIEMAP_EXTENT_SHARED), e.g. reflinked
// with another file. Filesystems without shared extents report none.
//
// Bytes written over a shared extent stay flagged as shared until they are
// written back. With sync set the filesystem writes the file back first
// (FIEMAP_FLAG_SYNC), so the answer is what is on the disk now.
//
// visit, when not nil, is called for every shared run found, with where it
// starts in the file, where it starts on the disk, and its length.
func sharedExtentBytes(f *os.File, start, end int64, sync bool, visit func(logical, physical, length uint64)) (int64, error) {
	if start < 0 {
		start = 0
	}
	if end <= start {
		return 0, nil
	}
	conn, err := f.SyscallConn()
	if err != nil {
		return 0, err
	}
	var shared int64
	var ioErr error
	from, to := uint64(start), uint64(end)
	pos := from
	err = conn.Control(func(fd uintptr) {
		for pos < to {
			var b fiemapBuf
			b.hdr.Start = pos
			b.hdr.Length = to - pos
			b.hdr.ExtentCount = fiemapBatch
			if sync {
				b.hdr.Flags = fiemapFlagSync
				sync = false // once is enough
			}
			if _, _, errno := unix.Syscall(unix.SYS_IOCTL, fd, fiemapIoctl, uintptr(unsafe.Pointer(&b))); errno != 0 {
				ioErr = errno
				return
			}
			n := int(b.hdr.MappedExtents)
			if n == 0 {
				return
			}
			last := false
			prev := pos
			for i := 0; i < n; i++ {
				e := b.extents[i]
				if e.Flags&fiemapExtentShare != 0 {
					lo, hi := max(e.Logical, from), min(e.Logical+e.Length, to)
					if lo < hi {
						shared += int64(hi - lo)
						if visit != nil {
							visit(lo, e.Physical+(lo-e.Logical), hi-lo)
						}
					}
				}
				if e.Flags&fiemapExtentLast != 0 {
					last = true
				}
				pos = e.Logical + e.Length
			}
			if last || pos <= prev {
				return
			}
		}
	})
	if err != nil {
		return 0, err
	}
	return shared, ioErr
}

// flushRange writes the file's bytes in [off, off+n) back to the disk and waits
// for that, so that sharedExtentBytes sees them as they are now. It costs
// nothing when that part of the file has no unwritten changes.
func flushRange(f *os.File, off, n int64) error {
	conn, err := f.SyscallConn()
	if err != nil {
		return err
	}
	var ioErr error
	err = conn.Control(func(fd uintptr) {
		ioErr = unix.SyncFileRange(int(fd), off, n,
			unix.SYNC_FILE_RANGE_WAIT_BEFORE|unix.SYNC_FILE_RANGE_WRITE|unix.SYNC_FILE_RANGE_WAIT_AFTER)
	})
	if err != nil {
		return err
	}
	return ioErr
}

// blockSize is the size of the blocks the file's filesystem shares and copies
// data in, or 4096 if it cannot be read.
func blockSize(f *os.File) int64 {
	conn, err := f.SyscallConn()
	if err != nil {
		return 4096
	}
	var st unix.Statfs_t
	var ioErr error
	if err := conn.Control(func(fd uintptr) { ioErr = unix.Fstatfs(int(fd), &st) }); err != nil || ioErr != nil || st.Bsize <= 0 {
		return 4096
	}
	return int64(st.Bsize)
}
