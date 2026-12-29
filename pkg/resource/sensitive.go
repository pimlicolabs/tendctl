package resource

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"

	"github.com/pimlicolabs/tendctl/pkg/secret"
	"github.com/pimlicolabs/tendctl/pkg/state"
)

// PlainError is an error of Normalize that has nothing of the spec in it, not even
// a part: it is shown also when the attribute that it is about is sensitive.
type PlainError string

// Error returns the text.
func (e PlainError) Error() string { return string(e) }

// DecodeSensitive is Decode for a spec of which some attributes are sensitive:
// its error shows nothing of them. An error can quote what is in the spec, or a
// part of that, so it is given only when it is a PlainError, or the same with
// another text there.
func (t *Type) DecodeSensitive(raw json.RawMessage, sensitive []string) (any, error) {
	spec, err := t.decode(raw)
	if err == nil || len(sensitive) == 0 {
		return spec, err
	}
	// Not errors.As: what wraps one can quote the spec.
	if _, plain := err.(PlainError); plain {
		return nil, err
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

// hiding sets c.HideOutput for an operation on the resources with these specs
// when one of them holds a sensitive value (Ctx.Holds), and returns what puts it
// back. Every operation of a type goes through it, so none of its callers has to
// know.
func (t *Type) hiding(c *Ctx, specs ...any) func() {
	return c.hideIf(c != nil && slices.ContainsFunc(specs, func(spec any) bool { return t.HoldsSensitive(c, spec) }))
}

// HoldsSensitive reports whether the resource with the spec was given a sensitive
// value (Ctx.Holds).
func (t *Type) HoldsSensitive(c *Ctx, spec any) bool { return c.Holds[t.Name+" "+t.id(spec)] }

func (t *Type) hidingRecords(c *Ctx, recs ...*state.Record) func() {
	return c.hideIf(slices.ContainsFunc(recs, func(rec *state.Record) bool { return c.Holds[t.Name+" "+rec.ID] }))
}

// hideIf does without a Ctx, as unit tests do.
func (c *Ctx) hideIf(holds bool) func() {
	if c == nil {
		return func() {}
	}
	was := c.HideOutput
	c.HideOutput = was || holds
	return func() { c.HideOutput = was }
}

// GivenSensitive reports whether a resource with the spec raw, of which these
// attributes are sensitive, was given a sensitive value: one of them, a secret of
// its provider's type, or content that its spec says is one (SecretKeeper).
func (t *Type) GivenSensitive(c *Ctx, raw json.RawMessage, spec any, sensitive []string) bool {
	return len(sensitive) > 0 || t.hasSecret != nil && t.hasSecret(raw) || len(t.SecretPaths(c, spec)) > 0
}
