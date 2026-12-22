package resource

import (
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
