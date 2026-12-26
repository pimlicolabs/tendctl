package secret

import (
	"bytes"
	"encoding/json"
	"path"
	"slices"
	"strings"
)

// Within returns those of texts that are in a text or a key of spec, a JSON
// object, in any form that they are printed in.
func Within(texts []string, spec json.RawMessage) []string {
	var in []string
	each(decode(spec), func(text string) { in = append(in, text) })
	var out []string
	for _, text := range texts {
		if strings.TrimSpace(text) != "" && !slices.Contains(out, text) && slices.ContainsFunc(in, func(s string) bool { return isIn(text, s) }) {
			out = append(out, text)
		}
	}
	return out
}

// Of returns each of the attributes of spec, a JSON object, that is itself a text
// or a number.
func Of(spec json.RawMessage, attributes []string) []string {
	var out []string
	m, _ := decode(spec).(map[string]any)
	for _, name := range attributes {
		switch v := m[name].(type) {
		case string:
			out = append(out, v)
		case json.Number:
			out = append(out, v.String())
		}
	}
	return out
}

// Above returns the directories of paths that are in part one of secrets: an error
// can name the parent of a path. Those of a secret that is a whole path are not
// there: they are like /etc, and in texts that say nothing.
func Above(paths, secrets []string) []string {
	var out []string
	for _, p := range paths {
		if !path.IsAbs(p) {
			continue
		}
		for _, s := range secrets {
			at := strings.Index(p, strings.TrimSpace(s))
			if s = strings.TrimSpace(s); s == "" || at < 1 || path.IsAbs(s) {
				continue
			}
			for dir := path.Dir(p); len(dir) > at; dir = path.Dir(dir) {
				out = append(out, dir)
			}
		}
	}
	return out
}

// Mask returns spec, a JSON object, with Shown in the place of each text in the
// attributes, and with zero and false in that of other values. The second result
// reports whether there was any of these.
func Mask(spec json.RawMessage, attributes []string) (masked json.RawMessage, others bool) {
	m, ok := decode(spec).(map[string]any)
	if !ok {
		return spec, false
	}
	for _, name := range attributes {
		if v, ok := m[name]; ok {
			var o bool
			m[name], o = mask(v)
			others = others || o
		}
	}
	raw, err := json.Marshal(m)
	if err != nil {
		panic(err) // it was JSON
	}
	return raw, others
}

func mask(v any) (any, bool) {
	others := false
	switch v := v.(type) {
	case string:
		if v == "" {
			return v, false
		}
		return Shown, false
	case json.Number:
		return 0, true
	case bool:
		return false, true
	case []any:
		out := make([]any, len(v))
		for i, e := range v {
			var o bool
			out[i], o = mask(e)
			others = others || o
		}
		return out, others
	case map[string]any:
		out := map[string]any{}
		for k, e := range v {
			masked, o := mask(e)
			out[k], others = masked, others || o
		}
		return out, others
	}
	return v, false // null
}

// decode returns what raw stands for, with the numbers as they are written.
func decode(raw json.RawMessage) any {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var v any
	if dec.Decode(&v) != nil {
		return nil
	}
	return v
}

// each calls do with every text, number and key in v, which decode returned or
// json.Unmarshal.
func each(v any, do func(string)) {
	switch v := v.(type) {
	case string:
		do(v)
	case json.Number:
		do(v.String())
	case float64:
		raw, _ := json.Marshal(v)
		do(string(raw))
	case []any:
		for _, e := range v {
			each(e, do)
		}
	case map[string]any:
		for k, e := range v {
			do(k)
			each(e, do)
		}
	}
}

// InValue is In for v, a value of JSON.
func (t *Texts) InValue(v any) bool { return inValue(v, t.In) }

// WholeInValue is Whole for v, a value of JSON.
func (t *Texts) WholeInValue(v any) bool { return inValue(v, t.Whole) }

func inValue(v any, in func(string) bool) bool {
	found := false
	each(v, func(text string) { found = found || in(text) })
	return found
}
