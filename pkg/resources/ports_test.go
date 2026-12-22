package resources

import (
	"strings"
	"testing"
)

func TestCheckPort(t *testing.T) {
	for _, tc := range []struct{ port, want string }{
		{"443", "443"},
		{"1", "1"},
		{"65535", "65535"},
		{"08080", "8080"},
		{"00022", "22"},
		{"10000-10100", "10000-10100"},
		{"60000:61000", "60000-61000"},
		{"1-65535", "1-65535"},
		{"0080-00443", "80-443"},
	} {
		got, err := checkPort(tc.port)
		if err != nil || got != tc.want {
			t.Errorf("checkPort(%q) = %q, %v; want %q", tc.port, got, err, tc.want)
		}
	}
	const notAPort = `must be a port from 1 to 65535, such as "8080", or a range, such as "10000-10100"`
	for _, tc := range []struct{ port, err string }{
		{"", `port "" ` + notAPort},
		{"0", `port "0" ` + notAPort},
		{"65536", `port "65536" ` + notAPort},
		{"-1", `port "-1" ` + notAPort},
		{"ssh", `port "ssh" ` + notAPort},
		{"80,443", `port "80,443" ` + notAPort},
		{" 8080", `port " 8080" ` + notAPort},
		{"8080 ", `port "8080 " ` + notAPort},
		{"1-2-3", `port "1-2-3" ` + notAPort},
		{"123456", `port "123456" ` + notAPort},
		{"0-10", `port "0-10" ` + notAPort},
		{"10-65536", `port "10-65536" ` + notAPort},
		{"10-", `port "10-" ` + notAPort},
		{"８０", `port "８０" ` + notAPort},
		{"20-10", `port range "20-10" must go from low to high`},
		{"80-80", `port range "80-80" is one port: write "80"`},
		{"80:80", `port range "80:80" is one port: write "80"`},
		{"080-80", `port range "080-80" is one port: write "80"`},
	} {
		got, err := checkPort(tc.port)
		if err == nil || !strings.Contains(err.Error(), tc.err) {
			t.Errorf("checkPort(%q) = %q, %v; want an error with %q", tc.port, got, err, tc.err)
		}
	}
}
