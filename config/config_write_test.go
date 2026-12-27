package config

import (
	"os"
	"path/filepath"
	"syscall"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestWriteToDisk_RenameEBUSYFallback(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.yml")
	require.NoError(t, os.WriteFile(cfgPath, []byte("uuid: old-uuid\n"), 0o600))

	origRename := renameFile
	t.Cleanup(func() {
		renameFile = origRename
	})
	renameFile = func(oldpath, newpath string) error {
		return &os.LinkError{Op: "rename", Old: oldpath, New: newpath, Err: syscall.EBUSY}
	}

	cfg := &Configuration{
		path: cfgPath,
		Uuid: "new-uuid-after-ebusy",
	}

	require.NoError(t, WriteToDisk(cfg))

	data, err := os.ReadFile(cfgPath)
	require.NoError(t, err)
	require.Contains(t, string(data), "uuid: new-uuid-after-ebusy")

	entries, err := os.ReadDir(dir)
	require.NoError(t, err)
	require.Len(t, entries, 1, "temp file must be removed after EBUSY fallback")
	require.Equal(t, "config.yml", entries[0].Name())
}

func TestWriteToDisk_RenameOtherErrorDoesNotFallback(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.yml")
	require.NoError(t, os.WriteFile(cfgPath, []byte("uuid: keep-me\n"), 0o600))

	origRename := renameFile
	t.Cleanup(func() {
		renameFile = origRename
	})
	renameFile = func(oldpath, newpath string) error {
		return &os.LinkError{Op: "rename", Old: oldpath, New: newpath, Err: syscall.EACCES}
	}

	cfg := &Configuration{
		path: cfgPath,
		Uuid: "should-not-be-written",
	}

	err := WriteToDisk(cfg)
	require.ErrorIs(t, err, syscall.EACCES)

	data, rerr := os.ReadFile(cfgPath)
	require.NoError(t, rerr)
	require.Equal(t, "uuid: keep-me\n", string(data))

	entries, rerr := os.ReadDir(dir)
	require.NoError(t, rerr)
	require.Len(t, entries, 1, "temp file must be removed on rename error")
	require.Equal(t, "config.yml", entries[0].Name())
}
