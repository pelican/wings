package server

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/pelican/wings/config"
	"github.com/pelican/wings/remote"
)

type quotaClient struct {
	remote.Client
	cfg remote.ServerConfigurationResponse
}

func (c quotaClient) GetServerConfiguration(context.Context, string) (remote.ServerConfigurationResponse, error) {
	return c.cfg, nil
}

func TestSyncRecreatesDataDirectoryBeforeSettingQuota(t *testing.T) {
	data := t.TempDir()
	setTestConfig(t, func(c *config.Configuration) {
		c.System.Data = data
		c.System.Quotas.Enabled = true
		c.System.User.Uid = os.Getuid()
		c.System.User.Gid = os.Getgid()
	})

	// A negative limit makes SetQuota fail without needing a quota-enabled
	// filesystem. The directory must already exist when we reach that call.
	s, err := New(quotaClient{cfg: serverConfiguration(t, testServerUuid, -1)})
	if err != nil {
		t.Fatal(err)
	}
	defer s.CtxCancel()
	if err := s.SyncWithConfiguration(serverConfiguration(t, testServerUuid, 1)); err != nil {
		t.Fatal(err)
	}
	if err := s.Sync(); err == nil {
		t.Fatal("expected Sync to return the quota error")
	}
	info, err := os.Stat(filepath.Join(data, testServerUuid))
	if err != nil {
		t.Fatal(err)
	}
	if !info.IsDir() {
		t.Fatal("expected a server data directory")
	}
}
