// Package plist writes the values of a config as Apple's property lists.
package plist

import (
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"slices"
	"strconv"
	"strings"
	"unicode"

	lib "howett.net/plist"
)

// XML returns v as an XML property list, with the keys of a map in order. v is
// a value of JSON, decoded with json.Decoder.UseNumber.
//
// A character that XML cannot have is an error: the parsers of Apple take it,
// others refuse the file.
func XML(v any) ([]byte, error) {
	v, err := convert(v, "", func(s string) error {
		for _, r := range s {
			if !unicode.In(r, xmlChars) {
				return fmt.Errorf("the character %U, which XML cannot have", r)
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	out, err := lib.MarshalIndent(v, lib.XMLFormat, "\t")
	return append(out, '\n'), err
}

// xmlChars are the characters of XML 1.0.
var xmlChars = &unicode.RangeTable{
	R16: []unicode.Range16{{Lo: 0x9, Hi: 0xa, Stride: 1}, {Lo: 0xd, Hi: 0xd, Stride: 1}, {Lo: 0x20, Hi: 0xd7ff, Stride: 1}, {Lo: 0xe000, Hi: 0xfffd, Stride: 1}},
	R32: []unicode.Range32{{Lo: 0x10000, Hi: 0x10ffff, Stride: 1}},
}

// Value returns v, as XML takes it, with the types that a property list has: a
// whole number is an int64 or a uint64, another a float64.
func Value(v any) (any, error) {
	return convert(v, "", func(s string) error {
		if strings.ContainsRune(s, 0) {
			return errors.New("a NUL character, which ends a text there")
		}
		return nil
	})
}

// convert is Value for what is at a place in the value, such as "a.b[1]", with
// check for the texts and keys in it.
func convert(v any, at string, check func(string) error) (any, error) {
	wrong := func(format string, args ...any) (any, error) {
		if at == "" {
			at = "the value"
		}
		return nil, fmt.Errorf("%s %w", at, fmt.Errorf(format, args...))
	}
	switch v := v.(type) {
	case bool:
		return v, nil
	case string:
		if err := check(v); err != nil {
			return wrong("has %w", err)
		}
		return v, nil
	case json.Number:
		n, err := number(v.String())
		if err != nil {
			return wrong("%w", err)
		}
		return n, nil
	case []any:
		out := make([]any, len(v))
		for i, e := range v {
			var err error
			if out[i], err = convert(e, fmt.Sprintf("%s[%d]", at, i), check); err != nil {
				return nil, err
			}
		}
		return out, nil
	case map[string]any:
		out := make(map[string]any, len(v))
		keys := make([]string, 0, len(v))
		for k := range v {
			keys = append(keys, k)
		}
		slices.Sort(keys) // so that of two errors it is always the same
		for _, k := range keys {
			if err := check(k); err != nil {
				return wrong("has a key with %w", err)
			}
			var err error
			if out[k], err = convert(v[k], strings.TrimPrefix(at+"."+k, "."), check); err != nil {
				return nil, err
			}
		}
		return out, nil
	case nil:
		return wrong("is null, which a property list cannot have")
	}
	panic(fmt.Sprintf("%T is not a value of JSON", v))
}

// number returns a number of JSON: 1.0 and 1e3 are whole.
func number(text string) (any, error) {
	r, ok := new(big.Rat).SetString(text)
	switch {
	case !ok:
		return nil, fmt.Errorf("is %s, which is no number", text)
	case !r.IsInt():
		return strconv.ParseFloat(text, 64)
	case r.Num().IsInt64():
		return r.Num().Int64(), nil
	case r.Num().IsUint64():
		return r.Num().Uint64(), nil
	}
	return nil, errors.New("is a whole number of more than 64 bits, which a property list cannot have")
}
