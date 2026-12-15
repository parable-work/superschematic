package codegen

import "strconv"

// UniqueName returns want, or want, sep and the lowest number from 2 that
// taken refuses.
func UniqueName(want, sep string, taken func(string) bool) string {
	name := want
	for i := 2; taken(name); i++ {
		name = want + sep + strconv.Itoa(i)
	}
	return name
}

// NameAllocator hands out identifiers no other declaration of one file
// takes: want itself, or want with a numeric suffix, never a keyword of
// the file's language.
type NameAllocator struct {
	// Sep goes between a name and its number: "" for camelCase languages,
	// "_" for snake_case ones.
	Sep string
	// IsKeyword refuses the language's keywords; nil refuses none.
	IsKeyword func(string) bool
	taken     map[string]bool
}

// NewNameAllocator returns an allocator over the reserved names.
func NewNameAllocator(sep string, isKeyword func(string) bool, reserved ...string) *NameAllocator {
	a := &NameAllocator{Sep: sep, IsKeyword: isKeyword, taken: map[string]bool{}}
	a.Reserve(reserved...)
	return a
}

// Reserve records names as taken without handing them out.
func (a *NameAllocator) Reserve(names ...string) {
	if a.taken == nil {
		a.taken = map[string]bool{}
	}
	for _, name := range names {
		a.taken[name] = true
	}
}

// Taken reports whether name is taken or a keyword.
func (a *NameAllocator) Taken(name string) bool {
	return a.taken[name] || (a.IsKeyword != nil && a.IsKeyword(name))
}

// Take returns a name no earlier call took, and records it.
func (a *NameAllocator) Take(want string) string {
	name := UniqueName(want, a.Sep, a.Taken)
	a.Reserve(name)
	return name
}
