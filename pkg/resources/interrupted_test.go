package resources

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/pimlicolabs/tendctl/pkg/resource"
)

// TestInterruptedIsNoAnswer stops a run in a command whose failure a type
// takes for an answer: the operation ends there, and changes nothing on the
// strength of it.
func TestInterruptedIsNoAnswer(t *testing.T) {
	const slow = "sleep 60"
	ref := flatpakRef{App: "org.example.App", Arch: "x86_64", Branch: "stable", Origin: "old"}
	for _, tc := range []struct {
		name, tool, script string
		run                func(c *resource.Ctx) error
		last               string // the last command
	}{
		{"stop of a service that goes", "systemctl", `case "$1" in stop) ` + slow + `;; show) echo ActiveState=deactivating;; esac`,
			func(c *resource.Ctx) error { return stopUnit(c, &SystemdServiceSpec{Name: "x.service"}) }, "stop x.service"},
		{"disable of a service that goes", "systemctl", `case "$1" in disable) ` + slow + `;; esac`,
			func(c *resource.Ctx) error { return stopUnit(c, &SystemdServiceSpec{Name: "x.service"}) }, "disable x.service"},
		{"whether a daemon runs", "systemctl", slow,
			func(c *resource.Ctx) error { return stopRunning(c, "x.service") }, "is-active --quiet x.service"},
		{"whether firewalld runs", "systemctl", slow,
			func(c *resource.Ctx) error { _, err := openFirewalld(c); return err }, "is-active --quiet firewalld"},
		{"whether NetworkManager runs", "systemctl", slow,
			func(c *resource.Ctx) error { _, _, err := (&fwd{c: c}).networkManagerZone("eth0"); return err }, "is-active --quiet NetworkManager"},
		{"whether a remote has a dependency", "flatpak", `case "$2" in
list) printf 'org.example.App\tx86_64\tstable\told\t\norg.example.App.Locale\tx86_64\tstable\told\truntime\n';;
info) echo '  Extension: runtime/org.example.App.Locale/x86_64/stable';;
remote-info) ` + slow + `;;
esac`,
			func(c *resource.Ctx) error { _, err := (&installation{}).pulledIn(c, ref, "new"); return err },
			"--system remote-info new runtime/org.example.App.Locale/x86_64/stable"},
		{"a remount", "mount", slow,
			func(c *resource.Ctx) error {
				_, err := remount(c, "/x", &mountInfo{FSType: "ext4"}, nil, []string{"noatime"})
				return err
			}, "-o remount --target /x"},
		{"an unmount for a dropped option", "umount", slow,
			func(c *resource.Ctx) error {
				_, err := remount(c, "/x", &mountInfo{FSType: "ext4"}, []string{"commit=5"}, []string{"noatime"})
				return err
			}, "/x"},
		{"an unmount for an automount switched on", "umount", slow,
			func(c *resource.Ctx) error {
				mountinfoAt(t, "40 1 0:50 / /x rw - nfs4 srv:/a rw\n")
				s := &MountSpec{Path: "/x", Source: "srv:/a", FSType: "nfs4", Options: []string{"x-systemd.automount"}}
				_, err := switchOnAutomount(c, s, &mountInfo{FSType: "nfs4", ID: 40, Point: "/x", Source: "srv:/a"}, nil)
				return err
			}, "/x"},
		{"whether ufw is loaded while off at boot", "ufw", `case "$1" in status) ` + slow + `;; esac`,
			func(c *resource.Ctx) error {
				old := ufwConf
				ufwConf = filepath.Join(t.TempDir(), "ufw.conf")
				defer func() { ufwConf = old }()
				if err := os.WriteFile(ufwConf, []byte("ENABLED=no\n"), 0o644); err != nil {
					return err
				}
				return ufwRun(c, "delete", "allow", "22/tcp")
			}, "status"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			onPath(t, dir)
			old := systemdRunDir
			systemdRunDir = dir
			t.Cleanup(func() { systemdRunDir = old })
			// What a wrong answer would run next.
			for _, tool := range []string{"mount", "umount", "firewall-offline-cmd"} {
				fakeTool(t, dir, tool, "true")
			}
			args := fakeTool(t, dir, tc.tool, tc.script)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			go func() {
				for ctx.Err() == nil {
					if got, _ := filepath.Glob(args); got != nil && slices.Contains(readLines(t, args), tc.last) {
						cancel()
					}
					time.Sleep(20 * time.Millisecond)
				}
			}()
			err := tc.run(&resource.Ctx{Context: resource.WithInterrupt(ctx), Log: func(string) {}})
			if !resource.Interrupted(err) {
				t.Errorf("err = %v", err)
			}
			if ran := readLines(t, args); ran[len(ran)-1] != tc.last {
				t.Errorf("ran %s", strings.Join(ran, "; "))
			}
			for _, tool := range []string{"mount", "umount", "firewall-offline-cmd"} {
				if got, _ := filepath.Glob(filepath.Join(dir, tool+".args")); tool != tc.tool && got != nil {
					t.Errorf("ran %s %s", tool, readLines(t, got[0]))
				}
			}
		})
	}
}
