package resources

import (
	"os"
	"path/filepath"
)

// copyHint is what a validate command has to do about its copy.
const copyHint = "only root and the new file's owner can read the copy"

// validateDir is where copyToValidate puts copies: nobody but root can move or
// replace what root has there.
const validateDir = "/private/tmp"

// copyToValidate makes the validateCopy of content: a file in a directory of
// root's that others can only pass through, which its owner alone can read.
//
// It is not a file without a name, as on Linux: opening /dev/fd/3 on macOS
// does not open the file again, but goes on where the last reader of the
// descriptor stopped. A command that reads its file twice, as in "grep x %s &&
// visudo -cf %s", would check nothing the second time, and accept it.
func copyToValidate(content []byte, own func(*os.File) error) (validateCopy, error) {
	dir, err := os.MkdirTemp(validateDir, "tend-validate-")
	if err != nil {
		return validateCopy{}, err
	}
	c := validateCopy{path: filepath.Join(dir, "content"), drop: func() { os.RemoveAll(dir) }}
	err = func() error {
		f, err := os.OpenFile(c.path, os.O_RDWR|os.O_CREATE|os.O_EXCL, 0o600)
		if err != nil {
			return err
		}
		defer f.Close()
		if _, err := f.Write(content); err != nil {
			return err
		}
		if err := own(f); err != nil {
			return err
		}
		fi, err := f.Stat()
		if err != nil {
			return err
		}
		if err := f.Chmod(fi.Mode() & 0o500); err != nil {
			return err
		}
		return os.Chmod(dir, 0o711)
	}()
	if err != nil {
		c.drop()
		return validateCopy{}, err
	}
	return c, nil
}
