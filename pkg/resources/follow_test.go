package resources

import (
	"encoding/json"
	"os"
	"reflect"
	"testing"

	"github.com/pimlicolabs/tendctl/pkg/graph"
)

// The attributes whose desired value comes from outside the config, with what the
// spec says that they follow, defaults included. All others are the config's own.
func TestFollows(t *testing.T) {
	type follows map[string][]any // by observed attribute
	key := pgpTestdata(t, "github-cli.asc")
	dnf, err := json.Marshal(dnfRepoSpec(t, nil))
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]struct {
		spec string
		follows
	}{
		"git_repo":             {`{"url":"https://example.com/app.git","path":"/srv/app"}`, follows{"commit": {"main", "", ""}}},
		"python_venv":          {`{"path":"/opt/app"}`, follows{"python": {"python3"}, "owners": {"root"}}},
		"pipx_package":         {`{"name":"black","python":"python3.12"}`, follows{"python": {"python3.12"}}},
		"timezone":             {`{"zone":"UTC"}`, follows{"zone": {"UTC"}, "etc_timezone": {"UTC"}}},
		"hosts_entry":          {`{"address":"10.0.0.1","names":["db"]}`, follows{"template_lines": {"10.0.0.1", []string{"db"}}}},
		"dnf_repository":       {string(dnf), follows{"trusted": {key}}},
		"selinux_port":         {`{"port":"8080","type":"http_port_t"}`, follows{"type": {"http_port_t"}}},
		"selinux_file_context": {`{"path":"/srv/www(/.*)?","type":"httpd_sys_content_t"}`, follows{"type": {"httpd_sys_content_t"}}},
	}
	for name, typ := range Registry() {
		w := want[name]
		var spec any
		if w.spec != "" {
			if spec, err = typ.Decode(json.RawMessage(w.spec)); err != nil {
				t.Fatalf("%s: %v", name, err)
			}
		}
		var got follows
		for _, attr := range typ.ObservedAttributes() {
			if settings, ok := typ.Followed(attr, spec); ok {
				if got == nil {
					got = follows{}
				}
				got[attr] = settings
			}
		}
		if !reflect.DeepEqual(got, w.follows) {
			t.Errorf("%s follows %v, want %v", name, got, w.follows)
		}
	}
}

// An /etc/timezone that someone makes where there was none, or that names another
// zone, stays as it is when etc_timezone is ignored, until the config sets another
// zone. An ignored zone stays when a new tzdata has the alias as another one.
func TestTimezoneIgnored(t *testing.T) {
	dir := tzAt(t)
	h := newAbsentHost(t)
	h.engine.Registry["timezone"] = Timezone
	tz := func(zone, ignore string) graph.Resource {
		return h.res("timezone", "tz", `{"zone":"`+zone+`"}`, func(r *graph.Resource) { r.Lifecycle.IgnoreChanges = []string{ignore} })
	}
	if err := os.Symlink(dir+"/zoneinfo/Etc/UTC", etcLocaltime); err != nil {
		t.Fatal(err)
	}
	h.apply("timezone.tz:create", tz("UTC", "etc_timezone")) // as it is
	for _, zone := range []string{"Asia/Tokyo", "Europe/Belgrade"} {
		tzWrite(t, etcTimezone, zone+"\n")
		h.converged(tz("UTC", "etc_timezone"))
	}
	p, err := h.plan(tz("Europe/Amsterdam", "etc_timezone"))
	if err != nil || planned(p) != "timezone.tz:update" || len(p.Changes[0].Diff) != 2 {
		t.Fatalf("plan %+v, %v", p, err)
	}

	os.Remove(etcTimezone)
	h.apply("", tz("UTC", "zone"))
	os.Remove(zoneinfoDir + "/UTC")
	if err := os.Symlink("Etc/Universal", zoneinfoDir+"/UTC"); err != nil {
		t.Fatal(err)
	}
	tzWrite(t, zoneinfoDir+"/Etc/Universal", "TZif2 Etc/Universal\n")
	h.converged(tz("UTC", "zone"))
}
