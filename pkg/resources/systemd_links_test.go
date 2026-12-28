package resources

import (
	"fmt"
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
// enables and disables there. Others can be there too, or in usr/lib.
type linkedUnit struct {
	t *testing.T
	c *resource.Ctx
	s *SystemdServiceSpec
	// args are the calls of systemctl, and id is a file with the name that it has for
	// the unit, when that is not its own. While there is a file at fails, no unit starts.
	// active is a directory with a file for each unit that runs.
	args, id, fails, active string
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
	id, fails, active := filepath.Join(dir, "id"), filepath.Join(dir, "fails"), filepath.Join(dir, "active")
	if err := os.Mkdir(active, 0o755); err != nil {
		t.Fatal(err)
	}
	args := fakeTool(t, dir, "systemctl", `unit=$(readlink "`+unitDir+`/$2" || echo "$2") # an alias leads to another
unit=${unit##*/}
file="`+unitDir+`/$unit"
[ -e "$file" ] || file="`+root+`/usr/lib/systemd/system/$unit"
case "$*" in
--root=*) exec `+real+` "$@" ;;
cat*) exec cat "$file" $(ls `+unitDir+`/$unit.d/*.conf 2>/dev/null) ;;
"show -p UnitPath") echo "UnitPath=`+unitDir+` `+root+`/usr/lib/systemd/system" ;;
show*) printf 'Id=%s\nLoadState=loaded\nActiveState=%s\nFragmentPath=%s\nUnitFileState=%s\n' "$(cat `+id+` 2>/dev/null || echo $unit)" "$([ -e `+active+`/$unit ] && echo active || echo inactive)" "$file" "$(`+real+` --root=`+root+` is-enabled $unit)" ;;
enable*|disable*|is-enabled*) exec `+real+` --root=`+root+` "$@" ;;
start*|restart*) [ ! -e `+fails+` ] && touch `+active+`/$unit ;;
reload*) [ -e `+active+`/$unit ] || { echo "$unit is not active, cannot reload." >&2; exit 1; } ;;
esac
`)
	yes, no := true, false
	c := &resource.Ctx{Context: t.Context(), DataDir: filepath.Join(dir, "data")}
	return &linkedUnit{t, c, &SystemdServiceSpec{Name: "x.service", Enabled: &yes, Running: &no}, args, id, fails, active}
}

// running are the units that run.
func (u *linkedUnit) running() string {
	u.t.Helper()
	entries, err := os.ReadDir(u.active)
	u.must(err)
	var names []string
	for _, e := range entries {
		names = append(names, e.Name())
	}
	return strings.Join(names, " ")
}

// write writes a file, by its path from the directory of units, as someone else than the
// service does.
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
		{name: "a new link that a killed tend made", old: a, new: b, byHand: map[string]string{inB: "x.service"}, problem: left(inA), links: inB},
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
			if u.ran("enable") {
				t.Error("systemctl enabled it again, with all that this does to other units")
			}
			if got := u.ran("daemon-reload"); got != (k.problem != "") {
				t.Errorf("systemd read the links again: %v", got)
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
// before it. It makes those that are missing, and leaves the others, also an alias that
// another unit has.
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
	u.want("adopted", true, "a.target.wants/x.service c.target.wants/x.service y.service->other.service z.service")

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
// why, and changes no link, also not one that systemctl enable makes before it fails.
// Without what tend keeps of the unit, it is left alone.
func TestUnitLinksRefused(t *testing.T) {
	const good, refused, link = "[Install]\nWantedBy=a.target\nAlso=wait.service\n", "[Install]\nWantedBy=c.target a/b.target\nAlso=wait.service\n", "a.target.wants/x.service"
	u := newLinkedUnit(t)
	u.write("wait.service", "[Install]\nWantedBy=online.target\n") // someone disabled it
	u.link(link, "x.service")
	u.write("x.service", refused)
	u.want("unknown", true, link)
	u.write("x.service", good)
	_, err := unitImpl{}.Create(u.c, u.s, &unitObserved{Enabled: true})
	u.must(err)

	u.write("x.service", refused)
	const problem = "systemctl refuses the [Install] section"
	u.want("refused", problem, link)
	fails := func(what string) {
		t.Helper()
		if err := (unitImpl{}).Trigger(u.c, u.s, triggerRestart); err == nil || !strings.Contains(err.Error(), problem+" of x.service: ") || !strings.Contains(err.Error(), `"a/b.target"`) {
			t.Errorf("%s: the trigger: %v", what, err)
		}
	}
	fails("enabled")
	u.want("after the trigger", problem, link)
	u.must(os.RemoveAll(filepath.Join(unitDir, filepath.Dir(link))))
	fails("disabled")
	u.want("disabled, after the trigger", false, "")

	u.write("x.service", "[Install]\nWantedBy=b.target\nAlso=wait.service\n")
	u.link(link, "x.service")
	u.must(unitImpl{}.Trigger(u.c, u.s, triggerRestart))
	u.want("put right", true, "b.target.wants/x.service")
}

// TestUnitLinksOfAName: the alias by which the config has a service stays, also when no
// section names it anymore. Without it, there would be no unit of that name.
func TestUnitLinksOfAName(t *testing.T) {
	const aliases = "Alias=y.service z.service old.service\n"
	u := newLinkedUnit(t)
	u.s.Name = "y.service"
	u.c.Declared = map[string]any{"systemd_service y.service": u.s, "systemd_service z.service": &SystemdServiceSpec{Name: "z.service"}}
	u.write("x.service", "[Install]\nWantedBy=a.target\n"+aliases)
	for _, path := range []string{"a.target.wants/x.service", "y.service", "z.service", "old.service"} {
		u.link(path, "x.service")
	}
	_, err := unitImpl{}.Create(u.c, u.s, &unitObserved{Enabled: true})
	u.must(err)

	u.write("x.service", "[Install]\nWantedBy=b.target\n")
	u.want("no alias", "the link b.target.wants/x.service is missing; the link a.target.wants/x.service is left of an earlier [Install] section; the link old.service is left of an earlier [Install] section",
		"a.target.wants/x.service old.service y.service z.service")
	u.must(unitImpl{}.Trigger(u.c, u.s, triggerRestart))
	u.want("after the trigger", true, "b.target.wants/x.service y.service z.service")
}

// ownUnit gives y.service, an alias of x.service until then, a unit of its own.
func (u *linkedUnit) ownUnit() {
	u.t.Helper()
	u.write("../../../usr/lib/systemd/system/y.service", "[Service]\nExecStart=/bin/y\n[Install]\nWantedBy=b.target\n")
}

const (
	aliasLeft = "the link y.service is left of an earlier [Install] section"
	ownLink   = "b.target.wants/y.service->y.service" // of ownUnit
)

// TestUnitLinksHidesUnit: such an alias goes when there is a unit of its own by that name,
// which a package can bring with the same change: the link would hide it. That unit then
// is the one that the config has by the name.
func TestUnitLinksHidesUnit(t *testing.T) {
	const inA = "a.target.wants/x.service"
	for _, k := range []struct {
		name, action string // the config has y too, or alone
		ignored      bool   // whether it runs is not tend's
		links, runs  string
	}{
		{"x.service", triggerRestart, false, inA + " z.service", "x.service"},
		{"y.service", triggerRestart, false, inA + " " + ownLink + " z.service", "x.service y.service"},
		{"y.service", triggerReload, false, inA + " " + ownLink + " z.service", "x.service y.service"},
		{"y.service", triggerRestart, true, inA + " " + ownLink + " z.service", "x.service"},
	} {
		t.Run(fmt.Sprintf("%s, %s, running ignored %v", k.name, k.action, k.ignored), func(t *testing.T) {
			u := newLinkedUnit(t)
			yes := true
			u.s.Name, u.s.Running = k.name, &yes
			u.c.Declared = map[string]any{"systemd_service y.service": u.s, "systemd_service z.service": u.s}
			u.write("x.service", "[Install]\nWantedBy=a.target\nAlias=y.service z.service\n")
			for _, path := range []string{inA, "y.service", "z.service"} {
				u.link(path, "x.service")
			}
			_, err := unitImpl{}.Create(u.c, u.s, &unitObserved{Enabled: true})
			u.must(err)

			u.write("x.service", "[Install]\nWantedBy=a.target\n")
			u.ownUnit()
			u.want("before the trigger", aliasLeft, inA+" y.service z.service")
			if k.ignored {
				u.c.Ignored = map[string]any{"running": true}
			}
			u.must(unitImpl{}.Trigger(u.c, u.s, k.action))
			u.want("after the trigger", true, k.links)
			if got := u.running(); got != k.runs {
				t.Errorf("%s runs, want %s", got, k.runs)
			}
		})
	}
}

// TestUnitLinksHidesUnitLater: an alias that stayed for lack of another unit of its name is
// still known for one that a section named. It goes when such a unit comes later, also in
// the same apply, where the service of the name is the next to be seen to, or when the
// config has no service by the name any more.
func TestUnitLinksHidesUnitLater(t *testing.T) {
	const inA, inC = "a.target.wants/x.service", "c.target.wants/x.service"
	start := func(t *testing.T) (*linkedUnit, *SystemdServiceSpec) {
		u := newLinkedUnit(t)
		yes := true
		own := &SystemdServiceSpec{Name: "y.service", Enabled: &yes, Running: &yes}
		u.write("x.service", "[Install]\nWantedBy=a.target\nAlias=y.service\n")
		_, err := unitImpl{}.Create(u.c, u.s, nil)
		u.must(err)
		u.c.Declared = map[string]any{"systemd_service x.service": u.s, "systemd_service y.service": own}
		u.write("x.service", "[Install]\nWantedBy=a.target\n")
		for range 2 {
			u.must(unitImpl{}.Trigger(u.c, u.s, triggerRestart))
			u.want("no unit of the name", true, inA+" y.service")
		}
		return u, own
	}

	t.Run("a unit", func(t *testing.T) {
		u, _ := start(t)
		u.ownUnit()
		u.want("a unit of the name", aliasLeft, inA+" y.service")
		u.must(unitImpl{}.Trigger(u.c, u.s, triggerRestart))
		u.want("after the trigger", true, inA)
	})
	t.Run("a unit and a new unit_file", func(t *testing.T) {
		u, _ := start(t)
		u.ownUnit()
		u.must(beforeNewFile(u.c, u.s)) // and tend is killed
		u.write("x.service", "[Install]\nWantedBy=c.target\n")
		u.want("a new file", "the link "+inC+" is missing; the link "+inA+" is left of an earlier [Install] section; "+aliasLeft, inA+" y.service")
		u.must(unitImpl{}.Trigger(u.c, u.s, triggerRestart))
		u.want("after the trigger", true, inC)
	})
	t.Run("a unit and its service", func(t *testing.T) {
		u, own := start(t)
		u.ownUnit()
		u.s = own
		u.want("read by the alias", aliasLeft, inA+" y.service")
		existing, _, err := unitImpl{}.Read(u.c, own)
		u.must(err)
		_, err = unitImpl{}.Create(u.c, own, &existing)
		u.must(err)
		u.want("created", true, inA+" "+ownLink)
		if got := u.running(); got != "y.service" {
			t.Errorf("%s runs", got)
		}
	})
	t.Run("no service of the name", func(t *testing.T) {
		u, _ := start(t)
		delete(u.c.Declared, "systemd_service y.service")
		u.want("no service of the name", aliasLeft, inA+" y.service")
		u.must(unitImpl{}.Update(u.c, u.s, unitObserved{Enabled: []string{aliasLeft}}, unitData{}))
		u.want("after the update", true, inA)
	})
}

// TestUnitLinksSpecifiers: a section can name the machine and its distribution, which
// systemctl reads from files of the host.
func TestUnitLinksSpecifiers(t *testing.T) {
	u := newLinkedUnit(t)
	var id string
	for _, name := range []string{"os-release", "machine-id"} {
		text, err := os.ReadFile("/etc/" + name)
		if err != nil {
			t.Skip(err)
		}
		u.write("../../"+name, string(text))
		id = strings.TrimSpace(string(text))
	}
	u.write("x.service", "[Install]\nWantedBy=a-%m.target\nAlias=y-%o.service\n")
	_, err := unitImpl{}.Create(u.c, u.s, nil)
	u.must(err)
	made := u.links()
	inA, inB := "a-"+id+".target.wants/x.service", "b-"+id+".target.wants/x.service"
	alias, ok := strings.CutPrefix(made, inA+" y-")
	if !ok {
		t.Fatalf("links %q", made)
	}

	u.must(os.RemoveAll(u.c.DataDir)) // what tend keeps leaves out the links that enabling did not make
	u.want("adopted", true, made)
	_, err = unitImpl{}.Create(u.c, u.s, &unitObserved{Enabled: true})
	u.must(err)
	u.write("x.service", "[Install]\nWantedBy=b-%m.target\nAlias=y-%o.service\n")
	u.want("another target", "the link "+inB+" is missing; the link "+inA+" is left of an earlier [Install] section", made)
	u.must(unitImpl{}.Trigger(u.c, u.s, triggerRestart))
	u.want("after the trigger", true, inB+" y-"+alias)
}

// TestUnitLinksTakenBack: a new unit file that fails leaves what tend keeps of the links
// as it was. Otherwise the next plan has a link made by hand for one of the section that
// was taken back.
func TestUnitLinksTakenBack(t *testing.T) {
	const old, links = "[Install]\nWantedBy=a.target\n", "a.target.wants/x.service b.target.wants/x.service"
	u := newLinkedUnit(t)
	u.write("x.service", old)
	u.link("a.target.wants/x.service", "x.service")
	u.link("b.target.wants/x.service", "x.service")
	yes := true
	next := *u.s
	next.UnitFile, next.Running = "[Service]\nExecStart=/bin/y\n[Install]\nWantedBy=b.target\n", &yes
	cur := unitObserved{UnitSHA256: sha256Hex([]byte(old)), Enabled: true}
	kept := func() string {
		raw, err := os.ReadFile(namedLinksPath(u.c, u.s))
		if err != nil && !os.IsNotExist(err) {
			t.Fatal(err)
		}
		return string(raw)
	}
	u.must(os.WriteFile(u.fails, nil, 0o644))

	if _, err := (unitImpl{}).Create(u.c, &next, &cur); err == nil {
		t.Fatal("created")
	}
	if got := kept(); got != "" {
		t.Errorf("a failed create left %s", got)
	}
	u.want("created", true, links)

	_, err := unitImpl{}.Create(u.c, u.s, &cur)
	u.must(err)
	before := kept()
	if err := (unitImpl{}).Update(u.c, &next, cur, unitData{}); err == nil {
		t.Fatal("updated")
	}
	if got := kept(); before == "" || got != before {
		t.Errorf("a failed update left %s, not %s", got, before)
	}
	u.want("updated", true, links)
}

// TestUnitLinksOfOthers: a link that is put right changes nothing of other units. One
// that Also= names stays disabled, and one that took an alias keeps it.
func TestUnitLinksOfOthers(t *testing.T) {
	const others = "Alias=y.service\nAlso=wait.service\n"
	u := newLinkedUnit(t)
	u.write("wait.service", "[Install]\nWantedBy=online.target\n")
	u.write("other.service", "[Service]\nExecStart=/bin/other\n")
	u.write("x.service", "[Install]\nWantedBy=a.target\n"+others)
	u.link("a.target.wants/x.service", "x.service")
	u.want("before", "the link y.service is missing", "a.target.wants/x.service")
	_, err := unitImpl{}.Create(u.c, u.s, &unitObserved{Enabled: []string{"the link y.service is missing"}})
	u.must(err)
	u.want("adopted", true, "a.target.wants/x.service y.service")

	u.must(os.Remove(filepath.Join(unitDir, "y.service")))
	u.link("y.service", "other.service")
	u.want("an alias taken", true, "a.target.wants/x.service y.service->other.service")
	u.write("x.service", "[Install]\nWantedBy=b.target\n"+others)
	u.want("another target", "the link b.target.wants/x.service is missing; the link a.target.wants/x.service is left of an earlier [Install] section", "a.target.wants/x.service y.service->other.service")
	u.must(unitImpl{}.Trigger(u.c, u.s, triggerRestart))
	u.want("moved", true, "b.target.wants/x.service y.service->other.service")

	// Also= names one more: systemctl enables them, and would take the alias too.
	u.write("z.service", "[Install]\nWantedBy=c.target\n")
	u.write("x.service", "[Install]\nWantedBy=b.target\n"+others+"Also=z.service\n")
	u.must(unitImpl{}.Trigger(u.c, u.s, triggerRestart))
	u.want("one more of Also=", true, "b.target.wants/x.service c.target.wants/z.service->z.service online.target.wants/wait.service->wait.service y.service->other.service")
}

// TestUnitLinksAliasIsFile: a new alias takes the place of a link, not of a unit's file.
// The other links go back then, as tend would take one for made by hand later.
func TestUnitLinksAliasIsFile(t *testing.T) {
	const link = "a.target.wants/x.service"
	u := newLinkedUnit(t)
	u.write("x.service", "[Install]\nWantedBy=a.target\n")
	_, err := unitImpl{}.Create(u.c, u.s, nil)
	u.must(err)
	u.write("y.service", "[Service]\nExecStart=/bin/y\n")
	u.write("x.service", "[Install]\nWantedBy=a.target b.target\nAlias=y.service\n")
	if err := (unitImpl{}).Trigger(u.c, u.s, triggerRestart); err == nil || !strings.Contains(err.Error(), filepath.Join(unitDir, "y.service")) {
		t.Errorf("the trigger: %v", err)
	}
	u.want("after the trigger", "the link b.target.wants/x.service is missing; the link y.service is missing", link)
	if text, err := os.ReadFile(filepath.Join(unitDir, "y.service")); err != nil || !strings.Contains(string(text), "/bin/y") {
		t.Errorf("the file of the other unit: %q, %v", text, err)
	}
}

// TestUnitLinksForgedName: a user's service manager is theirs, and can say that a unit
// has any name. Root writes no file by it, and gives systemctl no option.
func TestUnitLinksForgedName(t *testing.T) {
	u := newLinkedUnit(t)
	u.write("x.service", "[Install]\nWantedBy=a.target\n")
	u.link("a.target.wants/x.service", "x.service")
	tmp := t.TempDir()
	t.Setenv("TMPDIR", tmp)
	for _, id := range []string{"../../../../../forged.service", "/forged.service", "--root=/forged.service"} {
		u.must(os.WriteFile(u.id, []byte(id), 0o644))
		u.forgetCalls()
		if _, _, err := (unitImpl{}).Read(u.c, u.s); err == nil || !strings.Contains(err.Error(), id) {
			t.Errorf("%s: read: %v", id, err)
		}
		if u.ran("--root") {
			t.Errorf("%s: systemctl ran with %q", id, readLines(t, u.args))
		}
		if left, _ := os.ReadDir(tmp); len(left) > 0 {
			t.Errorf("%s: root wrote %v", id, left)
		}
	}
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
