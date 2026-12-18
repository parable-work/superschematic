package types

import (
	"encoding/json"
	"fmt"
	"math/rand"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"
)

// wire holds a list in each way a field can: required, optional (omitzero
// and omitempty), bytes, off the wire (json:"-" and unexported), named "-"
// (json:"-,"), and with no tag.
type wire struct {
	Required []string        `json:"required"`
	Optional []string        `json:"optional,omitzero"`
	Empty    []string        `json:"empty,omitempty"`
	Bytes    []byte          `json:"bytes"`
	Raw      json.RawMessage `json:"raw"`
	Ignored  []string        `json:"-"`
	Dash     []string        `json:"-,"`
	Untagged []string
	private  []string
}

type names []string

// Embedded is an embedded struct whose fields are on the wire; hidden is
// one that is not exported, so the walk leaves it alone.
type Embedded struct {
	Inherited []string `json:"inherited"`
}

type hidden struct {
	Unseen []string `json:"unseen"`
}

// plain has no list anywhere below it.
type plain struct {
	Count   int               `json:"count"`
	Name    string            `json:"name,omitempty"`
	Ratio   *float64          `json:"ratio,omitempty"`
	Labels  map[string]string `json:"labels"`
	Triple  [3]float64        `json:"triple"`
	At      time.Time         `json:"at"`
	Bytes   []byte            `json:"bytes"`
	Next    *plain            `json:"next,omitempty"`
	private []string
}

// shapes holds a wire behind each kind the walk follows.
type shapes struct {
	Embedded
	hidden

	Value    wire             `json:"value"`
	Pointer  *wire            `json:"pointer"`
	Double   **wire           `json:"double"`
	Array    [2]wire          `json:"array"`
	List     []wire           `json:"list"`
	Pointers []*wire          `json:"pointers"`
	Grid     [][]string       `json:"grid"`
	Named    names            `json:"named"`
	ListAt   *[]string        `json:"listAt"`
	ByKey    map[string]wire  `json:"byKey"`
	AtKey    map[string]*wire `json:"atKey"`
	Lists    map[string][]int `json:"lists"`
	Any      any              `json:"any"`
	Anys     []any            `json:"anys"`
	AnyByKey map[string]any   `json:"anyByKey"`
	// A zero omitzero field is left as it is; one that is not zero is walked.
	Absent  wire       `json:"absent,omitzero"`
	Maybe   *wire      `json:"maybe,omitzero"`
	Plain   plain      `json:"plain"`
	Plains  []plain    `json:"plains,omitzero"`
	Func    func()     `json:"-"`
	Channel chan int   `json:"channel"`
	Stamp   time.Time  `json:"stamp"`
	Tree    *tree      `json:"tree"`
	Chain   *chain     `json:"chain"`
	Ring    *ringStart `json:"ring"`
	unseen  *wire
}

// tree, chain and the ring are types that hold themselves. chain has no
// list. In the ring, ringNext reaches a list only back through ringStart.
type tree struct {
	Name     string  `json:"name"`
	Children []*tree `json:"children"`
}

type chain struct {
	Name string `json:"name"`
	Next *chain `json:"next,omitempty"`
}

type ringStart struct {
	Next  *ringNext `json:"next"`
	Items []string  `json:"items"`
}

type ringNext struct {
	Back *ringStart `json:"back"`
}

// plainWalk is the walk with nothing remembered about a type: it reads each
// field's tag at each visit. normalizeNilSlices must leave every value as
// plainWalk leaves it.
func plainWalk(v any) {
	rv := reflect.ValueOf(v)
	if rv.Kind() != reflect.Pointer || rv.IsNil() {
		return
	}
	plainWalkValue(rv.Elem())
}

func plainTagHasOption(sf reflect.StructField, name string) bool {
	_, opts, _ := strings.Cut(sf.Tag.Get("json"), ",")
	for opts != "" {
		var opt string
		opt, opts, _ = strings.Cut(opts, ",")
		if opt == name {
			return true
		}
	}
	return false
}

func plainWalkValue(rv reflect.Value) {
	switch rv.Kind() {
	case reflect.Pointer, reflect.Interface:
		if !rv.IsNil() {
			plainWalkValue(rv.Elem())
		}
	case reflect.Struct:
		for i := 0; i < rv.NumField(); i++ {
			sf := rv.Type().Field(i)
			if !sf.IsExported() || sf.Tag.Get("json") == "-" {
				continue
			}
			field := rv.Field(i)
			if plainTagHasOption(sf, "omitzero") && field.IsZero() {
				continue
			}
			if field.Kind() == reflect.Slice && field.IsNil() && plainTagHasOption(sf, "omitempty") {
				continue
			}
			plainWalkValue(field)
		}
	case reflect.Slice:
		if rv.Type().Elem().Kind() == reflect.Uint8 {
			return
		}
		if rv.IsNil() {
			if rv.CanSet() {
				rv.Set(reflect.MakeSlice(rv.Type(), 0, 0))
			}
			return
		}
		for i := 0; i < rv.Len(); i++ {
			plainWalkValue(rv.Index(i))
		}
	case reflect.Array:
		for i := 0; i < rv.Len(); i++ {
			plainWalkValue(rv.Index(i))
		}
	case reflect.Map:
		for _, k := range rv.MapKeys() {
			plainWalkValue(rv.MapIndex(k))
		}
	}
}

// anyValues are what fill puts behind an interface: values the walk can
// change (behind a pointer) and values it cannot.
var anyValues = []reflect.Type{
	reflect.TypeFor[*wire](),
	reflect.TypeFor[wire](),
	reflect.TypeFor[[]string](),
	reflect.TypeFor[[]*wire](),
	reflect.TypeFor[map[string]*wire](),
	reflect.TypeFor[*tree](),
	reflect.TypeFor[*Order](),
	reflect.TypeFor[plain](),
	reflect.TypeFor[string](),
	reflect.TypeFor[int](),
}

// fill sets v to a random value: each pointer, list, map and interface is
// nil in some values and set in others, and a list is also empty in some.
func fill(rng *rand.Rand, v reflect.Value, depth int) {
	if !v.CanSet() {
		return
	}
	switch v.Kind() {
	case reflect.Bool:
		v.SetBool(rng.Intn(2) == 0)
	case reflect.Int, reflect.Int64:
		v.SetInt(int64(rng.Intn(3)))
	case reflect.Uint8:
		v.SetUint(uint64(rng.Intn(3)))
	case reflect.Float64:
		v.SetFloat(float64(rng.Intn(3)))
	case reflect.String:
		v.SetString([]string{"", "a", "b"}[rng.Intn(3)])
	case reflect.Pointer:
		if depth > 0 && rng.Intn(3) > 0 {
			target := reflect.New(v.Type().Elem())
			fill(rng, target.Elem(), depth-1)
			v.Set(target)
		}
	case reflect.Interface:
		if depth > 0 && rng.Intn(4) > 0 {
			value := reflect.New(anyValues[rng.Intn(len(anyValues))]).Elem()
			fill(rng, value, depth-1)
			v.Set(value)
		}
	case reflect.Struct:
		for i := 0; i < v.NumField(); i++ {
			fill(rng, v.Field(i), depth)
		}
	case reflect.Slice:
		switch length := rng.Intn(4); {
		case length == 0:
		case length == 1 || depth == 0:
			v.Set(reflect.MakeSlice(v.Type(), 0, 0))
		default:
			v.Set(reflect.MakeSlice(v.Type(), length-1, length-1))
			for i := 0; i < v.Len(); i++ {
				fill(rng, v.Index(i), depth-1)
			}
		}
	case reflect.Array:
		for i := 0; i < v.Len(); i++ {
			fill(rng, v.Index(i), depth-1)
		}
	case reflect.Map:
		if depth == 0 || rng.Intn(3) == 0 {
			return
		}
		v.Set(reflect.MakeMap(v.Type()))
		for i := rng.Intn(3); i > 0; i-- {
			value := reflect.New(v.Type().Elem()).Elem()
			fill(rng, value, depth-1)
			v.SetMapIndex(reflect.ValueOf(fmt.Sprintf("k%d", i)), value)
		}
	}
}

// random is a pointer to a random value of T. The same seed gives equal
// values.
func random[T any](seed int64) *T {
	value := new(T)
	fill(rand.New(rand.NewSource(seed)), reflect.ValueOf(value).Elem(), 4)
	return value
}

// It runs first, so its goroutines make the first walk of each type.
func TestConcurrentFirstWalks(t *testing.T) {
	start := make(chan struct{})
	var wg sync.WaitGroup
	for worker := range 16 {
		wg.Go(func() {
			<-start
			for seed := range int64(20) {
				seed += int64(worker) * 100
				got, want := random[shapes](seed), random[shapes](seed)
				normalizeNilSlices(got)
				plainWalk(want)
				if !reflect.DeepEqual(got, want) {
					t.Errorf("shapes, seed %d: got %+v, want %+v", seed, got, want)
				}
				order, wantOrder := random[Order](seed), random[Order](seed)
				normalizeNilSlices(order)
				plainWalk(wantOrder)
				if !reflect.DeepEqual(order, wantOrder) {
					t.Errorf("Order, seed %d: got %+v, want %+v", seed, order, wantOrder)
				}
			}
		})
	}
	close(start)
	wg.Wait()
}

func TestWalkFillsWireListsOnly(t *testing.T) {
	value := shapes{
		Pointer:  &wire{},
		Array:    [2]wire{{Optional: []string{}}, {}},
		List:     []wire{{}},
		Pointers: []*wire{nil, {}},
		Grid:     [][]string{nil, {"a"}},
		ByKey:    map[string]wire{"a": {}},
		AtKey:    map[string]*wire{"a": {}, "b": nil},
		Lists:    map[string][]int{"a": nil},
		Any:      &wire{},
		Anys:     []any{&wire{}, wire{}, nil, []string(nil), map[string]*wire{"a": {}}},
		AnyByKey: map[string]any{"a": &wire{}, "b": []any{&wire{}}},
		Maybe:    &wire{},
		Plain:    plain{Next: &plain{}},
		unseen:   &wire{},
	}
	inner := &wire{}
	value.Double = &inner
	normalizeNilSlices(&value)

	filled := func(name string, w *wire) {
		t.Helper()
		if w.Required == nil || w.Dash == nil || w.Untagged == nil {
			t.Errorf("%s: a nil wire list was not filled: %+v", name, w)
		}
		if w.Optional != nil || w.Empty != nil {
			t.Errorf("%s: a nil optional list was filled: %+v", name, w)
		}
		if w.Bytes != nil || w.Raw != nil {
			t.Errorf("%s: nil bytes were filled: %+v", name, w)
		}
		if w.Ignored != nil || w.private != nil {
			t.Errorf("%s: a list that is not on the wire was filled: %+v", name, w)
		}
	}
	untouched := func(name string, w *wire) {
		t.Helper()
		if !reflect.DeepEqual(*w, wire{}) {
			t.Errorf("%s was changed: %+v", name, w)
		}
	}
	filled("Value", &value.Value)
	filled("Pointer", value.Pointer)
	filled("Double", *value.Double)
	filled("Array[1]", &value.Array[1])
	filled("List[0]", &value.List[0])
	filled("Pointers[1]", value.Pointers[1])
	filled("AtKey[a]", value.AtKey["a"])
	filled("Any", value.Any.(*wire))
	filled("Anys[0]", value.Anys[0].(*wire))
	filled("Anys[4][a]", value.Anys[4].(map[string]*wire)["a"])
	filled("AnyByKey[a]", value.AnyByKey["a"].(*wire))
	filled("AnyByKey[b][0]", value.AnyByKey["b"].([]any)[0].(*wire))
	filled("Maybe", value.Maybe)
	if value.Array[0].Required == nil || value.Array[0].Optional == nil || len(value.Array[0].Optional) != 0 {
		t.Errorf("Array[0]: %+v", value.Array[0])
	}
	// A value in a map or held by an interface cannot be set.
	byKey, held := value.ByKey["a"], value.Anys[1].(wire)
	untouched("ByKey[a]", &byKey)
	untouched("Anys[1]", &held)
	if value.Lists["a"] != nil || value.Anys[3].([]string) != nil {
		t.Error("a list that cannot be set was replaced")
	}
	untouched("Absent", &value.Absent)
	untouched("unseen", value.unseen)
	if value.Inherited == nil || value.Unseen != nil {
		t.Errorf("embedded: Inherited %v, Unseen %v", value.Inherited, value.Unseen)
	}
	if value.Grid == nil || value.Grid[0] == nil || value.Named == nil || value.Pointers == nil {
		t.Errorf("a nil list was not filled: %+v", value)
	}
	if value.ListAt != nil || value.Plains != nil || value.Pointers[0] != nil || value.AtKey["b"] != nil {
		t.Errorf("a nil pointer or an absent list was set: %+v", value)
	}
	if value.Plain.private != nil || value.Plain.Bytes != nil || value.Plain.Labels != nil || value.Plain.Next.Next != nil {
		t.Errorf("Plain was changed: %+v", value.Plain)
	}
}

// What v points at need not be a struct, and v need not be a pointer.
func TestWalkRoots(t *testing.T) {
	var list []string
	normalizeNilSlices(&list)
	if list == nil {
		t.Error("a nil list behind the pointer was not filled")
	}
	var held any = &wire{}
	normalizeNilSlices(&held)
	if held.(*wire).Required == nil {
		t.Error("a list behind an interface behind the pointer was not filled")
	}
	byKey := map[string]*wire{"a": {}}
	normalizeNilSlices(&byKey)
	if byKey["a"].Required == nil {
		t.Error("a list behind a map behind the pointer was not filled")
	}
	count, text := 1, "a"
	normalizeNilSlices(&count)
	normalizeNilSlices(&text)
	normalizeNilSlices(nil)
	normalizeNilSlices((*wire)(nil))
	normalizeNilSlices(wire{})
	normalizeNilSlices(list)
}

// A type that reaches a list only through a type met earlier in the same
// walk is still walked, whichever of the two is walked first.
func TestWalkTypesThatHoldThemselves(t *testing.T) {
	start := &ringStart{Next: &ringNext{Back: &ringStart{Next: &ringNext{}}}}
	normalizeNilSlices(start)
	if start.Items == nil || start.Next.Back.Items == nil {
		t.Errorf("ring from its start: %+v, %+v", start, start.Next.Back)
	}
	next := &ringNext{Back: &ringStart{}}
	normalizeNilSlices(next)
	if next.Back.Items == nil {
		t.Errorf("ring from its second type: %+v", next.Back)
	}

	root := &tree{Children: []*tree{{Name: "a"}, nil, {Children: []*tree{{}}}}}
	normalizeNilSlices(root)
	if root.Children[0].Children == nil || root.Children[2].Children[0].Children == nil {
		t.Errorf("tree: %+v", root)
	}

	links := &chain{Next: &chain{Next: &chain{}}}
	normalizeNilSlices(links)
	if !reflect.DeepEqual(links, &chain{Next: &chain{Next: &chain{}}}) {
		t.Errorf("chain was changed: %+v", links)
	}
}

// Random values of the hand-written shapes and of each generated type come
// out as the plain walk leaves them.
func TestWalkMatchesPlainWalk(t *testing.T) {
	for seed := range int64(2000) {
		check(t, seed, random[shapes])
		check(t, seed, random[wire])
		check(t, seed, random[plain])
		check(t, seed, random[tree])
		check(t, seed, random[chain])
		check(t, seed, random[ringNext])
		check(t, seed, random[any])
		check(t, seed, random[[]any])
		check(t, seed, random[map[string][]*wire])
		check(t, seed, random[[2][][]wire])
		check(t, seed, random[Order])
		check(t, seed, random[OrderInput])
		check(t, seed, random[Line])
		check(t, seed, random[Money])
	}
}

func check[T any](t *testing.T, seed int64, build func(int64) *T) {
	t.Helper()
	got, want := build(seed), build(seed)
	normalizeNilSlices(got)
	plainWalk(want)
	if !reflect.DeepEqual(got, want) {
		t.Errorf("%T, seed %d:\n got %+v\nwant %+v", got, seed, got, want)
	}
}

// Marshaling writes a nil required list as [] and leaves a nil optional
// list out, at each depth.
func TestMarshalWritesEmptyRequiredLists(t *testing.T) {
	order := Order{
		Id:        "o1",
		Customer:  "c1",
		Lines:     []Line{{Sku: "s1", Discount: &Money{Currency: "EUR"}}},
		TagsByKey: map[string]*Tag{"a": {Name: "a"}},
	}
	got, err := json.Marshal(&order)
	if err != nil {
		t.Fatal(err)
	}
	want := `{"id":"o1","customer":"c1","total":{"currency":"","units":0},` +
		`"lines":[{"sku":"s1","title":"","quantity":0,"price":{"currency":"","units":0},"discount":{"currency":"EUR","units":0},"tags":[]}],` +
		`"grid":[],"tagsByKey":{"a":{"name":"a","values":[]}}}`
	if string(got) != want {
		t.Errorf("Order:\n got %s\nwant %s", got, want)
	}

	input := OrderInput{Customer: "c1"}
	got, err = json.Marshal(&input)
	if err != nil {
		t.Fatal(err)
	}
	if want := `{"customer":"c1","lines":[]}`; string(got) != want {
		t.Errorf("OrderInput:\n got %s\nwant %s", got, want)
	}
}

// largeOrder is an order of 50 lines with 3 tags each. Its lists are set.
func largeOrder() *Order {
	order := &Order{
		Id:       "order-1",
		Customer: "customer-1",
		Total:    Money{Currency: "EUR", Units: 1200},
		Notes:    []string{"leave at the door"},
		Grid:     [][]string{{"a", "b"}, {"c", "d"}},
	}
	gift := true
	for i := range 50 {
		line := Line{
			Sku:      fmt.Sprintf("sku-%d", i),
			Title:    "Tea",
			Quantity: 2,
			Price:    Money{Currency: "EUR", Units: 12},
			Tags:     []Tag{},
			Codes:    []string{"x", "y"},
		}
		if i%2 == 0 {
			line.Gift = &gift
			line.Discount = &Money{Currency: "EUR", Units: 1}
			line.Codes = nil
		}
		for j := range 3 {
			tag := Tag{Name: fmt.Sprintf("tag-%d", j), Values: []string{"v1", "v2"}}
			if j == 0 {
				tag.Aliases = []string{"alias"}
			}
			line.Tags = append(line.Tags, tag)
		}
		order.Lines = append(order.Lines, line)
	}
	return order
}

// After the first walk of a type, a walk that fills nothing reads no tag
// and allocates nothing.
func TestALaterWalkAllocatesNothing(t *testing.T) {
	order := largeOrder()
	normalizeNilSlices(order)
	if allocs := testing.AllocsPerRun(100, func() { normalizeNilSlices(order) }); allocs != 0 {
		t.Errorf("a walk of an order allocates %v times", allocs)
	}
	total := &Money{Currency: "EUR"}
	if allocs := testing.AllocsPerRun(100, func() { normalizeNilSlices(total) }); allocs != 0 {
		t.Errorf("a walk of a type with no list allocates %v times", allocs)
	}
}

func BenchmarkWalkOrder(b *testing.B) {
	order := largeOrder()
	b.ReportAllocs()
	for b.Loop() {
		normalizeNilSlices(order)
	}
}

func BenchmarkWalkOrderParallel(b *testing.B) {
	b.ReportAllocs()
	b.RunParallel(func(pb *testing.PB) {
		order := largeOrder()
		for pb.Next() {
			normalizeNilSlices(order)
		}
	})
}

// Money has no list.
func BenchmarkWalkNoList(b *testing.B) {
	total := &Money{Currency: "EUR", Units: 12}
	b.ReportAllocs()
	for b.Loop() {
		normalizeNilSlices(total)
	}
}

// Each nested generated type's MarshalJSON walks its own value again.
func BenchmarkMarshalOrder(b *testing.B) {
	order := largeOrder()
	b.ReportAllocs()
	for b.Loop() {
		if _, err := json.Marshal(order); err != nil {
			b.Fatal(err)
		}
	}
}
