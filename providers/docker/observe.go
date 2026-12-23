package main

import (
	"encoding/json"
	"reflect"

	"github.com/pimlicolabs/tendctl/pkg/resource"
)

// attributes gives an observation as the attributes that plans compare.
func attributes(o any) (map[string]any, error) {
	raw, err := json.Marshal(o)
	if err != nil {
		return nil, err
	}
	var m map[string]any
	return m, json.Unmarshal(raw, &m)
}

// same reports whether two observations have the same attributes.
func same(a, b any) bool {
	x, errX := attributes(a)
	y, errY := attributes(b)
	return errX == nil && errY == nil && reflect.DeepEqual(x, y)
}

// keepIgnored returns want with the attributes that the lifecycle ignores
// (resource.Ctx.Ignored) as live has them, for an object that is made again.
func keepIgnored[O any](c *resource.Ctx, want, live O) (O, error) {
	if len(c.Ignored) == 0 {
		return want, nil
	}
	var out O
	w, err := attributes(want)
	if err != nil {
		return out, err
	}
	l, err := attributes(live)
	if err != nil {
		return out, err
	}
	for attr := range c.Ignored {
		if v, ok := l[attr]; ok {
			w[attr] = v
		} else {
			delete(w, attr)
		}
	}
	raw, err := json.Marshal(w)
	if err != nil {
		return out, err
	}
	return out, json.Unmarshal(raw, &out)
}
