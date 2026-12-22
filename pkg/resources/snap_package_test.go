package resources

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/pimlicolabs/tendctl/pkg/resource"
	"github.com/pimlicolabs/tendctl/pkg/state"
)

func decodeSnap(raw string) (*SnapPackageSpec, error) {
	spec, err := SnapPackage.Decode(json.RawMessage(raw))
	if err != nil {
		return nil, err
	}
	return spec.(*SnapPackageSpec), nil
}

func TestSnapPackageSpecNormalize(t *testing.T) {
	for _, raw := range []string{
		`{"name":"certbot"}`,
		`{"name":"hello-world"}`,
		`{"name":"go"}`,
		`{"name":"1password"}`,
		`{"name":"` + strings.Repeat("a", 40) + `"}`,
		`{"name":"xy","channel":"latest/stable"}`,
		`{"name":"xy","channel":"1.35/stable"}`,
		`{"name":"xy","channel":"24/edge"}`,
		`{"name":"xy","channel":"latest/edge/fix-1"}`,
		`{"name":"xy","channel":"latest/candidate"}`,
		`{"name":"xy","channel":"latest/beta"}`,
		`{"name":"xy","revision":28,"hold":true}`,
		`{"name":"xy","hold":true}`,
		`{"name":"xy","classic":true}`,
		`{"name":"xy","options":{"ports.http":"8080","mode":"a","a-b.c1":"{\"x\": [1, 2]}","empty":""}}`,
		`{"name":"xy","options":{"ab":"1","a":"2"}}`,
		`{"name":"xy","options":{"k":"\"null\""}}`,
	} {
		if _, err := decodeSnap(raw); err != nil {
			t.Errorf("%s: %v", raw, err)
		}
	}
	for _, tc := range []struct{ raw, want string }{
		{`{"name":""}`, `name "" must be a snap name`},
		{`{"name":"Hello"}`, `name "Hello" must be a snap name: lowercase letters, digits and single hyphens, with a letter, 2 to 40 characters`},
		// snapd: "invalid snap name" under 2 characters.
		{`{"name":"a"}`, `name "a" must be a snap name`},
		{`{"name":"a_1"}`, `name "a_1" must be a snap name`},
		{`{"name":"-x"}`, `name "-x" must be a snap name`},
		{`{"name":"x-"}`, `name "x-" must be a snap name`},
		{`{"name":"a--b"}`, `name "a--b" must be a snap name`},
		{`{"name":"123"}`, `name "123" must be a snap name`},
		{`{"name":"a b"}`, `name "a b" must be a snap name`},
		{`{"name":"` + strings.Repeat("a", 41) + `"}`, `must be a snap name`},
		{`{"name":"foo_1"}`, `name "foo_1" has an instance key: parallel instances are not supported`},
		{`{"name":"foo_bar"}`, `has an instance key`},
		{`{"name":"_foo"}`, `name "_foo" must be a snap name`},
		{`{"name":"system"}`, `"system" is snapd's own settings, not a snap`},
		{`{"name":"xy","channel":"stable"}`, `channel "stable" must be track/risk[/branch], such as "latest/stable": snapd reads a channel without a track as the snap's default track, which is not always latest`},
		{`{"name":"xy","channel":"edge"}`, `channel "edge" must be track/risk`},
		{`{"name":"xy","channel":"stable/edge"}`, `channel "stable/edge" must be track/risk`},
		{`{"name":"xy","channel":"latest/"}`, `channel "latest/" must be track/risk`},
		{`{"name":"xy","channel":"/stable"}`, `channel "/stable" must be track/risk`},
		{`{"name":"xy","channel":"latest/stable/"}`, `channel "latest/stable/" must be track/risk`},
		{`{"name":"xy","channel":"a/b/c/d"}`, `channel "a/b/c/d" must be track/risk`},
		{`{"name":"xy","channel":"latest/stable/a/b"}`, `must be track/risk`},
		{`{"name":"xy","channel":"latest/nightly"}`, `channel "latest/nightly" must be track/risk`},
		{`{"name":"xy","channel":"latest /stable"}`, `must be track/risk`},
		{`{"name":"xy","revision":-1,"hold":true}`, `revision -1 must be a revision number, as snap list shows it under Rev`},
		{`{"name":"xy","revision":28}`, `revision needs hold = true, or snapd refreshes it to its channel's revision`},
		{`{"name":"xy","options":{"Upper":"1"}}`, `options: "Upper" must be an option name`},
		{`{"name":"xy","options":{"a..b":"1"}}`, `options: "a..b" must be an option name`},
		{`{"name":"xy","options":{".a":"1"}}`, `options: ".a" must be an option name`},
		{`{"name":"xy","options":{"a.1":"1"}}`, `options: "a.1" must be an option name`},
		{`{"name":"xy","options":{"a!":"1"}}`, `options: "a!" must be an option name`},
		{`{"name":"xy","options":{"":"1"}}`, `options: "" must be an option name`},
		{`{"name":"xy","options":{"a":"1","a.b":"2"}}`, `options: "a.b" is inside "a": set one of them`},
		{`{"name":"xy","options":{"a.b.c":"1","a":"2"}}`, `options: "a.b.c" is inside "a"`},
		{`{"name":"xy","options":{"k":"null"}}`, `options["k"]: null unsets an option; leave the key out`},
		{`{"name":"xy","options":{"k":" null "}}`, `options["k"]: null unsets an option`},
	} {
		_, err := decodeSnap(tc.raw)
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: err = %v, want %q", tc.raw, err, tc.want)
		}
	}
}

// helloWorldBody is snapd 2.78's answer to GET /v2/snaps/hello-world, held
// indefinitely, without the long fields.
const helloWorldBody = `{"type":"sync","status-code":200,"status":"OK","result":{"id":"buPKUD3TKqCOgLEjjHx5kSiCpIs5cMuQ","title":"hello-world","summary":"The 'hello-world' of snaps","install-date":"2026-12-02T23:50:58.520983746Z","name":"hello-world","publisher":{"id":"canonical","username":"canonical","display-name":"Canonical","validation":"verified"},"developer":"canonical","status":"active","type":"app","base":"core","version":"6.4","channel":"latest/candidate","tracking-channel":"latest/candidate","ignore-validation":false,"revision":"29","confinement":"strict","grade":"stable","private":false,"devmode":false,"jailmode":false,"apps":[{"snap":"hello-world","name":"hello-world"}],"mounted-from":"/var/lib/snapd/snaps/hello-world_29.snap","hold":"2319-03-31T07:20:07.456917813Z"}}`

func TestParseSnapInfo(t *testing.T) {
	hold := time.Date(2319, 3, 31, 7, 20, 7, 456917813, time.UTC)
	for _, tc := range []struct {
		name, body string
		info       snapInfo
		exists     bool
		err        string
	}{
		{"held", helloWorldBody, snapInfo{TrackingChannel: "latest/candidate", Revision: "29", Hold: &hold}, true, ""},
		{"default track, not held",
			`{"type":"sync","status-code":200,"status":"OK","result":{"name":"node","status":"active","channel":"24/stable","tracking-channel":"24/stable","revision":"10425","confinement":"classic"}}`,
			snapInfo{TrackingChannel: "24/stable", Revision: "10425"}, true, ""},
		{"branch",
			`{"type":"sync","status-code":200,"result":{"name":"xy","tracking-channel":"latest/stable/fix-1","revision":"7","hold":null}}`,
			snapInfo{TrackingChannel: "latest/stable/fix-1", Revision: "7"}, true, ""},
		{"local",
			`{"type":"sync","status-code":200,"result":{"name":"xy","revision":"x1"}}`,
			snapInfo{Revision: "x1"}, true, ""},
		{"not installed",
			`{"type":"error","status-code":404,"status":"Not Found","result":{"message":"snap not installed","kind":"snap-not-found","value":"hello-world"}}`,
			snapInfo{}, false, ""},
		{"bad request",
			`{"type":"error","status-code":400,"status":"Bad Request","result":{"message":"invalid snap name: \"Hello\""}}`,
			snapInfo{}, false, `snapd: invalid snap name: "Hello"`},
		{"no message",
			`{"type":"error","status-code":500,"status":"Internal Server Error","result":{}}`,
			snapInfo{}, false, `snapd: error 500: {}`},
		{"not json", `<html>`, snapInfo{}, false, `snapd: cannot read its response`},
	} {
		info, exists, err := parseSnapInfo([]byte(tc.body))
		if tc.err != "" {
			if err == nil || !strings.Contains(err.Error(), tc.err) {
				t.Errorf("%s: err = %v, want %q", tc.name, err, tc.err)
			}
			continue
		}
		if err != nil || exists != tc.exists || !reflect.DeepEqual(info, tc.info) {
			t.Errorf("%s: got %+v %v %v, want %+v %v", tc.name, info, exists, err, tc.info, tc.exists)
		}
	}
}

func TestSnapHeld(t *testing.T) {
	now := time.Date(2026, 12, 21, 12, 0, 0, 0, time.UTC)
	forever := time.Date(2319, 3, 31, 7, 20, 7, 0, time.UTC)
	past, future := now.Add(-time.Hour), now.Add(24*time.Hour)
	for _, tc := range []struct {
		hold *time.Time
		want bool
	}{{nil, false}, {&forever, true}, {&past, false}, {&now, false}, {&future, true}} {
		if got := snapHeld(tc.hold, now); got != tc.want {
			t.Errorf("hold %v: got %v", tc.hold, got)
		}
	}
}

func TestSnapOptionValue(t *testing.T) {
	conf, err := snapDecode(json.RawMessage(`{"ports":{"http":8080,"tls":{}},"mode":"a","rate":1.50,"on":true,"list":[1,"b"],"ports-x":null}`))
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		key, want string
		found     bool
	}{
		{"ports.http", "8080", true},
		{"ports", `{"http":8080,"tls":{}}`, true},
		{"ports.tls", "{}", true},
		{"ports.tls.x", "", false},
		{"ports.https", "", false},
		{"mode", "a", true},
		{"mode.x", "", false},
		{"rate", "1.50", true},
		{"on", "true", true},
		{"list", `[1,"b"]`, true},
		{"missing", "", false},
	} {
		v, ok := snapOptionValue(conf, tc.key)
		if ok != tc.found || (ok && snapRender(v) != tc.want) {
			t.Errorf("%s: got %v %v, want %q %v", tc.key, v, ok, tc.want, tc.found)
		}
	}
	// A snap without configuration has {}.
	for _, doc := range []string{`{}`, ``} {
		got, err := snapObservedOptions(json.RawMessage(doc), []string{"a", "a.b"})
		if err != nil || len(got) != 0 {
			t.Errorf("%q: %v %v", doc, got, err)
		}
	}
	got, err := snapObservedOptions(json.RawMessage(`{"a":{"b":"x"},"c":"8080"}`), []string{"a.b", "c", "d"})
	if err != nil || !reflect.DeepEqual(got, map[string]string{"a.b": "x", "c": `"8080"`}) {
		t.Errorf("got %v %v", got, err)
	}
}

// TestSnapCanonical: what the spec writes reads back the same once snap set
// stored it, whatever spelling of a JSON value it used.
func TestSnapCanonical(t *testing.T) {
	for _, tc := range []struct {
		spec, stored, want string // stored: the JSON snapd keeps
	}{
		{"ok", `"ok"`, "ok"},
		{`"ok"`, `"ok"`, "ok"},
		{"8080", `8080`, "8080"},
		{" 8080 ", `8080`, "8080"},
		{`"8080"`, `"8080"`, `"8080"`},
		{"1.50", `1.50`, "1.50"},
		{"true", `true`, "true"},
		{`"true"`, `"true"`, `"true"`},
		{`{"x": [1, 2]}`, `{"x":[1,2]}`, `{"x":[1,2]}`},
		{`{"b": 1, "a": "<x>"}`, `{"a":"<x>","b":1}`, `{"a":"<x>","b":1}`},
		{"", `""`, ""},
		{`""`, `""`, ""},
		{"8080 x", `"8080 x"`, "8080 x"},
		{"a=b", `"a=b"`, "a=b"},
		{`"null"`, `"null"`, `"null"`},
		// snapd drops the null members of objects, also of nested ones, but
		// not in arrays.
		{`{"a": null, "b": 1}`, `{"b":1}`, `{"b":1}`},
		{`{"a": null}`, `{}`, `{}`},
		{`{"x": {"y": null, "z": 1}, "w": {"v": null}}`, `{"w":{},"x":{"z":1}}`, `{"w":{},"x":{"z":1}}`},
		{`[{"a": null}, null]`, `[{"a":null},null]`, `[{"a":null},null]`},
		{`{"x": [{"a": null}], "n": null}`, `{"x":[{"a":null}]}`, `{"x":[{"a":null}]}`},
		{"[1, 2", `"[1, 2"`, "[1, 2"},
	} {
		if got := snapCanonical(tc.spec); got != tc.want {
			t.Errorf("canonical(%q) = %q, want %q", tc.spec, got, tc.want)
		}
		v, err := snapDecode(json.RawMessage(tc.stored))
		if err != nil {
			t.Fatal(err)
		}
		if got := snapRender(v); got != tc.want {
			t.Errorf("render(%s) = %q, want %q", tc.stored, got, tc.want)
		}
	}
}

func TestSnapRestoreOptions(t *testing.T) {
	orig := json.RawMessage(`{"ports":{"http":80},"mode":"a","rate":1.50}`)
	now := json.RawMessage(`{"ports":{"http":8080},"mode":"b","rate":1.50,"added":"x"}`)
	got, err := snapRestoreOptions(orig, now, []string{"rate", "mode", "ports.http", "added", "gone"})
	want := []string{`added=null`, `mode="a"`, `ports.http=80`}
	if err != nil || !reflect.DeepEqual(got, want) {
		t.Errorf("got %q %v, want %q", got, err, want)
	}
	// Gone since: put back. Unchanged: nothing.
	got, err = snapRestoreOptions(orig, json.RawMessage(`{"rate":1.50}`), []string{"mode", "rate"})
	if err != nil || !reflect.DeepEqual(got, []string{`mode="a"`}) {
		t.Errorf("got %q %v", got, err)
	}
	// Nothing at adoption, a nested option since.
	got, err = snapRestoreOptions(json.RawMessage(`{}`), json.RawMessage(`{"a":{"b":true}}`), []string{"a.b"})
	if err != nil || !reflect.DeepEqual(got, []string{"a.b=null"}) {
		t.Errorf("got %q %v", got, err)
	}
	// After the unset, the parent stays {}: nothing more to do.
	got, err = snapRestoreOptions(json.RawMessage(`{}`), json.RawMessage(`{"a":{}}`), []string{"a.b"})
	if err != nil || got != nil {
		t.Errorf("got %q %v", got, err)
	}
	// Numbers compare as written, objects whatever their order.
	got, err = snapRestoreOptions(json.RawMessage(`{"r":1.5,"o":{"a":1,"b":2}}`), json.RawMessage(`{"r":1.50,"o":{"b":2,"a":1}}`), []string{"r", "o"})
	if err != nil || !reflect.DeepEqual(got, []string{"r=1.5"}) {
		t.Errorf("got %q %v", got, err)
	}
	// No data recorded counts as {}.
	got, err = snapRestoreOptions(nil, json.RawMessage(`{"k":"v"}`), []string{"k"})
	if err != nil || !reflect.DeepEqual(got, []string{"k=null"}) {
		t.Errorf("got %q %v", got, err)
	}
}

func TestSnapBusy(t *testing.T) {
	for _, tc := range []struct{ out, want string }{
		{`error: snap "hello-world" has "install-snap" change in progress`, `snap "hello-world" has "install-snap" change in progress`},
		{`error: snap "certbot" has "refresh-snap" change in progress`, `snap "certbot" has "refresh-snap" change in progress`},
		{"error: cannot install \"certbot\": snap \"core24\" has \"auto-refresh\"\n       change in progress", `snap "core24" has "auto-refresh" change in progress`},
		{`error: snap "x" has changes in progress`, `snap "x" has changes in progress`},
		// snapd 2.68 on Debian 13, going into standby as the request came.
		{"error: cannot install \"this-snap-does-not-exist\": Post\n       \"https://api.snapcraft.io/v2/snaps/refresh\": context canceled\n",
			`snapd stopped while it served the command: cannot install "this-snap-does-not-exist": Post "https://api.snapcraft.io/v2/snaps/refresh": context canceled`},
		{`error: snap "this-snap-does-not-exist" not found`, ""},
		{`error: too early for operation, device not yet seeded or device model not acknowledged`, ""},
		{"error: snap \"hello-world\" revision 99999 not available (see 'snap info\n       hello-world')", ""},
		{`error: cannot install "x": Post "https://api.snapcraft.io/v2/snaps/refresh": context deadline exceeded`, ""},
		{"", ""},
	} {
		if got := snapBusy(tc.out); got != tc.want {
			t.Errorf("%q: got %q, want %q", tc.out, got, tc.want)
		}
	}
}

func TestSnapArgs(t *testing.T) {
	full := &SnapPackageSpec{Name: "xy", Channel: "latest/edge", Classic: true, Revision: 28, Hold: true}
	bare := &SnapPackageSpec{Name: "xy"}
	for _, tc := range []struct {
		got, want []string
	}{
		{snapInstallArgs(full), []string{"install", "--classic", "--channel=latest/edge", "--revision=28", "xy"}},
		{snapInstallArgs(bare), []string{"install", "xy"}},
		{snapRefreshArgs(full), []string{"refresh", "--classic", "--channel=latest/edge", "--revision=28", "xy"}},
		{snapRefreshArgs(&SnapPackageSpec{Name: "xy", Channel: "1.35/stable"}), []string{"refresh", "--channel=1.35/stable", "xy"}},
		{snapHoldArgs("xy", true), []string{"refresh", "--hold", "xy"}},
		{snapHoldArgs("xy", false), []string{"refresh", "--unhold", "xy"}},
		// Options as written, those that differ, sorted.
		{snapSetArgs(map[string]string{"b": "8080", "a": "ok", "c": `{"x": 1}`}, nil), []string{"a=ok", "b=8080", `c={"x": 1}`}},
		{snapSetArgs(map[string]string{"b": "8080", "a": "ok", "c": `{"x": 1}`}, map[string]string{"a": "ok", "b": "80", "c": `{"x":1}`}), []string{"b=8080"}},
		{snapSetArgs(map[string]string{"a": `"8080"`}, map[string]string{"a": "8080"}), []string{`a="8080"`}},
		{snapSetArgs(nil, map[string]string{"a": "x"}), nil},
	} {
		if !reflect.DeepEqual(tc.got, tc.want) {
			t.Errorf("got %q, want %q", tc.got, tc.want)
		}
	}

	// Removal of an adopted snap: back to the channel, and to the revision
	// only when it was held, also when it is at it still (a refresh to the
	// channel alone would take the channel's revision); nothing when the
	// spec managed neither, or they are as they were.
	held := snapData{Channel: "latest/candidate", Revision: "27", Hold: true}
	free := snapData{Channel: "latest/candidate", Revision: "27"}
	moved := snapInfo{TrackingChannel: "latest/edge", Revision: "29"}
	for _, tc := range []struct {
		s    *SnapPackageSpec
		d    snapData
		now  snapInfo
		want []string
	}{
		{&SnapPackageSpec{Name: "xy", Channel: "latest/edge"}, held, moved, []string{"refresh", "--channel=latest/candidate", "--revision=27", "xy"}},
		{&SnapPackageSpec{Name: "xy", Channel: "latest/edge"}, free, moved, []string{"refresh", "--channel=latest/candidate", "xy"}},
		{&SnapPackageSpec{Name: "xy", Channel: "latest/edge", Classic: true}, held, snapInfo{TrackingChannel: "latest/edge", Revision: "27"}, []string{"refresh", "--classic", "--channel=latest/candidate", "--revision=27", "xy"}},
		{&SnapPackageSpec{Name: "xy", Revision: 29, Hold: true}, free, snapInfo{TrackingChannel: "latest/candidate", Revision: "29"}, []string{"refresh", "--channel=latest/candidate", "xy"}},
		{&SnapPackageSpec{Name: "xy", Revision: 29, Hold: true}, held, snapInfo{TrackingChannel: "latest/candidate", Revision: "29"}, []string{"refresh", "--channel=latest/candidate", "--revision=27", "xy"}},
		{&SnapPackageSpec{Name: "xy"}, held, moved, nil},
		{&SnapPackageSpec{Name: "xy", Channel: "latest/edge"}, held, snapInfo{TrackingChannel: "latest/candidate", Revision: "29"}, nil},
		{&SnapPackageSpec{Name: "xy", Revision: 27, Hold: true}, held, snapInfo{TrackingChannel: "latest/edge", Revision: "27"}, nil},
		{&SnapPackageSpec{Name: "xy", Channel: "latest/stable"}, snapData{Revision: "x1"}, snapInfo{TrackingChannel: "latest/stable", Revision: "x1"}, []string{"refresh", "xy"}},
	} {
		if got := snapRestoreRefresh(tc.s, tc.d, tc.now); !reflect.DeepEqual(got, tc.want) {
			t.Errorf("%+v %+v %+v: got %q, want %q", tc.s, tc.d, tc.now, got, tc.want)
		}
	}
}

// fakeSnapd serves snapd's API on a socket in a temporary directory. The
// response body of a path is the file f.file(path), which the test, or a
// fake snap command that changes the snap, may write; a path without one
// answers snap-not-found. snapBlobDir is another temporary directory.
type fakeSnapd struct {
	t   *testing.T
	dir string
}

// file is where the body of path is: the path with "_" for "/", in f.dir.
func (f *fakeSnapd) file(path string) string {
	return filepath.Join(f.dir, strings.ReplaceAll(strings.Trim(path, "/"), "/", "_"))
}

func (f *fakeSnapd) set(path, body string) {
	f.t.Helper()
	if err := os.WriteFile(f.file(path), []byte(body), 0o644); err != nil {
		f.t.Fatal(err)
	}
}

func newFakeSnapd(t *testing.T) *fakeSnapd {
	t.Helper()
	dir := t.TempDir()
	sock := filepath.Join(dir, "snapd.socket")
	f := &fakeSnapd{t: t, dir: t.TempDir()}
	l, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := os.ReadFile(f.file(r.URL.Path))
		if err != nil {
			w.WriteHeader(http.StatusNotFound)
			body = []byte(`{"type":"error","status-code":404,"status":"Not Found","result":{"message":"snap not installed","kind":"snap-not-found","value":"x"}}`)
		}
		w.Write(body)
	}))
	srv.Listener = l
	srv.Start()
	t.Cleanup(srv.Close)
	fakeSnapdPaths(t, sock, filepath.Join(dir, "snaps"))
	return f
}

func fakeSnapdPaths(t *testing.T, sock, blobs string) {
	oldSock, oldBlobs := snapdSocket, snapBlobDir
	snapdSocket, snapBlobDir = sock, blobs
	t.Cleanup(func() { snapdSocket, snapBlobDir = oldSock, oldBlobs })
}

// fakeSnapCLI puts a snap command on PATH that logs its arguments and runs
// body, and returns the log.
func fakeSnapCLI(t *testing.T, body string) string {
	t.Helper()
	dir := t.TempDir()
	log := fakeTool(t, dir, "snap", body)
	onPath(t, dir)
	return log
}

func snapCtx(logs *[]string) *resource.Ctx {
	return busyCtx(context.Background(), logs)
}

func snapSpec(t *testing.T, raw string) *SnapPackageSpec {
	t.Helper()
	s, err := decodeSnap(raw)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func readArgs(t *testing.T, log string) []string {
	t.Helper()
	if _, err := os.Stat(log); os.IsNotExist(err) {
		return nil
	}
	return readLines(t, log)
}

func TestSnapPackageRead(t *testing.T) {
	// No socket: absent, and nothing runs.
	fakeSnapdPaths(t, filepath.Join(t.TempDir(), "snapd.socket"), t.TempDir())
	var logs []string
	s := snapSpec(t, `{"name":"hello-world","channel":"latest/edge"}`)
	if _, ok, err := SnapPackage.Read(snapCtx(&logs), s); ok || err != nil {
		t.Fatalf("no socket: %v %v", ok, err)
	}

	// A socket file nobody listens on, as a stopped snapd.socket leaves it.
	stale := filepath.Join(t.TempDir(), "snapd.socket")
	l, err := net.ListenUnix("unix", &net.UnixAddr{Name: stale, Net: "unix"})
	if err != nil {
		t.Fatal(err)
	}
	l.SetUnlinkOnClose(false)
	l.Close()
	fakeSnapdPaths(t, stale, t.TempDir())
	if _, ok, err := SnapPackage.Read(snapCtx(&logs), s); ok || err != nil {
		t.Fatalf("stale socket: %v %v", ok, err)
	}
	if up, err := snapdUp(); up || err != nil {
		t.Fatalf("stale socket: up %v %v", up, err)
	}

	f := newFakeSnapd(t)
	if _, ok, err := SnapPackage.Read(snapCtx(&logs), s); ok || err != nil {
		t.Fatalf("not installed: %v %v", ok, err)
	}
	f.set("/v2/snaps/hello-world", helloWorldBody)
	f.set("/v2/snaps/hello-world/conf", `{"type":"sync","status-code":200,"status":"OK","result":{"ports":{"http":8080},"mode":"a"}}`)
	for _, tc := range []struct {
		spec string
		want map[string]any
	}{
		{`{"name":"hello-world"}`, map[string]any{"hold": true}},
		{`{"name":"hello-world","channel":"latest/edge"}`, map[string]any{"channel": "latest/candidate", "hold": true}},
		{`{"name":"hello-world","revision":28,"hold":true}`, map[string]any{"revision": "29", "hold": true}},
		{`{"name":"hello-world","options":{"ports.http":"80","mode":"a","gone":"x"}}`,
			map[string]any{"hold": true, "options": map[string]any{"ports.http": "8080", "mode": "a"}}},
	} {
		got, ok, err := SnapPackage.Read(snapCtx(&logs), snapSpec(t, tc.spec))
		if err != nil || !ok || !reflect.DeepEqual(got, tc.want) {
			t.Errorf("%s: got %v %v %v, want %v", tc.spec, got, ok, err, tc.want)
		}
	}
	// Desired needs no snapd.
	got, err := SnapPackage.Desired(snapCtx(&logs), snapSpec(t, `{"name":"hello-world","channel":"latest/edge","revision":28,"hold":true,"options":{"ports.http":"80","mode":"\"a\""}}`))
	want := map[string]any{"channel": "latest/edge", "revision": "28", "hold": true, "options": map[string]any{"ports.http": "80", "mode": "a"}}
	if err != nil || !reflect.DeepEqual(got, want) {
		t.Errorf("desired: %v %v", got, err)
	}

	// An error from snapd fails the read.
	f.set("/v2/snaps/hello-world", `{"type":"error","status-code":500,"status":"Internal Server Error","result":{"message":"cannot read state"}}`)
	if _, _, err := SnapPackage.Read(snapCtx(&logs), s); err == nil || !strings.Contains(err.Error(), "snapd: cannot read state") {
		t.Fatalf("err = %v", err)
	}
	if len(logs) != 0 {
		t.Fatalf("logs: %q", logs)
	}
}

func TestSnapPackageCreate(t *testing.T) {
	shortBusyInterval(t, time.Millisecond)
	f := newFakeSnapd(t)

	// Installed, then held and configured; the first install meets a change
	// in progress and waits.
	log := fakeSnapCLI(t, `case "$1" in install) [ "$n" = 2 ] && { echo 'error: snap "xy" has "auto-refresh" change in progress' >&2; exit 10; } ;; esac; exit 0`)
	var logs []string
	s := snapSpec(t, `{"name":"xy","channel":"latest/edge","classic":true,"revision":28,"hold":true,"options":{"b":"8080","a":"ok"}}`)
	d, own, err := SnapPackage.Create(snapCtx(&logs), s)
	if err != nil || own != state.Owned || string(d) != "{}" {
		t.Fatalf("create: %s %s %v", d, own, err)
	}
	want := []string{
		"wait system seed.loaded",
		"install --classic --channel=latest/edge --revision=28 xy",
		"install --classic --channel=latest/edge --revision=28 xy",
		"refresh --hold xy",
		"set xy a=ok b=8080",
	}
	if got := readArgs(t, log); !reflect.DeepEqual(got, want) {
		t.Fatalf("commands: %q", got)
	}
	wantLogs := []string{
		"snap install --classic --channel=latest/edge --revision=28 xy",
		`waiting: snap "xy" has "auto-refresh" change in progress`,
		"snap refresh --hold xy",
		"snap set xy a=ok b=8080",
	}
	if !reflect.DeepEqual(logs, wantLogs) {
		t.Fatalf("logs: %q", logs)
	}

	// A configure hook that fails: the snap goes again, with its data.
	log = fakeSnapCLI(t, `[ "$1" = set ] && { echo 'error: cannot perform the following tasks: - Run configure hook of "xy" snap (invalid)' >&2; exit 1; }; exit 0`)
	s = snapSpec(t, `{"name":"xy","options":{"a":"bad"}}`)
	if _, _, err := SnapPackage.Create(snapCtx(&logs), s); err == nil || !strings.Contains(err.Error(), "Run configure hook") {
		t.Fatalf("err = %v", err)
	}
	if got := readArgs(t, log); !reflect.DeepEqual(got, []string{"wait system seed.loaded", "install xy", "set xy a=bad", "remove --purge xy"}) {
		t.Fatalf("commands: %q", got)
	}

	// Adopted: the state before is recorded whatever the spec manages,
	// then converged.
	conf := `{"a":"y","n":{"m":1.50}}`
	f.set("/v2/snaps/xy", strings.ReplaceAll(helloWorldBody, `"hello-world"`, `"xy"`))
	f.set("/v2/snaps/xy/conf", `{"type":"sync","status-code":200,"result":`+conf+`}`)
	log = fakeSnapCLI(t, "exit 0")
	s = snapSpec(t, `{"name":"xy","channel":"latest/edge","options":{"a":"x"}}`)
	d, own, err = SnapPackage.Create(snapCtx(&logs), s)
	if err != nil || own != state.Adopted {
		t.Fatalf("adopt: %s %v", own, err)
	}
	var data snapData
	if err := json.Unmarshal(d, &data); err != nil {
		t.Fatal(err)
	}
	if data.Channel != "latest/candidate" || data.Revision != "29" || !data.Hold || string(data.Options) != conf {
		t.Fatalf("data: %+v %s", data, data.Options)
	}
	want = []string{"wait system seed.loaded", "refresh --channel=latest/edge xy", "refresh --unhold xy", "set xy a=x"}
	if got := readArgs(t, log); !reflect.DeepEqual(got, want) {
		t.Fatalf("commands: %q", got)
	}

	// An adoption that fails at its last step puts back what the steps
	// before changed: the channel, at the revision it was held at, and the
	// hold. The fake snap moves the fake snapd's snap as snapd would.
	installed := strings.ReplaceAll(helloWorldBody, `"hello-world"`, `"xy"`)
	edgeHeld := strings.Replace(installed, `"tracking-channel":"latest/candidate"`, `"tracking-channel":"latest/edge"`, 1)
	edge := strings.Replace(edgeHeld, `"hold":"2319-03-31T07:20:07.456917813Z"`, `"hold":null`, 1)
	bodies := t.TempDir()
	for name, body := range map[string]string{"edge-held": edgeHeld, "edge": edge} {
		if err := os.WriteFile(filepath.Join(bodies, name), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	f.set("/v2/snaps/xy", installed)
	snap := f.file("/v2/snaps/xy")
	log = fakeSnapCLI(t, `case "$*" in
"refresh --channel=latest/edge xy") cp '`+filepath.Join(bodies, "edge-held")+`' '`+snap+`' ;;
"refresh --unhold xy") cp '`+filepath.Join(bodies, "edge")+`' '`+snap+`' ;;
"set xy a=x") echo 'error: snap "xy" has no "configure" hook' >&2; exit 1 ;;
esac
exit 0`)
	if d, _, err := SnapPackage.Create(snapCtx(&logs), s); err == nil || !strings.Contains(err.Error(), `has no "configure" hook`) || d != nil {
		t.Fatalf("failed adoption: %s %v", d, err)
	}
	want = []string{"wait system seed.loaded", "refresh --channel=latest/edge xy", "refresh --unhold xy", "set xy a=x",
		"refresh --channel=latest/candidate --revision=29 xy", "refresh --hold xy"}
	if got := readArgs(t, log); !reflect.DeepEqual(got, want) {
		t.Fatalf("commands: %q", got)
	}
}

func TestSnapPackageUpdate(t *testing.T) {
	f := newFakeSnapd(t)
	installed := strings.ReplaceAll(helloWorldBody, `"hello-world"`, `"xy"`)
	f.set("/v2/snaps/xy", installed)
	f.set("/v2/snaps/xy/conf", `{"type":"sync","status-code":200,"result":{}}`)
	var logs []string
	// The spec held the snap without a channel; this one adds a channel and
	// an option.
	s := snapSpec(t, `{"name":"xy","channel":"latest/edge","hold":true,"options":{"greeting":"hi"}}`)

	log := fakeSnapCLI(t, "exit 0")
	if err := SnapPackage.Update(snapCtx(&logs), s, json.RawMessage(`{}`), nil); err != nil {
		t.Fatal(err)
	}
	if got := readArgs(t, log); !reflect.DeepEqual(got, []string{"wait system seed.loaded", "refresh --channel=latest/edge xy", "set xy greeting=hi"}) {
		t.Fatalf("commands: %q", got)
	}

	// An update that fails at its last step puts back the channel the step
	// before changed, at the revision the snap was held at: the record
	// keeps the earlier spec, which does not manage the channel, so neither
	// a plan nor removal would put it back. The fake snap moves the fake
	// snapd's snap as snapd would.
	edge := filepath.Join(t.TempDir(), "edge")
	if err := os.WriteFile(edge, []byte(strings.Replace(installed, `"tracking-channel":"latest/candidate"`, `"tracking-channel":"latest/edge"`, 1)), 0o644); err != nil {
		t.Fatal(err)
	}
	snap := f.file("/v2/snaps/xy")
	log = fakeSnapCLI(t, `case "$*" in
"refresh --channel=latest/edge xy") cp '`+edge+`' '`+snap+`' ;;
"set xy greeting=hi") echo 'error: snap "xy" has no "configure" hook' >&2; exit 1 ;;
esac
exit 0`)
	if err := SnapPackage.Update(snapCtx(&logs), s, json.RawMessage(`{}`), nil); err == nil || !strings.Contains(err.Error(), `has no "configure" hook`) {
		t.Fatalf("err = %v", err)
	}
	want := []string{"wait system seed.loaded", "refresh --channel=latest/edge xy", "set xy greeting=hi", "refresh --channel=latest/candidate --revision=29 xy"}
	if got := readArgs(t, log); !reflect.DeepEqual(got, want) {
		t.Fatalf("commands: %q", got)
	}
}

func TestSnapPackageNeedsSnapd(t *testing.T) {
	fakeSnapdPaths(t, filepath.Join(t.TempDir(), "snapd.socket"), t.TempDir())
	s := snapSpec(t, `{"name":"xy"}`)
	var logs []string

	t.Setenv("PATH", t.TempDir())
	if _, _, err := SnapPackage.Create(snapCtx(&logs), s); err == nil || err.Error() != "snapd is not installed: install it first, with an apt_package or dnf_package in depends_on" {
		t.Fatalf("err = %v", err)
	}
	log := fakeSnapCLI(t, "exit 0")
	if _, _, err := SnapPackage.Create(snapCtx(&logs), s); err == nil || err.Error() != "snapd is not running: start snapd.socket first, with a systemd_service in depends_on" {
		t.Fatalf("err = %v", err)
	}
	if err := SnapPackage.Update(snapCtx(&logs), s, nil, nil); err == nil || !strings.Contains(err.Error(), "disappeared") {
		t.Fatalf("err = %v", err) // Update reads first: absent without snapd.
	}

	// Removal without snapd: fails while a file of the snap remains.
	rec := func(own state.Ownership) *state.Record {
		return &state.Record{Type: "snap_package", Spec: json.RawMessage(`{"name":"xy"}`), Ownership: own, Data: json.RawMessage(`{}`)}
	}
	if err := SnapPackage.Delete(snapCtx(&logs), rec(state.Owned)); err != nil {
		t.Fatalf("no file: %v", err)
	}
	if err := os.MkdirAll(snapBlobDir, 0o755); err != nil {
		t.Fatal(err)
	}
	for _, f := range []string{"xy-z_3.snap", "xyy_3.snap", "xy_bar_4.snap", "xy_1.snap.partial"} {
		if err := os.WriteFile(filepath.Join(snapBlobDir, f), nil, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if err := SnapPackage.Delete(snapCtx(&logs), rec(state.Adopted)); err != nil {
		t.Fatalf("other snaps' files: %v", err)
	}
	if err := os.WriteFile(filepath.Join(snapBlobDir, "xy_x1.snap"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	want := `snapd is needed to remove snap_package "xy": remove it before snapd (depends_on), or set lifecycle { on_remove = "forget" }`
	for _, own := range []state.Ownership{state.Owned, state.Adopted} {
		if err := SnapPackage.Delete(snapCtx(&logs), rec(own)); err == nil || err.Error() != want {
			t.Fatalf("%s: err = %v", own, err)
		}
	}
	if got := readArgs(t, log); got != nil {
		t.Fatalf("commands: %q", got)
	}
}

func TestSnapPackageDelete(t *testing.T) {
	f := newFakeSnapd(t)
	rec := func(spec string, own state.Ownership, d snapData) *state.Record {
		raw, err := json.Marshal(d)
		if err != nil {
			t.Fatal(err)
		}
		return &state.Record{Type: "snap_package", Spec: json.RawMessage(spec), Ownership: own, Data: raw}
	}
	var logs []string

	// Created: removed, gone or not.
	log := fakeSnapCLI(t, "exit 0")
	if err := SnapPackage.Delete(snapCtx(&logs), rec(`{"name":"xy","hold":true}`, state.Owned, snapData{})); err != nil {
		t.Fatal(err)
	}
	if got := readArgs(t, log); !reflect.DeepEqual(got, []string{"wait system seed.loaded", "remove xy"}) {
		t.Fatalf("commands: %q", got)
	}

	orig := snapData{Channel: "latest/candidate", Revision: "29", Hold: true, Options: json.RawMessage(`{"a":"y","n":{"m":1.50},"other":1}`)}

	// Adopted, no longer installed: nothing.
	log = fakeSnapCLI(t, "exit 0")
	if err := SnapPackage.Delete(snapCtx(&logs), rec(`{"name":"xy","channel":"latest/edge"}`, state.Adopted, orig)); err != nil {
		t.Fatal(err)
	}
	if got := readArgs(t, log); !reflect.DeepEqual(got, []string{"wait system seed.loaded"}) {
		t.Fatalf("commands: %q", got)
	}

	// Adopted: its channel, hold and the spec's options put back, those
	// that differ; an option the spec gained after adoption is unset.
	f.set("/v2/snaps/xy", `{"type":"sync","status-code":200,"result":{"name":"xy","tracking-channel":"latest/edge","revision":"29"}}`)
	f.set("/v2/snaps/xy/conf", `{"type":"sync","status-code":200,"result":{"a":"x","n":{"m":1.50},"added":"z","other":2}}`)
	log = fakeSnapCLI(t, "exit 0")
	if err := SnapPackage.Delete(snapCtx(&logs), rec(`{"name":"xy","channel":"latest/edge","options":{"a":"x","n.m":"1.50","added":"z"}}`, state.Adopted, orig)); err != nil {
		t.Fatal(err)
	}
	want := []string{"wait system seed.loaded", "refresh --channel=latest/candidate --revision=29 xy", "refresh --hold xy", `set -t xy a="y" added=null`}
	if got := readArgs(t, log); !reflect.DeepEqual(got, want) {
		t.Fatalf("commands: %q", got)
	}

	// As it was at adoption: nothing to do.
	f.set("/v2/snaps/xy", helloWorldBody)
	f.set("/v2/snaps/xy/conf", `{"type":"sync","status-code":200,"result":{"a":"y"}}`)
	log = fakeSnapCLI(t, "exit 0")
	if err := SnapPackage.Delete(snapCtx(&logs), rec(`{"name":"xy","channel":"latest/edge","options":{"a":"x"}}`, state.Adopted, orig)); err != nil {
		t.Fatal(err)
	}
	if got := readArgs(t, log); !reflect.DeepEqual(got, []string{"wait system seed.loaded"}) {
		t.Fatalf("commands: %q", got)
	}
}
