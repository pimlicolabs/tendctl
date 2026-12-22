package resources

import (
	"context"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"

	"github.com/pimlicolabs/tendctl/pkg/resource"
)

// TestDownloadCreate fetches only what is not there already: a file with
// the pinned content just gets the metadata.
func TestDownloadCreate(t *testing.T) {
	fetched := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		fetched++
		w.Write([]byte("content"))
	}))
	defer srv.Close()
	c, impl := &resource.Ctx{Context: context.Background()}, downloadImpl{}
	m := myMeta(t, "0640")
	s := &DownloadSpec{URL: srv.URL, Path: filepath.Join(t.TempDir(), "f"), SHA256: sha256Hex([]byte("content")), Mode: m.Mode, Owner: m.Owner, Group: m.Group}
	for i, there := range []string{"", "content", "other"} {
		if there != "" {
			write(t, s.Path, there, 0o600)
		}
		o, exists, err := impl.Read(c, s)
		if err != nil {
			t.Fatal(err)
		}
		var existing *downloadObserved
		if exists {
			existing = &o
		}
		d, err := impl.Create(c, s, existing)
		if err != nil {
			t.Fatal(err)
		}
		converged(t, Download, c, s)
		if want := []int{1, 1, 2}[i]; fetched != want {
			t.Fatalf("%q there: fetched %d times, want %d", there, fetched, want)
		}
		// Again: nothing there is no error.
		for range 2 {
			if err := impl.Delete(c, s, d); err != nil {
				t.Fatal(err)
			}
			gone(t, s.Path)
		}
	}
}
