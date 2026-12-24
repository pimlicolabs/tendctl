package resources

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"golang.org/x/sys/unix"

	"github.com/pimlicolabs/tendctl/pkg/resource"
)

func TestSELinuxFileContextNormalize(t *testing.T) {
	for _, s := range []SELinuxFileContextSpec{
		{Path: "/srv/www(/.*)?", Type: "httpd_sys_content_t"},
		{Path: "/opt/app/bin/app", Type: "bin_t"},
		{Path: "/var/www/html/[^/]+/cache(/.*)?", Type: "httpd_cache_t"},
		{Path: "/w.*", Type: "var_t"},
		{Path: "/srv/x(/.*)?", Type: "<<none>>"},
		{Path: "/srv/x(/.*)?", Type: "blk.file_t"},
		{Path: "/data/containers", Equal: "/var/lib/containers"},
		{Path: "/data/my.app", Equal: "/var/lib/app"},
		{Path: "/srv/(www|web)(/.*)?", Type: "var_t"},
		{Path: "/srv/x[|]y", Type: "var_t"},
		{Path: `/srv/x\|y`, Type: "var_t"},
		{Path: "/srv/x/.*", Type: "var_t"},
		{Path: "/srv/./x", Type: "var_t"},
	} {
		want := s
		if err := s.Normalize(); err != nil {
			t.Errorf("%+v: %v", want, err)
		} else if s != want {
			t.Errorf("%+v became %+v", want, s)
		}
	}
	for _, tc := range []struct {
		s    SELinuxFileContextSpec
		want string
	}{
		{SELinuxFileContextSpec{Path: "srv/x", Type: "var_t"}, `path "srv/x" must be absolute`},
		{SELinuxFileContextSpec{Path: "/srv/x/", Type: "var_t"}, `path "/srv/x/" must not end with "/"`},
		{SELinuxFileContextSpec{Path: "/srv/a b", Type: "var_t"}, `path "/srv/a b" must not contain whitespace`},
		{SELinuxFileContextSpec{Path: "/srv/a\tb", Equal: "/x"}, `must not contain whitespace`},
		{SELinuxFileContextSpec{Path: "/srv/(?=x)", Type: "var_t"}, `path "/srv/(?=x)": error parsing regexp`},
		{SELinuxFileContextSpec{Path: `/srv/(a)\1`, Type: "var_t"}, `error parsing regexp: invalid escape sequence`},
		{SELinuxFileContextSpec{Path: "/.*", Type: "var_t"}, `path "/.*" must start with a fixed directory, such as "/srv/www(/.*)?"`},
		{SELinuxFileContextSpec{Path: "/(srv|data)/x", Type: "var_t"}, `must start with a fixed directory`},
		{SELinuxFileContextSpec{Path: "(?i)/x", Type: "var_t"}, `path "(?i)/x" must be absolute`},
		{SELinuxFileContextSpec{Path: "/(?i)x", Type: "var_t"}, `must start with a fixed directory`},
		// libselinux looks up clean paths only.
		{SELinuxFileContextSpec{Path: "//srv/x(/.*)?", Type: "var_t"}, `path "//srv/x(/.*)?" must start with a clean path, without "//", "." or ".." components`},
		{SELinuxFileContextSpec{Path: "/srv//x(/.*)?", Type: "var_t"}, `must start with a clean path`},
		{SELinuxFileContextSpec{Path: "/srv//x", Type: "var_t"}, `must start with a clean path`},
		{SELinuxFileContextSpec{Path: `/srv/\.\./x(/.*)?`, Type: "var_t"}, `must start with a clean path`},
		{SELinuxFileContextSpec{Path: `/srv/x/\.`, Type: "var_t"}, `must start with a clean path`},
		// libselinux anchors "^" + spec + "$", without a group.
		{SELinuxFileContextSpec{Path: "/srv/a(/.*)?|/srv/b(/.*)?", Type: "var_t"}, `path "/srv/a(/.*)?|/srv/b(/.*)?" must keep "|" inside a group, such as "/srv/(www|web)(/.*)?"`},
		{SELinuxFileContextSpec{Path: "/srv/a|b", Type: "var_t"}, `must keep "|" inside a group`},
		{SELinuxFileContextSpec{Path: "/srv/x|", Type: "var_t"}, `must keep "|" inside a group`},
		{SELinuxFileContextSpec{Path: "/srv/x"}, `set type, such as "httpd_sys_content_t", or equal`},
		{SELinuxFileContextSpec{Path: "/srv/x", Type: "var_t", Equal: "/var"}, `set type or equal, not both`},
		{SELinuxFileContextSpec{Path: "/srv/x", Type: "<<None>>"}, `type "<<None>>" must be an SELinux type, such as "httpd_sys_content_t", or "<<none>>"`},
		{SELinuxFileContextSpec{Path: "/srv/x", Type: "x;y"}, `type "x;y" must be an SELinux type`},
		{SELinuxFileContextSpec{Path: "/srv/x", Type: "-t"}, `type "-t" must be an SELinux type`},
		{SELinuxFileContextSpec{Path: "/", Equal: "/srv"}, `with equal, path cannot be "/"`},
		{SELinuxFileContextSpec{Path: "/srv/x(/.*)?", Equal: "/var/www"}, `with equal, path "/srv/x(/.*)?" is a plain path, not a regular expression`},
		{SELinuxFileContextSpec{Path: "/srv/x*", Equal: "/var/www"}, `is a plain path, not a regular expression`},
		{SELinuxFileContextSpec{Path: "/srv/x", Equal: "/srv/x"}, `equal "/srv/x" is path itself`},
		{SELinuxFileContextSpec{Path: "/srv/../x", Equal: "/var/www"}, `path "/srv/../x" is not clean; write "/x"`},
		{SELinuxFileContextSpec{Path: "/srv/x", Equal: "var/www"}, `equal: path "var/www" must be absolute`},
		{SELinuxFileContextSpec{Path: "/srv/x", Equal: "/var/www/"}, `equal: path "/var/www/" is not clean; write "/var/www"`},
		{SELinuxFileContextSpec{Path: "/srv/x", Equal: "/var/a b"}, `equal "/var/a b" must not contain whitespace`},
		// equal takes a directory, not path's regular expressions.
		{SELinuxFileContextSpec{Path: "/srv/x", Equal: "/var/www(/.*)?"}, `equal "/var/www(/.*)?" is a plain path, not a regular expression`},
		{SELinuxFileContextSpec{Path: "/srv/x", Equal: "/var/ww[w]"}, `equal "/var/ww[w]" is a plain path, not a regular expression`},
	} {
		err := tc.s.Normalize()
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%+v: got %v, want %q", tc.s, err, tc.want)
		}
	}
}

func TestSELinuxFileContextType(t *testing.T) {
	if !SELinuxFileContext.Triggerable() || SELinuxFileContext.ClaimsPath || SELinuxFileContext.DeletesBeforeReplace() {
		t.Fatal("selinux_file_context is triggerable, claims no path and replaces create-first")
	}
	s := SELinuxFileContextSpec{Path: "/srv/www(/.*)?", Type: "httpd_sys_content_t"}
	if got := (selinuxFileContextImpl{}).ID(&s); got != "/srv/www(/.*)?" {
		t.Fatalf("ID %q", got)
	}
}

func TestLocalType(t *testing.T) {
	content := `# This file is auto-generated by libsemanage
# Do not edit directly.

/srv/www(/.*)?    system_u:object_r:httpd_sys_content_t:s0
/srv/www(/.*)?/up    system_u:object_r:httpd_sys_rw_content_t:s0
/srv/www -d system_u:object_r:etc_t:s0
/srv/file -- system_u:object_r:etc_t:s0
/srv/none(/.*)?    <<none>>
/srv/mls    system_u:object_r:var_t:s0:c0.c1023
`
	for _, tc := range []struct{ spec, want string }{
		{"/srv/www(/.*)?", "httpd_sys_content_t"},
		{"/srv/www(/.*)?/up", "httpd_sys_rw_content_t"},
		{"/srv/www", ""},  // a directory mapping only
		{"/srv/file", ""}, // a regular file mapping only
		{"/srv/none(/.*)?", "<<none>>"},
		{"/srv/mls", "var_t"},
		{"/srv/ww", ""},
		{"/srv/www(/.*)", ""},
	} {
		got, err := localType(content, tc.spec)
		if err != nil || got != tc.want {
			t.Errorf("%s: %q, %v; want %q", tc.spec, got, err, tc.want)
		}
	}
	if _, err := localType("/srv/x bad\n", "/srv/x"); err == nil || !strings.Contains(err.Error(), `unexpected context "bad"`) {
		t.Errorf("a context without a type: %v", err)
	}
	if got, err := localType("", "/srv/x"); err != nil || got != "" {
		t.Errorf("empty: %q, %v", got, err)
	}
}

func TestParseSubs(t *testing.T) {
	content := `# comment
/var/run /run

/home-inst           /home
  /var/home	/home
/only-one
#/commented /out
`
	want := [][2]string{{"/var/run", "/run"}, {"/home-inst", "/home"}, {"/var/home", "/home"}}
	if got := parseSubs(content); !slices.Equal(got, want) {
		t.Fatalf("got %q", got)
	}
}

func TestAliasedPath(t *testing.T) {
	fedora := [][2]string{{"/var/run", "/run"}, {"/usr/lib64", "/usr/lib"}, {"/etc/extensions/*", "/"}}
	el8 := [][2]string{{"/run", "/var/run"}, {"/usr/lib64", "/usr/lib"}}
	for _, tc := range []struct {
		path  string
		equal bool
		subs  [][2]string
		want  string
	}{
		{"/var/run/x(/.*)?", false, fedora, `/var/run/x(/.*)? is under /var/run, which SELinux labels as /run: write "/run/x(/.*)?"`},
		{"/run/x(/.*)?", false, fedora, ""},
		{"/run/x(/.*)?", false, el8, `/run/x(/.*)? is under /run, which SELinux labels as /var/run: write "/var/run/x(/.*)?"`},
		{"/var/run/x(/.*)?", false, el8, ""},
		{"/run", false, el8, ""},
		{"/run(/.*)?", false, el8, ""},
		{"/usr/lib64/app", true, fedora, `/usr/lib64/app is under /usr/lib64, which SELinux labels as /usr/lib: write "/usr/lib/app"`},
		{"/usr", true, fedora, "/usr would contain the equivalence /usr/lib64 /usr/lib"},
		{"/usr(/.*)?", false, fedora, ""},
		{"/usr/lib64", true, fedora, ""},
		{"/usr/lib", true, fedora, ""},
		{"/srv/x", true, fedora, ""},
	} {
		err := aliasedPath(tc.path, tc.equal, tc.subs)
		got := ""
		if err != nil {
			got = err.Error()
		}
		if got != tc.want {
			t.Errorf("%s (equal %t): got %q, want %q", tc.path, tc.equal, got, tc.want)
		}
	}
}

// TestLocalEquivalence: a local equivalence fails the apply, without
// advice to map its substitute, which is another tree.
func TestLocalEquivalence(t *testing.T) {
	local := [][2]string{{"/srv/web", "/var/www"}}
	for _, tc := range []struct {
		path  string
		equal bool
		want  string
	}{
		{"/srv/web/html(/.*)?", false, "/srv/web/html(/.*)? is under /srv/web, which a local equivalence labels as /var/www, so a mapping there never applies: remove that equivalence first, in an apply before this one"},
		{"/srv/web", false, ""},
		{"/srv/web", true, ""}, // its own
		{"/srv/webx/a", false, ""},
		{"/srv", true, "/srv would contain the local equivalence /srv/web /var/www: remove that equivalence first, in an apply before this one"},
		{"/srv(/.*)?", false, ""},
	} {
		err := localEquivalence(tc.path, tc.equal, local)
		got := ""
		if err != nil {
			got = err.Error()
		}
		if got != tc.want {
			t.Errorf("%s (equal %t): got %q, want %q", tc.path, tc.equal, got, tc.want)
		}
	}
}

// TestEquivalenceKey: the path libselinux matches for a file, as
// selabel_sub_key makes it.
func TestEquivalenceKey(t *testing.T) {
	el9 := fcEquivalences{
		dist:  [][2]string{{"/run", "/var/run"}, {"/run/lock", "/var/lock"}, {"/run/systemd/system", "/usr/lib/systemd/system"}, {"/sysroot/tmp", "/tmp"}, {"/etc/extensions/*", "/"}, {"/x/*/y", "/z"}},
		local: [][2]string{{"/data/run", "/run"}, {"/srv/web", "/var/www"}},
	}
	for in, want := range map[string]string{
		"/run":                        "/var/run",
		"/run/app/a":                  "/var/run/app/a",
		"/runx/a":                     "/runx/a",
		"/run/lock/x":                 "/var/lock/x", // the last line first
		"/run/systemd/system/a":       "/usr/lib/systemd/system/a",
		"/srv/web/html":               "/var/www/html",
		"/srv/web":                    "/var/www",
		"/data/run/app":               "/var/run/app", // local, then the policy's
		"/etc/extensions/app/usr/bin": "/usr/bin",     // "*" is one component
		"/etc/extensions/app":         "/etc/extensions/app",
		"/etc/extensions":             "/etc/extensions",
		"/x/a/y/b":                    "/z/b",
		"/x/a/b/y":                    "/x/a/b/y",
		"/x//y":                       "/x//y",
		"/srv/www":                    "/srv/www",
	} {
		if got := el9.key(in); got != want {
			t.Errorf("key(%q) = %q, want %q", in, got, want)
		}
	}
}

// semanageModel applies fcontext commands to one path's customization, as
// semanage does: -a -t adds or modifies the mapping, -d removes the
// equivalence if there is one and the mapping otherwise, -a -e adds an
// equivalence.
func semanageModel(l fcontextLocal, args []string) (fcontextLocal, error) {
	switch {
	case len(args) == 5 && args[1] == "-a" && args[2] == "-t":
		l.Type = args[3]
	case len(args) == 3 && args[1] == "-d":
		switch {
		case l.Equal != "":
			l.Equal = ""
		case l.Type != "":
			l.Type = ""
		default:
			return l, errors.New("File context for x is not defined")
		}
	case len(args) == 5 && args[1] == "-a" && args[2] == "-e":
		if l.Equal != "" {
			return l, errors.New("Equivalence class for x already exists")
		}
		l.Equal = args[3]
	default:
		return l, fmt.Errorf("unexpected command %q", args)
	}
	return l, nil
}

func runModel(t *testing.T, l fcontextLocal, cmds [][]string) fcontextLocal {
	t.Helper()
	for _, args := range cmds {
		if args[0] != "fcontext" || args[len(args)-1] != "/srv/x" {
			t.Fatalf("command %q", args)
		}
		var err error
		if l, err = semanageModel(l, args); err != nil {
			t.Fatalf("%q on %+v: %v", args, l, err)
		}
	}
	return l
}

func TestFcontextCommands(t *testing.T) {
	states := map[string]fcontextLocal{
		"none":   {},
		"type":   {Type: "a_t"},
		"type2":  {Type: "b_t"},
		"nonetp": {Type: "<<none>>"},
		"equal":  {Equal: "/e"},
		"equal2": {Equal: "/f"},
		"both":   {Type: "a_t", Equal: "/e"},
		"both2":  {Type: "b_t", Equal: "/f"},
	}
	for cn, cur := range states {
		for wn, want := range states {
			t.Run(cn+"-"+wn, func(t *testing.T) {
				cmds := fcontextCommands("/srv/x", cur, want)
				if got := runModel(t, cur, cmds); got != want {
					t.Fatalf("%q took %+v to %+v", cmds, cur, got)
				}
				if cur == want && len(cmds) > 0 {
					t.Fatalf("converged, yet %q", cmds)
				}
				// A failure after the first k commands: the commands from
				// there back to cur put it back.
				for k := range cmds {
					now := runModel(t, cur, cmds[:k])
					if got := runModel(t, now, fcontextCommands("/srv/x", now, cur)); got != cur {
						t.Fatalf("after %q, putting back gave %+v", cmds[:k], got)
					}
				}
			})
		}
	}
	// Adding comes first, so a rejected type changes nothing.
	got := fcontextCommands("/srv/x", fcontextLocal{Equal: "/e"}, fcontextLocal{Type: "a_t"})
	want := [][]string{{"fcontext", "-a", "-t", "a_t", "/srv/x"}, {"fcontext", "-d", "/srv/x"}}
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Fatalf("equal to type: %q", got)
	}
}

func TestMayHold(t *testing.T) {
	for _, tc := range []struct {
		prefix, dir string
		want        bool
	}{
		{"/srv/www", "/srv", true},
		{"/srv/www", "/srv/www", true},
		{"/srv/www", "/srv/www2", true}, // "/srv/www.*" matches in it
		{"/srv/www", "/srv/other", false},
		{"/srv/www", "/srv/ww", false},
		{"/srv/", "/srv/a", true},
		{"/srv/", "/srv/a/b", true},
		{"/srv/", "/srvx", false},
		{"/var/lib/app", "/var/lib", true},
		{"/var/lib/app", "/var/lib/other", false},
		{"/w", "/www", true},
		{"/w", "/bin", false},
		{"/srv/www", "/", true},
	} {
		if got := mayHold(tc.prefix, tc.dir); got != tc.want {
			t.Errorf("mayHold(%q, %q) = %t", tc.prefix, tc.dir, got)
		}
	}
}

func TestCovered(t *testing.T) {
	root := t.TempDir()
	for _, f := range []string{"srv/www/a", "srv/www/sub/b.php", "srv/www2/c", "srv/other/x.php", "srv/other/deep/y.php", "srv/z.php", "srv/nl/n\nl.php"} {
		p := filepath.Join(root, f)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, nil, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink(filepath.Join(root, "srv/www"), filepath.Join(root, "srv/lnk")); err != nil {
		t.Fatal(err)
	}
	r := regexp.QuoteMeta(root)
	for _, tc := range []struct {
		spec string
		want []string
	}{
		// One root, not entered.
		{r + "/srv/www(/.*)?", []string{"/srv/www"}},
		// Every match.
		{r + `/srv/other/.*\.php`, []string{"/srv/other/deep/y.php", "/srv/other/x.php"}},
		{r + `/srv/.*\.php`, []string{"/srv/nl/n\nl.php", "/srv/other/deep/y.php", "/srv/other/x.php", "/srv/www/sub/b.php", "/srv/z.php"}},
		// Links are not followed: lnk/sub/b.php is not matched.
		{r + `/srv/(www|lnk)/sub/b\.php`, []string{"/srv/www/sub/b.php"}},
		// A link that matches is a root.
		{r + `/srv/lnk(/.*)?`, []string{"/srv/lnk"}},
		{r + "/srv/www.*", []string{"/srv/www", "/srv/www2"}},
		// "." matches a newline, as libselinux's PCRE2_DOTALL.
		{r + `/srv/nl/.*\.php`, []string{"/srv/nl/n\nl.php"}},
		{r + "/srv/missing(/.*)?", nil},
		{r + "/nothere/x(/.*)?", nil},
	} {
		s := SELinuxFileContextSpec{Path: tc.spec, Type: "var_t"}
		got, err := s.covered()
		if err != nil {
			t.Fatalf("%s: %v", tc.spec, err)
		}
		var want []string
		for _, w := range tc.want {
			want = append(want, root+w)
		}
		if !slices.Equal(got, want) {
			t.Errorf("%s: got %q, want %q", tc.spec, got, want)
		}
	}

	// A directory in the root: the walk starts from /, and goes no deeper
	// than its other directories.
	top := SELinuxFileContextSpec{Path: "/usr(/.*)?", Type: "var_t"}
	if got, err := top.covered(); err != nil || !slices.Equal(got, []string{"/usr"}) {
		t.Errorf("in the root: %q, %v", got, err)
	}

	eq := SELinuxFileContextSpec{Path: filepath.Join(root, "srv/www"), Equal: "/var/www"}
	if got, err := eq.covered(); err != nil || !slices.Equal(got, []string{eq.Path}) {
		t.Errorf("equal: %q, %v", got, err)
	}
	eq.Path = filepath.Join(root, "srv/lnk")
	if got, err := eq.covered(); err != nil || !slices.Equal(got, []string{eq.Path}) {
		t.Errorf("equal on a link: %q, %v", got, err)
	}
	eq.Path = filepath.Join(root, "missing")
	if got, err := eq.covered(); err != nil || got != nil {
		t.Errorf("equal, missing: %q, %v", got, err)
	}
}

// TestMatchingPaths: paths an equivalence puts under the spec are covered,
// as libselinux matches the path with the equivalence substituted.
func TestMatchingPaths(t *testing.T) {
	root := t.TempDir()
	for _, f := range []string{"run/app/a", "run/app/sub/b", "run/other/c", "data/containers/foo/d", "var/lib/containers/foo/e", "var/lib/containers/bar", "etc/extensions/ext/usr/bin/tool", "srv/www/in/f"} {
		p := filepath.Join(root, f)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, nil, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	// /var/run is a link to /run, as on every host.
	if err := os.Symlink("../run", filepath.Join(root, "var/run")); err != nil {
		t.Fatal(err)
	}
	r := regexp.QuoteMeta(root)
	eq := fcEquivalences{
		// EL8 and EL9 label /run as /var/run.
		dist:  [][2]string{{root + "/run", root + "/var/run"}, {root + "/etc/extensions/*", root}},
		local: [][2]string{{root + "/data/containers", root + "/var/lib/containers"}, {root + "/srv/www/in", root + "/srv/www"}},
	}
	for _, tc := range []struct {
		spec string
		eq   fcEquivalences
		want []string
	}{
		// Through the policy's equivalence: the files are under /run.
		{r + "/var/run/app(/.*)?", eq, []string{"/run/app"}},
		// Without it, the link is not followed: restorecon resolves links,
		// so the spec labels nothing.
		{r + "/var/run/app(/.*)?", fcEquivalences{}, nil},
		// A local equivalence: both trees.
		{r + "/var/lib/containers/foo(/.*)?", eq, []string{"/var/lib/containers/foo", "/data/containers/foo"}},
		{r + "/var/lib/containers(/.*)?", eq, []string{"/var/lib/containers", "/data/containers"}},
		// A wildcard equivalence.
		{r + "/usr/bin/tool", eq, []string{"/etc/extensions/ext/usr/bin/tool"}},
		// An equivalence inside a match is covered by it already.
		{r + "/srv/www(/.*)?", eq, []string{"/srv/www"}},
	} {
		prefix, _ := regexp.MustCompile(tc.spec).LiteralPrefix()
		s := SELinuxFileContextSpec{Path: tc.spec, Type: "var_t"}
		got, err := matchingPaths(s.anchored(), prefix, tc.eq)
		if err != nil {
			t.Fatalf("%s: %v", tc.spec, err)
		}
		var want []string
		for _, w := range tc.want {
			want = append(want, root+w)
		}
		if !slices.Equal(got, want) {
			t.Errorf("%s: got %q, want %q", tc.spec, got, want)
		}
	}
}

func TestProbePaths(t *testing.T) {
	for _, tc := range []struct {
		spec  string
		roots []string
		local []fcSpec
		want  []string
	}{
		{"/srv/www(/.*)?", nil, nil, []string{"/srv/www"}},
		{"/srv/www(/.*)?", []string{"/srv/www"}, nil, []string{"/srv/www"}},
		{"/opt/app/bin/app", nil, nil, []string{"/opt/app/bin/app"}},
		{`/srv/x/.*\.php`, []string{"/srv/x/a.php"}, nil, []string{"/srv/x/a.php"}},
		{"/srv/([^/]*/)?rsync(/.*)?", []string{"/srv/a/rsync"}, nil, []string{"/srv/a/rsync"}},
		{"/srv/www.*", []string{"/srv/www2"}, nil, []string{"/srv/www2", "/srv/www"}},
		// "/srv/x/" is no file's path: libselinux looks up "/srv/x".
		{"/srv/x/.*", []string{"/srv/x/a"}, nil, []string{"/srv/x/a"}},
		{"/srv/x/.*", nil, nil, nil},
		// A more specific local mapping is meant to win at its paths.
		{`/srv/x/.*\.php`, []string{"/srv/x/a.php", "/srv/x/up/b.php"}, []fcSpec{{spec: `/srv/x/up/.*\.php`}}, []string{"/srv/x/a.php"}},
		{"/srv/x/.*", []string{"/srv/x/a", "/srv/x/up"}, []fcSpec{{spec: "/srv/x/up(/.*)?"}}, []string{"/srv/x/a"}},
		{"/srv/x(/.*)?", []string{"/srv/x"}, []fcSpec{{spec: "/srv/x"}}, nil},
		{"/srv/x(/.*)?", []string{"/srv/x"}, []fcSpec{{spec: "/srv/x/up(/.*)?"}, {spec: "/srv/x(/.*)?"}}, []string{"/srv/x"}},
		// A less specific one, or one as specific, is not.
		{"/srv/x/up(/.*)?", []string{"/srv/x/up"}, []fcSpec{{spec: "/srv/x(/.*)?"}, {spec: "/srv/x/u[p](/.*)?"}, {spec: "/srv/x/(up)(/.*)?"}}, []string{"/srv/x/up"}},
	} {
		s := SELinuxFileContextSpec{Path: tc.spec, Type: "var_t"}
		if got := s.probePaths(tc.roots, s.innerMappings(tc.local), fcEquivalences{}); !slices.Equal(got, tc.want) {
			t.Errorf("%s %q %v: got %q, want %q", tc.spec, tc.roots, tc.local, got, tc.want)
		}
	}
	// Through an equivalence: /data/x is labeled as /srv/x.
	s := SELinuxFileContextSpec{Path: "/srv/x(/.*)?", Type: "var_t"}
	eq := fcEquivalences{local: [][2]string{{"/data/x", "/srv/x"}}}
	if got := s.probePaths([]string{"/srv/x", "/data/x"}, s.innerMappings([]fcSpec{{spec: "/srv/x"}}), eq); len(got) != 0 {
		t.Errorf("through an equivalence: %q", got)
	}
}

// TestFcSpecificity: SELinux's fc_sort order, least specific first.
func TestFcSpecificity(t *testing.T) {
	for _, tc := range []struct {
		less, more fcSpec
	}{
		{fcSpec{spec: "/srv/x(/.*)?"}, fcSpec{spec: "/srv/x"}},
		{fcSpec{spec: "/srv/x/up/a/b/c/d(/.*)?"}, fcSpec{spec: "/srv/x"}},
		{fcSpec{spec: "/srv/x(/.*)?"}, fcSpec{spec: "/srv/x/up(/.*)?"}},
		{fcSpec{spec: `/srv/x/.*`}, fcSpec{spec: `/srv/x/up/.*\.php`}},
		{fcSpec{spec: "/srv/x/.*"}, fcSpec{spec: "/srv/x/.*.php"}},
		{fcSpec{spec: "/srv/x(/.*)?"}, fcSpec{spec: "/srv/x(/.*)?", fileType: true}},
		// An escape counts once, and does not end the fixed start.
		{fcSpec{spec: `/srv/my.app(/.*)?`}, fcSpec{spec: `/srv/my\.app(/.*)?`}},
	} {
		if a, b := fcSpecificity(tc.less.spec, tc.less.fileType), fcSpecificity(tc.more.spec, tc.more.fileType); slices.Compare(a, b) >= 0 {
			t.Errorf("%+v (%v) is not less specific than %+v (%v)", tc.less, a, tc.more, b)
		}
	}
	if a, b := fcSpecificity("/srv/a(/.*)?", false), fcSpecificity("/srv/b(/.*)?", false); slices.Compare(a, b) != 0 {
		t.Errorf("as specific: %v, %v", a, b)
	}
	// One Go cannot compile is left out.
	s := SELinuxFileContextSpec{Path: "/srv/x(/.*)?", Type: "var_t"}
	if got := s.innerMappings([]fcSpec{{spec: "/srv/x/(?=a)b(/.*)?"}, {spec: "/srv/x/up(/.*)?"}}); len(got) != 1 || !got[0].MatchString("/srv/x/up/f") {
		t.Errorf("inner: %v", got)
	}
}

func TestParseLocalSpecs(t *testing.T) {
	content := `# This file is auto-generated by libsemanage
/srv/www(/.*)?    system_u:object_r:httpd_sys_content_t:s0
/srv/x/a -d system_u:object_r:etc_t:s0

/srv/n    <<none>>
`
	want := []fcSpec{{spec: "/srv/www(/.*)?"}, {spec: "/srv/x/a", fileType: true}, {spec: "/srv/n"}}
	if got := parseLocalSpecs(content); !slices.Equal(got, want) {
		t.Fatalf("got %+v", got)
	}
}

// TestMappingUnder: an equivalence of path would keep a local mapping under
// it from ever applying.
func TestMappingUnder(t *testing.T) {
	specs := []fcSpec{{spec: "/srv/web2(/.*)?"}, {spec: "/srv/web(/.*)?"}, {spec: "/srv/web/html(/.*)?"}}
	err := mappingUnder("/srv/web", specs)
	if want := "/srv/web would contain the local mapping /srv/web/html(/.*)?, which never applies under an equivalence: remove that mapping first, in an apply before this one"; err == nil || err.Error() != want {
		t.Fatalf("got %v", err)
	}
	if err := mappingUnder("/srv/web", specs[:2]); err != nil {
		t.Fatalf("beside and on path: %v", err)
	}
}

// TestEquivalentToAnother: what is under an equivalence of the config fails
// the plan, whichever of the two the plan comes to first.
func TestEquivalentToAnother(t *testing.T) {
	web := &SELinuxFileContextSpec{Path: "/srv/web", Equal: "/var/www"}
	for _, tc := range []struct {
		other SELinuxFileContextSpec
		want  string
	}{
		{SELinuxFileContextSpec{Path: "/srv/web/up(/.*)?", Type: "etc_t"}, `/srv/web/up(/.*)? is under /srv/web, which another selinux_file_context labels as /var/www, so a mapping there never applies: write "/var/www/up(/.*)?", or drop one of them`},
		{SELinuxFileContextSpec{Path: "/srv/web/up", Equal: "/var/lib"}, "/srv/web/up is under /srv/web, which another selinux_file_context labels as /var/www, and SELinux allows no equivalence inside another: drop one of them"},
		{SELinuxFileContextSpec{Path: "/srv/web(/.*)?", Type: "etc_t"}, ""},
		{SELinuxFileContextSpec{Path: "/srv/web2", Equal: "/var/www"}, ""},
		{SELinuxFileContextSpec{Path: "/srv", Type: "etc_t"}, ""},
	} {
		c := &resource.Ctx{Declared: map[string]any{"selinux_file_context a": web, "selinux_file_context b": &tc.other, "file /srv/web/f": &FileSpec{Path: "/srv/web/f"}}}
		for _, s := range []*SELinuxFileContextSpec{web, &tc.other} {
			got := ""
			if err := s.equivalentToAnother(s.others(c)); err != nil {
				got = err.Error()
			}
			if got != tc.want {
				t.Errorf("%s beside %s: %q, want %q", tc.other.Path, web.Path, got, tc.want)
			}
		}
	}
}

// TestContested: two mappings, neither more specific, that both label a path
// from the top would take turns winning there.
func TestContested(t *testing.T) {
	spec := func(path string) *SELinuxFileContextSpec { return &SELinuxFileContextSpec{Path: path, Type: "etc_t"} }
	sites, apps := spec("/srv/(www|web)(/.*)?"), spec("/srv/(web|api)(/.*)?")
	for _, tc := range []struct {
		name    string
		s, o    *SELinuxFileContextSpec
		covered []string
		c       resource.Ctx
		local   []fcSpec
		eq      fcEquivalences
		want    string
	}{
		{name: "exists", s: sites, o: apps, covered: []string{"/srv/www", "/srv/web"}, want: "/srv/web"},
		{name: "no shared path yet", s: sites, o: apps, covered: []string{"/srv/www"}},
		{name: "made by the config", s: sites, o: apps, c: resource.Ctx{Managed: map[string]bool{"/srv/web": true, "/srv/web/a": true}}, want: "/srv/web"},
		{name: "in a shared path", s: sites, o: apps, c: resource.Ctx{Managed: map[string]bool{"/srv/web/a": true}}},
		{name: "leaves the config", s: sites, o: apps, c: resource.Ctx{Managed: map[string]bool{"/srv/web": true}, Leaving: map[string]bool{"/srv/web": true}}},
		{name: "the fixed start", s: spec("/srv/www(/.*)?"), o: spec("/srv/www(/.+)?"), want: "/srv/www"},
		{name: "a more specific one has it", s: sites, o: apps, covered: []string{"/srv/web"}, local: []fcSpec{{spec: "/srv/web(/.*)?"}}},
		{name: "through an equivalence", s: sites, o: apps, covered: []string{"/data"}, eq: fcEquivalences{local: [][2]string{{"/data", "/srv/web"}}}, want: "/data"},
	} {
		err := tc.s.contested(&tc.c, tc.covered, []*SELinuxFileContextSpec{tc.o}, []*SELinuxFileContextSpec{tc.o}, tc.local, tc.eq)
		if tc.want == "" && err != nil || tc.want != "" && (err == nil || !strings.Contains(err.Error(), tc.s.Path+" and "+tc.o.Path+" both match "+tc.want+", and")) {
			t.Errorf("%s: %v", tc.name, err)
		}
	}
}

func TestParseMatchpathcon(t *testing.T) {
	out := "/srv/www\tsystem_u:object_r:httpd_sys_content_t:s0\nmatchpathcon: a warning\n/srv/a b\t<<none>>\n/srv/x\tsystem_u:object_r:var_t:s0\n"
	got, err := parseMatchpathcon(out, []string{"/srv/www", "/srv/a b", "/srv/x"})
	if err != nil || !slices.Equal(got, []string{"system_u:object_r:httpd_sys_content_t:s0", "<<none>>", "system_u:object_r:var_t:s0"}) {
		t.Fatalf("got %q, %v", got, err)
	}
	if _, err := parseMatchpathcon("/srv/www\tsystem_u:object_r:var_t:s0\n", []string{"/srv/www", "/srv/y"}); err == nil || !strings.Contains(err.Error(), "no context for /srv/y") {
		t.Fatalf("a missing line: %v", err)
	}
}

func TestRelabelLines(t *testing.T) {
	out := `Would relabel /srv/www from unconfined_u:object_r:var_t:s0 to unconfined_u:object_r:httpd_sys_content_t:s0
Would relabel /srv/www/a b from unconfined_u:object_r:var_t:s0 to unconfined_u:object_r:httpd_sys_content_t:s0
/srv/www/c not reset as customized by admin to unconfined_u:object_r:container_file_t:s0
restorecon: Warning no default label for /srv/www/x
 Would relabel /indented
Relabeled /srv/www/d from a to b
`
	if got := relabelLines(out, "Would relabel "); len(got) != 2 || got[1] != "Would relabel /srv/www/a b from unconfined_u:object_r:var_t:s0 to unconfined_u:object_r:httpd_sys_content_t:s0" {
		t.Fatalf("would relabel: %q", got)
	}
	if got := relabelLines(out, "Relabeled "); len(got) != 1 {
		t.Fatalf("relabeled: %q", got)
	}
	if got := relabelLines("", "Relabeled "); got != nil {
		t.Fatalf("empty: %q", got)
	}
}

func TestGlobEscape(t *testing.T) {
	if got := globEscape("/etc/ext/*/a?", "*"); got != `/etc/ext/*/a\?` {
		t.Errorf("keeping *: %q", got)
	}
	for in, want := range map[string]string{
		"/srv/www":         "/srv/www",
		"/srv/a b":         "/srv/a b",
		"/srv/st*r":        `/srv/st\*r`,
		"/srv/q?x":         `/srv/q\?x`,
		"/srv/br[a]":       `/srv/br\[a\]`,
		"/srv/c{1,2}":      `/srv/c\{1,2\}`,
		`/srv/bs\x`:        `/srv/bs\\x`,
		"/srv/~x/naïve.md": "/srv/~x/naïve.md",
	} {
		if got := globEscape(in, ""); got != want {
			t.Errorf("globEscape(%q) = %q, want %q", in, got, want)
		}
	}
}

// TestLabeledWith: the paths under roots whose label has one of the types,
// links not followed. A user attribute stands in for security.selinux.
func TestLabeledWith(t *testing.T) {
	root := labeledTree(t, map[string]string{
		"a":         "system_u:object_r:custom_t:s0",
		"a/x":       "unconfined_u:object_r:custom_t:s0:c1,c2",
		"a/y":       "system_u:object_r:other_t:s0",
		"a/z":       "",
		"a/w":       "system_u:object_r:custom2_t:s0",
		"b":         "system_u:object_r:custom_t:s0",
		"outside/w": "system_u:object_r:custom_t:s0",
	})
	if err := os.Symlink(filepath.Join(root, "outside"), filepath.Join(root, "a/link")); err != nil {
		t.Fatal(err)
	}
	got, err := labeledWith([]string{filepath.Join(root, "a"), filepath.Join(root, "b"), filepath.Join(root, "missing")}, []string{"custom_t", "custom2_t"})
	want := []labeledPath{{filepath.Join(root, "a"), "custom_t"}, {filepath.Join(root, "a/w"), "custom2_t"}, {filepath.Join(root, "a/x"), "custom_t"}, {filepath.Join(root, "b"), "custom_t"}}
	if err != nil || !slices.Equal(got, want) {
		t.Fatalf("got %q, %v; want %q", got, err, want)
	}
}

// labeledTree makes files, or a directory for "a", under a temporary
// directory, with labels in a user attribute that stands in for
// security.selinux, and returns the directory.
func labeledTree(t *testing.T, labels map[string]string) string {
	t.Helper()
	const attr = "user.tend-test-label"
	labelAs(t, attr)
	root := t.TempDir()
	for _, p := range slices.Sorted(maps.Keys(labels)) {
		full := filepath.Join(root, p)
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if p == "a" {
			if err := os.Mkdir(full, 0o755); err != nil {
				t.Fatal(err)
			}
		} else if err := os.WriteFile(full, nil, 0o644); err != nil {
			t.Fatal(err)
		}
		if labels[p] != "" {
			if err := unix.Setxattr(full, attr, []byte(labels[p]+"\x00"), 0); err != nil {
				t.Skipf("user extended attributes: %v", err)
			}
		}
	}
	return root
}

// fakeMatchpathcon puts a matchpathcon first on PATH that gives each path
// the type types holds for it, var_t otherwise.
func fakeMatchpathcon(t *testing.T, dir string, types map[string]string) {
	t.Helper()
	var table strings.Builder
	for p, typ := range types {
		fmt.Fprintf(&table, "%s %s\n", p, typ)
	}
	if err := os.WriteFile(filepath.Join(dir, "types"), []byte(table.String()), 0o644); err != nil {
		t.Fatal(err)
	}
	fakeTool(t, dir, "matchpathcon", `for p in "$@"; do
  t=$(awk -v p="$p" '$1 == p { print $2 }' `+filepath.Join(dir, "types")+`)
  printf '%s\tsystem_u:object_r:%s:s0\n' "$p" "${t:-var_t}"
done
`)
	onPath(t, dir)
}

// TestCustomFromFileContexts: a customizable type that the file contexts
// give, or that is the resource's own, came from them; one set by hand to
// another type did not.
func TestCustomFromFileContexts(t *testing.T) {
	root := labeledTree(t, map[string]string{
		"a":   "system_u:object_r:custom_t:s0",
		"a/x": "system_u:object_r:custom_t:s0",
		"a/y": "system_u:object_r:custom2_t:s0",
		"a/z": "system_u:object_r:other_t:s0",
	})
	a, x, y := filepath.Join(root, "a"), filepath.Join(root, "a/x"), filepath.Join(root, "a/y")
	fakeMatchpathcon(t, t.TempDir(), map[string]string{a: "custom_t", x: "mapped_t", y: "mapped_t"})
	c := &resource.Ctx{Context: context.Background()}
	custom := []string{"custom_t", "custom2_t"}
	got, err := customFromFileContexts(c, []string{a}, custom, "")
	if want := []labeledPath{{a, "custom_t"}}; err != nil || !slices.Equal(got, want) {
		t.Fatalf("got %q, %v; want %q", got, err, want)
	}
	got, err = customFromFileContexts(c, []string{a}, custom, "custom2_t")
	if want := []labeledPath{{a, "custom_t"}, {y, "custom2_t"}}; err != nil || !slices.Equal(got, want) {
		t.Fatalf("own custom2_t: got %q, %v; want %q", got, err, want)
	}
	if got, err := customFromFileContexts(c, []string{a}, nil, "custom_t"); err != nil || got != nil {
		t.Fatalf("no customizable types: %q, %v", got, err)
	}
}

// TestRelabelForces: of the paths whose customizable type came from the
// file contexts, those they now give another type are relabeled with
// restorecon -F; then the roots are relabeled as usual.
func TestRelabelForces(t *testing.T) {
	dir := t.TempDir()
	fakeMatchpathcon(t, dir, map[string]string{"/srv/a": "new_t", "/srv/b": "custom_t"})
	args := fakeTool(t, dir, "restorecon", `cat > `+filepath.Join(dir, "in")+`.$n
echo "Relabeled /x from a to b"
`)
	c := &resource.Ctx{Context: context.Background()}
	kept := []labeledPath{{"/srv/a", "custom_t"}, {"/srv/b", "custom_t"}, {"/srv/n\nl", "custom_t"}}
	if err := relabel(c, []string{"/srv"}, kept); err != nil {
		t.Fatal(err)
	}
	if got := readLines(t, args); !slices.Equal(got, []string{"-F -i -v -0 -f -", "-R -i -v -0 -f -"}) {
		t.Fatalf("restorecon runs: %q", got)
	}
	for n, want := range []string{"/srv/a\x00", "/srv\x00"} {
		if b, err := os.ReadFile(fmt.Sprintf("%s.%d", filepath.Join(dir, "in"), n+1)); err != nil || string(b) != want {
			t.Errorf("run %d's paths: %q, %v; want %q", n+1, b, err, want)
		}
	}

	// Nothing to force: plain restorecon alone.
	if err := os.Remove(args); err != nil {
		t.Fatal(err)
	}
	if err := relabel(c, []string{"/srv"}, kept[1:]); err != nil {
		t.Fatal(err)
	}
	if got := readLines(t, args); !slices.Equal(got, []string{"-R -i -v -0 -f -"}) {
		t.Fatalf("restorecon runs: %q", got)
	}
}
