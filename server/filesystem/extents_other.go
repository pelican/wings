//go:build !linux

package filesystem

import "os"

// sharedExtentBytes: shared extents are only read on Linux (FIEMAP).
func sharedExtentBytes(_ *os.File, _, _ int64, _ bool, _ func(logical, physical, length uint64)) (int64, error) {
	return 0, nil
}

func flushRange(_ *os.File, _, _ int64) error { return nil }

func blockSize(_ *os.File) int64 { return 4096 }
