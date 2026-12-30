package emulation

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/pelican/wings/config"
)

func setup(t *testing.T) string {
	t.Helper()
	cfg, err := config.NewAtPath(filepath.Join(t.TempDir(), "config.yml"))
	if err != nil {
		t.Fatal(err)
	}
	cfg.AuthenticationToken = "test-token"
	cfg.System.User.Passwd.Directory = t.TempDir()
	config.Set(cfg)
	t.Cleanup(func() { enabled.Store(false) })
	return cfg.System.User.Passwd.Directory
}

func TestNeeded(t *testing.T) {
	for _, c := range []struct {
		wings, docker string
		want          bool
	}{
		{"amd64", "aarch64", true},
		{"amd64", "arm64", true},
		{"amd64", "x86_64", false},
		{"arm64", "aarch64", false},
		{"amd64", "", false},
	} {
		if got := needed(c.wings, c.docker); got != c.want {
			t.Errorf("needed(%q, %q) = %v, want %v", c.wings, c.docker, got, c.want)
		}
	}
}

func TestInstallMountsTheLibrary(t *testing.T) {
	root := setup(t)
	source := filepath.Join(t.TempDir(), "library.so")
	if err := os.WriteFile(source, []byte("library"), 0o644); err != nil {
		t.Fatal(err)
	}
	// Twice, as on every start of Wings.
	for range 2 {
		if err := install(source); err != nil {
			t.Fatal(err)
		}
	}
	mounts := Mounts()
	if len(mounts) != 2 {
		t.Fatalf("got %d mounts, want 2", len(mounts))
	}
	for _, m := range mounts {
		if !m.ReadOnly || filepath.Dir(m.Source) != filepath.Join(root, "emulation") {
			t.Errorf("unexpected mount %+v", m)
		}
		if _, err := os.Stat(m.Source); err != nil {
			t.Error(err)
		}
	}
}

func TestNothingIsMountedWithoutTheLibrary(t *testing.T) {
	setup(t)
	if err := install(filepath.Join(t.TempDir(), "missing.so")); err != nil {
		t.Fatal(err)
	}
	if m := Mounts(); m != nil {
		t.Errorf("got mounts %+v, want none", m)
	}
}
