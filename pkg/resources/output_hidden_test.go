package resources

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/pimlicolabs/tendctl/pkg/resource"
)

// What a type quotes that came from outside, or has made of a setting itself, is
// not in its error when its resource holds a sensitive value.
func TestOutsideTextHidden(t *testing.T) {
	const token = "tok3n-9f8e7d"
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, _, err := w.(http.Hijacker).Hijack()
		if err != nil {
			panic(err)
		}
		conn.Write([]byte("HTTP/1.1 403 No access for " + r.URL.Path + "\r\nContent-Length: 0\r\n\r\n"))
		conn.Close()
	}))
	defer server.Close()
	fetched := func(url string) func(*resource.Ctx) error {
		return func(c *resource.Ctx) error {
			_, _, err := fetchOnce(c, &DownloadSpec{Path: filepath.Join(t.TempDir(), "f"), URL: url})
			return errors.New(strings.ReplaceAll(err.Error(), url, "URL"))
		}
	}
	for name, tc := range map[string]struct {
		fail   func(c *resource.Ctx) error
		hidden string // the error then
		shown  bool   // the other error has the token
	}{
		"supervisord's reason": {func(c *resource.Ctx) error {
			return updateError(c, "w", `error: <Fault 92: "CANT_REREAD: Format string '`+token+`' for 'program:w.command'">: file: /x`, os.ErrInvalid)
		}, "supervisord rejects its configuration: (output hidden)", true},
		"a host that is not there": {fetched("http://" + token + ".invalid/f"), "GET URL: no answer (output hidden)", true},
		"a server's words":         {fetched(server.URL + "/" + token), "GET URL: 403 Forbidden", false},
		"a URL without its login": {func(c *resource.Ctx) error {
			return errors.New(withoutLogin(c, "bot:pw@"+token+":r.git", redactGitURLs))
		}, "(sensitive)", true},
		"the kernel's source": {func(c *resource.Ctx) error {
			return (&MountSpec{Source: "nas:/x/", Path: "/mnt"}).misnamed(c, &mountInfo{Source: "nas:/" + token})
		}, `the kernel lists nas:/x/, mounted at /mnt, as (output hidden): write source = "(output hidden)"`, true},
	} {
		err := tc.fail(&resource.Ctx{Context: context.Background(), HideOutput: true})
		if err == nil || err.Error() != tc.hidden {
			t.Errorf("%s: %v\nwant %s", name, err, tc.hidden)
		}
		if err := tc.fail(&resource.Ctx{Context: context.Background()}); err == nil || strings.Contains(err.Error(), token) != tc.shown {
			t.Errorf("%s, not hidden: %v", name, err)
		}
	}
}
