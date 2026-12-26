package e2e

import "testing"

type hosts struct{ mac bool }

func (w hosts) andMac() hosts { return hosts{true} }

var anyHost, macHosts = hosts{}, hosts{true}

func TestMac(t *testing.T) {
	_ = macHosts
	apply(t, "")
}
