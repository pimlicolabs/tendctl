// Package providers holds tend's own providers, each a program of its own.
package providers

import (
	"os/exec"
	"strings"
	"testing"
)

// TestImports keeps the providers apart from the rest of tend: what they need
// of it is what any provider can have.
func TestImports(t *testing.T) {
	out, err := exec.Command("go", "list", "-f", `{{range .Imports}}{{$.ImportPath}} {{.}}{{"\n"}}{{end}}`, "./...").Output()
	if err != nil {
		t.Fatal(err)
	}
	const module = "github.com/pimlicolabs/tendctl/"
	for _, line := range strings.Fields(strings.ReplaceAll(string(out), " ", "->")) {
		from, to, _ := strings.Cut(line, "->")
		if strings.HasPrefix(to, module) && to != module+"pkg/provider" && to != module+"pkg/resource" && !strings.HasPrefix(to, from) {
			t.Errorf("%s imports %s", from, to)
		}
	}
}
