package graph

import (
	"cmp"
	"fmt"
	"slices"
	"strconv"
	"strings"
)

// ModuleType is the type of the steps of an address that are modules.
const ModuleType = "module"

// Step is one part of an address: "<type>.<name>", then ["<key>"] for one
// instance of a for_each block. That of a module has the type "module", and
// its key names one copy.
type Step struct {
	Type, Name string
	Key        string
	Keyed      bool // it has a key, which can be empty
}

// String returns the step as an address has it: `<type>.<name>`, or
// `<type>.<name>["<key>"]`.
func (s Step) String() string { return s.Type + "." + s.Instance() }

// Instance returns the step without its type: `<name>`, or `<name>["<key>"]`.
func (s Step) Instance() string {
	if s.Keyed {
		return s.Name + "[" + strconv.Quote(s.Key) + "]"
	}
	return s.Name
}

// Module is the step of a module, or of all its copies.
func Module(name string) Step { return Step{Type: ModuleType, Name: name} }

// At returns the step of the instance of s with a key.
func (s Step) At(key string) Step {
	s.Key, s.Keyed = key, true
	return s
}

// Address names a resource, a for_each block or a module: the modules it is
// in, from the outermost, then itself. Without a key, a step stands for every
// instance or copy.
type Address []Step

// String returns the address as configs and plans write it, such as
// `module.site["blog"].file.vhost`.
func (a Address) String() string {
	parts := make([]string, len(a))
	for i, s := range a {
		parts[i] = s.String()
	}
	return strings.Join(parts, ".")
}

// Bare returns a without keys: every instance or copy.
func (a Address) Bare() Address {
	bare := make(Address, len(a))
	for i, s := range a {
		bare[i] = Step{Type: s.Type, Name: s.Name}
	}
	return bare
}

// IsModule reports whether a names a module, not a resource.
func (a Address) IsModule() bool { return a[len(a)-1].Type == ModuleType }

// Covers reports whether a stands for b: it is b, b without some of its keys,
// or a module that b is in.
func (a Address) Covers(b Address) bool {
	if len(a) > len(b) {
		return false
	}
	for i, s := range a {
		if s.Type != b[i].Type || s.Name != b[i].Name || s.Keyed && s != b[i] {
			return false
		}
	}
	return true
}

// compare puts of two addresses that stand for one resource the one first that
// says more about it: a resource before a module, an inner module before an
// outer one, then the one with more keys, then the one with the innermost key.
func (a Address) compare(b Address) int {
	if len(a) != len(b) {
		return len(b) - len(a)
	}
	keys, inner := 0, 0
	for i := range a {
		if a[i].Keyed == b[i].Keyed {
			continue
		}
		if a[i].Keyed {
			keys, inner = keys+1, -1
		} else {
			keys, inner = keys-1, 1
		}
	}
	return cmp.Or(-keys, inner)
}

// ParseAddress reads an address as Address.String writes it.
func ParseAddress(addr string) (Address, error) {
	spans, ok := scan(addr)
	if !ok {
		return nil, fmt.Errorf(`%q is not an address, such as file.caddyfile or module.site["blog"].file.vhost`, addr)
	}
	a := make(Address, len(spans))
	for i, s := range spans {
		a[i] = s.Step
	}
	return a, nil
}

// Names returns the addresses that stand for the resource at addr in
// DependsOn and TriggeredBy: its own, for an instance of a for_each block,
// such as file.app["x"], the block's, file.app, and those of the modules it
// is in, the innermost first, each with its key and without.
func Names(addr string) []string {
	spans, ok := scan(addr)
	if !ok {
		return []string{addr}
	}
	names := make([]string, 0, 2*len(spans))
	for _, s := range slices.Backward(spans) {
		names = append(names, addr[:s.end])
		if s.Keyed {
			names = append(names, addr[:s.bare])
		}
	}
	return names
}

// span is a step of an address in its text: it ends at end, and without its
// key at bare.
type span struct {
	Step
	bare, end int
}

// scan reads the steps of an address: modules, then a resource or nothing.
// Keys are quoted as Go strings and can hold any text, dots and brackets
// included, so nothing else may look for those in an address.
func scan(addr string) ([]span, bool) {
	var spans []span
	for at := 0; ; at++ { // past the dot between two steps
		var s span
		var ok bool
		if s.Type, at, ok = word(addr, at); !ok || at == len(addr) || addr[at] != '.' {
			return nil, false
		}
		if s.Name, at, ok = word(addr, at+1); !ok {
			return nil, false
		}
		s.bare = at
		if at < len(addr) && addr[at] == '[' {
			quoted, err := strconv.QuotedPrefix(addr[at+1:])
			if err != nil || quoted[0] != '"' {
				return nil, false
			}
			if s.Key, err = strconv.Unquote(quoted); err != nil {
				return nil, false
			}
			if at += 1 + len(quoted); at == len(addr) || addr[at] != ']' {
				return nil, false
			}
			s.Keyed = true
			at++
		}
		s.end = at
		spans = append(spans, s)
		if at == len(addr) {
			return spans, true
		}
		if addr[at] != '.' || s.Type != ModuleType {
			return nil, false
		}
	}
}

// word reads a type or a name from addr[at:], and returns where it ends.
func word(addr string, at int) (string, int, bool) {
	end := at
	for end < len(addr) && !strings.ContainsRune(".[]\" ", rune(addr[end])) {
		end++
	}
	return addr[at:end], end, end > at
}
