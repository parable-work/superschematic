// Package formulas runs the source of a Formulas field (#1314): one
// JavaScript function of an object of its inputs. The behaviors' core runs
// no function; it lists a row's stale fields with their inputs (pending)
// and takes the values back (settle). A field that gives its source in
// place of a function's name is computed here, by a Go host that has this
// evaluator.
//
// The source runs in QuickJS built to WebAssembly, the engine the
// TypeScript evaluator (@superschematic/formulas) and the Rust one
// (superschematic-formulas) run too, byte for byte, so one source and one
// set of inputs give one value on every host. It has no authority of the
// host's: no clock, no randomness, no network, no file, no code built from
// text, and globals it cannot change. Every call is an engine of its own,
// set to the state it had after it started, so no call sees anything of
// another's.
//
// A call ends. The engine counts its steps, a turn of a loop or a function
// entered, and stops when none is left; it counts the depth of its calls;
// and it holds a heap of a set size. Each is a count and no clock, so a
// source stops at the same place on every host. What it stopped at is the
// field's error (Failure).
//
// The engine runs on wazero, so a host with this module builds without cgo
// for it.
package formulas

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strings"
	"unicode/utf8"
)

const (
	// DefaultSteps are the steps one call may take when a host names none:
	// a second at the most where wazero compiles.
	DefaultSteps int64 = 200_000_000
	// DefaultMemoryLimitBytes is the heap one call may hold when a host
	// names none.
	DefaultMemoryLimitBytes = 32 * 1024 * 1024
	// MaxMemoryLimitBytes is the most heap a host may give a call.
	MaxMemoryLimitBytes = 64 * 1024 * 1024
	// DefaultMaxResultBytes is the longest value a call may give, as JSON
	// text, when a host names none.
	DefaultMaxResultBytes = 1024 * 1024
	// MaxNesting is how deep a value's lists and objects may lie in one
	// another.
	MaxNesting = 100

	// The longest message a failure carries, in characters: what settle's
	// errors take. The engine's own prelude holds what a source threw to it.
	maxMessage = 2000
)

// Options is what a call may take. A field left at zero takes its default.
type Options struct {
	// Steps are the call's steps: a function entered, a turn of a loop, and
	// 32 bytes copied at once each take one.
	Steps int64
	// MemoryLimitBytes is the heap in bytes, MaxMemoryLimitBytes at most.
	MemoryLimitBytes int
	// MaxResultBytes is the longest value as JSON text, in bytes.
	MaxResultBytes int
}

// FailureClass is the class of a failure, which Formulas' settle takes as
// the class of a field's error.
type FailureClass string

const (
	// Compile: the source does not compile, or is no function.
	Compile FailureClass = "compile"
	// Threw: the function threw.
	Threw FailureClass = "threw"
	// Timeout: it ran past its steps.
	Timeout FailureClass = "timeout"
	// Memory: it asked for more heap than its limit.
	Memory FailureClass = "memory"
	// Result: it gave what no field holds, such as NaN, a function or a
	// promise.
	Result FailureClass = "result"
)

// Failure is why a source gave no value. The same source and inputs fail the
// same way again, so a host settles the field with it. Every other error of
// an Evaluator is what the host lacked, such as the memory the engine runs
// in: it says nothing of the source, so a host settles nothing and leaves
// the field stale.
type Failure struct {
	Class   FailureClass
	Message string
}

// Error is the failure as a text: its class and its message.
func (f *Failure) Error() string { return string(f.Class) + ": " + f.Message }

// FormulaFailure is the failure as settle takes it. The hosts of the
// behaviors (runtime/rules/go, runtime/rules-handler/go) read a failure
// through this method, so neither requires this module.
func (f *Failure) FormulaFailure() (class, message string) { return string(f.Class), f.Message }

// Evaluator runs formula sources. One serves any number of goroutines.
type Evaluator struct {
	options Options
	engine  func() (*engine, error)
}

// New is an evaluator with the default limits. Its errors are With's.
func New() (*Evaluator, error) { return With(Options{}) }

// With is an evaluator with the limits given. The first in a process
// compiles the engine, a quarter of a second; the rest share it. It fails
// when this host cannot run the engine, when the heap asked for is more than
// MaxMemoryLimitBytes, and when a limit is less than zero.
func With(options Options) (*Evaluator, error) {
	evaluator, err := Deferred(options)
	if err != nil {
		return nil, err
	}
	if _, err := started(); err != nil {
		return nil, hostError(err)
	}
	return evaluator, nil
}

// Deferred is With with the engine compiled at the first call: a server
// whose schemas give no source never compiles it.
func Deferred(options Options) (*Evaluator, error) {
	if options.Steps < 0 || options.MemoryLimitBytes < 0 || options.MaxResultBytes < 0 {
		return nil, hostError(fmt.Errorf("a call's limits are at least 0, not %+v", options))
	}
	if options.MemoryLimitBytes > MaxMemoryLimitBytes {
		return nil, hostError(fmt.Errorf("a call's heap is at most %d bytes, not %d", MaxMemoryLimitBytes, options.MemoryLimitBytes))
	}
	if options.Steps == 0 {
		options.Steps = DefaultSteps
	}
	if options.MemoryLimitBytes == 0 {
		options.MemoryLimitBytes = DefaultMemoryLimitBytes
	}
	if options.MaxResultBytes == 0 {
		options.MaxResultBytes = DefaultMaxResultBytes
	}
	// The engine's count starts one above a call's steps (allow).
	options.Steps = min(options.Steps, math.MaxInt64-1)
	return &Evaluator{options: options, engine: started}, nil
}

// Options are the limits a call has.
func (e *Evaluator) Options() Options { return e.options }

// Check is nil for a source a row can be computed with: it compiles, and it
// is a function. A define asks this, so a schema whose source does not
// compile is refused before any row meets it. A *Failure says why the source
// is none; any other error is the host's.
func (e *Evaluator) Check(source string) error {
	_, err := e.answer(call{source: source})
	return err
}

// Evaluate is the value a source's function gives for an object of its
// inputs, as JSON; null when it gives none. The inputs are a JSON object,
// whose members the function meets in the order they are written. A *Failure
// says why the source gave no value; any other error is the host's.
func (e *Evaluator) Evaluate(source string, inputs json.RawMessage) (json.RawMessage, error) {
	// Compacted, so the steps a source takes to read its inputs are those
	// it takes on a host that writes them itself.
	var compact bytes.Buffer
	if err := json.Compact(&compact, inputs); err != nil {
		return nil, hostError(fmt.Errorf("the inputs are no JSON: %w", err))
	}
	if given := compact.Bytes(); len(given) == 0 || given[0] != '{' {
		return nil, hostError(errors.New("the inputs are no JSON object"))
	}
	text, err := e.answer(call{source: source, inputs: compact.Bytes()})
	if err != nil {
		return nil, err
	}
	if len(text) > e.options.MaxResultBytes {
		return nil, failed(Result, fmt.Sprintf("the function gave a value longer than %d bytes of JSON", e.options.MaxResultBytes))
	}
	if nesting(text) > MaxNesting {
		return nil, failed(Result, fmt.Sprintf("the function gave a value nested more than %d deep", MaxNesting))
	}
	value := json.RawMessage(text)
	if !json.Valid(value) {
		return nil, hostError(errors.New("the engine's answer is no JSON"))
	}
	return value, nil
}

func (e *Evaluator) answer(c call) (string, error) {
	running, err := e.engine()
	if err != nil {
		return "", hostError(err)
	}
	asked, err := running.ask(c, e.options)
	if err != nil {
		return "", hostError(err)
	}
	f := asked.failure
	switch {
	case f == nil:
		return asked.gave, nil
	case f.Class == Compile && strings.HasPrefix(f.Message, "SyntaxError"):
		// A host with no type stripper reads JavaScript alone, and the
		// engine names a token and not the language.
		return "", failed(Compile, f.Message+" (this host runs JavaScript: a source with TypeScript's types does not compile)")
	}
	return "", failed(f.Class, f.Message)
}

func hostError(err error) error {
	return fmt.Errorf("the formula engine did not run: %w", err)
}

func failed(class FailureClass, message string) *Failure {
	if utf8.RuneCountInString(message) > maxMessage {
		message = string([]rune(message)[:maxMessage-1]) + "\u2026"
	}
	return &Failure{Class: class, Message: message}
}

// nesting is how deep the lists and objects of a JSON text lie in one
// another, 1 for a list of numbers.
func nesting(text string) int {
	depth, deepest := 0, 0
	quoted, escaped := false, false
	for i := range len(text) {
		switch b := text[i]; {
		case escaped:
			escaped = false
		case quoted && b == '\\':
			escaped = true
		case b == '"':
			quoted = !quoted
		case quoted:
		case b == '[' || b == '{':
			depth++
			deepest = max(deepest, depth)
		case b == ']' || b == '}':
			depth--
		}
	}
	return deepest
}
