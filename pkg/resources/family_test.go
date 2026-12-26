package resources

import (
	"testing"

	"github.com/pimlicolabs/tendctl/pkg/facts"
)

func TestFamilyError(t *testing.T) {
	if err := familyError("dnf_package", "rhel", facts.OS{ID: "rocky", VersionID: "9.6", Family: "rhel"}); err != nil {
		t.Errorf("rhel on rhel: %v", err)
	}
	for _, tc := range []struct {
		typ, family string
		os          facts.OS
		want        string
	}{
		{"dnf_package", "rhel", facts.OS{ID: "debian", VersionID: "13", Family: "debian"},
			`dnf_package works only on the rhel family, and this host is debian 13 (debian family): guard it with when = host.os.family == "rhel"`},
		{"apt_package", "debian", facts.OS{ID: "fedora", VersionID: "45", Family: "rhel"},
			`apt_package works only on the debian family, and this host is fedora 45 (rhel family): guard it with when = host.os.family == "debian"`},
		{"apt_package", "debian", facts.OS{ID: "macos", VersionID: "27.3.1", Family: "macos"},
			`apt_package works only on the debian family, and this host is macos 27.3.1 (macos family): guard it with when = host.os.family == "debian"`},
		{"debconf", "debian", facts.OS{ID: "arch", Family: ""},
			`debconf works only on the debian family, and this host is arch (unknown family): guard it with when = host.os.family == "debian"`},
		{"dnf_repository", "rhel", facts.OS{ID: "alpine", VersionID: "3.21.0"},
			`dnf_repository works only on the rhel family, and this host is alpine 3.21.0 (unknown family): guard it with when = host.os.family == "rhel"`},
	} {
		err := familyError(tc.typ, tc.family, tc.os)
		if err == nil || err.Error() != tc.want {
			t.Errorf("%s on %+v:\n got %v\nwant %s", tc.typ, tc.os, err, tc.want)
		}
	}
}
