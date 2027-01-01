package registry

import (
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	ir "github.com/parable-work/superschematic/ir"
)

// queueDecorator returns @queue, from @superschematic/db and only in DB
// schemas: a message class of the schema that declares a queue of the
// database (D53). The class stays a type, whose fields are the message's,
// but no table of it: Apply makes it an embedded struct, which every
// language's types declare, and sqlgen writes the queue's table.
func queueDecorator() DecoratorSpec {
	return DecoratorSpec{
		Name: "queue", Packages: []string{pkgDB}, Target: TargetType, externalSource: true,
		Kinds: []string{string(ir.SchemaKindDB)},
		Apply: func(n Node, args []any, _ Site) error {
			def, err := queueOf(n.Type, args)
			if err != nil {
				return err
			}
			n.Type.Queue = def
			n.Type.Role = ir.RoleEmbeddedStruct
			return nil
		},
	}
}

// queueArgs are the arguments of @queue, all optional.
type queueArgs struct {
	Retries     *any    `json:"retries"`
	Backoff     *string `json:"backoff"`
	MaxBackoff  *string `json:"maxBackoff"`
	Lease       *string `json:"lease"`
	Retain      *string `json:"retain"`
	Key         *any    `json:"key"`
	OnDuplicate *string `json:"onDuplicate"`
	Serialize   *bool   `json:"serialize"`
}

// queueOptions names @queue's options, for its errors.
const queueOptions = "retries, backoff, maxBackoff, lease, retain, key, onDuplicate and serialize"

// queueOf reads @queue({ retries, backoff, maxBackoff, lease, retain, key,
// onDuplicate, serialize }) on td. Errors in the object are ArgErrors, so
// the frontend points at it.
func queueOf(td *ir.TypeDef, args []any) (*ir.QueueDef, error) {
	// A class with no fields is the verification pass's to refuse, once
	// the loader filled the queues a @references or an @attachments
	// declaration names (D154).
	def := &ir.QueueDef{}
	if len(args) > 1 {
		return nil, fmt.Errorf("@queue takes at most one options object")
	}
	if len(args) == 0 || args[0] == nil {
		return def, nil
	}
	obj, ok := args[0].(map[string]any)
	if !ok {
		return nil, ArgErrorf(0, "@queue takes an options object: { retries, backoff, maxBackoff, lease, retain, key, onDuplicate, serialize }")
	}
	for _, key := range slices.Sorted(maps.Keys(obj)) {
		switch key {
		case "retries", "backoff", "maxBackoff", "lease", "retain", "key", "onDuplicate", "serialize":
		default:
			return nil, ArgErrorf(0, "@queue has no option %q; it takes %s", key, queueOptions)
		}
	}
	raw, err := json.Marshal(obj)
	if err != nil {
		return nil, ArgErrorf(0, "@queue options: %v", err)
	}
	var a queueArgs
	if err := json.Unmarshal(raw, &a); err != nil {
		return nil, ArgErrorf(0, "@queue options: backoff, maxBackoff, lease, retain and onDuplicate are strings, key a string or a list of them, retries a whole number and serialize a boolean: %v", err)
	}
	if a.Retries != nil {
		n, ok := (*a.Retries).(float64)
		if !ok || n != float64(int(n)) {
			return nil, ArgErrorf(0, "@queue retries is %v; it is a whole number", *a.Retries)
		}
		retries := int(n)
		def.Retries = &retries
	}
	if a.Backoff != nil {
		def.Backoff = *a.Backoff
	}
	if a.MaxBackoff != nil {
		def.MaxBackoff = *a.MaxBackoff
	}
	if a.Lease != nil {
		def.Lease = *a.Lease
	}
	if a.Retain != nil {
		def.Retain = *a.Retain
	}
	if a.Key != nil {
		// A key is one field's name, or a list of them: a list of one is
		// that field's key.
		switch key := (*a.Key).(type) {
		case string:
			def.Key = key
		case []any:
			for _, k := range key {
				name, ok := k.(string)
				if !ok {
					return nil, ArgErrorf(0, "@queue key is %v; it is a field's name, or a list of them, as key: [\"warehouse\", \"sku\"]", *a.Key)
				}
				def.Keys = append(def.Keys, name)
			}
			switch len(def.Keys) {
			case 0:
				return nil, ArgErrorf(0, "@queue key is an empty list; name the fields that key a message, or leave the key out")
			case 1:
				def.Key, def.Keys = def.Keys[0], nil
			}
		default:
			return nil, ArgErrorf(0, "@queue key is %v; it is a field's name, or a list of them, as key: [\"warehouse\", \"sku\"]", *a.Key)
		}
	}
	if a.OnDuplicate != nil {
		def.OnDuplicate = *a.OnDuplicate
	}
	if a.Serialize != nil {
		def.Serialize = *a.Serialize
	}
	if err := CheckQueue(def); err != nil {
		return nil, ArgErrorf(0, "@queue %s: %v", td.Name, err)
	}
	return def, nil
}

// CheckQueue checks a queue's arguments in every form: retries that are
// not negative, a backoff, a maximum backoff and a lease of whole seconds,
// the maximum no shorter than the backoff, a retention of whole seconds,
// zero or more, and an onDuplicate of append, replace or skip, which with
// serialize takes effect on a key alone, and a key that one of them uses
// (D80), of one field (key) or of two or more, each named once (keys).
// Whether each is a field of the message, and of what type, is
// verification's to check, which reads the message's fields.
func CheckQueue(def *ir.QueueDef) error {
	if def.Retries != nil && *def.Retries < 0 {
		return fmt.Errorf("retries is %d; it is zero or more", *def.Retries)
	}
	backoff := ir.DefaultQueueBackoffSeconds
	if def.Backoff != "" {
		seconds, err := TimeoutSeconds(def.Backoff)
		if err != nil {
			return fmt.Errorf("backoff: %w", err)
		}
		backoff = seconds
	}
	if def.MaxBackoff != "" {
		seconds, err := TimeoutSeconds(def.MaxBackoff)
		if err != nil {
			return fmt.Errorf("maxBackoff: %w", err)
		}
		if seconds < backoff {
			return fmt.Errorf("maxBackoff is %q, shorter than the backoff of %ds; it caps the backoff a failure doubles, so it is the backoff or more", def.MaxBackoff, backoff)
		}
	}
	if def.Lease != "" {
		if _, err := TimeoutSeconds(def.Lease); err != nil {
			return fmt.Errorf("lease: %w", err)
		}
	}
	if def.Retain != "" {
		if _, err := RetainSeconds(def.Retain); err != nil {
			return fmt.Errorf("retain: %w", err)
		}
	}
	switch def.OnDuplicate {
	case "", ir.QueueOnDuplicateAppend, ir.QueueOnDuplicateReplace, ir.QueueOnDuplicateSkip:
	default:
		return fmt.Errorf("onDuplicate is %q; it is %q, %q or %q", def.OnDuplicate, ir.QueueOnDuplicateAppend, ir.QueueOnDuplicateReplace, ir.QueueOnDuplicateSkip)
	}
	switch {
	case def.Key != "" && len(def.Keys) > 0:
		return fmt.Errorf("key is %q and keys are %s; a key of one field is key, and one of several is keys, so set one of them", def.Key, strings.Join(def.Keys, ", "))
	case len(def.Keys) == 1:
		return fmt.Errorf("keys names one field, %s; a key of one field is key: %q", def.Keys[0], def.Keys[0])
	}
	seen := map[string]bool{}
	for _, k := range def.Keys {
		switch {
		case k == "":
			return fmt.Errorf("the key names an empty field; it lists the names of the message's fields that key it")
		case seen[k]:
			return fmt.Errorf("the key names the field %s twice", k)
		}
		seen[k] = true
	}
	dedupes := def.OnDuplicate == ir.QueueOnDuplicateReplace || def.OnDuplicate == ir.QueueOnDuplicateSkip
	switch {
	case !def.HasKey() && dedupes:
		return fmt.Errorf("onDuplicate is %q, which needs a key: name the message's field that keys it, as key: \"orderId\"", def.OnDuplicate)
	case !def.HasKey() && def.Serialize:
		return fmt.Errorf("serialize needs a key: name the message's field that keys it, as key: \"orderId\"")
	case def.HasKey() && !dedupes && !def.Serialize:
		return fmt.Errorf("key %s takes effect with onDuplicate \"replace\" or \"skip\", or with serialize; set one of them, or leave the key out", quotedList(def.KeyFields()))
	}
	return nil
}

// quotedList is names, each quoted, joined with commas: a key's fields as
// an error names them, one field as it always was.
func quotedList(names []string) string {
	quoted := make([]string, len(names))
	for i, name := range names {
		quoted[i] = fmt.Sprintf("%q", name)
	}
	return strings.Join(quoted, ", ")
}

// RetainSeconds reads a retention: a duration of whole seconds as Go
// writes one, zero or more, so `0s` (or `0`) keeps nothing.
func RetainSeconds(retain string) (int, error) {
	d, err := time.ParseDuration(retain)
	switch {
	case err != nil:
		return 0, fmt.Errorf("%q is no duration; write one as `168h`, `30m` or `0s`", retain)
	case d < 0:
		return 0, fmt.Errorf("%q is negative; it is zero or more, and zero keeps no done message", retain)
	case d%time.Second != 0:
		return 0, fmt.Errorf("%q is not a whole number of seconds", retain)
	}
	return int(d / time.Second), nil
}

// QueueSettings are a queue's arguments with their defaults (D53): how
// many times a failed message is retried, the backoff and its cap, the
// lease, and how long a done message stays, each in seconds.
type QueueSettings struct {
	Retries           int
	BackoffSeconds    int
	MaxBackoffSeconds int
	LeaseSeconds      int
	RetainSeconds     int
}

// QueueSettingsOf reads a checked queue's arguments with their defaults.
// An unset maximum backoff is DefaultQueueMaxBackoffSeconds, or the
// backoff when that is longer, so a queue that sets only a backoff over an
// hour waits that backoff after each failure.
func QueueSettingsOf(def *ir.QueueDef) QueueSettings {
	s := QueueSettings{
		Retries:        ir.DefaultQueueRetries,
		BackoffSeconds: ir.DefaultQueueBackoffSeconds,
		LeaseSeconds:   ir.DefaultQueueLeaseSeconds,
		RetainSeconds:  ir.DefaultQueueRetainSeconds,
	}
	if def != nil {
		if def.Retries != nil {
			s.Retries = *def.Retries
		}
		if def.Backoff != "" {
			s.BackoffSeconds, _ = TimeoutSeconds(def.Backoff)
		}
		if def.MaxBackoff != "" {
			s.MaxBackoffSeconds, _ = TimeoutSeconds(def.MaxBackoff)
		}
		if def.Lease != "" {
			s.LeaseSeconds, _ = TimeoutSeconds(def.Lease)
		}
		if def.Retain != "" {
			s.RetainSeconds, _ = RetainSeconds(def.Retain)
		}
	}
	if s.MaxBackoffSeconds == 0 {
		s.MaxBackoffSeconds = max(ir.DefaultQueueMaxBackoffSeconds, s.BackoffSeconds)
	}
	return s
}

// workerDecorator returns @worker, from @superschematic/api and only in API
// schemas: a class of the schema that declares a worker of the API, which
// handles the messages of a queue of the API's database (D53). The class
// holds no fields and is no type: Apply records the worker in
// Schema.Workers, and the TypeScript reader leaves the class out of Types.
// The queue is a class the schema imports, which the argument evaluator
// reads as a class reference and records as an import.
func workerDecorator() DecoratorSpec {
	return DecoratorSpec{
		Name: "worker", Packages: []string{pkgAPI}, Target: TargetType,
		Kinds: []string{string(ir.SchemaKindAPI)},
		Apply: func(n Node, args []any, _ Site) error {
			worker, err := workerOf(n.Type, args)
			if err != nil {
				return err
			}
			if n.Schema.Worker(worker.Name) != nil {
				return fmt.Errorf("@worker class %s is declared twice", worker.Name)
			}
			n.Schema.Workers = append(n.Schema.Workers, worker)
			return nil
		},
	}
}

// workerOf reads @worker({ queue, concurrency, grace }) on td.
func workerOf(td *ir.TypeDef, args []any) (*ir.Worker, error) {
	if len(td.Fields) > 0 {
		return nil, fmt.Errorf("@worker class %s has fields; a worker's message is its queue's, so its class holds none", td.Name)
	}
	if td.Extends != "" || len(td.Implements) > 0 {
		return nil, fmt.Errorf("@worker class %s extends or implements another class; a worker's class declares the worker and nothing else", td.Name)
	}
	if len(args) != 1 {
		return nil, fmt.Errorf("@worker takes one options object: { queue, concurrency, grace }")
	}
	obj, ok := args[0].(map[string]any)
	if !ok {
		return nil, ArgErrorf(0, "@worker takes an options object: { queue, concurrency, grace }")
	}
	worker := &ir.Worker{Name: td.Name, Comment: td.Comment}
	for _, key := range slices.Sorted(maps.Keys(obj)) {
		value := obj[key]
		switch key {
		case "queue":
			class, err := DecodeClassRef(value)
			if err != nil {
				return nil, ArgErrorf(0, "@worker queue is the @queue class whose messages the worker handles, imported from the API's database: %v", err)
			}
			worker.Queue = class
		case "concurrency":
			n, ok := value.(float64)
			if !ok || n != float64(int(n)) || n < 1 {
				return nil, ArgErrorf(0, "@worker concurrency is %v; it is a whole number, one or more", value)
			}
			worker.Concurrency = int(n)
		case "grace":
			grace, ok := value.(string)
			if !ok {
				return nil, ArgErrorf(0, "@worker grace is %v; it is a duration such as \"8s\"", value)
			}
			worker.Grace = grace
		case "mcp":
			mcp, ok := value.(bool)
			if !ok {
				return nil, ArgErrorf(0, "@worker mcp is %v; it is a boolean", value)
			}
			worker.MCP = mcp
		default:
			return nil, ArgErrorf(0, "@worker has no option %q; it takes queue, concurrency, grace and mcp", key)
		}
	}
	if worker.Queue == "" {
		return nil, ArgErrorf(0, "@worker %s names no queue; write @worker({ queue: <the @queue class> })", td.Name)
	}
	if err := CheckWorker(worker); err != nil {
		return nil, ArgErrorf(0, "@worker %s: %v", worker.Name, err)
	}
	return worker, nil
}

// CheckWorker checks a worker's declaration in every form: a name and a
// queue, a concurrency of one or more when set, and a grace of whole
// seconds. A behavior worker (D103) names a table and no queue until the
// loader fills it, so its queue may be empty; one that names a table
// names it, and permissions that are non-empty strings. Whether the queue
// is a queue of the API's database is checked where that database's schema
// is read: the API's build and the stack's resolution.
func CheckWorker(worker *ir.Worker) error {
	switch {
	case worker.Name == "":
		return fmt.Errorf("a worker has no name")
	case worker.BehaviorWorker != nil && worker.BehaviorWorker.Type == "":
		return fmt.Errorf("names no table")
	case worker.Queue == "" && worker.BehaviorWorker == nil:
		return fmt.Errorf("names no queue")
	case worker.Concurrency < 0:
		return fmt.Errorf("concurrency is %d; it is one or more", worker.Concurrency)
	}
	if worker.Grace != "" {
		if _, err := TimeoutSeconds(worker.Grace); err != nil {
			return fmt.Errorf("grace: %w", err)
		}
	}
	if worker.BehaviorWorker != nil {
		for _, permission := range worker.BehaviorWorker.Permissions {
			if permission == "" {
				return fmt.Errorf("permissions is a list of permissions, each a non-empty string")
			}
		}
		if err := CheckEventSinks(worker.BehaviorWorker.Sinks); err != nil {
			return err
		}
	}
	return nil
}

// WorkerConcurrency is a checked worker's concurrency, its default when it
// sets none.
func WorkerConcurrency(worker *ir.Worker) int {
	if worker.Concurrency > 0 {
		return worker.Concurrency
	}
	return ir.DefaultWorkerConcurrency
}

// WorkerGraceSeconds is a checked worker's grace in seconds, its default
// when it sets none.
func WorkerGraceSeconds(worker *ir.Worker) int {
	if worker.Grace == "" {
		return ir.DefaultWorkerGraceSeconds
	}
	seconds, _ := TimeoutSeconds(worker.Grace)
	return seconds
}
