package sftp

import (
	"encoding/binary"
	"errors"
	"io"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/apex/log"
	pkgsftp "github.com/pkg/sftp"

	"github.com/pelican/wings/config"
	"github.com/pelican/wings/internal/database"
	"github.com/pelican/wings/internal/work"
	"github.com/pelican/wings/server"
	"github.com/pelican/wings/server/filesystem"
)

type writeAtFunc func([]byte, int64) (int, error)

func (f writeAtFunc) WriteAt(p []byte, off int64) (int, error) {
	return f(p, off)
}

func TestHandlerDeniesAccessWhenServerIsInProtectedState(t *testing.T) {
	tests := []struct {
		name string
		set  func(*server.Server)
	}{
		{
			name: "installing",
			set: func(s *server.Server) {
				s.SetInstalling(true)
			},
		},
		{
			name: "transferring",
			set: func(s *server.Server) {
				s.SetTransferring(true)
			},
		},
		{
			name: "restoring",
			set: func(s *server.Server) {
				s.SetRestoring(true)
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			srv, err := server.New(nil)
			if err != nil {
				t.Fatal(err)
			}
			tt.set(srv)

			h := Handler{
				server:      srv,
				permissions: []string{"*"},
			}

			if h.can(PermissionFileCreate) {
				t.Fatal("expected SFTP access to be denied")
			}
		})
	}
}

func TestWriterDeniesWritesWhenServerEntersProtectedState(t *testing.T) {
	tests := []struct {
		name string
		set  func(*server.Server)
	}{
		{
			name: "installing",
			set: func(s *server.Server) {
				s.SetInstalling(true)
			},
		},
		{
			name: "transferring",
			set: func(s *server.Server) {
				s.SetTransferring(true)
			},
		},
		{
			name: "restoring",
			set: func(s *server.Server) {
				s.SetRestoring(true)
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			srv, err := server.New(nil)
			if err != nil {
				t.Fatal(err)
			}

			var called bool
			writer := quotaWriterAt{
				server: srv,
				WriterAt: writeAtFunc(func(_ []byte, _ int64) (int, error) {
					called = true
					return 1, nil
				}),
			}
			tt.set(srv)

			n, err := writer.WriteAt([]byte("x"), 0)
			if !errors.Is(err, pkgsftp.ErrSSHFxPermissionDenied) {
				t.Fatalf("expected permission denied, got %v", err)
			}
			if n != 0 {
				t.Fatalf("expected zero bytes written, got %d", n)
			}
			if called {
				t.Fatal("expected underlying writer not to be called")
			}
		})
	}
}

func TestWriterForwardsWritesWhenServerIsAvailable(t *testing.T) {
	srv, err := server.New(nil)
	if err != nil {
		t.Fatal(err)
	}

	writer := quotaWriterAt{
		server: srv,
		WriterAt: writeAtFunc(func(p []byte, _ int64) (int, error) {
			return len(p), io.EOF
		}),
	}

	n, err := writer.WriteAt([]byte("test"), 0)
	if !errors.Is(err, io.EOF) {
		t.Fatalf("expected forwarded error, got %v", err)
	}
	if n != 4 {
		t.Fatalf("expected forwarded byte count, got %d", n)
	}
}

func TestHandlerRejectsMalformedSetstatAttributes(t *testing.T) {
	config.Set(&config.Configuration{AuthenticationToken: "test-token"})
	srv, err := server.New(nil)
	if err != nil {
		t.Fatal(err)
	}
	fs, err := filesystem.New(t.TempDir(), 0, nil)
	if err != nil {
		t.Fatal(err)
	}
	h := Handler{
		server:      srv,
		fs:          fs,
		permissions: []string{PermissionFileUpdate},
		logger:      log.WithField("test", t.Name()),
	}
	request := setstatRequest(t, "/", 1, nil) // SSH_FILEXFER_ATTR_SIZE with no size

	if err := h.Filecmd(request); !errors.Is(err, pkgsftp.ErrSSHFxBadMessage) {
		t.Fatalf("expected bad message, got %v", err)
	}

	attrs := make([]byte, 4)
	binary.BigEndian.PutUint32(attrs, ^uint32(0))
	request = setstatRequest(t, "/", sftpAttributeExtended, attrs)
	if err := h.Filecmd(request); !errors.Is(err, pkgsftp.ErrSSHFxBadMessage) {
		t.Fatalf("expected extended attributes to be rejected, got %v", err)
	}
}

func TestSetstatMode(t *testing.T) {
	tests := []struct {
		name     string
		mode     uint32
		expected uint32
	}{
		{name: "file permissions", mode: 0o600, expected: 0o600},
		{name: "default permissions", mode: 0o000, expected: 0o644},
		{name: "directory permissions", mode: 0o040700, expected: 0o755},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			attrs := make([]byte, 4)
			binary.BigEndian.PutUint32(attrs, tt.mode)
			request := setstatRequest(t, "/test", 4, attrs) // SSH_FILEXFER_ATTR_PERMISSIONS

			mode, err := setstatMode(request)
			if err != nil {
				t.Fatal(err)
			}
			if uint32(mode) != tt.expected {
				t.Fatalf("expected mode %04o, got %04o", tt.expected, mode)
			}
		})
	}
}

var (
	testDatabaseOnce sync.Once
	testDatabaseErr  error
)

// initTestDatabase opens the activity database that file writes are logged to,
// which can only be opened once per process.
func initTestDatabase(t *testing.T) {
	t.Helper()
	testDatabaseOnce.Do(func() {
		dir, err := os.MkdirTemp("", "wings-sftp-test")
		if err != nil {
			testDatabaseErr = err
			return
		}
		cfg := config.Get()
		cfg.System.RootDirectory = dir
		config.Set(cfg)
		testDatabaseErr = database.Initialize()
	})
	if testDatabaseErr != nil {
		t.Fatal(testDatabaseErr)
	}
}

func TestFilewriteOnlyTruncatesWhenRequested(t *testing.T) {
	tests := []struct {
		name     string
		flags    uint32
		expected string
	}{
		// A resumed upload opens the existing file without SSH_FXF_TRUNC.
		{name: "resume", flags: 0x02, expected: "hello WORLD"},
		{name: "truncate", flags: 0x02 | 0x08 | 0x10, expected: "\x00\x00\x00\x00\x00\x00WORLD"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := &config.Configuration{AuthenticationToken: "test-token"}
			cfg.System.User.Uid = os.Getuid()
			cfg.System.User.Gid = os.Getgid()
			config.Set(cfg)
			initTestDatabase(t)

			srv, err := server.New(nil)
			if err != nil {
				t.Fatal(err)
			}
			root := t.TempDir()
			if err := os.WriteFile(filepath.Join(root, "test.txt"), []byte("hello world"), 0o644); err != nil {
				t.Fatal(err)
			}
			fs, err := filesystem.New(root, 0, nil)
			if err != nil {
				t.Fatal(err)
			}
			h := Handler{
				server:      srv,
				fs:          fs,
				events:      &eventHandler{},
				permissions: []string{PermissionFileUpdate},
				logger:      log.WithField("test", t.Name()),
			}
			request := pkgsftp.NewRequest("Put", "/test.txt")
			request.Flags = tt.flags

			w, err := h.Filewrite(request)
			if err != nil {
				t.Fatal(err)
			}
			if !work.InBackground() {
				t.Error("expected the open file to keep Wings from restarting")
			}
			if _, err := w.WriteAt([]byte("WORLD"), 6); err != nil {
				t.Fatal(err)
			}
			if err := w.(io.Closer).Close(); err != nil {
				t.Fatal(err)
			}
			if work.InBackground() {
				t.Error("expected the closed file not to keep Wings from restarting")
			}

			b, err := os.ReadFile(filepath.Join(root, "test.txt"))
			if err != nil {
				t.Fatal(err)
			}
			if string(b) != tt.expected {
				t.Fatalf("expected %q, got %q", tt.expected, b)
			}
		})
	}
}

func TestSetstatAppliesTimes(t *testing.T) {
	config.Set(&config.Configuration{AuthenticationToken: "test-token"})
	srv, err := server.New(nil)
	if err != nil {
		t.Fatal(err)
	}
	root := t.TempDir()
	fs, err := filesystem.New(root, 0, nil)
	if err != nil {
		t.Fatal(err)
	}
	h := Handler{
		server:      srv,
		fs:          fs,
		permissions: []string{PermissionFileUpdate},
		logger:      log.WithField("test", t.Name()),
	}
	p := filepath.Join(root, "test.txt")
	if err := os.WriteFile(p, []byte("test"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(p, 0o755); err != nil {
		t.Fatal(err)
	}

	atime := time.Date(2020, 1, 2, 3, 4, 5, 0, time.UTC)
	mtime := time.Date(2021, 6, 7, 8, 9, 10, 0, time.UTC)
	attrs := make([]byte, 8)
	binary.BigEndian.PutUint32(attrs[0:], uint32(atime.Unix()))
	binary.BigEndian.PutUint32(attrs[4:], uint32(mtime.Unix()))
	request := setstatRequest(t, "/test.txt", 8, attrs) // SSH_FILEXFER_ATTR_ACMODTIME

	if err := h.Filecmd(request); !errors.Is(err, pkgsftp.ErrSSHFxOk) {
		t.Fatalf("expected setstat to succeed, got %v", err)
	}
	st, err := os.Stat(p)
	if err != nil {
		t.Fatal(err)
	}
	if !st.ModTime().Equal(mtime) {
		t.Fatalf("expected mtime %v, got %v", mtime, st.ModTime())
	}
	if st.Mode().Perm() != 0o755 {
		t.Fatalf("expected mode 0755 to be kept, got %04o", st.Mode().Perm())
	}

	attrs = make([]byte, 12)
	binary.BigEndian.PutUint32(attrs[0:], 0o600)
	binary.BigEndian.PutUint32(attrs[4:], uint32(atime.Unix()))
	binary.BigEndian.PutUint32(attrs[8:], uint32(atime.Unix()))
	request = setstatRequest(t, "/test.txt", 4|8, attrs) // SSH_FILEXFER_ATTR_PERMISSIONS | SSH_FILEXFER_ATTR_ACMODTIME

	if err := h.Filecmd(request); !errors.Is(err, pkgsftp.ErrSSHFxOk) {
		t.Fatalf("expected setstat to succeed, got %v", err)
	}
	st, err = os.Stat(p)
	if err != nil {
		t.Fatal(err)
	}
	if !st.ModTime().Equal(atime) {
		t.Fatalf("expected mtime %v, got %v", atime, st.ModTime())
	}
	if st.Mode().Perm() != 0o600 {
		t.Fatalf("expected mode 0600, got %04o", st.Mode().Perm())
	}
}
