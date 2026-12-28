package resource

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
)

type refusedSpec struct {
	A string `json:"a"`
	B string `json:"b"`
}

func (s *refusedSpec) Normalize() error {
	switch {
	case s.A == "plain":
		return PlainError("a is wrong")
	case s.A == "wrapped":
		return fmt.Errorf("a %q: %w", s.A, PlainError("it is wrong"))
	case s.A == "quoted":
		return fmt.Errorf("a %q is wrong", s.A)
	case s.B == "":
		return fmt.Errorf("b must not be empty")
	}
	return nil
}

type refusedImpl struct {
	Impl[refusedSpec, struct{}, struct{}]
}

// The error of a spec with a sensitive value is shown when nothing of the spec can
// be in it.
func TestDecodeSensitive(t *testing.T) {
	typ := Define[refusedSpec, struct{}, struct{}]("refused", "", false, refusedImpl{})
	const hidden = "it is wrong because of a sensitive value, so the reason is not shown (sensitive here: a)"
	for a, want := range map[string]string{
		"plain":   "a is wrong",
		"wrapped": hidden,
		"quoted":  hidden,
		"other":   "b must not be empty",
	} {
		raw, err := json.Marshal(refusedSpec{A: a})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := typ.DecodeSensitive(raw, []string{"a"}); err == nil || err.Error() != want {
			t.Errorf("%s: %v, want %q", a, err, want)
		}
		if _, err := typ.DecodeSensitive(raw, nil); err == nil || strings.Contains(err.Error(), "sensitive") {
			t.Errorf("%s, not sensitive: %v", a, err)
		}
	}
}
