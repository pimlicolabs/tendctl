package resources

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"syscall"
	"testing"

	"github.com/pimlicolabs/tendctl/pkg/config"
	"github.com/pimlicolabs/tendctl/pkg/resource"
	"github.com/pimlicolabs/tendctl/pkg/state"
)

func decodePort(raw string) (*SELinuxPortSpec, error) {
	s, err := SELinuxPort.Decode([]byte(raw))
	if err != nil {
		return nil, err
	}
	return s.(*SELinuxPortSpec), nil
}

func TestSELinuxPortNormalize(t *testing.T) {
	for _, tc := range []struct{ in, port, proto, typ string }{
		{`{"port":"8080","type":"http_port_t"}`, "8080", "tcp", "http_port_t"},
		{`{"port":"1","type":"port_t"}`, "1", "tcp", "port_t"},
		{`{"port":"65535","protocol":"udp","type":"http_port_t"}`, "65535", "udp", "http_port_t"},
		{`{"port":"10000-10100","protocol":"","type":"http_port_t"}`, "10000-10100", "tcp", "http_port_t"},
		{`{"port":"08080","type":"http_port_t"}`, "8080", "tcp", "http_port_t"},
		{`{"port":"8080:8090","type":"http_port_t"}`, "8080-8090", "tcp", "http_port_t"},
		{`{"port":"18521","protocol":"sctp","type":"http_port_t"}`, "18521", "sctp", "http_port_t"},
		{`{"port":"18522","protocol":"dccp","type":"http_port_t"}`, "18522", "dccp", "http_port_t"},
		{`{"port":"8080","type":"blk.x_port_t"}`, "8080", "tcp", "blk.x_port_t"},
		{`{"port":"8080","type":"_x-y_port_t"}`, "8080", "tcp", "_x-y_port_t"},
	} {
		s, err := decodePort(tc.in)
		if err != nil {
			t.Errorf("%s: %v", tc.in, err)
			continue
		}
		if s.Port != tc.port || s.Protocol != tc.proto || s.Type != tc.typ {
			t.Errorf("%s: got %+v", tc.in, *s)
		}
	}

	portMsg := func(p string) string {
		return `port "` + p + `" must be a port from 1 to 65535, such as "8080", or a range, such as "10000-10100"`
	}
	const protoMsg = `protocol must be "tcp", "udp", "sctp" or "dccp"`
	for _, tc := range []struct{ in, want string }{
		{`{"port":"0","type":"http_port_t"}`, portMsg("0")},
		{`{"port":"65536","type":"http_port_t"}`, portMsg("65536")},
		{`{"port":"-1","type":"http_port_t"}`, portMsg("-1")},
		{`{"port":"http","type":"http_port_t"}`, portMsg("http")},
		{`{"port":"8080,8081","type":"http_port_t"}`, portMsg("8080,8081")},
		{`{"port":" 8080","type":"http_port_t"}`, portMsg(" 8080")},
		{`{"port":"","type":"http_port_t"}`, portMsg("")},
		{`{"type":"http_port_t"}`, portMsg("")},
		{`{"port":"20-10","type":"http_port_t"}`, `port range "20-10" must go from low to high`},
		{`{"port":"80-80","type":"http_port_t"}`, `port range "80-80" is one port: write "80"`},
		{`{"port":"8080","protocol":"TCP","type":"http_port_t"}`, protoMsg},
		{`{"port":"8080","protocol":"icmp","type":"http_port_t"}`, protoMsg},
		{`{"port":"8080","protocol":"tcp6","type":"http_port_t"}`, protoMsg},
		{`{"port":"8080"}`, `type "" must be an SELinux type name, such as "http_port_t"`},
		{`{"port":"8080","type":"-t"}`, `type "-t" must be an SELinux type name`},
		{`{"port":"8080","type":"a:b"}`, `type "a:b" must be an SELinux type name`},
		{`{"port":"8080","type":"a b"}`, `type "a b" must be an SELinux type name`},
		{`{"port":"8080","type":"x;y"}`, `type "x;y" must be an SELinux type name`},
		{`{"port":"8080","type":"http_port_t","se_type":"x"}`, `unknown field "se_type"`},
	} {
		if _, err := decodePort(tc.in); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: err = %v, want %q", tc.in, err, tc.want)
		}
	}
}

func TestSELinuxPortID(t *testing.T) {
	for _, tc := range []struct{ in, want string }{
		{`{"port":"8080","type":"http_port_t"}`, "8080/tcp"},
		{`{"port":"10000-10100","protocol":"udp","type":"http_port_t"}`, "10000-10100/udp"},
		{`{"port":"18521","protocol":"sctp","type":"http_port_t"}`, "18521/sctp"},
		{`{"port":"8080:8090","type":"http_port_t"}`, "8080-8090/tcp"},
	} {
		s, err := decodePort(tc.in)
		if err != nil {
			t.Fatal(err)
		}
		if got := SELinuxPort.ID(s); got != tc.want {
			t.Errorf("%s: ID %q, want %q", tc.in, got, tc.want)
		}
	}
	if SELinuxPort.ClaimsPath || SELinuxPort.Triggerable() || !SELinuxPort.DeletesBeforeReplace() {
		t.Error("selinux_port claims no path, is not triggerable and deletes before it replaces")
	}

	// A number in the config converts to the port's string.
	dir := t.TempDir()
	src := "selinux_port \"p\" {\n  port = 8080\n  type = \"http_port_t\"\n}\n"
	if err := os.WriteFile(filepath.Join(dir, "main.hcl"), []byte(src), 0o644); err != nil {
		t.Fatal(err)
	}
	res, diags := config.Load(config.Options{Dirs: []string{dir}, Registry: resource.NewRegistry(SELinuxPort)})
	if diags.HasErrors() {
		t.Fatal(diags.Error())
	}
	s, err := SELinuxPort.Decode(res.Graph.Resources[0].Spec)
	if err != nil {
		t.Fatal(err)
	}
	if got := SELinuxPort.ID(s); got != "8080/tcp" {
		t.Errorf("port = 8080: ID %q", got)
	}
}

func TestParseSemanagePorts(t *testing.T) {
	out := `SELinux Port Type              Proto    Port Number

/usr/lib/python3.6/site-packages/seobject.py:1: DeprecationWarning: something
afs3_callback_port_t           tcp      7001
http_port_t                    tcp      8080, 80, 81, 443, 488, 8008, 8009, 8443, 9000
http_port_t                    udp      80, 443
ssh_port_t                     tcp      22, 22
unreserved_port_t              tcp      61000-65535, 1024-32767
neutron_port_t                 tcp      18460
tend_a_very_long_port_type_name_t tcp      18000-18010
tend_other_port_t              sctp     18521
tend_other_port_t              dccp     18522
`
	want := []portRecord{
		{"afs3_callback_port_t", "tcp", "7001"},
		{"http_port_t", "tcp", "8080"},
		{"http_port_t", "tcp", "80"},
		{"http_port_t", "tcp", "81"},
		{"http_port_t", "tcp", "443"},
		{"http_port_t", "tcp", "488"},
		{"http_port_t", "tcp", "8008"},
		{"http_port_t", "tcp", "8009"},
		{"http_port_t", "tcp", "8443"},
		{"http_port_t", "tcp", "9000"},
		{"http_port_t", "udp", "80"},
		{"http_port_t", "udp", "443"},
		{"ssh_port_t", "tcp", "22"},
		{"ssh_port_t", "tcp", "22"},
		{"unreserved_port_t", "tcp", "61000-65535"},
		{"unreserved_port_t", "tcp", "1024-32767"},
		{"neutron_port_t", "tcp", "18460"},
		{"tend_a_very_long_port_type_name_t", "tcp", "18000-18010"},
		{"tend_other_port_t", "sctp", "18521"},
		{"tend_other_port_t", "dccp", "18522"},
	}
	if got := parseSemanagePorts(out); !reflect.DeepEqual(got, want) {
		t.Errorf("got %v\nwant %v", got, want)
	}
	if got := parseSemanagePorts(""); got != nil {
		t.Errorf("empty output: %v", got)
	}
}

func TestSELinuxPortDeleteArgs(t *testing.T) {
	del := []string{"port", "-d", "-p", "tcp", "8080"}
	mod := []string{"port", "-m", "-t", "http_cache_port_t", "-p", "tcp", "8080"}
	add := []string{"port", "-a", "-t", "http_cache_port_t", "-p", "tcp", "8080"}
	for _, tc := range []struct {
		name   string
		local  string
		exists bool
		orig   string
		want   []string
	}{
		{"created, tend's record there", "http_port_t", true, "", del},
		{"created, someone else's type there", "ssh_port_t", true, "", del},
		{"created, deleted by hand", "", false, "", nil},
		{"policy port, tend's override there", "http_port_t", true, "", del},
		{"policy port, override deleted by hand", "", true, "", nil},
		{"local record, its type there", "http_cache_port_t", true, "http_cache_port_t", nil},
		{"local record, another type there", "http_port_t", true, "http_cache_port_t", mod},
		{"local record, only the policy's there", "", true, "http_cache_port_t", mod},
		{"local record, nothing there", "", false, "http_cache_port_t", add},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := deleteArgs("tcp", "8080", tc.local, tc.exists, selinuxPortData{Local: tc.orig})
			if !reflect.DeepEqual(got, tc.want) {
				t.Errorf("got %q, want %q", got, tc.want)
			}
		})
	}
}

// fakeSemanagePorts puts a semanage on PATH that lists the local records
// in <dir>/local and every record in <dir>/all, and fails a change with
// the text in <dir>/fail when it exists. It returns the log of its
// arguments. SELinux is enforcing, with a context file that answers types
// as themselves.
func fakeSemanagePorts(t *testing.T, local, all string) (dir, args string) {
	t.Helper()
	dir = t.TempDir()
	onPath(t, dir)
	fs := filepath.Join(dir, "selinuxfs")
	if err := os.Mkdir(fs, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(fs, "enforce"), []byte("1"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := syscall.Mkfifo(filepath.Join(fs, "context"), 0o600); err != nil {
		t.Fatal(err)
	}
	selinuxFSAt(t, fs)
	for name, content := range map[string]string{"local": local, "all": all} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	args = fakeTool(t, dir, "semanage", `case "$*" in
*--locallist*) cat `+dir+`/local ;;
*--list*) cat `+dir+`/all ;;
*) if [ -e `+dir+`/fail ]; then cat `+dir+`/fail; exit 1; fi ;;
esac
`)
	return dir, args
}

func TestSELinuxPortReadCreateDelete(t *testing.T) {
	ctx := func() (*resource.Ctx, *[]string) {
		var logs []string
		return &resource.Ctx{Context: context.Background(), Log: func(m string) { logs = append(logs, m) }}, &logs
	}
	spec, err := decodePort(`{"port":"8080","type":"http_port_t"}`)
	if err != nil {
		t.Fatal(err)
	}
	const policy = "http_cache_port_t              tcp      8080, 8118\n"
	const local = "http_port_t                    tcp      8080\n"
	impl := selinuxPortImpl{}

	t.Run("a new port is added", func(t *testing.T) {
		_, args := fakeSemanagePorts(t, "", "")
		c, logs := ctx()
		if _, ok, err := impl.Read(c, spec); ok || err != nil {
			t.Fatalf("read: %v, %v", ok, err)
		}
		d, err := impl.Create(c, spec, nil)
		if err != nil || d != (selinuxPortData{}) {
			t.Fatalf("create: %+v, %v", d, err)
		}
		if got := readLines(t, args); !reflect.DeepEqual(got, []string{
			"port --list --noheading --locallist",
			"port --list --noheading",
			"port -a -t http_port_t -p tcp 8080",
		}) {
			t.Fatalf("semanage ran with %q", got)
		}
		if !reflect.DeepEqual(*logs, []string{"semanage port -a -t http_port_t -p tcp 8080"}) {
			t.Fatalf("logs %q", *logs)
		}
	})

	t.Run("a policy port is modified", func(t *testing.T) {
		_, args := fakeSemanagePorts(t, "", policy)
		c, _ := ctx()
		o, ok, err := impl.Read(c, spec)
		if !ok || err != nil || o.Type != "http_cache_port_t" {
			t.Fatalf("read: %+v, %v, %v", o, ok, err)
		}
		d, err := impl.Create(c, spec, &o)
		if err != nil || d != (selinuxPortData{}) {
			t.Fatalf("create: %+v, %v", d, err)
		}
		if got := readLines(t, args)[2:]; !reflect.DeepEqual(got, []string{
			"port --list --noheading --locallist",
			"port -m -t http_port_t -p tcp 8080",
		}) {
			t.Fatalf("semanage ran with %q", got)
		}
	})

	t.Run("a local record is read first", func(t *testing.T) {
		_, args := fakeSemanagePorts(t, local, policy+local)
		c, _ := ctx()
		o, ok, err := impl.Read(c, spec)
		if !ok || err != nil || o.Type != "http_port_t" {
			t.Fatalf("read: %+v, %v, %v", o, ok, err)
		}
		if got := readLines(t, args); len(got) != 1 {
			t.Fatalf("semanage ran with %q", got)
		}
		// Adopted of the wanted type: nothing runs.
		d, err := impl.Create(c, spec, &o)
		if err != nil || d.Local != "http_port_t" {
			t.Fatalf("create: %+v, %v", d, err)
		}
		if got := readLines(t, args); len(got) != 2 {
			t.Fatalf("semanage ran with %q", got)
		}
	})

	t.Run("an update modifies", func(t *testing.T) {
		_, args := fakeSemanagePorts(t, "", policy)
		c, _ := ctx()
		if err := impl.Update(c, spec, selinuxPortObserved{Type: "http_cache_port_t"}, selinuxPortData{}); err != nil {
			t.Fatal(err)
		}
		if got := readLines(t, args); !reflect.DeepEqual(got, []string{"port -m -t http_port_t -p tcp 8080"}) {
			t.Fatalf("semanage ran with %q", got)
		}
	})

	t.Run("removal puts back the local record", func(t *testing.T) {
		_, args := fakeSemanagePorts(t, local, policy+local)
		c, _ := ctx()
		if err := impl.Delete(c, spec, state.Owned, selinuxPortData{Local: "http_cache_port_t"}); err != nil {
			t.Fatal(err)
		}
		if got := readLines(t, args); !reflect.DeepEqual(got, []string{
			"port --list --noheading --locallist",
			"port -m -t http_cache_port_t -p tcp 8080",
		}) {
			t.Fatalf("semanage ran with %q", got)
		}
	})

	t.Run("removal adds back a local record that went", func(t *testing.T) {
		_, args := fakeSemanagePorts(t, "", "")
		c, _ := ctx()
		if err := impl.Delete(c, spec, state.Adopted, selinuxPortData{Local: "http_cache_port_t"}); err != nil {
			t.Fatal(err)
		}
		if got := readLines(t, args); !reflect.DeepEqual(got, []string{
			"port --list --noheading --locallist",
			"port --list --noheading",
			"port -a -t http_cache_port_t -p tcp 8080",
		}) {
			t.Fatalf("semanage ran with %q", got)
		}
	})

	t.Run("removal deletes tend's record, whatever the ownership", func(t *testing.T) {
		_, args := fakeSemanagePorts(t, local, policy+local)
		c, _ := ctx()
		if err := impl.Delete(c, spec, state.Adopted, selinuxPortData{}); err != nil {
			t.Fatal(err)
		}
		if got := readLines(t, args); !reflect.DeepEqual(got, []string{
			"port --list --noheading --locallist",
			"port -d -p tcp 8080",
		}) {
			t.Fatalf("semanage ran with %q", got)
		}
	})

	t.Run("an overlap gets a hint", func(t *testing.T) {
		dir, _ := fakeSemanagePorts(t, "", "")
		if err := os.WriteFile(filepath.Join(dir, "fail"), []byte("libsemanage.semanage_port_validate_local: port overlap between ranges 18000 - 18010 (tcp) <--> 18005 - 18005 (tcp).\nValueError: Could not add port tcp/18005\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		c, _ := ctx()
		_, err := impl.Create(c, spec, nil)
		if err == nil || !strings.HasSuffix(err.Error(), "Could not add port tcp/18005\nlocal port records cannot overlap: remove the other one first") {
			t.Fatalf("err = %v", err)
		}
	})

	t.Run("another failure is semanage's", func(t *testing.T) {
		dir, _ := fakeSemanagePorts(t, "", "")
		if err := os.WriteFile(filepath.Join(dir, "fail"), []byte("ValueError: Type foo_port_t is invalid, must be a port type\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		c, _ := ctx()
		_, err := impl.Create(c, spec, nil)
		if err == nil || !strings.HasSuffix(err.Error(), "\nValueError: Type foo_port_t is invalid, must be a port type") {
			t.Fatalf("err = %v", err)
		}
	})

	t.Run("semanage missing", func(t *testing.T) {
		fakeSemanagePorts(t, "", "")
		t.Setenv("PATH", t.TempDir())
		c, _ := ctx()
		if _, ok, err := impl.Read(c, spec); ok || err != nil {
			t.Fatalf("read: %v, %v", ok, err)
		}
		if _, err := impl.Create(c, spec, nil); !errors.Is(err, errSemanageMissing) {
			t.Fatalf("create: %v", err)
		}
		err := impl.Delete(c, spec, state.Owned, selinuxPortData{})
		if want := `semanage is needed to remove selinux_port "8080/tcp": remove it before policycoreutils-python-utils (depends_on), or set lifecycle { on_remove = "forget" }`; err == nil || err.Error() != want {
			t.Fatalf("delete: %v", err)
		}
	})

	t.Run("SELinux disabled", func(t *testing.T) {
		selinuxFSAt(t, t.TempDir())
		c, _ := ctx()
		want := `SELinux is disabled on this host: selinux_port needs it enabled; guard it with when = host.selinux != "disabled"`
		if _, _, err := impl.Read(c, spec); err == nil || err.Error() != want {
			t.Fatalf("read: %v", err)
		}
		if err := impl.Delete(c, spec, state.Owned, selinuxPortData{}); err == nil || err.Error() != want {
			t.Fatalf("delete: %v", err)
		}
	})
}
