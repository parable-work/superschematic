package formulas

import (
	"bytes"
	"context"
	_ "embed"
	"errors"
	"fmt"
	"math"
	"strings"
	"sync"
	"unicode/utf8"

	"github.com/tetratelabs/wazero"
	"github.com/tetratelabs/wazero/api"
)

// The engine as this host drives it: one compiled module and the memory it
// holds once it has started, both made once a process. A call runs on an
// instance whose whole state is that one: a new one, or one an earlier call
// left, put back.

// engineWasm is the engine the TypeScript and the Rust evaluator run too,
// byte for byte. A tool of the Rust crate writes the three copies (make
// formulas-engine).
//
//go:embed engine/quickjs.wasm
var engineWasm []byte

// preludeSection is the custom section that holds the prelude, which runs
// once in a new engine, before any source
// (runtime/engine/rust/formulas/src/prelude.js).
const preludeSection = "superschematic.prelude"

const (
	// QuickJS's intrinsics (quickjs-wasi's Intrinsics) but for DATE,
	// PERFORMANCE and WEAK_REF: a formula reads no clock and waits for no
	// collection. EVAL stays, since the engine loads a source through it;
	// the prelude takes the global away.
	intrinsics           = ^int32(dateIntrinsic | performanceIntrinsic | weakRefIntrinsic)
	dateIntrinsic        = 1
	weakRefIntrinsic     = 1 << 9
	performanceIntrinsic = 1 << 10

	// The engine's own stack, which its interpreter checks and a source may
	// catch the end of.
	ownStackBytes = 256 * 1024
	// The host's stack a call may take, as the engine's tool reckons frames
	// (its stack global). wazero keeps a call's stack on Go's heap and lets
	// it grow far past what the reckoning comes to, so the engine's count
	// ends a call before the runtime does.
	reckonedStackBytes = 1152 * 1024

	pageBytes = 64 * 1024
	// What a function that calls no other may write below the stack pointer
	// without moving it: 128 bytes in LLVM, and here with room to spare.
	redZoneBytes = 4096
	// How many instances wait for the next calls. Each holds the engine's
	// memory, a megabyte and a half.
	keptInstances = 4
)

const (
	noMemory = "the function asked for more memory than its limit"
	// What the engine itself says of a source that recurses past its own
	// stack.
	tooDeep       = "RangeError: Maximum call stack size exceeded"
	engineStopped = "the engine stopped"
)

// call is one call: a source, and its inputs as JSON, or none to check it
// alone.
type call struct {
	source string
	inputs []byte
}

// asked is what a call came to: a value's JSON, or what the source did.
type asked struct {
	gave    string
	failure *Failure
}

func stoppedWith(class FailureClass, message string) asked {
	return asked{failure: &Failure{Class: class, Message: message}}
}

// engine is the engine once it has started: its memory after the prelude,
// its stack pointer and the prelude's function.
type engine struct {
	runtime      wazero.Runtime
	compiled     wazero.CompiledModule
	memory       []byte
	stackPointer int32
	prelude      int32
	// The instances earlier calls left.
	kept chan *instance
}

// started compiles and starts the engine at its first use, and every
// evaluator of the process shares it.
var started = sync.OnceValues(func() (*engine, error) {
	// wazero's compiler where the platform has it, and its interpreter
	// elsewhere.
	return startEngine(wazero.NewRuntimeConfig(), true)
})

// startEngine compiles and starts an engine. polls is whether it polls its
// host (provideImports), which every engine that serves does: only a test
// asks one that does not, to hold the two to one count.
func startEngine(config wazero.RuntimeConfig, polls bool) (*engine, error) {
	ctx := context.Background()
	runtime := wazero.NewRuntimeWithConfig(ctx, config.WithCustomSections(true))
	e, err := boot(ctx, runtime, polls)
	if err != nil {
		_ = runtime.Close(ctx)
		return nil, fmt.Errorf("the engine did not start: %w", err)
	}
	return e, nil
}

func boot(ctx context.Context, runtime wazero.Runtime, polls bool) (*engine, error) {
	compiled, err := runtime.CompileModule(ctx, engineWasm)
	if err != nil {
		return nil, err
	}
	if err := provideImports(ctx, runtime, compiled); err != nil {
		return nil, err
	}
	var prelude []byte
	for _, section := range compiled.CustomSections() {
		if section.Name() == preludeSection {
			prelude = section.Data()
		}
	}
	e := &engine{runtime: runtime, compiled: compiled, kept: make(chan *instance, keptInstances)}
	in, err := e.instantiate(ctx)
	if err != nil {
		return nil, err
	}
	defer in.close(ctx)
	in.allow(math.MaxInt64 - 1)
	if _, err := in.call(ctx, "_initialize"); err != nil {
		return nil, err
	}
	if gave, err := in.call(ctx, "qjs_init2", intrinsics); err != nil {
		return nil, err
	} else if gave != 0 {
		return nil, errors.New("it refused its intrinsics")
	}
	if _, err := in.call(ctx, "qjs_set_max_stack_size", ownStackBytes); err != nil {
		return nil, err
	}
	if e.prelude, err = in.eval(ctx, string(prelude), "prelude.js"); err != nil {
		return nil, err
	}
	if is, err := in.call(ctx, "qjs_is_function", e.prelude); err != nil {
		return nil, err
	} else if is == 0 {
		return nil, errors.New("its prelude gave no function")
	}
	if polls {
		if _, err := in.call(ctx, "qjs_set_interrupt_handler", 1); err != nil {
			return nil, err
		}
	}
	held, _ := in.memory.Read(0, in.memory.Size())
	e.memory = bytes.Clone(held)
	e.stackPointer = api.DecodeI32(in.stackPointer.Get())
	return e, nil
}

// provideImports gives the engine what it asks of its host: a clock that
// stands still, a random source that gives zeros, and output that goes
// nowhere. Anything else it imports is what no formula reaches, and stops
// the call.
//
// The engine also polls its host every ten thousand turns of its
// interpreter, and in a long match of a regular expression. The poll asks
// nothing here, and it is what lets the rest of the process run: Go cannot
// stop a goroutine in compiled WebAssembly, so without it a collection of
// Go's heap, which stops every goroutine for a moment, would wait for a
// runaway source to end, and every request with it. A poll is a function
// entered, which takes a step the other hosts do not count, so it gives the
// step back.
func provideImports(ctx context.Context, runtime wazero.Runtime, compiled wazero.CompiledModule) error {
	builders := map[string]wazero.HostModuleBuilder{}
	for _, imported := range compiled.ImportedFunctions() {
		module, name, _ := imported.Import()
		if builders[module] == nil {
			builders[module] = runtime.NewHostModuleBuilder(module)
		}
		var do api.GoModuleFunc
		switch name {
		case "host_interrupt":
			do = func(_ context.Context, m api.Module, stack []uint64) {
				if steps, ok := m.ExportedGlobal("steps").(api.MutableGlobal); ok {
					steps.Set(steps.Get() + 1)
				}
				stack[0] = 0
			}
		case "clock_time_get":
			do = func(_ context.Context, m api.Module, stack []uint64) { zeros(m, stack[2], 8, stack) }
		case "random_get":
			do = func(_ context.Context, m api.Module, stack []uint64) { zeros(m, stack[0], stack[1], stack) }
		case "fd_write":
			do = func(_ context.Context, m api.Module, stack []uint64) { zeros(m, stack[3], 4, stack) }
		default:
			do = func(context.Context, api.Module, []uint64) {
				panic(fmt.Errorf("a formula reaches no %s", name))
			}
		}
		builders[module].NewFunctionBuilder().
			WithGoModuleFunction(do, imported.ParamTypes(), imported.ResultTypes()).
			Export(name)
	}
	for _, builder := range builders {
		if _, err := builder.Instantiate(ctx); err != nil {
			return err
		}
	}
	return nil
}

// zeros writes length zeros at an address of the engine's memory, and
// answers the engine that it did.
func zeros(m api.Module, at, length uint64, stack []uint64) {
	held, ok := m.Memory().Read(uint32(at), uint32(length))
	if !ok {
		panic(errors.New("the engine asked past its memory"))
	}
	clear(held)
	stack[0] = 0
}

// ask runs one call to its answer. An error is the host's.
func (e *engine) ask(c call, options Options) (asked, error) {
	ctx := context.Background()
	in, err := e.running(ctx, options)
	if err != nil {
		return asked{}, fmt.Errorf("no engine for the call: %w", err)
	}
	a, err := in.answer(ctx, e.prelude, c, options)
	if err != nil {
		if a, err = in.stopped(err, options); err != nil {
			in.close(ctx)
			return asked{}, err
		}
	}
	// Memory that grew cannot be taken back, so the instance is dropped.
	if int(in.memory.Size()) == len(e.memory) {
		select {
		case e.kept <- in:
			return a, nil
		default:
		}
	}
	// The runtime holds every instance until it is closed.
	in.close(ctx)
	return a, nil
}

// running is an instance as it was once the engine had started.
func (e *engine) running(ctx context.Context, options Options) (*instance, error) {
	var in *instance
	from := uint32(0)
	select {
	case in = <-e.kept:
		// The engine's stack is the memory's start, so what a call left
		// starts below the lowest address its stack reached.
		if low := api.DecodeU32(in.low.Get()); low > redZoneBytes {
			from = low - redZoneBytes
		}
	default:
		var err error
		if in, err = e.instantiate(ctx); err != nil {
			return nil, err
		}
	}
	if more := len(e.memory) - int(in.memory.Size()); more > 0 {
		if _, ok := in.memory.Grow(uint32(more / pageBytes)); !ok {
			in.close(ctx)
			return nil, errors.New("its memory does not grow")
		}
	}
	in.memory.Write(from, e.memory[from:])
	in.stackPointer.Set(api.EncodeI32(e.stackPointer))
	in.low.Set(api.EncodeI32(e.stackPointer))
	in.allow(math.MaxInt64 - 1)
	if _, err := in.call(ctx, "qjs_set_memory_limit", int32(options.MemoryLimitBytes)); err != nil {
		in.close(ctx)
		return nil, err
	}
	return in, nil
}

// instance is one instance of the engine. One goroutine at a time holds it.
type instance struct {
	module                          api.Module
	memory                          api.Memory
	steps, stack, low, stackPointer api.MutableGlobal
	functions                       map[string]api.Function
	// A call's arguments and its result, which wazero passes in one list.
	passed [4]uint64
}

func (e *engine) instantiate(ctx context.Context) (*instance, error) {
	module, err := e.runtime.InstantiateModule(ctx, e.compiled, wazero.NewModuleConfig().WithName("").WithStartFunctions())
	if err != nil {
		return nil, err
	}
	in := &instance{module: module, memory: module.Memory(), functions: map[string]api.Function{}}
	for name, at := range map[string]*api.MutableGlobal{
		"steps": &in.steps, "stack": &in.stack, "low": &in.low, "__stack_pointer": &in.stackPointer,
	} {
		global, ok := module.ExportedGlobal(name).(api.MutableGlobal)
		if !ok {
			in.close(ctx)
			return nil, fmt.Errorf("the engine has no global %s", name)
		}
		*at = global
	}
	return in, nil
}

func (in *instance) close(ctx context.Context) { _ = in.module.Close(ctx) }

// allow gives the calls that follow their steps and the whole stack. The
// count starts one above the steps, for the step a poll of the host takes
// before it is given back (provideImports): a call that ran past its steps
// may so end with none left in place of stopping, which spent says.
func (in *instance) allow(steps int64) {
	in.steps.Set(api.EncodeI64(steps + 1))
	in.stack.Set(api.EncodeI32(reckonedStackBytes))
}

// spent reports whether the calls since allow took more than their steps.
func (in *instance) spent() bool { return int64(in.steps.Get()) < 1 }

// errSpent stops a call that ran past its steps and ended before the
// engine's own count did.
var errSpent = errors.New("the steps are spent")

// call calls an export of whole numbers; one that gives nothing gives 0.
func (in *instance) call(ctx context.Context, name string, given ...int32) (int32, error) {
	function := in.functions[name]
	if function == nil {
		if function = in.module.ExportedFunction(name); function == nil {
			return 0, fmt.Errorf("the engine has no function %s", name)
		}
		in.functions[name] = function
	}
	in.passed[0] = 0
	for i, value := range given {
		in.passed[i] = api.EncodeI32(value)
	}
	if err := function.CallWithStack(ctx, in.passed[:]); err != nil {
		return 0, err
	}
	if len(function.Definition().ResultTypes()) == 0 {
		return 0, nil
	}
	return api.DecodeI32(in.passed[0]), nil
}

// place writes a text and a zero after it to the engine's memory, and gives
// its address; 0 when the engine has no room.
func (in *instance) place(ctx context.Context, text string) (int32, error) {
	if len(text) >= math.MaxInt32 {
		return 0, nil
	}
	at, err := in.call(ctx, "wasm_malloc", int32(len(text)+1))
	if err != nil || at == 0 {
		return 0, err
	}
	start := uint32(at)
	if !in.memory.WriteString(start, text) || !in.memory.WriteByte(start+uint32(len(text)), 0) {
		return 0, errors.New("the engine gave memory it does not have")
	}
	return at, nil
}

func (in *instance) eval(ctx context.Context, code, file string) (int32, error) {
	at, err := in.place(ctx, code)
	if err != nil {
		return 0, err
	}
	name, err := in.place(ctx, file)
	if err != nil {
		return 0, err
	}
	if at == 0 || name == 0 {
		return 0, errors.New("no room for the source")
	}
	return in.call(ctx, "qjs_eval", at, int32(len(code)), name, 0)
}

// str makes a text a value of the engine's; false when it has no room.
func (in *instance) str(ctx context.Context, text string) (int32, bool, error) {
	at, err := in.place(ctx, text)
	if err != nil || at == 0 {
		return 0, false, err
	}
	value, err := in.call(ctx, "qjs_new_string", at, int32(len(text)))
	if err != nil {
		return 0, false, err
	}
	if _, err := in.call(ctx, "wasm_free", at); err != nil {
		return 0, false, err
	}
	exception, err := in.call(ctx, "qjs_is_exception", value)
	return value, exception == 0, err
}

// text is the text of a value of the engine's that is a string; false when
// the engine has no room for it.
func (in *instance) text(ctx context.Context, value int32) (string, bool, error) {
	at, err := in.call(ctx, "qjs_get_string", value)
	if err != nil || at == 0 {
		return "", false, err
	}
	held, ok := in.memory.Read(uint32(at), in.memory.Size()-uint32(at))
	if !ok {
		return "", false, errors.New("the engine gave memory it does not have")
	}
	text := string(held[:max(bytes.IndexByte(held, 0), 0)])
	if !utf8.ValidString(text) {
		// The engine writes half of a surrogate pair as three bytes of no
		// UTF-8, and every host reads each as U+FFFD.
		text = string([]rune(text))
	}
	return text, true, nil
}

// answer evaluates a source to its function and calls the prelude's
// function with it. An error is the engine's stop, which stopped reads.
func (in *instance) answer(ctx context.Context, prelude int32, c call, options Options) (asked, error) {
	full := stoppedWith(Memory, noMemory)
	if len(c.inputs) > options.MemoryLimitBytes {
		return full, nil
	}
	in.allow(options.Steps)
	// The line break keeps a source's last comment from taking the closing
	// parenthesis with it.
	loaded, err := in.eval(ctx, "\"use strict\";("+c.source+"\n)", "formula.js")
	if err != nil {
		return asked{}, err
	}
	exception, err := in.call(ctx, "qjs_is_exception", loaded)
	if err != nil {
		return asked{}, err
	}
	what, given, thrown := "check", loaded, exception != 0
	switch {
	case thrown:
		what = "thrown"
		if given, err = in.call(ctx, "qjs_get_exception"); err != nil {
			return asked{}, err
		}
	case c.inputs != nil:
		what = "run"
	}
	if in.spent() {
		return asked{}, errSpent
	}
	in.allow(options.Steps)
	a, err := in.ran(ctx, prelude, what, given, c.inputs)
	switch {
	case err != nil:
		return asked{}, err
	case in.spent():
		return asked{}, errSpent
	case a == nil:
		return full, nil
	}
	return *a, nil
}

// ran calls the prelude's function on what a source loaded to. It gives nil
// when the engine has no room.
func (in *instance) ran(ctx context.Context, prelude int32, what string, given int32, inputs []byte) (*asked, error) {
	name, ok, err := in.str(ctx, what)
	if err != nil || !ok {
		return nil, err
	}
	arguments := []int32{name, given}
	if what == "run" {
		value, ok, err := in.str(ctx, string(inputs))
		if err != nil || !ok {
			return nil, err
		}
		arguments = append(arguments, value)
	}
	list, err := in.call(ctx, "wasm_malloc", 16)
	if err != nil || list == 0 {
		return nil, err
	}
	for i, argument := range arguments {
		if !in.memory.WriteUint32Le(uint32(list)+uint32(i)*4, uint32(argument)) {
			return nil, errors.New("the engine gave memory it does not have")
		}
	}
	this, err := in.call(ctx, "qjs_get_undefined")
	if err != nil {
		return nil, err
	}
	answered, err := in.call(ctx, "qjs_call", prelude, this, int32(len(arguments)), list)
	if err != nil {
		return nil, err
	}
	// The prelude catches what a source throws, so what leaves it is the
	// heap's end.
	if exception, err := in.call(ctx, "qjs_is_exception", answered); err != nil || exception != 0 {
		return nil, err
	}
	text, ok, err := in.text(ctx, answered)
	if err != nil || !ok || text == "" {
		return nil, err
	}
	kind, said := text[0], text[1:]
	var a asked
	switch {
	case kind == 'v':
		a = asked{gave: said}
	case kind == 'r':
		a = stoppedWith(Result, said)
	case kind == 'c' || kind == 't' && what == "thrown":
		a = stoppedWith(Compile, said)
	case kind == 't':
		a = stoppedWith(Threw, said)
	default:
		return nil, nil
	}
	return &a, nil
}

// stopped is what a call the engine did not end came to: its steps or its
// stack ran out, or it stopped for a reason of its own. An error that is
// none of these is the host's.
func (in *instance) stopped(err error, options Options) (asked, error) {
	// wazero exports no type for a trap. It writes one as "wasm error: " and
	// what it is, and its compiler gives the end of a call's stack bare.
	trap, trapped := strings.CutPrefix(err.Error(), "wasm error: ")
	overflowed := strings.HasPrefix(trap, "stack overflow")
	switch {
	case in.spent():
		return stoppedWith(Timeout, fmt.Sprintf("the function ran past its budget of %d steps", options.Steps)), nil
	case !trapped && !overflowed:
		return asked{}, err
	case api.DecodeI32(in.stack.Get()) < 0 || overflowed:
		return stoppedWith(Threw, tooDeep), nil
	}
	return stoppedWith(Threw, engineStopped), nil
}
