// Package emulation helps game servers built for Intel processors run on hosts
// where Docker emulates those, such as a Mac with an Apple chip.
package emulation

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"sync/atomic"

	"github.com/pelican/wings/config"
	"github.com/pelican/wings/environment"
)

const (
	// The library is built by the Dockerfile. Other builds of Wings do not have it.
	bundledLibrary = "/usr/lib/pelican/low-memory.so"

	libraryTarget = "/usr/lib/pelican/low-memory.so"
	preloadTarget = "/etc/ld.so.preload"
)

var enabled atomic.Bool

// directory is on the host, because Docker mounts the files from there.
func directory() string {
	return filepath.Join(config.Get().System.User.Passwd.Directory, "emulation")
}

// Configure writes the files that Mounts returns when this is an Intel build of
// Wings and Docker runs on an ARM kernel. On any other host it does nothing.
func Configure(dockerArchitecture string) error {
	enabled.Store(false)
	if !needed(runtime.GOARCH, dockerArchitecture) {
		return nil
	}
	return install(bundledLibrary)
}

func needed(wings string, docker string) bool {
	return wings == "amd64" && (docker == "aarch64" || docker == "arm64")
}

func install(source string) error {
	library, err := os.ReadFile(source)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("could not read the low memory library: %w", err)
	}
	if err := os.MkdirAll(directory(), 0o755); err != nil {
		return fmt.Errorf("could not create the emulation directory: %w", err)
	}
	if err := write("low-memory.so", library); err != nil {
		return err
	}
	if err := write("ld.so.preload", []byte(libraryTarget+"\n")); err != nil {
		return err
	}
	enabled.Store(true)
	return nil
}

// write replaces the file instead of changing it, because servers that are
// still running have the old one loaded.
func write(name string, content []byte) error {
	path := filepath.Join(directory(), name)
	if err := os.WriteFile(path+".tmp", content, 0o644); err != nil {
		return fmt.Errorf("could not write %s: %w", name, err)
	}
	if err := os.Rename(path+".tmp", path); err != nil {
		return fmt.Errorf("could not replace %s: %w", name, err)
	}
	return nil
}

// Mounts returns what a server container needs on this host, usually nothing.
func Mounts() []environment.Mount {
	if !enabled.Load() {
		return nil
	}
	return []environment.Mount{
		{Target: libraryTarget, Source: filepath.Join(directory(), "low-memory.so"), ReadOnly: true},
		{Target: preloadTarget, Source: filepath.Join(directory(), "ld.so.preload"), ReadOnly: true},
	}
}
