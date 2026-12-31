// Package updater replaces the running Wings binary with the latest release.
package updater

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"emperror.dev/errors"
	"github.com/hashicorp/go-version"
)

const (
	DefaultOwner = "pelican"
	DefaultRepo  = "wings"
)

// client is separate from http.DefaultClient, because --ignore-certificate-errors
// turns off certificate checks on http.DefaultTransport. A binary that runs as
// root must never be downloaded without them.
var client = &http.Client{
	Transport: http.DefaultTransport.(*http.Transport).Clone(),
	Timeout:   15 * time.Minute,
	CheckRedirect: func(req *http.Request, via []*http.Request) error {
		if req.URL.Scheme != "https" {
			return errors.New("updater: refused a redirect to an address without HTTPS")
		}
		if len(via) >= 10 {
			return errors.New("updater: too many redirects")
		}
		return nil
	},
}

// Updater downloads releases of a GitHub repository.
type Updater struct {
	Owner string
	Repo  string
	// Out receives the progress of downloads.
	Out io.Writer

	apiURL     string
	releaseURL string
	executable string
}

// New returns an updater that replaces the binary of the running process.
func New(owner, repo string, out io.Writer) (*Updater, error) {
	executable, err := os.Executable()
	if err != nil {
		return nil, errors.Wrap(err, "updater: failed to locate the current executable")
	}
	return &Updater{
		Owner:      owner,
		Repo:       repo,
		Out:        out,
		apiURL:     "https://api.github.com",
		releaseURL: "https://github.com",
		executable: executable,
	}, nil
}

// Latest returns the tag of the latest release. GitHub never returns a draft or
// a release marked as a prerelease here.
func (u *Updater) Latest(ctx context.Context) (string, error) {
	res, err := get(ctx, fmt.Sprintf("%s/repos/%s/%s/releases/latest", u.apiURL, u.Owner, u.Repo))
	if err != nil {
		return "", err
	}
	defer res.Body.Close()

	var release struct {
		TagName string `json:"tag_name"`
	}
	if err := json.NewDecoder(io.LimitReader(res.Body, 1<<20)).Decode(&release); err != nil {
		return "", errors.Wrap(err, "updater: failed to read the latest release")
	}
	if _, err := version.NewVersion(release.TagName); err != nil {
		return "", errors.Wrap(err, "updater: the latest release has an invalid version")
	}
	return release.TagName, nil
}

// IsNewer reports whether the release tag is a later version than current. It is
// false when current is not a version, as for a build from source.
func IsNewer(tag, current string) bool {
	t, err := version.NewVersion(tag)
	if err != nil {
		return false
	}
	c, err := version.NewVersion(current)
	if err != nil {
		return false
	}
	return t.GreaterThan(c)
}

// Download stores the binary of a release next to the current one, checks its
// checksum and that it runs on this machine, and returns its path. The current
// binary is not changed until Replace is called.
func (u *Updater) Download(ctx context.Context, tag string) (path string, err error) {
	if runtime.GOARCH != "amd64" && runtime.GOARCH != "arm64" {
		return "", errors.Errorf("updater: unsupported architecture: %s", runtime.GOARCH)
	}
	name := fmt.Sprintf("wings_%s_%s", runtime.GOOS, runtime.GOARCH)
	base := fmt.Sprintf("%s/%s/%s/releases/download/%s/", u.releaseURL, u.Owner, u.Repo, tag)

	expected, err := checksum(ctx, base+"checksums.txt", name)
	if err != nil {
		return "", err
	}

	// In the same directory as the current binary, so that replacing it is a
	// rename, which can not leave a half written binary behind.
	f, err := os.CreateTemp(filepath.Dir(u.executable), ".wings-update-*")
	if err != nil {
		return "", errors.Wrap(err, "updater: failed to create a file next to the current executable")
	}
	defer func() {
		_ = f.Close()
		if err != nil {
			_ = os.Remove(f.Name())
		}
	}()

	res, err := get(ctx, base+name)
	if err != nil {
		return "", err
	}
	defer res.Body.Close()

	hash := sha256.New()
	progress := &progressWriter{out: u.Out, name: name, total: res.ContentLength}
	if _, err := io.Copy(io.MultiWriter(f, hash, progress), res.Body); err != nil {
		return "", errors.Wrap(err, "updater: failed to download the release")
	}
	_, _ = fmt.Fprintln(u.Out)
	if actual := hex.EncodeToString(hash.Sum(nil)); actual != expected {
		return "", errors.Errorf("updater: checksum mismatch: expected %s, got %s", expected, actual)
	}
	if err := f.Chmod(0o755); err != nil {
		return "", errors.Wrap(err, "updater: failed to make the release executable")
	}
	if err := f.Sync(); err != nil {
		return "", errors.Wrap(err, "updater: failed to write the release")
	}
	if err := f.Close(); err != nil {
		return "", errors.Wrap(err, "updater: failed to write the release")
	}
	if err := check(ctx, f.Name(), tag); err != nil {
		return "", err
	}
	return f.Name(), nil
}

// Replace puts a binary returned by Download in the place of the current one.
func (u *Updater) Replace(path string) error {
	return errors.Wrap(os.Rename(path, u.executable), "updater: failed to replace the current executable")
}

// check runs the binary once, so that one that can not run on this machine never
// replaces one that does.
func check(ctx context.Context, path, tag string) error {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, path, "version").Output()
	if err != nil {
		return errors.Wrap(err, "updater: the release does not run on this machine")
	}
	line, _, _ := strings.Cut(string(out), "\n")
	if !strings.HasSuffix(strings.TrimSpace(line), " v"+strings.TrimPrefix(tag, "v")) {
		return errors.Errorf("updater: expected version %s, but the release reports %q", tag, line)
	}
	return nil
}

func checksum(ctx context.Context, url, name string) (string, error) {
	res, err := get(ctx, url)
	if err != nil {
		return "", err
	}
	defer res.Body.Close()

	s := bufio.NewScanner(io.LimitReader(res.Body, 1<<20))
	for s.Scan() {
		if parts := strings.Fields(s.Text()); len(parts) == 2 && parts[1] == name {
			return strings.ToLower(parts[0]), nil
		}
	}
	if err := s.Err(); err != nil {
		return "", errors.Wrap(err, "updater: failed to read the checksums")
	}
	return "", errors.Errorf("updater: no checksum found for %s", name)
}

func get(ctx context.Context, url string) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, errors.WithStack(err)
	}
	res, err := client.Do(req)
	if err != nil {
		return nil, errors.WithStack(err)
	}
	if res.StatusCode != http.StatusOK {
		_ = res.Body.Close()
		return nil, errors.Errorf("updater: unexpected status %s for %s", res.Status, url)
	}
	return res, nil
}

type progressWriter struct {
	out     io.Writer
	name    string
	total   int64
	written int64
}

func (p *progressWriter) Write(b []byte) (int, error) {
	p.written += int64(len(b))
	if p.total > 0 {
		_, _ = fmt.Fprintf(p.out, "\rDownloading %s: %.0f%%", p.name, float64(p.written)/float64(p.total)*100)
	}
	return len(b), nil
}
