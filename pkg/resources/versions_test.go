package resources

import (
	"testing"
)

func TestVersionAtLeast(t *testing.T) {
	for _, tc := range []struct {
		have, min string
		want      bool
	}{
		{"6.14.11", "7", false},
		{"7", "7", true},
		{"7.0.0", "7", true},
		{"7", "7.0.1", false},
		{"10.9.9", "7", true},
		{"0.9.2", "0.9.2", true},
		{"0.9.10", "0.9.2", true},
		{"0.9.1", "0.9.2", false},
		{"0.9.2+3", "0.9.2", true},
		{"0.9.2-rc1", "0.9.2", true},
		{"0.13.14", "0.8", true},
		{"0.7.22", "0.8", false},
		{"0.8.0", "0.8", true},
		{"1.0", "0.9.2", true},
		{"01.02", "1.2", true},
		{"1.10", "1.9", true},
		{"99999999999999999999.0", "99999999999999999998.9", true},
		{"x", "1", false},
		{"", "0", true},
		{"2.x", "2.0", true},
		{"2.x", "2.1", false},
	} {
		if got := versionAtLeast(tc.have, tc.min); got != tc.want {
			t.Errorf("versionAtLeast(%q, %q) = %v, want %v", tc.have, tc.min, got, tc.want)
		}
	}
}

func TestRequireVersion(t *testing.T) {
	err := requireVersion("npm", "6.14.11", "7", "npm_package")
	if err == nil || err.Error() != "npm 6.14.11 is too old: npm_package needs 7 or later" {
		t.Errorf("npm 6: %v", err)
	}
	if err := requireVersion("uv", "0.13.14", "0.9.2", "uv_tool"); err != nil {
		t.Errorf("uv 0.13.14: %v", err)
	}
}
