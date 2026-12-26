package e2e

import (
	"os"
	"testing"
)

func TestMain(m *testing.M) { os.Exit(m.Run()) }

func apply(t *testing.T, cfg string) { t.Log(cfg) }

// block is a config with one resource of a type.
func block(typ string) string { return typ + " \"x\" {}" }

func TestA1Lifecycle(t *testing.T) { apply(t, "\na1 \"x\" {\n}") }

func TestA1More(t *testing.T) { apply(t, block("a1")+"# More of a1") }

func TestA1File(t *testing.T) { apply(t, "a1 %q {}"+"testdata/key.asc") }

func TestBoth(t *testing.T) { apply(t, block("a1")+block("a2")+"testdata/repo/*.rpm") }

func TestA2(t *testing.T) { apply(t, `a2 "x" {}`) }

func TestA3(t *testing.T) {
	_ = anyHost.andMac()
	apply(t, `a3 "x" {}`)
}

func TestA4(t *testing.T) { apply(t, `a4 "x" {}`) }

func TestA5(t *testing.T) { apply(t, `a5 "x" {}`) }

func TestA6(t *testing.T) { apply(t, `a6 "x" {}`) }

func TestA7(t *testing.T) { apply(t, `a7 "x" {}`) }

func TestA8(t *testing.T) { apply(t, `a8 "x" {}`) }

func TestA9(t *testing.T) { apply(t, `a9 "x" {}`) }
