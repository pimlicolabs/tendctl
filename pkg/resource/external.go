package resource

import (
	"encoding/json"
	"fmt"
	"reflect"
	"slices"

	"github.com/pimlicolabs/tendctl/pkg/state"
)

// Operations is what a type does whose implementation runs in another
// process, a provider. Decode gives the spec that the others take.
type Operations interface {
	Decode(raw json.RawMessage) (any, error)
	// Stored returns a spec from the config as the state keeps it.
	Stored(c *Ctx, raw json.RawMessage) (json.RawMessage, error)
	// HasSecret reports whether a spec, from the config or the state, sets a
	// secret of the type's.
	HasSecret(raw json.RawMessage) bool
	ID(spec any) string
	Setting(spec any) bool
	// Needs is as in Needer.
	Needs(spec any) []Need
	Read(c *Ctx, spec any) (observed map[string]any, exists bool, err error)
	Desired(c *Ctx, spec any) (map[string]any, error)
	// Create returns what Read found before, or nil. It and Update set
	// Ctx.Started.
	Create(c *Ctx, spec any) (data json.RawMessage, before map[string]any, err error)
	// Update returns an error that wraps ErrDisappeared when the resource is
	// not there.
	Update(c *Ctx, spec any, data json.RawMessage, settled map[string]any) error
	// Trigger runs the action with the name, which is "" for a type with one.
	Trigger(c *Ctx, spec any, action string) error
	// Delete and CheckRemovals take specs as the state has them.
	Delete(c *Ctx, spec, data json.RawMessage) error
	CheckRemovals(c *Ctx, specs []json.RawMessage) ([]RemovalCheck, error)
}

// Traits are what a type does without a call: it has a trigger action
// (Triggered) or ones with names (NamedTriggers), what it no longer takes (Retirer),
// and when its removal runs (DeleteBeforeReplace, DeleteLast).
type Traits struct {
	Triggerable         bool              `json:"triggerable"`
	TriggerActions      []TriggerAction   `json:"trigger_actions,omitempty"`
	Retired             map[string]string `json:"retired,omitempty"`
	DeleteBeforeReplace bool              `json:"delete_before_replace,omitempty"`
	DeleteLast          bool              `json:"delete_last,omitempty"`
}

// Traits returns those of the type.
func (t *Type) Traits() Traits {
	return Traits{t.triggered, t.triggerActions, t.retired, t.deleteBeforeReplace, t.deleteLast}
}

// External makes a Type of ops. spec and observed are struct types with the
// tags that Define's have.
func External(name, doc string, spec, observed reflect.Type, traits Traits, ops Operations) *Type {
	return &Type{
		Name:         name,
		Doc:          doc,
		Systems:      linuxAlone,
		SpecType:     spec,
		ObservedType: observed,

		triggered:           traits.Triggerable,
		triggerActions:      traits.TriggerActions,
		retired:             traits.Retired,
		deleteBeforeReplace: traits.DeleteBeforeReplace,
		deleteLast:          traits.DeleteLast,

		decode:    ops.Decode,
		stored:    ops.Stored,
		hasSecret: ops.HasSecret,
		id:        ops.ID,
		setting:   func(_ *Ctx, spec any) bool { return ops.Setting(spec) },
		needs:     ops.Needs,
		read:      ops.Read,
		desired:   ops.Desired,
		create:    ops.Create,
		update:    ops.Update,
		trigger:   ops.Trigger,
		delete:    func(c *Ctx, rec *state.Record) error { return ops.Delete(c, rec.Spec, rec.Data) },
		checkRemovals: func(c *Ctx, recs []*state.Record) ([]RemovalCheck, error) {
			specs := make([]json.RawMessage, len(recs))
			for i, rec := range recs {
				specs[i] = rec.Spec
			}
			checks, err := ops.CheckRemovals(c, specs)
			if err == nil && len(checks) != len(recs) {
				err = fmt.Errorf("check the removals of %s: got %d checks for %d removals", name, len(checks), len(recs))
			}
			return checks, err
		},
	}
}

// CoreOnly names what the type implements that a provider's type cannot: the
// interfaces through which a type tells the engine about paths and files, what
// only those need, Follower and NeedsSystemd. Neither Operations nor Traits has
// them.
func (t *Type) CoreOnly() []string {
	var out []string
	for _, h := range []struct {
		name string
		has  bool
	}{
		{"a claimed path", t.ClaimsPath},
		{"Portable", !slices.Equal(t.Systems, linuxAlone)},
		{"Batcher", t.createBatch != nil},
		{"Plural", t.Plural != nil},
		{"Matcher", t.match != nil},
		{"Deleter", t.deletes != nil},
		{"Previewer", t.preview != nil},
		{"Surveyor", t.survey != nil},
		{"PathKeeper", t.managedPaths != nil},
		{"FileOwner", t.ownedFiles != nil},
		{"FileHider", t.hidesFile != nil},
		{"FileChecker", t.filesUnchanged != nil},
		{"FileEditor", t.editedFile != nil},
		{"Placed", t.madeAt != nil},
		{"SecretKeeper", t.secretPaths != nil},
		{"ContentGiver", t.givesContent != nil},
		{"Needer", t.needs != nil},
		{"Follower", t.follows != nil},
		{"Concealer", t.conceal != nil},
		{"IDConcealer", t.concealID != nil},
		{"KnownByAddress", t.knownByAddress},
		{"DeleteUnused", t.deleteUnused},
		{"Refiller", t.refills},
		{"Redirector", t.redirects},
		{"NeedsSystemd", t.needsSystemd},
	} {
		if h.has {
			out = append(out, h.name)
		}
	}
	return out
}
