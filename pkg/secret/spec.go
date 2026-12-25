package secret

import (
	"bytes"
	"encoding/json"
	"slices"
	"strings"
)

// Within returns those of texts that are in a text or a key of spec, a JSON
// object, but not the ones that Of finds in the attributes itself. White space
// around a text does not count, as a type can take it off.
func Within(texts []string, spec json.RawMessage, attributes []string) []string {
	var in []string
	each(decode(spec), func(text string) { in = append(in, text) })
	whole := Of(spec, attributes, nil)
	var out []string
	for _, text := range texts {
		bare := strings.TrimSpace(text)
		if bare != "" && !slices.Contains(out, text) && !slices.Contains(whole, text) && slices.ContainsFunc(in, func(s string) bool { return strings.Contains(s, bare) }) {
			out = append(out, text)
		}
	}
	return out
}

// Of returns the sensitive texts of spec, a JSON object: each of the attributes
// that is a text, and the texts that are known to be in it.
func Of(spec json.RawMessage, attributes, texts []string) []string {
	out := slices.Clone(texts)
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

// InValue reports whether there is a sensitive text in v, a value of JSON.
func (t *Texts) InValue(v any) bool {
	found := false
	each(v, func(text string) { found = found || t.In(text) })
	return found
}
