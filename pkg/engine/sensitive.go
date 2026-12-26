package engine

import (
	"encoding/json"
	"fmt"
	"slices"

	"github.com/pimlicolabs/tendctl/pkg/graph"
	"github.com/pimlicolabs/tendctl/pkg/provider"
	"github.com/pimlicolabs/tendctl/pkg/resource"
	"github.com/pimlicolabs/tendctl/pkg/secret"
	"github.com/pimlicolabs/tendctl/pkg/state"
)

// Everything that a run says passes through this file: the plan, once it is
// made (hide), and errors and events as they leave the engine. The engine itself
// works with the values as they are.

// SecretTexts returns the sensitive texts of a config.
func SecretTexts(g *graph.Graph) *secret.Texts { return secretTexts(g, &state.State{}) }

// secretTexts returns the sensitive texts of the config and of what was last
// applied, which is on the host until the next apply.
func secretTexts(g *graph.Graph, st *state.State) *secret.Texts {
	var given, whole []string
	add := func(spec json.RawMessage, sensitive, secrets []string) {
		given, whole = append(given, secrets...), append(whole, secret.Of(spec, sensitive)...)
	}
	if g != nil {
		for _, r := range g.Resources {
			add(r.Spec, r.Sensitive, r.Secrets)
		}
	}
	now := sensitiveNow(g)
	for _, rec := range append(allRecords(st), st.Forgotten...) {
		add(rec.Spec, slices.Concat(rec.Sensitive, now[rec.Address]), rec.Secrets)
	}
	texts := secret.New(given...)
	texts.Add(whole...)
	texts.Add(secret.Above(whole, given)...)
	return texts
}

// sensitiveNow returns the sensitive attributes of each resource in the config, by
// address. Those of its record are too, whatever the config said then: who marks a
// secret and changes it in one go does not mean the old one to be shown.
func sensitiveNow(g *graph.Graph) map[string][]string {
	out := map[string][]string{}
	if g != nil {
		for _, r := range g.Resources {
			out[r.Address()] = r.Sensitive
		}
	}
	return out
}

// hideFiles adds to c.Secret the files of a resource that was given a sensitive
// value.
func hideFiles(c *resource.Ctx, t *resource.Type, spec any, sensitive []string) {
	if len(sensitive) > 0 {
		for _, p := range t.HiddenFiles(c, spec) {
			c.Secret[p] = true
		}
	}
}

// nameHidden makes e's texts show id, that of a resource of type t, without what
// is sensitive in its spec.
func (e *Engine) nameHidden(t *resource.Type, spec json.RawMessage, sensitive []string, id string) {
	e.texts.Name(id, t.ShownID(spec, sensitive, id, e.texts.Hide))
}

// nameRecords is nameHidden for what the state has.
func (e *Engine) nameRecords(g *graph.Graph, st *state.State) {
	now := sensitiveNow(g)
	for _, rec := range append(allRecords(st), st.Forgotten...) {
		if t, ok := e.Registry[rec.Type]; ok {
			e.nameHidden(t, rec.Spec, slices.Concat(rec.Sensitive, now[rec.Address]), rec.ID)
		}
	}
}

// shownRecord returns the ID of rec, whose resource is replaced or leaves the
// config, without the text of a file that is hidden. One that nameRecords knows
// another text for is as it is: hide puts that there.
func (e *Engine) shownRecord(c *resource.Ctx, t *resource.Type, rec *state.Record) string {
	if e.texts.Hide(rec.ID) != rec.ID {
		return rec.ID
	}
	return t.ConcealID(c, rec)
}

// hide takes what is sensitive out of pl.plan. What a value was still shows in
// a digest, which only this host can make: the plan is another one when the value
// is, so an approval of the one is not one of the other.
func (e *Engine) hide(c *resource.Ctx, pl *planned, st *state.State) error {
	type holder struct {
		typ       *resource.Type
		sensitive []string
	}
	holders := map[string]holder{} // by address
	for _, rec := range allRecords(st) {
		h := holders[rec.Address]
		holders[rec.Address] = holder{e.Registry[rec.Type], append(h.sensitive, rec.Sensitive...)}
	}
	for _, it := range pl.items {
		addr := it.res.Address()
		h := holder{it.typ, append(holders[addr].sensitive, it.res.Sensitive...)}
		if it.rec != nil {
			h.sensitive = append(h.sensitive, it.rec.Sensitive...) // also of one that moves here
		}
		holders[addr] = h
	}
	hideDiff := func(addr string, ds []FieldDiff) error {
		h := holders[addr]
		for i, d := range ds { // which no step of an apply reads
			if !e.hidesAttr(h.typ, h.sensitive, d) {
				continue
			}
			for _, v := range []*any{&ds[i].Old, &ds[i].New} {
				if *v == nil {
					continue
				}
				raw, err := json.Marshal(*v)
				if err != nil {
					return err
				}
				if *v, err = provider.Digest(c, string(raw)); err != nil {
					return err
				}
			}
		}
		return nil
	}
	for i := range pl.plan.Drift {
		d := &pl.plan.Drift[i]
		d.ID = e.texts.Hide(d.ID)
		if err := hideDiff(d.Address, d.Diff); err != nil {
			return err
		}
	}
	for i := range pl.plan.Changes {
		ch := &pl.plan.Changes[i]
		if err := hideDiff(ch.Address, ch.Diff); err != nil {
			return err
		}
		texts := func() []string { return append([]string{ch.ID, ch.OldID, ch.TextDiff}, ch.Takes...) }
		was := texts()
		ch.ID, ch.OldID = e.texts.Hide(ch.ID), e.texts.Hide(ch.OldID)
		ch.Takes = slices.Clone(ch.Takes)
		for j, s := range ch.Takes {
			ch.Takes[j] = e.texts.Hide(s)
		}
		if ch.TextDiff != "" && (len(holders[ch.Address].sensitive) > 0 || e.texts.InDiff(ch.TextDiff)) {
			ch.TextDiff, ch.Sensitive = "", true
		}
		if !slices.Equal(was, texts()) {
			raw, err := json.Marshal(was)
			if err != nil {
				return err
			}
			if ch.Hidden, err = provider.Digest(c, string(raw)); err != nil {
				return err
			}
		}
	}
	for i := range pl.plan.Problems {
		p := &pl.plan.Problems[i]
		p.Message = e.texts.Hide(p.Message)
	}
	for i := range pl.plan.Notes {
		n := &pl.plan.Notes[i]
		n.Message = e.texts.Hide(n.Message)
	}
	return nil
}

// hidesAttr reports whether a plan hides both values of d, of a resource with
// these sensitive attributes. What a type observes under a name of its own, such
// as the lines of a file, can be made of any of them. A number or a bool there is
// not: it counts or states something.
func (e *Engine) hidesAttr(t *resource.Type, sensitive []string, d FieldDiff) bool {
	if e.texts.InValue(d.Old) || e.texts.InValue(d.New) {
		return true
	}
	if len(sensitive) == 0 || slices.Contains(sensitive, d.Attr) {
		return len(sensitive) > 0
	}
	if t != nil && slices.ContainsFunc(resource.Fields(t.SpecType), func(f resource.Field) bool { return f.Name == d.Attr }) {
		return false
	}
	plain := func(v any) bool {
		switch v.(type) {
		case nil, bool, float64, int, json.Number:
			return true
		}
		return false
	}
	return !plain(d.Old) || !plain(d.New)
}

// decode decodes the spec of a resource in the config.
func decode(t *resource.Type, r graph.Resource) (any, error) {
	spec, err := t.DecodeSensitive(r.Spec, r.Sensitive)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", r.Address(), err)
	}
	return spec, nil
}

// secretsOf returns graph.Resource.Secrets of r as its record keeps them: those
// that are in the spec as the state has it. That of a provider's secret has a
// digest in its place.
func secretsOf(r graph.Resource, stored json.RawMessage) []string {
	return secret.Within(r.Secrets, stored)
}
