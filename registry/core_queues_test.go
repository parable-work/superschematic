package registry

import (
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/parable-work/superschematic/internal/generator/naming"
	ir "github.com/parable-work/superschematic/ir"
)

// TestQueueSettingsOf: a queue's arguments with their defaults (D53). An
// unset maximum backoff is an hour, or the backoff when that is longer, and
// a retention of zero keeps no done message, which unset is a week.
func TestQueueSettingsOf(t *testing.T) {
	two := 2
	for _, tc := range []struct {
		name string
		def  *ir.QueueDef
		want QueueSettings
	}{
		{"no queue", nil, QueueSettings{Retries: 5, BackoffSeconds: 30, MaxBackoffSeconds: 3600, LeaseSeconds: 60, RetainSeconds: 604800}},
		{"no arguments", &ir.QueueDef{}, QueueSettings{Retries: 5, BackoffSeconds: 30, MaxBackoffSeconds: 3600, LeaseSeconds: 60, RetainSeconds: 604800}},
		{"every argument", &ir.QueueDef{Retries: &two, Backoff: "10s", MaxBackoff: "5m", Lease: "2m", Retain: "24h"},
			QueueSettings{Retries: 2, BackoffSeconds: 10, MaxBackoffSeconds: 300, LeaseSeconds: 120, RetainSeconds: 86400}},
		{"a backoff over the default cap", &ir.QueueDef{Backoff: "2h"}, QueueSettings{Retries: 5, BackoffSeconds: 7200, MaxBackoffSeconds: 7200, LeaseSeconds: 60, RetainSeconds: 604800}},
		{"a fixed backoff", &ir.QueueDef{Backoff: "1m", MaxBackoff: "1m"}, QueueSettings{Retries: 5, BackoffSeconds: 60, MaxBackoffSeconds: 60, LeaseSeconds: 60, RetainSeconds: 604800}},
		{"no retention", &ir.QueueDef{Retain: "0s"}, QueueSettings{Retries: 5, BackoffSeconds: 30, MaxBackoffSeconds: 3600, LeaseSeconds: 60, RetainSeconds: 0}},
		{"no retention, bare", &ir.QueueDef{Retain: "0"}, QueueSettings{Retries: 5, BackoffSeconds: 30, MaxBackoffSeconds: 3600, LeaseSeconds: 60, RetainSeconds: 0}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.def != nil {
				if err := CheckQueue(tc.def); err != nil {
					t.Fatalf("CheckQueue: %v", err)
				}
			}
			if got := QueueSettingsOf(tc.def); got != tc.want {
				t.Errorf("QueueSettingsOf = %+v, want %+v", got, tc.want)
			}
		})
	}
}

// TestCheckQueueRefusesAMaxBackoffUnderTheBackoffAndANegativeRetention:
// what CheckQueue refuses of the new arguments, in every form.
func TestCheckQueueRefusesAMaxBackoffUnderTheBackoffAndANegativeRetention(t *testing.T) {
	for _, tc := range []struct {
		def  ir.QueueDef
		want string
	}{
		{ir.QueueDef{Backoff: "1m", MaxBackoff: "59s"}, `maxBackoff is "59s", shorter than the backoff of 60s`},
		{ir.QueueDef{MaxBackoff: "29s"}, `maxBackoff is "29s", shorter than the backoff of 30s`},
		{ir.QueueDef{MaxBackoff: "0s"}, `maxBackoff: "0s" is not positive`},
		{ir.QueueDef{MaxBackoff: "1.5m"}, ""},
		{ir.QueueDef{MaxBackoff: "90500ms"}, `maxBackoff: "90500ms" is not a whole number of seconds`},
		{ir.QueueDef{Retain: "-1s"}, `retain: "-1s" is negative`},
		{ir.QueueDef{Retain: "7d"}, `retain: "7d" is no duration`},
		{ir.QueueDef{Retain: "168h"}, ""},
	} {
		err := CheckQueue(&tc.def)
		switch {
		case tc.want == "" && err != nil:
			t.Errorf("CheckQueue(%+v) = %v, want nil", tc.def, err)
		case tc.want != "" && (err == nil || !strings.Contains(err.Error(), tc.want)):
			t.Errorf("CheckQueue(%+v) = %v, want %q", tc.def, err, tc.want)
		}
	}
}

// TestCheckQueueKeyOnDuplicateAndSerialize: what CheckQueue takes and
// refuses of a queue's key, onDuplicate and serialize (D80). A key takes
// effect with replace, skip or serialize, and each of them needs one.
func TestCheckQueueKeyOnDuplicateAndSerialize(t *testing.T) {
	for _, tc := range []struct {
		def  ir.QueueDef
		want string
	}{
		{ir.QueueDef{Key: "orderId", OnDuplicate: "replace"}, ""},
		{ir.QueueDef{Key: "orderId", OnDuplicate: "skip"}, ""},
		{ir.QueueDef{Key: "orderId", Serialize: true}, ""},
		{ir.QueueDef{Key: "orderId", OnDuplicate: "append", Serialize: true}, ""},
		{ir.QueueDef{OnDuplicate: "append"}, ""},
		{ir.QueueDef{OnDuplicate: "merge"}, `onDuplicate is "merge"; it is "append", "replace" or "skip"`},
		{ir.QueueDef{OnDuplicate: "replace"}, `onDuplicate is "replace", which needs a key`},
		{ir.QueueDef{Serialize: true}, "serialize needs a key"},
		{ir.QueueDef{Key: "orderId"}, `key "orderId" takes effect with onDuplicate "replace" or "skip", or with serialize`},
		{ir.QueueDef{Key: "orderId", OnDuplicate: "append"}, `key "orderId" takes effect`},
	} {
		err := CheckQueue(&tc.def)
		switch {
		case tc.want == "" && err != nil:
			t.Errorf("CheckQueue(%+v) = %v, want nil", tc.def, err)
		case tc.want != "" && (err == nil || !strings.Contains(err.Error(), tc.want)):
			t.Errorf("CheckQueue(%+v) = %v, want %q", tc.def, err, tc.want)
		}
	}
	def := &ir.QueueDef{Key: "orderId", OnDuplicate: "replace", Serialize: true}
	if !def.Dedupes() || !def.Serializes() {
		t.Errorf("%+v dedupes %t and serializes %t, want both", def, def.Dedupes(), def.Serializes())
	}
	if (&ir.QueueDef{Key: "orderId", Serialize: true}).Dedupes() {
		t.Error("a serialized queue that appends dedupes")
	}
}

// TestQueueOfReadsKeyOnDuplicateAndSerialize: @queue reads the three
// options, and refuses one of the wrong type at its argument.
func TestQueueOfReadsKeyOnDuplicateAndSerialize(t *testing.T) {
	td := &ir.TypeDef{Name: "OrderChanged", Fields: []*ir.FieldDef{{Name: "orderId"}}}
	def, err := queueOf(td, []any{map[string]any{"key": "orderId", "onDuplicate": "replace", "serialize": true}})
	if err != nil {
		t.Fatal(err)
	}
	if def.Key != "orderId" || def.OnDuplicate != "replace" || !def.Serialize {
		t.Errorf("queueOf = %+v", def)
	}
	_, err = queueOf(td, []any{map[string]any{"serialize": "yes"}})
	var argErr *ArgError
	if err == nil || !errors.As(err, &argErr) || !strings.Contains(err.Error(), "serialize a boolean") {
		t.Errorf("queueOf with serialize \"yes\" = %v, want an ArgError naming serialize", err)
	}
}

// TestQueueKeyOverSeveralFields (D80, amended): @queue's key is a field's
// name or a list of them. A list of two or more is a key over those
// fields, in the order it names them, and a list of one is that field's
// key, as its name alone is. A key that is no name or list of names, an
// empty list, a field named twice, and a declaration that sets both forms
// are refused, and a key over several fields takes effect, as one field's
// does, only with onDuplicate replace or skip, or with serialize.
func TestQueueKeyOverSeveralFields(t *testing.T) {
	td := &ir.TypeDef{Name: "StockMoved", Fields: []*ir.FieldDef{{Name: "warehouse"}, {Name: "sku"}}}
	def, err := queueOf(td, []any{map[string]any{"key": []any{"warehouse", "sku"}, "onDuplicate": "replace", "serialize": true}})
	if err != nil {
		t.Fatal(err)
	}
	if def.Key != "" || !slices.Equal(def.Keys, []string{"warehouse", "sku"}) || !slices.Equal(def.KeyFields(), []string{"warehouse", "sku"}) {
		t.Errorf("queueOf of a key over two fields = %+v", def)
	}
	if !def.HasKey() || !def.Dedupes() || !def.Serializes() {
		t.Errorf("a queue keyed by two fields, which replaces and serializes: HasKey %t, Dedupes %t, Serializes %t", def.HasKey(), def.Dedupes(), def.Serializes())
	}
	one, err := queueOf(td, []any{map[string]any{"key": []any{"sku"}, "onDuplicate": "skip"}})
	if err != nil {
		t.Fatal(err)
	}
	if one.Key != "sku" || one.Keys != nil || !slices.Equal(one.KeyFields(), []string{"sku"}) {
		t.Errorf("queueOf of a list of one field = %+v, want that field's key", one)
	}
	if fields := (&ir.QueueDef{}).KeyFields(); len(fields) != 0 || (&ir.QueueDef{}).HasKey() {
		t.Errorf("a queue with no key has key fields %v", fields)
	}
	for name, c := range map[string]struct {
		key  any
		want string
	}{
		"a number":           {float64(1), "@queue key is 1; it is a field's name, or a list of them"},
		"a list of a number": {[]any{"sku", float64(1)}, "it is a field's name, or a list of them"},
		"an empty list":      {[]any{}, "@queue key is an empty list"},
		"a field twice":      {[]any{"sku", "sku"}, "the key names the field sku twice"},
		"an empty name":      {[]any{"sku", ""}, "the key names an empty field"},
	} {
		_, err := queueOf(td, []any{map[string]any{"key": c.key, "onDuplicate": "replace"}})
		var argErr *ArgError
		if err == nil || !errors.As(err, &argErr) || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: queueOf = %v, want an ArgError saying %q", name, err, c.want)
		}
	}
	for name, c := range map[string]struct {
		def  ir.QueueDef
		want string
	}{
		"both forms":              {ir.QueueDef{Key: "sku", Keys: []string{"warehouse", "sku"}, Serialize: true}, `key is "sku" and keys are warehouse, sku`},
		"keys of one field":       {ir.QueueDef{Keys: []string{"sku"}, Serialize: true}, `keys names one field, sku; a key of one field is key: "sku"`},
		"a key that does nothing": {ir.QueueDef{Keys: []string{"warehouse", "sku"}}, `key "warehouse", "sku" takes effect with onDuplicate "replace" or "skip", or with serialize`},
	} {
		if err := CheckQueue(&c.def); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: CheckQueue = %v, want one saying %q", name, err, c.want)
		}
	}
	if err := CheckQueue(&ir.QueueDef{Keys: []string{"warehouse", "sku"}, OnDuplicate: "skip"}); err != nil {
		t.Errorf("CheckQueue of a key over two fields that skips = %v", err)
	}
}

// TestEnqueueOnChangeOf reads @enqueueOnChange's queue and options, its
// writes in their one order, and refuses each malformed one with what to
// write instead (D80).
func TestEnqueueOnChangeOf(t *testing.T) {
	queue := map[string]any{"class": "EmbedLineItem"}
	def, err := enqueueOnChangeOf([]any{queue, map[string]any{
		"on":      []any{"update", "insert"},
		"fields":  []any{"category", "subCategory"},
		"when":    []any{map[string]any{"field": "category", "notNull": true}, map[string]any{"field": "status", "equals": "open"}},
		"message": map[string]any{"lineItemId": "id"},
	}})
	if err != nil {
		t.Fatal(err)
	}
	if def.Queue != "EmbedLineItem" || strings.Join(def.On, ",") != "insert,update" || strings.Join(def.Fields, ",") != "category,subCategory" {
		t.Errorf("enqueueOnChangeOf = %+v", def)
	}
	if len(def.When) != 2 || !def.When[0].NotNull || def.When[1].Equals != "open" || def.Message["lineItemId"] != "id" {
		t.Errorf("enqueueOnChangeOf's when and message = %+v, %v", def.When, def.Message)
	}
	for _, tc := range []struct {
		options map[string]any
		want    string
	}{
		{map[string]any{"message": map[string]any{"a": "id"}}, "on names no write"},
		{map[string]any{"on": []any{"upsert"}, "message": map[string]any{"a": "id"}}, `on names "upsert"`},
		{map[string]any{"on": []any{"insert", "insert"}, "message": map[string]any{"a": "id"}}, `on names "insert" twice`},
		{map[string]any{"on": []any{"insert"}, "fields": []any{"category"}, "message": map[string]any{"a": "id"}}, "on names no update"},
		{map[string]any{"on": []any{"insert"}}, "message maps no field"},
		{map[string]any{"on": []any{"insert"}, "message": map[string]any{"a": 1.0}}, "name a field of the table"},
		{map[string]any{"on": []any{"insert"}, "when": []any{map[string]any{"field": "a"}}, "message": map[string]any{"a": "id"}}, "sets 0 of isNull, notNull"},
		{map[string]any{"on": []any{"insert"}, "when": []any{map[string]any{"field": "a", "isNull": true, "equals": "x"}}, "message": map[string]any{"a": "id"}}, "sets 2 of"},
		{map[string]any{"on": []any{"insert"}, "when": []any{map[string]any{"field": "a", "isNull": false}}, "message": map[string]any{"a": "id"}}, "write isNull: true"},
		{map[string]any{"on": []any{"insert"}, "when": []any{map[string]any{"field": "a", "equals": nil}}, "message": map[string]any{"a": "id"}}, "write isNull: true"},
		{map[string]any{"on": []any{"insert"}, "message": map[string]any{"a": "id"}, "where": "x"}, `has no option "where"`},
		{map[string]any{"on": []any{"insert"}, "message": map[string]any{"a": "id"}, "backfill": "yes"}, "backfill is true or false"},
		{map[string]any{"on": []any{"delete"}, "message": map[string]any{"a": "id"}, "backfill": true}, "on names neither insert nor update"},
		{map[string]any{"on": []any{"insert"}, "message": map[string]any{"a": "id"}, "backfillOnWhenChange": "yes"}, "backfillOnWhenChange is true or false"},
		{map[string]any{"on": []any{"delete"}, "message": map[string]any{"a": "id"}, "backfillOnWhenChange": true}, "on names neither insert nor update"},
	} {
		_, err := enqueueOnChangeOf([]any{queue, tc.options})
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("enqueueOnChangeOf(%v) = %v, want %q", tc.options, err, tc.want)
		}
	}
	if _, err := enqueueOnChangeOf([]any{"EmbedLineItem", map[string]any{}}); err == nil || !strings.Contains(err.Error(), "takes the @queue class") {
		t.Errorf("enqueueOnChangeOf of a string queue = %v", err)
	}
	backfill, err := enqueueOnChangeOf([]any{queue, map[string]any{"on": []any{"insert"}, "message": map[string]any{"a": "id"}, "backfill": true, "backfillOnWhenChange": true}})
	if err != nil || !backfill.Backfill || !backfill.BackfillOnWhenChange {
		t.Errorf("enqueueOnChangeOf with backfill (D88) = %+v, %v", backfill, err)
	}
}

// TestRoleSeedsOf reads @seedRoles's roles in order, an empty list of
// permissions among them, and refuses each malformed one (D88).
func TestRoleSeedsOf(t *testing.T) {
	seeds, err := roleSeedsOf([]any{[]any{
		map[string]any{"name": "member", "permissions": []any{"orders.read", "orders.write"}},
		map[string]any{"name": "guest", "permissions": []any{}},
	}})
	if err != nil {
		t.Fatal(err)
	}
	if len(seeds) != 2 || seeds[0].Name != "member" || strings.Join(seeds[0].Permissions, ",") != "orders.read,orders.write" ||
		seeds[1].Name != "guest" || seeds[1].Permissions == nil || len(seeds[1].Permissions) != 0 {
		t.Errorf("roleSeedsOf = %+v", seeds)
	}
	for _, tc := range []struct {
		args []any
		want string
	}{
		{nil, "takes one list of roles"},
		{[]any{[]any{}}, "a list of one or more roles"},
		{[]any{[]any{"member"}}, "write { name, permissions }"},
		{[]any{[]any{map[string]any{"name": "member"}}}, "needs a name and permissions"},
		{[]any{[]any{map[string]any{"name": 1.0, "permissions": []any{}}}}, "name is 1; it is a string"},
		{[]any{[]any{map[string]any{"name": "member", "permissions": []any{1.0}}}}, "permissions: want a list of strings"},
		{[]any{[]any{map[string]any{"name": "member", "permissions": []any{}, "grants": true}}}, `has no key "grants"`},
	} {
		if _, err := roleSeedsOf(tc.args); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("roleSeedsOf(%v) = %v, want %q", tc.args, err, tc.want)
		}
	}
}

func TestEnqueueOnChangeExtendedWhenAndDelaySeconds(t *testing.T) {
	reg := New(naming.Naming{})
	spec, ok := reg.Decorator("enqueueOnChange", TargetType)
	if !ok {
		t.Fatal("missing @enqueueOnChange decorator")
	}
	td := &ir.TypeDef{Name: "Order"}
	err := spec.Apply(Node{Type: td}, []any{
		ClassRef{Class: "OrderChanged"},
		map[string]any{
			"on":           []any{"insert", "update"},
			"delaySeconds": 30.0,
			"when": []any{
				map[string]any{"field": "status", "notEquals": "archived"},
				map[string]any{"field": "tier", "in": []any{"pro", "enterprise"}},
				map[string]any{"field": "region", "notIn": []any{"test", "internal"}},
				map[string]any{"field": "amount", "gt": 100.0},
				map[string]any{"field": "priority", "gte": 1.0},
				map[string]any{"field": "retries", "lt": 5.0},
				map[string]any{"field": "score", "lte": 10.0},
			},
			"message": map[string]any{"orderId": "id"},
		},
	}, Site{})
	if err != nil {
		t.Fatal(err)
	}
	if len(td.EnqueueOnChange) != 1 {
		t.Fatalf("EnqueueOnChange len = %d", len(td.EnqueueOnChange))
	}
	got := td.EnqueueOnChange[0]
	if got.DelaySeconds != 30 {
		t.Errorf("DelaySeconds = %d, want 30", got.DelaySeconds)
	}
	if len(got.When) != 7 ||
		got.When[0].NotEquals != "archived" ||
		len(got.When[1].In) != 2 ||
		len(got.When[2].NotIn) != 2 ||
		got.When[3].Gt != 100.0 ||
		got.When[4].Gte != 1.0 ||
		got.When[5].Lt != 5.0 ||
		got.When[6].Lte != 10.0 {
		t.Fatalf("When = %+v", got.When)
	}

	for _, tc := range []struct {
		name string
		opts map[string]any
		want string
	}{
		{
			"negative delaySeconds",
			map[string]any{"on": []any{"insert"}, "delaySeconds": -5.0, "message": map[string]any{"id": "id"}},
			"delaySeconds",
		},
		{
			"fractional delaySeconds",
			map[string]any{"on": []any{"insert"}, "delaySeconds": 1.5, "message": map[string]any{"id": "id"}},
			"delaySeconds",
		},
		{
			"empty in list",
			map[string]any{"on": []any{"insert"}, "when": []any{map[string]any{"field": "status", "in": []any{}}}, "message": map[string]any{"id": "id"}},
			"non-empty",
		},
		{
			"empty notIn list",
			map[string]any{"on": []any{"insert"}, "when": []any{map[string]any{"field": "status", "notIn": []any{}}}, "message": map[string]any{"id": "id"}},
			"non-empty",
		},
		{
			"boolean on gt",
			map[string]any{"on": []any{"insert"}, "when": []any{map[string]any{"field": "amount", "gt": true}}, "message": map[string]any{"id": "id"}},
			"compares with a number or string",
		},
		{
			"multiple predicates in one condition",
			map[string]any{"on": []any{"insert"}, "when": []any{map[string]any{"field": "amount", "gt": 1.0, "lt": 5.0}}, "message": map[string]any{"id": "id"}},
			"a condition sets one",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			bad := &ir.TypeDef{Name: "Order"}
			err := spec.Apply(Node{Type: bad}, []any{ClassRef{Class: "OrderChanged"}, tc.opts}, Site{})
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %v, want %q", err, tc.want)
			}
		})
	}
}
