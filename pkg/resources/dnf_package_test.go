package resources

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/pimlicolabs/tendctl/pkg/resource"
)

func decodeDnfPackage(raw string) (*DnfPackageSpec, error) {
	spec, err := DnfPackage.Decode(json.RawMessage(raw))
	if err != nil {
		return nil, err
	}
	return spec.(*DnfPackageSpec), nil
}

func TestDnfPackageSpecNormalize(t *testing.T) {
	for _, tc := range []struct {
		raw  string
		want DnfPackageSpec
	}{
		{`{"name":"gcc-c++"}`, DnfPackageSpec{Name: "gcc-c++"}},
		{`{"name":"python3.11"}`, DnfPackageSpec{Name: "python3.11"}},
		{`{"name":"NetworkManager"}`, DnfPackageSpec{Name: "NetworkManager"}},
		{`{"name":"number-11-name"}`, DnfPackageSpec{Name: "number-11-name"}},
		{`{"name":"_x"}`, DnfPackageSpec{Name: "_x"}},
		{`{"name":"x","version":"2:1.0-3"}`, DnfPackageSpec{Name: "x", Version: "2:1.0-3"}},
		{`{"name":"x","version":"0:1.0-1"}`, DnfPackageSpec{Name: "x", Version: "1.0-1"}},
		{`{"name":"x","version":"01:1.0-1"}`, DnfPackageSpec{Name: "x", Version: "1:1.0-1"}},
		{`{"name":"x","version":"1.0~rc1-1.fc45"}`, DnfPackageSpec{Name: "x", Version: "1.0~rc1-1.fc45"}},
		{`{"name":"x","version":"1.2^20240101git-2.el9"}`, DnfPackageSpec{Name: "x", Version: "1.2^20240101git-2.el9"}},
		{`{"name":"x","rpm":"/var/tmp/x-1.0-1.noarch.rpm","version":"1.0-1"}`, DnfPackageSpec{Name: "x", Version: "1.0-1", RPM: "/var/tmp/x-1.0-1.noarch.rpm"}},
		{`{"name":"x","absent":true}`, DnfPackageSpec{Name: "x", Absent: true}},
	} {
		s, err := decodeDnfPackage(tc.raw)
		if err != nil {
			t.Errorf("%s: %v", tc.raw, err)
			continue
		}
		if *s != tc.want {
			t.Errorf("%s: %+v, want %+v", tc.raw, *s, tc.want)
		}
		if id := DnfPackage.ID(s); id != tc.want.Name {
			t.Errorf("%s: ID %q", tc.raw, id)
		}
	}

	for _, tc := range []struct{ raw, err string }{
		{`{"name":""}`, `name "" must be a package name as rpm knows it: letters, digits and "._+-", with no patterns`},
		{`{"name":"vim*"}`, "with no patterns"},
		{`{"name":"python3-?"}`, "with no patterns"},
		{`{"name":"@core"}`, "with no patterns"},
		{`{"name":"/usr/bin/vi"}`, "with no patterns"},
		{`{"name":"-x"}`, "with no patterns"},
		{`{"name":"a b"}`, "with no patterns"},
		{`{"name":"foo>=1"}`, "with no patterns"},
		{`{"name":"nodejs:20"}`, "with no patterns"},
		{`{"name":"glibc.i686"}`, `name "glibc.i686" ends in an architecture; dnf_package installs the host's own`},
		{`{"name":"bash.x86_64"}`, "ends in an architecture"},
		// rpm -q and dnf install read it as a file.
		{`{"name":"tend-test-1.0-1.noarch.rpm"}`, `name "tend-test-1.0-1.noarch.rpm" must be a package name as rpm knows it, not a .rpm file: set rpm to the file's path, and name to its package's name`},
		{`{"name":"x.rpm"}`, "not a .rpm file"},
		{`{"name":"x","version":"1.0"}`, `version "1.0" must be [epoch:]version-release, as rpm -q --qf '%{EVR}' writes it, such as "1.0-1.el9" or "2:1.0-3"`},
		{`{"name":"x","version":"1.0-1-1"}`, "must be [epoch:]version-release"},
		{`{"name":"x","version":"a:1.0-1"}`, "must be [epoch:]version-release"},
		{`{"name":"x","version":"1.0-1.x86_64"}`, "must be [epoch:]version-release"},
		{`{"name":"x","version":"1.0-1.noarch"}`, "must be [epoch:]version-release"},
		{`{"name":"x","version":"99999999999:1.0-1"}`, "must be [epoch:]version-release"},
		{`{"name":"x","version":">=1.0-1"}`, "must be [epoch:]version-release"},
		{`{"name":"x","rpm":"a.rpm"}`, "rpm: path \"a.rpm\" must be absolute"},
		{`{"name":"x","rpm":"/tmp/../a.rpm"}`, "rpm: path \"/tmp/../a.rpm\" is not clean"},
		{`{"name":"x","rpm":"/tmp/a"}`, `rpm "/tmp/a" must be the path of a .rpm file, with no patterns`},
		{`{"name":"x","rpm":"/var/tmp/x-1.0-*.noarch.rpm"}`, `rpm "/var/tmp/x-1.0-*.noarch.rpm" must be the path of a .rpm file, with no patterns`},
		{`{"name":"x","rpm":"/var/tmp/x-1.0-?.noarch.rpm"}`, "with no patterns"},
		{`{"name":"x","rpm":"/var/tmp/x-1.0-[12].noarch.rpm"}`, "with no patterns"},
		{`{"name":"x","absent":true,"version":"1.0-1"}`, "absent excludes version and rpm"},
		{`{"name":"x","absent":true,"rpm":"/tmp/x.rpm"}`, "absent excludes version and rpm"},
	} {
		if _, err := decodeDnfPackage(tc.raw); err == nil || !strings.Contains(err.Error(), tc.err) {
			t.Errorf("%s: err %v, want %q", tc.raw, err, tc.err)
		}
	}
}

func TestDnfObservedVersion(t *testing.T) {
	for _, tc := range []struct{ pin, evr, want string }{
		{"", "1.0-1", ""},
		{"1.0-1", "1.0-1", "1.0-1"},
		{"1.0-1", "1.0-2", "1.0-2"},
		{"1:2.0-1", "1:2.0-1", "1:2.0-1"},
		// Installonly kernels, or two arches at different versions: a pin
		// among them is met.
		{"5.14.0-503.14.1.el9_5", "5.14.0-427.13.1.el9_4 5.14.0-503.14.1.el9_5", "5.14.0-503.14.1.el9_5"},
		{"5.14.0-70.13.1.el9_0", "5.14.0-427.13.1.el9_4 5.14.0-503.14.1.el9_5", "5.14.0-427.13.1.el9_4 5.14.0-503.14.1.el9_5"},
	} {
		if got := observedVersion(tc.pin, tc.evr); got != tc.want {
			t.Errorf("observedVersion(%q, %q) = %q, want %q", tc.pin, tc.evr, got, tc.want)
		}
	}
}

func TestDnfReason(t *testing.T) {
	for in, want := range map[string]string{
		"User":            "user",
		"Weak Dependency": "weak-dependency",
		"External User":   "external-user",
		"dependency\n":    "dependency",
		"unknown":         "unknown",
		"":                "",
	} {
		if got := dnfReason(in); got != want {
			t.Errorf("dnfReason(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestDependencies(t *testing.T) {
	for _, tc := range []struct {
		out   string
		names []string
		want  []string
	}{
		// dnf 4, with the blank lines it prints between packages.
		{"tend-test-app\tuser\n\ntend-test-lib\tdependency\n\n", []string{"tend-test-app", "tend-test-lib"}, []string{"tend-test-lib"}},
		// dnf5; two arches of one package.
		{"a\tWeak Dependency\nb\tExternal User\nc\tDependency\nc\tDependency\n", []string{"a", "b", "c"}, []string{"a", "c"}},
		// repoquery matched tend-test-1.0 as a version of tend-test.
		{"tend-test\tdependency\n", []string{"tend-test-1.0"}, nil},
		{"", []string{"x"}, nil},
	} {
		if got := dependencies(tc.out, tc.names); !reflect.DeepEqual(got, tc.want) {
			t.Errorf("dependencies(%q, %q) = %q, want %q", tc.out, tc.names, got, tc.want)
		}
	}
}

func TestNeededBy(t *testing.T) {
	for _, tc := range []struct {
		out  string
		want []string
	}{
		// rpm 4.14 (EL8) and 6.1 (Fedora 45) print the same.
		{"error: Failed dependencies:\n\ttend-test-lib is needed by (installed) tend-test-app-1.0-1.noarch\n", []string{"tend-test-app-1.0-1.noarch"}},
		{"error: Failed dependencies:\n" +
			"\ttend-test is needed by (installed) tend-test-needy-1.0-1.noarch\n" +
			"\tlibfoo.so.1()(64bit) is needed by (installed) bar-2:1.0-1.el9.x86_64\n" +
			"\tlibfoo.so.1 is needed by (installed) bar-2:1.0-1.el9.x86_64\n" +
			"\t(foo if bar) is needed by (installed) baz-1-1.noarch\n",
			[]string{"bar-2:1.0-1.el9.x86_64", "baz-1-1.noarch", "tend-test-needy-1.0-1.noarch"}},
		{"error: package tend-test is not installed\n", nil},
		{"", nil},
	} {
		if got := neededBy(tc.out); !reflect.DeepEqual(got, tc.want) {
			t.Errorf("neededBy(%q) = %q, want %q", tc.out, got, tc.want)
		}
	}
}

func TestNameStarts(t *testing.T) {
	for name, want := range map[string][]string{
		"tend-test-1.0":   {"tend", "tend-test"},
		"tend-test-1.0-1": {"tend", "tend-test", "tend-test-1.0"},
		"gcc-c++":         {"gcc"},
		"bash":            nil,
		"a--b":            {"a", "a-"},
	} {
		if got := nameStarts(name); !reflect.DeepEqual(got, want) {
			t.Errorf("nameStarts(%q) = %q, want %q", name, got, want)
		}
	}
}

func TestNEVR(t *testing.T) {
	for _, tc := range []struct{ name, version, want string }{
		{"tend-test", "1.0-1", "tend-test-0:1.0-1"},
		{"tend-test", "1:2.0-1", "tend-test-1:2.0-1"},
	} {
		if got := nevr(tc.name, tc.version); got != tc.want {
			t.Errorf("nevr(%q, %q) = %q, want %q", tc.name, tc.version, got, tc.want)
		}
	}
}

func TestRPMFileEVR(t *testing.T) {
	for _, tc := range []struct {
		out, name, evr string
		ok             bool
	}{
		{"tend-test\t0\t1.0\t2\n", "tend-test", "1.0-2", true},
		{"tend-test\t1\t2.0\t1\n", "tend-test", "1:2.0-1", true},
		{"warning: /var/tmp/x.rpm: Header V4 RSA/SHA256 Signature, key ID 8483c65d: NOKEY\nx\t0\t1\t1.el9\n", "x", "1-1.el9", true},
		{"", "", "", false},
	} {
		name, evr, ok := rpmFileEVR(tc.out)
		if name != tc.name || evr != tc.evr || ok != tc.ok {
			t.Errorf("rpmFileEVR(%q) = %q, %q, %v", tc.out, name, evr, ok)
		}
	}
}

func TestNotNamedError(t *testing.T) {
	for _, tc := range []struct {
		t    takenFor
		want string
	}{
		{takenFor{providers: []string{"wget2-wget"}}, `no package is named "x"; wget2-wget provides it: set name to the package's own name`},
		{takenFor{providers: []string{"a", "b"}}, `no package is named "x"; a, b provide it: set name to the package's own name`},
		{takenFor{versions: []string{"tend-test"}}, `no package is named "x"; dnf read it as a version of tend-test: set name to the package's own name, and version to pin one`},
		{takenFor{}, `no package is named "x"`},
	} {
		if got := notNamedError("x", tc.t).Error(); got != tc.want {
			t.Errorf("%+v: %q, want %q", tc.t, got, tc.want)
		}
	}
}

func TestParseDnfHistory(t *testing.T) {
	for _, tc := range []struct {
		name, out string
		want      dnfTransaction
	}{
		{"dnf 4, a %pre failed", `Transaction ID : 3
Begin time     : Mon Dec 21 08:16:17 2026
Begin rpmdb    : 149:131051a478cabe2e3681cf1c461881601d89c7df
End time       : Mon Dec 21 08:16:17 2026 (0 seconds)
End rpmdb      : 150:71b713cd4cec2b72ea35e5c5862e57b23dbc6ce4
User           : root <root>
Return-Code    : Failure: 1
Releasever     : 8
Command Line   : -y --setopt=exit_on_lock=True --comment=tend 777 install tend-test-badpre
Comment        : tend 777
Packages Altered:
    Install tend-test-lib-1.0-1.noarch    @tend-test
 ** Install tend-test-badpre-1.0-1.noarch @tend-verify
Scriptlet output:
   1 error: %prein(tend-test-badpre-1.0-1.noarch) scriptlet failed, exit status 1
`, dnfTransaction{comment: "tend 777", installed: []dnfItem{
			{"tend-test-lib", "tend-test-lib-0:1.0-1.noarch"},
			{"tend-test-badpre", "tend-test-badpre-0:1.0-1.noarch"},
		}}},
		{"dnf 4, a downgrade", `Transaction ID : 4
Persistence    : Persist
Comment        : tend 12345
Packages Altered:
    Downgrade  tend-test-1.0-2.noarch   @tend-test
    Downgraded tend-test-1:2.0-1.noarch @@System
`, dnfTransaction{comment: "tend 12345", replaced: []dnfItem{{"tend-test", "tend-test-1:2.0-1.noarch"}}}},
		{"dnf 4, an upgrade and an obsoleted package", `Comment        :
Packages Altered:
    Upgrade    a-2.0-1.el9.x86_64 @baseos
    Upgraded   a-1.0-1.el9.x86_64 @@System
    Obsoleting b-2.0-1.el9.x86_64 @baseos
    Obsoleted  c-1.0-1.el9.x86_64 @@System
    Reason Change d-1.0-1.el9.x86_64 @baseos
`, dnfTransaction{replaced: []dnfItem{{"a", "a-0:1.0-1.el9.x86_64"}}}},
		{"dnf5, a %pre failed", `Transaction ID : 7
Begin time     : 2026-12-21 08:16:22
User           : 0 Super User <root>
Status         : Error
Releasever     : 45
Description    : dnf -y --comment=tend 777 install tend-test-badpre
Comment        : tend 777
Packages altered:
  Action  Package                         Reason     Repository
  Install tend-test-badpre-0:1.0-1.noarch User       tend-verify
  Install tend-test-lib-0:1.0-1.noarch    Dependency tend-test
`, dnfTransaction{comment: "tend 777", installed: []dnfItem{
			{"tend-test-badpre", "tend-test-badpre-0:1.0-1.noarch"},
			{"tend-test-lib", "tend-test-lib-0:1.0-1.noarch"},
		}}},
		{"dnf5, a downgrade, a reinstall, an obsoleted package", `Comment        : tend 12345
Packages altered:
  Action    Package                  Reason          Repository
  Downgrade tend-test-0:1.0-2.noarch User            tend-test
  Replaced  tend-test-1:2.0-1.noarch User            @System
  Reinstall r-0:1.0-1.noarch         Weak Dependency tend-test
  Replaced  r-0:1.0-1.noarch         Weak Dependency @System
  Install   b-0:2.0-1.fc45.x86_64    User            fedora
  Replaced  c-0:1.0-1.fc45.x86_64    User            @System

`, dnfTransaction{comment: "tend 12345",
			installed: []dnfItem{{"b", "b-0:2.0-1.fc45.x86_64"}},
			replaced:  []dnfItem{{"tend-test", "tend-test-1:2.0-1.noarch"}}}},
		{"empty", "", dnfTransaction{}},
	} {
		if got := parseDnfHistory(tc.out); !reflect.DeepEqual(got, tc.want) {
			t.Errorf("%s: %+v, want %+v", tc.name, got, tc.want)
		}
	}
}

func TestParseNEVRA(t *testing.T) {
	for in, want := range map[string]dnfItem{
		"tend-test-lib-1.0-1.noarch":           {"tend-test-lib", "tend-test-lib-0:1.0-1.noarch"},
		"tend-test-lib-0:1.0-1.noarch":         {"tend-test-lib", "tend-test-lib-0:1.0-1.noarch"},
		"vim-enhanced-2:9.1.083-5.el10.x86_64": {"vim-enhanced", "vim-enhanced-2:9.1.083-5.el10.x86_64"},
		"gcc-c++-11.5.0-2.el9.x86_64":          {"gcc-c++", "gcc-c++-0:11.5.0-2.el9.x86_64"},
		"@System":                              {},
		"x-1.0.noarch":                         {},
		"":                                     {},
	} {
		got, ok := parseNEVRA(in)
		if got != want || ok != (want != dnfItem{}) {
			t.Errorf("parseNEVRA(%q) = %+v, %v, want %+v", in, got, ok, want)
		}
	}
}

func TestUndoSteps(t *testing.T) {
	tx := dnfTransaction{
		installed: []dnfItem{{"lib", "lib-0:1.0-1.noarch"}, {"badpre", "badpre-0:1.0-1.noarch"}, {"lib", "lib-0:1.0-1.noarch"}},
		replaced:  []dnfItem{{"tend-test", "tend-test-1:2.0-1.noarch"}, {"a", "a-0:1.0-1.noarch"}},
	}
	// badpre's %pre failed: it is not installed. a's upgrade failed: the
	// old version is still there.
	remove, restore := undoSteps(tx, []string{"a-0:1.0-1.noarch", "lib-0:1.0-1.noarch", "tend-test-0:1.0-2.noarch"})
	if !reflect.DeepEqual(remove, []string{"lib-0:1.0-1.noarch"}) || !reflect.DeepEqual(restore, []string{"tend-test-1:2.0-1.noarch"}) {
		t.Fatalf("remove %q, restore %q", remove, restore)
	}
}

// fakeRPMHost puts fake dnf 4 and rpm commands first on PATH that work on
// a package database in dir/db: a file per installed package, named after
// it, holding its install reason. Every package is version 1.0-1, noarch.
// dir/provides/<capability> lists the packages providing a capability, and
// dir/needs/<package> (a name or NEVRA, as rpm -e is given it) the NEVRA of
// an installed package that needs it. dir/unused/<package> lists the
// dependencies dnf remove of it takes along. dnf
// install installs for each argument the package named in dir/takes/<argument>,
// else the first provider of it as a capability, else the package of that
// name, and writes the transaction, with its comment, to dir/history, which
// dnf history info prints. When dir/fails/<package> exists, the install
// installs the packages it lists, then fails, as when the package's %pre
// fails; when dir/unavailable/<argument> exists, it fails at once, as when
// no repository has it. dir/repos/<package> names the repository file it puts
// in dir/yum.repos.d. It returns the file the dnf commands that change the
// host are logged to, a line each.
func fakeRPMHost(t *testing.T) (dir, dnfLog string) {
	t.Helper()
	dir = t.TempDir()
	for _, d := range []string{"db", "provides", "needs", "takes", "fails", "unavailable", "unused", "repos", "yum.repos.d"} {
		if err := os.Mkdir(filepath.Join(dir, d), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	onPath(t, dir)
	dnfLog = filepath.Join(dir, "dnf.log")
	writeFiles(t, dir, map[string]string{
		"rpm": `#!/bin/sh
db=` + dir + `/db
case "$1" in
-q)
	format=$3
	shift 3
	case "$1" in --whatprovides) for p in $(cat ` + dir + `/provides/$2 2>/dev/null) $2; do test -e $db/$p && echo $p; done; exit 0 ;; esac
	missing=0
	for p in "$@"; do
		if ! test -e $db/$p; then echo "package $p is not installed"; missing=$((missing+1))
		elif test "$format" = "%{NAME}
"; then echo $p
		elif test "$format" = "%{NAME}-%{EPOCHNUM}:%{VERSION}-%{RELEASE}.%{ARCH}
"; then echo $p-0:1.0-1.noarch
		else printf '%s\t0\t1.0\t1\n' $p; fi
	done
	exit $missing ;;
-e)
	shift 3
	failed=
	for p in "$@"; do
		n=$(cat ` + dir + `/needs/$p 2>/dev/null) || continue
		case " $* " in *" $n "*|*" ${n%-1.0-1.noarch} "*) continue ;; esac
		test -n "$failed" || echo "error: Failed dependencies:"
		failed=1
		printf '\t%s is needed by (installed) %s\n' $p "$n"
	done
	test -z "$failed" || exit 1 ;;
esac
`,
		"dnf": `#!/bin/sh
d=` + dir + `
db=$d/db
shift 2
comment=
case "$1" in --comment=*) comment=${1#--comment=}; shift ;; esac
case "$1 $2" in "remove --assumeno") ;; makecache*|install*|remove*|mark*) echo "$*" >> ` + dnfLog + ` ;; esac
case "$1" in
install)
	shift
	for a in "$@"; do
		if test -e $d/unavailable/$a; then echo "No match for argument: $a"; echo "Error: Unable to find a match: $a"; exit 1; fi
	done
	new= failed=
	for a in "$@"; do
		p=${a%-0:1.0-1}
		if test -e $d/takes/$a; then p=$(cat $d/takes/$a); elif test -e $d/provides/$a; then p=$(head -1 $d/provides/$a); fi
		test -e $db/$p || new="$new $p"
	done
	test -n "$new" || exit 0
	printf 'Transaction ID : 1\nComment        : %s\nPackages Altered:\n' "$comment" > $d/history
	for p in $new; do
		if test -e $d/fails/$p; then
			for q in $(cat $d/fails/$p); do echo dependency > $db/$q; printf '    Install %s-1.0-1.noarch @fake\n' $q >> $d/history; done
			failed="$failed $p"
		else
			echo user > $db/$p
			test ! -e $d/repos/$p || touch $d/yum.repos.d/$(cat $d/repos/$p).repo
			printf '    Install %s-1.0-1.noarch @fake\n' $p >> $d/history
		fi
	done
	for p in $failed; do
		printf ' ** Install %s-1.0-1.noarch @fake\nScriptlet output:\n   1 error: %%prein(%s-1.0-1.noarch) scriptlet failed, exit status 1\n' $p $p >> $d/history
	done
	test -z "$failed" || { echo "Error: Transaction failed"; exit 1; } ;;
remove)
	shift; test "$1" = --noautoremove && shift
	if test "$1" = --assumeno; then
		shift
		echo "Removing:"
		for p in "$@"; do printf ' %s noarch 1.0-1 @fake 1 k\n' $p; done
		printf 'Removing unused dependencies:\n'
		for p in "$@"; do for u in $(cat $d/unused/$p 2>/dev/null); do printf ' %s noarch 1.0-1 @fake 1 k\n' $u; done; done
		printf '\nTransaction Summary\nOperation aborted.\n'
		exit 1
	fi
	for p in "$@"; do rm $db/${p%-0:1.0-1.noarch}; done ;;
mark) how=$2; shift 2; for p in "$@"; do case $how in install) echo user > $db/$p ;; remove) echo dependency > $db/$p ;; esac; done ;;
-q)
	case "$2" in
	history) cat $d/history 2>/dev/null; exit 0 ;;
	repoquery) shift 6; for p in "$@"; do test -e $db/$p && printf '%s\t%s\n' $p "$(cat $db/$p)"; done; exit 0 ;;
	esac ;;
esac
`,
	})
	for _, tool := range []string{"rpm", "dnf"} {
		if err := os.Chmod(filepath.Join(dir, tool), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	return dir, dnfLog
}

func writeFiles(t *testing.T, dir string, files map[string]string) {
	t.Helper()
	for name, content := range files {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

// dnfCalls returns the dnf commands that changed the fake host.
func dnfCalls(t *testing.T, log string) []string {
	t.Helper()
	if _, err := os.Stat(log); os.IsNotExist(err) {
		return nil
	}
	return readLines(t, log)
}

func TestDnfPackageCreate(t *testing.T) {
	t.Run("a capability is installed, then removed", func(t *testing.T) {
		dir, dnfLog := fakeRPMHost(t)
		writeFiles(t, dir, map[string]string{"provides/wget": "wget2-wget\n"})
		var logs []string
		_, err := dnfImpl{}.Create(busyCtx(context.Background(), &logs), &DnfPackageSpec{Name: "wget"}, nil)
		if err == nil || err.Error() != `no package is named "wget"; wget2-wget provides it: set name to the package's own name` {
			t.Fatalf("err %v", err)
		}
		want := []string{"makecache --refresh", "install wget", "remove --noautoremove wget2-wget-0:1.0-1.noarch"}
		if got := dnfCalls(t, dnfLog); !reflect.DeepEqual(got, want) {
			t.Fatalf("dnf %q, want %q", got, want)
		}
		if entries, _ := os.ReadDir(filepath.Join(dir, "db")); len(entries) != 0 {
			t.Fatalf("left installed: %v", entries)
		}
	})

	t.Run("a version of a package is installed, then removed", func(t *testing.T) {
		dir, dnfLog := fakeRPMHost(t)
		writeFiles(t, dir, map[string]string{"takes/tend-test-1.0": "tend-test"})
		var logs []string
		_, err := dnfImpl{}.Create(busyCtx(context.Background(), &logs), &DnfPackageSpec{Name: "tend-test-1.0"}, nil)
		if err == nil || !strings.Contains(err.Error(), "dnf read it as a version of tend-test") {
			t.Fatalf("err %v", err)
		}
		if got := dnfCalls(t, dnfLog); !reflect.DeepEqual(got, []string{"makecache --refresh", "install tend-test-1.0", "remove --noautoremove tend-test-0:1.0-1.noarch"}) {
			t.Fatalf("dnf %q", got)
		}
	})

	t.Run("a failed install is undone, with what it installed", func(t *testing.T) {
		dir, dnfLog := fakeRPMHost(t)
		writeFiles(t, dir, map[string]string{"fails/tend-test-badpre": "tend-test-lib\n"})
		var logs []string
		_, err := dnfImpl{}.Create(busyCtx(context.Background(), &logs), &DnfPackageSpec{Name: "tend-test-badpre"}, nil)
		if err == nil || !strings.Contains(err.Error(), "Error: Transaction failed") {
			t.Fatalf("err %v", err)
		}
		want := []string{"makecache --refresh", "install tend-test-badpre", "remove --noautoremove tend-test-lib-0:1.0-1.noarch"}
		if got := dnfCalls(t, dnfLog); !reflect.DeepEqual(got, want) {
			t.Fatalf("dnf %q, want %q", got, want)
		}
		if entries, _ := os.ReadDir(filepath.Join(dir, "db")); len(entries) != 0 {
			t.Fatalf("left installed: %v", entries)
		}
	})

	t.Run("an install that ran no transaction undoes none", func(t *testing.T) {
		dir, dnfLog := fakeRPMHost(t)
		// The last transaction is another's.
		writeFiles(t, dir, map[string]string{"unavailable/tend-test-missing": "", "db/tend-test-lib": "dependency\n",
			"history": "Comment        : tend 1\nPackages Altered:\n    Install tend-test-lib-1.0-1.noarch @fake\n"})
		var logs []string
		_, err := dnfImpl{}.Create(busyCtx(context.Background(), &logs), &DnfPackageSpec{Name: "tend-test-missing"}, nil)
		if err == nil || !strings.Contains(err.Error(), "No match for argument: tend-test-missing") {
			t.Fatalf("err %v", err)
		}
		if got := dnfCalls(t, dnfLog); !reflect.DeepEqual(got, []string{"makecache --refresh", "install tend-test-missing"}) {
			t.Fatalf("dnf %q", got)
		}
	})

	t.Run("an installed provider stays", func(t *testing.T) {
		dir, dnfLog := fakeRPMHost(t)
		writeFiles(t, dir, map[string]string{"provides/wget": "wget2-wget\n", "db/wget2-wget": "user\n"})
		var logs []string
		_, err := dnfImpl{}.Create(busyCtx(context.Background(), &logs), &DnfPackageSpec{Name: "wget"}, nil)
		if err == nil || !strings.Contains(err.Error(), "wget2-wget provides it") {
			t.Fatalf("err %v", err)
		}
		if got := dnfCalls(t, dnfLog); !reflect.DeepEqual(got, []string{"makecache --refresh", "install wget"}) {
			t.Fatalf("dnf %q", got)
		}
	})

	t.Run("a missing package is installed", func(t *testing.T) {
		_, dnfLog := fakeRPMHost(t)
		var logs []string
		if _, err := (dnfImpl{}).Create(busyCtx(context.Background(), &logs), &DnfPackageSpec{Name: "tend-test"}, nil); err != nil {
			t.Fatal(err)
		}
		if got := dnfCalls(t, dnfLog); !reflect.DeepEqual(got, []string{"makecache --refresh", "install tend-test"}) {
			t.Fatalf("dnf %q", got)
		}
	})

	t.Run("an adopted dependency is marked user-installed", func(t *testing.T) {
		dir, dnfLog := fakeRPMHost(t)
		writeFiles(t, dir, map[string]string{"db/tend-test-lib": "dependency\n"})
		var logs []string
		if _, err := (dnfImpl{}).Create(busyCtx(context.Background(), &logs), &DnfPackageSpec{Name: "tend-test-lib"}, &dnfObserved{}); err != nil {
			t.Fatal(err)
		}
		if got := dnfCalls(t, dnfLog); !reflect.DeepEqual(got, []string{"mark install tend-test-lib"}) {
			t.Fatalf("dnf %q", got)
		}
	})

	t.Run("absent fails while others need it", func(t *testing.T) {
		dir, dnfLog := fakeRPMHost(t)
		writeFiles(t, dir, map[string]string{"db/tend-test-lib": "dependency\n", "needs/tend-test-lib": "tend-test-app-1.0-1.noarch"})
		var logs []string
		_, err := dnfImpl{}.Create(busyCtx(context.Background(), &logs), &DnfPackageSpec{Name: "tend-test-lib", Absent: true}, &dnfObserved{})
		if err == nil || err.Error() != "tend-test-lib is needed by tend-test-app: remove those too, or drop absent" {
			t.Fatalf("err %v", err)
		}
		if got := dnfCalls(t, dnfLog); got != nil {
			t.Fatalf("dnf %q", got)
		}
	})

	t.Run("absent removes what needs it that is absent too", func(t *testing.T) {
		dir, dnfLog := fakeRPMHost(t)
		writeFiles(t, dir, map[string]string{"db/tend-test-lib": "dependency\n", "db/tend-test-app": "user\n", "needs/tend-test-lib": "tend-test-app-1.0-1.noarch"})
		var logs []string
		c := busyCtx(context.Background(), &logs)
		c.Declared = map[string]any{
			"dnf_package tend-test-lib": &DnfPackageSpec{Name: "tend-test-lib", Absent: true},
			"dnf_package tend-test-app": &DnfPackageSpec{Name: "tend-test-app", Absent: true},
		}
		_, err := dnfImpl{}.Create(c, &DnfPackageSpec{Name: "tend-test-lib", Absent: true}, &dnfObserved{})
		if err != nil {
			t.Fatal(err)
		}
		if got := dnfCalls(t, dnfLog); !reflect.DeepEqual(got, []string{"remove tend-test-lib tend-test-app"}) {
			t.Fatalf("dnf %q", got)
		}
	})

	t.Run("absent removes it", func(t *testing.T) {
		dir, dnfLog := fakeRPMHost(t)
		writeFiles(t, dir, map[string]string{"db/tend-test": "dependency\n"})
		var logs []string
		if _, err := (dnfImpl{}).Create(busyCtx(context.Background(), &logs), &DnfPackageSpec{Name: "tend-test", Absent: true}, &dnfObserved{}); err != nil {
			t.Fatal(err)
		}
		if got := dnfCalls(t, dnfLog); !reflect.DeepEqual(got, []string{"remove tend-test"}) {
			t.Fatalf("dnf %q", got)
		}
	})

	t.Run("absent and not installed", func(t *testing.T) {
		_, dnfLog := fakeRPMHost(t)
		var logs []string
		if _, err := (dnfImpl{}).Create(busyCtx(context.Background(), &logs), &DnfPackageSpec{Name: "tend-test", Absent: true}, &dnfObserved{Absent: true}); err != nil {
			t.Fatal(err)
		}
		if got := dnfCalls(t, dnfLog); got != nil {
			t.Fatalf("dnf %q", got)
		}
	})
}

// TestDnfPackageUpdate: absent switched on, or a package back after absent
// removed it, removes it again as its removal would.
func TestDnfPackageUpdate(t *testing.T) {
	for _, tc := range []struct {
		name     string
		files    map[string]string
		declared map[string]any
		dnf      []string
		err      string
	}{
		{name: "installed",
			files: map[string]string{"db/tend-test": "user\n"},
			dnf:   []string{"remove tend-test"}},
		{name: "a dependency another resource keeps",
			files:    map[string]string{"db/tend-test": "user\n", "db/tend-test-lib": "dependency\n"},
			declared: map[string]any{"dnf_package tend-test-lib": &DnfPackageSpec{Name: "tend-test-lib"}},
			dnf:      []string{"mark install tend-test-lib", "remove tend-test"}},
		{name: "needed",
			files: map[string]string{"db/tend-test": "user\n", "needs/tend-test": "tend-test-needy-1.0-1.noarch"},
			err:   "tend-test is needed by tend-test-needy: remove those too, or drop absent"},
		// cronie-anacron and cronie.
		{name: "needed by its own dependency",
			files: map[string]string{"db/tend-test": "user\n", "db/tend-test-cron": "dependency\n", "needs/tend-test": "tend-test-cron-1.0-1.noarch", "needs/tend-test-cron-1.0-1.noarch": "tend-test-1.0-1.noarch"},
			dnf:   []string{"remove tend-test tend-test-cron"}},
		{name: "its dependency needed by a package installed otherwise",
			files: map[string]string{"db/tend-test": "user\n", "db/tend-test-cron": "dependency\n", "db/tend-test-app": "user\n",
				"needs/tend-test": "tend-test-cron-1.0-1.noarch", "needs/tend-test-cron-1.0-1.noarch": "tend-test-app-1.0-1.noarch"},
			err: "tend-test is needed by tend-test-app: remove those too, or drop absent"},
		{name: "needed by a dependency the config keeps",
			files:    map[string]string{"db/tend-test": "user\n", "db/tend-test-cron": "dependency\n", "needs/tend-test": "tend-test-cron-1.0-1.noarch"},
			declared: map[string]any{"dnf_package tend-test-cron": &DnfPackageSpec{Name: "tend-test-cron"}},
			err:      "tend-test is needed by tend-test-cron: remove those too, or drop absent"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir, dnfLog := fakeRPMHost(t)
			writeFiles(t, dir, tc.files)
			var logs []string
			c := busyCtx(context.Background(), &logs)
			c.Declared = tc.declared
			err := (dnfImpl{}).Update(c, &DnfPackageSpec{Name: "tend-test", Absent: true}, dnfObserved{}, struct{}{})
			if (err == nil && tc.err != "") || (err != nil && err.Error() != tc.err) {
				t.Fatalf("err %v, want %q", err, tc.err)
			}
			if got := dnfCalls(t, dnfLog); !reflect.DeepEqual(got, tc.dnf) {
				t.Errorf("dnf %q, want %q", got, tc.dnf)
			}
		})
	}
}

func TestDnfPackageSetting(t *testing.T) {
	for _, absent := range []bool{true, false} {
		if got := DnfPackage.IsSetting(nil, &DnfPackageSpec{Name: "x", Absent: absent}); got != absent {
			t.Errorf("absent %v: setting %v", absent, got)
		}
	}
}

func TestDnfPackageDelete(t *testing.T) {
	for _, tc := range []struct {
		name     string
		files    map[string]string
		spec     DnfPackageSpec
		declared map[string]any // the config's resources, as Ctx.Declared
		dnf      []string
		logs     []string
		err      string // a substring of the error, or "" for none
	}{
		{name: "removable",
			files: map[string]string{"db/tend-test": "user\n"},
			dnf:   []string{"remove tend-test"}, logs: []string{"dnf remove tend-test"}},
		// Installed by hand since the plan was made: nothing is removed.
		{name: "needed",
			files: map[string]string{"db/tend-test": "user\n", "db/tend-test-needy": "user\n", "needs/tend-test": "tend-test-needy-1.0-1.noarch"},
			err:   "removing it also removes tend-test-needy, which is marked as installed by hand"},
		{name: "needed by one the config keeps",
			files:    map[string]string{"db/tend-test": "user\n", "db/tend-test-needy": "user\n", "needs/tend-test": "tend-test-needy-1.0-1.noarch"},
			declared: map[string]any{"dnf_package tend-test-needy": &DnfPackageSpec{Name: "tend-test-needy"}},
			dnf:      []string{"mark remove tend-test"},
			logs:     []string{"keeping tend-test: tend-test-needy needs it", "dnf mark remove tend-test"}},
		{name: "needed by one the config keeps absent",
			files:    map[string]string{"db/tend-test": "user\n", "db/tend-test-needy": "user\n", "needs/tend-test": "tend-test-needy-1.0-1.noarch"},
			declared: map[string]any{"dnf_package tend-test-needy": &DnfPackageSpec{Name: "tend-test-needy", Absent: true}},
			dnf:      []string{"remove tend-test"}, logs: []string{"removing tend-test takes along tend-test-needy", "dnf remove tend-test"}},
		// A dependency dnf installed with it needs it back (cronie-anacron
		// and cronie): dnf remove takes both.
		{name: "needed by its own dependency",
			files: map[string]string{"db/tend-test": "user\n", "db/tend-test-cron": "dependency\n", "needs/tend-test": "tend-test-cron-1.0-1.noarch"},
			dnf:   []string{"remove tend-test"}, logs: []string{"removing tend-test takes along tend-test-cron", "dnf remove tend-test"}},
		{name: "its dependency needed by a package installed otherwise",
			files: map[string]string{"db/tend-test": "user\n", "db/tend-test-cron": "dependency\n", "db/tend-test-app": "user\n",
				"needs/tend-test": "tend-test-cron-1.0-1.noarch", "needs/tend-test-cron-1.0-1.noarch": "tend-test-app-1.0-1.noarch"},
			err: "removing it also removes tend-test-app, which is marked as installed by hand"},
		{name: "needed by a dependency the config keeps",
			files:    map[string]string{"db/tend-test": "user\n", "db/tend-test-cron": "dependency\n", "needs/tend-test": "tend-test-cron-1.0-1.noarch"},
			declared: map[string]any{"dnf_package tend-test-cron": &DnfPackageSpec{Name: "tend-test-cron"}},
			dnf:      []string{"mark remove tend-test"},
			logs:     []string{"keeping tend-test: tend-test-cron needs it", "dnf mark remove tend-test"}},
		{name: "gone"},
		{name: "absent, gone", spec: DnfPackageSpec{Absent: true}},
		{name: "absent, back by hand", files: map[string]string{"db/tend-test": "user\n"}, spec: DnfPackageSpec{Absent: true}},
		// Another resource of the config manages a dependency: removal
		// keeps it, user-installed.
		{name: "a declared dependency",
			files: map[string]string{"db/tend-test": "user\n", "db/tend-test-lib": "dependency\n", "db/tend-test-app": "user\n"},
			declared: map[string]any{
				"dnf_package tend-test":      &DnfPackageSpec{Name: "tend-test"},
				"dnf_package tend-test-lib":  &DnfPackageSpec{Name: "tend-test-lib"},
				"dnf_package tend-test-app":  &DnfPackageSpec{Name: "tend-test-app"},
				"dnf_package tend-test-gone": &DnfPackageSpec{Name: "tend-test-gone"},
				"apt_package tend-test-x":    &AptPackageSpec{Name: "tend-test-x"},
			},
			dnf:  []string{"mark install tend-test-lib", "remove tend-test"},
			logs: []string{"dnf mark install tend-test-lib", "dnf remove tend-test"}},
		{name: "declared user-installed packages",
			files:    map[string]string{"db/tend-test": "user\n", "db/tend-test-lib": "user\n"},
			declared: map[string]any{"dnf_package tend-test-lib": &DnfPackageSpec{Name: "tend-test-lib"}},
			dnf:      []string{"remove tend-test"}, logs: []string{"dnf remove tend-test"}},
		// An absent resource wants the dependency gone: dnf takes it.
		{name: "a dependency declared absent",
			files:    map[string]string{"db/tend-test": "user\n", "db/tend-test-lib": "dependency\n"},
			declared: map[string]any{"dnf_package tend-test-lib": &DnfPackageSpec{Name: "tend-test-lib", Absent: true}},
			dnf:      []string{"remove tend-test"}, logs: []string{"dnf remove tend-test"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir, dnfLog := fakeRPMHost(t)
			writeFiles(t, dir, tc.files)
			tc.spec.Name = "tend-test"
			var logs []string
			c := busyCtx(context.Background(), &logs)
			c.Declared = tc.declared
			err := (dnfImpl{}).Delete(c, &tc.spec, struct{}{})
			if tc.err == "" && err != nil || tc.err != "" && (err == nil || !strings.Contains(err.Error(), tc.err)) {
				t.Fatalf("err %v, want %q", err, tc.err)
			}
			if got := dnfCalls(t, dnfLog); !reflect.DeepEqual(got, tc.dnf) {
				t.Errorf("dnf %q, want %q", got, tc.dnf)
			}
			if !reflect.DeepEqual(logs, tc.logs) {
				t.Errorf("logs %q, want %q", logs, tc.logs)
			}
		})
	}
}

func TestDnfRemoved(t *testing.T) {
	for name, tc := range map[string]struct {
		out  string
		want []string
	}{
		"dnf 4": {`Dependencies resolved.
================================================================================
 Package            Arch       Version                        Repository   Size
================================================================================
Removing:
 cronie             x86_64     1.5.2-10.el8                   @baseos     306 k
Removing dependent packages:
 google-noto-sans-inscriptional-parthian-fonts
                    noarch     20161022-7.el8.1               @appstream   21 k
Removing unused dependencies:
 cronie-anacron     x86_64     1.5.2-10.el8                   @baseos      46 k

Transaction Summary
================================================================================
Remove  3 Packages

Freed space: 373 k
Operation aborted.
`, []string{"cronie", "cronie-anacron", "google-noto-sans-inscriptional-parthian-fonts"}},
		"dnf5": {`Package         Arch   Version                           Repository      Size
Removing:
 cronie         x86_64 0:1.7.2-17.fc45                   fedora     305.3 KiB
Removing unused dependencies:
 crontabs       noarch 0:1.11^20190603git9e74f2d-11.fc45 fedora      20.8 KiB

Transaction Summary:
 Removing:           2 packages

After this operation, 376 KiB will be freed (install 0 B, remove 376 KiB).
Operation aborted by the user.
`, []string{"cronie", "crontabs"}},
		"protected": {`Error: 
 Problem: The operation would result in removing the following protected packages: systemd-udev
(try to add '--skip-broken' to skip uninstallable packages or '--nobest' to use not only best candidate packages)
`, nil},
	} {
		if got := dnfRemoved(tc.out); !reflect.DeepEqual(got, tc.want) {
			t.Errorf("%s: %q, want %q", name, got, tc.want)
		}
	}
}

// TestDnfPackageCheckRemovals: what the removals of one plan come to.
func TestDnfPackageCheckRemovals(t *testing.T) {
	needed := map[string]string{"db/lib": "user\n", "db/app": "user\n", "needs/lib": "app-1.0-1.noarch"}
	for _, tc := range []struct {
		name     string
		files    map[string]string
		declared map[string]any
		leaving  []string
		last     bool // they run after the config is applied
		want     []resource.RemovalCheck
	}{
		{name: "nothing goes along", files: map[string]string{"db/lib": "user\n"}, leaving: []string{"lib"},
			want: []resource.RemovalCheck{{}}},
		{name: "not installed", leaving: []string{"lib"}, want: []resource.RemovalCheck{{}}},
		{name: "needed by a package installed by hand", files: needed, leaving: []string{"lib"},
			want: []resource.RemovalCheck{{Problem: takesByHand("dnf_package", []string{"app"}), OrForget: true}}},
		{name: "which leaves too", files: needed, leaving: []string{"lib", "app"}, want: []resource.RemovalCheck{{}, {}}},
		{name: "which the config keeps absent", files: needed, leaving: []string{"lib"},
			declared: map[string]any{"dnf_package app": &DnfPackageSpec{Name: "app", Absent: true}},
			want:     []resource.RemovalCheck{{}}},
		{name: "which the config keeps", files: needed, leaving: []string{"lib"},
			declared: map[string]any{"dnf_package app": &DnfPackageSpec{Name: "app"}},
			want:     []resource.RemovalCheck{{}}},
		{name: "needed by a dependency", files: map[string]string{"db/lib": "user\n", "db/dep": "dependency\n", "needs/lib": "dep-1.0-1.noarch", "unused/lib": "dep\n"}, leaving: []string{"lib"},
			want: []resource.RemovalCheck{{Takes: []string{"dep"}}}},
		// Each is listed once, with the removal that takes it.
		{name: "unused dependencies", files: map[string]string{"db/a": "user\n", "db/b": "user\n", "db/x": "dependency\n", "db/y": "dependency\n", "db/z": "dependency\n", "unused/a": "x\ny\n", "unused/b": "y\nz\n"}, leaving: []string{"a", "b"},
			want: []resource.RemovalCheck{{Takes: []string{"x", "y"}}, {Takes: []string{"z"}}}},
		// The config wants x from now on, and x needs y.
		{name: "unused dependencies the config keeps", files: map[string]string{"db/a": "user\n", "db/x": "dependency\n", "db/y": "dependency\n", "db/z": "dependency\n", "unused/a": "x\ny\nz\n", "needs/y": "x-1.0-1.noarch"}, leaving: []string{"a"},
			declared: map[string]any{"dnf_package x": &DnfPackageSpec{Name: "x"}},
			want:     []resource.RemovalCheck{{Takes: []string{"z"}}}},
		// What replaces lib may serve app: only Delete can tell, unless it is
		// there already.
		{name: "replaced", files: needed, leaving: []string{"lib"}, last: true,
			declared: map[string]any{"dnf_package new": &DnfPackageSpec{Name: "new"}},
			want:     []resource.RemovalCheck{{}}},
		{name: "replaced by one installed already", files: map[string]string{"db/lib": "user\n", "db/app": "user\n", "db/new": "user\n", "needs/lib": "app-1.0-1.noarch"}, leaving: []string{"lib"}, last: true,
			declared: map[string]any{"dnf_package new": &DnfPackageSpec{Name: "new"}},
			want:     []resource.RemovalCheck{{Problem: takesByHand("dnf_package", []string{"app"}), OrForget: true}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir, dnfLog := fakeRPMHost(t)
			writeFiles(t, dir, tc.files)
			var logs []string
			c := busyCtx(context.Background(), &logs)
			c.Declared, c.RemovedLast = tc.declared, map[string]bool{}
			var specs []*DnfPackageSpec
			for _, name := range tc.leaving {
				specs = append(specs, &DnfPackageSpec{Name: name})
				c.RemovedLast["dnf_package "+name] = tc.last
			}
			got, err := dnfImpl{}.CheckRemovals(c, specs)
			if err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(got, tc.want) {
				t.Errorf("got %+v, want %+v", got, tc.want)
			}
			if calls := dnfCalls(t, dnfLog); calls != nil {
				t.Errorf("the check changed the host: %q", calls)
			}
		})
	}
}
