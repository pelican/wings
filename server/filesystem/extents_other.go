//go:build !linux

package filesystem

import "os"

// sharedExtentBytes: shared extents are only read on Linux (FIEMAP).
func sharedExtentBytes(_ *os.File, _, _ int64, _ bool, _ func(logical, physical, length uint64, shared bool)) (int64, error) {
	return 0, nil
}

func blockSize(_ *os.File) int64 { return 4096 }

func noExtentMap(error) bool { return true }
