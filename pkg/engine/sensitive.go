package engine

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"

	"github.com/pimlicolabs/tendctl/pkg/graph"
	"github.com/pimlicolabs/tendctl/pkg/provider"
	"github.com/pimlicolabs/tendctl/pkg/resource"
	"github.com/pimlicolabs/tendctl/pkg/secret"
	"github.com/pimlicolabs/tendctl/pkg/state"
)

// Everything that a run says passes through this file: the plan, once it is
// made (hide), and errors and events as they leave the engine (said). The engine
// itself works with the values as they are.
//
// There are two lines. What a program prints for a resource that holds a
// sensitive value is left out as a whole (resource.Ctx.Holds): no list of texts
// has every spelling that a program can give a value. Then the sensitive texts
// are taken out of all the rest (secret.Texts), such as what a program prints for
// a resource that was not given the value.

// whyHidden ends what has resource.OutputHidden in it. Not every command that
// prints it has the flag.
const whyHidden = "The output is hidden, because the resource holds a sensitive value: on a terminal, tend plan and tend apply show it with --show-sensitive"

// explain ends text with whyHidden when it has a hidden output.
func explain(text string) string {
	if !strings.Contains(text, resource.OutputHidden) || strings.Contains(text, whyHidden) {
		return text
	}
	return text + "\n" + whyHidden
}

// saidText returns text, an error or progress, as the run says it.
func (e *Engine) saidText(text string) string {
	if e.Reveal {
		return text
	}
	return explain(e.texts.Hide(text))
}

// said is saidText for an error. errors.Is and errors.As find what is in it.
func (e *Engine) said(err error) error {
	if err == nil {
		return nil
	}
	if text := e.saidText(err.Error()); text != err.Error() {
		return saidError{text, err}
	}
	return err
}

type saidError struct {
	text string
	err  error
}

func (e saidError) Error() string { return e.text }
func (e saidError) Unwrap() error { return e.err }

// setHolds fills c.Holds from the config and the state. What either says of an
// address counts for both, as in hide.
func (e *Engine) setHolds(c *resource.Ctx, g *graph.Graph, st *state.State) {
	c.Holds = map[string]bool{}
	keys, holds := map[string][]string{}, map[string]bool{} // by address
	add := func(addr, typ string, raw json.RawMessage, sensitive []string) {
		t, ok := e.Registry[typ]
		if !ok {
			return
		}
		spec, err := t.Decode(raw)
		if err != nil {
			return // the plan fails, or the record cannot be read at all
		}
		keys[addr] = append(keys[addr], typ+" "+t.ID(spec))
		holds[addr] = holds[addr] || t.GivenSensitive(c, raw, spec, sensitive)
	}
	for _, r := range g.Resources {
		add(r.Address(), r.Type, r.Spec, r.Sensitive)
	}
	for _, rec := range append(allRecords(st), st.Forgotten...) {
		add(rec.Address, rec.Type, rec.Spec, rec.Sensitive)
		keys[rec.Address] = append(keys[rec.Address], rec.Type+" "+rec.ID)
		holds[rec.Address] = holds[rec.Address] || len(rec.Sensitive) > 0
	}
	for addr, holds := range holds {
		for _, key := range keys[addr] {
			c.Holds[key] = c.Holds[key] || holds
		}
	}
}

// holdFiles adds to c.Holds the resource with the spec when it reads a file that
// is hidden (c.Secret), as a docker_compose does, or writes one that another
// resource hides, as a dnf_repository can: programs quote what they read.
func holdFiles(c *resource.Ctx, t *resource.Type, spec any, id string) {
	files, _ := t.OwnedFiles(c, spec) // an error fails the plan by itself
	for _, n := range t.Needs(spec) {
		if n.Type == "file" {
			files = append(files, n.ID)
		}
	}
	if slices.ContainsFunc(files, func(p string) bool { return c.Secret[p] || c.Secret[resource.RealFile(p)] }) {
		c.Holds[t.Name+" "+id] = true
	}
}

// hidesOutputOf reports whether a resource of one of these types, a provider's,
// holds a sensitive value.
func (e *Engine) hidesOutputOf(types resource.Registry, g *graph.Graph, st *state.State) bool {
	holds := func(typ string, raw json.RawMessage, sensitive []string) bool {
		t := types[typ]
		return t != nil && t.GivenSensitive(nil, raw, nil, sensitive)
	}
	return !e.Reveal && (slices.ContainsFunc(g.Resources, func(r graph.Resource) bool { return holds(r.Type, r.Spec, r.Sensitive) }) ||
		slices.ContainsFunc(append(allRecords(st), st.Forgotten...), func(rec *state.Record) bool { return holds(rec.Type, rec.Spec, rec.Sensitive) }))
}

func (e *Engine) setTexts(g *graph.Graph, st *state.State) {
	e.texts, e.given = secretTexts(g, st), map[string]graph.Resource{}
	for _, r := range g.Resources {
		e.given[r.Address()] = r
	}
}

// textsFor returns the texts to hide in what the plan says of the resource at
// addr. The mark on a value of the config decides what is hidden, so a line that
// the resource has in a value without one, such as "[global]", shows there, also
// when a sensitive text has that line too. Elsewhere it can be what a host has of
// that text, which no mark tells.
func (e *Engine) textsFor(addr string) *secret.Texts {
	r := e.given[addr]
	return e.texts.Except(r.Spec, r.Sensitive)
}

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

// The part of what a check printed that a run shows: its last lines, and the start
// of each.
const (
	printedLines = 10
	printedRunes = 200
)

// printed returns the end of what the check of an item printed (resource.Unmet),
// without what is sensitive unless clear is set. That is taken out first: a part
// of a secret, which the cut can leave, is not found.
func (e *Engine) printed(c *resource.Ctx, it *item, text string, clear bool) string {
	text = strings.TrimSpace(text)
	switch {
	case text == "" || clear:
	case it.typ.HoldsSensitive(c, it.spec):
		return resource.OutputHidden
	default:
		text = e.texts.Hide(text)
	}
	lines := strings.Split(text, "\n")
	if n := len(lines) - printedLines; n > 0 {
		lines = append([]string{"..."}, lines[n:]...)
	}
	for i, line := range lines {
		if r := []rune(line); len(r) > printedRunes {
			lines[i] = string(r[:printedRunes]) + "..."
		}
	}
	return strings.Join(lines, "\n")
}

// nameHidden makes e's texts show id, that of a resource of type t at addr,
// without what is sensitive in its spec. An address has nothing of that.
func (e *Engine) nameHidden(t *resource.Type, addr string, spec json.RawMessage, sensitive []string, id string) {
	if t.KnownByAddress() {
		return
	}
	e.texts.Name(id, t.ShownID(spec, sensitive, id, e.textsFor(addr).Hide))
}

// nameRecords is nameHidden for what the state has.
func (e *Engine) nameRecords(g *graph.Graph, st *state.State) {
	now := sensitiveNow(g)
	for _, rec := range append(allRecords(st), st.Forgotten...) {
		if t, ok := e.Registry[rec.Type]; ok {
			e.nameHidden(t, rec.Address, rec.Spec, slices.Concat(rec.Sensitive, now[rec.Address]), rec.ID)
		}
	}
}

// shownRecord returns the ID of rec, whose resource is replaced or leaves the
// config, without the text of a file that is hidden. One that nameRecords knows
// another text for is as it is: hide puts that there.
func (e *Engine) shownRecord(c *resource.Ctx, t *resource.Type, rec *state.Record) string {
	if e.textsFor(rec.Address).Hide(rec.ID) != rec.ID {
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
	hideID := func(addr, id string) string {
		if id == addr {
			return id
		}
		return e.textsFor(addr).Hide(id)
	}
	hideDiff := func(addr string, ds []FieldDiff) error {
		h, texts := holders[addr], e.textsFor(addr)
		for i, d := range ds { // which no step of an apply reads
			if !hidesAttr(texts, h.typ, h.sensitive, d) {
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
		d.ID, d.Reason = hideID(d.Address, d.ID), e.texts.Hide(d.Reason)
		if err := hideDiff(d.Address, d.Diff); err != nil {
			return err
		}
	}
	for i := range pl.plan.Changes {
		ch := &pl.plan.Changes[i]
		if err := hideDiff(ch.Address, ch.Diff); err != nil {
			return err
		}
		said := func() []string { return append([]string{ch.ID, ch.OldID, ch.TextDiff}, ch.Takes...) }
		was, texts := said(), e.textsFor(ch.Address)
		ch.ID, ch.OldID = hideID(ch.Address, ch.ID), texts.Hide(ch.OldID)
		ch.Takes = slices.Clone(ch.Takes)
		for j, s := range ch.Takes {
			ch.Takes[j] = e.texts.Hide(s)
		}
		if ch.TextDiff != "" {
			var ok bool
			if ch.TextDiff, ok = texts.Diff(ch.TextDiff); !ok || len(holders[ch.Address].sensitive) > 0 {
				ch.TextDiff, ch.Sensitive = "", true
			}
		}
		if !slices.Equal(was, said()) {
			raw, err := json.Marshal(was)
			if err != nil {
				return err
			}
			if ch.Hidden, err = provider.Digest(c, string(raw)); err != nil {
				return err
			}
		}
	}
	for i := range pl.plan.Problems { // which end the run, as an error does
		p := &pl.plan.Problems[i]
		p.Message = e.saidText(p.Message)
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
func hidesAttr(texts *secret.Texts, t *resource.Type, sensitive []string, d FieldDiff) bool {
	if texts.InValue(d.Old) || texts.InValue(d.New) {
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
