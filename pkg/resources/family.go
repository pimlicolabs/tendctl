package resources

import (
	"fmt"

	"github.com/pimlicolabs/tendctl/pkg/facts"
)

// requireFamily fails unless the host is of the given family, read with
// facts.ReadOS(). Family-specific types call it first in Read, so a plan
// on another family fails with a hint instead of a missing command. It
// reads /etc/os-release on each call: one small file, no cache.
func requireFamily(typeName, family string) error {
	o, err := facts.ReadOS()
	if err != nil {
		return err
	}
	return familyError(typeName, family, o)
}

// familyError is requireFamily's decision, pure for tests.
func familyError(typeName, family string, o facts.OS) error {
	if o.Family == family {
		return nil
	}
	host := o.ID
	if o.VersionID != "" {
		host += " " + o.VersionID
	}
	have := o.Family
	if have == "" {
		have = "unknown"
	}
	return fmt.Errorf("%s works only on the %s family, and this host is %s (%s family): guard it with when = host.os.family == %q",
		typeName, family, host, have, family)
}
