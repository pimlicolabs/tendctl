package resources

import "os"

// copyHint is what a validate command has to do about its copy.
const copyHint = "switch users with su or runuser, as sudo closes the copy"

// copyToValidate makes the validateCopy of content: a file without a name, which
// the command gets as a descriptor.
func copyToValidate(content []byte, own func(*os.File) error) (validateCopy, error) {
	f, err := unnamedCopy(content, own)
	if err != nil {
		return validateCopy{}, err
	}
	// 3 is the first of files.
	return validateCopy{path: "/proc/self/fd/3", files: []*os.File{f}, drop: func() { f.Close() }}, nil
}

// unnamedCopy is content in a file without a name, reached through its
// descriptor alone, with the owner and mode that own gives it.
func unnamedCopy(content []byte, own func(*os.File) error) (*os.File, error) {
	f, err := os.CreateTemp("", "tend-validate-*")
	if err != nil {
		return nil, err
	}
	if err = os.Remove(f.Name()); err == nil {
		_, err = f.Write(content)
	}
	if err == nil {
		err = own(f)
	}
	if err != nil {
		f.Close()
		return nil, err
	}
	return f, nil
}
