package resources

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"

	"github.com/zclconf/go-cty/cty"
	"github.com/zclconf/go-cty/cty/gocty"

	"github.com/pimlicolabs/tendctl/pkg/resource"
)

func TestAttrBitsAndNames(t *testing.T) {
	all := []string{"immutable", "append_only", "nodump", "noatime"}
	if got := attrBits(all); got != attrFlags {
		t.Fatalf("attrBits(all) = %#x", got)
	}
	if got := attrNames(attrBits(all)); !reflect.DeepEqual(got, all) {
		t.Fatalf("round trip: %v", got)
	}
	// Other bits, such as ext4's extents flag, are ignored.
	if got := attrNames(0x80000 | FS_NODUMP_FL | FS_NOCOW_FL); !reflect.DeepEqual(got, []string{"nodump"}) {
		t.Fatalf("attrNames = %v", got)
	}
	if got := attrNames(0); got == nil || len(got) != 0 {
		t.Fatalf("attrNames(0) = %#v", got)
	}
	if got := attrBits([]string{"noatime", "nope"}); got != FS_NOATIME_FL {
		t.Fatalf("attrBits = %#x", got)
	}
}

func TestReplacementFlags(t *testing.T) {
	const (
		A, d, S, e = FS_NOATIME_FL, FS_NODUMP_FL, 0x8, 0x80000
		i, a, C    = FS_IMMUTABLE_FL, FS_APPEND_FL, FS_NOCOW_FL
	)
	for _, tc := range []struct {
		name                   string
		tmp, replaced, managed uint32
		empty                  bool
		want                   uint32
	}{
		{"an inherited A is dropped when the replaced file lacks it", A | e, e, 0, true, e},
		{"the replaced file's d and S are kept", e, d | S | e, 0, true, d | S | e},
		{"lock bits are never taken", 0, i | a | d, 0, true, d},
		{"managed bits are left as tmp has them", A, d, A | d, true, A},
		{"C is taken on an empty file", 0, C, 0, true, C},
		{"C is not taken on a file with content", 0, C, 0, false, 0},
		{"e is untouched", e, 0, 0, true, e},
	} {
		if got := replacementFlags(tc.tmp, tc.replaced, tc.managed, tc.empty); got != tc.want {
			t.Errorf("%s: %#x, want %#x", tc.name, got, tc.want)
		}
	}
}

func TestLockedError(t *testing.T) {
	if err := lockedError("/x", FS_NODUMP_FL|FS_NOATIME_FL); err != nil {
		t.Fatalf("unlocked: %v", err)
	}
	tail := ": clear the flag, or manage it with attributes on its file or directory resource"
	for flags, want := range map[uint32]string{
		FS_IMMUTABLE_FL:                "/x is immutable (chattr +i)" + tail,
		FS_APPEND_FL | FS_NODUMP_FL:    "/x is append-only (chattr +a)" + tail,
		FS_IMMUTABLE_FL | FS_APPEND_FL: "/x is immutable and append-only (chattr +ia)" + tail,
	} {
		if err := lockedError("/x", flags); err == nil || err.Error() != want {
			t.Errorf("lockedError(%#x) = %v", flags, err)
		}
	}
}

func TestCheckAttributes(t *testing.T) {
	for _, tc := range []struct {
		in   []string
		want []string
	}{
		{nil, nil},
		{[]string{}, []string{}},
		{[]string{"immutable"}, []string{"immutable"}},
		{[]string{"append_only"}, []string{"append_only"}},
		{[]string{"nodump"}, []string{"nodump"}},
		{[]string{"noatime"}, []string{"noatime"}},
		// lsattr's order.
		{[]string{"noatime", "nodump", "append_only", "immutable"}, []string{"immutable", "append_only", "nodump", "noatime"}},
	} {
		got, err := checkAttributes(tc.in)
		if err != nil || !reflect.DeepEqual(got, tc.want) {
			t.Errorf("checkAttributes(%#v) = %#v, %v; want %#v", tc.in, got, err, tc.want)
		}
	}
	for in, want := range map[string]string{
		"i":   `attribute "i" is chattr's letter: write "immutable"`,
		"A":   `attribute "A" is chattr's letter: write "noatime"`,
		"+i":  `attribute "+i" is chattr's letter: write "immutable"`,
		"-A":  `attribute "-A" is chattr's notation: leave "noatime" out`,
		"=ai": `attribute "=ai" is chattr's notation: write "append_only", "immutable"`,
		// A repeated letter names its attribute once: the list takes each
		// name once.
		"aa":      `attribute "aa" is chattr's notation: write "append_only"`,
		"ii":      `attribute "ii" is chattr's notation: write "immutable"`,
		"+iai":    `attribute "+iai" is chattr's notation: write "immutable", "append_only"`,
		"-AA":     `attribute "-AA" is chattr's notation: leave "noatime" out`,
		"foo":     `attribute "foo" must be one of "immutable", "append_only", "nodump", "noatime"`,
		"+e":      `attribute "+e" must be one of "immutable", "append_only", "nodump", "noatime"`,
		"":        `attribute "" must be one of "immutable", "append_only", "nodump", "noatime"`,
		"Noatime": `attribute "Noatime" must be one of "immutable", "append_only", "nodump", "noatime"`,
	} {
		if _, err := checkAttributes([]string{"nodump", in}); err == nil || err.Error() != want {
			t.Errorf("checkAttributes(%q) = %v, want %s", in, err, want)
		}
		// What the hint says to write is a list Normalize takes.
		if _, hint, ok := strings.Cut(want, ": write "); ok {
			var names []string
			if err := json.Unmarshal([]byte("["+hint+"]"), &names); err != nil {
				t.Fatalf("hint of %q: %v", in, err)
			}
			if _, err := checkAttributes(names); err != nil {
				t.Errorf("the hint for %q, %s, fails: %v", in, hint, err)
			}
		}
	}
	if _, err := checkAttributes([]string{"nodump", "noatime", "nodump"}); err == nil || err.Error() != `attribute "nodump" is listed twice` {
		t.Errorf("duplicate: %v", err)
	}
}

// TestAttributesUnsetAndEmptyStayApart checks that null (not managed) and
// [] (none set) survive the config's conversion, normalizing and state.
func TestAttributesUnsetAndEmptyStayApart(t *testing.T) {
	var fromHCL []string
	if err := gocty.FromCtyValue(cty.ListValEmpty(cty.String), &fromHCL); err != nil || fromHCL == nil {
		t.Fatalf("gocty: %#v, %v", fromHCL, err)
	}
	for _, typ := range []*resource.Type{File, Directory} {
		for raw, want := range map[string]string{
			`{"path":"/x","content":""}`:                                   `null`,
			`{"path":"/x","content":"","attributes":null}`:                 `null`,
			`{"path":"/x","content":"","attributes":[]}`:                   `[]`,
			`{"path":"/x","content":"","attributes":["noatime","nodump"]}`: `["nodump","noatime"]`,
		} {
			if typ == Directory {
				raw = strings.Replace(raw, `,"content":""`, "", 1)
			}
			spec, err := typ.Decode(json.RawMessage(raw))
			if err != nil {
				t.Fatalf("%s %s: %v", typ.Name, raw, err)
			}
			// Normalized specs are stored re-marshaled, and decoded again.
			again, err := json.Marshal(spec)
			if err != nil {
				t.Fatal(err)
			}
			if spec, err = typ.Decode(again); err != nil {
				t.Fatal(err)
			}
			var m map[string]json.RawMessage
			out, _ := json.Marshal(spec)
			json.Unmarshal(out, &m)
			if got := string(m["attributes"]); got != want {
				t.Errorf("%s %s: attributes %s, want %s", typ.Name, raw, got, want)
			}
		}
		if _, err := typ.Decode(json.RawMessage(`{"path":"/x","attributes":["i"]}`)); err == nil || !strings.Contains(err.Error(), `write "immutable"`) {
			t.Errorf("%s: %v", typ.Name, err)
		}
	}
}

func TestDesiredAttributes(t *testing.T) {
	// [] and none set both leave the key out, as Read does for a path with
	// none of the four; unset leaves it out too.
	for raw, want := range map[string]any{
		`{"path":"/x","content":""}`:                          nil,
		`{"path":"/x","content":"","attributes":[]}`:          nil,
		`{"path":"/x","content":"","attributes":["noatime"]}`: []any{"noatime"},
	} {
		spec, err := File.Decode(json.RawMessage(raw))
		if err != nil {
			t.Fatal(err)
		}
		o, err := File.Desired(&resource.Ctx{}, spec)
		if err != nil || !reflect.DeepEqual(o["attributes"], want) {
			t.Errorf("%s: %#v, %v", raw, o["attributes"], err)
		}
	}
}

func TestLockedDirectoryWithManagedPaths(t *testing.T) {
	desired := func(path string, attrs []string, managed ...string) error {
		c := &resource.Ctx{Managed: map[string]bool{path: true}}
		for _, p := range managed {
			c.Managed[p] = true
		}
		_, err := dirImpl{}.Desired(c, &DirectorySpec{Path: path, Attributes: attrs})
		return err
	}
	for _, tc := range []struct {
		path    string
		attrs   []string
		managed []string
		err     string
	}{
		{"/srv/d", []string{"immutable"}, nil, ""},
		{"/srv/d", []string{"nodump", "noatime"}, []string{"/srv/d/f"}, ""},
		{"/srv/d", nil, []string{"/srv/d/f"}, ""},
		{"/srv/d", []string{"immutable"}, []string{"/srv/dd/f", "/srv", "/srv/other"}, ""},
		{"/srv/d", []string{"immutable"}, []string{"/srv/d/z", "/srv/d/sub/f"}, "directory /srv/d is immutable, so tend could not manage /srv/d/sub/f in it"},
		{"/srv/d", []string{"append_only"}, []string{"/srv/d/f"}, "directory /srv/d is append-only, so tend could not manage /srv/d/f in it"},
		{"/srv/d", []string{"immutable", "append_only"}, []string{"/srv/d/f"}, "directory /srv/d is immutable and append-only, so tend could not manage /srv/d/f in it"},
		{"/", []string{"immutable"}, []string{"/etc/f"}, "directory / is immutable, so tend could not manage /etc/f in it"},
	} {
		err := desired(tc.path, tc.attrs, tc.managed...)
		if (tc.err == "" && err != nil) || (tc.err != "" && (err == nil || err.Error() != tc.err)) {
			t.Errorf("%s %v %v: %v, want %q", tc.path, tc.attrs, tc.managed, err, tc.err)
		}
	}
}
