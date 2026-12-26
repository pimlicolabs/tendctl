package plist

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"
)

// decode returns text as the callers of the package have a value.
func decode(t *testing.T, text string) any {
	t.Helper()
	dec := json.NewDecoder(strings.NewReader(text))
	dec.UseNumber()
	var v any
	if err := dec.Decode(&v); err != nil {
		t.Fatalf("%s: %v", text, err)
	}
	return v
}

func TestXML(t *testing.T) {
	const head = "<?xml version=\"1.0\" encoding=\"UTF-8\"?>\n<!DOCTYPE plist PUBLIC \"-//Apple//DTD PLIST 1.0//EN\" \"http://www.apple.com/DTDs/PropertyList-1.0.dtd\">\n<plist version=\"1.0\">\n"
	// plutil -lint on macOS 27 accepts each.
	for in, want := range map[string]string{
		`true`:                         "<true/>",
		`false`:                        "<false/>",
		`1`:                            "<integer>1</integer>",
		`1.0`:                          "<integer>1</integer>",
		`-9223372036854775808`:         "<integer>-9223372036854775808</integer>",
		`18446744073709551615`:         "<integer>18446744073709551615</integer>",
		`0.1`:                          "<real>0.1</real>",
		`-1e-7`:                        "<real>-1e-07</real>",
		`"1"`:                          "<string>1</string>",
		`""`:                           "<string/>",
		`"<a & \"b\"> 'c'"`:            "<string>&lt;a &amp; &#34;b&#34;&gt; &#39;c&#39;</string>",
		`"a\nb\tc\rd"`:                 "<string>a&#xA;b&#x9;c&#xD;d</string>",
		`" é 日本 👍\u2028\u0085\ufffd "`: "<string> é 日本 👍\u2028\u0085\ufffd </string>",
		`[]`:                           "<array>\n\t</array>",
		`{}`:                           "<dict>\n\t</dict>",
		`{"b": [1, {"z": 0.5, "a<": []}], "a": true}`: "<dict>\n\t\t<key>a</key>\n\t\t<true/>\n\t\t<key>b</key>\n\t\t<array>\n\t\t\t<integer>1</integer>\n\t\t\t<dict>\n" +
			"\t\t\t\t<key>a&lt;</key>\n\t\t\t\t<array>\n\t\t\t\t</array>\n\t\t\t\t<key>z</key>\n\t\t\t\t<real>0.5</real>\n\t\t\t</dict>\n\t\t</array>\n\t</dict>",
	} {
		got, err := XML(decode(t, in))
		if want = head + "\t" + want + "\n</plist>\n"; err != nil || string(got) != want {
			t.Errorf("%s: %v\n%s\nwant\n%s", in, err, got, want)
		}
	}
}

func TestWrongValues(t *testing.T) {
	for in, want := range map[string]string{
		`null`:                        "the value is null, which a property list cannot have",
		`{"a": {"b": [1, null]}}`:     "a.b[1] is null, which a property list cannot have",
		`[[null]]`:                    "[0][0] is null, which a property list cannot have",
		`{"b": null, "a": null}`:      "a is null, which a property list cannot have",
		`18446744073709551616`:        "the value is a whole number of more than 64 bits, which a property list cannot have",
		`{"a": -9223372036854775809}`: "a is a whole number of more than 64 bits, which a property list cannot have",
		`"a\u0000"`:                   "",
		`{"a": {"b\u0000": "a"}}`:     "",
	} {
		v := decode(t, in)
		_, xerr := XML(v)
		_, verr := Value(v)
		if want != "" && (xerr == nil || xerr.Error() != want || verr == nil || verr.Error() != want) {
			t.Errorf("%s: %v, %v, want %s", in, xerr, verr, want)
		}
		if xerr == nil || verr == nil {
			t.Errorf("%s: %v, %v", in, xerr, verr)
		}
	}
	// What only XML cannot have.
	for in, want := range map[string]string{
		`{"k": "a\u001bOH"}`:   "k has the character U+001B, which XML cannot have",
		`{"k": {"\uffff": 1}}`: "k has a key with the character U+FFFF, which XML cannot have",
	} {
		v := decode(t, in)
		if _, err := XML(v); err == nil || err.Error() != want {
			t.Errorf("%s: %v, want %s", in, err, want)
		}
		if _, err := Value(v); err != nil {
			t.Errorf("%s: %v", in, err)
		}
	}
}

func TestValue(t *testing.T) {
	got, err := Value(decode(t, `{"a": [true, "x", 1, 1.0, 1e3, -2, 1.5, 9223372036854775808, {}]}`))
	want := map[string]any{"a": []any{true, "x", int64(1), int64(1), int64(1000), int64(-2), 1.5, uint64(1 << 63), map[string]any{}}}
	if err != nil || !reflect.DeepEqual(got, want) {
		t.Errorf("%#v %v", got, err)
	}
}
