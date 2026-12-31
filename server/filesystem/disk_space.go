//go:build unix

package filesystem

import (
	fs2 "io/fs"
	"os"
	"slices"
	"sync"
	"syscall"
	"time"

	"emperror.dev/errors"
	"github.com/apex/log"
)

type SpaceCheckingOpts struct {
	AllowStaleResponse bool
}

// TODO: can this be replaced with some sort of atomic? Like atomic.Pointer?
type usageLookupTime struct {
	sync.RWMutex
	value time.Time
}

// Update the last time that a disk space lookup was performed.
func (ult *usageLookupTime) Set(t time.Time) {
	ult.Lock()
	ult.value = t
	ult.Unlock()
}

// Get the last time that we performed a disk space usage lookup.
func (ult *usageLookupTime) Get() time.Time {
	ult.RLock()
	defer ult.RUnlock()

	return ult.value
}

// MaxDisk returns the maximum amount of disk space that this Filesystem
// instance is allowed to use.
func (fs *Filesystem) MaxDisk() int64 {
	return fs.quota.Limit()
}

// SetDiskLimit sets the disk space limit for this Filesystem instance.
func (fs *Filesystem) SetDiskLimit(i int64) {
	fs.quota.SetLimit(i)
}

// The same concept as HasSpaceAvailable however this will return an error if there is
// no space, rather than a boolean value.
func (fs *Filesystem) HasSpaceErr(allowStaleValue bool) error {
	if !fs.HasSpaceAvailable(allowStaleValue) {
		return newFilesystemError(ErrCodeDiskSpace, nil)
	}
	return nil
}

// HasSpaceAvailable checks if the directory a file is trying to be added to has enough
// space available for the file to be written to. Because determining the amount of space
// being used by a server is a taxing operation, we will load it all up into a cache and
// pull from that as long as the key is not expired.
//
// This operation will potentially be blocked unless allowStaleValue is set to true. See
// the documentation on DiskUsage for how this affects the call.
func (fs *Filesystem) HasSpaceAvailable(allowStaleValue bool) bool {
	size, err := fs.DiskUsage(allowStaleValue)
	if err != nil {
		log.WithField("root", fs.Path()).WithField("error", err).Warn("failed to determine root fs directory size")
	}

	// If space is -1 or 0 just return true, means they're allowed unlimited.
	//
	// Technically we could skip disk space calculation because we don't need to check if the
	// server exceeds its limit but because this method caches the disk usage it would be best
	// to calculate the disk usage and always return true.
	if fs.MaxDisk() == 0 {
		return true
	}

	return size <= fs.MaxDisk()
}

// Returns the cached value for the amount of disk space used by the filesystem. Do not rely on this
// function for critical logical checks. It should only be used in areas where the actual disk usage
// does not need to be perfect, e.g. API responses for server resource usage.
func (fs *Filesystem) CachedUsage() int64 {
	return fs.quota.Usage()
}

// Internal helper function to allow other parts of the codebase to check the total used disk space
// as needed without overly taxing the system. This will prioritize the value from the cache to avoid
// excessive IO usage. We will only walk the filesystem and determine the size of the directory if there
// is no longer a cached value.
//
// If "allowStaleValue" is set to true, a stale value MAY be returned to the caller if there is an
// expired cache value AND there is currently another lookup in progress. If there is no cached value but
// no other lookup is in progress, a fresh disk space response will be returned to the caller.
//
// This is primarily to avoid a bunch of I/O operations from piling up on the server, especially on servers
// with a large amount of files.
func (fs *Filesystem) DiskUsage(allowStaleValue bool) (int64, error) {
	// A disk check interval of 0 means this functionality is completely disabled.
	if fs.diskCheckInterval == 0 {
		return 0, nil
	}

	if !fs.lastLookupTime.Get().After(time.Now().Add(time.Second * fs.diskCheckInterval * -1)) {
		// If we are now allowing a stale response go ahead  and perform the lookup and return the fresh
		// value. This is a blocking operation to the calling process.
		if !allowStaleValue {
			return fs.updateCachedDiskUsage()
		} else if fs.lookupInProgress.SwapIf(true) {
			// Otherwise, if we allow a stale value and there isn't a valid item in the cache and we aren't
			// currently performing a lookup, just do the disk usage calculation in the background.
			// Claiming the lookup first means many callers cannot each start one.
			go func(fs *Filesystem) {
				defer fs.lookupInProgress.Store(false)
				if _, err := fs.updateCachedDiskUsage(); err != nil {
					log.WithField("root", fs.rootPath).WithField("error", err).Warn("failed to update fs disk usage from within routine")
				}
			}(fs)
		}
	}

	// Return the currently cached value back to the calling function.
	return fs.quota.Usage(), nil
}

// Updates the currently used disk space for a server.
func (fs *Filesystem) updateCachedDiskUsage() (int64, error) {
	return fs.recalculateDiskUsage(false)
}

// recalculateDiskUsage walks the server's files to determine the disk space it
// uses. Unless force is set, a lookup that another caller finished recently is
// reused. Force is for callers that know the cached value is wrong even though
// it is fresh, such as after a delete that only partly succeeded.
func (fs *Filesystem) recalculateDiskUsage(force bool) (int64, error) {
	// Obtain an exclusive lock on this process so that we don't unintentionally run it at the same
	// time as another running process. Once the lock is available it'll read from the cache for the
	// second call rather than hitting the disk in parallel.
	fs.mu.Lock()
	defer fs.mu.Unlock()

	// Another caller may have finished a lookup while this one was waiting for the
	// lock, in which case its result is still fresh and there is no need to walk
	// the whole directory again.
	if !force && fs.lastLookupTime.Get().After(time.Now().Add(time.Second*fs.diskCheckInterval*-1)) {
		return fs.quota.Usage(), nil
	}

	// If there is no size its either because there is no data (in which case running this function
	// will have effectively no impact), or there is nothing in the cache, in which case we need to
	// grab the size of their data directory. This is a taxing operation, so we want to store it in
	// the cache once we've gotten it.
	w, err := fs.walkUsage(".")
	// Bytes that handles on removed files have added since (see openFile) are
	// not in any directory, but still on the disk. What Write counted up front
	// for content still to come is not on the disk yet, but stays counted.
	size := w.size + fs.orphanTotal + fs.prepaidTotal

	// Always record the lookup, even if there is an error, so that a temporary
	// error does not cause an endless loop of determining the disk size.
	fs.lastLookupTime.Set(time.Now())

	// A walk that failed part way through only counted some of the files, so it
	// must never lower the usage. Otherwise a server that makes the walk fail,
	// for example with a directory it cannot be read, could escape its limit.
	if err != nil && size < fs.quota.Usage() {
		return fs.quota.Usage(), err
	}
	fs.quota.SetUsage(size)
	fs.inside.Store(&w.inside)
	fs.leftOutAtWalk.Store(&w.leftOut)
	// A file whose extent map could not be read was counted in full, which can
	// only be too much. Count again sooner than the check interval, and until a
	// walk measures every file, have every change count again too (see
	// expireIfInside), since what it gives back is measured against a walk that
	// counted more.
	fs.uncertain = w.uncertain
	if w.uncertain {
		fs.lastLookupTime.Set(time.Now().Add(uncertainRetry - fs.checkInterval()))
	}

	return size, err
}

// uncertainRetry is how soon a usage walk that could not measure every file is
// done again.
var uncertainRetry = 30 * time.Second

// freedByDirectory returns the space that removing the directory would free. A
// file is only counted once all of its hard links are inside the directory,
// since otherwise it keeps using its space.
func (fs *Filesystem) freedByDirectory(dir string) (int64, error) {
	size, _, _, err := fs.freedByDirectoryShared(dir)
	return size, err
}

// freedByDirectoryShared is freedByDirectory that also returns the shared runs
// of the files in the directory, and whether every file could be measured (see
// releasedSizeRuns). Bytes shared between those files (see
// sharedMoreThanOnce) are not part of the size: what removing them gives back
// depends on whether another copy stays elsewhere in the server, which the
// directory cannot tell, so the caller has the usage counted again once the
// directory is gone (expire).
func (fs *Filesystem) freedByDirectoryShared(dir string) (size int64, runs []sharedRun, sure bool, err error) {
	root, err := fs.openRoot()
	if err != nil {
		return 0, nil, false, err
	}
	dir = normalize(dir)

	type inode struct {
		size  int64
		links uint64
		seen  uint64
	}
	sure = true
	released := func(p string, bytes int64) int64 {
		n, ok := fs.releasedSizeRuns(root, p, bytes, &runs)
		if !ok {
			sure = false
		}
		return n
	}
	linked := make(map[uint64]*inode)

	err = fs2.WalkDir(rootDirFS{root}, dir, func(p string, d fs2.DirEntry, err error) error {
		if err != nil {
			if errors.Is(err, fs2.ErrNotExist) {
				return nil
			}
			return err
		}
		if !d.Type().IsRegular() {
			return nil
		}
		st, err := d.Info()
		if err != nil {
			if errors.Is(err, fs2.ErrNotExist) {
				return nil
			}
			return err
		}
		s, ok := st.Sys().(*syscall.Stat_t)
		if !ok || s.Nlink <= 1 {
			size += released(p, st.Size())
			return nil
		}
		in, ok := linked[s.Ino]
		if !ok {
			in = &inode{size: released(p, st.Size()), links: uint64(s.Nlink)}
			linked[s.Ino] = in
		}
		in.seen++
		return nil
	})
	for _, in := range linked {
		if in.seen >= in.links {
			size += in.size
		}
	}

	return size, runs, sure, errors.WrapIf(err, "server/filesystem: failed to walk directory")
}

// DirectorySize determines the directory size of a given location. Returns the size
// in bytes. This can be a fairly taxing operation on locations with tons of files,
// so it is recommended that you cache the output.
//
// The walk happens through the os.Root instance, so neither the directory being
// measured nor anything inside it can resolve to a location outside the server's
// data directory. Symlinks are never followed.
func (fs *Filesystem) DirectorySize(dir string) (int64, error) {
	size, _, err := fs.directorySize(dir)
	return size, err
}

// usageWalk is what a usage walk finds.
type usageWalk struct {
	size int64
	// inside is where on the disk the bytes sit that are shared between files of
	// the directory (see sharedMoreThanOnce).
	inside []sharedRun
	// leftOut is every run on the disk that was left out of size as shared, in
	// order and without overlap (see keptShared).
	leftOut []sharedRun
	// uncertain is set when a file could not be measured and was counted in
	// full.
	uncertain bool
}

// directorySize is DirectorySize that also returns where on the disk the bytes
// sit that are shared between files of the directory (see sharedMoreThanOnce).
func (fs *Filesystem) directorySize(dir string) (int64, []sharedRun, error) {
	w, err := fs.walkUsage(dir)
	return w.size, w.inside, err
}

// walkUsage measures the directory as the usage walk does.
func (fs *Filesystem) walkUsage(dir string) (usageWalk, error) {
	root, err := fs.openRoot()
	if err != nil {
		return usageWalk{}, err
	}
	dir = normalize(dir)

	var size int64
	links := make(map[uint64]struct{})
	// The shared runs left out of size, by where they sit on the disk. See
	// sharedMoreThanOnce.
	var runs []sharedRun
	var uncertain bool

	err = fs2.WalkDir(rootDirFS{root}, dir, func(p string, d fs2.DirEntry, err error) error {
		if err != nil {
			// A file or directory disappearing while we are walking is expected on a
			// running server; skip over it rather than aborting the entire calculation.
			if errors.Is(err, fs2.ErrNotExist) {
				return nil
			}
			return err
		}

		if !d.Type().IsRegular() {
			return nil
		}

		st, err := d.Info()
		if err != nil {
			if errors.Is(err, fs2.ErrNotExist) {
				return nil
			}
			return err
		}

		if s, ok := st.Sys().(*syscall.Stat_t); ok && s.Nlink > 1 {
			// Hard links have the same inode number, don't add them more than once.
			if _, seen := links[s.Ino]; seen {
				return nil
			}
			links[s.Ino] = struct{}{}
		}

		n, ok := fs.chargedSizeRuns(root, p, st.Size(), &runs)
		size += n
		if !ok {
			uncertain = true
		}

		return nil
	})
	inside := moreThanOnce(runs)
	size += runLength(inside)
	sortRuns(runs)

	return usageWalk{size: size, inside: inside, leftOut: union(runs), uncertain: uncertain},
		errors.WrapIf(err, "server/filesystem: directorysize: failed to walk directory")
}

// union returns the parts of the disk covered by any of the runs, in order and
// without overlap. The runs must be in order of where they start, as
// moreThanOnce leaves them.
func union(runs []sharedRun) []sharedRun {
	var out []sharedRun
	for _, r := range runs {
		if n := len(out); n > 0 && r.start <= out[n-1].end {
			out[n-1].end = max(out[n-1].end, r.end)
			continue
		}
		out = append(out, r)
	}
	return out
}

// Helper function to determine if a server has space available for a file of a given size.
// If space is available, no error will be returned, otherwise an ErrNotEnoughSpace error
// will be raised.
func (fs *Filesystem) HasSpaceFor(size int64) error {
	if !fs.quota.CanFit(size) {
		return newFilesystemError(ErrCodeDiskSpace, nil)
	}
	return nil
}

// reserveDisk checks that "size" bytes can fit within the limit and, if so,
// immediately accounts for them. This prevents two concurrent writes from both
// passing the limit check before either of them is accounted for.
func (fs *Filesystem) reserveDisk(size int64) error {
	if size <= 0 {
		return nil
	}

	fs.mu.Lock()
	defer fs.mu.Unlock()

	if err := fs.HasSpaceFor(size); err != nil {
		return err
	}
	fs.quota.Add(size)
	return nil
}

// adjustDisk corrects a previous reservation once the real size of a write is known.
func (fs *Filesystem) adjustDisk(size int64) int64 {
	if size == 0 {
		return fs.CachedUsage()
	}

	fs.mu.Lock()
	defer fs.mu.Unlock()

	return fs.quota.Add(size)
}

// Updates the disk usage for the Filesystem instance.
func (fs *Filesystem) addDisk(i int64) int64 {
	return fs.quota.Add(i)
}

// chargedSizeRuns is the part of a regular file's size that counts against
// the server's disk limit. Normally that is the whole size. With
// system.skip_shared_extents on, bytes in extents the filesystem reports as
// shared with another file (reflinks) are left out, since the server does not
// own them alone, and the runs left out are added to runs when it is not nil.
// If the extent map cannot be read the whole size counts, so a failure can
// never make a server's usage smaller than upstream's, and ok is false.
func (fs *Filesystem) chargedSizeRuns(root *os.Root, name string, size int64, runs *[]sharedRun) (charged int64, ok bool) {
	if !fs.skipSharedExtents || size <= 0 {
		return size, true
	}
	f, err := root.OpenFile(name, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return size, false
	}
	defer f.Close()
	shared, found, err := fs.sharedRuns(f, size)
	if err != nil {
		return size, false
	}
	if runs != nil {
		*runs = append(*runs, found...)
	}
	return size - shared, true
}

// releasedSizeRuns is what removing or emptying a file gives back to the disk
// limit: what the usage walk counts for it (chargedSizeRuns). The two differ
// when the file cannot be measured. The walk then counts the whole file, which
// can only be too much. Giving the whole file back could be too much as well,
// and that would leave the usage too low, so nothing is given back and sure is
// false: the caller has the usage counted again (expire).
func (fs *Filesystem) releasedSizeRuns(root *os.Root, name string, size int64, runs *[]sharedRun) (released int64, sure bool) {
	if !fs.skipSharedExtents || size <= 0 {
		return size, true
	}
	f, err := root.OpenFile(name, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return 0, false
	}
	defer f.Close()
	shared, found, err := fs.keptShared(f, size)
	if err != nil {
		return 0, false
	}
	if runs != nil {
		*runs = append(*runs, found...)
	}
	return size - shared, true
}

// readExtents is sharedExtentBytes. It is a variable so that a test can make
// reading the extent map fail.
var readExtents = sharedExtentBytes

// sharedRuns reads the shared bytes among an open file's first size bytes, as
// they are on the disk now, and where they sit on the disk. A file whose
// filesystem has no extent map has none. Any other failure to read the map is
// returned: what it means depends on the caller.
func (fs *Filesystem) sharedRuns(f *os.File, size int64) (int64, []sharedRun, error) {
	return fs.readShared(f, size, nil)
}

// keptShared is sharedRuns as the last usage walk saw it: bytes in runs that
// the walk left out as shared still count as shared, also when the filesystem
// no longer reports them so. That happens when the other copy is removed, by
// another server or anything else outside this one: the bytes become this
// server's own, but the stored usage does not have them until the next walk.
// Giving them back when this server removes or cuts its file would take off
// what was never counted, and leave the usage too low for its other files.
// Every change that gives bytes back measures the file this way.
func (fs *Filesystem) keptShared(f *os.File, size int64) (int64, []sharedRun, error) {
	w := fs.leftOutAtWalk.Load()
	if w == nil || len(*w) == 0 {
		return fs.readShared(f, size, nil)
	}
	return fs.readShared(f, size, *w)
}

func (fs *Filesystem) readShared(f *os.File, size int64, atWalk []sharedRun) (int64, []sharedRun, error) {
	var found []sharedRun
	var kept int64
	shared, err := readExtents(f, 0, size, true, func(_, physical, length uint64, isShared bool) {
		if isShared {
			found = append(found, sharedRun{physical, physical + length})
			return
		}
		for _, r := range overlap(atWalk, sharedRun{physical, physical + length}) {
			kept += int64(r.end - r.start)
			found = append(found, r)
		}
	})
	if err != nil {
		if noExtentMap(err) {
			return 0, nil, nil
		}
		return 0, nil, err
	}
	shared += kept
	if shared <= 0 {
		return 0, nil, nil
	}
	return min(shared, size), found, nil
}

// overlap returns the parts of r covered by runs, which are in order and do
// not overlap.
func overlap(runs []sharedRun, r sharedRun) []sharedRun {
	i, _ := slices.BinarySearchFunc(runs, r.start, func(e sharedRun, start uint64) int {
		if e.end <= start {
			return -1
		}
		return 1
	})
	var out []sharedRun
	for ; i < len(runs) && runs[i].start < r.end; i++ {
		if lo, hi := max(runs[i].start, r.start), min(runs[i].end, r.end); lo < hi {
			out = append(out, sharedRun{lo, hi})
		}
	}
	return out
}

// sharedRun is a run of shared bytes, [start, end): where it sits on the disk,
// or, for sharedSpan.inFile, where it sits in the file.
type sharedRun struct{ start, end uint64 }

// sharedMoreThanOnce returns how many bytes on the disk are covered by more
// than one of the runs, each such byte once.
//
// The filesystem says that a run is shared, not with whom. A run that shows up
// once in a server is shared with something outside it (the base install it
// was copied from) and is left out of the server's usage. A run that shows up
// twice is shared inside the server: a server that copies its own file by
// reflink would otherwise have neither copy counted. Those bytes are counted
// once, which is what they take up.
func sharedMoreThanOnce(runs []sharedRun) int64 {
	return runLength(moreThanOnce(runs))
}

// moreThanOnce returns the parts of the disk covered by more than one of the
// runs, in order and without overlap.
func moreThanOnce(runs []sharedRun) []sharedRun {
	if len(runs) < 2 {
		return nil
	}
	sortRuns(runs)
	var out []sharedRun
	var seenEnd, countedEnd uint64
	for _, r := range runs {
		// [r.start, min(r.end, seenEnd)) is also covered by an earlier run.
		hi := min(r.end, seenEnd)
		if lo := max(r.start, countedEnd); hi > lo {
			if n := len(out); n > 0 && out[n-1].end == lo {
				out[n-1].end = hi
			} else {
				out = append(out, sharedRun{lo, hi})
			}
		}
		countedEnd = max(countedEnd, hi)
		seenEnd = max(seenEnd, r.end)
	}
	return out
}

// sortRuns puts the runs in order of where they start.
func sortRuns(runs []sharedRun) {
	slices.SortFunc(runs, func(a, b sharedRun) int {
		switch {
		case a.start < b.start:
			return -1
		case a.start > b.start:
			return 1
		}
		return 0
	})
}

func runLength(runs []sharedRun) int64 {
	var total uint64
	for _, r := range runs {
		total += r.end - r.start
	}
	return int64(total)
}

// expireIfInside is called with the shared runs of files that Wings has just
// changed or removed, with the usage lock held. Between usage walks such a
// change is counted from the file alone: copying shared bytes adds them,
// removing them gives nothing back. That is exact for bytes shared with
// something outside the server. For bytes shared between the server's own
// files it can count too much, never too little, because what really changes
// depends on the other copies. When the last walk found any of the runs shared
// inside the server, the stored usage is marked as out of date, so the next
// lookup walks again instead of waiting for the check interval.
//
// The lock matters: a walk that was running while the change was made may have
// counted the files as they were, and it marks the usage as fresh when it ends.
// With the lock held that walk has ended, so the mark made here stays.
func (fs *Filesystem) expireIfInside(runs []sharedRun) {
	if fs.uncertain {
		fs.expireUsage()
		return
	}
	in := fs.inside.Load()
	if in == nil || len(*in) == 0 {
		return
	}
	for _, r := range runs {
		i, _ := slices.BinarySearchFunc(*in, r.start, func(e sharedRun, start uint64) int {
			if e.end <= start {
				return -1
			}
			return 1
		})
		if i < len(*in) && (*in)[i].start < r.end {
			fs.expireUsage()
			return
		}
	}
}

// expire is called after a change, with the usage lock held (see holdUsage).
// With always set the usage is marked as out of date whatever the last walk
// found; otherwise only when the runs were shared inside the server. With the
// key off it does nothing.
func (fs *Filesystem) expire(runs []sharedRun, always bool) {
	if !fs.skipSharedExtents {
		return
	}
	if always {
		fs.expireUsage()
		return
	}
	fs.expireIfInside(runs)
}

// holdUsage takes the usage lock when system.skip_shared_extents is on, and
// returns the function that gives it back. With the key on, Wings measures a
// file, changes it and settles the usage as one step under this lock, so that
// neither a usage walk nor another change to the same file comes in between.
// With the key off it does nothing, and the callers work as upstream's do.
// While it is held, reserveDisk and adjustDisk must not be called: they take
// the same lock.
func (fs *Filesystem) holdUsage() func() {
	if !fs.skipSharedExtents {
		return func() {}
	}
	fs.mu.Lock()
	return fs.mu.Unlock
}

// checkInterval is system.disk_check_interval, which is kept as a count of
// seconds, as a duration.
func (fs *Filesystem) checkInterval() time.Duration {
	return time.Duration(int64(fs.diskCheckInterval)) * time.Second
}

// recountDelay is how long expireUsage leaves the stored usage in place. A
// filesystem frees a removed file in the background, and until it has, the
// other copies of its data still read as shared: a walk that runs at once would
// leave them out.
var recountDelay = 5 * time.Second

// expireUsage marks the stored usage as out of date: the first lookup after
// recountDelay walks again, instead of waiting for the check interval.
func (fs *Filesystem) expireUsage() {
	t := time.Now().Add(recountDelay - fs.checkInterval())
	if fs.lastLookupTime.Get().After(t) {
		fs.lastLookupTime.Set(t)
	}
}

// sharedOf is the part of an open file's first size bytes that does not count
// against the disk limit: with system.skip_shared_extents on, the bytes in
// extents the filesystem reports as shared, and where they sit on the disk. It
// is zero with the key off. Bytes the last usage walk left out as shared count
// as shared (see keptShared). When the extent map cannot be read the error is
// returned and every byte is reported as shared, so that a caller that gives
// back what the file counted for gives back nothing it cannot be sure of.
func (fs *Filesystem) sharedOf(f *os.File, size int64) (int64, []sharedRun, error) {
	if !fs.skipSharedExtents || size <= 0 {
		return 0, nil, nil
	}
	shared, runs, err := fs.keptShared(f, size)
	if err != nil {
		return size, nil, err
	}
	return shared, runs, nil
}

// freedByFileRuns is freedBy for a path: the bytes that removing the file gives
// back to the disk limit, which is what the usage walk counts for it. It has to
// be asked before the file is removed. It also returns the file's shared runs,
// and whether the file could be measured (see releasedSizeRuns), for expire
// once the file is gone.
func (fs *Filesystem) freedByFileRuns(root *os.Root, name string, st os.FileInfo) (int64, []sharedRun, bool) {
	size := freedBy(st)
	if size <= 0 {
		return size, nil, true
	}
	var runs []sharedRun
	released, sure := fs.releasedSizeRuns(root, name, size, &runs)
	return released, runs, sure
}
