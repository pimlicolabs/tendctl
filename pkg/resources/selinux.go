package resources

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"

	"github.com/pimlicolabs/tendctl/pkg/resource"
)

// selinuxFS is where the kernel's SELinux filesystem is mounted. Unit
// tests point it at a temporary directory.
var selinuxFS = "/sys/fs/selinux"

// selinuxEnabled fails with the SELinux-disabled message, naming typeName,
// when SELinux is disabled (selinuxRunning). Permissive passes. The
// selinux_* types call it first in Read.
func selinuxEnabled(typeName string) error {
	running, err := selinuxRunning()
	if err == nil && !running {
		return fmt.Errorf("SELinux is disabled on this host: %s needs it enabled; guard it with when = host.selinux != \"disabled\"", typeName)
	}
	return err
}

// selinuxRunning reports whether the kernel runs SELinux, enforcing or
// permissive: <selinuxFS>/enforce exists. Where it does not, semanage and
// setsebool -P still work on the policy store, whose values the kernel
// gets when SELinux runs again.
func selinuxRunning() (bool, error) {
	_, err := os.Stat(filepath.Join(selinuxFS, "enforce"))
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	return err == nil, err
}

// errSemanageMissing is semanage's absence. Its text is the missing-tool
// message, naming the package that provides semanage.
var errSemanageMissing = errors.New("policycoreutils-python-utils is not installed: install it first, with an apt_package or dnf_package in depends_on")

// semanage runs semanage with args in the agent's environment and returns
// its combined output. A missing semanage gives errSemanageMissing; any
// other failure is Run's error, which holds the output. It logs nothing:
// callers log the commands that change the host.
func semanage(c *resource.Ctx, args ...string) (string, error) {
	out, err := c.Exec("semanage", args...)
	if resource.CommandMissing(err) {
		return "", errSemanageMissing
	}
	return out, err
}

// selinuxTypeName is an SELinux type as policies declare it, a CIL block's
// "blk.file_t" included.
var selinuxTypeName = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9_.-]*$`)

// selinuxConfigPath is SELinux's configuration, which names the policy.
const selinuxConfigPath = "/etc/selinux/config"

// selinuxType is the policy's name: SELINUXTYPE in /etc/selinux/config,
// else "targeted". The policy's files are under /etc/selinux/<name>.
func selinuxType() string {
	b, err := os.ReadFile(selinuxConfigPath)
	if err != nil {
		return "targeted"
	}
	return parseSELinuxType(string(b))
}

// parseSELinuxType reads SELINUXTYPE as libselinux does: blanks before it
// are skipped, the name is matched case-insensitively, trailing blanks are
// trimmed, and the last line wins. No such line, or an empty value, gives
// "targeted".
func parseSELinuxType(content string) string {
	const tag = "SELINUXTYPE="
	t := ""
	for _, line := range strings.Split(content, "\n") {
		line = strings.TrimSpace(line)
		if len(line) >= len(tag) && strings.EqualFold(line[:len(tag)], tag) {
			t = line[len(tag):]
		}
	}
	if t == "" {
		return "targeted"
	}
	return t
}

// selinuxCanonicalType resolves a type alias to the type it names,
// through the kernel, as libselinux's security_canonicalize_context does:
// it writes system_u:object_r:<t>:s0 to <selinuxFS>/context and returns
// the type of the context the kernel answers with. A type the loaded
// policy lacks (EINVAL) comes back unchanged, without error, because a
// module installed in the same apply may define it. It runs no command,
// so Desired can call it before semanage is installed; c is unused.
func selinuxCanonicalType(c *resource.Ctx, t string) (string, error) {
	f, err := os.OpenFile(filepath.Join(selinuxFS, "context"), os.O_RDWR, 0)
	if err != nil {
		return "", fmt.Errorf("canonicalize type %s: %w", t, err)
	}
	defer f.Close()
	if _, err := f.Write([]byte("system_u:object_r:" + t + ":s0\x00")); err != nil {
		if errors.Is(err, syscall.EINVAL) {
			return t, nil
		}
		return "", fmt.Errorf("canonicalize type %s: %w", t, err)
	}
	buf := make([]byte, 4096)
	n, err := f.Read(buf)
	if err != nil {
		return "", fmt.Errorf("canonicalize type %s: %w", t, err)
	}
	canonical, err := contextType(string(buf[:n]))
	if err != nil {
		return "", fmt.Errorf("canonicalize type %s: %w", t, err)
	}
	return canonical, nil
}

// contextType is the type of an SELinux context, user:role:type:level,
// as the kernel writes it, with a trailing NUL.
func contextType(context string) (string, error) {
	fields := strings.Split(strings.TrimRight(context, "\x00"), ":")
	if len(fields) < 4 || fields[2] == "" {
		return "", fmt.Errorf("unexpected context %q", context)
	}
	return fields[2], nil
}

// labelNew gives paths a tool moved in the label policy assigns them, as
// a tool that builds elsewhere keeps the build directory's label, which
// services may not run: one restorecon over all of them when SELinux is
// enabled (enforcing or permissive: <selinuxFS>/enforce exists), nothing
// otherwise. Paths go to restorecon NUL-separated on stdin, so any byte in
// a name passes; -i skips paths that are gone. Its error is Run's.
func labelNew(c *resource.Ctx, paths ...string) error {
	return restoreLabels(c, paths, "-i")
}

// labelTree is labelNew for trees: each path and everything under it,
// links not followed, as gem moves in extensions it built elsewhere.
func labelTree(c *resource.Ctx, paths ...string) error {
	return restoreLabels(c, paths, "-R", "-i")
}

// restoreLabels runs restorecon with args over paths when SELinux is
// enabled.
func restoreLabels(c *resource.Ctx, paths []string, args ...string) error {
	if len(paths) == 0 {
		return nil
	}
	_, err := os.Stat(filepath.Join(selinuxFS, "enforce"))
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	_, err = runRestorecon(c, paths, args...)
	return err
}

// runRestorecon runs restorecon with args over paths and returns its
// output; no paths gives "". The paths go on standard input,
// NUL-separated: restorecon expands globs in them, so they are escaped.
func runRestorecon(c *resource.Ctx, paths []string, args ...string) (string, error) {
	if len(paths) == 0 {
		return "", nil
	}
	var in strings.Builder
	for _, p := range paths {
		in.WriteString(globEscape(p, ""))
		in.WriteByte(0)
	}
	return c.Run(resource.Command{Name: "restorecon", Args: append(args, "-0", "-f", "-"), Stdin: in.String()})
}
