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
	"github.com/pimlicolabs/tendctl/pkg/state"
)

func TestSELinuxBooleanNormalize(t *testing.T) {
	for _, name := range []string{"httpd_can_network_connect", "tend-dash", "blk.inner", "Mixed_1", "_x", "9lives"} {
		s := SELinuxBooleanSpec{Name: name, Value: true}
		if err := s.Normalize(); err != nil {
			t.Errorf("%q: %v", name, err)
		}
	}
	for _, name := range []string{"", "-P", ".x", "httpd`id`", "a=b", "a b", "a/b", "x;y", "x\n", "\tx", "é"} {
		s := SELinuxBooleanSpec{Name: name}
		err := s.Normalize()
		if want := "must be an SELinux boolean name, such as \"httpd_can_network_connect\""; err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%q: err = %v", name, err)
		}
	}
}

func TestSELinuxBooleanValueIsRequired(t *testing.T) {
	if _, err := SELinuxBoolean.Decode(json.RawMessage(`{"name":"x","value":false}`)); err != nil {
		t.Fatal(err)
	}
	f := reflect.TypeFor[SELinuxBooleanSpec]()
	for _, name := range []string{"Name", "Value"} {
		field, _ := f.FieldByName(name)
		if tag := field.Tag.Get("hcl"); strings.Contains(tag, "optional") {
			t.Errorf("%s is optional: %q", name, tag)
		}
		if tag := field.Tag.Get("json"); strings.Contains(tag, "omitempty") {
			t.Errorf("%s omits its zero value: %q", name, tag)
		}
	}
}

func TestParseSemanageBooleans(t *testing.T) {
	out := strings.Join([]string{
		"",
		"/usr/lib/python3.6/site-packages/sepolicy/__init__.py:8: DeprecationWarning: the imp module is deprecated",
		"httpd_can_network_connect      (off  ,  off)  Allow httpd to can network connect",
		"httpd_enable_homedirs          (on   ,   on)  Allow httpd to enable homedirs",
		"tend_test                      (on   ,  off)  tend_test",
		"virt_use_nfs                   (off  ,   on)  Allow virt to use nfs (and samba (too))",
		"httpd_can_network_connect_cobbler (off  ,  off)  Allow httpd to can network connect cobbler",
		"blk.inner                      (off  ,  off)  blk.inner",
		"not a boolean (maybe, perhaps)",
		"   ",
	}, "\n")
	want := map[string]selinuxBooleanObserved{
		"httpd_can_network_connect":         {},
		"httpd_enable_homedirs":             {Value: true, Persistent: true},
		"tend_test":                         {Value: true},
		"virt_use_nfs":                      {Persistent: true},
		"httpd_can_network_connect_cobbler": {},
		"blk.inner":                         {},
	}
	if got := parseSemanageBooleans(out); !reflect.DeepEqual(got, want) {
		t.Fatalf("got %v\nwant %v", got, want)
	}
	if got := parseSemanageBooleans(""); len(got) != 0 {
		t.Fatalf("empty output: %v", got)
	}
}

func TestRenamedBoolean(t *testing.T) {
	subs := "# old new\n" +
		"allow_httpd_anon_write httpd_anon_write\n" +
		"\n" +
		"   allow_ftpd_anon_write \t ftpd_anon_write   \n" +
		"lonely\n" +
		"#allow_commented commented\n" +
		"allow_twice first\n" +
		"allow_twice second\n"
	for _, tc := range []struct {
		name, want string
		ok         bool
	}{
		{"allow_httpd_anon_write", "httpd_anon_write", true},
		{"allow_ftpd_anon_write", "ftpd_anon_write", true},
		{"allow_twice", "first", true},
		{"httpd_anon_write", "", false},
		{"lonely", "", false},
		{"#allow_commented", "", false},
		{"allow_commented", "", false},
		{"old", "", false},
	} {
		if got, ok := renamedBoolean(subs, tc.name); got != tc.want || ok != tc.ok {
			t.Errorf("renamedBoolean(%q) = %q, %v; want %q, %v", tc.name, got, ok, tc.want, tc.ok)
		}
	}
	if _, ok := renamedBoolean("", "x"); ok {
		t.Error("an empty file renames x")
	}
}

func TestBooleanCommands(t *testing.T) {
	on, off := true, false
	b := func(live, boot bool) selinuxBooleanObserved {
		return selinuxBooleanObserved{Value: live, Persistent: boot}
	}
	for _, tc := range []struct {
		name      string
		cur, want selinuxBooleanObserved
		cmds      [][]string
	}{
		{"converged", b(on, on), b(on, on), nil},
		{"converged off", b(off, off), b(off, off), nil},
		{"both differ: -P alone", b(off, off), b(on, on), [][]string{{"-P", "x", "on"}}},
		{"only live differs: no rebuild", b(off, on), b(on, on), [][]string{{"x", "on"}}},
		{"only the store differs", b(on, off), b(on, on), [][]string{{"-P", "x", "on"}}},
		{"restore live on, boot off", b(on, on), b(on, off), [][]string{{"-P", "x", "off"}, {"x", "on"}}},
		{"restore live off, boot on", b(off, off), b(off, on), [][]string{{"-P", "x", "on"}, {"x", "off"}}},
		{"restore the live value", b(on, off), b(off, off), [][]string{{"x", "off"}}},
		{"restore the store", b(on, on), b(on, off), [][]string{{"-P", "x", "off"}, {"x", "on"}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := booleanCommands("x", tc.cur, tc.want); !reflect.DeepEqual(got, tc.cmds) {
				t.Fatalf("got %q, want %q", got, tc.cmds)
			}
		})
	}
}

// fakeSELinux makes a host for the type: selinuxfs, enforcing, and a
// directory first on PATH, alone when alone is set, with setsebool and,
// unless list is "", a semanage that prints list. It returns setsebool's
// argument log.
func fakeSELinux(t *testing.T, list string, alone bool) string {
	t.Helper()
	fsDir := t.TempDir()
	selinuxFSAt(t, fsDir)
	if err := os.WriteFile(filepath.Join(fsDir, "enforce"), []byte("1"), 0o644); err != nil {
		t.Fatal(err)
	}
	bin := t.TempDir()
	if alone {
		t.Setenv("PATH", bin)
	} else {
		onPath(t, bin)
	}
	if list != "" {
		fakeTool(t, bin, "semanage", "cat <<'EOF'\n"+list+"\nEOF\n")
	}
	// ":" is the shell's: alone on PATH, the fake has no wc.
	return fakeTool(t, bin, "setsebool", ":\n")
}

// fakeBooleanFile gives the fake selinuxfs a boolean's file, as the kernel
// writes it: the active value, then the pending one.
func fakeBooleanFile(t *testing.T, name, content string) {
	t.Helper()
	dir := filepath.Join(selinuxFS, "booleans")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o444); err != nil {
		t.Fatal(err)
	}
}

// policiesAt points selinuxPolicies at dir for the test.
func policiesAt(t *testing.T, dir string) {
	old := selinuxPolicies
	selinuxPolicies = dir
	t.Cleanup(func() { selinuxPolicies = old })
}

func setseboolRuns(t *testing.T, log string) []string {
	t.Helper()
	if _, err := os.Stat(log); os.IsNotExist(err) {
		return nil
	}
	return readLines(t, log)
}

func TestSELinuxBooleanReadCreateDelete(t *testing.T) {
	c := &resource.Ctx{Context: context.Background()}
	impl := selinuxBooleanImpl{}
	const list = "tend_test                      (on   ,  off)  tend_test\n" +
		"httpd_can_network_connect      (off  ,  off)  Allow httpd to can network connect"
	spec := &SELinuxBooleanSpec{Name: "tend_test", Value: true}

	t.Run("read", func(t *testing.T) {
		fakeSELinux(t, list, false)
		o, ok, err := impl.Read(c, spec)
		if err != nil || !ok || o != (selinuxBooleanObserved{Value: true}) {
			t.Fatalf("Read = %+v, %v, %v", o, ok, err)
		}
		if d, err := impl.Desired(c, spec); err != nil || d != (selinuxBooleanObserved{Value: true, Persistent: true}) {
			t.Fatalf("Desired = %+v, %v", d, err)
		}
	})

	t.Run("adopt, update and restore", func(t *testing.T) {
		log := fakeSELinux(t, list, false)
		existing := selinuxBooleanObserved{Value: true}
		d, err := impl.Create(c, spec, &existing)
		if err != nil || d.Original == nil || *d.Original != existing {
			t.Fatalf("Create = %+v, %v", d, err)
		}
		if err := impl.Update(c, &SELinuxBooleanSpec{Name: "tend_test"}, selinuxBooleanObserved{Value: true}, d); err != nil {
			t.Fatal(err)
		}
		// The fake's list still says (on, off): Delete has nothing to do.
		if err := impl.Delete(c, spec, state.Adopted, d); err != nil {
			t.Fatal(err)
		}
		// From the store's (off, off), restoring (on, off) sets the live value.
		if err := impl.Delete(c, &SELinuxBooleanSpec{Name: "httpd_can_network_connect"}, state.Owned, d); err != nil {
			t.Fatal(err)
		}
		want := []string{"-P tend_test on", "tend_test off", "httpd_can_network_connect on"}
		if got := setseboolRuns(t, log); !reflect.DeepEqual(got, want) {
			t.Fatalf("setsebool ran %q, want %q", got, want)
		}
	})

	t.Run("removal after tend own, or once its module is gone", func(t *testing.T) {
		log := fakeSELinux(t, list, false)
		if err := impl.Delete(c, spec, state.Owned, selinuxBooleanData{}); err != nil {
			t.Fatal(err)
		}
		d := selinuxBooleanData{Original: &selinuxBooleanObserved{}}
		if err := impl.Delete(c, &SELinuxBooleanSpec{Name: "tend_gone"}, state.Owned, d); err != nil {
			t.Fatal(err)
		}
		if got := setseboolRuns(t, log); got != nil {
			t.Fatalf("setsebool ran %q", got)
		}
	})

	t.Run("not defined", func(t *testing.T) {
		log := fakeSELinux(t, list, false)
		_, err := impl.Create(c, &SELinuxBooleanSpec{Name: "tend_never_defined", Value: true}, nil)
		if want := `SELinux boolean "tend_never_defined" is not defined: install the package or policy module that defines it first, and list it in depends_on`; err == nil || err.Error() != want {
			t.Fatalf("err = %v", err)
		}
		if got := setseboolRuns(t, log); got != nil {
			t.Fatalf("setsebool ran %q", got)
		}
	})

	t.Run("semanage missing", func(t *testing.T) {
		log := fakeSELinux(t, "", true)
		if _, ok, err := impl.Read(c, spec); ok || err != nil {
			t.Fatalf("Read = %v, %v; want absent", ok, err)
		}
		_, err := impl.Create(c, spec, nil)
		if want := "policycoreutils-python-utils is not installed: install it first, with an apt_package or dnf_package in depends_on"; err == nil || err.Error() != want {
			t.Fatalf("Create: %v", err)
		}
		// Removal needs no semanage: setsebool -P sets the stored value,
		// unknown without it, then the live value. A boolean the kernel
		// does not have has nothing to restore.
		fakeBooleanFile(t, "tend_test", "0 0")
		original := selinuxBooleanData{Original: &selinuxBooleanObserved{Value: true}}
		if err := impl.Delete(c, spec, state.Adopted, original); err != nil {
			t.Fatalf("Delete: %v", err)
		}
		if err := impl.Delete(c, &SELinuxBooleanSpec{Name: "tend_gone"}, state.Owned, original); err != nil {
			t.Fatalf("Delete of an undefined boolean: %v", err)
		}
		// After tend own, nothing is restored.
		if err := impl.Delete(c, spec, state.Owned, selinuxBooleanData{}); err != nil {
			t.Fatalf("Delete after tend own: %v", err)
		}
		if got, want := setseboolRuns(t, log), []string{"-P tend_test off", "tend_test on"}; !reflect.DeepEqual(got, want) {
			t.Fatalf("setsebool ran %q, want %q", got, want)
		}
	})

	t.Run("an old name while semanage is missing", func(t *testing.T) {
		fakeSELinux(t, "", true)
		dir := t.TempDir()
		policiesAt(t, dir)
		subs := filepath.Join(dir, selinuxType(), "booleans.subs_dist")
		if err := os.MkdirAll(filepath.Dir(subs), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(subs, []byte("allow_httpd_anon_write httpd_anon_write\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		_, _, err := impl.Read(c, &SELinuxBooleanSpec{Name: "allow_httpd_anon_write", Value: true})
		if want := `allow_httpd_anon_write is the old name of httpd_anon_write: use "httpd_anon_write"`; err == nil || err.Error() != want {
			t.Fatalf("Read: %v", err)
		}
	})

	t.Run("an ignored live value", func(t *testing.T) {
		log := fakeSELinux(t, list, false)
		// ignore_changes = ["value"]: the live value is off, and Update sees
		// it as the desired on. -P sets it on, so it is set back off.
		fakeBooleanFile(t, "tend_test", "0 0")
		if err := impl.Update(c, spec, selinuxBooleanObserved{Value: true}, selinuxBooleanData{}); err != nil {
			t.Fatal(err)
		}
		// Not ignored: the live value is converged with the stored one.
		if err := impl.Update(c, spec, selinuxBooleanObserved{}, selinuxBooleanData{}); err != nil {
			t.Fatal(err)
		}
		want := []string{"-P tend_test on", "tend_test off", "-P tend_test on"}
		if got := setseboolRuns(t, log); !reflect.DeepEqual(got, want) {
			t.Fatalf("setsebool ran %q, want %q", got, want)
		}
	})

	t.Run("SELinux disabled", func(t *testing.T) {
		// Without SELinux, semanage lists the stored value twice.
		log := fakeSELinux(t, "tend_test                      (on   ,   on)  tend_test", false)
		selinuxFSAt(t, filepath.Join(t.TempDir(), "missing"))
		want := `SELinux is disabled on this host: selinux_boolean needs it enabled; guard it with when = host.selinux != "disabled"`
		if _, _, err := impl.Read(c, spec); err == nil || err.Error() != want {
			t.Fatalf("Read: %v", err)
		}
		// Removal restores the stored value, which the boolean gets when
		// SELinux runs again; there is no live value to set.
		original := selinuxBooleanData{Original: &selinuxBooleanObserved{Value: true}}
		if err := impl.Delete(c, spec, state.Adopted, original); err != nil {
			t.Fatalf("Delete: %v", err)
		}
		if err := impl.Delete(c, &SELinuxBooleanSpec{Name: "tend_gone"}, state.Adopted, original); err != nil {
			t.Fatalf("Delete of an unlisted boolean: %v", err)
		}
		if got, want := setseboolRuns(t, log), []string{"-P tend_test off"}; !reflect.DeepEqual(got, want) {
			t.Fatalf("setsebool ran %q, want %q", got, want)
		}
	})

	t.Run("SELinux disabled and semanage missing", func(t *testing.T) {
		log := fakeSELinux(t, "", true)
		selinuxFSAt(t, filepath.Join(t.TempDir(), "missing"))
		if err := impl.Delete(c, spec, state.Adopted, selinuxBooleanData{Original: &selinuxBooleanObserved{Value: true, Persistent: true}}); err != nil {
			t.Fatalf("Delete: %v", err)
		}
		if got, want := setseboolRuns(t, log), []string{"-P tend_test on"}; !reflect.DeepEqual(got, want) {
			t.Fatalf("setsebool ran %q, want %q", got, want)
		}
	})

	t.Run("a failing setsebool", func(t *testing.T) {
		fakeSELinux(t, list, false)
		bin := strings.Split(os.Getenv("PATH"), string(os.PathListSeparator))[0]
		fakeTool(t, bin, "setsebool", "echo 'Could not change active booleans: Invalid boolean' >&2; exit 1\n")
		_, err := impl.Create(c, spec, &selinuxBooleanObserved{})
		if err == nil || !strings.Contains(err.Error(), "Invalid boolean") {
			t.Fatalf("err = %v", err)
		}
	})
}

func TestLiveBoolean(t *testing.T) {
	selinuxFSAt(t, t.TempDir())
	fakeBooleanFile(t, "on_pending_off", "1 0")
	fakeBooleanFile(t, "off", "0 0")
	fakeBooleanFile(t, "odd", "x")
	for _, tc := range []struct {
		name      string
		value, ok bool
		err       string
	}{
		{"on_pending_off", true, true, ""},
		{"off", false, true, ""},
		{"undefined", false, false, ""},
		{"odd", false, false, "unexpected"},
	} {
		value, ok, err := liveBoolean(tc.name)
		if value != tc.value || ok != tc.ok || (err == nil) != (tc.err == "") || (err != nil && !strings.Contains(err.Error(), tc.err)) {
			t.Errorf("liveBoolean(%q) = %v, %v, %v", tc.name, value, ok, err)
		}
	}
}
