package main

import (
	"fmt"
	"sort"
	"strings"

	"github.com/hashicorp/hcl/v2"
	"github.com/hashicorp/hcl/v2/hclsyntax"
	"github.com/hashicorp/hcl/v2/hclwrite"
	"github.com/zclconf/go-cty/cty"
	"github.com/zclconf/go-cty/cty/function"

	"github.com/pimlicolabs/tendctl/pkg/config"
)

// functionExamples has a call of every function. The reference shows it
// with the result the function really returns.
var functionExamples = map[string]string{
	"base64decode":   `base64decode("dGVuZA==")`,
	"base64encode":   `base64encode("tend")`,
	"can":            `can(regex("^v[0-9]+$", "v12"))`,
	"coalesce":       `coalesce(null, "fallback")`,
	"concat":         `concat(["curl"], ["git", "jq"])`,
	"contains":       `contains(["dev", "staging"], "dev")`,
	"distinct":       `distinct(["git", "jq", "git"])`,
	"env":            `env("DATABASE_URL")`,
	"dirset":         `dirset("files/app", "**")`,
	"file":           `file("keys/docker.asc")`,
	"filebase64":     `filebase64("files/logo.png")`,
	"fileexecutable": `fileexecutable("files/deploy.sh") ? "0755" : "0644"`,
	"fileexists":     `fileexists("files/motd") ? file("files/motd") : ""`,
	"fileset":        `fileset("files/app", "**/*.conf")`,
	"sensitive":      `sensitive(trimspace(file("secrets/api.key")))`,
	"setsubtract":    `setsubtract(["api", "web", "db"], ["db"])`,
	"symlinkset":     `symlinkset("files/app", "**")`,
	"flatten":        `flatten([["curl"], ["git", "jq"]])`,
	"format":         `format("%s:%d", "127.0.0.1", 8080)`,
	"indent":         `indent(2, "first\nsecond")`,
	"join":           `join(", ", ["curl", "git"])`,
	"jsondecode":     `jsondecode("{\"port\": 8080, \"tags\": [\"web\", 1]}")`,
	"jsonencode":     `jsonencode({ port = 8080, tls = true })`,
	"keys":           `keys({ web = 8080, api = 9090 })`,
	"length":         `length(["curl", "git"])`,
	"lookup":         `lookup({ web = 8080 }, "api", 80)`,
	"lower":          `lower("Web-1")`,
	"merge":          `merge({ web = 8080, api = 9090 }, { api = 9091 })`,
	"one":            `one([for name, port in { web = 80, api = 9090 } : name if port < 1024])`,
	"plistencode":    `plistencode({ Label = "com.example.backup", RunAtLoad = true })`,
	"range":          `[for n in range(1, 4) : format("web-%d", n)]`,
	"regex":          `regex("^v([0-9]+)[.]([0-9]+)", "v1.28.3")`,
	"replace":        `replace("Web 1 (old)", "/[^A-Za-z0-9]+/", "-")`,
	"sort":           `sort(["jq", "curl", "git"])`,
	"split":          `split(",", "curl,git,jq")`,
	"templatefile":   `templatefile("Caddyfile.tmpl", { domain = var.domain })`,
	"tolist":         `tolist(toset(["jq", "git", "jq"]))`,
	"tomap":          `tomap({ web = "8080", api = "9090" })`,
	"toset":          `toset(["jq", "git", "jq"])`,
	"trimprefix":     `trimprefix("v1.2.3", "v")`,
	"trimspace":      `trimspace("  tend\n")`,
	"trimsuffix":     `trimsuffix("web.service", ".service")`,
	"try":            `try(jsondecode("{\"port\": 8080}").host, "127.0.0.1")`,
	"upper":          `upper("web")`,
	"urlencode":      `"https://example.com/k3s/${urlencode("v1.31.4+k3s1")}"`,
	"values":         `values({ web = 8080, api = 9090 })`,
	"yamldecode":     `yamldecode("port: 8080\ntags: [web, 1]\n")`,
	"yamlencode":     `yamlencode({ port = 8080, tags = ["web", "yes"] })`,
}

// readsInputs names the functions whose result depends on the machine tend
// runs on, so their examples show none.
var readsInputs = map[string]bool{
	"env": true, "file": true, "templatefile": true, "filebase64": true,
	"fileexecutable": true, "fileexists": true, "fileset": true, "dirset": true, "symlinkset": true,
	"sensitive": true, // which shows nowhere
}

func functionEntries() ([]entry, error) {
	fns := config.Functions(".", true)
	var out []entry
	for name, f := range fns {
		example, ok := functionExamples[name]
		if !ok {
			return nil, fmt.Errorf("function %s has no example", name)
		}
		if !readsInputs[name] {
			result, err := evaluate(example, fns)
			if err != nil {
				return nil, fmt.Errorf("example of function %s: %w", name, err)
			}
			example += "\n# " + strings.ReplaceAll(strings.TrimSuffix(result, "\n"), "\n", "\n# ")
		}
		out = append(out, entry{Name: name, Type: signature(name, f), Doc: f.Description(), Example: example})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out, nil
}

// evaluate returns the value of an expression, in HCL syntax.
func evaluate(src string, fns map[string]function.Function) (string, error) {
	expr, diags := hclsyntax.ParseExpression([]byte(src), "example", hcl.InitialPos)
	if diags.HasErrors() {
		return "", diags
	}
	v, diags := expr.Value(&hcl.EvalContext{Functions: fns})
	if diags.HasErrors() {
		return "", diags
	}
	if v.Type() == cty.String && strings.Contains(v.AsString(), "\n") {
		return v.AsString(), nil
	}
	return string(hclwrite.TokensForValue(v).Bytes()), nil
}

func signature(name string, f function.Function) string {
	var params []string
	for _, p := range f.Params() {
		params = append(params, p.Name)
	}
	if v := f.VarParam(); v != nil {
		params = append(params, v.Name+"...")
	}
	return name + "(" + strings.Join(params, ", ") + ")"
}
