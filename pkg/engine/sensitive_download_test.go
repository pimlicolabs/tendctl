package engine

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"golang.org/x/sys/unix"
)

// Everybody can read the note of where a download came from.
func TestSensitiveDownload(t *testing.T) {
	t.Run("by its url", func(t *testing.T) { sensitiveDownload(t, "") })
	t.Run("pinned", func(t *testing.T) { sensitiveDownload(t, "sha256 = \""+digest("content")+"\"") })
}

func sensitiveDownload(t *testing.T, sum string) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { fmt.Fprint(w, "content") }))
	defer srv.Close()
	w := watch(t)
	src := "download \"x\" {\n path = \"DIR/f\"\n url = \"" + srv.URL + "/f?sig=${replace(var.s, \" \", \"-\")}\"\n " + sum + "\n OWN}"
	note := func() string {
		buf := make([]byte, 1000)
		n, err := unix.Getxattr(filepath.Join(w.dir, "f"), "user.tend.url", buf)
		if err != nil {
			t.Fatal(err)
		}
		return string(buf[:n])
	}
	w.apply("apply", src)
	if got := note(); !strings.HasPrefix(got, "hmac:") {
		t.Errorf("the note is %q", got)
	}
	if p := w.plan("again", src); !p.Done() {
		t.Errorf("not done: %+v", p)
	}
	w.vars["s"] = hunter3
	if got := actions(w.plan("another", src)); got != "download.x:update" {
		t.Errorf("another secret: %s", got)
	}
	// An older tend noted the URL in clear, and recorded none with a checksum.
	if err := unix.Setxattr(filepath.Join(w.dir, "f"), "user.tend.url", []byte(srv.URL+"/f?sig="+hunter), 0); err != nil {
		t.Fatal(err)
	}
	if sum != "" {
		w.forgetURL()
	}
	if p := w.plan("noted in clear", src); actions(p) != "download.x:update" || p.HasDrift() {
		t.Errorf("another secret, the old one noted in clear: %+v", p)
	}
	// Without the mark it is the same URL.
	w.vars = map[string]string{"s": "x", "p": hunter}
	if p := w.plan("no mark", strings.ReplaceAll(src, "var.s", "var.p")); len(p.Changes) != 0 {
		t.Errorf("without the mark: %+v", p)
	}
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
