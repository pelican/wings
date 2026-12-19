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
	// overShared is set when the file had bytes in shared extents when it was
	// opened, with system.skip_shared_extents on. Those bytes are not counted
	// against the disk limit (see Filesystem.chargedSize) until a write makes the
	// filesystem copy them, so writes to this file go through writeOverShared.
	overShared bool
	// appends is set for a file opened with O_APPEND: its writes land at the end
	// of the file whatever the offset says.
	appends bool
}

func newQuotaFile(fs *Filesystem, file *os.File, size int64) *quotaFile {
	return &quotaFile{File: file, fs: fs, size: size}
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
	if f.overShared {
		if n, done, err := f.writeOverShared(p, off, write); done {
			return n, err
		}
	}
	previousSize := f.size
	end, ok := quotaWriteEnd(off, len(p))
	if !ok {
		return 0, newFilesystemError(ErrCodeDiskSpace, nil)
	}
	if growth := end - previousSize; growth > 0 {
		if err := f.fs.reserveDisk(growth); err != nil {
			return 0, err
		}
	}

	n, err := write()
	writtenEnd := previousSize
	if n > 0 {
		writtenEnd, _ = quotaWriteEnd(off, n)
		if writtenEnd > previousSize {
			f.size = writtenEnd
		}
	}

	if reserved := end - previousSize; reserved > 0 {
		actual := int64(0)
		if writtenEnd > previousSize {
			actual = writtenEnd - previousSize
		}
		if actual < reserved {
			f.fs.adjustDisk(actual - reserved)
		}
	}

	return n, err
}

// writeOverShared does a write that lands on shared bytes of the file. Those
// bytes are not counted against the disk limit; the write makes the filesystem
// copy them, block by block, and the copies are the server's own. They are
// reserved here together with the growth of the file, so a write that does not
// fit changes nothing. done is false when the write touches no shared bytes,
// and the caller then does an ordinary write.
//
// The usage lock is held from reading the shared bytes until the write is done,
// so a usage walk sees the file either before all of it or after all of it.
func (f *quotaFile) writeOverShared(p []byte, off int64, write func() (int, error)) (n int, done bool, err error) {
	start := off
	if f.appends {
		st, err := f.File.Stat()
		if err != nil {
			return 0, false, nil
		}
		start = st.Size()
	}
	bs := blockSize(f.File)
	// The filesystem copies whole blocks, and only blocks that already exist
	// can be shared. A write that starts past the end of the file also changes
	// the block the file ended in: the rest of it is filled with zeros.
	lo := min(start, f.size)
	lo -= lo % bs
	if lo >= f.size {
		return 0, false, nil
	}
	blockEnd := func(n int) int64 {
		hi, ok := quotaWriteEnd(start, n)
		if !ok {
			return f.size
		}
		if r := hi % bs; r != 0 && hi <= math.MaxInt64-(bs-r) {
			hi += bs - r
		}
		return min(hi, f.size)
	}

	f.fs.mu.Lock()
	defer f.fs.mu.Unlock()

	// Blocks written a moment ago, through any handle, read as shared until
	// they are on the disk. Put them there first, so they are not counted twice.
	_ = flushRange(f.File, lo, blockEnd(len(p))-lo)
	type run struct{ lo, hi int64 }
	var runs []run
	var onDisk []sharedRun
	shared, ferr := sharedExtentBytes(f.File, lo, blockEnd(len(p)), false, func(logical, physical, length uint64) {
		runs = append(runs, run{int64(logical), int64(logical + length)})
		onDisk = append(onDisk, sharedRun{physical, physical + length})
	})
	if ferr != nil || shared <= 0 {
		return 0, false, nil
	}
	f.fs.expireIfInside(onDisk)

	previousSize := f.size
	end, ok := quotaWriteEnd(off, len(p))
	if !ok {
		return 0, true, newFilesystemError(ErrCodeDiskSpace, nil)
	}
	growth := max(end-previousSize, 0)
	if err := f.fs.HasSpaceFor(shared + growth); err != nil {
		return 0, true, err
	}
	f.fs.quota.Add(shared + growth)

	n, err = write()

	// Count what was really written: the shared bytes in the blocks it reached,
	// and the growth it made.
	var copied int64
	if n > 0 {
		reached := blockEnd(n)
		for _, r := range runs {
			if hi := min(r.hi, reached); hi > r.lo {
				copied += hi - r.lo
			}
		}
	}
	var grown int64
	if n > 0 {
		if writtenEnd, _ := quotaWriteEnd(off, n); writtenEnd > previousSize {
			grown = writtenEnd - previousSize
			f.size = writtenEnd
		}
	}
	f.fs.quota.Add((copied + grown) - (shared + growth))
	return n, true, err
}

// truncateOverShared is Truncate for a file with shared bytes. What the file
// counts for is read before and after, so cutting shared bytes off gives
// nothing back. A new or old end inside a block makes the filesystem zero the
// rest of that block, which copies it if it is shared: those bytes are
// reserved together with any growth before the truncate, so one that does not
// fit changes nothing, and the reservation is then settled against what the
// file really counts for.
func (f *quotaFile) truncateOverShared(size int64) error {
	f.fs.mu.Lock()
	defer f.fs.mu.Unlock()

	before := f.size - f.fs.sharedBytes(f.File, f.size)
	growth := max(size-f.size, 0)
	var edgeShared int64
	if edge := min(size, f.size); edge > 0 {
		bs := blockSize(f.File)
		if edge%bs != 0 {
			lo := edge - edge%bs
			hi := min(lo+bs, f.size)
			edgeShared, _ = sharedExtentBytes(f.File, lo, hi, false, nil)
			edgeShared = max(edgeShared, 0)
		}
	}
	reserved := growth + edgeShared
	if reserved > 0 {
		if err := f.fs.HasSpaceFor(reserved); err != nil {
			return err
		}
		f.fs.quota.Add(reserved)
	}
	if err := f.File.Truncate(size); err != nil {
		f.fs.quota.Add(-reserved)
		return err
	}
	after := size - f.fs.sharedBytes(f.File, size)
	f.fs.quota.Add((after - before) - reserved)
	f.size = size
	return nil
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
	if f.overShared {
		return f.truncateOverShared(size)
	}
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
		f.fs.adjustDisk(growth)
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
