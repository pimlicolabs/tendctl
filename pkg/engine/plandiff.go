package engine

import (
	"encoding/json"
	"fmt"
	"reflect"
	"sort"
	"strings"
)

// maxDifferences is how many differing entries a plan-changed error lists.
const maxDifferences = 20

// planDifferences describes how plan now differs from the approved one, one
// line per entry that differs. Plans hold no sensitive value but in Clear,
// so the lines are safe to log.
func planDifferences(approved, now *Plan) []string {
	var out []string
	out = append(out, entryDifferences("drift", indexDrift(approved.Drift), indexDrift(now.Drift))...)
	out = append(out, entryDifferences("change", indexChanges(approved.Changes), indexChanges(now.Changes))...)
	out = append(out, entryDifferences("record", indexAddresses(approved.Unrecorded), indexAddresses(now.Unrecorded))...)
	out = append(out, entryDifferences("forgotten", indexAddresses(approved.Forgotten), indexAddresses(now.Forgotten))...)
	if len(out) == 0 {
		// Same entries, different order.
		out = append(out, "the same changes, in a different order")
	}
	if len(out) > maxDifferences {
		out = append(out[:maxDifferences], fmt.Sprintf("and %d more", len(out)-maxDifferences))
	}
	return out
}

type entry struct {
	keys   []string
	values map[string]map[string]any
}

func indexDrift(ds []Drift) entry {
	e := entry{values: map[string]map[string]any{}}
	for _, d := range ds {
		d.Printed = "" // samePlan
		e.add(d.Address, d)
	}
	return e
}

func indexChanges(cs []Change) entry {
	e := entry{values: map[string]map[string]any{}}
	for _, c := range cs {
		addr := c.Address
		for e.values[addr] != nil { // such as its trigger action at the end
			addr += " again"
		}
		e.add(addr, c)
	}
	return e
}

func indexAddresses(addrs []string) entry {
	e := entry{values: map[string]map[string]any{}}
	for _, a := range addrs {
		e.add(a, struct{}{})
	}
	return e
}

// add records v as a JSON object, so both plans compare as they travel.
func (e *entry) add(addr string, v any) {
	raw, _ := json.Marshal(v)
	var m map[string]any
	json.Unmarshal(raw, &m)
	if _, ok := e.values[addr]; !ok {
		e.keys = append(e.keys, addr)
	}
	e.values[addr] = m
}

func entryDifferences(kind string, approved, now entry) []string {
	var out []string
	seen := map[string]bool{}
	for _, addr := range append(append([]string{}, approved.keys...), now.keys...) {
		if seen[addr] {
			continue
		}
		seen[addr] = true
		a, inA := approved.values[addr]
		n, inN := now.values[addr]
		switch {
		case !inN:
			out = append(out, fmt.Sprintf("%s %s: in the approved plan%s, not any more", kind, addr, actionOf(a)))
		case !inA:
			out = append(out, fmt.Sprintf("%s %s: new%s", kind, addr, actionOf(n)))
		case !reflect.DeepEqual(a, n):
			out = append(out, fmt.Sprintf("%s %s: %s", kind, addr, fieldDifferences(a, n)))
		}
	}
	return out
}

func actionOf(m map[string]any) string {
	if a, ok := m["action"].(string); ok {
		return " (" + a + ")"
	}
	return ""
}

// fieldDifferences names the fields of one entry that differ, with both
// values, shortened.
func fieldDifferences(a, n map[string]any) string {
	var parts []string
	for _, k := range sortedKeys(a, n) {
		if reflect.DeepEqual(a[k], n[k]) {
			continue
		}
		if k == "diff" {
			parts = append(parts, attrDifferences(a[k], n[k])...)
			continue
		}
		parts = append(parts, fmt.Sprintf("%s was %s, now %s", k, short(a[k]), short(n[k])))
	}
	return strings.Join(parts, "; ")
}

func sortedKeys(maps ...map[string]any) []string {
	set := map[string]bool{}
	for _, m := range maps {
		for k := range m {
			set[k] = true
		}
	}
	keys := make([]string, 0, len(set))
	for k := range set {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

func short(v any) string {
	if v == nil {
		return "(none)"
	}
	raw, _ := json.Marshal(v)
	s := string(raw)
	if len(s) > 160 {
		s = s[:157] + "..."
	}
	return s
}

// attrDifferences compares two diff lists attribute by attribute: "attr
// old → new" in each plan.
func attrDifferences(a, n any) []string {
	index := func(v any) (map[string]map[string]any, []string) {
		m := map[string]map[string]any{}
		var order []string
		list, _ := v.([]any)
		for _, item := range list {
			d, _ := item.(map[string]any)
			attr, _ := d["attr"].(string)
			if _, ok := m[attr]; !ok {
				order = append(order, attr)
			}
			m[attr] = d
		}
		return m, order
	}
	am, aOrder := index(a)
	nm, nOrder := index(n)
	describe := func(d map[string]any) string {
		if d == nil {
			return "unchanged"
		}
		return short(d["old"]) + " → " + short(d["new"])
	}
	var out []string
	seen := map[string]bool{}
	for _, attr := range append(aOrder, nOrder...) {
		if seen[attr] {
			continue
		}
		seen[attr] = true
		if !reflect.DeepEqual(am[attr], nm[attr]) {
			out = append(out, fmt.Sprintf("%s was %s, now %s", attr, describe(am[attr]), describe(nm[attr])))
		}
	}
	return out
}
