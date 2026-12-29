package provider

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"

	"golang.org/x/mod/semver"

	"github.com/pimlicolabs/tendctl/pkg/graph"
	"github.com/pimlicolabs/tendctl/pkg/resource"
)

// Releases finds the releases of the providers that configs declare, and
// downloads what it does not have. The source of a provider is one of
//
//   - github.com/<owner>/<repo>: the release of that repository with the tag
//     v<version>. A release can hold several providers. github.com/<owner>/<repo>/<name>
//     says which one is meant, and has to agree with the provider's name.
//   - https://<host>/<path>: the directory at that URL with the files of the
//     release, where {version} stands for the version.
//   - ./<path> or ../<path>: a directory on this machine, graph.Provider.Dir.
//
// A download is used only when its SHA256SUMS has the hash that the config says.
// Nothing here runs a provider.
//
// The zero value is ready to use, by several goroutines too. With nil, no config
// can use a provider.
type Releases struct {
	// Overrides are used in place of what a config declares, by the provider's
	// name. The declaration then needs no version.
	Overrides map[string]*Release
	// Cache is the directory that keeps downloads. The default is tend/providers in
	// the user's cache directory.
	Cache string
	// GitHubToken is for the releases of private repositories at github.com.
	GitHubToken string
	// Log, if it is set, gets a line before each release is downloaded.
	Log func(string)

	client *http.Client // unit tests set it
	mu     sync.Mutex
	opened map[graph.Provider]opened
}

type opened struct {
	*Release
	err error
}

// Types returns what config.Options.Providers takes. ctx ends its downloads.
func (r *Releases) Types(ctx context.Context) func(graph.Provider) (resource.Registry, error) {
	return func(p graph.Provider) (resource.Registry, error) {
		release, err := r.Open(ctx, p)
		if err != nil {
			return nil, err
		}
		return release.Types()
	}
}

// Open returns the release that p declares. Its error does not name p.
func (r *Releases) Open(ctx context.Context, p graph.Provider) (*Release, error) {
	if r == nil {
		return nil, errors.New("providers cannot be used here")
	}
	if err := check(p); err != nil {
		return nil, err
	}
	if o := r.Overrides[p.Name]; o != nil {
		return o, nil
	}
	if IsDir(p.Source) {
		return OpenRelease(p.Name, p.Dir)
	}
	// One after another, so the hosts of a fleet wait for one download.
	r.mu.Lock()
	defer r.mu.Unlock()
	o, ok := r.opened[p]
	if !ok {
		o.Release, o.err = r.download(ctx, p)
		if ctx.Err() != nil {
			return nil, context.Cause(ctx)
		}
		if r.opened == nil {
			r.opened = map[graph.Provider]opened{}
		}
		r.opened[p] = o
	}
	return o.Release, o.err
}

var (
	gitHub      = regexp.MustCompile(`^github\.com/([\w.-]+/[\w.-]+)(?:/([\w.-]+))?$`)
	sha256Text  = regexp.MustCompile(`^[0-9a-f]{64}$`)
	versionMark = "{version}"
)

func isSum(text string) bool { return sha256Text.MatchString(text) }

// IsDir reports whether a source is a directory on this machine.
func IsDir(source string) bool {
	return strings.HasPrefix(source, "./") || strings.HasPrefix(source, "../")
}

// check reports what is wrong with p by itself.
func check(p graph.Provider) error {
	switch {
	case IsDir(p.Source):
		if p.Version != "" || p.SHA256 != "" {
			return errors.New("version and sha256 are for a release that is downloaded: a source that is a directory has none")
		}
		if p.Dir == "" { // in a graph that no config made
			return errors.New("the source is a directory, and Dir does not say which")
		}
		return nil
	case strings.HasPrefix(p.Source, "https://"):
		u, err := url.Parse(p.Source)
		switch {
		case err != nil || u.Host == "" || u.RawQuery != "" || u.Fragment != "":
			return errors.New("the source must be the URL of a directory, with nothing behind the path")
		case u.User != nil:
			return errors.New("the source holds a user or password, which plans would show: download the release, and use its directory as the source")
		case !strings.Contains(p.Source, versionMark):
			return fmt.Errorf("the source must have %s where the version is in the URL", versionMark)
		}
	default:
		in := gitHub.FindStringSubmatch(p.Source)
		if in == nil {
			return fmt.Errorf(`the source %q is none that tend knows: use "github.com/<owner>/<repo>", or "github.com/<owner>/<repo>/<name>" for one of several providers in a release, `+
				`"https://<host>/<path with %s>" for the files of a release elsewhere, or "./<path>" for a directory`, p.Source, versionMark)
		}
		if in[2] != "" && in[2] != p.Name {
			return fmt.Errorf("the source is that of the provider %s: declare it as provider %q", in[2], in[2])
		}
	}
	if p.Version != "" && (strings.HasPrefix(p.Version, "v") || !semver.IsValid("v"+p.Version)) {
		return fmt.Errorf(`the version %q is not one such as "0.3.0"`, p.Version)
	}
	if p.SHA256 != "" && !isSum(p.SHA256) {
		return errors.New("sha256 must be 64 hexadecimal digits, in lower case")
	}
	return nil
}

// download returns the release that p declares, of which it gets what is not in
// the cache.
func (r *Releases) download(ctx context.Context, p graph.Provider) (*Release, error) {
	if p.Version == "" {
		return nil, errors.New("it has no version: set the version of a release, and its sha256")
	}
	cache := r.Cache
	if cache == "" {
		dir, err := os.UserCacheDir()
		if err != nil {
			return nil, fmt.Errorf("find a directory for downloads: %w", err)
		}
		cache = filepath.Join(dir, "tend", "providers")
	}
	var told sync.Once
	fetch := func(ctx context.Context, file string) ([]byte, error) {
		told.Do(func() {
			if r.Log != nil {
				r.Log(fmt.Sprintf("Downloading the provider %s %s from %s", p.Name, p.Version, p.Source))
			}
		})
		content, err := r.fetch(ctx, p, file)
		if err != nil {
			return nil, fmt.Errorf("download %s: %w", file, err)
		}
		return content, nil
	}
	if p.SHA256 == "" {
		text, err := fetch(ctx, sumsFile)
		if err != nil {
			return nil, err
		}
		if _, err := readSums(string(text)); err != nil {
			return nil, err
		}
		return nil, fmt.Errorf("it has no sha256, which makes sure that tend always gets the same release. If you trust this one, add\n  sha256 = %q", Sum(text))
	}
	release := &Release{Dir: filepath.Join(cache, p.SHA256), fetch: fetch, sums: map[string]string{sumsFile: p.SHA256}}
	path, err := release.file(ctx, sumsFile)
	if wrong, ok := errors.AsType[wrongSum](err); ok {
		return nil, fmt.Errorf("the release %s has the sha256 %s, not that of the config. When you change version, change sha256 with it. Otherwise somebody changed the release after it was published: find out why before you use it", p.Version, wrong.got)
	}
	if err != nil {
		return nil, err
	}
	text, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	if release.sums, err = readSums(string(text)); err != nil {
		return nil, err
	}
	return release, release.open(ctx, p.Name)
}

// maxFile is more than any file of a release has.
const maxFile = 1 << 30

// defaultClient follows no redirect that others on the way could read.
var defaultClient = &http.Client{
	Timeout: 10 * time.Minute,
	CheckRedirect: func(req *http.Request, via []*http.Request) error {
		if req.URL.Scheme != "https" {
			return errors.New("it redirects to a URL without https")
		}
		if len(via) >= 10 {
			return errors.New("it redirects too often")
		}
		return nil
	},
}

// fetch downloads a file of the release that p declares.
func (r *Releases) fetch(ctx context.Context, p graph.Provider, file string) ([]byte, error) {
	in := gitHub.FindStringSubmatch(p.Source)
	if in == nil {
		dir := strings.TrimSuffix(strings.ReplaceAll(p.Source, versionMark, p.Version), "/")
		return r.get(ctx, dir+"/"+file, nil)
	}
	repo, tag := in[1], "v"+p.Version
	content, err := r.get(ctx, "https://github.com/"+repo+"/releases/download/"+tag+"/"+file, nil)
	if !errors.Is(err, errNotFound) {
		return content, err
	}
	// This is also what a private repository answers. Only GitHub's API takes a
	// token.
	if r.GitHubToken == "" {
		return nil, fmt.Errorf("%w. The release would have the tag %s. If the repository is private, set GH_TOKEN to a token that can read it", err, tag)
	}
	auth := http.Header{"Authorization": {"Bearer " + r.GitHubToken}}
	raw, err := r.get(ctx, "https://api.github.com/repos/"+repo+"/releases/tags/"+tag, auth)
	if errors.Is(err, errNotFound) {
		return nil, fmt.Errorf("%w. The repository has no release with the tag %s, or the token in GH_TOKEN or GITHUB_TOKEN cannot read it", err, tag)
	}
	if err != nil {
		return nil, err
	}
	var release struct {
		Assets []struct{ Name, URL string }
	}
	if err := json.Unmarshal(raw, &release); err != nil {
		return nil, fmt.Errorf("read GitHub's answer about the release %s: %w", tag, err)
	}
	for _, a := range release.Assets {
		if a.Name == file {
			auth.Set("Accept", "application/octet-stream")
			return r.get(ctx, a.URL, auth)
		}
	}
	return nil, fmt.Errorf("the release %s has no such file", tag)
}

var errNotFound = errors.New("404 Not Found")

func (r *Releases) get(ctx context.Context, from string, header http.Header) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, from, nil)
	if err != nil {
		return nil, err
	}
	if header != nil {
		req.Header = header.Clone()
	}
	req.Header.Set("User-Agent", "tend")
	client := r.client
	if client == nil {
		client = defaultClient
	}
	res, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		err := errors.New(res.Status)
		if res.StatusCode == http.StatusNotFound {
			err = errNotFound
		}
		return nil, fmt.Errorf("%s: %w", from, err)
	}
	content, err := io.ReadAll(io.LimitReader(res.Body, maxFile))
	if err != nil {
		return nil, fmt.Errorf("%s: %w", from, err)
	}
	return content, nil
}
