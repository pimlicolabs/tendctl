package engine

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
)

// releases serves /1 and its mirror /1b, and /2. The config of a download from
// there takes one of these and the checksum of another.
type releases struct {
	*watched
	url     string
	file    string
	fetched int
}

func servesReleases(t *testing.T) *releases {
	r := &releases{watched: watch(t)}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		r.fetched++
		fmt.Fprint(w, strings.TrimSuffix(req.URL.Path, "b"))
	}))
	t.Cleanup(srv.Close)
	r.url, r.file = srv.URL, filepath.Join(r.dir, "f")
	return r
}

func (r *releases) config(path, sum, more string) string {
	return fmt.Sprintf("download \"x\" {\n path = \"DIR/f\"\n url = %q\n sha256 = %q\n OWN %s}", r.url+path, digest(sum), more)
}

// holds fails the test unless the file has the content and tend fetched it as
// often as this.
func (r *releases) holds(content string, fetched int) {
	r.t.Helper()
	if got, err := os.ReadFile(r.file); err != nil || string(got) != content {
		r.t.Errorf("%s: the file has %q (%v), want %q", r.what, got, err, content)
	}
	if r.fetched != fetched {
		r.t.Errorf("%s: fetched %d times, want %d", r.what, r.fetched, fetched)
	}
}

// change fails the test unless p updates the download with this diff, and
// nothing was changed outside tend.
func (r *releases) change(p *Plan, want string) {
	r.t.Helper()
	if got := actions(p); got != "download.x:update" || diffs(p.Changes[0].Diff) != want || p.HasDrift() {
		r.t.Errorf("%s: want the diff %s, got %+v, drift %+v", r.what, want, p.Changes, p.Drift)
	}
}

func (r *releases) done(src string) {
	r.t.Helper()
	if p := r.plan("after "+r.what, src); !p.Done() || p.HasDrift() {
		r.t.Errorf("%s: not done: %+v", r.what, p)
	}
}

// A new url is a change also when sha256 pins the content.
func TestDownloadFromAnotherURL(t *testing.T) {
	r := servesReleases(t)
	moved := func(from, to string) string { return "url " + r.url + from + " -> " + r.url + to }
	r.apply("the first", r.config("/1", "/1", ""))
	r.holds("/1", 1)

	// The checksum was forgotten: as on a new host, that fails.
	forgot := r.config("/2", "/1", "")
	r.change(r.plan("a forgotten checksum", forgot), moved("/1", "/2"))
	_, err := r.e.Apply(context.Background(), r.graph(forgot), nil)
	if err == nil || !strings.Contains(err.Error(), digest("/2")) || !strings.Contains(err.Error(), digest("/1")) {
		t.Errorf("a forgotten checksum: %v", err)
	}
	r.holds("/1", 2)
	r.change(r.plan("still forgotten", forgot), moved("/1", "/2"))
	r.done(r.config("/1", "/1", ""))

	mirror := r.config("/1b", "/1", "")
	r.change(r.apply("a mirror", mirror), moved("/1", "/1b"))
	r.holds("/1", 3)
	r.done(mirror)

	next := r.config("/2", "/2", "")
	r.change(r.apply("an upgrade", next), "sha256 "+digest("/1")+" -> "+digest("/2")+", "+moved("/1b", "/2"))
	r.holds("/2", 4)
	r.done(next)
}

// A file that was there before tend does not say where it came from, until it is
// adopted.
func TestDownloadAdoptsPinnedContent(t *testing.T) {
	r := servesReleases(t)
	if err := os.WriteFile(r.file, []byte("/1"), 0o600); err != nil {
		t.Fatal(err)
	}
	src := r.config("/1", "/1", "")
	r.apply("adopting", src)
	r.holds("/1", 0)
	r.done(src)
	r.change(r.plan("a forgotten checksum", r.config("/2", "/1", "")), "url "+r.url+"/1 -> "+r.url+"/2")
}

// forgetURL makes the record that of an older tend, which did not observe the
// URL of a pinned download.
func (w *watched) forgetURL() {
	w.t.Helper()
	st, err := w.e.Store.Load()
	if err != nil {
		w.t.Fatal(err)
	}
	delete(st.Resources["download.x"].Observed, "url")
	if err := w.e.Store.Save(st); err != nil {
		w.t.Fatal(err)
	}
}

func TestDownloadRecordedWithoutItsURL(t *testing.T) {
	r := servesReleases(t)
	src := r.config("/1", "/1", "")
	r.apply("the first", src)
	r.forgetURL()
	r.change(r.plan("another url", r.config("/1b", "/1", "")), "url "+r.url+"/1 -> "+r.url+"/1b")
	if p := r.apply("the same url", src); !p.Empty() || p.HasDrift() {
		t.Errorf("the same url: %+v", p)
	}
	r.holds("/1", 1)
	r.done(src)

	// The older tend took another url for no change, and recorded it.
	if err := syscall.Setxattr(r.file, "user.tend.url", []byte(r.url+"/0"), 0); err != nil {
		t.Fatal(err)
	}
	r.forgetURL()
	r.change(r.plan("a url that the older tend missed", src), "url "+r.url+"/0 -> "+r.url+"/1")
}

// Content changed by hand stays, when that is ignored, through another url,
// and is replaced once the config wants other content.
func TestDownloadKeepsIgnoredContent(t *testing.T) {
	r := servesReleases(t)
	const ignored = "lifecycle {\n ignore_changes = [\"sha256\"]\n }\n"
	r.apply("the first", r.config("/1", "/1", ignored))
	if err := os.WriteFile(r.file, []byte("by hand"), 0o600); err != nil {
		t.Fatal(err)
	}
	mirror := r.config("/1b", "/1", ignored)
	r.change(r.apply("a mirror", mirror), "url "+r.url+"/1 -> "+r.url+"/1b")
	r.holds("by hand", 1)
	r.done(mirror)
	r.apply("an upgrade", r.config("/2", "/2", ignored))
	r.holds("/2", 2)
}
