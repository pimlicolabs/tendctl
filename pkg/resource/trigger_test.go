package resource

import (
	"reflect"
	"strings"
	"testing"
)

type retiredSpec struct {
	Name string `json:"name" hcl:"name"`
}

func (*retiredSpec) Retired() map[string]string { return map[string]string{"old": "write name"} }

type actionsImpl struct {
	Impl[retiredSpec, struct{}, struct{}]
	actions []TriggerAction
}

func (a actionsImpl) TriggerActions() []TriggerAction        { return a.actions }
func (actionsImpl) Trigger(*Ctx, *retiredSpec, string) error { return nil }

func defineActions(actions ...TriggerAction) *Type {
	return Define[retiredSpec, struct{}, struct{}]("t", "", false, actionsImpl{actions: actions})
}

func TestStrongestAction(t *testing.T) {
	typ := defineActions(TriggerAction{Name: "a", Argument: "a_by"}, TriggerAction{Name: "b", Argument: "b_by"}, TriggerAction{Name: "c", Argument: "c_by"})
	for names, want := range map[string]string{
		"a": "a", "a a": "a", "a b": "b", "b a": "b", "c a b": "c", "a gone": "c", "gone": "c",
	} {
		if got := typ.StrongestAction(strings.Fields(names)...); got != want {
			t.Errorf("of %s: %q, want %q", names, got, want)
		}
	}
	if got := typ.StrongestAction(""); got != "c" {
		t.Errorf("of one without a name: %q", got)
	}
	if got := typ.StrongestAction(); got != "" {
		t.Errorf("of none: %q", got)
	}
	single := &Type{triggered: true}
	if got := single.StrongestAction(""); got != "" {
		t.Errorf("of a type whose one has no name: %q", got)
	}
}

// A type with one action can name it too.
func TestOneNamedAction(t *testing.T) {
	typ := defineActions(TriggerAction{Name: "a", Argument: "a_by"})
	if got := typ.StrongestAction("a"); got != "a" || !typ.HasTriggerAction("a") || !typ.Triggerable() {
		t.Errorf("the action is %q", got)
	}
}

// A stored spec can have an attribute that the type lost, and no other.
func TestRetired(t *testing.T) {
	typ := defineActions(TriggerAction{Name: "a", Argument: "a_by"}, TriggerAction{Name: "b", Argument: "b_by"})
	for _, raw := range []string{`{"name":"x"}`, `{"name":"x","old":"y"}`, `{"old":{"z":1},"name":"x"}`} {
		if s, err := typ.Decode([]byte(raw)); err != nil || !reflect.DeepEqual(s, &retiredSpec{Name: "x"}) {
			t.Errorf("%s: %+v, %v", raw, s, err)
		}
	}
	for _, raw := range []string{`{"name":"x","other":1}`, `{"name":"x","old":1,"other":1}`, `[1]`, `{`} {
		if s, err := typ.Decode([]byte(raw)); err == nil {
			t.Errorf("%s: decoded as %+v", raw, s)
		}
	}
}
