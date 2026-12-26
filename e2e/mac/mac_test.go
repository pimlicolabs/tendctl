package mac

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestCareful(t *testing.T) {
	for _, ok := range []string{
		"cat /etc/hosts; ls /Users",
		"rm -rf /opt/tend-e2e/x /Users/tend-op/.ssh",
		"mkdir /opt/tend-e2e/x && cd /opt/tend-e2e/x && rm -r a b && mv c d &&\n chmod 0700 c",
		"rm -f '/opt/tend-e2e/a b' 2>/dev/null || true",
		"echo rm -rf /Users >&2",
		"echo 'rm /etc/hosts' > /opt/tend-e2e/script",
		"chown -R root:wheel /opt/tend-e2e/x; chmod u+w ~/tend-e2e/x",
		"chmod +a 'daemon allow read' /etc/tend-x",
		"find /etc -name hosts; find /opt/tend-e2e -type f -delete",
		"sysadminctl -deleteUser tend-op 2>&1; dscl . -delete /Users/tend-op",
		"su -l tend-op -c 'cd /opt/tend-e2e/x && rm f'",
		"dscl . -create /Users/tend-op UniqueID 5900 && dscl . delete /Groups/tend-g; dscl . -read /Users/customer",
		"rm -f /Library/LaunchDaemons/dev.tend.e2e.x.plist; find -x /opt/tend-e2e -name '*.bak' -delete",
		"sudo -u tend-op rm /Users/tend-op/f; ls /Users | xargs echo; cd /opt/homebrew; ls",
		"cat <<EOF > /opt/tend-e2e/x\nrm\nEOF",
		"su -l tend-op -c 'cd /Users/tend-op || exit\nset -e\nrm -rf w; cd w\nls | cat; mv a b'",
	} {
		if err := Careful(ok); err != nil {
			t.Errorf("%s: %v", ok, err)
		}
	}
	for _, bad := range []string{
		"rm -rf /Users/customer",
		"rm -rf /opt/tend-e2e/x /opt/homebrew",
		"rm -rf /opt/tend-e2e/../homebrew",
		"rm -rf /opt/tend-e2e/$x",
		"d=/opt; rm -rf $d",
		"rm -rf Users",
		"cd /opt/tend-e2e && cd / && rm -rf Users",
		"cd /opt/tend-e2e/x && rm -rf ../../homebrew",
		"true && sudo -n rm -rf /etc/hosts",
		"if test -e /x; then rm /etc/hosts; fi",
		"(rm /etc/hosts)",
		"x=$(rm /etc/hosts)",
		"/bin/rm 2>/dev/null /etc/hosts",
		`rm "/etc/hosts"`,
		"sh -c 'cd / && rm etc/hosts'",
		"su -l tend-op -c 'rm ~/.zshrc'",
		"mv /etc/hosts /opt/tend-e2e/x",
		"chmod 0777 /opt/homebrew",
		"chmod +a 'daemon allow read' /etc/hosts",
		"chown -R tend-op ~/.ssh",
		"find /opt -name x -delete",
		"find /opt/homebrew -exec rm {} +",
		"sysadminctl -deleteUser customer",
		"dscl . -delete /Users/customer",
		"dscl . delete /Users/customer",
		"dscl . -create /Users/customer UserShell /bin/sh",
		"dscl /Local/Default -delete /Groups/admin",
		"cd /opt/tend-e2e/x; rm -rf *",
		"cd /opt/tend-e2e/x\nrm -rf *",
		"cd /opt/tend-e2e/x || rm -rf *",
		"cd /opt/tend-e2e/x & rm -rf *",
		"cd /opt/homebrew || exit\nrm -rf *",
		"cd /opt/tend-e2e/x || exit\ncd /opt/homebrew; rm -rf *",
		"(cd /opt/tend-e2e/x || exit\nrm a); rm -rf Users",
		"cd /opt/tend-e2e/x || true\nrm -rf *",
		"(cd /opt/tend-e2e/x && rm a); rm -rf Users",
		"(cd /opt/tend-e2e/x && rm a) && rm -rf Users",
		"rm -rf /opt/{tend-e2e,homebrew}",
		"rm -rf /opt/tend-e2e/ *",
		"rm -rf /opt/tend-e2e/link/",
		"chown -R tend-op /opt/tend-e2e/link/",
		"rm -rf /Users/customer/Library/Extended",
		"find -x /Users -name '*.bak' -delete",
		"find -name '*.bak' -delete",
		"sudo -u tend-op rm -rf /Users/customer/Documents",
		"nohup time rm -rf /opt/homebrew",
		"bash -lc 'rm -rf /opt/homebrew'",
		"eval 'rm -rf /opt/homebrew'",
		"ls /opt/homebrew | xargs rm -rf",
		"ls /opt/homebrew | xargs -n 1 rm -rf /opt/tend-e2e/x",
		"brew uninstall tailscale",
	} {
		if Careful(bad) == nil {
			t.Errorf("%s: not refused", bad)
		}
	}
}

func TestLock(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_CACHE_HOME", filepath.Join(home, "cache"))
	first, err := Lock(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()
	if _, err := Lock(ctx); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("a second lock: %v", err)
	}
	got := make(chan *os.File)
	go func() {
		f, err := Lock(t.Context())
		if err != nil {
			t.Error(err)
		}
		got <- f
	}()
	select {
	case <-got:
		t.Fatal("two have the lock")
	case <-time.After(50 * time.Millisecond):
	}
	first.Close()
	(<-got).Close()
}
