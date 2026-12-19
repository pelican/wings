//go:build !linux

package filesystem

import "os"

// sharedExtentBytes: shared extents are only read on Linux (FIEMAP).
func sharedExtentBytes(_ *os.File, _ int64, _ func(physical, length uint64)) (int64, error) {
	return 0, nil
}
