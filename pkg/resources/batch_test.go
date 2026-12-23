package resources

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/pimlicolabs/tendctl/pkg/resource"
)

// fakeAptHost puts apt and dpkg tools first on PATH that work on a package
// database in dir: db/<package> holds the version of an installed package,
// repo/<package> the one apt installs, and held/<package> says that one is on
// hold. While fails/<package> exists, an install of it does what apt does when
// its script fails: it installs the others, fails, and marks it pending, and
// every later install fails until that works. fails/<package> lists the
// packages it is a dependency of, which stay out with it. A .deb file is
// installed without a trace. It returns the file the apt-get install and apt-mark commands are logged to.
func fakeAptHost(t *testing.T, repo ...string) (dir, log string) {
	t.Helper()
	dir = t.TempDir()
	log = filepath.Join(dir, "log")
	for _, d := range []string{"db", "repo", "held", "fails"} {
		if err := os.Mkdir(filepath.Join(dir, d), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	for _, p := range repo {
		writeFiles(t, dir, map[string]string{"repo/" + p: "1.0"})
	}
	tools := map[string]string{
		"dpkg-query": `for n; do :; done
s=i; test -e held/$n && s=h
if test -e db/$n; then printf '%s\tARCH\t%si \t%s\n' $n $s "$(cat db/$n)"; elif test $s = h; then printf '%s\tARCH\thn \t\n' $n; else exit 1; fi`,
		"apt-cache": `for n; do :; done
test ! -e repo/$n || printf '%s:\n  Candidate: 1.0\n' $n`,
		"apt-get": `shift 4
test $1 = install || exit 0
while case $1 in install|-y|-q|--*) true;; -o) shift;; *) false;; esac; do shift; done
echo "install $*" >> log
case $1 in /*) exit 0;; esac
for a; do n=${a%%:*}; v=${a#*=}
	test "$v" = "$a" && v=1.0
	test "$(cat repo/$n)" = $v || { echo "E: Version '$v' for '$n' was not found"; exit 100; }
done
rc=0
for a; do n=${a%%:*}
	for f in fails/*; do test -e $f && for d in $(cat $f); do test $d != $n || { touch pending; continue 3; }; done; done
	if test -e fails/$n; then touch pending; else cat repo/$n > db/$n; fi
done
test ! -e pending || { echo "E: Sub-process /usr/bin/dpkg returned an error code (1)"; exit 100; }`,
		"apt-mark": `shift 2; echo "$*" >> log
n=${2%%:*}; case $1 in hold) touch held/$n;; unhold) rm -f held/$n;; esac`,
	}
	for name, body := range tools {
		script := "#!/bin/sh\ncd " + dir + "\n" + strings.ReplaceAll(body, "ARCH", runtime.GOARCH) + "\n"
		if err := os.WriteFile(filepath.Join(dir, name), []byte(script), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	onPath(t, dir)
	return dir, log
}

// createAll creates specs as the engine does, up to the first error: a batch
// where one is to begin, then each.
func createAll[S, O any](c *resource.Ctx, impl interface {
	resource.Impl[S, O, struct{}]
	resource.Batcher[S]
}, read func(s *S) *O, specs []*S) (failed int, err error) {
	batched := 0
	for i, s := range specs {
		if i >= batched && len(specs)-i > 1 {
			n, _ := impl.CreateBatch(c, specs[i:])
			batched = i + n
		}
		if _, err := impl.Create(c, s, read(s)); err != nil {
			return i, err
		}
	}
	return -1, nil
}

func TestAptPackageBatch(t *testing.T) {
	pkg := func(name string) *AptPackageSpec { return &AptPackageSpec{Name: name} }
	for _, tc := range []struct {
		name  string
		specs []*AptPackageSpec
		files map[string]string
		want  []string // the commands, without the architecture
		err   string   // "<package>: <a part of its error>"
		logs  []string // among them
	}{
		{name: "all", specs: []*AptPackageSpec{pkg("a1"), pkg("b1"), pkg("c1")},
			want: []string{"install a1 b1 c1"}, logs: []string{"installed together with a1"}},
		{name: "a version", specs: []*AptPackageSpec{pkg("a1"), {Name: "b1", Version: "1.0"}, pkg("c1")},
			want: []string{"install a1 b1=1.0 c1"}},
		{name: "a hold", specs: []*AptPackageSpec{pkg("a1"), {Name: "b1", Hold: true}, pkg("c1")},
			want: []string{"install a1 b1 c1", "hold b1"}},
		{name: "one on hold before it is installed", specs: []*AptPackageSpec{pkg("a1"), pkg("b1"), pkg("c1"), pkg("d1"), pkg("e1")},
			files: map[string]string{"held/c1": ""},
			want:  []string{"install a1 b1", "unhold c1", "install c1", "install d1 e1"}},
		{name: "a file", specs: []*AptPackageSpec{pkg("a1"), pkg("b1"), {Name: "c1", Deb: "/c1.deb"}},
			want: []string{"install a1 b1", "install /c1.deb"}},
		{name: "one an earlier package brought", specs: []*AptPackageSpec{pkg("a1"), pkg("b1"), pkg("c1")},
			files: map[string]string{"db/a1": "1.0"},
			want:  []string{"install b1 c1"}},
		{name: "an unknown one", specs: []*AptPackageSpec{pkg("a1"), pkg("b1"), pkg("nonesuch"), pkg("c1")},
			want: []string{"install a1 b1"}, err: "nonesuch: unable to locate package nonesuch"},
		{name: "a version there is not", specs: []*AptPackageSpec{pkg("a1"), {Name: "b1", Version: "9"}, pkg("c1")},
			want: []string{"install a1 b1=9 c1", "install a1", "install b1=9"}, err: "b1: Version '9' for 'b1' was not found"},
		{name: "one that fails", specs: []*AptPackageSpec{pkg("a1"), pkg("b1"), pkg("c1")},
			files: map[string]string{"fails/b1": ""},
			want:  []string{"install a1 b1 c1", "install b1"}, err: "b1: returned an error code",
			logs: []string{"apt-get install failed: going on with one package at a time", "installed by the apt-get install that failed"}},
		{name: "the last fails", specs: []*AptPackageSpec{pkg("a1"), pkg("b1")},
			files: map[string]string{"fails/b1": ""},
			want:  []string{"install a1 b1", "install b1"}, err: "b1: apt-get: exit status 100"},
		{name: "a dependency of one fails", specs: []*AptPackageSpec{pkg("a1"), pkg("b1"), pkg("c1")},
			files: map[string]string{"fails/dep": "b1"},
			want:  []string{"install a1 b1 c1", "install b1"}, err: "b1: apt-get: exit status 100"},
		{name: "one that is none of them is broken", specs: []*AptPackageSpec{pkg("a1"), pkg("b1")},
			files: map[string]string{"pending": ""},
			want:  []string{"install a1 b1", "install b1"}, err: "b1: b1 is installed, but another package"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir, log := fakeAptHost(t, "a1", "b1", "c1", "d1", "e1")
			writeFiles(t, dir, tc.files)
			var logs []string
			c := busyCtx(context.Background(), &logs)
			failed, err := createAll(c, aptImpl{}, func(s *AptPackageSpec) *aptObserved {
				lines, err := dpkgQuery(c, s.Name)
				if err != nil {
					t.Fatal(err)
				}
				if !anyInstalled(lines) {
					return nil
				}
				return &aptObserved{Hold: lines[0].held(), Version: map[bool]string{true: lines[0].Version}[s.Version != ""]}
			}, tc.specs)
			if tc.err == "" && err != nil {
				t.Fatal(err)
			}
			if name, part, _ := strings.Cut(tc.err, ": "); tc.err != "" && (err == nil || tc.specs[failed].Name != name || !strings.Contains(err.Error(), part)) {
				t.Errorf("spec %d: err %v, want %q", failed, err, tc.err)
			}
			var got []string
			for _, l := range readLines(t, log) {
				got = append(got, strings.ReplaceAll(l, ":"+runtime.GOARCH, ""))
			}
			if !slices.Equal(got, tc.want) {
				t.Errorf("commands\n got %q\nwant %q", got, tc.want)
			}
			for _, l := range tc.logs {
				if !slices.Contains(logs, l) {
					t.Errorf("logs %q, want %q", logs, l)
				}
			}
		})
	}
}

func TestDnfPackageBatch(t *testing.T) {
	pkg := func(name string) *DnfPackageSpec { return &DnfPackageSpec{Name: name} }
	for _, tc := range []struct {
		name  string
		specs []*DnfPackageSpec
		files map[string]string
		want  []string
		err   string // "<package>: <a part of its error>"
	}{
		{name: "all", specs: []*DnfPackageSpec{pkg("a"), {Name: "b", Version: "1.0-1"}, pkg("c")},
			want: []string{"makecache --refresh", "install a b-0:1.0-1 c"}},
		{name: "one an earlier package brought", specs: []*DnfPackageSpec{pkg("a"), pkg("b"), pkg("c")},
			files: map[string]string{"db/a": "dependency"},
			want:  []string{"mark install a", "makecache --refresh", "install b c"}},
		{name: "one there is not", specs: []*DnfPackageSpec{pkg("a"), pkg("b"), pkg("c")},
			files: map[string]string{"unavailable/b": ""},
			want:  []string{"makecache --refresh", "install a b c", "install a", "install b"}, err: "b: Unable to find a match: b"},
		{name: "one that fails", specs: []*DnfPackageSpec{pkg("a"), pkg("b"), pkg("c")},
			files: map[string]string{"fails/b": "lib"},
			want: []string{"makecache --refresh", "install a b c", "remove --noautoremove a-0:1.0-1.noarch lib-0:1.0-1.noarch c-0:1.0-1.noarch",
				"install a", "install b", "remove --noautoremove lib-0:1.0-1.noarch"}, err: "b: Transaction failed"},
		{name: "a capability", specs: []*DnfPackageSpec{pkg("a"), pkg("wget")},
			files: map[string]string{"provides/wget": "wget2-wget\n"},
			want: []string{"makecache --refresh", "install a wget", "remove --noautoremove a-0:1.0-1.noarch wget2-wget-0:1.0-1.noarch",
				"install a", "install wget", "remove --noautoremove wget2-wget-0:1.0-1.noarch"}, err: `wget: no package is named "wget"`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir, log := fakeRPMHost(t)
			writeFiles(t, dir, tc.files)
			var logs []string
			c := busyCtx(context.Background(), &logs)
			failed, err := createAll(c, dnfImpl{}, func(s *DnfPackageSpec) *dnfObserved {
				evr, ok, err := rpmInstalled(c, s.Name)
				if err != nil {
					t.Fatal(err)
				}
				if !ok {
					return nil
				}
				return &dnfObserved{Version: observedVersion(s.Version, evr)}
			}, tc.specs)
			if tc.err == "" && err != nil {
				t.Fatal(err)
			}
			if name, part, _ := strings.Cut(tc.err, ": "); tc.err != "" && (err == nil || tc.specs[failed].Name != name || !strings.Contains(err.Error(), part)) {
				t.Errorf("spec %d: err %v, want %q", failed, err, tc.err)
			}
			if got := dnfCalls(t, log); !slices.Equal(got, tc.want) {
				t.Errorf("commands\n got %q\nwant %q", got, tc.want)
			}
		})
	}
}
