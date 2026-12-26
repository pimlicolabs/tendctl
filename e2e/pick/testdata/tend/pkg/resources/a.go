package resources

import "github.com/pimlicolabs/tendctl/pkg/resource"

func Registry() []*resource.Type { return []*resource.Type{A1, A2, A3, A4, A5, A6, A7, A8, A9} }

func one() int {
	_ = wrapped{}
	return 1
}

type wrapped struct{ err error }

func (wrapped) Error() string { return "" }

func (w wrapped) Unwrap() error { return w.err }

func two() int { return 2 }

func all() int { return 9 }

type spec struct{}

type impl1 struct{ n int }

func (impl1) Trigger() bool { return true }

const nameOfA2 = "a2"

var A1 = resource.Define[spec, int, struct{}]("a1", impl1{one() + two() + all()})

var A2 = resource.Define[spec, int, struct{}](nameOfA2, two()+all())

var A3 = resource.Define[spec, int, struct{}]("a3", three()+all())

var A4 = resource.Define[spec, int, struct{}]("a4", all())

var A5 = resource.Define[spec, int, struct{}]("a5", all())

var A6 = resource.Define[spec, int, struct{}]("a6", all())

var A7 = resource.Define[spec, int, struct{}]("a7", all())

var A8 = resource.Define[spec, int, struct{}]("a8", all())

var A9 = resource.Define[spec, int, struct{}]("a9", all())
