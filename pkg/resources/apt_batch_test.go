package resources

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
)

// fakeAptHost puts apt and dpkg tools first on PATH that work on a package
// database in dir: db/<package> holds the version of an installed package,
// repo/<package> the one apt installs, held/<package> says that one is on hold,
// and auto/<package> that apt has it as installed automatically.
// brings/<package> lists what it depends on or recommends: apt-get install
// installs that too, when repo has it. bad/<package> makes an install of the
// package, or of one that brings it, fail as a script does: "configure" leaves
// it broken (broken/<package>), and every apt-get install fails while it is;
// "unpack" leaves the others of the install unpacked (broken/<package>) until
// dpkg --configure. A .deb file is installed without a trace. It returns the
// file the commands that change the host are logged to.
func fakeAptHost(t *testing.T, repo ...string) (dir, log string) {
	t.Helper()
	dir = t.TempDir()
	log = filepath.Join(dir, "log")
	for _, d := range []string{"db", "repo", "held", "brings", "auto", "bad", "broken"} {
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
for n in $names; do test -z "$stop" -a -e repo/$n -a ! -e db/$n -a ! -e bad/$n || continue
	cat repo/$n > db/$n; touch auto/$n
done
test -z "$stop$(ls broken)" || { echo "E: Sub-process /usr/bin/dpkg returned an error code (1)"; exit 100; }`,
		"dpkg": `echo "configure" >> log
for f in broken/*; do n=${f#*/}
	for d in $n $(cat brings/$n); do test ! -e bad/$d || continue 2; done
	rm $f; echo 1.0 > db/$n
done`,
		"apt-mark": `shift 2
if test $1 = showauto; then shift; for n; do test ! -e auto/$n || echo $n; done; exit 0; fi
echo "$*" >> log
v=$1; shift
for a; do n=${a%%:*}; case $v in hold) touch held/$n;; unhold) rm -f held/$n;; manual) rm -f auto/$n;; esac; done`,
	}
	for name, body := range tools {
		script := "#!/bin/sh\nexec 2>/dev/null\ncd " + dir + "\n" + strings.ReplaceAll(body, "ARCH", runtime.GOARCH) + "\n"
		if err := os.WriteFile(filepath.Join(dir, name), []byte(script), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	onPath(t, dir)
	ownDpkgLock(t, dir)
	return dir, log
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
			files: map[string]string{"db/a1": "1.0", "auto/a1": ""},
			want:  []string{"manual a1", "install b1 c1"}},
		{name: "an unknown one", specs: []*AptPackageSpec{pkg("a1"), pkg("b1"), pkg("nonesuch"), pkg("c1")},
			want: []string{"install a1 b1"}, err: "nonesuch: unable to locate package nonesuch"},
		{name: "a version there is not", specs: []*AptPackageSpec{pkg("a1"), {Name: "b1", Version: "9"}, pkg("c1")},
			want: []string{"install a1 b1=9 c1", "install a1", "install b1=9"}, err: "b1: Version '9' for 'b1' was not found"},
		// The mark of what a package brings, once each is installed by itself,
		// is right before the apply can end at another.
		{name: "one an earlier one brings after a failure", specs: []*AptPackageSpec{pkg("a1"), pkg("b1"), {Name: "c1", Version: "9"}},
			files: map[string]string{"brings/a1": "b1"},
			want:  []string{"install a1 b1 c1=9", "install a1", "manual b1", "install c1=9"}, err: "c1: Version '9' for 'c1' was not found"},
		{name: "one after the failing one", specs: []*AptPackageSpec{pkg("a1"), {Name: "b1", Version: "9"}, pkg("c1"), pkg("d1")},
			files: map[string]string{"brings/a1": "c1 d1"},
			want:  []string{"install a1 b1=9 c1 d1", "install a1", "manual c1 d1", "install b1=9"}, err: "b1: Version '9' for 'b1' was not found"},
		{name: "one the failing one brings", specs: []*AptPackageSpec{pkg("a1"), {Name: "b1", Version: "9"}, pkg("c1")},
			files: map[string]string{"brings/a1": "c1", "bad/a1": "configure"},
			want:  []string{"install a1 b1=9 c1", "install a1", "manual c1"}, err: "a1: apt-get: exit status 100"},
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
			// As the engine does: a batch where one is to begin, then each,
			// up to the first error.
			batched, failed := 0, 0
			var err error
			for i, s := range tc.specs {
				if i >= batched && len(tc.specs)-i > 1 {
					n, _ := aptImpl{}.CreateBatch(c, tc.specs[i:])
					batched = i + n
				}
				lines, qerr := dpkgQuery(c, s.Name)
				if qerr != nil {
					t.Fatal(qerr)
				}
				var existing *aptObserved
				if anyInstalled(lines) {
					existing = &aptObserved{Hold: lines[0].held()}
					if s.Version != "" {
						existing.Version = lines[0].Version
					}
				}
				if _, err = (aptImpl{}).Create(c, s, existing); err != nil {
					failed = i
					break
				}
			}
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
