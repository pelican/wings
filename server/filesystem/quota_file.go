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
	if f.fs.skipSharedExtents {
		return f.writeCounted(p, off, write)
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

// writeCounted is the write path with system.skip_shared_extents on. It counts
// what the write adds to the usage walk's number for the file: the growth of
// the file, and the shared bytes in the blocks the write lands on. Shared
// bytes are not counted against the disk limit (see Filesystem.chargedSizeRuns);
// writing over them makes the filesystem copy them, block by block, and the
// copies are the server's own. Both are reserved before the write, so one that
// does not fit changes nothing, and settled against what was written.
//
// Nothing about the file is remembered between calls. Its size and its shared
// bytes are read from the file each time, so another handle on the same file,
// or a reflink made after this one was opened, cannot leave this one with an
// old view. The usage lock is held from that read until the write is done: a
// usage walk, and every other write through Wings, sees this write whole or
// not at all.
func (f *quotaFile) writeCounted(p []byte, off int64, write func() (int, error)) (int, error) {
	f.fs.mu.Lock()
	defer f.fs.mu.Unlock()

	st, err := f.File.Stat()
	if err != nil {
		return 0, err
	}
	live := st.Size()
	start := off
	if f.appends {
		start = live
	}
	end, ok := quotaWriteEnd(start, len(p))
	if !ok {
		return 0, newFilesystemError(ErrCodeDiskSpace, nil)
	}
	growth := max(end-live, 0)
	over := f.sharedUnder(start, len(p), live)
	if reserve := over.bytes + growth; reserve > 0 {
		if err := f.fs.HasSpaceFor(reserve); err != nil {
			return 0, err
		}
		f.fs.quota.Add(reserve)
	}

	n, err := write()

	var copied, grown int64
	if n > 0 {
		copied = over.upTo(blockEnd(start, n, over.bs, live))
		writtenEnd, _ := quotaWriteEnd(start, n)
		grown = max(writtenEnd-live, 0)
		f.size = max(live, writtenEnd)
	} else {
		f.size = live
	}
	f.fs.quota.Add((copied + grown) - (over.bytes + growth))
	if copied > 0 {
		f.fs.expireIfInside(over.onDisk)
	}
	return n, err
}

// sharedSpan is the shared bytes found under a write: how many, where in the
// file, and where on the disk.
type sharedSpan struct {
	bytes  int64
	bs     int64
	inFile []sharedRun
	onDisk []sharedRun
}

// upTo returns how many of the shared bytes sit before end in the file.
func (s sharedSpan) upTo(end int64) int64 {
	var n int64
	for _, r := range s.inFile {
		if hi := min(int64(r.end), end); hi > int64(r.start) {
			n += hi - int64(r.start)
		}
	}
	return n
}

// blockEnd returns the end of the last block that a write of n bytes at start
// changes, no further than the size the file has.
func blockEnd(start int64, n int, bs, live int64) int64 {
	hi, ok := quotaWriteEnd(start, n)
	if !ok {
		return live
	}
	if r := hi % bs; r != 0 && hi <= math.MaxInt64-(bs-r) {
		hi += bs - r
	}
	return min(hi, live)
}

// sharedUnder reads the shared bytes in the blocks that a write of n bytes at
// start changes, in a file of live bytes. The filesystem copies whole blocks,
// and only blocks that already exist can be shared. A write that starts past
// the end of the file also changes the block the file ended in: the rest of
// that block is filled with zeros.
func (f *quotaFile) sharedUnder(start int64, n int, live int64) sharedSpan {
	s := sharedSpan{bs: blockSize(f.File)}
	lo := min(start, live)
	lo -= lo % s.bs
	hi := blockEnd(start, n, s.bs, live)
	if lo >= hi {
		return s
	}
	read := func(sync bool) bool {
		s.inFile, s.onDisk = s.inFile[:0], s.onDisk[:0]
		shared, err := sharedExtentBytes(f.File, lo, hi, sync, func(logical, physical, length uint64) {
			s.inFile = append(s.inFile, sharedRun{logical, logical + length})
			s.onDisk = append(s.onDisk, sharedRun{physical, physical + length})
		})
		if err != nil || shared <= 0 {
			// Nothing shared, or the extent map cannot be read, in which case
			// the usage walk counts the whole file and nothing is left to add.
			s.bytes, s.inFile, s.onDisk = 0, nil, nil
			return false
		}
		s.bytes = shared
		return true
	}
	// Blocks written a moment ago, through any handle, still read as shared
	// until they are on the disk. Only when the blocks look shared is the file
	// written back and read again, so that they are not counted twice.
	if read(false) {
		read(true)
	}
	return s
}

// truncateCounted is Truncate with system.skip_shared_extents on. What the
// usage walk counts for the file is read before and after, at the size the
// file has now, under the usage lock, so cutting shared bytes off gives nothing
// back and an old view of the file through another handle cannot be settled
// twice. A new or old end inside a block makes the filesystem zero the rest of
// that block, which copies it if it is shared: the shared bytes that the file
// keeps in that block are reserved together with any growth before the
// truncate, so one that does not fit changes nothing.
func (f *quotaFile) truncateCounted(size int64) error {
	f.fs.mu.Lock()
	defer f.fs.mu.Unlock()

	st, err := f.File.Stat()
	if err != nil {
		return err
	}
	live := st.Size()
	shared, runs := f.fs.sharedOf(f.File, live)
	before := live - shared
	growth := max(size-live, 0)
	var edgeShared int64
	if edge := min(size, live); shared > 0 && edge > 0 && size != live {
		if bs := blockSize(f.File); edge%bs != 0 {
			// The file was written back for the read above, so this needs no sync.
			edgeShared, _ = sharedExtentBytes(f.File, edge-edge%bs, edge, false, nil)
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
	after := size
	if shared > 0 {
		// Truncating cannot make bytes shared, so a file without any has none now.
		s, _ := f.fs.sharedOf(f.File, size)
		after = size - s
	}
	f.fs.quota.Add((after - before) - reserved)
	f.size = size
	f.fs.expireIfInside(runs)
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
	if f.fs.skipSharedExtents {
		return f.truncateCounted(size)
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
		// With system.skip_shared_extents on, every write and truncate through
		// this handle was counted when it was made, at the size the file had
		// then. A size that differs now was changed by someone else, who
		// counted it, and is not this handle's to settle.
		if !f.fs.skipSharedExtents {
			f.fs.adjustDisk(st.Size() - f.size)
		}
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
