package resource

import (
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"regexp"
	"slices"
)

// TriggerAction is one of the trigger actions of a type with several.
type TriggerAction struct {
	// Name is what a config writes after a resource in triggers, and what a
	// plan says, such as "reload".
	Name string `json:"name"`
	// Argument lists, in a resource of the type, what fires the action, such
	// as "reloaded_by". It is there in place of triggered_by.
	Argument string `json:"argument"`
	// Doc says what the action does.
	Doc string `json:"doc"`
}

var identifier = regexp.MustCompile(`^[a-z][a-z0-9_]*$`)

// CheckTriggerActions reports what is wrong with the actions that a type with
// this spec declares.
func CheckTriggerActions(spec reflect.Type, actions []TriggerAction) error {
	if len(actions) == 1 {
		return errors.New("a type with one trigger action does not name it")
	}
	taken := slices.Clone(MetaArguments)
	for _, f := range Fields(spec) {
		taken = append(taken, f.Name)
	}
	var names []string
	for _, a := range actions {
		switch {
		case !identifier.MatchString(a.Name) || !identifier.MatchString(a.Argument):
			return fmt.Errorf("trigger action %q with the argument %q: both must be names, such as reload and reloaded_by", a.Name, a.Argument)
		case slices.Contains(names, a.Name):
			return fmt.Errorf("two trigger actions have the name %s", a.Name)
		case slices.Contains(taken, a.Argument):
			return fmt.Errorf("trigger action %s: another argument has the name %s", a.Name, a.Argument)
		}
		names, taken = append(names, a.Name), append(taken, a.Argument)
	}
	return nil
}

// Triggerable reports whether the type reacts to triggers.
func (t *Type) Triggerable() bool { return t.triggered }

// TriggerActions returns the trigger actions of a type with several, the
// weakest first, and nil for one with a single action or none.
func (t *Type) TriggerActions() []TriggerAction { return t.triggerActions }

// HasTriggerAction reports whether name is one of TriggerActions.
func (t *Type) HasTriggerAction(name string) bool {
	return slices.ContainsFunc(t.triggerActions, func(a TriggerAction) bool { return a.Name == name })
}

// StrongestAction returns the one of names, which are some of TriggerActions,
// that covers the others. A name that is none of them, such as the empty one of
// a record from before the type had several, can stand for any: the strongest
// action of all covers it. For a type without TriggerActions it returns "".
func (t *Type) StrongestAction(names ...string) string {
	if len(t.triggerActions) == 0 || len(names) == 0 {
		return ""
	}
	strongest := 0
	for _, name := range names {
		i := slices.IndexFunc(t.triggerActions, func(a TriggerAction) bool { return a.Name == name })
		if i < 0 {
			i = len(t.triggerActions) - 1
		}
		strongest = max(strongest, i)
	}
	return t.triggerActions[strongest].Name
}

// Retired returns the attributes that the type no longer takes, with what a
// config says instead (Retirer).
func (t *Type) Retired() map[string]string { return t.retired }

// without returns raw, an object, without the attributes in names. What is no
// object is returned as it is, for the decoder to report.
func without(raw json.RawMessage, names map[string]string) json.RawMessage {
	var attrs map[string]json.RawMessage
	if len(names) == 0 || json.Unmarshal(raw, &attrs) != nil {
		return raw
	}
	had := len(attrs)
	for name := range names {
		delete(attrs, name)
	}
	if len(attrs) == had {
		return raw
	}
	kept, err := json.Marshal(attrs)
	if err != nil {
		return raw
	}
	return kept
}
