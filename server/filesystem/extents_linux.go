//go:build linux

package filesystem

import (
	"errors"
	"os"
	"unsafe"

	"golang.org/x/sys/unix"
)

// FS_IOC_FIEMAP and its structures, from linux/fiemap.h and linux/fs.h.
const (
	fiemapIoctl    = 0xC020660B // _IOWR('f', 11, struct fiemap)
	fiemapFlagSync = 0x00000001
	// An encoded extent (compressed, on btrfs) reports where its compressed
	// data starts but how long it is when read, so it is not a run on the disk.
	fiemapExtentEncoded = 0x00000008
	fiemapExtentLast    = 0x00000001
	fiemapExtentShare   = 0x00002000
	fiemapBatch         = 64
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
// visit, when not nil, is called for every run in [start, end) that sits on the
// disk as it is (not encoded), shared or not, with where it starts in the file,
// where it starts on the disk, its length, and whether it is one of the shared
// runs counted in the result.
func sharedExtentBytes(f *os.File, start, end int64, sync bool, visit func(logical, physical, length uint64, shared bool)) (int64, error) {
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
				if e.Flags&fiemapExtentEncoded == 0 {
					lo, hi := max(e.Logical, from), min(e.Logical+e.Length, to)
					if lo < hi {
						isShared := leftOut(e.Flags)
						if isShared {
							shared += int64(hi - lo)
						}
						if visit != nil {
							visit(lo, e.Physical+(lo-e.Logical), hi-lo, isShared)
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

// leftOut reports whether an extent with these flags is left out of a
// server's usage: it is shared, and it is a plain run on the disk. A shared
// extent that is encoded (compressed) is counted in full like an extent that
// is not shared, because where it sits on the disk cannot be compared with
// other runs, which is what tells a copy inside the server from the base.
func leftOut(flags uint32) bool {
	return flags&fiemapExtentShare != 0 && flags&fiemapExtentEncoded == 0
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

// noExtentMap reports whether err says that the file has no extent map to
// read at all, as on a filesystem without FIEMAP, rather than that reading it
// failed. Such a file has no shared bytes that Wings can know of.
func noExtentMap(err error) bool {
	return errors.Is(err, unix.EOPNOTSUPP) || errors.Is(err, unix.ENOTTY) || errors.Is(err, unix.ENOSYS)
}
