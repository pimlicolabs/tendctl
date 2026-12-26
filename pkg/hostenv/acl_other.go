//go:build !darwin

package hostenv

// hasACL: elsewhere, an ACL that lets someone write shows in the group's bits.
func hasACL(string) bool { return false }
