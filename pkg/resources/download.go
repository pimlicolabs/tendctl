package resources

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"
	"time"

	"github.com/pimlicolabs/tendctl/pkg/resource"
	"github.com/pimlicolabs/tendctl/pkg/state"
)

// DownloadSpec is a file fetched from a URL.
type DownloadSpec struct {
	URL    string `hcl:"url" json:"url" doc:"HTTP(S) URL of the content."`
	Path   string `hcl:"path" json:"path" doc:"Absolute path of the file. Its parent directory must exist."`
	SHA256 string `hcl:"sha256,optional" json:"sha256,omitempty" doc:"Expected SHA-256 of the content, in hex. Set it whenever the source publishes stable content: the download is verified, and a changed file is drift. Without it, the file is downloaded again only when url changes."`
	Mode   string `hcl:"mode,optional" json:"mode,omitempty" doc:"Permissions as four octal digits. Default \"0644\"."`
	Owner  string `hcl:"owner,optional" json:"owner,omitempty" doc:"Owning user. Default \"root\"."`
	Group  string `hcl:"group,optional" json:"group,omitempty" doc:"Owning group. Default \"root\"."`
}

var hexSHA256 = regexp.MustCompile(`^[0-9a-f]{64}$`)

func (s *DownloadSpec) Normalize() error {
	if err := checkPath(s.Path); err != nil {
		return err
	}
	if !strings.HasPrefix(s.URL, "https://") && !strings.HasPrefix(s.URL, "http://") {
		return fmt.Errorf("url %q must be an http or https URL", s.URL)
	}
	s.SHA256 = strings.ToLower(s.SHA256)
	if s.SHA256 != "" && !hexSHA256.MatchString(s.SHA256) {
		return fmt.Errorf("sha256 %q must be 64 hex digits", s.SHA256)
	}
	m := s.meta()
	if err := checkMeta(&m, "0644"); err != nil {
		return err
	}
	s.Mode, s.Owner, s.Group = m.Mode, m.Owner, m.Group
	return nil
}

func (s *DownloadSpec) meta() meta { return meta{Mode: s.Mode, Owner: s.Owner, Group: s.Group} }

// downloadObserved identifies the content by its hash when the spec pins
// one, and otherwise by the URL it came from, which tend keeps in an
// extended attribute of the file.
type downloadObserved struct {
	SHA256 string `json:"sha256,omitempty"`
	URL    string `json:"url,omitempty"`
	meta
}

type downloadData struct {
	// Backup holds the file an adopted download replaced.
	Backup string `json:"backup,omitempty"`
}

// urlXattr records where a download came from.
const urlXattr = "user.tend.url"

type downloadImpl struct{}

// Download manages a file downloaded from a URL.
var Download = resource.Define[DownloadSpec, downloadObserved, downloadData]("download",
	"A file downloaded from a URL, such as a release binary. Removing it deletes the file, or restores the original if a file was there before tend managed it.",
	true, downloadImpl{})

func (downloadImpl) ID(s *DownloadSpec) string { return s.Path }

func (downloadImpl) Read(c *resource.Ctx, s *DownloadSpec) (downloadObserved, bool, error) {
	fi, err := lstat(s.Path)
	if err != nil || fi == nil {
		return downloadObserved{}, false, err
	}
	if !fi.Mode().IsRegular() {
		return downloadObserved{}, false, fmt.Errorf("%s exists but is not a regular file", s.Path)
	}
	o := downloadObserved{meta: statMeta(fi)}
	if s.SHA256 != "" {
		o.SHA256, err = sha256File(s.Path)
		return o, true, err
	}
	o.URL, err = getXattr(s.Path, urlXattr)
	return o, true, err
}

func (downloadImpl) Desired(c *resource.Ctx, s *DownloadSpec) (downloadObserved, error) {
	if s.SHA256 != "" {
		return downloadObserved{SHA256: s.SHA256, meta: s.meta()}, nil
	}
	return downloadObserved{URL: s.URL, meta: s.meta()}, nil
}

func (downloadImpl) Create(c *resource.Ctx, s *DownloadSpec, existing *downloadObserved) (downloadData, error) {
	var d downloadData
	if existing != nil {
		b, err := copyToBackup(c, s.Path)
		if err != nil {
			return d, err
		}
		d.Backup = b
		if want, err := (downloadImpl{}).Desired(c, s); err == nil && existing.SHA256 == want.SHA256 && existing.URL == want.URL {
			return d, applyMeta(s.Path, s.meta()) // already the content
		}
	}
	return d, fetch(c, s)
}

func (downloadImpl) Update(c *resource.Ctx, s *DownloadSpec, cur downloadObserved, _ downloadData) error {
	if cur.SHA256 != s.SHA256 || (s.SHA256 == "" && cur.URL != s.URL) {
		return fetch(c, s)
	}
	return applyMeta(s.Path, s.meta())
}

func (downloadImpl) Delete(c *resource.Ctx, s *DownloadSpec, own state.Ownership, d downloadData) error {
	if own == state.Adopted && d.Backup != "" {
		return restoreBackup(d.Backup, s.Path)
	}
	if err := os.Remove(s.Path); err != nil && !os.IsNotExist(err) {
		return err
	}
	return nil
}

// fetch downloads the URL next to the path, checks it, and moves it into
// place, retrying failures that may be temporary.
func fetch(c *resource.Ctx, s *DownloadSpec) error {
	var err error
	for attempt := 1; attempt <= 3; attempt++ {
		if attempt > 1 {
			c.Logf("retrying: %v", err)
			select {
			case <-c.Done():
				return c.Err()
			case <-time.After(time.Duration(attempt*attempt) * time.Second):
			}
		}
		var retry bool
		retry, err = fetchOnce(c, s)
		if err == nil || !retry {
			return err
		}
	}
	return err
}

func fetchOnce(c *resource.Ctx, s *DownloadSpec) (retry bool, err error) {
	c.Logf("download %s", s.URL)
	req, err := http.NewRequestWithContext(c, http.MethodGet, s.URL, nil)
	if err != nil {
		return false, err
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return true, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return resp.StatusCode >= 500 || resp.StatusCode == http.StatusTooManyRequests,
			fmt.Errorf("GET %s: %s", s.URL, resp.Status)
	}
	tmp, err := os.CreateTemp(filepath.Dir(s.Path), "."+filepath.Base(s.Path)+".tend-*")
	if err != nil {
		return false, err
	}
	defer os.Remove(tmp.Name())
	h := sha256.New()
	if _, err := io.Copy(io.MultiWriter(tmp, h), resp.Body); err != nil {
		tmp.Close()
		return true, fmt.Errorf("GET %s: %w", s.URL, err)
	}
	if err := tmp.Close(); err != nil {
		return false, err
	}
	if sum := hex.EncodeToString(h.Sum(nil)); s.SHA256 != "" && sum != s.SHA256 {
		return false, fmt.Errorf("%s has SHA-256 %s, not the expected %s", s.URL, sum, s.SHA256)
	}
	if err := applyMeta(tmp.Name(), s.meta()); err != nil {
		return false, err
	}
	if err := syscall.Setxattr(tmp.Name(), urlXattr, []byte(s.URL), 0); err != nil {
		return false, fmt.Errorf("record the source of %s: %w", s.Path, err)
	}
	return false, os.Rename(tmp.Name(), s.Path)
}

// getXattr reads an extended attribute; a missing one is empty.
func getXattr(path, name string) (string, error) {
	buf := make([]byte, 4096)
	n, err := syscall.Getxattr(path, name, buf)
	if errors.Is(err, syscall.ENODATA) {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("read %s of %s: %w", name, path, err)
	}
	return string(buf[:n]), nil
}
