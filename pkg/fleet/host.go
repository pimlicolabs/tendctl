package fleet

import (
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/hashicorp/hcl/v2"

	"github.com/pimlicolabs/tendctl/pkg/config"
	"github.com/pimlicolabs/tendctl/pkg/facts"
	"github.com/pimlicolabs/tendctl/pkg/graph"
	"github.com/pimlicolabs/tendctl/pkg/resource"
	"github.com/pimlicolabs/tendctl/pkg/resources"
	"github.com/pimlicolabs/tendctl/pkg/secret"
	"github.com/pimlicolabs/tendctl/pkg/target"
)

// Reached says how the host is reached: "deploy@web-1", "container web-1", or
// "(from the environment)" for what the fleet file read there. With show it says
// so also when that is sensitive.
func (h *Host) Reached(show bool) string {
	switch {
	case h.reached.Sensitive && !show:
		return secret.Shown
	case h.reached.Env && !h.reached.Sensitive || h.SSH == "" && h.Container == "":
		return fromEnvironment
	case h.Container != "":
		return "container " + h.Container
	}
	return h.SSH
}

// Hide returns err, of a run on the host, without what is not printed of how the
// host is reached.
func (h *Host) Hide(err error) error { return secret.New(h.secrets...).Error(err) }

// Target returns the target that reaches the host. It connects to nothing yet.
// Its error does not name the host.
func (h *Host) Target(o Options) (target.Target, error) {
	if len(h.lacks) > 0 {
		return nil, errors.New(strings.Join(h.lacks, "; "))
	}
	r := &target.Remote{State: o.State, Binary: o.Binary, Providers: o.Providers, Reveal: o.Reveal}
	if h.Container != "" {
		r.Transport = &target.Docker{Container: h.Container}
		return r, nil
	}
	// ssh takes the first value that it is given for most options.
	r.Transport = &target.SSH{Destination: h.SSH, Options: slices.Concat(h.sshOptions, o.SSHOptions), Dir: h.fleet.dir}
	r.HideClient = h.optionsHidden && !o.Reveal
	r.SudoPassword = o.SudoPassword
	if h.sudoPassword != nil {
		r.SudoPassword = *h.sudoPassword
	}
	return r, nil
}

// Config evaluates the host's config with its values. Without facts the config
// is only checked: a value that needs an environment variable that is not set
// is then unknown, and otherwise an error. providers is
// config.Options.Providers. The result is never nil.
func (h *Host) Config(fs *facts.Facts, providers func(graph.Provider) (resource.Registry, error)) (*config.Result, hcl.Diagnostics) {
	if diags := h.errors(fs != nil); diags.HasErrors() {
		return &config.Result{}, h.fleet.hide(diags)
	}
	values := map[string]config.Input{}
	for name, v := range h.Values {
		values[name] = config.Input{Value: v.marked, Range: v.Range, Env: v.Env}
	}
	if fs != nil {
		own := *fs // the loader writes into the interfaces
		own.Interfaces = maps.Clone(fs.Interfaces)
		fs = &own
	}
	res, diags := config.Load(config.Options{
		Dirs: h.paths(), Facts: fs, Registry: resources.Registry(), Providers: providers,
		Fleet: &config.Fleet{Host: h.Name, Values: values, Object: h.fleet.object(h), Errors: h.fleet.errors(fs != nil)},
	})
	return res, h.fleet.hide(diags)
}

// errors returns what is wrong with the host's values. Only for a run is it an
// error that one needs an environment variable that is not set.
func (h *Host) errors(run bool) hcl.Diagnostics {
	var diags hcl.Diagnostics
	for _, text := range h.conflicts {
		diags = append(diags, &hcl.Diagnostic{Severity: hcl.DiagError, Summary: text})
	}
	for _, name := range slices.Sorted(maps.Keys(h.Values)) {
		if v := h.Values[name]; run && !v.IsWhollyKnown() {
			diags = append(diags, &hcl.Diagnostic{Severity: hcl.DiagError, Summary: fmt.Sprintf("%s: vars.%s %s", h.Name, name, v.needs()), Subject: &v.Range})
		}
	}
	return diags
}
