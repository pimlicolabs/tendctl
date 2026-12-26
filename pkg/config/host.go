package config

import (
	"encoding/json"
	"fmt"

	"github.com/zclconf/go-cty/cty"
	ctyjson "github.com/zclconf/go-cty/cty/json"

	"github.com/pimlicolabs/tendctl/pkg/facts"
)

// hostType is the type of the `host` object: facts.Facts as its JSON names
// it. Stating it, rather than inferring it from a value, lets configs be
// checked without facts, and makes host.interfaces a map.
var hostType = cty.Object(map[string]cty.Type{
	"os": cty.Object(map[string]cty.Type{
		"id":         cty.String,
		"version_id": cty.String,
		"codename":   cty.String,
		"family":     cty.String,
	}),
	"arch":     cty.String,
	"hostname": cty.String,
	"user":     cty.String,
	"group":    cty.String,
	"home":     cty.String,
	"interfaces": cty.Map(cty.Object(map[string]cty.Type{
		"ipv4": cty.List(cty.String),
		"ipv6": cty.List(cty.String),
	})),
	"selinux": cty.String,
})

// fleetType is the type of the `fleet` object when there is no fleet file to
// say what is in it. Hosts can have different variables, so the hosts by name
// are an object, whose type is not known.
var fleetType = cty.Object(map[string]cty.Type{
	"hosts":  cty.DynamicPseudoType,
	"groups": cty.DynamicPseudoType,
	"host": cty.Object(map[string]cty.Type{
		"name":   cty.String,
		"groups": cty.List(cty.String),
		"vars":   cty.DynamicPseudoType,
	}),
})

// hostValue converts facts to the `host` object.
func hostValue(f facts.Facts) (cty.Value, error) {
	if f.Interfaces == nil {
		f.Interfaces = map[string]facts.Interface{}
	}
	for name, i := range f.Interfaces {
		if i.IPv4 == nil {
			i.IPv4 = []string{}
		}
		if i.IPv6 == nil {
			i.IPv6 = []string{}
		}
		f.Interfaces[name] = i
	}
	raw, err := json.Marshal(f)
	if err != nil {
		return cty.NilVal, err
	}
	v, err := ctyjson.Unmarshal(raw, hostType)
	if err != nil {
		return cty.NilVal, fmt.Errorf("host facts: %w", err)
	}
	return v, nil
}
