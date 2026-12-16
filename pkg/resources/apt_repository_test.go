package resources

import (
	"slices"
	"testing"
)

func TestSourceURIs(t *testing.T) {
	list := "# comment\ndeb [arch=amd64 signed-by=/etc/apt/keyrings/x.gpg] https://cli.github.com/packages/ stable main\ndeb-src http://a.example/ubuntu noble main\n"
	if got := sourceURIs(list, ".list"); !slices.Equal(got, []string{"https://cli.github.com/packages/", "http://a.example/ubuntu"}) {
		t.Fatalf(".list: %v", got)
	}
	sources := "Types: deb\nURIs: https://download.docker.com/linux/ubuntu\nSuites: noble\n\nTypes: deb\nURIs: http://b.example http://c.example\n"
	if got := sourceURIs(sources, ".sources"); !slices.Equal(got, []string{"https://download.docker.com/linux/ubuntu", "http://b.example", "http://c.example"}) {
		t.Fatalf(".sources: %v", got)
	}
}
