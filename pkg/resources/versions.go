package resources

import (
	"fmt"
	"strings"

	"github.com/pimlicolabs/tendctl/pkg/resource"
)

// requireVersion fails when have, the version a tool printed, is older
// than min, the oldest a type works with. Its result is kept for the run
// (c.Once, keyed by tool, min and typeName).
func requireVersion(c *resource.Ctx, tool, have, min, typeName string) error {
	return c.Once("requireVersion "+tool+" "+min+" "+typeName, func() error {
		if versionAtLeast(have, min) {
			return nil
		}
		return fmt.Errorf("%s %s is too old: %s needs %s or later", tool, have, typeName, min)
	})
}

// versionAtLeast compares dot-separated versions field by field, each by
// its leading digits as a number ("0.9.2+3" is 0, 9, 2; no digits is 0),
// with missing fields 0: "7" equals "7.0.0".
func versionAtLeast(have, min string) bool {
	h, m := strings.Split(have, "."), strings.Split(min, ".")
	for i := range max(len(h), len(m)) {
		a, b := versionField(h, i), versionField(m, i)
		if len(a) != len(b) {
			return len(a) > len(b)
		}
		if a != b {
			return a > b
		}
	}
	return true
}

// versionField is the number that field i of f starts with, without
// leading zeros, as digits: "" for 0 or a missing field. Comparing the
// lengths, then the digits, orders numbers of any size.
func versionField(f []string, i int) string {
	if i >= len(f) {
		return ""
	}
	digits := f[i][:len(f[i])-len(strings.TrimLeft(f[i], "0123456789"))]
	return strings.TrimLeft(digits, "0")
}
