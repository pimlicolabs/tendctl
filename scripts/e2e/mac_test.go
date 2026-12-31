package main

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestMacDestinations(t *testing.T) {
	dests, err := destinations("user@mini, vm1,vm2")
	if err != nil || !slices.Equal(dests, []string{"user@mini", "vm1", "vm2"}) {
		t.Fatalf("Macs: %q, %v", dests, err)
	}
	for _, bad := range []string{"vm1,,vm2", "vm1,", "vm1, vm1", "  ", "vm1, -V", "vm1 vm2"} {
		if _, err := destinations(bad); err == nil {
			t.Errorf("accepted %q", bad)
		}
	}
}

func TestIdentifyMacs(t *testing.T) {
	bin := t.TempDir()
	const ssh = `#!/bin/sh
case "$5" in
  offline*) exit 255 ;;
  bad) echo "Darwin arm64" ;;
  *) echo "Darwin arm64"; echo "ABCDEF01-1234-5678-9ABC-FEDCBA987654" ;;
esac
`
	if err := os.WriteFile(filepath.Join(bin, "ssh"), []byte(ssh), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin)
	macs, err := identifyMacs(t.Context(), []string{"offline", "mini"})
	if err != nil || len(macs) != 1 || macs[0].dest != "mini" || macs[0].arch != "arm64" {
		t.Fatalf("remaining Mac %v, %v", macs, err)
	}
	for _, tc := range []struct {
		dests []string
		want  string
	}{
		{[]string{"mini", "user@mini"}, "same Mac"},
		{[]string{"offline1", "offline2"}, "none of the Macs"},
		{[]string{"mini", "bad"}, "cannot read the hardware UUID"},
	} {
		if _, err := identifyMacs(t.Context(), tc.dests); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%v: got %v, want %q", tc.dests, err, tc.want)
		}
	}
}
