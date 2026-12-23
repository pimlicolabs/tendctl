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
// repo/<package> the one apt installs, held/<package> says that one is on hold,
// and brings/<package> lists what it depends on or recommends. bad/<package>
// makes an install of the package, or of one that brings it, fail as a script
// does: "configure" leaves it broken (broken/<package>), and every apt-get
// install fails while it is; "unpack" leaves the others of the install unpacked
// (broken/<package>) until dpkg --configure. A .deb file is installed without a
// trace. It returns the file the commands that change the host are logged to.
func fakeAptHost(t *testing.T, repo ...string) (dir, log string) {
	t.Helper()
	dir = t.TempDir()
	log = filepath.Join(dir, "log")
	for _, d := range []string{"db", "repo", "held", "brings", "bad", "broken"} {
		if err := os.Mkdir(filepath.Join(dir, d), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	for _, p := range repo {
		writeFiles(t, dir, map[string]string{"repo/" + p: "1.0"})
	}
	tools := map[string]string{
		"dpkg-query": `for n; do :; done
show() { s=i; test -e held/$1 && s=h
	if test -e broken/$1; then printf '%s\tARCH\t%sF \t1.0\n' $1 $s
	elif test -e db/$1; then printf '%s\tARCH\t%si \t%s\n' $1 $s "$(cat db/$1)"
	elif test $s = h; then printf '%s\tARCH\thn \t\n' $1; else return 1; fi; }
case $n in -*) for f in db/* broken/*; do show ${f#*/}; done; exit 0;; esac
show $n`,
		"apt-cache": `for n; do :; done
case $* in *" depends "*) n=${n%%:*}; echo $n; for d in $(cat brings/$n); do echo "  Recommends: $d"; echo $d; done; exit 0;; esac
test ! -e repo/$n || printf '%s:\n  Candidate: 1.0\n' $n`,
		"apt-get": `shift 4
test $1 = install || exit 0
while case $1 in install|-y|-q|--*) true;; -o) shift;; *) false;; esac; do shift; done
echo "install $*" >> log
case $1 in /*) exit 0;; esac
names=
for a; do n=${a%%:*}; v=${a#*=}; names="$names $n $(cat brings/$n)"
	test "$v" = "$a" && v=1.0
	test "$(cat repo/$n)" = $v || { echo "E: Version '$v' for '$n' was not found"; exit 100; }
done
stop=
for n in $names; do case $(cat bad/$n) in unpack) stop=1;; configure) touch broken/$n;; esac; done
for a; do n=${a%%:*}; test -e db/$n && continue
	case $(cat bad/$n) in ?*) continue;; esac
	if test -n "$stop"; then touch broken/$n; else rm -f broken/$n; cat repo/$n > db/$n; fi
done
test -z "$stop$(ls broken)" || { echo "E: Sub-process /usr/bin/dpkg returned an error code (1)"; exit 100; }`,
		"dpkg": `echo "configure" >> log
for f in broken/*; do n=${f#*/}
	for d in $n $(cat brings/$n); do test ! -e bad/$d || continue 2; done
	rm $f; echo 1.0 > db/$n
done`,
		"apt-mark": `shift 2; echo "$*" >> log
n=${2%%:*}; case $1 in hold) touch held/$n;; unhold) rm -f held/$n;; esac`,
	}
	for name, body := range tools {
		script := "#!/bin/sh\nexec 2>/dev/null\ncd " + dir + "\n" + strings.ReplaceAll(body, "ARCH", runtime.GOARCH) + "\n"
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
		{name: "one whose script fails", specs: []*AptPackageSpec{pkg("a1"), pkg("b1"), pkg("c1")},
			files: map[string]string{"bad/b1": "configure"},
			want:  []string{"install a1 b1 c1", "configure", "install b1"}, err: "b1: returned an error code",
			logs: []string{"installed by the apt-get install that failed"}},
		{name: "the last one's script fails", specs: []*AptPackageSpec{pkg("a1"), pkg("b1")},
			files: map[string]string{"bad/b1": "configure"},
			want:  []string{"install a1 b1", "configure", "install b1"}, err: "b1: apt-get: exit status 100"},
		{name: "one that cannot be unpacked", specs: []*AptPackageSpec{pkg("a1"), pkg("b1"), pkg("c1")},
			files: map[string]string{"bad/b1": "unpack"},
			want:  []string{"install a1 b1 c1", "configure", "install b1"}, err: "b1: apt-get: exit status 100"},
		{name: "a dependency that cannot be unpacked", specs: []*AptPackageSpec{pkg("a1"), pkg("b1"), pkg("c1")},
			files: map[string]string{"bad/dep": "unpack", "brings/b1": "dep"},
			want:  []string{"install a1 b1 c1", "configure", "install b1"}, err: "b1: apt-get: exit status 100"},
		{name: "a recommended one is broken", specs: []*AptPackageSpec{pkg("a1"), pkg("b1"), pkg("c1")},
			files: map[string]string{"bad/dep": "configure", "brings/b1": "dep"},
			want:  []string{"install a1 b1 c1", "configure", "install b1"}, err: "b1: b1 is installed, but another package is broken"},
		{name: "one none of them brought is broken", specs: []*AptPackageSpec{pkg("a1"), pkg("b1")},
			files: map[string]string{"broken/other": "", "bad/other": "configure"},
			want:  []string{"install a1 b1", "configure", "install b1"}, err: "b1: b1 is installed, but another package is broken"},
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
		{name: "a file", specs: []*DnfPackageSpec{pkg("a"), pkg("b"), {Name: "c", RPM: "/c.rpm"}},
			want: []string{"makecache --refresh", "install a b"}, err: "c: /c.rpm"},
		{name: "one that brings a repository", specs: []*DnfPackageSpec{pkg("a"), pkg("release"), pkg("z")},
			files: map[string]string{"repos/release": "extra"},
			want: []string{"makecache --refresh", "install a release z", "remove --noautoremove a-0:1.0-1.noarch release-0:1.0-1.noarch z-0:1.0-1.noarch",
				"install a", "install release", "install z"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir, log := fakeRPMHost(t)
			defer func(dirs []string) { dnfRepoDirs = dirs }(dnfRepoDirs)
			dnfRepoDirs = []string{filepath.Join(dir, "yum.repos.d")}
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
