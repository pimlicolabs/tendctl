package resource

import (
	"encoding/json"
	"reflect"
	"testing"
)

type settleMeta struct {
	Mode string `json:"mode,omitempty"`
}

type settleObserved struct {
	Value string `json:"value"`
	settleMeta
	Size   *int64   `json:"size,omitempty"`
	Groups []string `json:"groups,omitempty"`
}

func TestSettle(t *testing.T) {
	size := int64(1<<62 + 1) // past float64's exact integers
	o := settleObserved{Value: "by hand", settleMeta: settleMeta{Mode: "0600"}, Size: &size, Groups: []string{"by hand"}}
	got, err := settle(o, map[string]any{
		"value":  "desired",
		"mode":   "0644", // a field of an embedded struct
		"groups": nil,    // left out by Desired
	})
	if err != nil {
		t.Fatal(err)
	}
	want := settleObserved{Value: "desired", settleMeta: settleMeta{Mode: "0644"}, Size: &size}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("got %+v (size %d), want %+v", got, *got.Size, want)
	}
	if o.Value != "by hand" || o.Groups == nil {
		t.Errorf("o changed: %+v", o)
	}
}

type madeData struct {
	At string `json:"at,omitempty"`
}

func (d madeData) MadeAt() string { return d.At }

// madeImpl is a type of whose methods only Define's use counts.
type madeImpl[D any] struct {
	Impl[struct{}, struct{}, D]
}

// The data of a type says where the resource was made, also when it embeds
// what records that.
func TestMadeAt(t *testing.T) {
	type embeds struct {
		Added bool `json:"added,omitempty"`
		madeData
	}
	for name, tc := range map[string]struct {
		typ        *Type
		data, want string
	}{
		"its own data": {Define[struct{}, struct{}, madeData]("x", "", true, madeImpl[madeData]{}), `{"at":"/srv/r1/x"}`, "/srv/r1/x"},
		"embedded":     {Define[struct{}, struct{}, embeds]("x", "", true, madeImpl[embeds]{}), `{"added":true,"at":"/srv/r1/x"}`, "/srv/r1/x"},
		"not recorded": {Define[struct{}, struct{}, madeData]("x", "", true, madeImpl[madeData]{}), `{}`, ""},
		"no data":      {Define[struct{}, struct{}, madeData]("x", "", true, madeImpl[madeData]{}), "", ""},
		"other types":  {Define[struct{}, struct{}, struct{}]("x", "", true, madeImpl[struct{}]{}), `{"at":"/srv/r1/x"}`, ""},
	} {
		if got := tc.typ.MadeAt(json.RawMessage(tc.data)); got != tc.want {
			t.Errorf("%s: %q, want %q", name, got, tc.want)
		}
	}
}
