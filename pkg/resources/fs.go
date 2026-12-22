package resources

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"

	"github.com/pimlicolabs/tendctl/pkg/resource"
)

// meta is the ownership and permissions of a path.
type meta struct {
	Mode  string `json:"mode"`
	Owner string `json:"owner"`
	Group string `json:"group"`
}

// checkPath requires an absolute, clean path.
func checkPath(p string) error {
	if !filepath.IsAbs(p) {
		return fmt.Errorf("path %q must be absolute", p)
	}
	if filepath.Clean(p) != p {
		return fmt.Errorf("path %q is not clean; write %q", p, filepath.Clean(p))
	}
	return nil
}

// checkMeta fills in defaults and validates permissions and ownership.
func checkMeta(m *meta, defaultMode string) error {
	if m.Mode == "" {
		m.Mode = defaultMode
	}
	v, err := strconv.ParseUint(m.Mode, 8, 32)
	if err != nil || v > 0o7777 || len(m.Mode) != 4 {
		return fmt.Errorf("mode %q must be four octal digits, such as \"0644\"", m.Mode)
	}
	if m.Owner == "" {
		m.Owner = "root"
	}
	if m.Group == "" {
		m.Group = "root"
	}
	return nil
}

// fileMode converts a mode string to Go's representation, including the
// setuid, setgid and sticky bits.
func fileMode(s string) os.FileMode {
	v, _ := strconv.ParseUint(s, 8, 32)
	mode := os.FileMode(v & 0o777)
	if v&0o4000 != 0 {
		mode |= os.ModeSetuid
	}
	if v&0o2000 != 0 {
		mode |= os.ModeSetgid
	}
	if v&0o1000 != 0 {
		mode |= os.ModeSticky
	}
	return mode
}

// modeString converts Go's mode to four octal digits.
func modeString(m os.FileMode) string {
	v := uint32(m.Perm())
	if m&os.ModeSetuid != 0 {
		v |= 0o4000
	}
	if m&os.ModeSetgid != 0 {
		v |= 0o2000
	}
	if m&os.ModeSticky != 0 {
		v |= 0o1000
	}
	return fmt.Sprintf("%04o", v)
}

// statMeta reads a path's permissions and ownership without following a
// final symlink.
func statMeta(fi os.FileInfo) meta {
	st := fi.Sys().(*syscall.Stat_t)
	return meta{
		Mode:  modeString(fi.Mode()),
		Owner: userName(st.Uid),
		Group: groupName(st.Gid),
	}
}

func userName(uid uint32) string {
	id := strconv.FormatUint(uint64(uid), 10)
	if u, err := user.LookupId(id); err == nil {
		return u.Username
	}
	return id
}

func groupName(gid uint32) string {
	id := strconv.FormatUint(uint64(gid), 10)
	if g, err := user.LookupGroupId(id); err == nil {
		return g.Name
	}
	return id
}

func lookupIDs(owner, group string) (uid, gid int, err error) {
	u, err := user.Lookup(owner)
	if err != nil {
		return 0, 0, fmt.Errorf("owner: %w", err)
	}
	g, err := user.LookupGroup(group)
	if err != nil {
		return 0, 0, fmt.Errorf("group: %w", err)
	}
	uid, _ = strconv.Atoi(u.Uid)
	gid, _ = strconv.Atoi(g.Gid)
	return uid, gid, nil
}

// applyMeta sets ownership, then permissions (chown clears setuid bits).
func applyMeta(path string, m meta) error {
	uid, gid, err := lookupIDs(m.Owner, m.Group)
	if err != nil {
		return err
	}
	if err := os.Lchown(path, uid, gid); err != nil {
		return err
	}
	return os.Chmod(path, fileMode(m.Mode))
}

// writeFile replaces path's content atomically with the given metadata,
// keeping the SELinux label of the file it replaces.
// A non-empty validate is a shell command that must accept the new content
// first; %s in it is the path of the new content.
func writeFile(path string, content []byte, m meta, validate string) error {
	// The name starts with a dot and contains one, so directories that skip
	// such names, like sudoers.d, never read a half-written file.
	tmp, err := os.CreateTemp(filepath.Dir(path), "."+filepath.Base(path)+".tend-*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if _, err := tmp.Write(content); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := applyMeta(tmp.Name(), m); err != nil {
		return err
	}
	if err := copyLabel(path, tmp.Name()); err != nil {
		return err
	}
	if validate != "" {
		cmd := strings.ReplaceAll(validate, "%s", "'"+strings.ReplaceAll(tmp.Name(), "'", `'\''`)+"'")
		if out, err := exec.Command("sh", "-c", cmd).CombinedOutput(); err != nil {
			return fmt.Errorf("validate %s: %w\n%s", path, err, strings.TrimSpace(string(out)))
		}
	}
	return os.Rename(tmp.Name(), path)
}

func sha256Hex(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

func sha256File(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// backupPath is where the original of an adopted path is kept.
func backupPath(c *resource.Ctx, path string) string {
	return filepath.Join(c.BackupDir, sha256Hex([]byte(path))[:16]+"-"+filepath.Base(path))
}

// moveToBackup moves whatever is at path into the backup directory.
func moveToBackup(c *resource.Ctx, path string) (string, error) {
	if err := os.MkdirAll(c.BackupDir, 0o700); err != nil {
		return "", err
	}
	dst := backupPath(c, path)
	if err := os.RemoveAll(dst); err != nil {
		return "", err
	}
	if err := move(path, dst); err != nil {
		return "", fmt.Errorf("back up %s: %w", path, err)
	}
	return dst, nil
}

// copyToBackup copies the regular file at path into the backup directory,
// with its permissions, ownership and SELinux label.
func copyToBackup(c *resource.Ctx, path string) (string, error) {
	if err := os.MkdirAll(c.BackupDir, 0o700); err != nil {
		return "", err
	}
	dst := backupPath(c, path)
	if err := copyFile(path, dst); err != nil {
		return "", fmt.Errorf("back up %s: %w", path, err)
	}
	return dst, nil
}

// restoreBackup moves a backup back to path, replacing what is there.
func restoreBackup(backup, path string) error {
	if err := os.RemoveAll(path); err != nil {
		return err
	}
	return move(backup, path)
}

// move renames src to dst, copying a regular file when they are on
// different filesystems.
func move(src, dst string) error {
	err := os.Rename(src, dst)
	if !errors.Is(err, syscall.EXDEV) {
		return err
	}
	if err := copyFile(src, dst); err != nil {
		return err
	}
	return os.Remove(src)
}

// copyFile copies a regular file with its permissions, ownership and SELinux
// label.
func copyFile(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	fi, err := in.Stat()
	if err != nil {
		return err
	}
	if !fi.Mode().IsRegular() {
		return fmt.Errorf("%s is not a regular file", src)
	}
	out, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		out.Close()
		return err
	}
	if err := out.Close(); err != nil {
		return err
	}
	st := fi.Sys().(*syscall.Stat_t)
	if err := os.Lchown(dst, int(st.Uid), int(st.Gid)); err != nil {
		return err
	}
	if err := os.Chmod(dst, fi.Mode()&(os.ModePerm|os.ModeSetuid|os.ModeSetgid|os.ModeSticky)); err != nil {
		return err
	}
	return copyLabel(src, dst)
}

// lstat returns the file info, or nil when nothing exists at path.
func lstat(path string) (os.FileInfo, error) {
	fi, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	return fi, err
}
