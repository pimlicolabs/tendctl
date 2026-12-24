package resource

type Type struct {
	Name string
	impl any
}

func Define[S, O, D any](name string, impl any) *Type { return &Type{name, impl} }

type triggerer interface{ Trigger() bool }

func (t *Type) CanTrigger() bool {
	i, ok := t.impl.(triggerer)
	return ok && i.Trigger()
}
