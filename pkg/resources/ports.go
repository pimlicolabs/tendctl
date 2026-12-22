package resources

import (
	"fmt"
	"regexp"
	"strconv"
)

// portPattern is a port, or a range of ports joined by "-" or ":".
var portPattern = regexp.MustCompile(`^(\d{1,5})(?:[-:](\d{1,5}))?$`)

// checkPort checks a port, or a range of ports, as firewall_port and
// selinux_port take it, and returns its canonical form: "A" or "A-B". It
// accepts "A", "A-B" and "A:B" (ufw's form), each from 1 to 65535, with
// A < B; leading zeros are dropped. Protocols are each type's own check.
func checkPort(port string) (canonical string, err error) {
	m := portPattern.FindStringSubmatch(port)
	if m == nil {
		return "", portError(port)
	}
	low, _ := strconv.Atoi(m[1])
	if low < 1 || low > 65535 {
		return "", portError(port)
	}
	if m[2] == "" {
		return strconv.Itoa(low), nil
	}
	high, _ := strconv.Atoi(m[2])
	if high < 1 || high > 65535 {
		return "", portError(port)
	}
	switch {
	case low > high:
		return "", fmt.Errorf("port range %q must go from low to high", port)
	case low == high:
		// semanage keeps 8080-8080 as 8080; ufw and firewalld would keep
		// two forms of one rule.
		return "", fmt.Errorf("port range %q is one port: write \"%d\"", port, low)
	}
	return strconv.Itoa(low) + "-" + strconv.Itoa(high), nil
}

func portError(port string) error {
	return fmt.Errorf("port %q must be a port from 1 to 65535, such as \"8080\", or a range, such as \"10000-10100\"", port)
}
