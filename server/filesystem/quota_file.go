package filesystem

import (
	"io"
	"math"
	"os"
	"sync"
)

// File is the handle returned by [Filesystem.Touch]. Writes made through it are
// accounted against the disk quota of the Filesystem that opened it.
type File interface {
	io.Reader
	io.ReaderAt
	io.Writer
	io.WriterAt
	io.Seeker
	io.Closer
	io.ReaderFrom
	Name() string
	Stat() (os.FileInfo, error)
	Truncate(size int64) error
	Sync() error
}

var _ File = (*quotaFile)(nil)

type quotaFile struct {
	*os.File

	fs   *Filesystem
	mu   sync.Mutex
	size int64
	// shared is the part of size that is not counted against the disk limit:
	// bytes in shared extents with system.skip_shared_extents on (see
	// Filesystem.chargedSize). It is zero otherwise.
	shared int64
	// appends is set for a file opened with O_APPEND: its writes land at the end
	// whatever the offset says, so they never touch the shared bytes.
	appends bool
	// gen is the usage walk that shared is in line with (Filesystem.usageGen).
	// A walk counts the file again from the disk, so shared is read again after one.
	gen uint64
}

func newQuotaFile(fs *Filesystem, file *os.File, size int64) *quotaFile {
	return &quotaFile{File: file, fs: fs, size: size, gen: fs.usageGen.Load()}
}

// refreshSharedLocked reads the file's shared bytes again when a usage walk has
// run since they were last read: the walk counted the file as it is on disk, so
// an earlier reading (or a charge already taken for it) no longer matches.
func (f *quotaFile) refreshSharedLocked() {
	if !f.fs.skipSharedExtents {
		return
	}
	if g := f.fs.usageGen.Load(); g != f.gen {
		f.shared = f.fs.sharedBytes(f.File, f.size)
		f.gen = g
	}
}

func (f *quotaFile) Write(p []byte) (int, error) {
	if len(p) == 0 {
		return f.File.Write(p)
	}

	f.mu.Lock()
	defer f.mu.Unlock()

	off, err := f.File.Seek(0, io.SeekCurrent)
	if err != nil {
		return 0, err
	}

	return f.writeAtLocked(p, off, func() (int, error) {
		return f.File.Write(p)
	})
}

func (f *quotaFile) WriteAt(p []byte, off int64) (int, error) {
	if off < 0 || len(p) == 0 {
		return f.File.WriteAt(p, off)
	}

	f.mu.Lock()
	defer f.mu.Unlock()

	return f.writeAtLocked(p, off, func() (int, error) {
		return f.File.WriteAt(p, off)
	})
}

// WriteString makes sure io.WriteString goes through the quota accounting
// instead of the method promoted from the embedded *os.File.
func (f *quotaFile) WriteString(s string) (int, error) {
	return f.Write([]byte(s))
}

func (f *quotaFile) writeAtLocked(p []byte, off int64, write func() (int, error)) (int, error) {
	f.refreshSharedLocked()
	previousSize := f.size
	end, ok := quotaWriteEnd(off, len(p))
	if !ok {
		return 0, newFilesystemError(ErrCodeDiskSpace, nil)
	}
	// Writing over shared bytes makes the filesystem copy them, so they become
	// the server's own. Which of them a write touches is not tracked: count them
	// all before the first write into the existing part of the file. That can
	// only count too much, and the next usage walk puts the real number back.
	// A write at or past the end leaves them shared (bar the file's last block).
	var shared int64
	if f.shared > 0 && off < previousSize && !f.appends {
		shared = f.shared
	}
	growth := max(end-previousSize, 0)
	// One reservation for both, so a write that does not fit charges nothing.
	if err := f.fs.reserveDisk(shared + growth); err != nil {
		return 0, err
	}

	n, err := write()
	if shared > 0 {
		if n > 0 {
			f.shared = 0
		} else {
			// Nothing was written, so nothing was copied: the bytes stay shared.
			f.fs.adjustDisk(-shared)
		}
	}
	writtenEnd := previousSize
	if n > 0 {
		writtenEnd, _ = quotaWriteEnd(off, n)
		if writtenEnd > previousSize {
			f.size = writtenEnd
		}
	}

	if growth > 0 {
		actual := int64(0)
		if writtenEnd > previousSize {
			actual = writtenEnd - previousSize
		}
		if actual < growth {
			f.fs.adjustDisk(actual - growth)
		}
	}

	return n, err
}

func quotaWriteEnd(off int64, size int) (int64, bool) {
	if size < 0 || off > math.MaxInt64-int64(size) {
		return 0, false
	}
	return off + int64(size), true
}

// ReadFrom must be implemented so that io.Copy does not bypass the quota by
// using the io.ReaderFrom implementation of the embedded *os.File.
func (f *quotaFile) ReadFrom(r io.Reader) (int64, error) {
	return io.Copy(quotaFileWriter{file: f}, r)
}

// Truncate changes the size of the file, accounting for the change against
// the quota. Growing a file is checked against the limit like any other write.
func (f *quotaFile) Truncate(size int64) error {
	f.mu.Lock()
	defer f.mu.Unlock()

	if size < 0 {
		return f.File.Truncate(size)
	}
	f.refreshSharedLocked()
	growth := size - f.size
	if growth > 0 {
		if err := f.fs.reserveDisk(growth); err != nil {
			return err
		}
	}
	if err := f.File.Truncate(size); err != nil {
		if growth > 0 {
			f.fs.adjustDisk(-growth)
		}
		return err
	}
	if growth < 0 {
		// Give back what was counted for the part that is gone: the shrink less
		// the shared bytes that went with it.
		shared := f.shared
		if shared > 0 {
			shared = f.fs.sharedBytes(f.File, size)
			if shared > f.shared {
				shared = f.shared
			}
		}
		f.fs.adjustDisk(growth + (f.shared - shared))
		f.shared = shared
	}
	f.size = size
	return nil
}

func (f *quotaFile) Close() error {
	f.mu.Lock()
	defer f.mu.Unlock()

	st, statErr := f.File.Stat()
	closeErr := f.File.Close()
	if statErr == nil {
		f.fs.adjustDisk(st.Size() - f.size)
		// Keep the size in line with what is now counted against the quota, so a
		// caller that removes the file can release exactly that much.
		f.size = st.Size()
	}
	if statErr != nil {
		return statErr
	}
	return closeErr
}

// quotaFileWriter hides every method of quotaFile except Write so that io.Copy
// does not recurse back into quotaFile.ReadFrom.
type quotaFileWriter struct {
	file *quotaFile
}

func (w quotaFileWriter) Write(p []byte) (int, error) {
	return w.file.Write(p)
}
