package resources

import (
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/pimlicolabs/tendctl/pkg/resource"
)

// linkedUnit is x.service in a directory of units of the test's, for which systemctl
// enables and disables there.
type linkedUnit struct {
	t *testing.T
	c *resource.Ctx
	s *SystemdServiceSpec
	// args are the calls of systemctl.
	args string
}

func newLinkedUnit(t *testing.T) *linkedUnit {
	real, err := exec.LookPath("systemctl")
	if err != nil {
		t.Skip("no systemctl")
	}
	dir := t.TempDir()
	onPath(t, dir)
	root := filepath.Join(dir, "root")
	old := unitDir
	unitDir = filepath.Join(root, "etc/systemd/system")
	t.Cleanup(func() { unitDir = old })
	args := fakeTool(t, dir, "systemctl", `case "$*" in
--root=*) exec `+real+` "$@" ;;
cat*) exec cat `+unitDir+`/x.service $(ls `+unitDir+`/x.service.d/*.conf 2>/dev/null) ;;
"show -p UnitPath") echo "UnitPath=`+unitDir+`" ;;
show*) printf 'Id=x.service\nLoadState=loaded\nActiveState=inactive\nUnitFileState=%s\n' "$(`+real+` --root=`+root+` is-enabled x.service)" ;;
enable*|disable*|is-enabled*) exec `+real+` --root=`+root+` "$@" ;;
esac
`)
	yes, no := true, false
	c := &resource.Ctx{Context: t.Context(), DataDir: filepath.Join(dir, "data")}
	return &linkedUnit{t, c, &SystemdServiceSpec{Name: "x.service", Enabled: &yes, Running: &no}, args}
}

// write writes a file in the directory of units, as someone else than the service does.
func (u *linkedUnit) write(name, text string) {
	u.t.Helper()
	path := filepath.Join(unitDir, name)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		u.t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(text), 0o644); err != nil {
		u.t.Fatal(err)
	}
}

// link makes a link in the directory of units by hand.
func (u *linkedUnit) link(path, target string) {
	u.t.Helper()
	path = filepath.Join(unitDir, path)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		u.t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(unitDir, target), path); err != nil {
		u.t.Fatal(err)
	}
}

// links are those there, with the unit of each that is another one's.
func (u *linkedUnit) links() string {
	var out []string
	found := linksIn(unitDir)
	for _, path := range slices.Sorted(maps.Keys(found)) {
		if to := filepath.Base(found[path]); to != "x.service" {
			path += "->" + to
		}
		out = append(out, path)
	}
	return strings.Join(out, " ")
}

// enabled is what a plan sees: a list of problems as one text.
func (u *linkedUnit) enabled() any {
	u.t.Helper()
	o, exists, err := unitImpl{}.Read(u.c, u.s)
	if err != nil || !exists {
		u.t.Fatalf("read: %v, exists %v", err, exists)
	}
	if problems, ok := o.Enabled.([]string); ok {
		return strings.Join(problems, "; ")
	}
	return o.Enabled
}

// ran reports whether systemctl ran with a command since the calls were last removed.
func (u *linkedUnit) ran(command string) bool {
	u.t.Helper()
	return slices.ContainsFunc(readLines(u.t, u.args), func(call string) bool { return strings.HasPrefix(call, command) })
}

func (u *linkedUnit) forgetCalls() {
	u.t.Helper()
	if err := os.RemoveAll(u.args); err != nil {
		u.t.Fatal(err)
	}
}

// TestUnitLinks: a plan shows a unit whose links are not those that its files name,
// whoever changed these, and a trigger puts them right. What someone else made stays.
func TestUnitLinks(t *testing.T) {
	const (
		unit = "[Unit]\nWants=x\n[Service]\nExecStart=/bin/x\n"
		a    = "[Install]\nWantedBy=a.target\n"
		b    = "[Install]\nWantedBy=b.target\n"
		inA  = "a.target.wants/x.service"
		inB  = "b.target.wants/x.service"
	)
	missing := func(link string) string { return "the link " + link + " is missing" }
	left := func(link string) string { return "the link " + link + " is left of an earlier [Install] section" }
	for _, k := range []struct {
		name, old, new string
		dropIn         string            // a drop-in that comes with the new file
		byHand         map[string]string // links that someone made since, by their paths
		managed        string            // a link that another resource has
		absent         string            // one that another resource keeps off the host
		problem        string            // what the plan shows, or "" for nothing
		links          string            // those there after a trigger
	}{
		{name: "other sections", old: a + unit, new: "[Service]\nExecStart=/bin/y\n" + a, links: inA},
		{name: "comments, blanks and order", old: unit + "[Install]\n# why\nWantedBy=a.target b.target\nAlias=y.service\n", new: "[Install]\n\n; x\n Alias = y.service\nWantedBy=b.target\nWantedBy=a.target\n", links: inA + " " + inB + " y.service"},
		{name: "a continued line", old: "[Install]\nWantedBy=a.target \\\n  b.target\n", new: "[Install]\nWantedBy=a.target b.target\n", links: inA + " " + inB},
		{name: "a specifier", old: "[Install]\nWantedBy=%p.target\n", new: "[Install]\nWantedBy=x.target\n", links: "x.target.wants/x.service"},
		{name: "an alias of its own name", old: a, new: a + "Alias=x.service\n", links: inA},

		{name: "another target", old: a, new: b, problem: missing(inB) + "; " + left(inA), links: inB},
		{name: "one more target", old: a, new: a + b, problem: missing(inB), links: inA + " " + inB},
		{name: "one target less", old: a + b, new: b, problem: left(inA), links: inB},
		{name: "another key", old: a, new: "[Install]\nRequiredBy=a.target\n", problem: missing("a.target.requires/x.service") + "; " + left(inA), links: "a.target.requires/x.service"},
		{name: "a new alias", old: a, new: a + "Alias=y.service\n", problem: missing("y.service"), links: inA + " y.service"},
		{name: "an alias alone", old: a, new: "[Install]\nAlias=y.service\n", problem: missing("y.service") + "; " + left(inA), links: "y.service"},
		{name: "a drop-in", old: a, new: a, dropIn: b, problem: missing(inB), links: inA + " " + inB},
		{name: "a drop-in that keeps the target", old: a, new: b, dropIn: a, problem: missing(inB), links: inA + " " + inB},

		{name: "commented out", old: a, new: "[Install]\n#WantedBy=a.target\n", links: inA},
		{name: "no section", old: a, new: unit, links: inA},
		{name: "other units alone", old: a, new: "[Install]\nAlso=z.socket\n", links: inA},

		{name: "a link made by hand", old: a, new: a, byHand: map[string]string{"c.target.wants/x.service": "x.service", "y.service": "x.service"}, links: inA + " c.target.wants/x.service y.service"},
		{name: "another target and a link made by hand", old: a, new: b, byHand: map[string]string{"c.target.wants/x.service": "x.service"}, problem: missing(inB) + "; " + left(inA), links: inB + " c.target.wants/x.service"},
		{name: "a target that was wanted by hand", old: a, new: a + b, byHand: map[string]string{inB: "x.service"}, links: inA + " " + inB},
		{name: "a link of another resource", old: a, new: b, managed: inA, problem: missing(inB), links: inA + " " + inB},
		{name: "a link that a resource keeps off the host", old: a, new: a + b, absent: inB, links: inA},
		{name: "a new alias that another unit has", old: a, new: a + "Alias=y.service\n", byHand: map[string]string{"y.service": "z.service"}, problem: missing("y.service"), links: inA + " y.service"},
	} {
		t.Run(k.name, func(t *testing.T) {
			u := newLinkedUnit(t)
			u.write("x.service", k.old)
			if _, err := (unitImpl{}).Create(u.c, u.s, nil); err != nil {
				t.Fatal(err)
			}
			if got := u.enabled(); got != true {
				t.Fatalf("created: enabled is %v", got)
			}
			for path, target := range k.byHand {
				u.link(path, target)
			}
			if got := u.enabled(); got != true {
				t.Errorf("with links made by hand: enabled is %v", got)
			}

			u.write("x.service", k.new)
			if k.dropIn != "" {
				u.write("x.service.d/a.conf", k.dropIn)
			}
			if k.managed != "" {
				u.c.Managed = map[string]bool{filepath.Join(unitDir, k.managed): true}
			}
			if k.absent != "" {
				u.c.Absent = map[string]bool{filepath.Join(unitDir, k.absent): true}
			}
			var want any = true
			if k.problem != "" {
				want = k.problem
			}
			if got := u.enabled(); got != want {
				t.Errorf("enabled is %v, want %v", got, want)
			}
			u.forgetCalls()
			if err := (unitImpl{}).Trigger(u.c, u.s, triggerRestart); err != nil {
				t.Fatal(err)
			}
			if got := u.links(); got != k.links {
				t.Errorf("links %q, want %q", got, k.links)
			}
			if got := u.ran("enable"); got != (k.problem != "") {
				t.Errorf("enabled again: %v", got)
			}
			if got := u.enabled(); got != true {
				t.Errorf("after the trigger: enabled is %v", got)
			}
		})
	}
}

func (u *linkedUnit) must(err error) {
	u.t.Helper()
	if err != nil {
		u.t.Fatal(err)
	}
}

func (u *linkedUnit) want(what string, enabled any, links string) {
	u.t.Helper()
	if got := u.enabled(); got != enabled {
		u.t.Errorf("%s: enabled is %v, want %v", what, got, enabled)
	}
	if got := u.links(); got != links {
		u.t.Errorf("%s: links %q, want %q", what, got, links)
	}
}

// TestUnitLinksAdopted: tend does not know who made the links of a unit that was enabled
// before it. It makes those that are missing, and leaves the others.
func TestUnitLinksAdopted(t *testing.T) {
	u := newLinkedUnit(t)
	u.write("x.service", "[Install]\nWantedBy=a.target\nAlias=y.service\nAlias=z.service\n")
	u.link("c.target.wants/x.service", "x.service")
	u.link("y.service", "other.service")
	u.want("before", "the link a.target.wants/x.service is missing; the link z.service is missing", "c.target.wants/x.service y.service->other.service")
	existing, _, err := unitImpl{}.Read(u.c, u.s)
	u.must(err)
	_, err = unitImpl{}.Create(u.c, u.s, &existing)
	u.must(err)
	const adopted = "a.target.wants/x.service c.target.wants/x.service y.service z.service"
	u.want("adopted", true, adopted)

	// The other unit takes its alias back: the two do not take it from each other at
	// every apply.
	u.must(os.Remove(filepath.Join(unitDir, "y.service")))
	u.link("y.service", "other.service")
	u.want("an alias taken", true, "a.target.wants/x.service c.target.wants/x.service y.service->other.service z.service")

	// As long as nothing changes, a plan does not ask systemctl what the files name.
	u.forgetCalls()
	u.enabled()
	if u.ran("--root") {
		t.Errorf("systemctl ran with %q", readLines(t, u.args))
	}

	u.must(os.Remove(filepath.Join(unitDir, "a.target.wants/x.service")))
	u.want("a link deleted by hand", "the link a.target.wants/x.service is missing", "c.target.wants/x.service y.service->other.service z.service")

	// Nothing of it stays once the resource is gone, which leaves the unit as it is.
	u.must(unitImpl{}.Delete(u.c, u.s, unitData{}))
	if left, _ := os.ReadDir(u.c.DataDir); len(left) > 0 {
		t.Errorf("left in the data directory: %v", left)
	}
}

// TestUnitLinksRefused: a section that systemctl refuses fails the trigger, which says
// why, and changes no link. Without what tend keeps of the unit, it is left alone.
func TestUnitLinksRefused(t *testing.T) {
	const refused, link = "[Install]\nWantedBy=a/b.target\n", "a.target.wants/x.service"
	u := newLinkedUnit(t)
	u.write("x.service", "[Install]\nWantedBy=a.target\n")
	u.link(link, "x.service")
	u.write("x.service", refused)
	u.want("unknown", true, link)
	u.write("x.service", "[Install]\nWantedBy=a.target\n")
	_, err := unitImpl{}.Create(u.c, u.s, &unitObserved{Enabled: true})
	u.must(err)

	u.write("x.service", refused)
	const problem = "systemctl refuses the [Install] section"
	u.want("refused", problem, link)
	if err := (unitImpl{}).Trigger(u.c, u.s, triggerRestart); err == nil {
		t.Error("the trigger worked")
	}
	u.want("after the trigger", problem, link)
	u.write("x.service", "[Install]\nWantedBy=b.target\n")
	u.must(unitImpl{}.Trigger(u.c, u.s, triggerRestart))
	u.want("put right", true, "b.target.wants/x.service")
}

// TestUnitLinksAlso: units that Also= names are enabled when it changes. What enables
// them is in their own files, and is theirs to lose.
func TestUnitLinksAlso(t *testing.T) {
	u := newLinkedUnit(t)
	const section, link = "[Install]\nWantedBy=a.target\n", "a.target.wants/x.service"
	u.write("z.service", "[Install]\nWantedBy=c.target\n")
	u.write("x.service", section)
	_, err := unitImpl{}.Create(u.c, u.s, nil)
	u.must(err)
	u.write("x.service", section+"Also=z.service\n")
	u.want("a new one", "Also= changed since the unit was enabled", link)
	u.must(unitImpl{}.Trigger(u.c, u.s, triggerRestart))
	const both = link + " c.target.wants/z.service->z.service"
	u.want("enabled", true, both)
	u.write("x.service", section)
	u.want("none", true, both)
}

// TestUnitLinksNotManaged: with enabled ignored, or false, the links are not tend's.
func TestUnitLinksNotManaged(t *testing.T) {
	const link = "a.target.wants/x.service"
	u := newLinkedUnit(t)
	u.write("x.service", "[Install]\nWantedBy=a.target\n")
	_, err := unitImpl{}.Create(u.c, u.s, nil)
	u.must(err)
	u.write("x.service", "[Install]\nWantedBy=b.target\n")
	u.c.Ignored = map[string]any{"enabled": true}
	u.must(unitImpl{}.Trigger(u.c, u.s, triggerRestart))
	u.must(unitImpl{}.Update(u.c, u.s, unitObserved{Enabled: true, Running: true}, unitData{}))
	if got := u.links(); got != link {
		t.Errorf("ignored: links %q", got)
	}

	u.c.Ignored = nil
	no := false
	u.s.Enabled = &no
	u.want("enabled = false", true, link)
	u.must(unitImpl{}.Update(u.c, u.s, unitObserved{Enabled: true}, unitData{}))
	u.want("disabled", false, "")
	if left, _ := os.ReadDir(u.c.DataDir); len(left) > 0 {
		t.Errorf("left in the data directory: %v", left)
	}
}
