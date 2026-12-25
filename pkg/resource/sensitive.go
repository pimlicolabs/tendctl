package resource

import (
	"encoding/json"
	"fmt"
	"strings"

	"github.com/pimlicolabs/tendctl/pkg/secret"
)

// DecodeSensitive is Decode for a spec of which some attributes are sensitive:
// its error shows nothing of them. An error can quote what is in the spec, or a
// part of that, so it is given only when it is the same with another text there.
func (t *Type) DecodeSensitive(raw json.RawMessage, sensitive []string) (any, error) {
	spec, err := t.decode(raw)
	if err == nil || len(sensitive) == 0 {
		return spec, err
	}
	masked, _ := secret.Mask(raw, sensitive)
	if _, other := t.decode(masked); other != nil && other.Error() == err.Error() {
		return nil, err
	}
	return nil, fmt.Errorf("it is wrong because of a sensitive value, so the reason is not shown (sensitive here: %s)", strings.Join(sensitive, ", "))
}

// ShownID returns id, that of the spec raw, as it is printed when some of its
// attributes are sensitive: made of the spec without them. hide takes sensitive
// texts out of an ID that cannot be made so.
func (t *Type) ShownID(raw json.RawMessage, sensitive []string, id string, hide func(string) string) string {
	if len(sensitive) == 0 {
		return hide(id)
	}
	masked, _ := secret.Mask(raw, sensitive)
	if spec, err := t.decode(masked); err == nil {
		return hide(t.id(spec))
	}
	var attrs map[string]any
	json.Unmarshal(masked, &attrs)
	for _, v := range attrs {
		if v == id {
			return hide(id) // it is an attribute that is not sensitive
		}
	}
	if shown := hide(id); shown != id {
		return shown
	}
	return secret.Shown
}

// HiddenFiles returns the paths of the files that a resource with the spec
// writes or edits, and those of the links to them: when a part of the spec is
// sensitive, it can be in them, and plans hide them (Ctx.Secret).
func (t *Type) HiddenFiles(c *Ctx, spec any) []string {
	paths, _ := t.ManagedPaths(c, spec) // an error fails the plan by itself
	if t.ClaimsPath {
		paths = append(paths, t.id(spec))
	}
	if file := t.EditedFile(spec); file != "" {
		paths = append(paths, file)
	}
	var out []string
	for _, p := range paths {
		out = append(append(out, p, RealFile(p)), Links(p)...)
	}
	return out
}
