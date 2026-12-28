package resources

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"strings"
	"time"

	"github.com/pimlicolabs/tendctl/pkg/provider"
	"github.com/pimlicolabs/tendctl/pkg/resource"
)

// DownloadSpec is a file fetched from a URL.
type DownloadSpec struct {
	URL    string `hcl:"url" json:"url" doc:"HTTP(S) URL of the content. A new one is downloaded, also when sha256 stays the same, so one that differs on every run, such as a presigned link, is downloaded on every apply. tend notes the URL in an extended attribute of the file (user.tend.url). With sha256, a file without that note is taken to come from url, and gets the note when tend adopts it. A filesystem without extended attributes keeps no note: there sha256 is required, and a new url alone changes nothing. With a password or token in it, take it from a sensitive variable: plans and logs show any other URL."`
	Path   string `hcl:"path" json:"path" doc:"Absolute path of the file. Its parent directory must exist."`
	SHA256 string `hcl:"sha256,optional" json:"sha256,omitempty" doc:"Expected SHA-256 of the content, in hex. Set it whenever the source publishes stable content: the download is verified, and a changed file is drift. Change it together with url: a new url whose content has another checksum fails, and the file stays as it is. Without it, the file is downloaded again only when url changes."`
	Mode   string `hcl:"mode,optional" json:"mode,omitempty" doc:"Permissions as four octal digits. Default \"0644\"."`
	Owner  string `hcl:"owner,optional" json:"owner,omitempty" doc:"Owning user. Default \"root\"."`
	Group  string `hcl:"group,optional" json:"group,omitempty" doc:"Owning group. Default \"root\", on macOS \"wheel\"."`
}

var hexSHA256 = regexp.MustCompile(`^[0-9a-f]{64}$`)

func (s *DownloadSpec) HostDefaults(family string) {
	if s.Group == "" {
		s.Group = defaultGroup(family)
	}
}

func (s *DownloadSpec) Normalize() error {
	if err := checkPath(s.Path); err != nil {
		return err
	}
	if !strings.HasPrefix(s.URL, "https://") && !strings.HasPrefix(s.URL, "http://") {
		return fmt.Errorf("url %q must be an http or https URL", s.URL)
	}
	if _, err := url.Parse(s.URL); err != nil {
		return fmt.Errorf("url %q: %w", s.URL, withoutURL(err))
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

// withoutURL returns err without the URL that net/http puts before it, in a form
// of its own: the caller names the one of the config.
func withoutURL(err error) error {
	if e, ok := errors.AsType[*url.Error](err); ok {
		return e.Err
	}
	return err
}

func (s *DownloadSpec) meta() meta { return meta{Mode: s.Mode, Owner: s.Owner, Group: s.Group} }

// downloadObserved identifies the content by the URL it came from, which tend
// keeps in an extended attribute of the file, and by its hash when the spec pins
// one. A pinned file that does not say where it came from, such as one that
// was there before tend, is taken to be from the URL of the spec: it has the
// content that is wanted, or its hash is a change already.
type downloadObserved struct {
	SHA256 string `json:"sha256,omitempty"`
	URL    string `json:"url,omitempty"`
	meta
}

// urlXattr records where a download came from. Who can read the file can read it,
// so that of a URL with a sensitive value in it is a digest.
const urlXattr = "user.tend.url"

type downloadImpl struct{}

// Download manages a file downloaded from a URL.
var Download = resource.Define[DownloadSpec, downloadObserved, placed]("download",
	"A file downloaded from a URL, such as a release binary. Removing it deletes the file.",
	true, downloadImpl{})

func (downloadImpl) Systems() []string { return linuxAndMacOS }

func (downloadImpl) ID(s *DownloadSpec) string { return s.Path }

func (downloadImpl) OwnedFiles(_ *resource.Ctx, s *DownloadSpec) ([]string, error) {
	return []string{s.Path}, nil
}

func (downloadImpl) Read(c *resource.Ctx, s *DownloadSpec) (downloadObserved, bool, error) {
	f, fi, err := openRegular(s.Path)
	if err != nil || f == nil {
		return downloadObserved{}, false, err
	}
	defer f.Close()
	o, err := s.observe(c, f, fi)
	return o, true, err
}

// observe describes the file f.
func (s *DownloadSpec) observe(c *resource.Ctx, f *os.File, fi os.FileInfo) (o downloadObserved, err error) {
	o.meta = statMeta(fi)
	o.URL, err = getXattr(f, urlXattr)
	if err != nil && !s.unnoted(err) {
		return o, err
	}
	if provider.Secret(o.URL).Kept() {
		digest, err := provider.Digest(c, s.URL)
		if err != nil {
			return o, err
		}
		if digest == o.URL {
			o.URL = s.URL
		}
	}
	if s.SHA256 == "" {
		return o, nil
	}
	if o.URL == "" {
		o.URL = s.URL
	}
	o.SHA256, err = sha256Of(f)
	return o, err
}

// unnoted reports whether err says that the filesystem keeps no extended
// attributes, which a download with a pinned hash does without.
func (s *DownloadSpec) unnoted(err error) bool {
	return s.SHA256 != "" && errors.Is(err, errors.ErrUnsupported)
}

// note records in f that its content is that of the URL.
func (s *DownloadSpec) note(c *resource.Ctx, f *os.File) (err error) {
	source := s.URL
	if c.Secret[s.Path] {
		if source, err = provider.Digest(c, s.URL); err != nil {
			return err
		}
	}
	if err := setXattr(f, urlXattr, source); err != nil && !s.unnoted(err) {
		return fmt.Errorf("record the source of %s: %w", s.Path, err)
	}
	return nil
}

// Conceal hides nothing. A record of a pinned download from before tend observed
// its URL has none, so it cannot say that somebody changed that since: it gets
// the one that the file has now.
func (i downloadImpl) Conceal(c *resource.Ctx, from, _ *DownloadSpec, o downloadObserved) downloadObserved {
	if o.SHA256 != "" && o.URL == "" {
		if now, _, err := i.Read(c, from); err == nil {
			o.URL = now.URL
		}
	}
	return o
}

func (downloadImpl) Desired(c *resource.Ctx, s *DownloadSpec) (downloadObserved, error) {
	return downloadObserved{SHA256: s.SHA256, URL: s.URL, meta: s.meta()}, nil
}

func (downloadImpl) Create(c *resource.Ctx, s *DownloadSpec, existing *downloadObserved) (placed, error) {
	if err := checkParent(s.Path); err != nil {
		return placed{}, err
	}
	if existing != nil && s.content(existing) {
		// Nothing but these moments lies between the two walks.
		at, err := placeOf(s.Path)
		if err != nil {
			return placed{}, err
		}
		if done, err := setMeta(s.Path, s.meta(), nil); err != nil {
			return at, err
		} else if done {
			f, _, err := openRegular(s.Path)
			if err != nil || f == nil {
				return at, err
			}
			defer f.Close()
			return at, s.note(c, f) // so that another URL is a change
		}
	}
	return fetch(c, s)
}

// contentAttr is the observed attribute that says whether the content was
// changed by hand, which stays when the lifecycle ignores it.
func (s *DownloadSpec) contentAttr() string {
	if s.SHA256 != "" {
		return "sha256"
	}
	return "url"
}

// content reports whether what cur describes has the content s wants.
func (s *DownloadSpec) content(cur *downloadObserved) bool {
	return cur.SHA256 == s.SHA256 && cur.URL == s.URL
}

func (downloadImpl) Update(c *resource.Ctx, s *DownloadSpec, cur downloadObserved, _ placed) error {
	live, err := openLive(s.Path)
	if err != nil {
		return err
	}
	defer live.Close()
	m, err := live.keep(c, s.meta())
	if err != nil {
		return err
	}
	same := s.content(&cur)
	if same {
		if done, err := setMeta(s.Path, m, nil); done || err != nil {
			return err
		}
	}
	if ignored(c, s.contentAttr()) {
		o, err := s.observe(c, live.f, live.fi)
		if err != nil {
			return err
		}
		if byHand := o.SHA256 != s.SHA256 || same && o.URL != s.URL; byHand {
			if !same { // the URL is another one: only the note of it changes
				if err := s.note(c, live.f); err != nil {
					return err
				}
				if done, err := setMeta(s.Path, m, nil); done || err != nil {
					return err
				}
			}
			return live.rewrite(s.Path, m, nil)
		}
	}
	w := *s
	w.Mode, w.Owner, w.Group = m.Mode, m.Owner, m.Group
	_, err = fetch(c, &w)
	return err
}

func (downloadImpl) Delete(c *resource.Ctx, s *DownloadSpec, d placed) error {
	if leftToAnother(c, d.name(s.Path)) {
		return nil
	}
	e, err := d.reach(c, s.Path, "regular file", os.FileMode.IsRegular)
	if err != nil || e == nil {
		return err
	}
	defer e.Close()
	return e.remove()
}

// fetch downloads the URL next to the path, checks it, and moves it into
// place, retrying failures that may be temporary. It returns where that was.
func fetch(c *resource.Ctx, s *DownloadSpec) (at placed, err error) {
	for attempt := 1; attempt <= 3; attempt++ {
		if attempt > 1 {
			c.Logf("retrying: %v", err)
			select {
			case <-c.Done():
				return placed{}, c.Err()
			case <-time.After(time.Duration(attempt*attempt) * time.Second):
			}
		}
		var retry bool
		at, retry, err = fetchOnce(c, s)
		if err == nil || !retry {
			return at, err
		}
	}
	return at, err
}

func fetchOnce(c *resource.Ctx, s *DownloadSpec) (at placed, retry bool, err error) {
	c.Logf("download %s", s.URL)
	// Not c: its Context changes, and a connection reads this one after the call.
	req, err := http.NewRequestWithContext(c.Context, http.MethodGet, s.URL, nil)
	if err != nil {
		return at, false, err
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return at, true, fmt.Errorf("GET %s: %w", s.URL, c.Conceal("no answer", withoutURL(err)))
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return at, resp.StatusCode >= 500 || resp.StatusCode == http.StatusTooManyRequests,
			// Not resp.Status: its text is the server's, which can quote the URL.
			fmt.Errorf("GET %s: %d %s", s.URL, resp.StatusCode, http.StatusText(resp.StatusCode))
	}
	e, err := walkTo(s.Path)
	if err != nil {
		return at, false, err
	}
	defer e.Close()
	if err := e.refuseLocked(); err != nil {
		return at, false, err
	}
	tmp, beside, err := e.temp()
	if err != nil {
		return at, false, err
	}
	defer beside.unlink()
	defer tmp.Close()
	h := sha256.New()
	if _, err := io.Copy(io.MultiWriter(tmp, h), resp.Body); err != nil {
		if _, ours := errors.AsType[*fs.PathError](err); !ours {
			err = c.Conceal("the answer broke off", err) // it can name the server
		}
		return at, true, fmt.Errorf("GET %s: %w", s.URL, named(err, s.Path))
	}
	if sum := hex.EncodeToString(h.Sum(nil)); s.SHA256 != "" && sum != s.SHA256 {
		return at, false, fmt.Errorf("%s has SHA-256 %s, not the expected %s", s.URL, sum, s.SHA256)
	}
	if err := applyMeta(tmp, s.meta()); err != nil {
		return at, false, named(err, s.Path)
	}
	if err := s.note(c, tmp); err != nil {
		return at, false, err
	}
	if err := tmp.Close(); err != nil {
		return at, false, named(err, s.Path)
	}
	return e.placed(), false, e.rename(beside)
}
