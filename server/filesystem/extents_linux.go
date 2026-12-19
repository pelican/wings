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

// sharedExtentBytes returns how many of the file's first size bytes sit in
// extents the filesystem flags as shared (FIEMAP_EXTENT_SHARED), e.g. reflinked
// with another file. Filesystems without shared extents report none.
//
// visit, when not nil, is called with the physical start and length of every
// shared run found.
func sharedExtentBytes(f *os.File, size int64, visit func(physical, length uint64)) (int64, error) {
	conn, err := f.SyscallConn()
	if err != nil {
		return 0, err
	}
	var shared int64
	var ioErr error
	start := uint64(0)
	end := uint64(size)
	err = conn.Control(func(fd uintptr) {
		for start < end {
			var b fiemapBuf
			b.hdr.Start = start
			b.hdr.Length = end - start
			b.hdr.ExtentCount = fiemapBatch
			if _, _, errno := unix.Syscall(unix.SYS_IOCTL, fd, fiemapIoctl, uintptr(unsafe.Pointer(&b))); errno != 0 {
				ioErr = errno
				return
			}
			n := int(b.hdr.MappedExtents)
			if n == 0 {
				return
			}
			last := false
			prev := start
			for i := 0; i < n; i++ {
				e := b.extents[i]
				if e.Flags&fiemapExtentShare != 0 {
					lo, hi := e.Logical, e.Logical+e.Length
					if hi > end {
						hi = end
					}
					if lo < hi {
						shared += int64(hi - lo)
						if visit != nil {
							visit(e.Physical, hi-lo)
						}
					}
				}
				if e.Flags&fiemapExtentLast != 0 {
					last = true
				}
				start = e.Logical + e.Length
			}
			if last || start <= prev {
				return
			}
		}
	})
	if err != nil {
		return 0, err
	}
	return shared, ioErr
}
