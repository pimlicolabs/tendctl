package provider

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/pimlicolabs/tendctl/pkg/graph"
	"github.com/pimlicolabs/tendctl/pkg/resource"
)

// web answers requests from files by URL, and keeps what it was asked for.
type web struct {
	files map[string]string
	// private are the URLs that need the token "secret".
	private map[string]bool
	asked   []string
	// leaked is set when a URL that is not private got a token.
	leaked bool
}

func (w *web) RoundTrip(req *http.Request) (*http.Response, error) {
	url := req.URL.String()
	w.asked = append(w.asked, url)
	auth := req.Header.Get("Authorization")
	w.leaked = w.leaked || auth != "" && !w.private[url]
	text, ok := w.files[url]
	res := &http.Response{StatusCode: 200, Status: "200 OK", Header: http.Header{}, Request: req}
	if !ok || w.private[url] && auth != "Bearer secret" {
		res.StatusCode, res.Status = 404, "404 Not Found"
	}
	if to, ok := strings.CutPrefix(text, "-> "); ok {
		res.StatusCode, res.Status = 302, "302 Found"
		res.Header.Set("Location", to)
	}
	res.Body = io.NopCloser(strings.NewReader(text))
	return res, nil
}

func (w *web) releases(t *testing.T) *Releases {
	client := *defaultClient
	client.Transport = w
	return &Releases{Cache: filepath.Join(t.TempDir(), "cache"), client: &client}
}

// fakeRelease returns the files of a release of the provider fake, and the hash
// that a config has of it.
func fakeRelease(t *testing.T) (map[string]string, string) {
	t.Helper()
	schema, err := describe("fake", []*resource.Type{thing})
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(schema)
	files := map[string]string{"tend-fake-schema.json": string(raw), "tend-fake-linux-amd64": "a binary"}
	var sums strings.Builder
	for _, name := range slices.Sorted(maps.Keys(files)) {
		fmt.Fprintf(&sums, "%s  %s\n", Sum([]byte(files[name])), name)
	}
	files[sumsFile] = sums.String()
	return files, Sum([]byte(files[sumsFile]))
}

// at returns files by the URL that each has in a directory.
func at(dir string, files map[string]string) map[string]string {
	out := map[string]string{}
	for name, text := range files {
		out[dir+"/"+name] = text
	}
	return out
}

func TestDownload(t *testing.T) {
	files, sum := fakeRelease(t)
	for source, dir := range map[string]string{
		"github.com/acme/tend-fake":                                 "https://github.com/acme/tend-fake/releases/download/v0.3.0",
		"github.com/acme/tools/fake":                                "https://github.com/acme/tools/releases/download/v0.3.0",
		"https://codeberg.org/acme/x/releases/download/v{version}":  "https://codeberg.org/acme/x/releases/download/v0.3.0",
		"https://gitlab.com/acme/x/-/releases/{version}/downloads/": "https://gitlab.com/acme/x/-/releases/0.3.0/downloads",
	} {
		w := &web{files: at(dir, files)}
		r := w.releases(t)
		var log []string
		r.Log = func(line string) { log = append(log, line) }
		p := graph.Provider{Name: "fake", Source: source, Version: "0.3.0", SHA256: sum}
		types, err := r.Types(t.Context())(p)
		if err != nil || types["fake_thing"] == nil {
			t.Fatalf("%s: %v, %v", source, types, err)
		}
		if want := []string{dir + "/SHA256SUMS", dir + "/tend-fake-schema.json"}; !slices.Equal(w.asked, want) {
			t.Errorf("%s: asked for %v, want %v", source, w.asked, want)
		}
		release, err := r.Open(t.Context(), p)
		if err != nil {
			t.Fatal(err)
		}
		for range 2 {
			path, err := release.Binary(t.Context(), "linux", "amd64")
			if err != nil {
				t.Fatal(err)
			}
			if got, _ := os.ReadFile(path); string(got) != "a binary" {
				t.Errorf("%s: the binary is %q", source, got)
			}
		}
		if len(w.asked) != 3 || len(log) != 1 || log[0] != "Downloading the provider fake 0.3.0 from "+source {
			t.Errorf("%s: asked for %v, and logged %q", source, w.asked, log)
		}
		if _, err := release.Binary(t.Context(), "linux", "arm64"); !errors.Is(err, ErrNoBinary) || !strings.Contains(err.Error(), "no binary for linux/arm64") {
			t.Errorf("%s: a missing binary: %v", source, err)
		}

		// The next command has it all, and gets anew only what is damaged.
		next := &web{files: w.files}
		again := next.releases(t)
		again.Cache = r.Cache
		if err := os.WriteFile(filepath.Join(r.Cache, sum, "tend-fake-schema.json"), []byte("{"), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := again.Open(t.Context(), p); err != nil || !slices.Equal(next.asked, []string{dir + "/tend-fake-schema.json"}) {
			t.Errorf("%s: with a cache: %v, asked for %v", source, err, next.asked)
		}
	}
}

// TestDownloadSeveral: a release can hold several providers, and only the files of
// those that a config declares are downloaded.
func TestDownloadSeveral(t *testing.T) {
	files, _ := fakeRelease(t)
	for name, text := range files {
		files[strings.Replace(name, "fake", "other", 1)] = strings.ReplaceAll(text, "fake", "other")
	}
	delete(files, sumsFile)
	var sums strings.Builder
	for _, name := range slices.Sorted(maps.Keys(files)) {
		fmt.Fprintf(&sums, "%s  %s\n", Sum([]byte(files[name])), name)
	}
	files[sumsFile] = sums.String()
	const dir = "https://github.com/acme/tools/releases/download/v0.3.0/"
	w := &web{files: at(strings.TrimSuffix(dir, "/"), files)}
	r := w.releases(t)
	for _, name := range []string{"fake", "other"} {
		p := graph.Provider{Name: name, Source: "github.com/acme/tools/" + name, Version: "0.3.0", SHA256: Sum([]byte(files[sumsFile]))}
		types, err := r.Types(t.Context())(p)
		if err != nil || len(types) != 1 || types[name+"_thing"] == nil {
			t.Errorf("%s: %v, %v", name, types, err)
		}
	}
	if want := []string{dir + sumsFile, dir + "tend-fake-schema.json", dir + "tend-other-schema.json"}; !slices.Equal(w.asked, want) {
		t.Errorf("asked for %v, want %v", w.asked, want)
	}
}

func TestDownloadPrivate(t *testing.T) {
	files, sum := fakeRelease(t)
	const api = "https://api.github.com/repos/acme/tools/releases/"
	w := &web{files: map[string]string{}, private: map[string]bool{api + "tags/v0.3.0": true}}
	var assets []string
	for name, text := range files {
		assets = append(assets, fmt.Sprintf(`{"name": %q, "url": %q}`, name, api+"assets/"+name))
		w.private[api+"assets/"+name] = true
		w.files[api+"assets/"+name] = "-> https://storage.example/" + name
		w.files["https://storage.example/"+name] = text
	}
	w.files[api+"tags/v0.3.0"] = `{"assets": [` + strings.Join(assets, ",") + `]}`
	p := graph.Provider{Name: "fake", Source: "github.com/acme/tools/fake", Version: "0.3.0", SHA256: sum}
	for token, want := range map[string]string{
		"":      "The release would have the tag v0.3.0. If the repository is private, set GH_TOKEN",
		"other": "The repository has no release with the tag v0.3.0, or the token in GH_TOKEN or GITHUB_TOKEN cannot read it",
	} {
		r := w.releases(t)
		r.GitHubToken = token
		if _, err := r.Open(t.Context(), p); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("token %q: got %v, want %q", token, err, want)
		}
	}
	r := w.releases(t)
	r.GitHubToken = "secret"
	if _, err := r.Open(t.Context(), p); err != nil {
		t.Error(err)
	}
	if w.leaked {
		t.Error("the token went to where it is not for")
	}
}

func TestDownloadRefused(t *testing.T) {
	files, sum := fakeRelease(t)
	const dir = "https://github.com/acme/tend-fake/releases/download/v0.3.0"
	good := graph.Provider{Name: "fake", Source: "github.com/acme/tend-fake", Version: "0.3.0", SHA256: sum}
	with := func(change func(*graph.Provider)) graph.Provider {
		p := good
		change(&p)
		return p
	}
	changed := maps.Clone(files)
	changed["tend-fake-schema.json"] += " "
	insecure := maps.Clone(files)
	insecure[sumsFile] = "-> http://github.com/x"
	for name, c := range map[string]struct {
		p     graph.Provider
		files map[string]string
		want  string
	}{
		"no version":        {with(func(p *graph.Provider) { p.Version = "" }), files, "it has no version"},
		"no hash":           {with(func(p *graph.Provider) { p.SHA256 = "" }), files, "If you trust this one, add\n  sha256 = \"" + sum + "\""},
		"another hash":      {with(func(p *graph.Provider) { p.SHA256 = strings.Repeat("0", 64) }), files, "the release 0.3.0 has the sha256 " + sum + ", not that of the config"},
		"another file":      {good, changed, "tend-fake-schema.json has the SHA-256 "},
		"no release":        {good, nil, "download SHA256SUMS: " + dir + "/SHA256SUMS: 404 Not Found"},
		"no hashes in it":   {with(func(p *graph.Provider) { p.SHA256 = Sum([]byte("<html>")) }), map[string]string{sumsFile: "<html>"}, "a line that is no hash and file name"},
		"another provider":  {with(func(p *graph.Provider) { p.Name = "other" }), files, "the release has no provider other: its SHA256SUMS does not list tend-other-schema.json"},
		"without https":     {good, insecure, "it redirects to a URL without https"},
		"version with a v":  {with(func(p *graph.Provider) { p.Version = "v0.3.0" }), files, `the version "v0.3.0" is not one such as "0.3.0"`},
		"range":             {with(func(p *graph.Provider) { p.Version = ">= 0.3" }), files, `the version ">= 0.3" is not one`},
		"path in version":   {with(func(p *graph.Provider) { p.Version = "0.3.0/../x" }), files, "is not one such as"},
		"short hash":        {with(func(p *graph.Provider) { p.SHA256 = "abc" }), files, "64 hexadecimal digits"},
		"other host":        {with(func(p *graph.Provider) { p.Source = "gitlab.com/acme/x" }), files, `the source "gitlab.com/acme/x" is none that tend knows: use "github.com/<owner>/<repo>"`},
		"http":              {with(func(p *graph.Provider) { p.Source = "http://x.example/{version}" }), files, "is none that tend knows"},
		"name of another":   {with(func(p *graph.Provider) { p.Source = "github.com/acme/tools/other" }), files, `the source is that of the provider other: declare it as provider "other"`},
		"deep":              {with(func(p *graph.Provider) { p.Source = "github.com/a/b/c/d" }), files, "is none that tend knows"},
		"no place for it":   {with(func(p *graph.Provider) { p.Source = "https://x.example/fake" }), files, "must have {version} where the version is"},
		"query":             {with(func(p *graph.Provider) { p.Source = "https://x.example/{version}?a=b" }), files, "with nothing behind the path"},
		"password":          {with(func(p *graph.Provider) { p.Source = "https://me:hunter2@x.example/{version}" }), files, "holds a user or password"},
		"no directory":      {graph.Provider{Name: "fake", Source: "./x"}, files, "Dir does not say which"},
		"directory version": {graph.Provider{Name: "fake", Source: "./x", Dir: "/x", Version: "0.3.0"}, files, "a source that is a directory has none"},
	} {
		w := &web{files: at(dir, c.files)}
		_, err := w.releases(t).Open(t.Context(), c.p)
		if err == nil || !strings.Contains(err.Error(), c.want) || strings.Contains(err.Error(), "hunter2") {
			t.Errorf("%s: got %v, want %q", name, err, c.want)
		}
	}
	if _, err := (*Releases)(nil).Open(t.Context(), good); err == nil {
		t.Error("no releases, and no error")
	}
}

// TestDownloadOnce: a command that asks again, as each host of a fleet does,
// gets the same answer without another download.
func TestDownloadOnce(t *testing.T) {
	w := &web{}
	r := w.releases(t)
	p := graph.Provider{Name: "fake", Source: "github.com/acme/tend-fake", Version: "0.3.0"}
	for range 3 {
		if _, err := r.Open(t.Context(), p); err == nil {
			t.Error("opened what is not there")
		}
	}
	if len(w.asked) != 1 {
		t.Errorf("asked for %v", w.asked)
	}
	ctx, cancel := context.WithCancelCause(t.Context())
	cancel(errors.New("stopped by hand"))
	p.Version = "0.4.0"
	if _, err := r.Open(ctx, p); err == nil || err.Error() != "stopped by hand" {
		t.Errorf("got %v", err)
	}
}

// TestSourceOnThisMachine: a directory needs no SHA256SUMS, and an override
// stands for whatever the config declares.
func TestSourceOnThisMachine(t *testing.T) {
	files, _ := fakeRelease(t)
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "tend-fake-schema.json"), []byte(files["tend-fake-schema.json"]), 0o600); err != nil {
		t.Fatal(err)
	}
	local, err := (&Releases{}).Open(t.Context(), graph.Provider{Name: "fake", Source: "./dist", Dir: dir})
	if err != nil {
		t.Fatal(err)
	}
	r := &Releases{Overrides: map[string]*Release{"fake": local}}
	if got, err := r.Open(t.Context(), graph.Provider{Name: "fake", Source: "github.com/acme/tend-fake"}); got != local || err != nil {
		t.Errorf("got %v, %v", got, err)
	}
	if _, err := r.Open(t.Context(), graph.Provider{Name: "fake", Source: "acme"}); err == nil {
		t.Error("an override hides a wrong source")
	}
}

func TestSpeaks(t *testing.T) {
	for protocol, want := range map[int]string{
		6: "it is too old for this tend, which needs a newer release of it: it speaks protocol 6, and this tend 7 to 9",
		7: "", 8: "", 9: "",
		10: "it needs a newer tend: it speaks protocol 10, and this tend 7 to 9",
	} {
		got := ""
		if err := speaks(protocol, 7, 9); err != nil {
			got = err.Error()
		}
		if got != want {
			t.Errorf("%d: got %q, want %q", protocol, got, want)
		}
	}
	if err := speaks(5, 6, 6); err == nil || !strings.HasSuffix(err.Error(), "and this tend 6") {
		t.Errorf("got %v", err)
	}
}

// TestNewerTend: a provider takes a request with fields that it does not know, as
// one of a newer protocol has.
func TestNewerTend(t *testing.T) {
	schema, err := describe("fake", []*resource.Type{thing})
	if err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	in := `{"id": 1, "call": "hello", "data_dir": "/x", "of_protocol_99": {"a": [1]}}` + "\n"
	if err := serve(schema, []*resource.Type{thing}, strings.NewReader(in), &out); err != nil {
		t.Fatal(err)
	}
	var ans reply
	if err := json.Unmarshal(out.Bytes(), &ans); err != nil || ans.Error != "" || ans.Schema == nil {
		t.Errorf("answered %s (%v)", out.String(), err)
	}
}
