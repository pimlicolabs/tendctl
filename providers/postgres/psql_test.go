package main

import (
	"errors"
	"testing"
)

// psql shows a part of the statement, cut anywhere: also in a secret.
func TestPsqlError(t *testing.T) {
	for in, want := range map[string]string{
		"psql: exit status 3\nERROR:  \"x\" is not a valid encoding name\nLINE 1: create database \"enc\" encoding E'enc''odi...\n                               ^\nHINT:  none": "psql: exit status 3\nERROR:  \"x\" is not a valid encoding name\nHINT:  none",
		"ERROR:  bad\nLINE 12: ...ecret'":   "ERROR:  bad",
		"ERROR:  bad\nLINE 2: a\n        ^": "ERROR:  bad",
		"ERROR:  bad\nDETAIL:  ONLINE 1: x": "ERROR:  bad\nDETAIL:  ONLINE 1: x",
	} {
		if got := (psqlError{errors.New(in)}).Error(); got != want {
			t.Errorf("%q: got %q, want %q", in, got, want)
		}
	}
}
